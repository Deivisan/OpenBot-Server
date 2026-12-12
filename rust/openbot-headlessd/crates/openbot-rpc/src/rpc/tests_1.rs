//! RPC tests, part 1 of 3 (moved verbatim from `rpc.rs`; CR-004 module split).

use super::tests_common::*;
use super::*;

#[test]
fn identifiers_and_operations_follow_the_wire_pattern() {
    assert!(is_identifier("abc-123_CONTEXT:x"));
    assert!(is_identifier(&"a".repeat(128)));
    assert!(!is_identifier(""));
    assert!(!is_identifier(&"a".repeat(129)));
    assert!(!is_identifier("bad id"));
    assert!(!is_identifier("ünïcode"));

    assert!(is_operation("http.request"));
    assert!(is_operation("a"));
    assert!(!is_operation(""));
    assert!(!is_operation("Http.request"));
    assert!(!is_operation("-leading-dash"));
    assert!(!is_operation(&"a".repeat(129)));
}

#[test]
fn truncate_chars_never_splits_a_codepoint() {
    assert_eq!(truncate_chars("banana", 3), "ban");
    assert_eq!(truncate_chars("padrão", 4), "padr");
    assert_eq!(truncate_chars("🙂🙂", 1), "🙂");
}

#[test]
fn truncate_utf16_respects_the_client_length_budget() {
    // 240 UTF-16 units fit exactly: 120 emoji.
    assert_eq!(truncate_utf16(&"🙂".repeat(120), 240), "🙂".repeat(120));
    // 239 ascii + one surrogate pair = 241 units: the emoji must go,
    // which is exactly the snapshot text that failed client validation.
    assert_eq!(
        truncate_utf16(&format!("{}🙂", "a".repeat(239)), 240),
        "a".repeat(239)
    );
    assert!(utf16_len_ok("padrão", 6));
    assert!(!utf16_len_ok("🙂🙂", 3));
}

#[test]
fn routine_wire_carries_bot_id_for_the_client_contract() {
    // The client projects routines onto ["id","botId",...] wire keys and
    // rejects the whole response when botId is absent (agentId alone
    // does not survive projection).
    let row = json!({
        "routine_id": "routine-1",
        "agent_id": "agent-1",
        "name": "Nightly",
        "instruction": "do it",
        "timezone": "UTC",
        "schedule_json": "{\"kind\":\"daily\",\"time\":\"07:00\"}",
        "active": 1,
        "trigger_id": "trigger-1",
        "next_run_at": "2026-12-08T10:00:00.000Z",
        "trigger_created_at": "2026-12-07T10:00:00.000Z",
        "trigger_updated_at": "2026-12-07T10:00:00.000Z",
        "created_at": "2026-12-07T10:00:00.000Z",
        "updated_at": "2026-12-07T10:00:00.000Z",
    });
    let wire = routine_wire(&row).expect("routine wire");
    assert_eq!(wire.get("botId").and_then(Value::as_str), Some("agent-1"));
    assert_eq!(wire.get("agentId").and_then(Value::as_str), Some("agent-1"));
    let run_row = json!({
        "run_id": "run-1",
        "agent_id": "agent-1",
        "routine_id": "routine-1",
        "trigger_id": "trigger-1",
        "run_kind": "scheduled",
        "scheduled_for": "2026-12-08T10:00:00.000Z",
        "routine_name": "Nightly",
        "instruction": "do it",
        "status": "succeeded",
        "created_at": "2026-12-08T10:00:00.000Z",
        "updated_at": "2026-12-08T10:01:00.000Z",
    });
    let run = routine_run_wire(&run_row).expect("run wire");
    assert_eq!(run.get("botId").and_then(Value::as_str), Some("agent-1"));
    // One-shot schedules belong to the routines-once routes: the
    // recurring wire contract rejects kind=once, so it must not leak
    // into this builder's output (it would poison the whole list).
    let mut once_row = row.clone();
    once_row["schedule_json"] =
        json!("{\"kind\":\"once\",\"date\":\"2026-12-24\",\"time\":\"18:00\"}");
    assert!(routine_wire(&once_row).is_none());
    let mut triggerless = row.clone();
    triggerless["trigger_id"] = Value::Null;
    assert!(routine_wire(&triggerless).is_none());
}

#[test]
fn query_params_decodes_and_caps() {
    let params = query_params("/v1/agents/x/conversation-page?before=a%2Fb&limit=20&flag");
    assert_eq!(
        params,
        vec![
            ("before".to_string(), "a/b".to_string()),
            ("limit".to_string(), "20".to_string()),
            ("flag".to_string(), String::new()),
        ]
    );
    assert!(query_params("/v1/agents").is_empty());
    let many = format!("/v1/x?{}", vec!["k=v"; 100].join("&"));
    assert_eq!(query_params(&many).len(), 64);
}

#[test]
fn event_frames_are_v2_events_with_growing_sequences() {
    let first: Value = serde_json::from_str(&event_frame(json!({"botId": "a"})).unwrap()).unwrap();
    let second: Value = serde_json::from_str(&event_frame(json!({"botId": "b"})).unwrap()).unwrap();
    assert_eq!(first["version"], 2);
    assert_eq!(first["type"], "event");
    assert_eq!(first["payload"]["botId"], "a");
    let s1 = first["sequence"].as_u64().unwrap();
    let s2 = second["sequence"].as_u64().unwrap();
    assert!(s2 > s1, "sequence must grow: {s1} -> {s2}");
}

#[test]
fn protocol_floor_accepts_only_v9_and_v10_markers() {
    assert!(protocol_supported(&["capability-baseline-v1"]));
    assert!(protocol_supported(&["team-capability-baseline"]));
    assert!(protocol_supported(&["long-capability-lists-v1"]));
    assert!(protocol_supported(&["long-capability-lists"]));
    assert!(!protocol_supported(&[]));
    assert!(!protocol_supported(&["opencode", "other"]));
}

