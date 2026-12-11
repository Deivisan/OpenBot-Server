//! RPC tests, part 3 of 3 (moved verbatim from `rpc.rs`; CR-004 module split).

use super::tests_common::*;
use super::*;

#[test]
fn session_settings_overrides_persist_and_corrupt_defaults() {
    let dir = scratch("rpc-session-overrides");
    let ctx = ctx_for(&dir);

    // Missing file reads as empty overrides.
    assert_eq!(agent_session_setting_overrides(&ctx, "agent-1"), json!({}));

    let mut all = serde_json::Map::new();
    all.insert(
        "agent-1".to_string(),
        json!({"verbose": true, "theme": "dark"}),
    );
    if save_session_setting_overrides(&ctx, &all).is_err() {
        panic!("save overrides failed");
    }
    assert_eq!(
        agent_session_setting_overrides(&ctx, "agent-1"),
        json!({"verbose": true, "theme": "dark"})
    );
    assert_eq!(agent_session_setting_overrides(&ctx, "other"), json!({}));

    // The file lives under settings/ and is owner-only.
    let path = session_settings_path(&ctx);
    assert!(path.ends_with("session-settings.json"), "{path:?}");
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let mode = std::fs::metadata(&path)
            .expect("metadata")
            .permissions()
            .mode();
        assert_eq!(mode & 0o777, 0o600, "session-settings.json must be 0600");
    }

    // A corrupt file falls back to defaults instead of erroring.
    std::fs::write(&path, "{not json").expect("corrupt fixture");
    assert_eq!(agent_session_setting_overrides(&ctx, "agent-1"), json!({}));

    let _ = std::fs::remove_dir_all(&dir);
}

