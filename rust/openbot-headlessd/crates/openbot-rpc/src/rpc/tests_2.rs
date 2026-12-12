//! RPC tests, part 2 of 3 (moved verbatim from `rpc.rs`; CR-004 module split).

use super::tests_common::*;
use super::*;

#[tokio::test]
async fn compact_rotates_and_the_next_turn_carries_the_handoff_once() {
    let dir = scratch("rpc-compact-handoff");
    let agent = format!("agent-compact-{}", new_uuid());
    compact_fixture_db(&dir, &agent);
    let ctx = ctx_with_fake_agent(&dir);
    let messages_path = format!("/v1/agents/{agent}/messages");

    // First turn establishes the ACP session (queued, then drained
    // by the background worker).
    let frame = compact_frame(&ctx, &messages_path, json!({"text": "primeira pergunta"})).await;
    assert_eq!(frame["result"]["status"], 202, "{frame}");
    assert_eq!(
        frame["result"]["body"]["deliveries"][0]["status"], "queued",
        "{frame}"
    );
    wait_queue_drained(&agent).await;
    assert!(ctx.acp.session_ready(), "session established by the turn");

    // Compact: 200 `{}`, the session is dropped (rotation), the
    // public thread is untouched, and a packet is parked on disk.
    let frame = compact_frame(&ctx, "/v1/agent-context/compact", json!({"agentId": agent})).await;
    assert_eq!(frame["result"]["status"], 200, "{frame}");
    assert_eq!(frame["result"]["body"], json!({}), "{frame}");
    assert!(!ctx.acp.session_ready(), "compact dropped the session");
    assert_eq!(
        db_query(
            &dir,
            &format!("SELECT thread_id FROM projection_agents WHERE agent_id = '{agent}';")
        ),
        "t-main",
        "compact must not rotate the public thread"
    );
    let parked: Vec<PathBuf> = std::fs::read_dir(dir.join("provider-handoffs"))
        .expect("provider-handoffs dir")
        .filter_map(|entry| entry.ok().map(|entry| entry.path()))
        .collect();
    assert_eq!(parked.len(), 1, "one parked packet: {parked:?}");

    // The next turn carries the packet as a prefix: handoff start,
    // the seeded history, the current-message separator, then the
    // user's text — and only that turn.
    let frame = compact_frame(&ctx, &messages_path, json!({"text": "segunda pergunta"})).await;
    assert_eq!(frame["result"]["status"], 202, "{frame}");
    wait_queue_drained(&agent).await;
    let prompts = fake_agent_prompts(&dir);
    assert_eq!(prompts.len(), 2, "{prompts:?}");
    assert_eq!(prompts[0], "primeira pergunta");
    assert!(
        prompts[1].starts_with("Continue this OpenBot conversation."),
        "handoff prefix: {:.120}",
        prompts[1]
    );
    assert!(prompts[1].contains("marcador-handoff"), "history carried");
    assert!(
        prompts[1].contains("\n\n--- current message ---\nsegunda pergunta"),
        "separator + current text: {:.200}",
        prompts[1]
    );
    assert!(
        prompts[1].chars().count() <= 32_000 + "segunda pergunta".len() + 64,
        "packet within budget"
    );

    // Consumed: the parked file is gone and the following turn is
    // the bare user text again.
    assert!(
        !parked[0].exists(),
        "packet mirror removed after the carrying turn"
    );
    let frame = compact_frame(&ctx, &messages_path, json!({"text": "terceira pergunta"})).await;
    assert_eq!(frame["result"]["status"], 202, "{frame}");
    wait_queue_drained(&agent).await;
    let prompts = fake_agent_prompts(&dir);
    assert_eq!(prompts.len(), 3, "{prompts:?}");
    assert_eq!(prompts[2], "terceira pergunta");
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn deleting_an_agent_forgets_its_parked_handoff() {
    let dir = scratch("rpc-delete-handoff");
    let agent = format!("agent-compact-{}", new_uuid());
    compact_fixture_db(&dir, &agent);
    let ctx = ctx_with_fake_agent(&dir);
    let messages_path = format!("/v1/agents/{agent}/messages");

    // Establish the session, then compact to park a packet.
    let frame = compact_frame(&ctx, &messages_path, json!({"text": "oi"})).await;
    assert_eq!(frame["result"]["status"], 202, "{frame}");
    wait_queue_drained(&agent).await;
    let frame = compact_frame(&ctx, "/v1/agent-context/compact", json!({"agentId": agent})).await;
    assert_eq!(frame["result"]["status"], 200, "{frame}");
    let parked: Vec<PathBuf> = std::fs::read_dir(dir.join("provider-handoffs"))
        .expect("provider-handoffs dir")
        .filter_map(|entry| entry.ok().map(|entry| entry.path()))
        .collect();
    assert_eq!(parked.len(), 1, "one parked packet: {parked:?}");

    // Deleting the agent drops the packet with it (mirror gone),
    // so a re-created agent with the same id cannot inherit it.
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &format!("delete-{}", new_uuid()),
                "DELETE",
                &format!("/v1/agents/{agent}"),
                Value::Null,
            ),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 204, "{frame}");
    assert!(!parked[0].exists(), "packet mirror removed with the agent");
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn reactions_and_message_delete_write_the_projection() {
    let dir = scratch("rpc-react");
    let db = dir.join("openbot.db");
    let conn = rusqlite::Connection::open(&db).expect("open fixture db");
    conn.execute_batch(
            "CREATE TABLE projection_thread_messages (thread_id TEXT, message_id TEXT, \
             author TEXT, status TEXT, created_at TEXT, ordinal INTEGER, \
             message_json TEXT NOT NULL);\
             INSERT INTO projection_thread_messages VALUES ('t-1','m-1','user','completed',\
             '2026-01-01T00:00:00.000Z',1,'{\"id\":\"m-1\",\"text\":\"oi\",\"reactions\":[],\"reaction\":null}');",
        )
        .expect("seed reaction fixture");

    let ctx = ctx_for(&dir);
    let reacted = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "react-1",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/agents/agent-1/reactions",
                    "body": {"messageId": "m-1", "emoji": "❤"},
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(reacted["result"]["status"], 204, "{reacted}");
    assert_eq!(reacted["result"]["body"], Value::Null, "{reacted}");
    let read = db_query(
            &dir,
            "SELECT json_extract(message_json,'$.reaction.emoji') FROM projection_thread_messages WHERE message_id='m-1';",
        );
    assert_eq!(read, "❤");

    let deleted = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "delete-msg-1",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/messages/delete",
                    "body": {"agentId": "agent-1", "messageId": "m-1"},
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(deleted["result"]["status"], 200, "{deleted}");
    let left = db_query(&dir, "SELECT COUNT(*) FROM projection_thread_messages;");
    assert_eq!(left, "0");
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn message_search_finds_text_and_pages() {
    let dir = scratch("rpc-search");
    let db = dir.join("openbot.db");
    let conn = rusqlite::Connection::open(&db).expect("open fixture db");
    conn.execute_batch(
        "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_thread_messages (thread_id TEXT, message_id TEXT, \
             author TEXT, status TEXT, created_at TEXT, ordinal INTEGER, \
             message_json TEXT NOT NULL);\
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',\
             '2026-01-01T00:00:00.000Z',0,'{\"id\":\"agent-1\"}',0);\
             INSERT INTO projection_thread_messages VALUES ('t-1','m-1','user','completed',\
             '2026-01-02T00:00:00.000Z',1,'{\"id\":\"m-1\",\"text\":\"preciso do orçamento\"}');\
             INSERT INTO projection_thread_messages VALUES ('t-1','m-2','assistant','completed',\
             '2026-01-03T00:00:00.000Z',2,'{\"id\":\"m-2\",\"text\":\"segue o orçamento\"}');\
             INSERT INTO projection_thread_messages VALUES ('t-1','m-3','user','completed',\
             '2026-01-04T00:00:00.000Z',3,'{\"id\":\"m-3\",\"text\":\"outra coisa\"}');",
    )
    .expect("seed search fixture");

    let ctx = ctx_for(&dir);
    let page = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "search-1",
                "GET",
                "/v1/messages/search?q=or%C3%A7amento&limit=1",
                Value::Null,
            ),
        )
        .await,
    );
    assert_eq!(page["result"]["status"], 200);
    let results = page["result"]["body"]["results"]
        .as_array()
        .cloned()
        .unwrap_or_default();
    assert_eq!(results.len(), 1, "limit honoured");
    // The v1 wire projection reads `botId`; a body with only `agentId`
    // failed the app's contract validator ("Invalid Team protocol v1
    // HTTP response") and dropped the whole peer connection.
    assert_eq!(results[0]["botId"], "agent-1");
    assert_eq!(results[0]["agentId"], "agent-1");
    assert!(results[0]["message"]["text"]
        .as_str()
        .unwrap()
        .contains("orçamento"));
    assert_eq!(page["result"]["body"]["nextCursor"], "offset:1");

    let empty = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("search-2", "GET", "/v1/messages/search?q=", Value::Null),
        )
        .await,
    );
    assert_eq!(
        empty["result"]["body"]["results"].as_array().unwrap().len(),
        0
    );
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn create_and_patch_agent_write_the_projections() {
    let dir = scratch("rpc-create");
    agent_fixture_db(&dir);
    let ctx = ctx_for(&dir);

    let created = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "create-1",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/agents",
                    "body": {
                        "name": "Pesquisador",
                        "description": "Acha coisas",
                        "avatarSeed": "seed-1",
                        "avatarHue": 100,
                    },
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(created["result"]["status"], 201, "{created}");
    let agent = &created["result"]["body"];
    let id = agent["id"].as_str().unwrap();
    assert!(id.starts_with("agent-"), "{id}");
    assert_eq!(agent["model"], "opencode/old-model");
    assert_eq!(agent["provider"], "opencode");
    assert_eq!(agent["avatarHue"], 100);
    assert_eq!(
        agent["threadId"].as_str().unwrap(),
        format!("openbot-thread-{id}")
    );

    let listed = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("list-1", "GET", "/v1/agents", Value::Null),
        )
        .await,
    );
    let agents = listed["result"]["body"]
        .as_array()
        .cloned()
        .unwrap_or_default();
    assert!(agents.iter().any(|a| a["id"] == id));

    let patched = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "patch-1",
                "operation": "http.request",
                "payload": {
                    "method": "PATCH",
                    "path": format!("/v1/agents/{id}"),
                    "body": {"name": "Pesquisador 2", "model": "opencode/new-model"},
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(patched["result"]["status"], 200, "{patched}");
    assert_eq!(patched["result"]["body"]["name"], "Pesquisador 2");
    assert_eq!(patched["result"]["body"]["model"], "opencode/new-model");

    let out = db_query(
            &dir,
            &format!(
                "SELECT model || '|' || json_extract(agent_json,'$.name') FROM projection_agents WHERE agent_id = '{id}';"
            ),
        );
    assert_eq!(out, "opencode/new-model|Pesquisador 2");

    // Delete removes both projection rows.
    let deleted = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "delete-1",
                "operation": "http.request",
                "payload": {
                    "method": "DELETE",
                    "path": format!("/v1/agents/{id}"),
                    "body": null,
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(deleted["result"]["status"], 204, "{deleted}");
    let left = db_query(
        &dir,
        &format!(
            "SELECT (SELECT COUNT(*) FROM projection_agents WHERE agent_id = '{id}') || '|' || \
                 (SELECT COUNT(*) FROM projection_threads WHERE agent_id = '{id}');"
        ),
    );
    assert_eq!(left, "0|0");
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn model_picker_updates_the_agent_row() {
    let dir = scratch("rpc-model");
    let db = dir.join("openbot.db");
    let conn = rusqlite::Connection::open(&db).expect("open fixture db");
    conn.execute_batch(
        "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_agents VALUES ('agent-1','thread-1','old/model',\
             '2026-01-01T00:00:00.000Z',0,\
             '{\"id\":\"agent-1\",\"model\":\"old/model\",\"provider\":\"old\"}',0);",
    )
    .expect("seed model picker fixture");

    let ctx = ctx_for(&dir);
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "model-1",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/agent-pending-runtime/update",
                    "body": {
                        "agentId": "agent-1",
                        "provider": "opencode",
                        "model": "deepseek-v4.1-flash",
                        "reasoningEffort": "high",
                    },
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 200, "{frame}");

    let out = db_query(
        &dir,
        "SELECT model || '|' || json_extract(agent_json,'$.provider') || '|' \
             || json_extract(agent_json,'$.reasoningEffort') FROM projection_agents \
             WHERE agent_id = 'agent-1';",
    );
    assert_eq!(out, "opencode/deepseek-v4.1-flash|opencode|high");
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn attachment_upload_and_download_roundtrip() {
    use openbot_signal::signal::Payload;
    use sha2::{Digest, Sha256};

    let dir = scratch("rpc-attach");
    let ctx = ctx_for(&dir);
    let payload = b"anexo de teste";
    let sha = format!("{:x}", Sha256::digest(payload));

    // The app streams the file over the `files` channel first.
    let replies = ctx.files.control(&json!({
        "version": 2,
        "type": "file-open",
        "transferId": "att-1",
        "name": "nota.txt",
        "size": payload.len(),
        "mimeType": "text/plain",
        "sha256": sha,
    }));
    assert_eq!(replies[0]["type"], "file-ack");
    let mut chunk = vec![2u8, 5u8];
    chunk.extend_from_slice(b"att-1");
    chunk.extend_from_slice(&0u64.to_be_bytes());
    chunk.extend_from_slice(payload);
    assert!(ctx.files.chunk(&chunk).is_empty());
    assert!(ctx
        .files
        .control(&json!({"version": 2, "type": "file-complete", "transferId": "att-1"}))
        .is_empty());

    // Then the RPC that turns the upload into an attachment draft.
    let upload = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "att-upload",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/attachments?name=nota.txt",
                    "body": null,
                    "bodyTransferId": "att-1",
                    "contentType": "text/plain",
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(upload["result"]["status"], 201);
    assert_eq!(upload["result"]["body"]["name"], "nota.txt");
    assert_eq!(upload["result"]["body"]["previewKind"], "text");
    let attachment_id = upload["result"]["body"]["id"].as_str().unwrap().to_string();

    // Download: the file comes back over `files`, the result points at it.
    let frames = handle(
        &ctx,
        "rpc",
        Payload::Text(
            json!({
                "version": 2,
                "type": "request",
                "requestId": "att-download",
                "operation": "http.request",
                "payload": {
                    "method": "GET",
                    "path": format!("/v1/attachments/{attachment_id}"),
                    "body": null,
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        ),
    )
    .await;
    let rpc = frames
        .iter()
        .find(|(kind, _)| kind == "rpc")
        .and_then(|(_, payload)| payload.text())
        .expect("rpc frame");
    let rpc: Value = serde_json::from_str(rpc).unwrap();
    assert_eq!(rpc["result"]["status"], 200);
    assert!(rpc["result"]["body"].is_null());
    assert_eq!(rpc["result"]["file"]["size"], payload.len() as u64);
    let mut opens = 0;
    let mut binaries = 0;
    for (kind, payload) in &frames {
        if kind != "files" {
            continue;
        }
        match payload {
            Payload::Text(text) if text.contains("file-open") => opens += 1,
            Payload::Binary(_) => binaries += 1,
            _ => {}
        }
    }
    assert_eq!(opens, 1, "file-open must precede the chunks");
    assert_eq!(binaries, 1, "the whole file fits in one chunk here");

    // Delete removes the draft.
    let delete = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "att-delete",
                "operation": "http.request",
                "payload": {
                    "method": "DELETE",
                    "path": format!("/v1/attachments/{attachment_id}"),
                    "body": null,
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(delete["result"]["status"], 204);
    assert!(ctx.files.attachment(&attachment_id).is_none());
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn queue_routes_enqueue_edit_steer_reorder_and_cancel() {
    // Holding the thread lane forces `messages` posts onto the
    // queue (and keeps the worker parked before it can mark
    // anything running), so every assertion below is deterministic.
    let dir = scratch("rpc-queue");
    let agent = format!("agent-{}", new_uuid());
    let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
    conn.execute_batch(&format!(
        "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_agents VALUES ('{agent}', NULL, 'opencode/x', NULL, 0, \
             '{{\"id\":\"{agent}\"}}', 0);"
    ))
    .expect("seed queue fixture");
    let ctx = ctx_for(&dir);
    let _held_turn = try_acquire_thread_lane(&agent, &agent).expect("lane free");
    let rid = |label: &str| format!("queue-{label}-{}", new_uuid());
    let queue_path = format!("/v1/agents/{agent}/queue");

    // Busy turn: the post answers 202 queued at once, not after a turn.
    let posted = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &rid("post-a"),
                "POST",
                &format!("/v1/agents/{agent}/messages"),
                json!({"text": "first queued", "clientMessageId": "client-a"}),
            ),
        )
        .await,
    );
    assert_eq!(posted["result"]["status"], 202);
    assert_eq!(
        posted["result"]["body"]["deliveries"][0]["status"],
        "queued"
    );
    assert_eq!(posted["result"]["body"]["deliveries"][0]["position"], 1);
    let first_id = posted["result"]["body"]["deliveries"][0]["id"]
        .as_str()
        .expect("delivery id")
        .to_string();

    let snapshot = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(&rid("get"), "GET", &queue_path, Value::Null),
        )
        .await,
    );
    assert_eq!(snapshot["result"]["status"], 200);
    assert_eq!(snapshot["result"]["body"]["agentId"], agent);
    assert_eq!(snapshot["result"]["body"]["botId"], agent);
    let deliveries = snapshot["result"]["body"]["deliveries"]
        .as_array()
        .expect("deliveries array");
    assert_eq!(deliveries.len(), 1);
    assert_eq!(deliveries[0]["id"], first_id);
    assert_eq!(deliveries[0]["text"], "first queued");
    assert_eq!(deliveries[0]["status"], "queued");
    assert_eq!(deliveries[0]["recipientAgentId"], agent);
    assert_eq!(deliveries[0]["recipientBotId"], agent);
    assert_eq!(deliveries[0]["sender"], json!({"kind": "user"}));

    // queue/update rewrites the text.
    let updated = only_rpc_frame(
            &handle_text(
                &ctx,
                "rpc",
                &http_request(
                    &rid("update"),
                    "POST",
                    &format!("{queue_path}/update"),
                    json!({"deliveryId": first_id, "text": "edited text", "keepAttachmentIds": [], "attachmentDraftIds": []}),
                ),
            )
            .await,
        );
    assert_eq!(updated["result"]["status"], 204, "{updated}");

    // queue/edit: begin holds the entry, a stale editId is refused,
    // save applies the text and closes the session.
    let begun = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &rid("begin"),
                "POST",
                &format!("{queue_path}/edit"),
                json!({"action": "begin", "deliveryId": first_id, "editId": "edit-1"}),
            ),
        )
        .await,
    );
    assert_eq!(begun["result"]["status"], 200, "{begun}");
    assert_eq!(begun["result"]["body"]["deliveries"][0]["editing"], true);
    assert_eq!(
        begun["result"]["body"]["deliveries"][0]["text"],
        "edited text"
    );

    let stale = only_rpc_frame(
            &handle_text(
                &ctx,
                "rpc",
                &http_request(
                    &rid("stale"),
                    "POST",
                    &format!("{queue_path}/edit"),
                    json!({"action": "save", "deliveryId": first_id, "editId": "edit-other", "text": "nope", "keepAttachmentIds": [], "attachmentDraftIds": []}),
                ),
            )
            .await,
        );
    assert_eq!(stale["error"]["status"], 404, "{stale}");

    let saved = only_rpc_frame(
            &handle_text(
                &ctx,
                "rpc",
                &http_request(
                    &rid("save"),
                    "POST",
                    &format!("{queue_path}/edit"),
                    json!({"action": "save", "deliveryId": first_id, "editId": "edit-1", "text": "saved text", "keepAttachmentIds": [], "attachmentDraftIds": []}),
                ),
            )
            .await,
        );
    assert_eq!(saved["result"]["status"], 200, "{saved}");
    assert_eq!(
        saved["result"]["body"]["deliveries"][0]["text"],
        "saved text"
    );
    assert_eq!(
        saved["result"]["body"]["deliveries"][0].get("editing"),
        None
    );

    // A second message queues behind the first.
    let posted_b = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &rid("post-b"),
                "POST",
                &format!("/v1/agents/{agent}/messages"),
                json!({"text": "second queued"}),
            ),
        )
        .await,
    );
    assert_eq!(posted_b["result"]["body"]["deliveries"][0]["position"], 2);
    let second_id = posted_b["result"]["body"]["deliveries"][0]["id"]
        .as_str()
        .expect("delivery id")
        .to_string();

    // Steer pulls the second message to the front; reorder puts the
    // first back on top.
    let steered = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &rid("steer"),
                "POST",
                &format!("{queue_path}/steer"),
                json!({"deliveryId": second_id, "expectedTurnId": "turn-1"}),
            ),
        )
        .await,
    );
    assert_eq!(steered["result"]["status"], 204, "{steered}");
    let after_steer = openbot_queue::queue::snapshot(&agent).await;
    assert_eq!(after_steer["deliveries"][0]["id"], second_id);

    let reordered = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &rid("reorder"),
                "POST",
                &format!("{queue_path}/reorder"),
                json!({"deliveryIds": [first_id, second_id]}),
            ),
        )
        .await,
    );
    assert_eq!(reordered["result"]["status"], 204, "{reordered}");
    let after_reorder = openbot_queue::queue::snapshot(&agent).await;
    assert_eq!(after_reorder["deliveries"][0]["id"], first_id);
    assert_eq!(after_reorder["deliveries"][1]["id"], second_id);

    // Cancel removes the second; unknown ids are a 404, not a panic.
    let cancelled = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &rid("cancel"),
                "POST",
                &format!("{queue_path}/cancel"),
                json!({"deliveryId": second_id}),
            ),
        )
        .await,
    );
    assert_eq!(cancelled["result"]["status"], 204, "{cancelled}");
    let missing = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &rid("cancel-missing"),
                "POST",
                &format!("{queue_path}/cancel"),
                json!({"deliveryId": "no-such-delivery"}),
            ),
        )
        .await,
    );
    assert_eq!(missing["error"]["status"], 404, "{missing}");

    // The thread-queue projection lists the same delivery.
    let listed = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &rid("thread-list"),
                "POST",
                "/v1/agent-thread-queue/list",
                json!({"agentId": agent}),
            ),
        )
        .await,
    );
    assert_eq!(listed["result"]["status"], 200, "{listed}");
    assert_eq!(
        listed["result"]["body"]["threads"][0]["deliveries"]
            .as_array()
            .unwrap()
            .len(),
        1
    );

    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn provider_restart_hold_round_trip() {
    // queue-hold-v1: a provider restart holds the queue snapshot until
    // the app cancels it; an invalid provider ref is a 400, and the
    // capability is announced only because the source exists.
    let dir = scratch("rpc-queue-hold");
    let agent = format!("agent-{}", new_uuid());
    let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
    conn.execute_batch(&format!(
        "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_agents VALUES ('{agent}', NULL, 'opencode/x', NULL, 0, \
             '{{\"id\":\"{agent}\"}}', 0);"
    ))
    .expect("seed queue-hold fixture");
    let ctx = ctx_for(&dir);
    let _held_turn = try_acquire_thread_lane(&agent, &agent).expect("lane free");
    let rid = |label: &str| format!("queue-hold-{label}-{}", new_uuid());
    let queue_path = format!("/v1/agents/{agent}/queue");
    let restart_path = format!("/v1/agents/{agent}/providers/restart");
    let cancel_path = format!("/v1/agents/{agent}/providers/cancel-restart");

    // Busy turn: the post answers 202 queued at once.
    let posted = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &rid("post"),
                "POST",
                &format!("/v1/agents/{agent}/messages"),
                json!({"text": "held message"}),
            ),
        )
        .await,
    );
    assert_eq!(posted["result"]["status"], 202);
    assert_eq!(posted["result"]["body"]["deliveries"][0]["position"], 1);

    // No hold before any restart.
    let plain = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(&rid("plain"), "GET", &queue_path, Value::Null),
        )
        .await,
    );
    assert_eq!(plain["result"]["status"], 200, "{plain}");
    assert_eq!(plain["result"]["body"].get("hold"), None);

    // Restarting the provider holds the snapshot (and the position
    // from queue-window-v1 stays 1-based).
    let held = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &rid("restart"),
                "POST",
                &restart_path,
                json!({"provider": "opencode"}),
            ),
        )
        .await,
    );
    assert_eq!(held["result"]["status"], 200, "{held}");
    assert_eq!(
        held["result"]["body"]["hold"],
        json!({"reason": "provider-restart", "provider": "opencode"}),
        "{held}"
    );
    assert_eq!(held["result"]["body"]["deliveries"][0]["position"], 1);

    // The GET route reads the same hold.
    let reread = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(&rid("reread"), "GET", &queue_path, Value::Null),
        )
        .await,
    );
    assert_eq!(
        reread["result"]["body"]["hold"],
        json!({"reason": "provider-restart", "provider": "opencode"}),
        "{reread}"
    );

    // An invalid provider ref and a missing provider are 400s, and
    // neither disturbs the hold that is already set.
    let invalid = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &rid("invalid"),
                "POST",
                &restart_path,
                json!({"provider": "NOT A REF"}),
            ),
        )
        .await,
    );
    assert_eq!(invalid["error"]["status"], 400, "{invalid}");
    let missing = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(&rid("missing"), "POST", &restart_path, json!({})),
        )
        .await,
    );
    assert_eq!(missing["error"]["status"], 400, "{missing}");
    let undisturbed = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(&rid("undisturbed"), "GET", &queue_path, Value::Null),
        )
        .await,
    );
    assert_eq!(
        undisturbed["result"]["body"]["hold"]["provider"], "opencode",
        "{undisturbed}"
    );

    // Cancelling clears the hold; a second cancel is a no-op, not a 404.
    let cleared = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(&rid("cancel"), "POST", &cancel_path, json!({})),
        )
        .await,
    );
    assert_eq!(cleared["result"]["status"], 200, "{cleared}");
    assert_eq!(cleared["result"]["body"].get("hold"), None);
    let cleared_again = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(&rid("cancel-again"), "POST", &cancel_path, json!({})),
        )
        .await,
    );
    assert_eq!(cleared_again["result"]["status"], 200, "{cleared_again}");

    // The capability is announced.
    let compat = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("qh-cap", "GET", "/v1/compatibility", Value::Null),
        )
        .await,
    );
    let capabilities = compat["result"]["body"]["capabilities"]
        .as_array()
        .expect("capabilities array");
    assert!(
        capabilities
            .iter()
            .any(|capability| capability.as_str() == Some("queue-hold-v1")),
        "queue-hold-v1 must be announced: {capabilities:?}"
    );

    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn queued_turn_failure_reaches_app_and_leaves_no_running() {
    // P0.5/P0.6: a queued turn that fails must emit the sync path's
    // `error`/`turn_failed` frame to the app and must not leave a
    // `running` entry (or a claimed worker) wedging the queue. The
    // /nonexistent ACP command makes `send_chat` fail deterministically.
    let dir = scratch("rpc-queue-fail");
    let agent = format!("agent-{}", new_uuid());
    let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
    conn.execute_batch(&format!(
        "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_agents VALUES ('{agent}', NULL, 'opencode/x', NULL, 0, \
             '{{\"id\":\"{agent}\"}}', 0);"
    ))
    .expect("seed queue-fail fixture");
    let (events_tx, mut events_rx) = tokio::sync::broadcast::channel::<(String, String)>(512);
    let mut ctx = ctx_for(&dir);
    ctx.events = Some(events_tx);

    // The turn lock is FREE, so the post would run synchronously — but
    // enqueue directly and let the worker drain it, which is the path
    // under test. (The sync fast path is covered elsewhere.)
    let entry = match build_queued_entry(&ctx, &agent, &json!({"text": "will fail"})) {
        Ok(entry) => entry,
        Err(_) => panic!("queued entry must build"),
    };
    let entry_id = entry.id.clone();
    let entry_message_id = entry.message_id.clone();
    openbot_queue::queue::enqueue(&agent, entry)
        .await
        .expect("enqueue");
    ensure_queue_worker(&ctx, &agent).await;

    // Wait for the failure frame (or the queue to drain, whichever the
    // worker reaches first); the deadline keeps a wedged worker from
    // hanging the test instead of failing it.
    let mut error_frame: Option<Value> = None;
    let mut saw_turn_started: Option<String> = None;
    let deadline = tokio::time::Instant::now() + std::time::Duration::from_secs(30);
    loop {
        let remaining = deadline.saturating_duration_since(tokio::time::Instant::now());
        if remaining.is_zero() {
            break;
        }
        match tokio::time::timeout(remaining, events_rx.recv()).await {
            Ok(Ok((kind, text))) => {
                assert_eq!(kind, "events");
                let frame: Value = serde_json::from_str(&text).expect("event frame JSON");
                let payload = frame.get("payload").cloned().unwrap_or(Value::Null);
                if payload.get("type").and_then(Value::as_str) == Some("turn-started") {
                    saw_turn_started = payload
                        .get("turnId")
                        .and_then(Value::as_str)
                        .map(str::to_string);
                }
                if payload.get("type").and_then(Value::as_str) == Some("error") {
                    error_frame = Some(payload);
                    break;
                }
            }
            Ok(Err(tokio::sync::broadcast::error::RecvError::Lagged(_))) => continue,
            Ok(Err(_)) | Err(_) => break,
        }
    }
    let error = error_frame.expect("queued turn failure must reach the app as an error frame");
    assert_eq!(error["type"], "error");
    assert_eq!(error["code"], "turn_failed");
    assert_eq!(error["botId"], agent);
    let retry_turn_id = error["retry"]["turnId"]
        .as_str()
        .expect("retry.turnId")
        .to_string();
    assert!(
        !retry_turn_id.is_empty(),
        "retry.turnId must never be empty"
    );
    assert_eq!(error["retry"]["attempts"], 1);
    assert_eq!(error["retry"]["models"], json!([]));
    // The retry target is the turn the app saw start (its `turn-started`
    // id) when one was reported, else the entry receipt id — never an
    // invented empty string.
    if let Some(started) = saw_turn_started.as_deref() {
        assert_eq!(retry_turn_id, started);
    } else {
        assert_eq!(retry_turn_id, entry_message_id);
    }

    // Give the worker a moment to finish and release, then the snapshot
    // must show no `running` entry and no wedged worker.
    let drain_deadline = tokio::time::Instant::now() + std::time::Duration::from_secs(10);
    loop {
        let snapshot = openbot_queue::queue::snapshot(&agent).await;
        let deliveries = snapshot["deliveries"]
            .as_array()
            .cloned()
            .unwrap_or_default();
        let has_running = deliveries
            .iter()
            .any(|d| d.get("status").and_then(Value::as_str) == Some("running"));
        let has_entry = deliveries
            .iter()
            .any(|d| d.get("id").and_then(Value::as_str) == Some(entry_id.as_str()));
        if !has_running && !has_entry && !openbot_queue::queue::is_busy(&agent).await {
            break;
        }
        assert!(
            tokio::time::Instant::now() < drain_deadline,
            "queue wedged after failed turn: {snapshot}"
        );
        tokio::time::sleep(std::time::Duration::from_millis(25)).await;
    }
    let snapshot = openbot_queue::queue::snapshot(&agent).await;
    let deliveries = snapshot["deliveries"]
        .as_array()
        .cloned()
        .unwrap_or_default();
    assert!(
        deliveries
            .iter()
            .all(|d| d.get("status").and_then(Value::as_str) != Some("running")),
        "no running entry may survive a failed queued turn: {snapshot}"
    );
    assert!(
        !openbot_queue::queue::is_busy(&agent).await,
        "worker slot must be free"
    );

    // The queue accepts new work afterwards (the slot is not wedged):
    // a fresh entry can be claimed and drained (and also fails fast).
    let second = match build_queued_entry(&ctx, &agent, &json!({"text": "second will fail"})) {
        Ok(entry) => entry,
        Err(_) => panic!("second entry must build"),
    };
    openbot_queue::queue::enqueue(&agent, second)
        .await
        .expect("enqueue");
    ensure_queue_worker(&ctx, &agent).await;
    // Wait until the worker has claimed the slot before polling
    // `is_busy`, so the not-yet-spawned window cannot read as idle.
    let claim_deadline = tokio::time::Instant::now() + std::time::Duration::from_secs(10);
    loop {
        match openbot_queue::queue::snapshot(&agent).await["deliveries"]
            .as_array()
            .cloned()
            .unwrap_or_default()
            .iter()
            .find(|d| d.get("status").and_then(Value::as_str) == Some("running"))
        {
            Some(_) => break,
            None => {
                assert!(
                    tokio::time::Instant::now() < claim_deadline,
                    "second entry never claimed by a worker"
                );
                // The first turn may already have failed and drained
                // before we observed `running`; accept idle-snapshot
                // once the entry is gone and the queue is not busy.
                let snap = openbot_queue::queue::snapshot(&agent).await;
                let gone = snap["deliveries"]
                    .as_array()
                    .cloned()
                    .unwrap_or_default()
                    .iter()
                    .all(|d| d.get("status").and_then(Value::as_str) != Some("running"));
                if gone && !openbot_queue::queue::is_busy(&agent).await {
                    break;
                }
                tokio::time::sleep(std::time::Duration::from_millis(25)).await;
            }
        }
    }
    let drain2 = tokio::time::Instant::now() + std::time::Duration::from_secs(10);
    loop {
        if !openbot_queue::queue::is_busy(&agent).await {
            break;
        }
        assert!(tokio::time::Instant::now() < drain2, "second drain wedged");
        tokio::time::sleep(std::time::Duration::from_millis(25)).await;
    }
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn events_and_files_channels_never_panic() {
    let dir = scratch("rpc-channels");
    let ctx = ctx_for(&dir);
    // events: a valid control frame is accepted, garbage is ignored.
    let control = json!({
        "version": 2,
        "type": "event-control",
        "control": {"type": "runtime-snapshot-request"},
    });
    let direct = handle_text(&ctx, "events", &control.to_string()).await;
    assert_eq!(direct.len(), 1);
    let mut live = ctx.clone();
    let (tx, mut rx) = tokio::sync::broadcast::channel(4);
    live.events = Some(tx);
    let frames = handle_text(&live, "events", &control.to_string()).await;
    assert!(frames.is_empty());
    let (channel, text) = rx.try_recv().unwrap();
    assert_eq!(channel, "events");
    let event: Value = serde_json::from_str(&text).unwrap();
    assert_eq!(event["payload"]["type"], "runtime-snapshot");
    assert!(rx.try_recv().is_err());
    let _ = handle_text(&ctx, "events", "garbage").await;
    // files: open/ack/complete controls, then a bogus type.
    let open = json!({"version": 2, "type": "file-open", "transferId": "t1", "name": "a.txt", "size": 3, "mimeType": "text/plain", "sha256": "0".repeat(64)});
    let frames = handle_text(&ctx, "files", &open.to_string()).await;
    assert!(frames.iter().all(|(kind, _)| kind == "files"));
    let _ = handle_text(&ctx, "files", "garbage").await;
    // desktop: unsupported close is answered only when a stream id exists.
    let _ = handle_text(&ctx, "desktop", "garbage").await;
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn agents_usage_answers_empty_limits() {
    let dir = scratch("rpc-usage");
    let ctx = ctx_for(&dir);

    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("usage-1", "GET", "/v1/agents/usage", Value::Null),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 200);
    assert_eq!(frame["result"]["body"]["limits"], json!([]));

    // Scoped per-agent usage exists in the current contract
    // (`scopedUsageRoute`) with the same shape.
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("usage-2", "GET", "/v1/agents/agent-1/usage", Value::Null),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 200);
    assert_eq!(frame["result"]["body"]["limits"], json!([]));
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn machine_metrics_are_counts_with_percent_in_range() {
    let dir = scratch("rpc-metrics");
    let ctx = ctx_for(&dir);
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "metrics-1",
                "POST",
                "/v1/admin/host/machine/metrics",
                json!({}),
            ),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 200);
    let body = &frame["result"]["body"];
    // Exact machine-resources-v1 codec keys, no extras (serde_json
    // without preserve_order sorts object keys, so compare sorted).
    let mut keys: Vec<&str> = body
        .as_object()
        .expect("metrics body is an object")
        .keys()
        .map(String::as_str)
        .collect();
    keys.sort_unstable();
    assert_eq!(
        keys,
        [
            "checkedAt",
            "cpuMillicores",
            "cpuPercent",
            "diskFreeBytes",
            "diskTotalBytes",
            "diskUsedBytes",
            "memoryAvailableBytes",
            "memoryTotalBytes",
        ]
    );

    // Nullable counts: null or a non-negative integer.
    for key in [
        "diskUsedBytes",
        "diskFreeBytes",
        "diskTotalBytes",
        "memoryAvailableBytes",
        "memoryTotalBytes",
    ] {
        let value = &body[key];
        assert!(
            value.is_null() || value.as_u64().is_some(),
            "{key} must be null or a count, got {value}"
        );
    }
    // CPU percent is an integer count within 0..=100 (or null).
    if let Some(percent) = body["cpuPercent"].as_u64() {
        assert!(percent <= 100, "cpuPercent out of range: {percent}");
    } else {
        assert!(body["cpuPercent"].is_null());
    }
    // cpuMillicores is the core capacity: a positive multiple of 1000.
    let millicores = body["cpuMillicores"].as_u64().expect("cpuMillicores count");
    assert!(millicores >= 1000 && millicores % 1000 == 0);

    // Memory/disk usage percents derived the way the app derives them
    // (`machineMetricRatio`) must stay within 0..=100.
    if let (Some(total), Some(available)) = (
        body["memoryTotalBytes"].as_u64(),
        body["memoryAvailableBytes"].as_u64(),
    ) {
        assert!(total > 0 && available <= total);
        let percent = (total - available) * 100 / total;
        assert!(percent <= 100);
    }
    if let (Some(used), Some(free)) = (
        body["diskUsedBytes"].as_u64(),
        body["diskFreeBytes"].as_u64(),
    ) {
        assert!(used + free > 0);
        assert!(used * 100 / (used + free) <= 100);
    }

    let checked_at = body["checkedAt"].as_str().expect("checkedAt string");
    assert!(!checked_at.is_empty() && checked_at.len() <= 64);
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn host_timezone_reads_and_refuses_writes_without_opt_in() {
    let dir = scratch("rpc-timezone");
    let ctx = ctx_for(&dir);

    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("tz-1", "GET", "/v1/admin/host/timezone", Value::Null),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 200);
    let body = &frame["result"]["body"];
    let system = body["systemTimezone"]
        .as_str()
        .expect("systemTimezone string");
    assert!(!system.is_empty() && system.len() <= 128);
    assert!(
        body["timezone"].is_null() || body["timezone"].as_str().is_some(),
        "timezone must be null or a zone name"
    );

    // An unknown zone is invalid regardless of the write opt-in.
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "tz-2",
                "POST",
                "/v1/admin/host/timezone/update",
                json!({"timezone": "Mars/Olympus_Mons"}),
            ),
        )
        .await,
    );
    assert_eq!(frame["error"]["code"], "invalid_request");
    assert_eq!(frame["error"]["status"], 400);

    // A valid zone needs OPENBOT_HEADLESS_ALLOW_HOST_WRITES=1; without
    // it the system must not be touched (501). Skipped when opted in,
    // because then the handler would really rewrite the symlink.
    if std::env::var("OPENBOT_HEADLESS_ALLOW_HOST_WRITES")
        .ok()
        .as_deref()
        != Some("1")
    {
        let frame = only_rpc_frame(
            &handle_text(
                &ctx,
                "rpc",
                &http_request(
                    "tz-3",
                    "POST",
                    "/v1/admin/host/timezone/update",
                    json!({"timezone": "UTC"}),
                ),
            )
            .await,
        );
        assert_eq!(frame["error"]["status"], 501);
    }
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn fast_mode_models_route_returns_an_empty_list() {
    // `agent-fast-mode-v1` is announced, so its models route must answer.
    // The ACP cache carries no `fastServiceTier`, so the honest shape is
    // an empty list; the codec accepts `{models: list(fastModel, 1000)}`
    // with zero entries.
    let dir = scratch("rpc-fast-mode-models");
    let ctx = ctx_for(&dir);

    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("fm-1", "POST", "/v1/agent-fast-mode/models", json!({})),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 200, "{frame}");
    let body = frame["result"]["body"].as_object().expect("object body");
    assert_eq!(body.len(), 1, "only the models key: {body:?}");
    assert_eq!(body["models"], json!([]));

    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("fm-2", "GET", "/v1/agent-fast-mode/models", Value::Null),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 200, "{frame}");
    assert_eq!(frame["result"]["body"], json!({"models": []}));

    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn cache_settings_routes_round_trip_and_reject_bad_values() {
    let dir = scratch("rpc-cache-settings");
    let ctx = ctx_for(&dir);
    let post = |ctx: &Ctx, rid: &str, path: &str, body: Value| {
        let ctx = ctx.clone();
        let request = http_request(rid, "POST", path, body);
        async move { handle_text(&ctx, "rpc", &request).await }
    };

    // These settings round-trip but must stay unannounced until consumed.
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("cs-cap", "GET", "/v1/compatibility", Value::Null),
        )
        .await,
    );
    let caps = frame["result"]["body"]["capabilities"]
        .as_array()
        .expect("capabilities");
    for cap in [
        "prompt-cache-ttl-v1",
        "prompt-cache-ttl-pi-v1",
        "context-compaction-sizes-v1",
        "claude-compact-window-v1",
        "cache-expiry-compaction-v1",
    ] {
        assert!(!caps.iter().any(|c| c == cap), "premature capability {cap}");
    }

    // Defaults on read.
    let frame =
        only_rpc_frame(&post(&ctx, "cs-1", "/v1/admin/host/prompt-cache-ttl", json!({})).await);
    assert_eq!(frame["result"]["status"], 200);
    assert_eq!(frame["result"]["body"], json!({"ttl": "5m"}));
    let frame = only_rpc_frame(
        &post(
            &ctx,
            "cs-2",
            "/v1/admin/host/claude-compact-window",
            json!({}),
        )
        .await,
    );
    assert_eq!(frame["result"]["body"], json!({"tokens": 200_000}));
    let frame = only_rpc_frame(
        &post(
            &ctx,
            "cs-3",
            "/v1/admin/host/cache-expiry-compaction",
            json!({}),
        )
        .await,
    );
    assert_eq!(frame["result"]["body"], json!({"enabled": true}));

    // Update + read back each block.
    let frame = only_rpc_frame(
        &post(
            &ctx,
            "cs-4",
            "/v1/admin/host/prompt-cache-ttl/update",
            json!({"ttl": "1h"}),
        )
        .await,
    );
    assert_eq!(frame["result"]["body"], json!({"ttl": "1h"}));
    let frame =
        only_rpc_frame(&post(&ctx, "cs-5", "/v1/admin/host/prompt-cache-ttl", json!({})).await);
    assert_eq!(frame["result"]["body"], json!({"ttl": "1h"}));

    let frame = only_rpc_frame(
        &post(
            &ctx,
            "cs-6",
            "/v1/admin/host/claude-compact-window/update",
            json!({"tokens": 600_000}),
        )
        .await,
    );
    assert_eq!(frame["result"]["body"], json!({"tokens": 600_000}));
    let frame = only_rpc_frame(
        &post(
            &ctx,
            "cs-7",
            "/v1/admin/host/cache-expiry-compaction/update",
            json!({"enabled": false}),
        )
        .await,
    );
    assert_eq!(frame["result"]["body"], json!({"enabled": false}));

    let frame = only_rpc_frame(
        &post(
            &ctx,
            "cs-8",
            "/v1/admin/host/context-compaction-sizes/update",
            json!({"provider": "opencode", "tokens": null}),
        )
        .await,
    );
    let body = &frame["result"]["body"];
    let opencode = body["sizes"]
        .as_array()
        .expect("sizes")
        .iter()
        .find(|entry| entry["provider"] == "opencode")
        .expect("opencode size");
    assert_eq!(opencode["tokens"], Value::Null);
    // The sizes snapshot mirrors the stored claude window.
    let claude = body["sizes"]
        .as_array()
        .expect("sizes")
        .iter()
        .find(|entry| entry["provider"] == "claude")
        .expect("claude size");
    assert_eq!(claude["tokens"], 600_000);

    // Values outside the codecs are 400 invalid_request.
    for (rid, path, body) in [
        (
            "cs-bad-ttl",
            "/v1/admin/host/prompt-cache-ttl/update",
            json!({"ttl": "30m"}),
        ),
        (
            "cs-bad-size",
            "/v1/admin/host/context-compaction-sizes/update",
            json!({"provider": "bogus", "tokens": 200_000}),
        ),
        (
            "cs-bad-window",
            "/v1/admin/host/claude-compact-window/update",
            json!({"tokens": 1000}),
        ),
        (
            "cs-bad-expiry",
            "/v1/admin/host/cache-expiry-compaction/update",
            json!({"enabled": "true"}),
        ),
    ] {
        let frame = only_rpc_frame(&post(&ctx, rid, path, body).await);
        assert_eq!(frame["error"]["code"], "invalid_request", "{path}");
        assert_eq!(frame["error"]["status"], 400, "{path}");
    }
}