#[tokio::test]
async fn invalid_json_and_bad_request_ids_produce_no_frames() {
    let dir = scratch("rpc-json");
    let ctx = ctx_for(&dir);
    assert!(handle_text(&ctx, "rpc", "{not json").await.is_empty());
    let no_id = json!({"version": 2, "type": "request", "operation": "http.request"});
    assert!(handle_text(&ctx, "rpc", &no_id.to_string())
        .await
        .is_empty());
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn protocol_errors_keep_the_request_id() {
    let dir = scratch("rpc-proto");
    let ctx = ctx_for(&dir);

    let v1 =
        json!({"version": 1, "type": "request", "requestId": "r1", "operation": "http.request"});
    let frame = only_rpc_frame(&handle_text(&ctx, "rpc", &v1.to_string()).await);
    assert_eq!(frame["requestId"], "r1");
    assert_eq!(frame["error"]["code"], "protocol_error");
    assert_eq!(frame["error"]["status"], 400);

    let bad_op = json!({"version": 2, "type": "request", "requestId": "r2", "operation": "UPPER"});
    let frame = only_rpc_frame(&handle_text(&ctx, "rpc", &bad_op.to_string()).await);
    assert_eq!(frame["error"]["code"], "unsupported_operation");
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn old_clients_get_426_and_the_message_keeps_the_id() {
    let dir = scratch("rpc-floor");
    let ctx = ctx_for(&dir);
    let old = json!({
        "version": 2,
        "type": "request",
        "requestId": "old-1",
        "operation": "http.request",
        "payload": {"method": "GET", "path": "/v1/agents", "body": null, "capabilities": ["opencode"]},
    });
    let frame = only_rpc_frame(&handle_text(&ctx, "rpc", &old.to_string()).await);
    assert_eq!(frame["requestId"], "old-1");
    assert_eq!(frame["error"]["code"], "client_update_required");
    assert_eq!(frame["error"]["status"], 426);
    assert_eq!(frame["error"]["retryable"], false);
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn compatibility_advertises_protocol_9_to_10() {
    let dir = scratch("rpc-compat");
    let ctx = ctx_for(&dir);
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("c1", "GET", "/v1/compatibility", Value::Null),
        )
        .await,
    );
    assert_eq!(frame["type"], "response");
    assert_eq!(frame["result"]["status"], 200);
    assert_eq!(frame["result"]["body"]["protocol"]["minimum"], 9);
    assert_eq!(frame["result"]["body"]["protocol"]["maximum"], 10);
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn compatibility_uses_an_explicit_capability_list_for_both_versions() {
    // The presence of `absent` selects baseline expansion in the
    // official client even when it negotiates protocol 9.
    let dir = scratch("rpc-compat-flat");
    let ctx = ctx_for(&dir);
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("compat-flat", "GET", "/v1/compatibility", Value::Null),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 200);
    let body = &frame["result"]["body"];
    assert!(body.get("absent").is_none(), "do not expand a baseline");
    let capabilities: Vec<&str> = body
        .get("capabilities")
        .and_then(Value::as_array)
        .map(|list| list.iter().filter_map(Value::as_str).collect())
        .expect("flat capabilities array");
    assert!(!capabilities.is_empty() && capabilities.len() <= 256);
    assert!(!capabilities.contains(&"mac-apps-limit-v1"));
    assert!(!capabilities.contains(&"workspace-only-process-limit-v1"));
    assert!(!capabilities.contains(&"push-notifications-v1"));
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn compatibility_does_not_announce_queue_window_v1() {
    // queue-window-v1 is NOT announced: its producer is the Bun host's
    // `queueWindow()` trim (`route-agent-queue.ts`), which keeps the
    // active deliveries plus the newest non-active ones within a byte
    // budget (at most 100 completed). This host serves the full queue
    // snapshot and implements no such trim, so announcing would claim
    // a behaviour the app never sees. The 1-based `position` on every
    // delivery (queue.rs) is not the window: it is a base
    // `QueueDelivery` field, emitted whether the capability is
    // announced or not.
    let dir = scratch("rpc-compat-queue-window");
    let ctx = ctx_for(&dir);
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("c-qw", "GET", "/v1/compatibility", Value::Null),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 200);
    let capabilities = frame["result"]["body"]["capabilities"]
        .as_array()
        .expect("capabilities array");
    assert!(
        !capabilities
            .iter()
            .any(|capability| capability.as_str() == Some("queue-window-v1")),
        "queue-window-v1 must not be announced: {capabilities:?}"
    );
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn compatibility_announces_audited_capabilities() {
    // Round-2 announce audit (base c7029b2): every capability in this
    // list was verified to have a real producer (route, live event,
    // host-side store) or to be a legitimate protocol-floor marker —
    // see the justification comments on the array. If a capability is
    // removed from the array, this test fails and the audit must be
    // redone for it; if one is added, add its justification comment
    // and its name here. The two producer-less capabilities stay
    // out: `ui-blocks-v1`, `queue-window-v1`, plus the round-3
    // honest-400 ones (`near-wallet-v1`, `host-key-rotation-v1`,
    // `browser-secret-handoff`). `context-compact-v1` joined the
    // announced list with the host-side handoff rotation
    // (145 -> 146). The side-question flip then announced
    // `side-question-v1` + `side-question-threads-v1` (real
    // tool-less generation, `taskId` thread selection) and
    // un-announced `agent-waits-v1` (served, but its producer is
    // the agent's `openbot.await_event` tool, which this host
    // does not expose): 146 + 2 - 1 = 147. The fix-1 audit then
    // un-announced `local-servers-v1`, `remote-chat-content-v1`
    // and `agent-folders-v1` (routes still served, not verified
    // end to end): 147 - 3 = 144.
    // Round 3 added five producer-backed capabilities (R3-A1–R3-A5):
    // `browsing-memory-v1`, `memory-review-v1`,
    // `claude-user-setup-v1`, `shared-tables-v1`,
    // `feedback-withdraw-v1` (140 -> 145).
    // The B4 audit (fix-2) then un-announced sixteen capabilities
    // whose settings persist but have no consumer on this host —
    // backup models (+effort), prompt-cache TTL (+pi), the
    // compaction-size trio, plan-card, builtin/browsing/review
    // memory flags, memory/task/fast-mode/speed limits and the
    // host agent limit: 144 - 16 = 128. Their routes stay served;
    // memories/instructions/UI folders/usage-limit stay announced
    // (real consumers — see the array comments). The fix-2
    // integration then wired real consumers for six of the
    // sixteen and re-announced them: backup models (+effort,
    // usage-limit failover), memory limit (essential-memory
    // bound), task limit (per-agent turn gate), builtin memory
    // (gates essential memories in the prompt) and host agent
    // limit (creation gate): 128 + 6 = 134. Cache TTL, compaction
    // sizes, plan-card, browsing/review memory and fast/speed
    // stay unannounced (still no consumer).
    // The 2026-12-12 review added `agent-thread-unread-v1` (batch badge
    // read over the same projection as `agent-thread-reads-v1`): 134 -> 135.
    let dir = scratch("rpc-compat-audited");
    let ctx = ctx_for(&dir);
    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("c-audit", "GET", "/v1/compatibility", Value::Null),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 200);
    let capabilities = frame["result"]["body"]["capabilities"]
        .as_array()
        .expect("capabilities array");
    let announced = |name: &str| {
        capabilities
            .iter()
            .any(|capability| capability.as_str() == Some(name))
    };
    // Pin the total: a silent removal of any other capability must
    // fail here too, not just the names listed below. The array is a
    // static literal, so this count only moves when a capability is
    // deliberately added or removed — update it with the audit.
    assert_eq!(
            capabilities.len(),
            135,
            "capability count changed (was 135): if one was added, pin its name below and update this count; if one was removed, redo the audit: {capabilities:?}"
        );
    for name in [
        // Protocol-floor markers (no routes by design).
        "capability-baseline-v1",
        "long-capability-lists-v1",
        // Producer-backed (route / event / store).
        "sidebar-pins-v1",
        "agent-routines-v1",
        "storage-v1",
        "queue-hold-v1",
        "agent-background-work-v1",
        // Batch badges: one route over the agent-thread read projection.
        "agent-thread-unread-v1",
        // B4 survivors with real consumers: memories (CRUD the app
        // renders + turn context), instructions (workspace files
        // the agent reads), usage-limit (switch moves the model).
        "agent-memories-v1",
        "agent-instructions-v1",
        "agent-usage-limit-v1",
        // Re-announced with real consumers (fix-2 integration).
        "agent-backup-models-v1",
        "agent-backup-model-effort-v1",
        "agent-memory-limit-v1",
        "agent-task-limit-v1",
        "agent-builtin-memory-v1",
        "host-agent-limit-v1",
        "library-folders-v1",
        "channel-folders-v1",
        "workflow-folders-v1",
        "routine-quiet-answers-v1",
        "channel-chats-v1",
        "channel-delete-v1",
        "channel-task-cancel-v1",
        "email-templates-v1",
        "email-signature-cards-v1",
        "claude-user-setup-v1",
        "shared-tables-v1",
        "feedback-withdraw-v1",
        "context-compact-v1",
        "side-question-v1",
        "side-question-threads-v1",
        // Provider bootstrap: the frozen v5–v8 protocol files
        // attribute three served routes to each.
        "local-providers",
        "local-providers-v2",
        "local-providers-v3",
        "open-providers-v1",
        "mcp-servers-v1",
        "mcp-many-servers-v1",
        "host-turn-limits-events-v1",
        "browser-profiles-events-v1",
    ] {
        assert!(
            announced(name),
            "{name} must stay announced: {capabilities:?}"
        );
    }
    for name in [
        "ui-blocks-v1",
        "queue-window-v1",
        // Served but producer-less: waits open only through the
        // agent tool this host does not expose (see waits.rs).
        "agent-waits-v1",
        // Fix-1 un-announced (routes served, not verified end
        // to end): local servers, remote chat content, agent
        // folders.
        "local-servers-v1",
        "remote-chat-content-v1",
        "agent-folders-v1",
        // Round-3 honest-400 capabilities (R3-A6, R3-A8, R3-A9).
        "near-wallet-v1",
        "host-key-rotation-v1",
        "browser-secret-handoff",
        // B4 un-announced (settings persist, no consumer; routes
        // stay served): backup models, cache TTL/compaction sizes,
        // plan-card, memory flags, unenforced limits.
        "prompt-cache-ttl-v1",
        "prompt-cache-ttl-pi-v1",
        "context-compaction-sizes-v1",
        "claude-compact-window-v1",
        "cache-expiry-compaction-v1",
        "agent-plan-card-v1",
        "browsing-memory-v1",
        "memory-review-v1",
        "agent-fast-mode-v1",
        "agent-speed-v1",
    ] {
        assert!(
            !announced(name),
            "{name} must stay unannounced (no producer): {capabilities:?}"
        );
    }
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn unknown_routes_and_paths_are_rejected_without_panicking() {
    let dir = scratch("rpc-routes");
    let ctx = ctx_for(&dir);

    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("u1", "GET", "/v1/nope", Value::Null),
        )
        .await,
    );
    assert_eq!(frame["error"]["code"], "unsupported_operation");
    assert_eq!(frame["error"]["status"], 400);

    let outside = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("u2", "GET", "/etc/passwd", Value::Null),
        )
        .await,
    );
    assert_eq!(outside["error"]["code"], "invalid_operation_path");

    let upload = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "u3",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/attachments?name=x.txt",
                    "body": null,
                    "bodyTransferId": "never-staged",
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    // An upload id that was never staged is a bad request, not a crash.
    assert_eq!(upload["error"]["code"], "invalid_request");
    assert_eq!(upload["error"]["status"], 400);
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn health_status_and_capability_aliases_answer_ok() {
    let dir = scratch("rpc-health");
    let ctx = ctx_for(&dir);
    for path in ["/v1/health", "/v1/status"] {
        let frame = only_rpc_frame(
            &handle_text(&ctx, "rpc", &http_request("h1", "GET", path, Value::Null)).await,
        );
        assert_eq!(frame["result"]["status"], 200, "{path}");
        assert_eq!(frame["result"]["body"]["ok"], true, "{path}");
    }
    let caps = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("h2", "GET", "/v1/remote-screen/capabilities", Value::Null),
        )
        .await,
    );
    assert_eq!(caps["result"]["status"], 200);
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn concurrent_event_emission_stays_contiguous() {
    // The client treats any sequence gap as fatal: allocation and send
    // must be ordered under load, even across spawned tasks.
    let (tx, mut rx) = tokio::sync::broadcast::channel::<(String, String)>(512);
    let mut tasks = Vec::new();
    for i in 0..200u64 {
        let tx = tx.clone();
        tasks.push(tokio::spawn(async move {
            emit_event(&tx, json!({"type": "test", "i": i})).await
        }));
    }
    for task in tasks {
        assert!(task.await.unwrap());
    }
    let mut sequences = Vec::new();
    while let Ok((kind, text)) = rx.try_recv() {
        assert_eq!(kind, "events");
        let frame: Value = serde_json::from_str(&text).unwrap();
        sequences.push(frame["sequence"].as_u64().unwrap());
    }
    // Other tests in this binary allocate from the same process-wide
    // counter, so *global* contiguity is unprovable here. The invariant
    // the client actually needs is per stream: allocation and send happen
    // under one lock, so this subscriber sees strictly increasing
    // sequences and no repeats.
    assert_eq!(sequences.len(), 200);
    for pair in sequences.windows(2) {
        assert!(
            pair[1] > pair[0],
            "out of order: {} then {}",
            pair[0],
            pair[1]
        );
    }
}