/// Contract test for the routes that complete `message-delete-v1` and
/// `message-pins-v1`: a task-scoped delete refuses a message that is not
/// in the task's thread, `read-thread` answers the codec shape, and a
/// channel delete never claims success for a store this host does not have.
#[tokio::test]
async fn task_delete_and_thread_read_shapes() {
    let dir = scratch("rpc-task-delete");
    let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
    conn.execute_batch(
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
             title TEXT NOT NULL, active_turn_id TEXT, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_thread_messages (thread_id TEXT NOT NULL, message_id TEXT NOT NULL, \
             turn_id TEXT, author TEXT NOT NULL, status TEXT NOT NULL, item_type TEXT, \
             created_at TEXT NOT NULL, ordinal INTEGER NOT NULL, message_json TEXT NOT NULL, \
             last_event_sequence INTEGER NOT NULL, group_start TEXT, group_first INTEGER, \
             group_id TEXT, turn_rank INTEGER, PRIMARY KEY(thread_id, message_id));\
             INSERT INTO projection_threads VALUES ('openbot-thread-1','agent-1','Chat',NULL,\
             '2026-01-01T00:00:00.000Z','2026-01-02T00:00:00.000Z',0);\
             INSERT INTO projection_agents VALUES ('agent-1','openbot-thread-1','opencode/x',\
             '2026-01-01T00:00:00.000Z',0,'{\"id\":\"agent-1\",\"threadId\":\"openbot-thread-1\"}',0);\
             INSERT INTO projection_thread_messages VALUES ('openbot-thread-1','m-1',NULL,'user',\
             'completed',NULL,'2026-01-01T00:00:00.000Z',1,\
             '{\"id\":\"m-1\",\"text\":\"hi\",\"author\":\"user\",\"createdAt\":\"2026-01-01T00:00:00.000Z\",\"status\":\"completed\"}',\
             0,NULL,NULL,NULL,NULL);",
        )
        .expect("seed task fixture");
    let ctx = ctx_for(&dir);

    // A task id that is not this agent's thread: refuse, touch nothing.
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dt-1",
                "POST",
                "/v1/messages/delete-task",
                json!({"agentId": "agent-1", "taskId": "no-such-task", "messageId": "m-1"}),
            ),
        )
        .await,
    );
    assert_eq!(frame["error"]["code"], "not_found", "{frame}");

    // read-thread: codec shape, anchored on the message.
    let frame = only_rpc_frame(
            &handle_text(
                &ctx,
                "rpc",
                &http_request(
                    "rt-1",
                    "POST",
                    "/v1/message-pins/read-thread",
                    json!({"agentId": "agent-1", "taskId": "openbot-thread-1", "messageId": "m-1", "limit": 20}),
                ),
            )
            .await,
        );
    assert_eq!(frame["result"]["status"], 200, "{frame}");
    assert!(
        frame["result"]["body"]["conversation"].is_object(),
        "{frame}"
    );
    assert!(frame["result"]["body"]["hasOlder"].is_boolean(), "{frame}");
    assert!(frame["result"]["body"]["hasNewer"].is_boolean(), "{frame}");

    // No channel store here: 404, never a hollow 200.
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "cd-1",
                "POST",
                "/v1/channels/messages/delete",
                json!({"channelId": "c-1", "messageId": "m-1"}),
            ),
        )
        .await,
    );
    assert_eq!(frame["error"]["code"], "not_found", "{frame}");

    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn channels_list_counts_unread_tasks_and_previews() {
    let dir = scratch("rpc-channels-list");
    let ctx = ctx_for(&dir);

    // No channel tables at all: an empty list, never an error.
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("ch-0", "GET", "/v1/channels", json!(null)),
        )
        .await,
    );
    assert_eq!(frame["result"]["body"], json!([]), "{frame}");

    let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
    conn.execute_batch(
            "CREATE TABLE projection_channels (channel_id TEXT PRIMARY KEY, channel_json TEXT NOT NULL);\
             CREATE TABLE projection_channel_messages (channel_id TEXT NOT NULL, message_id TEXT NOT NULL, \
             sequence INTEGER NOT NULL, message_json TEXT NOT NULL, PRIMARY KEY(channel_id, message_id));\
             CREATE TABLE projection_channel_tasks (task_id TEXT PRIMARY KEY, channel_id TEXT NOT NULL, \
             task_json TEXT NOT NULL);\
             CREATE TABLE projection_channel_reads (channel_id TEXT NOT NULL, member_id TEXT NOT NULL, \
             through_sequence INTEGER NOT NULL, PRIMARY KEY(channel_id, member_id));\
             INSERT INTO projection_channels VALUES ('c-1','{\"id\":\"c-1\",\"name\":\"General\",\"title\":\"General chat\",\"instructions\":\"\",\"members\":[{\"agentId\":\"agent-1\"},{\"agentId\":\"agent-2\"}],\"leadAgentId\":\"agent-1\",\"archived\":false,\"revision\":3,\"createdAt\":\"2026-01-01T00:00:00Z\"}'),\
             ('c-2','{\"id\":\"c-2\",\"name\":\"Quiet\",\"title\":\"\",\"instructions\":\"\",\"members\":[{\"agentId\":\"agent-1\"}],\"leadAgentId\":null,\"archived\":false,\"revision\":1,\"createdAt\":\"2026-01-01T00:00:00Z\"}'),\
             ('c-3','{\"id\":\"c-3\",\"name\":\"Solo\",\"title\":\"\",\"instructions\":\"\",\"members\":[{\"agentId\":\"agent-1\"}],\"leadAgentId\":null,\"archived\":false,\"revision\":1,\"createdAt\":\"2026-01-01T00:00:00Z\"}');\
             INSERT INTO projection_channel_messages VALUES \
             ('c-1','m1',1,'{\"id\":\"m1\",\"channelId\":\"c-1\",\"sequence\":1,\"author\":{\"kind\":\"agent\",\"id\":\"agent-1\",\"name\":\"A1\"},\"taskId\":null,\"superseded\":false,\"message\":{\"id\":\"m1\",\"author\":\"agent-1\",\"text\":\"first\",\"createdAt\":\"2026-01-01T00:00:00Z\",\"status\":\"completed\"}}'),\
             ('c-1','m2',2,'{\"id\":\"m2\",\"channelId\":\"c-1\",\"sequence\":2,\"author\":{\"kind\":\"member\",\"id\":\"owner-1\",\"name\":\"Owner\"},\"taskId\":null,\"superseded\":false,\"message\":{\"id\":\"m2\",\"author\":\"owner-1\",\"text\":\"mine\",\"createdAt\":\"2026-01-01T00:01:00Z\",\"status\":\"completed\"}}'),\
             ('c-1','m3',3,'{\"id\":\"m3\",\"channelId\":\"c-1\",\"sequence\":3,\"author\":{\"kind\":\"agent\",\"id\":\"agent-1\",\"name\":\"A1\"},\"taskId\":null,\"superseded\":false,\"message\":{\"id\":\"m3\",\"author\":\"agent-1\",\"text\":\"thinking\",\"createdAt\":\"2026-01-01T00:02:00Z\",\"status\":\"completed\",\"itemType\":\"commentary\"}}'),\
             ('c-1','m4',4,'{\"id\":\"m4\",\"channelId\":\"c-1\",\"sequence\":4,\"author\":{\"kind\":\"agent\",\"id\":\"agent-2\",\"name\":\"A2\"},\"taskId\":null,\"superseded\":false,\"message\":{\"id\":\"m4\",\"author\":\"agent-2\",\"text\":\"latest news\",\"createdAt\":\"2026-01-02T00:00:00Z\",\"status\":\"completed\"}}'),\
             ('c-1','m5',5,'{\"id\":\"m5\",\"channelId\":\"c-1\",\"sequence\":5,\"author\":{\"kind\":\"agent\",\"id\":\"agent-2\",\"name\":\"A2\"},\"taskId\":null,\"superseded\":false,\"message\":{\"id\":\"m5\",\"author\":\"agent-2\",\"text\":\"plan text\",\"createdAt\":\"2026-01-02T00:01:00Z\",\"status\":\"completed\",\"itemType\":\"plan\"}}'),\
             ('c-3','m6',1,'{\"id\":\"m6\",\"channelId\":\"c-3\",\"sequence\":1,\"author\":{\"kind\":\"member\",\"id\":\"owner-1\",\"name\":\"Owner\"},\"taskId\":null,\"superseded\":false,\"message\":{\"id\":\"m6\",\"author\":\"owner-1\",\"text\":\"own post\",\"createdAt\":\"2026-01-02T00:00:00Z\",\"status\":\"completed\"}}');\
             INSERT INTO projection_channel_reads VALUES ('c-1','owner-1',1);\
             INSERT INTO projection_channel_tasks VALUES \
             ('t1','c-1','{\"id\":\"t1\",\"channelId\":\"c-1\",\"state\":\"running\"}'),\
             ('t2','c-1','{\"id\":\"t2\",\"channelId\":\"c-1\",\"state\":\"queued\"}'),\
             ('t3','c-1','{\"id\":\"t3\",\"channelId\":\"c-1\",\"state\":\"completed\"}');",
        )
        .expect("seed channel fixture");

    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("ch-1", "GET", "/v1/channels", json!(null)),
        )
        .await,
    );
    let list = frame["result"]["body"]
        .as_array()
        .cloned()
        .unwrap_or_default();
    assert_eq!(list.len(), 3, "{frame}");
    // c-1: m1 is behind the cursor, m2 is the owner's own message, m3 is
    // commentary and m5 is a plan — only m4 counts as unread, and the
    // plan is not the preview either. Only the running task counts.
    assert_eq!(list[0]["id"], "c-1", "{frame}");
    assert_eq!(list[0]["unreadCount"], 1, "{frame}");
    assert_eq!(list[0]["activeTasks"], 1, "{frame}");
    assert_eq!(
        list[0]["lastMessage"],
        json!({"authorName": "A2", "text": "latest news", "at": "2026-01-02T00:00:00Z"}),
        "{frame}"
    );
    assert_eq!(list[0]["name"], "General", "{frame}");
    assert_eq!(list[0]["leadAgentId"], "agent-1", "{frame}");
    assert_eq!(list[0]["revision"], 3, "{frame}");
    // c-2: no messages, reads, or tasks — honest zeros.
    assert_eq!(list[1]["id"], "c-2", "{frame}");
    assert_eq!(list[1]["unreadCount"], 0, "{frame}");
    assert_eq!(list[1]["activeTasks"], 0, "{frame}");
    assert!(list[1]["lastMessage"].is_null(), "{frame}");
    // c-3: never read, and the only message is the owner's own post —
    // no unread badge, but the preview still shows it.
    assert_eq!(list[2]["id"], "c-3", "{frame}");
    assert_eq!(list[2]["unreadCount"], 0, "{frame}");
    assert_eq!(
        list[2]["lastMessage"],
        json!({"authorName": "Owner", "text": "own post", "at": "2026-01-02T00:00:00Z"}),
        "{frame}"
    );

    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn host_update_status_reports_the_contract_shape() {
    let dir = scratch("rpc-host-update-status");
    let ctx = ctx_for(&dir);
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("hu-1", "POST", "/v1/admin/host/update/status", json!({})),
        )
        .await,
    );
    let body = &frame["result"]["body"];
    // The phase depends on whether a release poll has run; the shape
    // does not: exactly the nine contract keys, with the no-self-update
    // policy constant.
    assert_eq!(body["currentVersion"], env!("CARGO_PKG_VERSION"), "{frame}");
    assert!(
        body["availableVersion"].is_null() || body["availableVersion"].is_string(),
        "{frame}"
    );
    assert!(body["progress"].is_null(), "{frame}");
    assert!(
        body["errorCode"].is_null() || body["errorCode"].is_string(),
        "{frame}"
    );
    assert_eq!(body["remoteUpdates"], "disabled", "{frame}");
    assert_eq!(body["autoDownload"], false, "{frame}");
    assert_eq!(body["autoInstall"], false, "{frame}");
    assert!(body["restart"].is_null(), "{frame}");
    assert!(
        [
            "idle",
            "checking",
            "available",
            "downloading",
            "ready",
            "installing",
            "up-to-date",
            "error",
            "unsupported",
        ]
        .contains(&body["phase"].as_str().unwrap_or("")),
        "{frame}"
    );

    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn host_update_settings_start_cancel_member_and_release() {
    let dir = scratch("rpc-host-update-ha3");
    let ctx = ctx_for(&dir);

    // Settings: an empty body reads the snapshot with the defaults.
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("hu-2", "POST", "/v1/admin/host/update/settings", json!({})),
        )
        .await,
    );
    let body = &frame["result"]["body"];
    assert_eq!(body["autoDownload"], false, "{frame}");
    assert_eq!(body["autoInstall"], false, "{frame}");
    assert_eq!(body["remoteUpdates"], "disabled", "{frame}");

    // Settings: storing one preference keeps the other at its
    // default, and the stored value is what status reports after.
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "hu-3",
                "POST",
                "/v1/admin/host/update/settings",
                json!({"autoDownload": true}),
            ),
        )
        .await,
    );
    assert_eq!(frame["result"]["body"]["autoDownload"], true, "{frame}");
    assert_eq!(frame["result"]["body"]["autoInstall"], false, "{frame}");
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "hu-4",
                "POST",
                "/v1/admin/host/update/settings",
                json!({"autoInstall": true, "autoDownload": false}),
            ),
        )
        .await,
    );
    assert_eq!(frame["result"]["body"]["autoDownload"], false, "{frame}");
    assert_eq!(frame["result"]["body"]["autoInstall"], true, "{frame}");

    // Settings: a non-boolean preference and a non-object body are 400s.
    for (request_id, body) in [
        ("hu-5", json!({"autoDownload": "yes"})),
        ("hu-6", json!("x")),
    ] {
        let frame = only_rpc_frame(
            &handle_text(
                &ctx,
                "rpc",
                &http_request(request_id, "POST", "/v1/admin/host/update/settings", body),
            )
            .await,
        );
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");
    }

    // Start/cancel (admin and member) are honest 400s: remote
    // updates are disabled, so there is never anything to start or
    // cancel. The service check comes before body parsing, so even
    // a malformed start body gets the disabled error.
    for (request_id, path, body) in [
        (
            "hu-7",
            "/v1/admin/host/update/start",
            json!({"restart": "when-idle"}),
        ),
        ("hu-8", "/v1/admin/host/update/start", json!({})),
        ("hu-9", "/v1/admin/host/update/cancel", json!({})),
        ("hu-10", "/v1/host/update/start", json!({})),
    ] {
        let frame = only_rpc_frame(
            &handle_text(&ctx, "rpc", &http_request(request_id, "POST", path, body)).await,
        );
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        assert!(
            frame["error"]["message"]
                .as_str()
                .unwrap_or("")
                .contains("disabled"),
            "{frame}"
        );
    }

    // Member status mirrors the admin snapshot (same nine keys, same
    // stored preferences).
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("hu-11", "POST", "/v1/host/update/status", json!({})),
        )
        .await,
    );
    let body = &frame["result"]["body"];
    assert_eq!(body["remoteUpdates"], "disabled", "{frame}");
    assert_eq!(body["autoDownload"], false, "{frame}");
    assert_eq!(body["autoInstall"], true, "{frame}");
    assert!(body["restart"].is_null(), "{frame}");

    // Release status: the release snapshot — current + latest known,
    // the phase in the release set, and the host-manager method.
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("hu-12", "POST", "/v1/host/release/status", json!({})),
        )
        .await,
    );
    let body = &frame["result"]["body"];
    assert_eq!(body["currentVersion"], env!("CARGO_PKG_VERSION"), "{frame}");
    assert!(
        body["latestVersion"].is_null() || body["latestVersion"].is_string(),
        "{frame}"
    );
    assert!(
        [
            "idle",
            "checking",
            "available",
            "up-to-date",
            "error",
            "unavailable"
        ]
        .contains(&body["phase"].as_str().unwrap_or("")),
        "{frame}"
    );
    assert_eq!(body["method"], "host-manager", "{frame}");

    let _ = std::fs::remove_dir_all(&dir);
}

