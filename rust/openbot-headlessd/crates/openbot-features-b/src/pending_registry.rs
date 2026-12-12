//! Pending approvals and prompts — `pending-approval-v1` and
//! `pending-prompts-v1` as two projections of one registry.
//!
//! Wire shapes follow `packages/contracts/src/team-protocol/` in the fork
//! (`pending-approval-v1.ts`, `pending-prompts-v1.ts`):
//! * `POST /v1/agent-approvals/read` `{agentId, requestId}` ->
//!   `{approval: {requestId, agentId, threadId, turnId, kind, command,
//!   cwd, reason, grantRoot, permissions}}` (`kind` is `command`,
//!   `file-change`, or `permissions`).
//! * `POST /v1/agent-approvals/send-phone-feedback`
//!   `{requestId, phone}` -> 204 (accepts the held approval; the phone
//!   diagnostics are validated and dropped — no feedback sender on this
//!   host).
//! * `POST /v1/approvals/respond` `{requestId, decision}` -> 204.
//! * `POST /v1/prompts/respond` `{requestId, answers}` -> 204.
//! * `POST /v1/agent-prompts/list` -> `{prompts: [...]}` (see
//!   `pending_prompts.rs`).
//!
//! # One registry, two projections
//!
//! The source is the held `session/request_permission` calls in `acp.rs`:
//! when a capable client announced the approval UI, the ACP client holds
//! the request instead of auto-answering it. A held request is either an
//! approval (some option is an `allow_*`/`reject_*` permission option) or
//! a question (every option is an answer choice); it appears in exactly
//! one list, never both. Answering removes it from the registry and
//! writes the JSON-RPC reply to the agent; expiry (10 min) and turn end
//! resolve leftovers as `cancelled`.
//!
//! # What the projections cannot express (honest gaps)
//!
//! * `permissions` is only filled for file changes with known paths
//!   (`{fileSystem: {read: [], write: [paths]}, network: false}`); a
//!   `permissions`-kind request carries no file/network grant the codec
//!   shape can hold, so it stays `null`.
//! * A question's options are the ACP options (`label` is the option
//!   name, `description` its kind): the agent sends no human description.
//! * The phone diagnostics of `phone-feedback-v1` are validated and
//!   dropped: this host has no feedback sender (the agent cannot file a
//!   bug report from here), so the phone data has no consumer. The route
//!   still accepts the held approval for real. The Bun agent-level check
//!   (404 when the approval's agent is gone or unreachable) is not
//!   implemented either, consistent with the sibling respond route.
//!
//! Module of the `openbot-features-b` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`, `agent_exists`).

use openbot_core::acp::{pending_key, PendingRequest, RespondError};
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// Codec bounds (`pending-approval-v1.ts`): command/reason 100k chars,
/// cwd/grantRoot/paths 4k each.
const APPROVAL_TEXT_LIMIT: usize = 100_000;
const APPROVAL_PATH_LIMIT: usize = 4_096;
/// Codec bounds (`pending-prompts-v1.ts`): header/option 1k chars,
/// question 100k.
const QUESTION_HEADER_LIMIT: usize = 1_000;
const QUESTION_TEXT_LIMIT: usize = 100_000;
const QUESTION_OPTION_LIMIT: usize = 1_000;

/// The approval wire shape for one held request.
pub fn approval_value(entry: &PendingRequest) -> Value {
    let command = if entry.approval_kind() == "command" {
        printable_command(&entry.raw_input)
    } else {
        None
    };
    let grant_root = if entry.locations.len() == 1 {
        entry
            .locations
            .first()
            .map(|path| truncate_utf16(path, APPROVAL_PATH_LIMIT))
    } else {
        None
    };
    let permissions = if entry.approval_kind() == "file-change" && !entry.locations.is_empty() {
        Some(json!({
            "fileSystem": {
                "read": [],
                "write": entry
                    .locations
                    .iter()
                    .map(|path| truncate_utf16(path, APPROVAL_PATH_LIMIT))
                    .collect::<Vec<String>>(),
            },
            "network": false,
        }))
    } else {
        None
    };
    json!({
        "requestId": entry.id,
        "agentId": entry.agent_id,
        "threadId": entry.thread_id,
        "turnId": entry.turn_id,
        "kind": entry.approval_kind(),
        "command": command.map(|text| truncate_utf16(&text, APPROVAL_TEXT_LIMIT)),
        "cwd": truncate_utf16(&entry.cwd, APPROVAL_PATH_LIMIT),
        "reason": entry.title.as_deref().map(|text| truncate_utf16(text, APPROVAL_TEXT_LIMIT)),
        "grantRoot": grant_root,
        "permissions": permissions,
    })
}