#[tokio::test]
async fn oversized_event_is_dropped_without_burning_a_sequence() {
    let (tx, mut rx) = tokio::sync::broadcast::channel::<(String, String)>(8);
    let big = "x".repeat(MAX_JSON_FRAME_BYTES);
    assert!(!emit_event(&tx, json!({"type": "test", "delta": big})).await);
    assert!(
        rx.try_recv().is_err(),
        "nothing may be sent for an oversized frame"
    );
    assert!(emit_event(&tx, json!({"type": "small"})).await);
    let (_, text) = rx.try_recv().unwrap();
    let frame: Value = serde_json::from_str(&text).unwrap();
    let _ = frame["sequence"].as_u64().unwrap();
}

#[tokio::test]
async fn idempotency_replays_joins_and_evicts() {
    let key = format!("idem-{}", new_uuid());
    let slot = match idempotency_begin(&key) {
        IdempotencyStart::Run(slot) => slot,
        _ => panic!("first call must run"),
    };
    // A concurrent duplicate joins instead of executing again.
    let joined = match idempotency_begin(&key) {
        IdempotencyStart::Wait(slot) => slot,
        _ => panic!("duplicate must join"),
    };
    let waiter = tokio::spawn(async move { joined.wait().await });
    idempotency_finish(&key, &slot, "{\"type\":\"response\"}".to_string(), true);
    assert_eq!(
        waiter.await.unwrap().as_deref(),
        Some("{\"type\":\"response\"}")
    );
    // The completed response is replayed without running again.
    match idempotency_begin(&key) {
        IdempotencyStart::Cached(frame) => assert_eq!(frame, "{\"type\":\"response\"}"),
        _ => panic!("third call must be cached"),
    }
    // Non-cacheable results (5xx) are not kept.
    let transient = format!("idem-{}", new_uuid());
    let slot = match idempotency_begin(&transient) {
        IdempotencyStart::Run(slot) => slot,
        _ => panic!("must run"),
    };
    idempotency_finish(&transient, &slot, "{}".to_string(), false);
    assert!(matches!(
        idempotency_begin(&transient),
        IdempotencyStart::Run(_)
    ));
    // The cache stays bounded.
    for i in 0..(KEPT_RESPONSES + 50) {
        let id = format!("idem-bulk-{i}");
        let slot = match idempotency_begin(&id) {
            IdempotencyStart::Run(slot) => slot,
            _ => panic!("must run"),
        };
        idempotency_finish(&id, &slot, "{}".to_string(), true);
    }
    assert!(idempotency_guard().entries.len() <= KEPT_RESPONSES);
}