/// The queued-turn deadline must report instead of wedging. A turn that
/// never got the turn lock (another turn is holding it) expires without a
/// prompt ever starting, and the helper answers promptly; before the fix
/// this path dropped the future, which released the lock while the ACP
/// prompt behind it was still running.
#[tokio::test]
async fn queued_turn_deadline_reports_a_turn_blocked_on_the_lock() {
    let dir = scratch("rpc-queued-deadline");
    let ctx = ctx_for(&dir);
    let held = try_acquire_thread_lane("agent-deadline", "agent-deadline").expect("lane free");
    let outcome = tokio::time::timeout(
        std::time::Duration::from_secs(5),
        run_queued_turn(&ctx, "agent-deadline", &json!({"text": "hi"}), Some(0), 0),
    )
    .await
    .expect("the deadline path must not hang");
    assert!(
        matches!(outcome, QueuedTurn::TimedOut),
        "an expired deadline must be reported"
    );
    drop(held);
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn sidebar_layout_read_returns_the_ui_state_snapshot() {
    let dir = scratch("rpc-sidebar-layout");
    let ctx = ctx_for(&dir);
    // Fresh host: the default layout (people/unassigned order,
    // revision 0).
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("layout-1", "GET", "/v1/sidebar-layout", Value::Null),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 200, "{frame}");
    let body = &frame["result"]["body"];
    assert_eq!(body["revision"], 0);
    assert_eq!(body["order"], json!(["people", "unassigned"]));
    assert_eq!(body["sections"], json!([]));
    assert_eq!(body["agentAssignments"], json!({}));
    assert_eq!(body["agentOrder"], json!([]));

    // POST reads the same snapshot (the Bun handlers are POST-only
    // reads; GET is accepted too).
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("layout-2", "POST", "/v1/sidebar-layout", json!({})),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 200, "{frame}");
    assert_eq!(frame["result"]["body"]["revision"], 0);
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn duplicate_agent_copies_the_record_and_places_it_after_the_source() {
    let dir = scratch("rpc-duplicate");
    agent_fixture_db(&dir);
    let ctx = ctx_for(&dir);

    // Create the source through the real route.
    let created = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-create",
                "POST",
                "/v1/agents",
                json!({"name": "Pesquisador", "description": "Acha coisas"}),
            ),
        )
        .await,
    );
    assert_eq!(created["result"]["status"], 201, "{created}");
    let source_id = created["result"]["body"]["id"]
        .as_str()
        .expect("created id")
        .to_string();
    let source_model = created["result"]["body"]["model"].clone();

    // Seed the layout with the source in the agent order.
    std::fs::write(
        dir.join("openbot-rust-ui-state.json"),
        json!({"sidebarLayout": {
            "revision": 3,
            "sections": [],
            "order": ["people", "unassigned"],
            "agentAssignments": {},
            "agentOrder": [source_id],
        }})
        .to_string(),
    )
    .expect("seed ui state");

    let operation = "123e4567-e89b-42d3-a456-426614174000";
    let duplicated = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-1",
                "POST",
                &format!("/v1/agents/{source_id}/duplicate"),
                json!({"operationId": operation}),
            ),
        )
        .await,
    );
    assert_eq!(duplicated["result"]["status"], 201, "{duplicated}");
    let agent = &duplicated["result"]["body"]["agent"];
    let copy_id = agent["id"].as_str().expect("copy id").to_string();
    assert_ne!(copy_id, source_id);
    assert!(copy_id.starts_with("agent-"), "{copy_id}");
    assert_eq!(agent["name"], "Pesquisador copy");
    assert_eq!(agent["description"], "Acha coisas");
    assert_eq!(agent["model"], source_model);
    assert_eq!(agent["provider"], "opencode");
    assert_eq!(agent["reasoningEffort"], "medium");
    assert_ne!(agent["threadId"], created["result"]["body"]["threadId"]);
    // The copy sits right after the source in the layout, revision +1.
    let layout = &duplicated["result"]["body"]["layout"];
    assert_eq!(layout["revision"], 4);
    assert_eq!(layout["agentOrder"], json!([source_id, copy_id]));

    // A second duplicate of the same source gets "copy 2" — and, like
    // the Bun's `placeDuplicateAfter`, it goes before the next agent
    // of the source's section (the first copy), not after it.
    let duplicated2 = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-2",
                "POST",
                &format!("/v1/agents/{source_id}/duplicate"),
                json!({"operationId": "123e4567-e89b-42d3-a456-426614174001"}),
            ),
        )
        .await,
    );
    assert_eq!(duplicated2["result"]["status"], 201, "{duplicated2}");
    assert_eq!(
        duplicated2["result"]["body"]["agent"]["name"],
        "Pesquisador copy 2"
    );
    let copy2_id = duplicated2["result"]["body"]["agent"]["id"]
        .as_str()
        .expect("copy2 id");
    assert_eq!(
        duplicated2["result"]["body"]["layout"]["agentOrder"],
        json!([source_id, copy2_id, copy_id])
    );

    // Unknown source is 404; a malformed operation id is 400. The
    // 404 uses a fresh operation id: the replay check runs before
    // the source lookup (like the Bun's committed check), so the
    // committed id above would answer 409 here, not 404.
    let missing = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-404",
                "POST",
                "/v1/agents/agent-nope/duplicate",
                json!({"operationId": "123e4567-e89b-42d3-a456-426614174002"}),
            ),
        )
        .await,
    );
    assert_eq!(missing["error"]["code"], "agent_not_found", "{missing}");
    assert_eq!(missing["error"]["status"], 404, "{missing}");
    for body in [
        json!({}),
        json!({"operationId": "not-a-uuid"}),
        json!({"operationId": operation, "extra": 1}),
    ] {
        let bad = only_rpc_frame(
            &handle_text(
                &ctx,
                "rpc",
                &http_request(
                    &format!("dup-bad-{}", new_uuid()),
                    "POST",
                    &format!("/v1/agents/{source_id}/duplicate"),
                    body,
                ),
            )
            .await,
        );
        assert_eq!(bad["error"]["code"], "invalid_request", "{bad}");
        assert_eq!(bad["error"]["status"], 400, "{bad}");
    }
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn duplicate_agent_replays_the_same_copy_for_the_same_operation_id() {
    let dir = scratch("rpc-duplicate-replay");
    agent_fixture_db(&dir);
    let ctx = ctx_for(&dir);
    let created = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-replay-create",
                "POST",
                "/v1/agents",
                json!({"name": "Pesquisador", "description": "Acha coisas"}),
            ),
        )
        .await,
    );
    assert_eq!(created["result"]["status"], 201, "{created}");
    let source_id = created["result"]["body"]["id"]
        .as_str()
        .expect("created id")
        .to_string();
    std::fs::write(
        dir.join("openbot-rust-ui-state.json"),
        json!({"sidebarLayout": {
            "revision": 3,
            "sections": [],
            "order": ["people", "unassigned"],
            "agentAssignments": {},
            "agentOrder": [source_id],
        }})
        .to_string(),
    )
    .expect("seed ui state");

    let operation = "123e4567-e89b-42d3-a456-426614174000";
    let duplicate = |request_id: &str, source: &str, op: &str| {
        let ctx = &ctx;
        let source = source.to_string();
        let op = op.to_string();
        async move {
            only_rpc_frame(
                &handle_text(
                    ctx,
                    "rpc",
                    &http_request(
                        request_id,
                        "POST",
                        &format!("/v1/agents/{source}/duplicate"),
                        json!({"operationId": op}),
                    ),
                )
                .await,
            )
        }
    };
    let first = duplicate("dup-replay-1", &source_id, operation).await;
    assert_eq!(first["result"]["status"], 201, "{first}");
    let copy_id = first["result"]["body"]["agent"]["id"]
        .as_str()
        .expect("copy id")
        .to_string();

    // A retry with the same operation id replays the committed
    // copy: same agent, same layout revision, no second copy.
    let replay = duplicate("dup-replay-2", &source_id, operation).await;
    assert_eq!(replay["result"]["status"], 201, "{replay}");
    assert_eq!(replay["result"]["body"]["agent"]["id"], copy_id);
    assert_eq!(
        replay["result"]["body"]["agent"]["name"],
        "Pesquisador copy"
    );
    assert_eq!(replay["result"]["body"]["layout"]["revision"], 4);
    assert_eq!(
        replay["result"]["body"]["layout"]["agentOrder"],
        json!([source_id, copy_id])
    );
    let agents = load_agents(&ctx).await.expect("load agents");
    assert_eq!(agents.len(), 3, "fixture + source + one copy");
    assert!(settings::load(&ctx, DUPLICATIONS_SECTION)
        .get(operation)
        .is_some());

    // The same operation id for another source is a 409, and a
    // fresh operation id still duplicates ("copy 2").
    let conflict = duplicate("dup-replay-3", "agent-old", operation).await;
    assert_eq!(
        conflict["error"]["code"], "duplicate_operation_conflict",
        "{conflict}"
    );
    assert_eq!(conflict["error"]["status"], 409, "{conflict}");
    let second = duplicate(
        "dup-replay-4",
        &source_id,
        "123e4567-e89b-42d3-a456-426614174001",
    )
    .await;
    assert_eq!(second["result"]["status"], 201, "{second}");
    assert_eq!(
        second["result"]["body"]["agent"]["name"],
        "Pesquisador copy 2"
    );
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn duplicate_agent_consults_the_host_agent_limit() {
    let dir = scratch("rpc-duplicate-limit");
    agent_fixture_db(&dir);
    let ctx = ctx_for(&dir);
    let created = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-limit-create",
                "POST",
                "/v1/agents",
                json!({"name": "Pesquisador"}),
            ),
        )
        .await,
    );
    assert_eq!(created["result"]["status"], 201, "{created}");
    let source_id = created["result"]["body"]["id"]
        .as_str()
        .expect("created id")
        .to_string();
    std::fs::write(
        dir.join("openbot-rust-ui-state.json"),
        json!({"sidebarLayout": {
            "revision": 3,
            "sections": [],
            "order": ["people", "unassigned"],
            "agentAssignments": {},
            "agentOrder": [source_id],
        }})
        .to_string(),
    )
    .expect("seed ui state");

    // Fixture agent + source = 2; a limit of 3 leaves room for one copy.
    let limited = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-limit-set",
                "POST",
                "/v1/admin/host/agent-limit/update",
                json!({"limit": 3}),
            ),
        )
        .await,
    );
    assert_eq!(limited["result"]["status"], 200, "{limited}");

    let operation = "123e4567-e89b-42d3-a456-426614174000";
    let duplicated = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-limit-1",
                "POST",
                &format!("/v1/agents/{source_id}/duplicate"),
                json!({"operationId": operation}),
            ),
        )
        .await,
    );
    assert_eq!(duplicated["result"]["status"], 201, "{duplicated}");
    let copy_id = duplicated["result"]["body"]["agent"]["id"]
        .as_str()
        .expect("copy id")
        .to_string();

    // At the limit a fresh duplicate is refused like a fresh create...
    let refused = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-limit-2",
                "POST",
                &format!("/v1/agents/{source_id}/duplicate"),
                json!({"operationId": "123e4567-e89b-42d3-a456-426614174001"}),
            ),
        )
        .await,
    );
    assert_eq!(refused["error"]["code"], "agent_limit_reached", "{refused}");
    assert_eq!(refused["error"]["status"], 409, "{refused}");
    assert_eq!(load_agents(&ctx).await.expect("load agents").len(), 3);

    // ...but replaying the committed operation creates nothing, so it
    // still answers the copy instead of the limit error.
    let replay = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-limit-3",
                "POST",
                &format!("/v1/agents/{source_id}/duplicate"),
                json!({"operationId": operation}),
            ),
        )
        .await,
    );
    assert_eq!(replay["result"]["status"], 201, "{replay}");
    assert_eq!(replay["result"]["body"]["agent"]["id"], copy_id);
    let _ = std::fs::remove_dir_all(&dir);
}

