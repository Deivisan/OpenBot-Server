//! Agent thread requests surface — `agent-thread-requests-v1`
//! (`POST /v1/agent-thread-requests/list`). Wire shape follows the
//! codec in `packages/contracts/src/team-protocol/
//! agent-thread-requests-v1.ts`: `{agentId}` in,
//! `{agentId, threads: [{taskId, requests: [{messageId,
//! recipientAgentId, status}]}]}` out, at most 50 requests.
//!
//! Source of truth is the host's real per-agent queue
//! (`crate::queue`): every pending or running delivery of the agent
//! becomes one awaited reply. The queue is keyed by agent and carries
//! no thread id — entries are replayed through the normal turn path
//! and `send_chat` resolves the agent's current thread at turn time —
//! so each request is attributed to the agent's current thread
//! (`projection_agents.thread_id`, via `threads::require_agent`)
//! mapped to its public task id with `threads::canonical_task_id`
//! (`legacy_task_id` when the registry knows one, else the thread id).
//! Status mapping: queue `running` -> `running`, any other pending
//! entry -> `queued`. The queue has no `starting` state (a
//! claimed-but-not-yet-marked head still reads `queued` in the
//! snapshot), so `starting` is in the contract enum but never emitted
//! here.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod thread_requests` in rpc.rs) so it can reuse the dispatch
//! helpers without widening their visibility.

use openbot_core::threads::{body_id, canonical_task_id, require_agent};
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// `AGENT_THREAD_REQUESTS_LIMIT` in the codec.
const REQUESTS_LIMIT: usize = 50;

/// Queue status onto the contract awaited-reply states. The queue only
/// knows `queued`/`running`; anything pending that is not running is
/// reported as `queued` (see the module header for `starting`).
fn request_status(queue_status: &str) -> &'static str {
    match queue_status {
        "running" => "running",
        _ => "queued",
    }
}

/// `POST /v1/agent-thread-requests/list` `{agentId}` ->
/// `{agentId, threads}` grouping the agent's queued/running deliveries
/// under the task id of its current thread (empty when the queue has
/// nothing pending).
pub async fn list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let current_thread = require_agent(ctx, &agent_id).await?;
    let snapshot = openbot_queue::queue::snapshot(&agent_id).await;
    let deliveries = snapshot
        .get("deliveries")
        .and_then(Value::as_array)
        .cloned()
        .unwrap_or_default();
    if deliveries.is_empty() {
        return Ok(json!({"agentId": agent_id, "threads": []}));
    }
    // No queued entry names its thread (see the module header), so the
    // whole line is attributed to the agent's current thread — the same
    // resolution `send_chat` applies when the worker runs the turn.
    let thread_id = current_thread
        .filter(|value| !value.is_empty())
        .unwrap_or_else(|| agent_id.clone());
    let task_id = canonical_task_id(ctx, &thread_id, &thread_id, None).await;
    let mut requests = Vec::new();
    for delivery in deliveries.iter().take(REQUESTS_LIMIT) {
        let Some(message_id) = delivery
            .get("messageId")
            .and_then(Value::as_str)
            .filter(|value| is_identifier(value))
        else {
            continue;
        };
        let recipient = delivery
            .get("recipientAgentId")
            .and_then(Value::as_str)
            .filter(|value| is_identifier(value))
            .unwrap_or(&agent_id)
            .to_string();
        requests.push(json!({
            "messageId": message_id,
            "recipientAgentId": recipient,
            "status": request_status(
                delivery.get("status").and_then(Value::as_str).unwrap_or("queued")
            ),
        }));
    }
    if requests.is_empty() {
        return Ok(json!({"agentId": agent_id, "threads": []}));
    }
    Ok(json!({
        "agentId": agent_id,
        "threads": [{"taskId": task_id, "requests": requests}],
    }))
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{}", new_uuid()));
        std::fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

    fn ctx_for(dir: &Path) -> Ctx {
        Ctx {
            acp: Arc::new(Acp::new("/nonexistent-acp-agent".to_string())),
            workdir: dir.to_path_buf(),
            user_data: dir.to_path_buf(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(openbot_core::files::Store::new(dir)),
        }
    }

    /// One RPC round-trip with a fresh requestId (the idempotency cache
    /// is process-wide, so reused ids would replay cached frames).
    async fn rpc_frame(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("thread-requests-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": method,
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        let frames = handle_text(ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    /// One agent whose current thread is `t-req` (no registry table, so
    /// the public task id for the thread is the thread id itself).
    fn agents_fixture_db(dir: &Path, agent: &str) {
        let agent_json = format!("{{\"id\":\"{agent}\",\"threadId\":\"t-req\"}}");
        let sql = format!(
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_agents VALUES \
             ('{agent}','t-req','opencode/x','2026-01-03T00:00:00.000Z',0,\
             '{agent_json}',0);"
        );
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(sql)
            .status()
            .expect("sqlite3");
        assert!(status.success(), "agents fixture");
    }

    /// A delivery pending in the agent's real queue shows up as one
    /// `queued` request under the current thread's task id.
    #[tokio::test]
    async fn queued_delivery_appears_as_a_request() {
        let dir = scratch("thread-requests-queued");
        // Own agent id: the queue is process-wide keyed by agent, so
        // sharing one across parallel tests would leak entries.
        let agent = format!("agent-requests-{}", new_uuid());
        agents_fixture_db(&dir, &agent);
        let ctx = ctx_for(&dir);
        let entry = build_queued_entry(&ctx, &agent, &json!({"text": "pergunta enfileirada"}))
            .expect("queued entry");
        let message_id = entry.message_id.clone();
        openbot_queue::queue::enqueue(&agent, entry).await;

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-thread-requests/list",
            json!({"agentId": &agent}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["agentId"], agent, "{frame}");
        let threads = body["threads"].as_array().expect("threads array");
        assert_eq!(threads.len(), 1, "{frame}");
        assert_eq!(threads[0]["taskId"], "t-req", "{frame}");
        let requests = threads[0]["requests"].as_array().expect("requests array");
        assert_eq!(requests.len(), 1, "{frame}");
        assert_eq!(requests[0]["messageId"], message_id, "{frame}");
        assert_eq!(requests[0]["recipientAgentId"], agent, "{frame}");
        assert_eq!(requests[0]["status"], "queued", "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// An agent with nothing in the queue lists no threads.
    #[tokio::test]
    async fn agent_without_queue_lists_no_threads() {
        let dir = scratch("thread-requests-empty");
        let agent = format!("agent-requests-empty-{}", new_uuid());
        agents_fixture_db(&dir, &agent);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-thread-requests/list",
            json!({"agentId": &agent}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(frame["result"]["body"]["agentId"], agent, "{frame}");
        assert_eq!(frame["result"]["body"]["threads"], json!([]), "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A body without `agentId` is a 400 before any queue read.
    #[tokio::test]
    async fn missing_agent_id_is_refused() {
        let dir = scratch("thread-requests-missing");
        agents_fixture_db(&dir, "agent-1");
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(&ctx, "POST", "/v1/agent-thread-requests/list", json!({})).await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }
}