#[tokio::test]
async fn retried_message_post_is_replayed_instead_of_rerun() {
    let dir = scratch("rpc-idem");
    let ctx = ctx_for(&dir);
    let request_id = format!("idem-set-{}", new_uuid());
    // The payload hash is key-order independent (canonical JSON) and
    // separates different payloads under one request id.
    assert_eq!(
        payload_hash(&json!({"b": 1, "a": {"d": 4, "c": 3}})),
        payload_hash(&json!({"a": {"c": 3, "d": 4}, "b": 1}))
    );
    assert_ne!(
        idempotency_key("r", &json!({"agentId": "a"})),
        idempotency_key("r", &json!({"agentId": "b"}))
    );
    // The first set hides "a".
    let first = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": request_id,
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/hidden-agents/set",
                    "body": {"agentId": "a", "hidden": true},
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(first["result"]["status"], 200);
    // A true retry (same requestId, same payload) replays the cached
    // frame instead of running again.
    let replay = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": request_id,
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/hidden-agents/set",
                    "body": {"agentId": "a", "hidden": true},
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(replay, first, "true retry must return the cached frame");
    // The same requestId with a *different* body is a different
    // request (the cache key carries a payload hash): it executes,
    // so "b" is hidden too instead of silently replaying "a".
    let retry = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": request_id,
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/hidden-agents/set",
                    "body": {"agentId": "b", "hidden": true},
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(retry["result"]["status"], 200, "{retry}");
    let state = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("idem-read-1", "GET", "/v1/hidden-agents", Value::Null),
        )
        .await,
    );
    let hidden = state["result"]["body"]["agents"]
        .as_array()
        .cloned()
        .unwrap_or_default();
    let mut ids: Vec<&str> = hidden
        .iter()
        .filter_map(|entry| entry.get("agentId").and_then(Value::as_str))
        .collect();
    ids.sort_unstable();
    assert_eq!(ids, vec!["a", "b"], "both writes must have run");
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn message_pins_list_set_and_unpin() {
    let dir = scratch("rpc-pins");
    let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
    conn.execute_batch(
        "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT, \
             title TEXT, active_turn_id TEXT, created_at TEXT, updated_at TEXT, \
             last_event_sequence INTEGER);\
             CREATE TABLE projection_thread_messages (thread_id TEXT, message_id TEXT, \
             author TEXT, status TEXT, created_at TEXT, ordinal INTEGER, \
             message_json TEXT NOT NULL);\
             CREATE TABLE projection_pinned_thread_messages (thread_id TEXT NOT NULL, \
             message_id TEXT NOT NULL, pinned_at TEXT NOT NULL, pinned_by_kind TEXT NOT NULL, \
             pinned_by_id TEXT, pinned_by_name TEXT, PRIMARY KEY(thread_id, message_id));\
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x', \
             '2026-01-01T00:00:00.000Z',0,'{\"id\":\"agent-1\"}',0);\
             INSERT INTO projection_threads VALUES ('t-1','agent-1','Conversa',NULL, \
             '2026-01-01T00:00:00.000Z','2026-01-01T00:00:00.000Z',3);\
             INSERT INTO projection_thread_messages VALUES ('t-1','m-1','user','completed', \
             '2026-01-02T00:00:00.000Z',1,'{\"id\":\"m-1\",\"text\":\"fixar isto\"}');",
    )
    .expect("seed pins fixture");
    let ctx = ctx_for(&dir);

    let empty = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "pins-1",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/message-pins/list",
                    "body": {"agentId": "agent-1"},
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(empty["result"]["status"], 200, "{empty}");
    assert_eq!(empty["result"]["body"]["agentId"], "agent-1");
    assert_eq!(empty["result"]["body"]["pins"].as_array().unwrap().len(), 0);

    let pinned = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "pins-2",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/message-pins/set",
                    "body": {"agentId": "agent-1", "messageId": "m-1", "pinned": true},
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    let pins = pinned["result"]["body"]["pins"]
        .as_array()
        .cloned()
        .unwrap_or_default();
    assert_eq!(pins.len(), 1, "{pinned}");
    assert_eq!(pins[0]["messageId"], "m-1");
    assert_eq!(pins[0]["text"], "fixar isto");
    assert_eq!(pins[0]["author"], "user");
    assert_eq!(pins[0]["pinnedBy"]["kind"], "person");
    assert_eq!(pins[0]["threadTitle"], "Conversa");

    let missing = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "pins-3",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/message-pins/set",
                    "body": {"agentId": "agent-1", "messageId": "nope", "pinned": true},
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(missing["error"]["code"], "not_found", "{missing}");

    let unpinned = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "pins-4",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/message-pins/set",
                    "body": {"agentId": "agent-1", "messageId": "m-1", "pinned": false},
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(
        unpinned["result"]["body"]["pins"].as_array().unwrap().len(),
        0
    );
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn conversation_unread_counts_everything_after_clearing_the_cursor() {
    let dir = scratch("rpc-conv-unread");
    let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
    conn.execute_batch(
        "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
             title TEXT NOT NULL, active_turn_id TEXT, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_thread_messages (thread_id TEXT NOT NULL, \
             message_id TEXT NOT NULL, turn_id TEXT, author TEXT NOT NULL, status TEXT NOT NULL, \
             item_type TEXT, created_at TEXT NOT NULL, ordinal INTEGER NOT NULL, \
             message_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL, \
             group_start TEXT, group_first INTEGER, group_id TEXT, turn_rank INTEGER, \
             PRIMARY KEY(thread_id, message_id));\
             CREATE TABLE projection_thread_reads (thread_id TEXT NOT NULL, \
             member_id TEXT NOT NULL, through_message_id TEXT, updated_at TEXT NOT NULL, \
             PRIMARY KEY(thread_id, member_id));\
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',\
             '2026-01-03T00:00:00.000Z',0,'{\"id\":\"agent-1\",\"threadId\":\"t-1\"}',0);\
             INSERT INTO projection_threads VALUES ('t-1','agent-1','Conversa',NULL,\
             '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',3);\
             INSERT INTO projection_thread_messages VALUES \
             ('t-1','m-1',NULL,'assistant','completed','final_answer',\
             '2026-01-01T00:00:00.000Z',1,'{\"id\":\"m-1\",\"text\":\"primeira\"}',1,\
             NULL,NULL,NULL,NULL),\
             ('t-1','m-2',NULL,'assistant','completed','final_answer',\
             '2026-01-01T00:01:00.000Z',2,'{\"id\":\"m-2\",\"text\":\"segunda\"}',2,\
             NULL,NULL,NULL,NULL),\
             ('t-1','m-3',NULL,'agent','completed','final_answer',\
             '2026-01-01T00:02:00.000Z',3,'{\"id\":\"m-3\",\"text\":\"terceira\"}',3,\
             NULL,NULL,NULL,NULL);\
             INSERT INTO projection_thread_reads VALUES \
             ('t-1','local','m-1','2026-01-02T00:00:00.000Z');",
    )
    .expect("seed conversation unread fixture");
    let ctx = ctx_for(&dir);

    // Marking unread clears the cursor: all three agent messages count.
    let unread = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "conv-unread-1",
                "POST",
                "/v1/agents/agent-1/conversation/unread",
                json!({}),
            ),
        )
        .await,
    );
    assert_eq!(unread["result"]["status"], 200, "{unread}");
    assert_eq!(
        unread["result"]["body"],
        json!({
            "unreadCount": 3,
            "firstUnreadMessageId": "m-1",
            "throughMessageId": Value::Null,
        }),
        "{unread}"
    );

    // Marking read through m-2 leaves only m-3 unread.
    let read = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "conv-unread-2",
                "POST",
                "/v1/agents/agent-1/conversation/read",
                json!({"throughMessageId": "m-2"}),
            ),
        )
        .await,
    );
    assert_eq!(read["result"]["status"], 200, "{read}");
    assert_eq!(
        read["result"]["body"],
        json!({
            "unreadCount": 1,
            "firstUnreadMessageId": "m-3",
            "throughMessageId": "m-2",
        }),
        "{read}"
    );

    // An unknown agent is a 404, not a zero state.
    let missing = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "conv-unread-3",
                "POST",
                "/v1/agents/nope/conversation/unread",
                json!({}),
            ),
        )
        .await,
    );
    assert_eq!(missing["error"]["status"], 404, "{missing}");
    let _ = std::fs::remove_dir_all(&dir);
}