#[test]
fn duplicate_agent_name_exhaustion_is_a_409_not_a_uuid_fallback() {
    let taken: Vec<String> = (1..=501usize)
        .map(|index| {
            if index == 1 {
                "Base copy".to_string()
            } else {
                format!("Base copy {index}")
            }
        })
        .collect();
    let err = duplicate_agent_name("Base", &taken).expect_err("all names taken");
    assert_eq!(err.code, "duplicate_name_exhausted");
    assert_eq!(err.status, 409);
    assert_eq!(
        duplicate_agent_name("Base", &["Base copy".to_string()]).expect("one free name"),
        "Base copy 2"
    );
}

#[tokio::test]
async fn duplicate_agent_layout_save_failure_is_not_a_201() {
    let dir = scratch("rpc-duplicate-layout-fail");
    agent_fixture_db(&dir);
    let ctx = ctx_for(&dir);
    let created = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-layout-create",
                "POST",
                "/v1/agents",
                json!({"name": "Pesquisador"}),
            ),
        )
        .await,
    );
    assert_eq!(created["result"]["status"], 201, "{created}");
    let source_id = created["result"]["body"]["id"]
        .as_str()
        .expect("created id")
        .to_string();
    // The ui-state path is a directory, so the layout save fails
    // (rename onto a directory) and the duplicate must not 201 —
    // and must leave no orphan copy behind for the retry.
    std::fs::create_dir_all(dir.join("openbot-rust-ui-state.json")).expect("block ui state");
    let operation = "123e4567-e89b-42d3-a456-426614174000";
    let failed = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-layout-1",
                "POST",
                &format!("/v1/agents/{source_id}/duplicate"),
                json!({"operationId": operation}),
            ),
        )
        .await,
    );
    assert!(failed.get("result").is_none(), "{failed}");
    assert_eq!(failed["error"]["code"], "host_error", "{failed}");
    assert_eq!(failed["error"]["status"], 500, "{failed}");
    let agents = load_agents(&ctx).await.expect("load agents");
    assert_eq!(agents.len(), 2, "fixture + source, no orphan copy");
    assert!(settings::load(&ctx, DUPLICATIONS_SECTION)
        .get(operation)
        .is_none());
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn duplicate_agent_workspace_create_failure_is_not_a_201() {
    let dir = scratch("rpc-duplicate-workspace-fail");
    agent_fixture_db(&dir);
    let ctx = ctx_for(&dir);
    let created = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-ws-create",
                "POST",
                "/v1/agents",
                json!({"name": "Pesquisador"}),
            ),
        )
        .await,
    );
    assert_eq!(created["result"]["status"], 201, "{created}");
    let source_id = created["result"]["body"]["id"]
        .as_str()
        .expect("created id")
        .to_string();
    // `Agents` is a file, so no workspace directory can be
    // created under it.
    std::fs::remove_dir_all(dir.join("Agents")).expect("drop Agents dir");
    std::fs::write(dir.join("Agents"), b"not a directory").expect("block Agents");
    let failed = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-ws-1",
                "POST",
                &format!("/v1/agents/{source_id}/duplicate"),
                json!({"operationId": "123e4567-e89b-42d3-a456-426614174000"}),
            ),
        )
        .await,
    );
    assert!(failed.get("result").is_none(), "{failed}");
    assert_eq!(failed["error"]["code"], "host_error", "{failed}");
    assert_eq!(failed["error"]["status"], 500, "{failed}");
    let agents = load_agents(&ctx).await.expect("load agents");
    assert_eq!(agents.len(), 2, "fixture + source, no copy made");
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn duplicate_agent_remaps_the_avatar_url_and_copies_the_file() {
    let dir = scratch("rpc-duplicate-avatar");
    agent_fixture_db(&dir);
    let ctx = ctx_for(&dir);
    let version = "123e4567-e89b-42d3-a456-426614174000";
    let created = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-avatar-create",
                "POST",
                "/v1/agents",
                json!({"name": "Pesquisador"}),
            ),
        )
        .await,
    );
    assert_eq!(created["result"]["status"], 201, "{created}");
    let source_id = created["result"]["body"]["id"]
        .as_str()
        .expect("created id")
        .to_string();
    // Give the source a Bun-style avatar (file + URL) and a
    // browser profile, like a record the Bun host wrote.
    let source_avatar_dir = dir.join("avatars").join("agents").join(&source_id);
    std::fs::create_dir_all(&source_avatar_dir).expect("avatar dir");
    std::fs::write(
        source_avatar_dir.join(format!("{version}.png")),
        b"fake-png",
    )
    .expect("avatar file");
    let mut source_bot = load_agents(&ctx)
        .await
        .expect("load agents")
        .into_iter()
        .find(|row| row.id == source_id)
        .expect("source row")
        .bot;
    source_bot["avatarUrl"] = json!(format!(
        "openbot-avatar://agent/{source_id}?v={version}&type=image/png"
    ));
    source_bot["browserProfileId"] = json!("profile-1");
    sqlite_exec(
        &ctx,
        &format!(
            "UPDATE projection_agents SET agent_json = {} WHERE agent_id = {};",
            sql_lit(&source_bot.to_string()),
            sql_lit(&source_id),
        ),
    )
    .await
    .expect("seed avatar");
    let duplicated = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-avatar-1",
                "POST",
                &format!("/v1/agents/{source_id}/duplicate"),
                json!({"operationId": version}),
            ),
        )
        .await,
    );
    assert_eq!(duplicated["result"]["status"], 201, "{duplicated}");
    let agent = &duplicated["result"]["body"]["agent"];
    let copy_id = agent["id"].as_str().expect("copy id").to_string();
    assert_eq!(
        agent["avatarUrl"],
        format!("openbot-avatar://agent/{copy_id}?v={version}&type=image/png"),
        "the copy must not point at the source avatar"
    );
    assert_eq!(
        std::fs::read(
            dir.join("avatars")
                .join("agents")
                .join(&copy_id)
                .join(format!("{version}.png"))
        )
        .expect("copied avatar file"),
        b"fake-png"
    );
    assert_eq!(agent["browserProfileId"], "profile-1");
    assert_eq!(agent["ownBrowserSession"], true);

    // An external avatar URL names no per-agent file: verbatim.
    let created2 = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-avatar-create-2",
                "POST",
                "/v1/agents",
                json!({"name": "Externo"}),
            ),
        )
        .await,
    );
    assert_eq!(created2["result"]["status"], 201, "{created2}");
    let source2_id = created2["result"]["body"]["id"]
        .as_str()
        .expect("created id")
        .to_string();
    let mut source2_bot = load_agents(&ctx)
        .await
        .expect("load agents")
        .into_iter()
        .find(|row| row.id == source2_id)
        .expect("source row")
        .bot;
    source2_bot["avatarUrl"] = json!("https://example.invalid/a.png");
    sqlite_exec(
        &ctx,
        &format!(
            "UPDATE projection_agents SET agent_json = {} WHERE agent_id = {};",
            sql_lit(&source2_bot.to_string()),
            sql_lit(&source2_id),
        ),
    )
    .await
    .expect("seed external avatar");
    let duplicated2 = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-avatar-2",
                "POST",
                &format!("/v1/agents/{source2_id}/duplicate"),
                json!({"operationId": "123e4567-e89b-42d3-a456-426614174001"}),
            ),
        )
        .await,
    );
    assert_eq!(duplicated2["result"]["status"], 201, "{duplicated2}");
    assert_eq!(
        duplicated2["result"]["body"]["agent"]["avatarUrl"],
        "https://example.invalid/a.png"
    );
    let _ = std::fs::remove_dir_all(&dir);
}

