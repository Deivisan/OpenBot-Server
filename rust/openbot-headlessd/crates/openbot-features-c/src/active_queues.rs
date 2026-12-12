//! Agent active queues surface — `agent-active-queues-v1`
//! (`POST /v1/agent-active-queues/list`). Wire shape follows the codec
//! in `packages/contracts/src/team-protocol/agent-active-queues-v1.ts`:
//! `{agentIds?}` in, `{queues: [{agentId, deliveries}], omitted}` out,
//! at most 1000 queues/agents and 200 deliveries per queue.
//!
//! Source of truth is the host's real per-agent queue (`crate::queue`):
//! `agentIds` (when sent) names the agents to read, otherwise every
//! agent currently holding deliveries is listed. Only what the queue
//! actually holds is reported — an agent with nothing waiting is left
//! out of `queues` instead of being invented with an empty line, and
//! `omitted` only carries agents dropped for a declared limit (more
//! than 200 deliveries), so the client can re-read those one by one.
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch helpers.

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// `AGENT_ACTIVE_QUEUES_LIMIT` in the codec (queues and `agentIds`).
const QUEUES_LIMIT: usize = 1_000;
/// `AGENT_ACTIVE_QUEUE_DELIVERY_LIMIT` in the codec.
const DELIVERIES_LIMIT: usize = 200;
/// `attachments: list(attachment, 10)` in the codec.
const ATTACHMENTS_LIMIT: usize = 10;

/// Reads the optional `agentIds` selector: `None` when the key is absent
/// (list every active agent), `Some(ids)` otherwise. The codec accepts no
/// other key and each entry must be an identifier (400 otherwise).
fn requested_agents(body: &Value) -> Result<Option<Vec<String>>, RpcError> {
    let Some(object) = body.as_object() else {
        return Err(invalid_request("agent queues body must be an object"));
    };
    if object.keys().any(|key| key != "agentIds") {
        return Err(invalid_request("unknown field in agent queues request"));
    }
    let Some(raw) = object.get("agentIds") else {
        return Ok(None);
    };
    let Some(list) = raw.as_array() else {
        return Err(invalid_request("agentIds must be a list"));
    };
    if list.len() > QUEUES_LIMIT {
        return Err(invalid_request("agentIds has too many entries"));
    }
    let mut ids: Vec<String> = Vec::with_capacity(list.len());
    for value in list {
        let agent_id = value
            .as_str()
            .filter(|id| is_identifier(id))
            .ok_or_else(|| invalid_request("agentIds entries must be identifiers"))?;
        if !ids.iter().any(|existing| existing == agent_id) {
            ids.push(agent_id.to_string());
        }
    }
    Ok(Some(ids))
}

/// One queue object: the queue's own delivery objects in queue order,
/// with each delivery's attachments cut to the codec's list bound.
fn queue_value(agent_id: &str, deliveries: &[Value]) -> Value {
    let deliveries: Vec<Value> = deliveries
        .iter()
        .map(|delivery| {
            let mut delivery = delivery.clone();
            if let Some(attachments) = delivery
                .get_mut("attachments")
                .and_then(Value::as_array_mut)
            {
                attachments.truncate(ATTACHMENTS_LIMIT);
            }
            delivery
        })
        .collect();
    json!({"agentId": agent_id, "deliveries": deliveries})
}