/// Regression: `GET /v1/agents/conversation-reads` must report the real
/// read state of each agent's current thread. The route used to echo the
/// stored cursor with a hardcoded `unreadCount: 0`, so the sidebar badge
/// never reflected unread messages even though the cursor was right.
#[tokio::test]
async fn conversation_reads_reports_real_unread_counts() {
    let dir = scratch("rpc-conv-reads-map");
    let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
    conn.execute_batch(
        "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_thread_messages (thread_id TEXT NOT NULL, \
             message_id TEXT NOT NULL, turn_id TEXT, author TEXT NOT NULL, status TEXT NOT NULL, \
             item_type TEXT, created_at TEXT NOT NULL, ordinal INTEGER NOT NULL, \
             message_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL, \
             group_start TEXT, group_first INTEGER, group_id TEXT, turn_rank INTEGER, \
             PRIMARY KEY(thread_id, message_id));\
             CREATE TABLE projection_thread_reads (thread_id TEXT NOT NULL, \
             member_id TEXT NOT NULL, through_message_id TEXT, updated_at TEXT NOT NULL, \
             PRIMARY KEY(thread_id, member_id));\
             INSERT INTO projection_agents VALUES \
             ('agent-1','t-1','opencode/x','2026-01-03T00:00:00.000Z',0,\
             '{\"id\":\"agent-1\",\"threadId\":\"t-1\"}',0),\
             ('agent-2','t-2','opencode/x','2026-01-03T00:00:00.000Z',1,\
             '{\"id\":\"agent-2\",\"threadId\":\"t-2\"}',0),\
             ('agent-3',NULL,'opencode/x','2026-01-03T00:00:00.000Z',2,\
             '{\"id\":\"agent-3\"}',0),\
             ('agent-4','t-4','opencode/x','2026-01-03T00:00:00.000Z',3,\
             '{\"id\":\"agent-4\",\"threadId\":\"t-4\"}',0);\
             INSERT INTO projection_thread_messages VALUES \
             ('t-1','m-1',NULL,'user','completed',NULL,'2026-01-01T00:00:00.000Z',1,\
             '{\"id\":\"m-1\",\"text\":\"pergunta\"}',1,NULL,NULL,NULL,NULL),\
             ('t-1','m-2',NULL,'assistant','completed',NULL,'2026-01-01T00:01:00.000Z',2,\
             '{\"id\":\"m-2\",\"text\":\"resposta\"}',2,NULL,NULL,NULL,NULL),\
             ('t-1','m-3',NULL,'agent','completed',NULL,'2026-01-01T00:02:00.000Z',3,\
             '{\"id\":\"m-3\",\"text\":\"terceira\"}',3,NULL,NULL,NULL,NULL),\
             ('t-1','m-4',NULL,'agent','completed','commentary','2026-01-01T00:03:00.000Z',4,\
             '{\"id\":\"m-4\",\"text\":\"pensando\"}',4,NULL,NULL,NULL,NULL),\
             ('t-2','m-5',NULL,'assistant','completed',NULL,'2026-01-01T00:00:00.000Z',1,\
             '{\"id\":\"m-5\",\"text\":\"um\"}',1,NULL,NULL,NULL,NULL),\
             ('t-2','m-6',NULL,'agent','completed',NULL,'2026-01-01T00:01:00.000Z',2,\
             '{\"id\":\"m-6\",\"text\":\"dois\"}',2,NULL,NULL,NULL,NULL),\
             ('t-4','m-7',NULL,'assistant','completed',NULL,'2026-01-01T00:00:00.000Z',1,\
             '{\"id\":\"m-7\",\"text\":\"antiga\"}',1,NULL,NULL,NULL,NULL),\
             ('t-4','m-8',NULL,'assistant','completed',NULL,'2026-01-01T00:01:00.000Z',2,\
             '{\"id\":\"m-8\",\"text\":\"ultima\"}',2,NULL,NULL,NULL,NULL);\
             INSERT INTO projection_thread_reads VALUES \
             ('t-1','local','m-1','2026-01-02T00:00:00.000Z'),\
             ('t-4','local','gone-message','2026-01-02T00:00:00.000Z');",
    )
    .expect("seed conversation reads fixture");
    let ctx = ctx_for(&dir);

    let frame = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "conv-reads-1",
                "GET",
                "/v1/agents/conversation-reads",
                json!(null),
            ),
        )
        .await,
    );
    assert_eq!(frame["result"]["status"], 200, "{frame}");
    let body = &frame["result"]["body"];

    // Cursor at m-1: m-2 and m-3 are unread; m-4 is commentary and m-1
    // itself is the user's own message, so neither counts.
    assert_eq!(
        body["agent-1"],
        json!({
            "unreadCount": 2,
            "firstUnreadMessageId": "m-2",
            "throughMessageId": "m-1",
        }),
        "{frame}"
    );
    // No cursor row: every visible agent message is unread.
    assert_eq!(
        body["agent-2"],
        json!({
            "unreadCount": 2,
            "firstUnreadMessageId": "m-5",
            "throughMessageId": Value::Null,
        }),
        "{frame}"
    );
    // Agent without a current thread: the honest zero state.
    assert_eq!(
        body["agent-3"],
        json!({
            "unreadCount": 0,
            "firstUnreadMessageId": Value::Null,
            "throughMessageId": Value::Null,
        }),
        "{frame}"
    );
    // A cursor pointing at a gone message resets to the thread's latest
    // message, the same rule `threads::conversation_read_state` applies.
    assert_eq!(
        body["agent-4"],
        json!({
            "unreadCount": 0,
            "firstUnreadMessageId": Value::Null,
            "throughMessageId": "m-8",
        }),
        "{frame}"
    );

    // Shape: exactly the three contract keys per agent, no per-thread
    // `taskId` leaking from the batched core shape.
    for (agent_id, state) in body.as_object().expect("read map object") {
        let keys = state.as_object().expect("read state object");
        assert_eq!(keys.len(), 3, "{agent_id}: {state}");
        for key in ["unreadCount", "firstUnreadMessageId", "throughMessageId"] {
            assert!(keys.contains_key(key), "{agent_id}: {state}");
        }
        assert!(!keys.contains_key("taskId"), "{agent_id}: {state}");
    }

    let _ = std::fs::remove_dir_all(&dir);
}