#[test]
fn duplicate_workspace_copy_propagates_errors_and_records_skipped_symlinks() {
    let dir = scratch("rpc-duplicate-copy");
    let source = dir.join("source");
    std::fs::create_dir_all(source.join("nested")).expect("source dirs");
    std::fs::write(source.join("a.txt"), b"a").expect("source file");
    std::fs::write(source.join("nested").join("b.txt"), b"b").expect("nested file");
    // A symlink pointing outside the tree is skipped and
    // recorded, never followed into the copy.
    #[cfg(unix)]
    std::os::unix::fs::symlink(dir.join("outside.txt"), source.join("link.txt")).expect("symlink");
    std::fs::write(dir.join("outside.txt"), b"outside").expect("outside file");

    let destination = dir.join("destination");
    let skipped = copy_duplicate_workspace(&source, &destination, &[]).expect("copy succeeds");
    assert_eq!(
        std::fs::read(destination.join("a.txt")).expect("copied file"),
        b"a"
    );
    assert_eq!(
        std::fs::read(destination.join("nested").join("b.txt")).expect("copied nested"),
        b"b"
    );
    #[cfg(unix)]
    {
        // Recorded paths hang off the canonicalized source.
        assert_eq!(skipped.len(), 1, "{skipped:?}");
        assert!(skipped[0].ends_with("link.txt"), "{skipped:?}");
        assert!(std::fs::symlink_metadata(destination.join("link.txt")).is_err());
    }
    #[cfg(not(unix))]
    assert!(skipped.is_empty());

    // A missing source is a failed copy, not an empty success,
    // and leaves no destination behind.
    let missing_destination = dir.join("missing-destination");
    let err = copy_duplicate_workspace(&dir.join("nope"), &missing_destination, &[])
        .expect_err("missing source fails");
    assert_eq!(err.code, "host_error");
    assert_eq!(err.status, 500);
    assert!(!missing_destination.exists());
    let _ = std::fs::remove_dir_all(&dir);
}