/// `POST /v1/agent-active-queues/list` `{agentIds?}` ->
/// `{queues, omitted}` over the in-memory queue.
pub async fn list(_ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let targets = match requested_agents(body)? {
        Some(ids) => ids,
        None => openbot_queue::queue::active_agents().await,
    };
    let mut queues: Vec<Value> = Vec::new();
    let mut omitted: Vec<String> = Vec::new();
    for agent_id in targets {
        if queues.len() >= QUEUES_LIMIT || omitted.len() >= QUEUES_LIMIT {
            break;
        }
        let snapshot = openbot_queue::queue::snapshot(&agent_id).await;
        let Some(deliveries) = snapshot
            .get("deliveries")
            .and_then(Value::as_array)
            .filter(|list| !list.is_empty())
        else {
            // Honest empty line: the agent holds nothing right now.
            continue;
        };
        if deliveries.len() > DELIVERIES_LIMIT {
            omitted.push(agent_id);
            continue;
        }
        queues.push(queue_value(&agent_id, deliveries));
    }
    Ok(json!({"queues": queues, "omitted": omitted}))
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::{
        path::{Path, PathBuf},
        sync::Arc,
    };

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
    async fn rpc_frame(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("active-queues-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": "POST",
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

    /// Fresh agent id per test: the queue store is process-wide, so tests
    /// must never share an agent or they would observe each other's slot.
    fn unique(tag: &str) -> String {
        format!("{tag}-{}", new_uuid())
    }

    fn entry(text: &str) -> openbot_queue::queue::QueuedMessage {
        openbot_queue::queue::QueuedMessage {
            id: new_uuid(),
            message_id: new_uuid(),
            client_message_id: None,
            text: text.to_string(),
            attachments: vec![json!({
                "id": "att-1",
                "name": "nota.txt",
                "size": 3,
                "kind": "file",
                "mimeType": "text/plain",
                "previewKind": "text",
                "previewUrl": null,
            })],
            attachment_draft_ids: vec!["att-1".to_string()],
            reply_to_message_id: None,
            status: "queued".to_string(),
            editing: true,
            edit_id: Some(new_uuid()),
            turn_id: None,
            created_at: "2026-01-03T00:00:00.000Z".to_string(),
            body: json!({"text": text}),
        }
    }

    /// An agent with nothing waiting is not invented: empty queues, empty
    /// omitted.
    #[tokio::test]
    async fn an_agent_without_a_queue_lists_nothing() {
        let dir = scratch("active-queues-empty");
        let ctx = ctx_for(&dir);
        let agent = unique("agent-active-empty");

        let frame = rpc_frame(
            &ctx,
            "/v1/agent-active-queues/list",
            json!({"agentIds": [agent]}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            frame["result"]["body"],
            json!({"queues": [], "omitted": []}),
            "{frame}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A delivery waiting in the agent's real queue is served with the
    /// contract shape (`queue` + `delivery` fields, status in the active
    /// set, 1-based position, optional `editing`).
    #[tokio::test]
    async fn a_queued_delivery_appears_in_the_contract_shape() {
        let dir = scratch("active-queues-queued");
        let ctx = ctx_for(&dir);
        // Own agent id: the queue is process-wide keyed by agent.
        let agent = unique("agent-active-queued");
        let queued = entry("pergunta enfileirada");
        let delivery_id = queued.id.clone();
        let message_id = queued.message_id.clone();
        openbot_queue::queue::enqueue(&agent, queued)
            .await
            .expect("enqueue");

        let frame = rpc_frame(
            &ctx,
            "/v1/agent-active-queues/list",
            json!({"agentIds": [&agent]}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let body = &frame["result"]["body"];
        assert_eq!(body["omitted"], json!([]), "{frame}");
        let queues = body["queues"].as_array().expect("queues array");
        assert_eq!(queues.len(), 1, "{frame}");
        assert_eq!(queues[0]["agentId"], agent, "{frame}");
        let deliveries = queues[0]["deliveries"]
            .as_array()
            .expect("deliveries array");
        assert_eq!(deliveries.len(), 1, "{frame}");
        let delivery = &deliveries[0];
        assert_eq!(delivery["id"], delivery_id, "{frame}");
        assert_eq!(delivery["messageId"], message_id, "{frame}");
        assert_eq!(delivery["recipientAgentId"], agent, "{frame}");
        assert_eq!(delivery["sender"], json!({"kind": "user"}), "{frame}");
        assert_eq!(delivery["text"], "pergunta enfileirada", "{frame}");
        assert_eq!(delivery["status"], "queued", "{frame}");
        assert_eq!(delivery["position"], 1, "{frame}");
        assert_eq!(delivery["turnId"], Value::Null, "{frame}");
        assert_eq!(delivery["error"], Value::Null, "{frame}");
        assert_eq!(delivery["editing"], true, "{frame}");
        assert_eq!(delivery["attachments"][0]["previewKind"], "text", "{frame}");
        assert_eq!(
            delivery["attachments"][0]["previewUrl"],
            Value::Null,
            "{frame}"
        );
        assert!(
            delivery["createdAt"]
                .as_str()
                .is_some_and(|value| !value.is_empty()),
            "{frame}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A body outside the request codec (unknown key, wrong type, invalid
    /// identifier) is a 400 before any queue read.
    #[tokio::test]
    async fn invalid_body_is_refused() {
        let dir = scratch("active-queues-invalid");
        let ctx = ctx_for(&dir);

        for body in [
            json!({"agentIds": "agent-1"}),
            json!({"agentId": "agent-1"}),
            json!({"agentIds": [""]}),
            json!([]),
        ] {
            let frame = rpc_frame(&ctx, "/v1/agent-active-queues/list", body.clone()).await;
            assert_eq!(frame["error"]["status"], 400, "body {body}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Mailbox order and isolation: deliveries list in enqueue order
    /// with 1-based positions, and another agent's queue never leaks
    /// into the requested agent's listing.
    #[tokio::test]
    async fn deliveries_keep_enqueue_order_and_stay_per_agent() {
        let dir = scratch("active-queues-order");
        let ctx = ctx_for(&dir);
        let agent = unique("agent-active-order");
        let other = unique("agent-active-other");
        for text in ["primeira", "segunda", "terceira"] {
            openbot_queue::queue::enqueue(&agent, entry(text))
                .await
                .expect("enqueue");
        }
        openbot_queue::queue::enqueue(&other, entry("de outro agente"))
            .await
            .expect("enqueue other");

        let frame = rpc_frame(
            &ctx,
            "/v1/agent-active-queues/list",
            json!({"agentIds": [&agent]}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let queues = frame["result"]["body"]["queues"]
            .as_array()
            .expect("queues")
            .clone();
        assert_eq!(queues.len(), 1, "{frame}");
        let deliveries = queues[0]["deliveries"].as_array().expect("deliveries");
        let texts: Vec<&str> = deliveries
            .iter()
            .filter_map(|d| d["text"].as_str())
            .collect();
        assert_eq!(texts, ["primeira", "segunda", "terceira"], "{frame}");
        let positions: Vec<u64> = deliveries
            .iter()
            .filter_map(|d| d["position"].as_u64())
            .collect();
        assert_eq!(positions, [1, 2, 3], "{frame}");
        assert!(
            deliveries
                .iter()
                .all(|d| d["recipientAgentId"] == agent.as_str()),
            "{frame}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }
}