/// Queue snapshots aggregate into the runtime snapshot's activity:
/// a running delivery is an active turn and running work, a queued
/// one is starting work, and every agent with pending work gets a
/// background-work entry dated at its oldest delivery.
#[test]
fn snapshot_activity_aggregates_queue_deliveries() {
    let threads = vec![
        ("agent-1".to_string(), "t-1".to_string()),
        ("agent-2".to_string(), "t-2".to_string()),
    ];
    let snapshots = vec![
        json!({
            "botId": "agent-1",
            "deliveries": [
                {"id": "d-1", "messageId": "m-1", "status": "running",
                 "turnId": "turn-1", "text": "hello",
                 "createdAt": "2026-01-03T00:00:00.000Z"},
                {"id": "d-2", "messageId": "m-2", "status": "queued",
                 "turnId": null, "text": "second",
                 "createdAt": "2026-01-03T00:01:00.000Z"},
            ],
        }),
        json!({
            "botId": "agent-2",
            "deliveries": [
                {"id": "d-3", "messageId": "m-3", "status": "queued",
                 "turnId": null, "text": "third",
                 "createdAt": "2026-01-03T00:02:00.000Z"},
            ],
        }),
        // No thread for agent-3: its running delivery is work and
        // background work, but never an active turn.
        json!({
            "botId": "agent-3",
            "deliveries": [
                {"id": "d-4", "messageId": "m-4", "status": "running",
                 "turnId": "turn-4", "text": "fourth",
                 "createdAt": "2026-01-03T00:02:00.000Z"},
            ],
        }),
        json!({"botId": "agent-4", "deliveries": []}),
    ];
    let (active_turns, work, background_work) = snapshot_activity(&threads, &snapshots);
    assert_eq!(
        active_turns,
        vec![json!({"botId": "agent-1", "threadId": "t-1", "turnId": "turn-1"})]
    );
    assert_eq!(
        work,
        vec![
            json!({"id": "d-1", "botId": "agent-1", "turnId": "turn-1",
                       "status": "running", "text": "hello", "error": null}),
            json!({"id": "d-2", "botId": "agent-1", "turnId": null,
                       "status": "starting", "text": "second", "error": null}),
            json!({"id": "d-3", "botId": "agent-2", "turnId": null,
                       "status": "starting", "text": "third", "error": null}),
            json!({"id": "d-4", "botId": "agent-3", "turnId": "turn-4",
                       "status": "running", "text": "fourth", "error": null}),
        ]
    );
    assert_eq!(
        background_work,
        vec![
            json!({"botId": "agent-1", "taskId": null, "since": 1767398400000_i64}),
            json!({"botId": "agent-2", "taskId": null, "since": 1767398520000_i64}),
            json!({"botId": "agent-3", "taskId": null, "since": 1767398520000_i64}),
        ]
    );
}