#[test]
fn duplicate_workspace_refuses_protected_sources_but_allows_workspaces_inside_them() {
    let dir = scratch("rpc-duplicate-refused");
    let user_data = dir.join("userData");
    let workspace = user_data.join("Agents").join("agent-1");
    std::fs::create_dir_all(&workspace).expect("workspace dir");
    std::fs::write(workspace.join("notes.txt"), b"notes").expect("workspace file");
    let protected = vec![user_data.clone()];

    // The protected directory itself, and any ancestor of it,
    // are refused before anything is created.
    for (index, source) in [&user_data, &dir].into_iter().enumerate() {
        let destination = dir.join(format!("refused-{index}"));
        let err = copy_duplicate_workspace(source, &destination, &protected)
            .expect_err("protected source refused");
        assert_eq!(err.code, "duplicate_workspace_refused");
        assert_eq!(err.status, 403);
        assert!(!destination.exists());
    }

    // A sibling sharing a name prefix is not containment.
    let sibling = dir.join("userData-backup");
    std::fs::create_dir_all(&sibling).expect("sibling dir");
    std::fs::write(sibling.join("x.txt"), b"x").expect("sibling file");
    let sibling_destination = dir.join("sibling-copy");
    copy_duplicate_workspace(&sibling, &sibling_destination, &protected)
        .expect("sibling source allowed");
    assert_eq!(
        std::fs::read(sibling_destination.join("x.txt")).expect("sibling copy"),
        b"x"
    );

    // The normal case — a workspace inside `userData` — copies.
    let destination = dir.join("copy");
    copy_duplicate_workspace(&workspace, &destination, &protected)
        .expect("workspace inside userData allowed");
    assert_eq!(
        std::fs::read(destination.join("notes.txt")).expect("copied notes"),
        b"notes"
    );
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn duplicate_agent_with_user_data_workspace_path_is_refused() {
    let dir = scratch("rpc-duplicate-user-data");
    agent_fixture_db(&dir);
    let ctx = ctx_for(&dir);
    let created = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-user-data-create",
                "POST",
                "/v1/agents",
                json!({"name": "Pesquisador"}),
            ),
        )
        .await,
    );
    assert_eq!(created["result"]["status"], 201, "{created}");
    let source_id = created["result"]["body"]["id"]
        .as_str()
        .expect("created id")
        .to_string();
    // Point the record at the host `userData` itself (the ctx
    // user_data is `dir`): duplicating must not clone it.
    let mut source_bot = load_agents(&ctx)
        .await
        .expect("load agents")
        .into_iter()
        .find(|row| row.id == source_id)
        .expect("source row")
        .bot;
    source_bot["workspacePath"] = json!(dir.to_string_lossy());
    sqlite_exec(
        &ctx,
        &format!(
            "UPDATE projection_agents SET agent_json = {} WHERE agent_id = {};",
            sql_lit(&source_bot.to_string()),
            sql_lit(&source_id),
        ),
    )
    .await
    .expect("seed userData workspace");
    let refused = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "dup-user-data-1",
                "POST",
                &format!("/v1/agents/{source_id}/duplicate"),
                json!({"operationId": "123e4567-e89b-42d3-a456-426614174000"}),
            ),
        )
        .await,
    );
    assert!(refused.get("result").is_none(), "{refused}");
    assert_eq!(
        refused["error"]["code"], "duplicate_workspace_refused",
        "{refused}"
    );
    assert_eq!(refused["error"]["status"], 403, "{refused}");
    let agents = load_agents(&ctx).await.expect("load agents");
    assert_eq!(agents.len(), 2, "fixture + source, no copy made");
    // Only the source workspace exists under `Agents`.
    let workspaces: Vec<_> = std::fs::read_dir(dir.join("Agents"))
        .expect("Agents dir")
        .collect();
    assert_eq!(workspaces.len(), 1);
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn message_post_answers_queued_immediately_without_running_the_turn() {
    // B5: even with the agent idle, the post validates, enqueues and
    // answers 202 `queued` at once; the turn belongs to the
    // background worker. Holding the turn lock parks that worker,
    // so "the turn has not run" is deterministic, not a race.
    let dir = scratch("rpc-queued-immediate");
    let agent = format!("agent-{}", new_uuid());
    seed_dispatch_agent(&dir, &agent);
    let ctx = ctx_for(&dir);
    let _held_turn = try_acquire_thread_lane(&agent, &format!("t-{agent}")).expect("lane free");
    let request_id = format!("queued-{}", new_uuid());
    let body = json!({"text": "oi, fila", "clientMessageId": "client-queued-1"});
    let path = format!("/v1/agents/{agent}/messages");

    let posted = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(&request_id, "POST", &path, body.clone()),
        )
        .await,
    );
    assert_eq!(posted["result"]["status"], 202, "{posted}");
    let receipt = &posted["result"]["body"];
    assert_eq!(receipt["deliveries"][0]["status"], "queued", "{posted}");
    assert_eq!(receipt["deliveries"][0]["position"], 1, "{posted}");
    assert_eq!(receipt["deliveries"][0]["recipientAgentId"], agent);
    let delivery_id = receipt["deliveries"][0]["id"]
        .as_str()
        .expect("delivery id")
        .to_string();
    // The delivery is really queued (owner: the agent's queue) and
    // no session/turn was started by the post itself.
    let snapshot = queue_snapshot(&agent).await;
    assert_eq!(snapshot["deliveries"].as_array().unwrap().len(), 1);
    assert_eq!(snapshot["deliveries"][0]["id"], delivery_id);
    assert!(!ctx.acp.session_ready(), "post must not run the turn");

    // Retry, same requestId+payload: the cached 202 replays, no
    // second delivery (idempotency).
    let replayed = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(&request_id, "POST", &path, body.clone()),
        )
        .await,
    );
    assert_eq!(replayed["result"]["body"], *receipt, "{replayed}");
    // Retry under a new requestId, same clientMessageId: the
    // existing receipt comes back, still one delivery.
    let retried = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(&format!("queued-retry-{}", new_uuid()), "POST", &path, body),
        )
        .await,
    );
    assert_eq!(retried["result"]["status"], 202, "{retried}");
    assert_eq!(
        retried["result"]["body"]["deliveries"][0]["id"], delivery_id,
        "{retried}"
    );
    let snapshot = queue_snapshot(&agent).await;
    assert_eq!(
        snapshot["deliveries"].as_array().unwrap().len(),
        1,
        "retries must not duplicate the turn: {snapshot}"
    );
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn message_post_validates_synchronously_before_the_202() {
    // Invalid payloads are refused before queueing — never a 202
    // for a message that would die inside the worker.
    let dir = scratch("rpc-queued-validate");
    let agent = format!("agent-{}", new_uuid());
    seed_dispatch_agent(&dir, &agent);
    let ctx = ctx_for(&dir);
    let path = format!("/v1/agents/{agent}/messages");
    for (label, body, status, code) in [
        ("empty", json!({"text": "  "}), 400, "invalid_request"),
        (
            "draft",
            json!({"text": "oi", "attachmentDraftIds": ["no-such-draft"]}),
            400,
            "invalid_request",
        ),
        (
            "cap",
            json!({
                "text": "oi",
                "attachmentDraftIds": (0..11).map(|i| format!("d{i}")).collect::<Vec<_>>(),
            }),
            400,
            "invalid_request",
        ),
        (
            "shape",
            json!({"text": "oi", "attachmentDraftIds": [42]}),
            400,
            "invalid_request",
        ),
    ] {
        let frame = only_rpc_frame(
            &handle_text(
                &ctx,
                "rpc",
                &http_request(
                    &format!("validate-{label}-{}", new_uuid()),
                    "POST",
                    &path,
                    body,
                ),
            )
            .await,
        );
        assert_eq!(frame["error"]["status"], status, "{label}: {frame}");
        assert_eq!(frame["error"]["code"], code, "{label}: {frame}");
    }
    // Unknown agent: 404, nothing queued under the ghost id.
    let ghost = format!("agent-ghost-{}", new_uuid());
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &format!("validate-ghost-{}", new_uuid()),
                "POST",
                &format!("/v1/agents/{ghost}/messages"),
                json!({"text": "oi"}),
            ),
        )
        .await,
    );
    assert_eq!(frame["error"]["status"], 404, "{frame}");
    assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");
    let snapshot = queue_snapshot(&agent).await;
    assert!(
        snapshot["deliveries"].as_array().unwrap().is_empty(),
        "invalid posts queue nothing: {snapshot}"
    );
    let _ = std::fs::remove_dir_all(&dir);
}