/// The prompt wire shape for one held question: a single question whose
/// options are the ACP options.
pub fn prompt_value(entry: &PendingRequest) -> Value {
    let header = entry
        .title
        .as_deref()
        .filter(|text| !text.is_empty())
        .unwrap_or("Question");
    let options: Vec<Value> = entry
        .options
        .iter()
        .filter(|option| !option.name.is_empty())
        .map(|option| {
            json!({
                "label": truncate_utf16(&option.name, QUESTION_OPTION_LIMIT),
                "description": truncate_utf16(&option.kind, QUESTION_OPTION_LIMIT),
            })
        })
        .collect();
    json!({
        "requestId": entry.id,
        "agentId": entry.agent_id,
        "threadId": entry.thread_id,
        "turnId": entry.turn_id,
        "questions": [{
            "id": entry.question_id,
            "header": truncate_utf16(header, QUESTION_HEADER_LIMIT),
            "question": truncate_utf16(header, QUESTION_TEXT_LIMIT),
            "isSecret": false,
            "options": options,
            "multiSelect": false,
        }],
    })
}

/// The command of an `execute` tool call: a string raw input as-is, an
/// object `{command: "..."}`, anything else as compact JSON.
fn printable_command(raw_input: &Value) -> Option<String> {
    match raw_input {
        Value::String(text) => Some(text.clone()),
        Value::Object(_) => raw_input
            .get("command")
            .and_then(Value::as_str)
            .map(str::to_string)
            .or_else(|| serde_json::to_string(raw_input).ok()),
        Value::Null => None,
        _ => serde_json::to_string(raw_input).ok(),
    }
}

/// A wire request id: a finite number or a non-empty string of at most
/// 128 UTF-16 units (the codec's `requestId`).
fn valid_request_id(value: &Value) -> Option<Value> {
    match value {
        Value::Number(_) if value.as_f64().is_some_and(f64::is_finite) => Some(value.clone()),
        Value::String(text) if !text.is_empty() && utf16_len_ok(text, 128) => Some(value.clone()),
        _ => None,
    }
}