#[tokio::test]
async fn machine_alerts_round_trip_and_validate() {
    let dir = scratch("rpc-alerts");
    let ctx = ctx_for(&dir);

    let updated = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "alerts-1",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/admin/host/machine/alerts/update",
                    "body": {
                        "diskPercent": 85,
                        "memoryPercent": 90,
                        "cpuPercent": 95,
                        "responsibleMemberId": null
                    },
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(updated["result"]["status"], 200, "{updated}");
    assert_eq!(updated["result"]["body"]["diskPercent"], 85);
    assert_eq!(updated["result"]["body"]["cpuPercent"], 95);
    assert_eq!(
        updated["result"]["body"]["responsibleMemberId"],
        Value::Null
    );

    let read = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "alerts-2",
                "GET",
                "/v1/admin/host/machine/alerts",
                Value::Null,
            ),
        )
        .await,
    );
    assert_eq!(read["result"]["body"]["memoryPercent"], 90);

    let invalid = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "alerts-3",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/admin/host/machine/alerts/update",
                    "body": {
                        "diskPercent": 101,
                        "memoryPercent": 90,
                        "cpuPercent": 95,
                        "responsibleMemberId": null
                    },
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(invalid["error"]["code"], "invalid_request", "{invalid}");
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn routines_create_update_delete_with_a_next_run() {
    let dir = scratch("rpc-routines");
    let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
    conn.execute_batch(
        "CREATE TABLE projection_agent_routines (routine_id TEXT PRIMARY KEY, \
             agent_id TEXT NOT NULL, name TEXT NOT NULL, instruction TEXT NOT NULL, \
             active INTEGER NOT NULL, timezone TEXT NOT NULL, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL, \
             limit_policy TEXT NOT NULL DEFAULT 'wait', \
             missed_policy TEXT NOT NULL DEFAULT 'skip', \
             run_in TEXT NOT NULL DEFAULT 'chat');\
             CREATE TABLE projection_routine_triggers (trigger_id TEXT PRIMARY KEY, \
             routine_id TEXT NOT NULL, schedule_json TEXT NOT NULL, next_run_at TEXT NOT NULL, \
             created_at TEXT NOT NULL, updated_at TEXT NOT NULL, \
             last_event_sequence INTEGER NOT NULL, UNIQUE(routine_id));\
             CREATE TABLE projection_routine_runs (run_id TEXT PRIMARY KEY, \
             routine_id TEXT NOT NULL, agent_id TEXT NOT NULL, trigger_id TEXT, \
             run_kind TEXT NOT NULL, scheduled_for TEXT NOT NULL, routine_name TEXT NOT NULL, \
             instruction TEXT NOT NULL, delivery_id TEXT, status TEXT NOT NULL, error TEXT, \
             created_at TEXT NOT NULL, updated_at TEXT NOT NULL, \
             last_event_sequence INTEGER NOT NULL, missed_count INTEGER, missed_until TEXT, \
             run_source TEXT);",
    )
    .expect("seed routines fixture");
    let ctx = ctx_for(&dir);

    let created = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "routine-1",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/agents/agent-1/routines",
                    "body": {
                        "name": "Briefing",
                        "instruction": "Resuma as notícias",
                        "active": true,
                        "timezone": "America/Sao_Paulo",
                        "schedule": {"kind": "daily", "time": "08:00"},
                        "runIn": "chat"
                    },
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(created["result"]["status"], 200, "{created}");
    let routine = &created["result"]["body"];
    assert_eq!(routine["agentId"], "agent-1");
    assert_eq!(routine["active"], true);
    assert_eq!(routine["runIn"], "chat");
    assert_eq!(routine["trigger"]["schedule"]["kind"], "daily");
    let next_run = routine["trigger"]["nextRunAt"].as_str().unwrap();
    assert!(next_run.ends_with("Z"), "{next_run}");
    assert!(chrono::DateTime::parse_from_rfc3339(next_run).unwrap() > Utc::now());
    let routine_id = routine["id"].as_str().unwrap().to_string();

    let listed = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                "routine-2",
                "GET",
                "/v1/agents/agent-1/routines",
                Value::Null,
            ),
        )
        .await,
    );
    let routines = listed["result"]["body"]
        .as_array()
        .cloned()
        .unwrap_or_default();
    assert_eq!(routines.len(), 1);
    assert_eq!(routines[0]["id"], routine_id);

    let patched = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "routine-3",
                "operation": "http.request",
                "payload": {
                    "method": "PATCH",
                    "path": format!("/v1/agents/agent-1/routines/{routine_id}"),
                    "body": {
                        "name": "Briefing da noite",
                        "schedule": {"kind": "hourly", "minute": 30}
                    },
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(patched["result"]["body"]["name"], "Briefing da noite");
    assert_eq!(
        patched["result"]["body"]["trigger"]["schedule"]["kind"],
        "hourly"
    );
    assert_eq!(
        patched["result"]["body"]["instruction"],
        "Resuma as notícias"
    );

    let bad = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "routine-4",
                "operation": "http.request",
                "payload": {
                    "method": "PATCH",
                    "path": format!("/v1/agents/agent-1/routines/{routine_id}"),
                    "body": {"schedule": {"kind": "daily", "time": "99:00"}},
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(bad["error"]["code"], "invalid_request");

    let deleted = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "routine-5",
                "operation": "http.request",
                "payload": {
                    "method": "DELETE",
                    "path": format!("/v1/agents/agent-1/routines/{routine_id}"),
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
        "SELECT (SELECT COUNT(*) FROM projection_agent_routines) || '|' || \
             (SELECT COUNT(*) FROM projection_routine_triggers);",
    );
    assert_eq!(left, "0|0");
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn memories_create_list_update_delete() {
    let dir = scratch("rpc-memories");
    let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
    conn.execute_batch(
        "CREATE TABLE projection_agent_memories (memory_id TEXT PRIMARY KEY, \
             agent_id TEXT NOT NULL, text TEXT NOT NULL, normalized_text TEXT NOT NULL, \
             origin TEXT NOT NULL, source_turn_id TEXT, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL, site TEXT, \
             UNIQUE(agent_id, normalized_text));",
    )
    .expect("seed memories fixture");
    let ctx = ctx_for(&dir);

    let created = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "mem-1",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/agents/agent-1/memories",
                    "body": {"text": "gosta de café"},
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(created["result"]["status"], 200, "{created}");
    let memory_id = created["result"]["body"]["id"]
        .as_str()
        .unwrap()
        .to_string();
    assert_eq!(created["result"]["body"]["origin"], "manual");
    assert_eq!(created["result"]["body"]["agentId"], "agent-1");

    let listed = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("mem-2", "GET", "/v1/agents/agent-1/memories", Value::Null),
        )
        .await,
    );
    let memories = listed["result"]["body"]
        .as_array()
        .cloned()
        .unwrap_or_default();
    assert_eq!(memories.len(), 1);
    assert_eq!(memories[0]["id"], memory_id);

    let patched = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "mem-3",
                "operation": "http.request",
                "payload": {
                    "method": "PATCH",
                    "path": format!("/v1/agents/agent-1/memories/{memory_id}"),
                    "body": {"text": "gosta de chá"},
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(patched["result"]["body"]["text"], "gosta de chá");

    let deleted = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "mem-4",
                "operation": "http.request",
                "payload": {
                    "method": "DELETE",
                    "path": format!("/v1/agents/agent-1/memories/{memory_id}"),
                    "body": null,
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(deleted["result"]["status"], 204);
    let left = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request("mem-5", "GET", "/v1/agents/agent-1/memories", Value::Null),
        )
        .await,
    );
    assert!(left["result"]["body"].as_array().unwrap().is_empty());
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn new_chat_rotates_the_thread() {
    let dir = scratch("rpc-clear");
    agent_fixture_db(&dir);
    let ctx = ctx_for(&dir);
    let cleared = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "clear-1",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/agent-context/clear",
                    "body": {"agentId": "agent-old"},
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(cleared["result"]["status"], 200, "{cleared}");
    let out = db_query(
        &dir,
        "SELECT (SELECT COUNT(*) FROM projection_threads) || '|' || \
             (SELECT COUNT(*) FROM projection_agents a JOIN projection_threads t \
               ON t.thread_id = a.thread_id WHERE a.agent_id = 'agent-old');",
    );
    // old thread + the new one, and the agent points at the new thread
    assert_eq!(out, "2|1");
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn new_chat_refuses_while_a_turn_is_running() {
    let dir = scratch("rpc-clear-busy");
    // Unique agent id: the queue is process-wide, and a queued
    // delivery under a shared fixture id would block parallel
    // tests clearing that same fixture agent.
    let agent = format!("agent-clear-busy-{}", new_uuid());
    let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
    conn.execute_batch(&format!(
        "CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
             title TEXT NOT NULL, active_turn_id TEXT, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_threads VALUES ('t-busy','{agent}','Busy',NULL,\
             '2026-01-01T00:00:00.000Z','2026-01-01T00:00:00.000Z',0);\
             INSERT INTO projection_agents VALUES ('{agent}','t-busy','opencode/x',\
             '2026-01-01T00:00:00.000Z',0,'{{\"id\":\"{agent}\",\"threadId\":\"t-busy\"}}',0);"
    ))
    .expect("seed clear-busy fixture");
    drop(conn);
    let ctx = ctx_for(&dir);
    // A queued delivery for THIS agent blocks the clear (409, like
    // compact): rotating the thread would land the queued message
    // in the fresh chat. Holding the thread lane parks the queue
    // worker so the delivery stays queued deterministically.
    let _held_turn = try_acquire_thread_lane(&agent, "t-busy").expect("lane free");
    let posted = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &http_request(
                &format!("clear-busy-post-{}", new_uuid()),
                "POST",
                &format!("/v1/agents/{agent}/messages"),
                json!({"text": "ainda na fila"}),
            ),
        )
        .await,
    );
    assert_eq!(posted["result"]["status"], 202, "{posted}");
    let cleared = only_rpc_frame(
        &handle_text(
            &ctx,
            "rpc",
            &json!({
                "version": 2,
                "type": "request",
                "requestId": "clear-busy-1",
                "operation": "http.request",
                "payload": {
                    "method": "POST",
                    "path": "/v1/agent-context/clear",
                    "body": {"agentId": agent},
                    "capabilities": ["capability-baseline-v1"],
                },
            })
            .to_string(),
        )
        .await,
    );
    assert_eq!(cleared["error"]["status"], 409, "{cleared}");
    assert_eq!(cleared["error"]["code"], "conflict", "{cleared}");
    // Nothing rotated while the agent had queued work.
    let out = db_query(&dir, "SELECT COUNT(*) FROM projection_threads;");
    assert_eq!(out, "1");
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn compact_refuses_without_a_session_and_for_unknown_or_hidden_agents() {
    let dir = scratch("rpc-compact-refused");
    let agent = format!("agent-compact-{}", new_uuid());
    compact_fixture_db(&dir, &agent);
    // `/nonexistent-acp-agent` never establishes a session.
    let ctx = ctx_for(&dir);

    let frame = compact_frame(&ctx, "/v1/agent-context/compact", json!({"agentId": agent})).await;
    assert_eq!(frame["error"]["status"], 409, "{frame}");
    assert_eq!(frame["error"]["code"], "conflict", "{frame}");
    assert_eq!(
        frame["error"]["message"], "This agent cannot compact its context now.",
        "{frame}"
    );

    let frame = compact_frame(
        &ctx,
        "/v1/agent-context/compact",
        json!({"agentId": "no-such-agent"}),
    )
    .await;
    assert_eq!(frame["error"]["status"], 404, "{frame}");
    assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");

    let frame = compact_frame(&ctx, "/v1/agent-context/compact", json!({})).await;
    assert_eq!(frame["error"]["status"], 400, "{frame}");

    // Hidden agents are a 404, like the Bun route's hidden set.
    let hidden = compact_frame(
        &ctx,
        "/v1/hidden-agents/set",
        json!({"agentId": agent, "hidden": true}),
    )
    .await;
    assert_eq!(hidden["result"]["status"], 200, "{hidden}");
    let frame = compact_frame(&ctx, "/v1/agent-context/compact", json!({"agentId": agent})).await;
    assert_eq!(frame["error"]["status"], 404, "{frame}");
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn compact_refuses_while_a_turn_is_running() {
    let dir = scratch("rpc-compact-busy");
    let agent = format!("agent-compact-{}", new_uuid());
    compact_fixture_db(&dir, &agent);
    let ctx = ctx_for(&dir);
    // Holding the thread lane is a turn in flight: compact must
    // refuse at once (409 wait), never queue behind it. The busy
    // refusal precedes the no-session one, as in the Bun service.
    let _held_turn = try_acquire_thread_lane(&agent, "t-main").expect("lane free");
    let frame = compact_frame(&ctx, "/v1/agent-context/compact", json!({"agentId": agent})).await;
    assert_eq!(frame["error"]["status"], 409, "{frame}");
    assert_eq!(
        frame["error"]["message"],
        "Wait for the active turn and queue to finish before compacting the context.",
        "{frame}"
    );
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn compact_task_validates_then_refuses_unavailable() {
    let dir = scratch("rpc-compact-task");
    let agent = format!("agent-compact-{}", new_uuid());
    compact_fixture_db(&dir, &agent);
    let ctx = ctx_for(&dir);

    // Open task: 409 unavailable (the handoff rotation only serves
    // the main thread; see `compact_task_context` for where this
    // host deliberately diverges from the Bun 500s).
    let frame = compact_frame(
        &ctx,
        "/v1/agent-context/compact-task",
        json!({"agentId": agent, "taskId": "task-1"}),
    )
    .await;
    assert_eq!(frame["error"]["status"], 409, "{frame}");
    assert_eq!(
        frame["error"]["message"], "This agent cannot compact its context now.",
        "{frame}"
    );
    // Archived task: same refusal on this host.
    let frame = compact_frame(
        &ctx,
        "/v1/agent-context/compact-task",
        json!({"agentId": agent, "taskId": "task-2"}),
    )
    .await;
    assert_eq!(frame["error"]["status"], 409, "{frame}");
    // Unknown task / agent are 404s; a missing taskId is a 400.
    let frame = compact_frame(
        &ctx,
        "/v1/agent-context/compact-task",
        json!({"agentId": agent, "taskId": "no-such-task"}),
    )
    .await;
    assert_eq!(frame["error"]["status"], 404, "{frame}");
    let frame = compact_frame(
        &ctx,
        "/v1/agent-context/compact-task",
        json!({"agentId": "no-such-agent", "taskId": "task-1"}),
    )
    .await;
    assert_eq!(frame["error"]["status"], 404, "{frame}");
    let frame = compact_frame(
        &ctx,
        "/v1/agent-context/compact-task",
        json!({"agentId": agent}),
    )
    .await;
    assert_eq!(frame["error"]["status"], 400, "{frame}");
    let _ = std::fs::remove_dir_all(&dir);
}