#[test]
fn body_thread_id_never_widens_a_malformed_scope() {
    assert_eq!(body_thread_id(&json!({})).unwrap(), None);
    assert_eq!(body_thread_id(&Value::Null).unwrap(), None);
    assert_eq!(
        body_thread_id(&json!({"threadId": "t-1"})).unwrap(),
        Some("t-1".to_string())
    );
    // A malformed threadId is a 400, never "cancel every thread".
    for body in [
        json!({"threadId": ""}),
        json!({"threadId": 42}),
        json!({"threadId": "bad id"}),
    ] {
        let err = body_thread_id(&body).unwrap_err();
        assert_eq!(err.status, 400, "{body}");
        assert_eq!(err.code, "invalid_request", "{body}");
    }
}

#[tokio::test]
async fn interrupt_targets_only_the_named_agent_scope() {
    // B2: interrupt resolves the named agent (404 for a ghost, like
    // the Bun `requireListedAgent`), validates the optional thread
    // scope, and cancels through `cancel_scope` — with no live
    // session it honestly reports `cancelled=false` instead of
    // touching whatever session another agent holds.
    let dir = scratch("rpc-interrupt-scope");
    let agent = format!("agent-{}", new_uuid());
    seed_dispatch_agent(&dir, &agent);
    let ctx = ctx_for(&dir);
    let path = format!("/v1/agents/{agent}/interrupt");

    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &format!("interrupt-{}", new_uuid()),
                "POST",
                &path,
                json!({"turnId": "turn-1", "threadId": format!("t-{agent}")}),
            ),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 200, "{frame}");
    assert_eq!(frame["result"]["body"]["ok"], true, "{frame}");
    assert_eq!(frame["result"]["body"]["cancelled"], false, "{frame}");

    let bad_thread = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &format!("interrupt-bad-{}", new_uuid()),
                "POST",
                &path,
                json!({"threadId": "bad id"}),
            ),
        )
        .await,
    );
    assert_eq!(bad_thread["error"]["status"], 400, "{bad_thread}");

    let ghost = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &format!("interrupt-ghost-{}", new_uuid()),
                "POST",
                &format!("/v1/agents/agent-ghost-{}/interrupt", new_uuid()),
                json!({"turnId": "turn-1"}),
            ),
        )
        .await,
    );
    assert_eq!(ghost["error"]["status"], 404, "{ghost}");
    assert_eq!(ghost["error"]["code"], "agent_not_found", "{ghost}");
    let _ = std::fs::remove_dir_all(&dir);
}