/// `POST /v1/agent-approvals/read` (`pending-approval-v1`): one held
/// approval. Unknown agent is a 404; an unknown request, a request of
/// another agent, or a question is a 409 (Bun `approvalInactive`).
pub async fn read_approval(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(object) = body.as_object() else {
        return Err(invalid_request("pending approval body must be an object"));
    };
    let agent_id = object
        .get("agentId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .ok_or_else(|| invalid_request("agentId must be an identifier"))?;
    if !agent_exists(ctx, agent_id).await? {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    }
    let request_id = object
        .get("requestId")
        .and_then(valid_request_id)
        .ok_or_else(|| invalid_request("requestId is required"))?;
    match ctx.acp.pending_approval(agent_id, &request_id) {
        Some(entry) => Ok(json!({ "approval": approval_value(&entry) })),
        None => Err(RpcError::new(
            "approval_inactive",
            "approval is not active",
            409,
        )),
    }
}

/// Map a failed respond: an unknown (or wrong-kind) request is the
/// route's inactive 409; a reply that could not be written to the
/// agent is a host failure (500), and the entry stays held for retry.
fn respond_error(error: RespondError, inactive_code: &str, inactive_message: &str) -> RpcError {
    match error {
        RespondError::Unknown => RpcError::new(inactive_code, inactive_message, 409),
        RespondError::WriteFailed => RpcError::host_error("cannot deliver the answer to the agent"),
    }
}

/// Refuse a respond aimed at the wrong projection *before* calling the
/// core: `respond_to_*` removes the entry and only then filters by kind,
/// so answering a question through the approval route (or the reverse)
/// would destroy the held request and still answer 409. The kind of a
/// held entry never changes, so this pre-check cannot go stale in a way
/// that matters: a racing correct answer just makes the core call
/// report `Unknown`. (The durable fix belongs in the core's remove;
/// this guard keeps the routes honest from this crate.)
fn ensure_held_kind(
    ctx: &Ctx,
    request_id: &Value,
    want_question: bool,
    inactive_code: &str,
    inactive_message: &str,
) -> Result<(), RpcError> {
    let key = pending_key(request_id);
    let held = ctx
        .acp
        .pending_requests()
        .into_iter()
        .any(|entry| entry.key == key && entry.is_question() == want_question);
    if held {
        Ok(())
    } else {
        Err(RpcError::new(inactive_code, inactive_message, 409))
    }
}

/// `POST /v1/approvals/respond`: accept or decline a held approval.
/// Unknown requests and questions answer 409; the reply to the agent is
/// the first `allow_*` / `reject_*` option, else `cancelled`.
pub async fn respond_approval(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(object) = body.as_object() else {
        return Err(invalid_request("approval respond body must be an object"));
    };
    let request_id = object
        .get("requestId")
        .and_then(valid_request_id)
        .ok_or_else(|| invalid_request("requestId is required"))?;
    let decision = object
        .get("decision")
        .and_then(Value::as_str)
        .filter(|decision| matches!(*decision, "accept" | "decline"))
        .ok_or_else(|| invalid_request("decision must be accept or decline"))?;
    ensure_held_kind(
        ctx,
        &request_id,
        false,
        "approval_inactive",
        "approval is not active",
    )?;
    ctx.acp
        .respond_to_approval(&request_id, decision)
        .await
        .map_err(|error| respond_error(error, "approval_inactive", "approval is not active"))?;
    Ok(json!({}))
}

/// Codec bounds (`phone-feedback-v1.ts`, `parseFeedbackPhone` in
/// `feedback.ts`): platform iOS/Android, appVersion/system/network at
/// most 200 UTF-16 units, log at most 6000, all required and non-empty
/// after trimming. Lengths are UTF-16 units, like the JS `.length` the
/// contract measures.
fn valid_feedback_phone(value: &Value) -> bool {
    let Some(phone) = value.as_object() else {
        return false;
    };
    if !matches!(
        phone.get("platform").and_then(Value::as_str),
        Some("iOS") | Some("Android")
    ) {
        return false;
    }
    for (field, limit) in [
        ("appVersion", 200),
        ("system", 200),
        ("network", 200),
        ("log", 6000),
    ] {
        let Some(text) = phone.get(field).and_then(Value::as_str) else {
            return false;
        };
        if !utf16_len_ok(text, limit) || text.trim().is_empty() {
            return false;
        }
    }
    true
}

/// `POST /v1/agent-approvals/send-phone-feedback`
/// (`phone-feedback-v1`): the phone's accept of a held approval, with
/// its diagnostics attached. The request id and phone shape are
/// validated like the Bun route (`promptRequestId`,
/// `parseFeedbackPhone`); a held approval is accepted — the same accept
/// path as `/v1/approvals/respond` — and the route answers 204.
/// Unknown requests and questions answer 409. The phone diagnostics
/// have no consumer on this host (no feedback sender), so they are
/// validated and dropped, never stored or logged. Deliberately not
/// announced.
pub async fn send_phone_feedback(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(object) = body.as_object() else {
        return Err(invalid_request("phone feedback body must be an object"));
    };
    let request_id = object
        .get("requestId")
        .and_then(valid_request_id)
        .ok_or_else(|| invalid_request("requestId is required"))?;
    if !object.get("phone").is_some_and(valid_feedback_phone) {
        return Err(invalid_request("phone is invalid."));
    }
    ensure_held_kind(
        ctx,
        &request_id,
        false,
        "approval_inactive",
        "approval is not active",
    )?;
    ctx.acp
        .respond_to_approval(&request_id, "accept")
        .await
        .map_err(|error| respond_error(error, "approval_inactive", "approval is not active"))?;
    Ok(json!({}))
}

/// `POST /v1/prompts/respond`: answer a held question. Unknown requests
/// and approvals answer 409; the first selected label names the option,
/// anything else cancels.
pub async fn respond_prompt(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(object) = body.as_object() else {
        return Err(invalid_request("prompt respond body must be an object"));
    };
    let request_id = object
        .get("requestId")
        .and_then(valid_request_id)
        .ok_or_else(|| invalid_request("requestId is required"))?;
    let answers = object
        .get("answers")
        .filter(|value| value.is_object())
        .ok_or_else(|| invalid_request("answers must be an object"))?;
    ensure_held_kind(
        ctx,
        &request_id,
        true,
        "prompt_inactive",
        "prompt is not active",
    )?;
    ctx.acp
        .respond_to_prompt(&request_id, answers)
        .await
        .map_err(|error| respond_error(error, "prompt_inactive", "prompt is not active"))?;
    Ok(json!({}))
}

// ---------------------------------------------------------------------------
// Tests (no provider, no network, no agent spawned)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::{approval_reply, prompt_reply, Acp, TurnContext};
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
        // Use a real pipe and a fake that completes the ACP handshake.
        // Echoing stdin would feed initialize back as an agent request.
        ctx_with_agent(dir, Path::new(FAKE_AGENT))
    }

    const FAKE_AGENT: &str = concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../openbot-headlessd/tests/fake-agent.py"
    );

    fn ctx_with_agent(dir: &Path, fake_agent: &Path) -> Ctx {
        Ctx {
            acp: Arc::new(Acp::new(fake_agent.to_string_lossy().into_owned())),
            workdir: dir.to_path_buf(),
            user_data: dir.to_path_buf(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(openbot_core::files::Store::new(dir)),
        }
    }

    /// One listed agent (`agent-1`) so the 404 path has a known counterpart.
    fn fixture_db(dir: &Path) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        conn.execute_batch(
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x', \
             '2026-01-01T00:00:00.000Z',0,'{\"id\":\"agent-1\"}',0);",
        )
        .expect("pending registry fixture");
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
            "requestId": format!("pending-registry-{}", new_uuid()),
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

    /// A live session + running turn + capable client, so a permission
    /// request pends instead of auto-answering.
    async fn arm_hold(ctx: &Ctx) {
        ctx.acp.ensure_started().await.expect("spawn fake agent");
        ctx.acp.set_session_id_for_test("sess-1").await;
        ctx.acp.set_turn_context(TurnContext {
            agent_id: "agent-1".to_string(),
            thread_id: "t-1".to_string(),
            turn_id: "turn-1".to_string(),
            cwd: "/work".to_string(),
        });
        ctx.acp
            .note_client_capabilities(&["pending-approval-v1", "pending-prompts-v1"]);
    }

    fn approval_params() -> Value {
        json!({
            "sessionId": "sess-1",
            "toolCall": {
                "toolCallId": "call-1",
                "title": "Run ls",
                "kind": "execute",
                "rawInput": {"command": "ls -la"},
            },
            "options": [
                {"optionId": "allow-1", "name": "Allow once", "kind": "allow_once"},
                {"optionId": "allow-2", "name": "Allow always", "kind": "allow_always"},
                {"optionId": "deny-1", "name": "Reject once", "kind": "reject_once"},
            ],
        })
    }

    fn question_params() -> Value {
        json!({
            "sessionId": "sess-1",
            "toolCall": {
                "toolCallId": "call-2",
                "title": "Which color?",
                "kind": "other",
            },
            "options": [
                {"optionId": "opt-red", "name": "Red", "kind": "answer"},
                {"optionId": "opt-blue", "name": "Blue", "kind": "answer"},
            ],
        })
    }

    #[tokio::test]
    async fn approval_round_trip() {
        let dir = scratch("pending-registry-approval");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);
        arm_hold(&ctx).await;
        assert!(ctx.acp.register_pending(&approval_params(), json!(7)));

        // The read route serves the codec shape: command kind, the
        // printable command, the title as reason.
        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/read",
            json!({"agentId": "agent-1", "requestId": 7}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let approval = &frame["result"]["body"]["approval"];
        assert_eq!(approval["requestId"], 7, "{frame}");
        assert_eq!(approval["agentId"], "agent-1", "{frame}");
        assert_eq!(approval["threadId"], "t-1", "{frame}");
        assert_eq!(approval["turnId"], "turn-1", "{frame}");
        assert_eq!(approval["kind"], "command", "{frame}");
        assert_eq!(approval["command"], "ls -la", "{frame}");
        assert_eq!(approval["cwd"], "/work", "{frame}");
        assert_eq!(approval["reason"], "Run ls", "{frame}");
        assert_eq!(approval["grantRoot"], Value::Null, "{frame}");
        assert_eq!(approval["permissions"], Value::Null, "{frame}");

        // Answering through the prompt route is inactive (409) and
        // must not destroy the held approval.
        let frame = rpc(
            &ctx,
            "/v1/prompts/respond",
            json!({"requestId": 7, "answers": {}}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 409, "{frame}");
        assert_eq!(ctx.acp.pending_requests().len(), 1);

        // Accept resolves the entry: a second answer is inactive (409)
        // and the registry is empty.
        let frame = rpc(
            &ctx,
            "/v1/approvals/respond",
            json!({"requestId": 7, "decision": "accept"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 204, "{frame}");
        assert!(ctx.acp.pending_requests().is_empty());
        let frame = rpc(
            &ctx,
            "/v1/approvals/respond",
            json!({"requestId": 7, "decision": "accept"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 409, "{frame}");
        assert_eq!(frame["error"]["code"], "approval_inactive", "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn respond_write_failure_is_500_and_entry_kept_for_retry() {
        let dir = scratch("pending-registry-write-failure");
        // Close the read side before replying to initialize. The child stays
        // alive so a failed write, not shutdown's registry cleanup, is tested.
        let fake = dir.join("fake-agent-closed-stdin");
        std::os::unix::fs::symlink(FAKE_AGENT, &fake).expect("link fake agent");
        let ctx = ctx_with_agent(&dir, &fake);
        arm_hold(&ctx).await;
        assert!(ctx.acp.register_pending(&approval_params(), json!(7)));

        // The route must not report success or discard the held request.
        let frame = rpc(
            &ctx,
            "/v1/approvals/respond",
            json!({"requestId": 7, "decision": "accept"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 500, "{frame}");
        assert_eq!(frame["error"]["code"], "host_error", "{frame}");
        assert_eq!(ctx.acp.pending_requests().len(), 1);
        let frame = rpc(
            &ctx,
            "/v1/approvals/respond",
            json!({"requestId": 7, "decision": "accept"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 500, "{frame}");
        assert_eq!(ctx.acp.pending_requests().len(), 1);

        ctx.acp.shutdown_and_wait().await;
        assert!(ctx.acp.pending_requests().is_empty());
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn question_round_trip() {
        let dir = scratch("pending-registry-question");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);
        arm_hold(&ctx).await;
        assert!(ctx
            .acp
            .register_pending(&question_params(), json!("q-req-1")));

        // The same entry is a question card, not an approval: the read
        // route answers 409 for it, and the prompt projection carries the
        // question shape.
        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/read",
            json!({"agentId": "agent-1", "requestId": "q-req-1"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 409, "{frame}");

        let entry = ctx
            .acp
            .pending_requests()
            .into_iter()
            .find(|entry| entry.is_question())
            .expect("question");
        let prompt = prompt_value(&entry);
        assert_eq!(prompt["requestId"], "q-req-1");
        assert_eq!(prompt["agentId"], "agent-1");
        let questions = prompt["questions"].as_array().expect("questions");
        assert_eq!(questions.len(), 1);
        assert_eq!(questions[0]["header"], "Which color?");
        assert_eq!(questions[0]["isSecret"], false);
        assert_eq!(questions[0]["multiSelect"], false);
        let options = questions[0]["options"].as_array().expect("options");
        assert_eq!(options.len(), 2);
        assert_eq!(options[0]["label"], "Red");
        assert_eq!(options[1]["label"], "Blue");

        // Answering through the approval route is inactive (409) and
        // must not destroy the held question.
        let frame = rpc(
            &ctx,
            "/v1/approvals/respond",
            json!({"requestId": "q-req-1", "decision": "accept"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 409, "{frame}");
        assert_eq!(ctx.acp.pending_requests().len(), 1);

        // Answering with the "Blue" label resolves the entry.
        let question_id = questions[0]["id"].as_str().expect("question id");
        let mut answers = serde_json::Map::new();
        answers.insert(question_id.to_string(), json!(["Blue"]));
        let frame = rpc(
            &ctx,
            "/v1/prompts/respond",
            json!({"requestId": "q-req-1", "answers": Value::Object(answers)}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 204, "{frame}");
        assert!(ctx.acp.pending_requests().is_empty());

        let _ = std::fs::remove_dir_all(&dir);
    }

    fn phone_body(request_id: Value) -> Value {
        json!({
            "requestId": request_id,
            "phone": {
                "platform": "iOS",
                "appVersion": "1.2.3",
                "system": "iOS 18.1",
                "network": "wifi",
                "log": "support log",
            },
        })
    }

    #[tokio::test]
    async fn phone_feedback_accepts_held_approval() {
        let dir = scratch("pending-registry-phone-feedback");
        let ctx = ctx_for(&dir);
        arm_hold(&ctx).await;
        assert!(ctx.acp.register_pending(&approval_params(), json!(7)));

        // A valid phone accepts the held approval: 204, registry empty.
        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/send-phone-feedback",
            phone_body(json!(7)),
        )
        .await;
        assert_eq!(frame["result"]["status"], 204, "{frame}");
        assert!(ctx.acp.pending_requests().is_empty());

        // A second send is inactive (409).
        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/send-phone-feedback",
            phone_body(json!(7)),
        )
        .await;
        assert_eq!(frame["error"]["status"], 409, "{frame}");
        assert_eq!(frame["error"]["code"], "approval_inactive", "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn phone_feedback_rejects_unknown_question_and_bad_phone() {
        let dir = scratch("pending-registry-phone-feedback-400");
        let ctx = ctx_for(&dir);
        arm_hold(&ctx).await;
        assert!(ctx
            .acp
            .register_pending(&question_params(), json!("q-req-1")));

        // A question is not an approval: 409 even with a valid phone.
        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/send-phone-feedback",
            phone_body(json!("q-req-1")),
        )
        .await;
        assert_eq!(frame["error"]["status"], 409, "{frame}");

        // A valid phone with an unknown request: 409.
        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/send-phone-feedback",
            phone_body(json!("nope")),
        )
        .await;
        assert_eq!(frame["error"]["status"], 409, "{frame}");
        assert_eq!(frame["error"]["code"], "approval_inactive", "{frame}");

        // Malformed bodies and phones are 400. Lengths are UTF-16
        // units: 101 emoji are 202 units, over the 200 limit.
        let long_log = "x".repeat(6001);
        let long_version = "x".repeat(201);
        let emoji_version = "😀".repeat(101);
        for body in [
            json!(null),
            json!({"phone": {"platform": "iOS", "appVersion": "1", "system": "s", "network": "n", "log": "l"}}),
            json!({"requestId": 1}),
            json!({"requestId": 1, "phone": null}),
            json!({"requestId": 1, "phone": "x"}),
            json!({"requestId": 1, "phone": {"platform": "Windows", "appVersion": "1", "system": "s", "network": "n", "log": "l"}}),
            json!({"requestId": 1, "phone": {"appVersion": "1", "system": "s", "network": "n", "log": "l"}}),
            json!({"requestId": 1, "phone": {"platform": "iOS", "system": "s", "network": "n", "log": "l"}}),
            json!({"requestId": 1, "phone": {"platform": "iOS", "appVersion": "   ", "system": "s", "network": "n", "log": "l"}}),
            json!({"requestId": 1, "phone": {"platform": "iOS", "appVersion": long_version, "system": "s", "network": "n", "log": "l"}}),
            json!({"requestId": 1, "phone": {"platform": "iOS", "appVersion": emoji_version, "system": "s", "network": "n", "log": "l"}}),
            json!({"requestId": 1, "phone": {"platform": "Android", "appVersion": "1", "system": "s", "network": "n", "log": long_log}}),
            json!({"requestId": "", "phone": {"platform": "iOS", "appVersion": "1", "system": "s", "network": "n", "log": "l"}}),
        ] {
            let frame = rpc(
                &ctx,
                "/v1/agent-approvals/send-phone-feedback",
                body.clone(),
            )
            .await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn approval_reply_picks_allow_then_reject() {
        let dir = scratch("pending-registry-reply");
        let ctx = ctx_for(&dir);
        arm_hold(&ctx).await;
        assert!(ctx.acp.register_pending(&approval_params(), json!(7)));
        let entry = ctx
            .acp
            .pending_requests()
            .into_iter()
            .next()
            .expect("entry");

        // Accept takes allow_once first; decline takes reject_once.
        assert_eq!(
            approval_reply(&entry, "accept")["result"]["outcome"],
            json!({"outcome": "selected", "optionId": "allow-1"}),
        );
        assert_eq!(
            approval_reply(&entry, "decline")["result"]["outcome"],
            json!({"outcome": "selected", "optionId": "deny-1"}),
        );

        // A prompt answer matches the selected label to its option;
        // anything else cancels.
        assert!(ctx
            .acp
            .register_pending(&question_params(), json!("q-req-1")));
        let question = ctx
            .acp
            .pending_requests()
            .into_iter()
            .find(|entry| entry.is_question())
            .expect("question");
        let mut blue = serde_json::Map::new();
        blue.insert(question.question_id.clone(), json!(["Blue"]));
        assert_eq!(
            prompt_reply(&question, &Value::Object(blue))["result"]["outcome"],
            json!({"outcome": "selected", "optionId": "opt-blue"}),
        );
        assert_eq!(
            prompt_reply(&question, &json!({}))["result"]["outcome"],
            json!({"outcome": "cancelled"}),
        );
        let mut green = serde_json::Map::new();
        green.insert(question.question_id.clone(), json!(["Green"]));
        assert_eq!(
            prompt_reply(&question, &Value::Object(green))["result"]["outcome"],
            json!({"outcome": "cancelled"}),
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn unheld_without_negotiation_or_turn() {
        let dir = scratch("pending-registry-unheld");
        let ctx = ctx_for(&dir);

        // No turn context and no capable client: nothing pends.
        assert!(!ctx.acp.register_pending(&approval_params(), json!(7)));

        // A turn without a capable client still auto-answers.
        ctx.acp.set_session_id_for_test("sess-1").await;
        ctx.acp.set_turn_context(TurnContext {
            agent_id: "agent-1".to_string(),
            thread_id: "t-1".to_string(),
            turn_id: "turn-1".to_string(),
            cwd: "/work".to_string(),
        });
        assert!(!ctx.acp.register_pending(&approval_params(), json!(7)));

        // A capable client without a turn still auto-answers.
        ctx.acp.clear_turn_context();
        ctx.acp.note_client_capabilities(&["pending-approval-v1"]);
        assert!(!ctx.acp.register_pending(&approval_params(), json!(7)));
        assert!(ctx.acp.pending_requests().is_empty());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn turn_end_cancels_pending() {
        let dir = scratch("pending-registry-cancel");
        let ctx = ctx_for(&dir);
        arm_hold(&ctx).await;
        assert!(ctx.acp.register_pending(&approval_params(), json!(7)));
        assert!(ctx
            .acp
            .register_pending(&question_params(), json!("q-req-1")));
        assert_eq!(ctx.acp.pending_requests().len(), 2);

        ctx.acp.cancel_all_pending().await;
        assert!(ctx.acp.pending_requests().is_empty());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn read_rejects_unknown_agent_request_and_question() {
        let dir = scratch("pending-registry-read-400");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);
        arm_hold(&ctx).await;
        assert!(ctx
            .acp
            .register_pending(&question_params(), json!("q-req-1")));

        // Unknown agent: 404. Unknown request: 409. A question is not an
        // approval: 409.
        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/read",
            json!({"agentId": "ghost", "requestId": "q-req-1"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");

        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/read",
            json!({"agentId": "agent-1", "requestId": "nope"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 409, "{frame}");
        assert_eq!(frame["error"]["code"], "approval_inactive", "{frame}");

        let frame = rpc(
            &ctx,
            "/v1/agent-approvals/read",
            json!({"agentId": "agent-1", "requestId": "q-req-1"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 409, "{frame}");

        // Malformed bodies and decisions are 400.
        for (path, body) in [
            ("/v1/agent-approvals/read", json!(null)),
            (
                "/v1/agent-approvals/read",
                json!({"agentId": "", "requestId": 1}),
            ),
            ("/v1/agent-approvals/read", json!({"agentId": "agent-1"})),
            (
                "/v1/agent-approvals/read",
                json!({"agentId": "agent-1", "requestId": ""}),
            ),
            (
                "/v1/approvals/respond",
                json!({"requestId": 1, "decision": "maybe"}),
            ),
            ("/v1/approvals/respond", json!({"decision": "accept"})),
            (
                "/v1/prompts/respond",
                json!({"requestId": 1, "answers": []}),
            ),
            ("/v1/prompts/respond", json!({"requestId": 1})),
        ] {
            let frame = rpc(&ctx, path, body.clone()).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{body}: {frame}");
            assert_eq!(frame["error"]["status"], 400, "{body}: {frame}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
