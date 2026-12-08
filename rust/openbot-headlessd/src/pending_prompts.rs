//! Pending prompts — `pending-prompts-v1` (`POST /v1/agent-prompts/list`).
//!
//! Wire shape follows `packages/contracts/src/team-protocol/pending-prompts-v1.ts`:
//! an empty admin request (`fields({})`, so a bare `{}` from the app) answered
//! with `{prompts: [{requestId, agentId, threadId, turnId, questions, detached?}]}`,
//! at most 200 prompts. Each question is
//! `{id, header, question, detail?, isSecret, options?, multiSelect?}`.
//!
//! # Why the list is always empty here (and the capability is not announced)
//!
//! In the Bun host these cards come from the live runtime registry: the ACP
//! agent raises a user-question request mid-turn and the round-trip stays
//! pending until the user answers. This host's ACP client never lets a request
//! pend: every agent -> client call is answered immediately by
//! `agent_request_reply` in `acp.rs` — `session/request_permission` picks the
//! first `allow` option (or the first option), and any other method gets a
//! JSON-RPC "method not found". The client also subscribes to nothing else:
//! `acp.rs` only stores `configOptions`, the model list and the assistant text
//! chunks, so there is no available-commands/questions channel to map either.
//!
//! With no source, inventing prompts (or turning config options into question
//! cards) would be fabricated state the user cannot answer. The honest
//! answer is the codec's own empty shape: `{"prompts": []}`. Because the field
//! can never be non-empty, `pending-prompts-v1` is **not** in the
//! `/v1/compatibility` capability array — a client that does not see it will
//! not offer question-card UI that could never appear. The route still exists
//! and is unit-tested so the contract shape is pinned if a source ever lands.
//!
//! `agentId` is an optional selector (the codec ignores extra request keys):
//! when sent it must be an identifier (400 otherwise) and a listed agent
//! (404 otherwise). Absent, every agent is listed — which, for the reason
//! above, is still nothing.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod pending_prompts` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`, `agent_exists`).

use super::*;

/// Codec-shaped answer: the prompt list, empty because this host has no
/// pending-question source (see the module header).
pub(super) async fn list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(object) = body.as_object() else {
        return Err(invalid_request("pending prompts body must be an object"));
    };
    // Optional selector, mirroring the other agent-scoped reads: a malformed
    // id is a 400, an unlisted agent a 404. No `agentId` lists every agent.
    if let Some(raw) = object.get("agentId") {
        let agent_id = raw
            .as_str()
            .filter(|id| is_identifier(id))
            .ok_or_else(|| invalid_request("agentId must be an identifier"))?;
        if !agent_exists(ctx, agent_id).await {
            return Err(RpcError::new("agent_not_found", "agent not found", 404));
        }
    }
    Ok(json!({"prompts": []}))
}

// ---------------------------------------------------------------------------
// Tests (no provider, no network, no agent spawned)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use crate::acp::Acp;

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
            files: Arc::new(crate::files::Store::new(dir)),
        }
    }

    /// One listed agent (`agent-1`) so the 404 path has a known counterpart.
    fn fixture_db(dir: &Path) {
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
                 model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
                 agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x', \
                 '2026-01-01T00:00:00.000Z',0,'{\"id\":\"agent-1\"}',0);",
            )
            .status()
            .expect("sqlite3");
        assert!(status.success(), "pending prompts fixture");
    }

    fn only_rpc_frame(frames: &[(String, String)]) -> Value {
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    /// One RPC round-trip with a fresh requestId (the idempotency cache is
    /// process-wide, so reused ids would replay cached frames).
    async fn rpc(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("pending-prompts-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": "POST",
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        only_rpc_frame(&handle_text(ctx, "rpc", &request.to_string()).await)
    }

    fn result_body(frame: &Value) -> &Value {
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        &frame["result"]["body"]
    }

    #[tokio::test]
    async fn pending_prompts_lists_empty_shape_for_known_agent() {
        let dir = scratch("pending-prompts");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        // A listed agent (and the no-selector form) answer the codec shape:
        // an object with only the empty `prompts` list.
        for body in [json!({"agentId": "agent-1"}), json!({})] {
            let frame = rpc(&ctx, "/v1/agent-prompts/list", body).await;
            assert_eq!(
                result_body(&frame).clone(),
                json!({"prompts": []}),
                "{frame}"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn pending_prompts_unknown_agent_is_404() {
        let dir = scratch("pending-prompts-404");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "/v1/agent-prompts/list", json!({"agentId": "ghost"})).await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn pending_prompts_rejects_malformed_body() {
        let dir = scratch("pending-prompts-400");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        for body in [
            // The codec request is an admin record: non-objects are invalid.
            json!(null),
            json!([]),
            json!("agent-1"),
            // A selector that is not an identifier.
            json!({"agentId": ""}),
            json!({"agentId": 7}),
        ] {
            let frame = rpc(&ctx, "/v1/agent-prompts/list", body.clone()).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