#[tokio::test]
async fn session_settings_routes_read_set_reset() {
    let dir = scratch("rpc-session-settings");
    session_settings_fixture_db(&dir);
    let ctx = ctx_for(&dir);
    let read =
        |id: &str, body: Value| http_request(id, "POST", "/v1/admin/agents/session-settings", body);

    // Read returns the codec response shape (no live ACP session here, so
    // the options snapshot is empty and there are no overrides yet).
    let frame = only_rpc_frame(
        &handle_text(&ctx, "rpc", &read("ss-1", json!({"agentId": "agent-1"}))).await,
    );
    assert_eq!(frame["result"]["status"], 200, "{frame}");
    let body = &frame["result"]["body"];
    assert_eq!(body["agentId"], "agent-1");
    assert_eq!(body["providerIdentity"], "opencode");
    assert_eq!(body["pending"], false);
    assert_eq!(body["overrides"], json!({}));
    assert_eq!(body["options"], json!([]));

    // Unknown agent is a 404.
    let frame =
        only_rpc_frame(&handle_text(&ctx, "rpc", &read("ss-2", json!({"agentId": "ghost"}))).await);
    assert_eq!(frame["error"]["status"], 404, "{frame}");

    // Set of an unknown setting id is a 400 (codec/Bun
    // sessionSettingUnavailable); the value is not persisted.
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "ss-3",
                "POST",
                "/v1/admin/agents/session-settings/set",
                json!({"agentId": "agent-1", "settingId": "nope", "value": true}),
            ),
        )
        .await,
    );
    assert_eq!(frame["error"]["status"], 400, "{frame}");
    assert!(agent_session_setting_overrides(&ctx, "agent-1")
        .as_object()
        .unwrap()
        .is_empty());

    // Bad value shapes are rejected before touching storage.
    for bad in [json!(null), json!(42), json!([true])] {
        let frame = only_rpc_frame(
            &handle_text(
                &ctx,
                "rpc",
                &http_request(
                    "ss-4",
                    "POST",
                    "/v1/admin/agents/session-settings/set",
                    json!({"agentId": "agent-1", "settingId": "verbose", "value": bad}),
                ),
            )
            .await,
        );
        assert_eq!(frame["error"]["status"], 400, "{frame}");
    }

    // Reset of an unknown id is a no-op success (Bun deletes blindly) and
    // the answer re-reads the (still empty) snapshot.
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "ss-5",
                "POST",
                "/v1/admin/agents/session-settings/reset",
                json!({"agentId": "agent-1", "settingId": "nope"}),
            ),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 200, "{frame}");
    assert_eq!(frame["result"]["body"]["pending"], false);

    // Compatibility now advertises the capability.
    let compat = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("ss-6", "GET", "/v1/compatibility", Value::Null),
        )
        .await,
    );
    let caps: Vec<&str> = compat["result"]["body"]["capabilities"]
        .as_array()
        .unwrap()
        .iter()
        .filter_map(Value::as_str)
        .collect();
    assert!(caps.contains(&"agent-session-settings-v1"), "{caps:?}");

    let _ = std::fs::remove_dir_all(&dir);
}