#[test]
fn status_phase_derives_from_live_facts() {
    assert_eq!(status_phase("idle", 1, 0, 0), "ready");
    assert_eq!(status_phase("idle", 0, 1, 0), "ready");
    assert_eq!(status_phase("idle", 0, 0, 2), "starting");
    assert_eq!(status_phase("failed", 0, 0, 0), "blocked");
    assert_eq!(status_phase("starting", 0, 0, 0), "starting");
    assert_eq!(status_phase("ready", 0, 0, 0), "ready");
    assert_eq!(status_phase("idle", 0, 0, 0), "idle");
}

#[tokio::test]
async fn agents_status_reflects_rows_queue_and_scopes() {
    // Real status: the provider roster comes from the persisted
    // agent row, the phase from the queue/scopes — a queued
    // delivery flips idle -> starting with no session live.
    let dir = scratch("rpc-agents-status");
    let agent = format!("agent-{}", new_uuid());
    seed_dispatch_agent(&dir, &agent);
    // Warm-up off so the lifecycle state is deterministically idle.
    let ctx = Ctx {
        acp: Arc::new(Acp::new_with_config(
            "/nonexistent-acp-agent".to_string(),
            false,
            None,
        )),
        workdir: dir.clone(),
        user_data: dir.clone(),
        turn: Arc::new(tokio::sync::Mutex::new(())),
        events: None,
        files: Arc::new(openbot_core::files::Store::new(&dir)),
    };
    let status = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &format!("status-{}", new_uuid()),
                "GET",
                "/v1/agents/status",
                Value::Null,
            ),
        )
        .await,
    );
    assert_eq!(status["result"]["status"], 200, "{status}");
    let body = &status["result"]["body"];
    assert_eq!(body["phase"], "idle", "{status}");
    assert_eq!(body["capabilities"]["chat"], "ready", "{status}");
    assert_eq!(body["capabilities"]["browser"], "unavailable");
    assert_eq!(body["fullAccess"], true);
    assert_eq!(body["providers"][0]["id"], "opencode", "{status}");
    assert_eq!(body["providers"][0]["state"], "not-started", "{status}");

    // Queue work for the agent (worker parked on the held lock):
    // phase and provider state move with the queue, not a constant.
    let _held_turn = try_acquire_thread_lane(&agent, &format!("t-{agent}")).expect("lane free");
    let posted = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &format!("status-post-{}", new_uuid()),
                "POST",
                &format!("/v1/agents/{agent}/messages"),
                json!({"text": "acorda"}),
            ),
        )
        .await,
    );
    assert_eq!(posted["result"]["status"], 202, "{posted}");
    let status = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &format!("status-queued-{}", new_uuid()),
                "GET",
                "/v1/agents/status",
                Value::Null,
            ),
        )
        .await,
    );
    let body = &status["result"]["body"];
    assert_eq!(body["phase"], "starting", "{status}");
    assert_eq!(body["providers"][0]["state"], "checking", "{status}");
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn agent_scope_uses_the_persisted_workspace_and_stable_fingerprint() {
    let dir = scratch("rpc-agent-scope");
    let agent = format!("agent-{}", new_uuid());
    seed_dispatch_agent(&dir, &agent);
    let ctx = ctx_for(&dir);
    let scope = agent_scope(&ctx, &agent, None).await;
    assert_eq!(scope.agent_id, agent);
    assert_eq!(scope.thread_id, format!("t-{agent}"));
    assert_eq!(scope.cwd, format!("/tmp/ws-{agent}"));
    assert_eq!(scope.context_fingerprint.len(), 16);
    // Deterministic for the same inputs; a named thread scopes to it.
    let again = agent_scope(&ctx, &agent, None).await;
    assert_eq!(again.context_fingerprint, scope.context_fingerprint);
    let other_thread = agent_scope(&ctx, &agent, Some("t-other")).await;
    assert_eq!(other_thread.thread_id, "t-other");
    assert_ne!(other_thread.context_fingerprint, scope.context_fingerprint);
    let _ = std::fs::remove_dir_all(&dir);
}
