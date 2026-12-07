//! Remote RPC MVP: team-protocol v2 frames (`docs/rust-remote-protocol.md`
//! SS3/SS4) on top of the existing ACP agent.
//!
//! Wire contract implemented here (host side, after the WebRTC/auth layers
//! owned by the integrator):
//!
//! * Request (rpc channel):
//!   `{version:2, type:"request", requestId, operation:"http.request",
//!     payload:{method, path, body, capabilities?, absent?, client?}}`.
//! * Success: `{version:2, type:"response", requestId,
//!   result:{status, body}}` (body is the *current* API shape; no v4-v9
//!   down-conversion adapters — see "Assumptions" below).
//! * Error: `{version:2, type:"response", requestId,
//!   error:{code, message, retryable, status}}`, code matches
//!   `[a-z0-9][a-z0-9._:/-]{0,127}`, message truncated to 512 chars.
//! * Chat streaming: one `events` frame
//!   `{version:2, type:"event", sequence, payload:{type:"conversation-delta", ...}}`
//!   per completed turn, emitted before the rpc response.
//!
//! Implemented routes (current team-API shapes, internal dispatch only —
//! no listening port is opened here):
//! * `GET  /v1/compatibility`   -> `{appVersion, protocol:{minimum,maximum}, capabilities, absent}`
//! * `GET  /v1/agents`          -> bot summaries from `projection_agents` (sqlite3 CLI, read-only)
//! * `GET  /v1/agents/status`   -> minimal v1 agent-status object
//! * `GET  /v1/agents/<id>/conversation` -> last messages projected from
//!   `projection_thread_messages` (v1 message keys; see load_conversation)
//! * `POST /v1/agents/<id>/messages` `{text, ...}` -> `Acp::prompt`, queued-receipt body + reply extras
//! * `GET  /v1/health|/v1/status` -> trivial ok (headlessd-style aliases)
//!
//! Any other operation (the protocol has exactly one, `http.request`) or
//! route gets a protocol `unsupported_operation` error frame whenever a
//! valid `requestId` can be recovered — frames are never silently dropped,
//! and nothing here may panic (release profile is `panic = "abort"`).
//!
//! Assumptions / integrator duties (verify before wiring a real phone):
//! * Auth frames (`auth-init`/`auth-complete`), Signal, WebRTC, payload
//!   chunking and the files transfer itself live outside this module; this
//!   handler only sees reassembled text frames post-auth.
//! * No protocol-version adapters: request/response/event bodies are current
//!   shapes. Current phones (v9/v10) pass through nearly unchanged; older
//!   phones may mis-decode. Rejecting protocol < 9 with 426 (from
//!   `payload.capabilities`, see SS4.4 of the spec) is a product decision the
//!   integrator still has to make.
//! * The `events` payload is the v1 `conversation-delta` key set; the
//!   negotiated-version event encoders may add/rename fields.
//! * `POST .../messages` here runs the turn synchronously and reports
//!   `status:"completed"` in the delivery receipt (the real API queues and
//!   streams). `reply`/`text`/`stopReason` extras in the body are an MVP
//!   divergence so a minimal client can read the answer without events.

use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, OnceLock};

use serde_json::{json, Value};

#[derive(Clone)]
pub struct Ctx {
    pub acp: Arc<crate::acp::Acp>,
    pub workdir: PathBuf,
    pub user_data: PathBuf,
    pub turn: Arc<tokio::sync::Mutex<()>>,
}

/// Largest logical JSON frame the protocol allows (2 MiB).
const MAX_JSON_FRAME_BYTES: usize = 2 * 1024 * 1024;
/// Chat text bound from the v1 message validator (100k chars).
const MAX_TEXT_CHARS: usize = 100_000;
/// Default turn timeout, mirroring `v1_chat` in main.rs (180 s, cap 600 s).
const DEFAULT_TIMEOUT_S: u64 = 180;
const MAX_TIMEOUT_S: u64 = 600;

static EVENT_SEQUENCE: AtomicU64 = AtomicU64::new(1);

/// Serialises prompt turns process-wide, mirroring the turn mutex the local
/// `/v1/chat` handler holds (the ACP layer shares one chunk buffer).
fn turn_lock() -> &'static tokio::sync::Mutex<()> {
    static LOCK: OnceLock<tokio::sync::Mutex<()>> = OnceLock::new();
    LOCK.get_or_init(|| tokio::sync::Mutex::new(()))
}

#[derive(Clone, Copy, PartialEq)]
enum ChannelKind {
    Rpc,
    Events,
    Files,
    Desktop,
    Unknown,
}

fn channel_kind(channel: &str) -> ChannelKind {
    match channel {
        "rpc" | "openbot-team-v2-rpc" => return ChannelKind::Rpc,
        "events" | "openbot-team-v2-events" => return ChannelKind::Events,
        "files" | "openbot-team-v2-files" => return ChannelKind::Files,
        "desktop" | "openbot.remote-desktop.signal.v1" => return ChannelKind::Desktop,
        _ => {}
    }
    // Tolerate labels passed verbatim by the transport layer.
    if channel.contains("desktop") {
        ChannelKind::Desktop
    } else if channel.contains("files") {
        ChannelKind::Files
    } else if channel.contains("events") {
        ChannelKind::Events
    } else if channel.contains("rpc") {
        ChannelKind::Rpc
    } else {
        ChannelKind::Unknown
    }
}

struct RpcError {
    code: String,
    message: String,
    status: u16,
}

impl RpcError {
    fn new(code: &str, message: &str, status: u16) -> Self {
        Self {
            code: code.to_string(),
            message: truncate_chars(message, 512),
            status,
        }
    }
    fn unsupported(message: &str) -> Self {
        Self::new("unsupported_operation", message, 400)
    }
    fn host_error(message: &str) -> Self {
        Self::new("host_error", message, 502)
    }
}

fn truncate_chars(text: &str, max: usize) -> String {
    text.chars().take(max).collect()
}

/// `requestId`/`transferId` identifier: `[A-Za-z0-9:_-]{1,128}`.
fn is_identifier(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 128
        && value
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b':' || b == b'-')
}

/// Operation/code pattern: `[a-z0-9][a-z0-9._:/-]{0,127}`.
fn is_operation(value: &str) -> bool {
    let mut bytes = value.bytes();
    match bytes.next() {
        Some(b) if b.is_ascii_lowercase() || b.is_ascii_digit() => {}
        _ => return false,
    }
    value.len() <= 128
        && bytes.all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'.' | b'_' | b':' | b'/' | b'-'))
}

fn valid_request_id(frame: &Value) -> Option<String> {
    frame
        .get("requestId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .map(str::to_string)
}

fn result_frame(request_id: &str, result: Value) -> String {
    let frame = json!({
        "version": 2,
        "type": "response",
        "requestId": request_id,
        "result": result,
    });
    // request_id is identifier-validated, so the manual fallback is safe.
    serde_json::to_string(&frame).unwrap_or_else(|_| {
        format!(
            "{{\"version\":2,\"type\":\"response\",\"requestId\":\"{request_id}\",\"result\":null}}"
        )
    })
}

fn error_frame(request_id: &str, error: &RpcError) -> String {
    let frame = json!({
        "version": 2,
        "type": "response",
        "requestId": request_id,
        "error": {
            "code": error.code,
            "message": error.message,
            "retryable": error.status >= 500,
            "status": error.status,
        },
    });
    serde_json::to_string(&frame).unwrap_or_else(|_| {
        format!(
            "{{\"version\":2,\"type\":\"response\",\"requestId\":\"{request_id}\",\"error\":{{\"code\":\"host_error\",\"message\":\"internal serialization error\",\"retryable\":true,\"status\":500}}}}"
        )
    })
}

fn error_response(request_id: &str, error: &RpcError) -> Vec<(String, String)> {
    eprintln!("rpc: op=error code={} status={}", error.code, error.status);
    vec![("rpc".to_string(), error_frame(request_id, error))]
}

/// Entry point proposed by the integrator: one reassembled text frame in,
/// zero or more `(channel, text)` frames out. Channels are the short kinds
/// (`rpc`/`events`/`files`/`desktop`); full DataChannel labels are also
/// accepted on input.
pub async fn handle(ctx: &Ctx, channel: &str, payload: &str) -> Vec<(String, String)> {
    match channel_kind(channel) {
        ChannelKind::Rpc => handle_rpc(ctx, payload).await,
        ChannelKind::Events => handle_events(payload),
        ChannelKind::Files => handle_files(payload),
        ChannelKind::Desktop => handle_desktop(payload),
        ChannelKind::Unknown => {
            eprintln!("rpc: unknown channel kind={}", truncate_chars(channel, 32));
            match serde_json::from_str::<Value>(payload) {
                Ok(frame) => match valid_request_id(&frame) {
                    Some(request_id) => {
                        let error = RpcError::unsupported("unsupported channel");
                        vec![(channel.to_string(), error_frame(&request_id, &error))]
                    }
                    None => Vec::new(),
                },
                Err(_) => Vec::new(),
            }
        }
    }
}

async fn handle_rpc(ctx: &Ctx, payload: &str) -> Vec<(String, String)> {
    let frame: Value = match serde_json::from_str(payload) {
        Ok(frame) => frame,
        Err(_) => {
            eprintln!("rpc: op=invalid_json result=error");
            return Vec::new();
        }
    };
    let Some(request_id) = valid_request_id(&frame) else {
        // Without a valid id there is no protocol-valid response to send
        // (the Bun peer closes the connection for such frames).
        eprintln!("rpc: op=invalid_request_id result=error");
        return Vec::new();
    };
    if payload.len() > MAX_JSON_FRAME_BYTES {
        let error = RpcError::new("response_too_large", "JSON frame too large", 413);
        return error_response(&request_id, &error);
    }
    let version_ok = frame.get("version").and_then(Value::as_u64) == Some(2);
    let type_ok = frame.get("type").and_then(Value::as_str) == Some("request");
    if !version_ok || !type_ok {
        let error = RpcError::new("protocol_error", "RPC frame is not a v2 request", 400);
        return error_response(&request_id, &error);
    }
    let Some(operation) = frame
        .get("operation")
        .and_then(Value::as_str)
        .filter(|op| is_operation(op))
        .map(str::to_string)
    else {
        let error = RpcError::new("protocol_error", "RPC frame has no valid operation", 400);
        return error_response(&request_id, &error);
    };
    let rpc_payload = frame.get("payload").cloned().unwrap_or(Value::Null);

    // The protocol has exactly one RPC operation; anything else is
    // unsupported (mirrors the Bun peer's behaviour).
    let outcome = if operation == "http.request" {
        dispatch_http(ctx, &request_id, &rpc_payload).await
    } else {
        Err(RpcError::unsupported("operation not supported"))
    };

    match outcome {
        Ok((result, mut frames)) => {
            eprintln!("rpc: op={operation} result=ok");
            frames.push(("rpc".to_string(), result_frame(&request_id, result)));
            frames
        }
        Err(error) => error_response(&request_id, &error),
    }
}

/// `http.request` dispatch. Returns `(result, event_frames)` where result is
/// `{status, body}` per SS4.1.
async fn dispatch_http(
    ctx: &Ctx,
    request_id: &str,
    payload: &Value,
) -> Result<(Value, Vec<(String, String)>), RpcError> {
    let Some(object) = payload.as_object() else {
        return Err(RpcError::unsupported("http.request payload is not an object"));
    };
    let method = object
        .get("method")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_uppercase();
    if !matches!(method.as_str(), "GET" | "POST" | "PUT" | "PATCH" | "DELETE") {
        return Err(RpcError::unsupported("http.request has no valid method"));
    }
    let raw_path = object.get("path").and_then(Value::as_str).unwrap_or("");
    if raw_path.is_empty() || raw_path.len() > 2048 {
        return Err(RpcError::new(
            "invalid_operation_path",
            "http.request path is invalid",
            400,
        ));
    }
    if object
        .get("bodyTransferId")
        .and_then(Value::as_str)
        .is_some_and(|id| !id.is_empty())
    {
        return Err(RpcError::unsupported("file uploads are not supported yet"));
    }
    // The validator requires the `body` key; be lenient and treat a missing
    // key as null (GETs from minimal clients often omit it).
    let body = object.get("body").cloned().unwrap_or(Value::Null);

    let path_only = raw_path.split('?').next().unwrap_or("");
    let normalized = if path_only.starts_with("/v1/") || path_only == "/v1" {
        path_only.to_string()
    } else if let Some(rest) = path_only.strip_prefix("v1/") {
        format!("/v1/{rest}")
    } else {
        return Err(RpcError::new(
            "invalid_operation_path",
            "http.request path must be under /v1/",
            400,
        ));
    };
    eprintln!("rpc: http {method} {normalized}");
    let segments: Vec<String> = normalized
        .split('/')
        .filter(|seg| !seg.is_empty())
        .map(percent_decode)
        .collect();

    let seg: Vec<&str> = segments.iter().map(String::as_str).collect();
    match (method.as_str(), seg.as_slice()) {
        ("GET", ["v1", "compatibility"]) => Ok((
            http_result(
                200,
                json!({
                    "appVersion": env!("CARGO_PKG_VERSION"),
                    "protocol": {"minimum": 1, "maximum": 10},
                    "capabilities": ["capability-baseline-v1"],
                    "absent": [],
                }),
            ),
            Vec::new(),
        )),
        ("GET", ["v1", "health"]) | ("GET", ["v1", "status"]) => Ok((
            http_result(200, json!({"ok": true, "status": "ok"})),
            Vec::new(),
        )),
        ("GET", ["v1", "agents"]) => {
            let agents = load_agents(ctx).map(|rows| {
                rows.iter().map(|row| row.bot.clone()).collect::<Vec<Value>>()
            })?;
            Ok((http_result(200, Value::Array(agents)), Vec::new()))
        }
        ("GET", ["v1", "agents", "status"]) => {
            // Minimal v1 agent-status shape (SS4.2). `fullAccess` is asserted
            // true because the ACP agent here runs with the host's full
            // local privileges; browser/computer use do not exist headless.
            let ready = ctx.acp.session_ready();
            Ok((
                http_result(
                    200,
                    json!({
                        "phase": if ready { "ready" } else { "starting" },
                        "cliVersion": Value::Null,
                        "auth": {"kind": "unknown"},
                        "providers": [],
                        "capabilities": {
                            "chat": if ready { "ready" } else { "setup-required" },
                            "browser": "unavailable",
                            "computerUse": "unavailable",
                        },
                        "message": Value::Null,
                        "fullAccess": true,
                    }),
                ),
                Vec::new(),
            ))
        }
        ("GET", ["v1", "agents", agent_id, "conversation"]) => {
            let snapshot = load_conversation(ctx, agent_id)?;
            Ok((http_result(200, snapshot), Vec::new()))
        }
        ("POST", ["v1", "agents", agent_id, "messages"]) => {
            let sent = send_chat(ctx, request_id, agent_id, &body).await?;
            let result_body = json!({
                "messageId": sent.message_id,
                "deliveries": [{
                    "id": sent.delivery_id,
                    "recipientBotId": sent.agent_id,
                    "status": "completed",
                    "position": 1,
                }],
                "reply": sent.reply,
                "text": sent.reply,
                "stopReason": sent.stop_reason,
            });
            Ok((http_result(200, result_body), sent.event_frames))
        }
        _ => Err(RpcError::unsupported("route not supported by the Rust host yet")),
    }
}

fn http_result(status: u64, body: Value) -> Value {
    json!({"status": status, "body": body})
}

struct SentChat {
    message_id: String,
    delivery_id: String,
    agent_id: String,
    reply: String,
    stop_reason: String,
    event_frames: Vec<(String, String)>,
}

/// One chat turn through the existing ACP client — the same call the local
/// `POST /v1/chat` handler makes (`Acp::prompt(text, workdir, timeout)`),
/// serialised by a process-wide turn lock.
async fn send_chat(
    ctx: &Ctx,
    request_id: &str,
    agent_id: &str,
    body: &Value,
) -> Result<SentChat, RpcError> {
    let text_raw = body
        .get("text")
        .or_else(|| body.get("message"))
        .or_else(|| body.get("content"))
        .and_then(Value::as_str)
        .unwrap_or("");
    let text = text_raw.trim().to_string();
    if text.is_empty() {
        return Err(RpcError::new("invalid_request", "text is required", 400));
    }
    if text.chars().count() > MAX_TEXT_CHARS {
        return Err(RpcError::new("invalid_request", "text is too long", 400));
    }
    if body
        .get("attachmentDraftIds")
        .and_then(Value::as_array)
        .is_some_and(|list| !list.is_empty())
    {
        return Err(RpcError::unsupported("attachments are not supported yet"));
    }

    let timeout_s = body
        .get("timeout_s")
        .or_else(|| body.get("timeout"))
        .or_else(|| body.get("timeoutSec"))
        .and_then(Value::as_u64)
        .filter(|value| *value > 0)
        .unwrap_or(DEFAULT_TIMEOUT_S)
        .min(MAX_TIMEOUT_S);

    // Resolve the agent/thread when the DB is readable. An unreadable DB
    // must not block chat (the local /v1/chat works without one), so only a
    // positively-known agent id is enforced.
    let mut resolved_agent = agent_id.to_string();
    let mut thread_id: Option<String> = None;
    match load_agents(ctx) {
        Ok(rows) => {
            if !agent_id.is_empty() {
                match rows.iter().find(|row| row.id == agent_id) {
                    Some(row) => thread_id = row.thread_id.clone(),
                    None => {
                        return Err(RpcError::new("agent_not_found", "agent not found", 404));
                    }
                }
            } else if let Some(first) = rows.first() {
                resolved_agent = first.id.clone();
                thread_id = first.thread_id.clone();
            }
        }
        Err(_) => {
            eprintln!("rpc: agents db unavailable; continuing chat without lookup");
        }
    }
    if resolved_agent.is_empty() {
        resolved_agent = "unknown-agent".to_string();
    }
    let thread_id = thread_id
        .filter(|value| !value.is_empty())
        .unwrap_or_else(|| resolved_agent.clone());

    let cwd = ctx.workdir.to_string_lossy().to_string();
    let _turn = ctx.turn.lock().await;
    let (reply, stop_reason) = match ctx.acp.prompt(&text, &cwd, timeout_s).await {
        Ok(pair) => pair,
        Err(_) => {
            // Deliberately generic: agent errors can embed paths/prompts.
            eprintln!("rpc: op=chat.send result=error");
            return Err(RpcError::host_error("agent prompt failed"));
        }
    };

    let message_id = truncate_chars(&format!("rust-{request_id}"), 128);
    let delivery_id = truncate_chars(&format!("rust-delivery-{request_id}"), 128);

    let mut event_frames = Vec::new();
    if !reply.is_empty() {
        let sequence = EVENT_SEQUENCE.fetch_add(1, Ordering::SeqCst);
        let event = json!({
            "version": 2,
            "type": "event",
            "sequence": sequence,
            "payload": {
                "type": "conversation-delta",
                "botId": resolved_agent_string(&resolved_agent),
                "threadId": thread_id,
                "turnId": message_id,
                "messageId": message_id,
                "delta": reply,
                "createdAt": now_rfc3339(),
                "revision": sequence,
            },
        });
        if let Ok(text_frame) = serde_json::to_string(&event) {
            event_frames.push(("events".to_string(), text_frame));
        }
    }

    Ok(SentChat {
        message_id,
        delivery_id,
        agent_id: resolved_agent,
        reply,
        stop_reason,
        event_frames,
    })
}

fn resolved_agent_string(agent_id: &str) -> String {
    agent_id.to_string()
}

struct AgentRow {
    id: String,
    thread_id: Option<String>,
    bot: Value,
}

fn db_path(user_data: &Path) -> PathBuf {
    if user_data.is_file() {
        return user_data.to_path_buf();
    }
    let direct = user_data.join("openbot.db");
    if direct.is_file() {
        return direct;
    }
    let nested = user_data.join(".config/OpenBot/openbot.db");
    if nested.is_file() {
        return nested;
    }
    direct
}

/// Agents from `projection_agents` via the `sqlite3` CLI in read-only mode
/// (no rusqlite dependency). Synchronous and brief: a handful of rows behind
/// one local file read. On any failure the caller gets a generic host error.
/// Run one read-only query through the `sqlite3` CLI (`-json` output).
fn sqlite_json_rows(ctx: &Ctx, query: &str) -> Result<Vec<Value>, RpcError> {
    let db = db_path(&ctx.user_data);
    let output = std::process::Command::new("sqlite3")
        .args(["-readonly", "-json", db.to_string_lossy().as_ref(), query])
        .stdin(std::process::Stdio::null())
        .output()
        .map_err(|_| {
            eprintln!("rpc: sqlite3 spawn failed");
            RpcError::host_error("database unavailable")
        })?;
    if !output.status.success() {
        eprintln!("rpc: sqlite3 query failed");
        return Err(RpcError::host_error("database unavailable"));
    }
    let parsed: Value = serde_json::from_slice(&output.stdout).map_err(|_| {
        eprintln!("rpc: sqlite3 output is not JSON");
        RpcError::host_error("database unavailable")
    })?;
    match parsed.as_array() {
        Some(rows) => Ok(rows.clone()),
        None => {
            eprintln!("rpc: sqlite3 output shape unexpected");
            Err(RpcError::host_error("database unavailable"))
        }
    }
}

fn load_agents(ctx: &Ctx) -> Result<Vec<AgentRow>, RpcError> {
    let query = "SELECT agent_id, thread_id, model, updated_at, agent_json \
                 FROM projection_agents ORDER BY sort_order ASC, agent_id ASC LIMIT 500;";
    let rows_owned = sqlite_json_rows(ctx, query)?;
    let rows = &rows_owned;

    let mut agents = Vec::new();
    for row in rows {
        let Some(agent_json) = row
            .get("agent_json")
            .and_then(Value::as_str)
            .and_then(|text| serde_json::from_str::<Value>(text).ok())
        else {
            continue;
        };
        let column = |key: &str| row.get(key).and_then(Value::as_str).unwrap_or("");
        let inner_str = |key: &str| agent_json.get(key).and_then(Value::as_str).unwrap_or("");
        let id = {
            let value = column("agent_id");
            if value.is_empty() {
                inner_str("id").to_string()
            } else {
                value.to_string()
            }
        };
        if id.is_empty() {
            continue;
        }
        let thread_id = {
            let value = column("thread_id");
            if value.is_empty() {
                match agent_json.get("threadId") {
                    Some(Value::String(text)) if !text.is_empty() => Some(text.clone()),
                    _ => None,
                }
            } else {
                Some(value.to_string())
            }
        };
        let model = {
            let value = column("model");
            if value.is_empty() {
                inner_str("model").to_string()
            } else {
                value.to_string()
            }
        };
        let updated_at: Value = match agent_json.get("updatedAt") {
            Some(value) if !value.is_null() => value.clone(),
            _ => {
                let value = column("updated_at");
                if value.is_empty() {
                    Value::Null
                } else {
                    json!(value)
                }
            }
        };
        let notifications = agent_json
            .get("notifications")
            .and_then(Value::as_bool)
            .unwrap_or(true);
        let provider = {
            let value = inner_str("provider");
            if value.is_empty() {
                "opencode".to_string()
            } else {
                truncate_chars(value, 64)
            }
        };
        let bot = json!({
            "id": id,
            "provider": provider,
            "name": truncate_chars(non_empty(inner_str("name"), &id), 80),
            "title": truncate_chars(inner_str("title"), 120),
            "description": truncate_chars(inner_str("description"), 2_000),
            "notifications": notifications,
            "model": truncate_chars(&model, 160),
            "reasoningEffort": non_empty(inner_str("reasoningEffort"), "medium"),
            "threadId": thread_id,
            "workspacePath": truncate_chars(inner_str("workspacePath"), 512),
            "preview": truncate_chars(inner_str("preview"), 4_096),
            "updatedAt": updated_at,
            "avatarSeed": non_empty(inner_str("avatarSeed"), &id),
            "avatarHue": agent_json.get("avatarHue").cloned().unwrap_or(Value::Null),
            "avatarUrl": agent_json.get("avatarUrl").cloned().unwrap_or(Value::Null),
        });
        agents.push(AgentRow {
            id,
            thread_id: bot
                .get("threadId")
                .and_then(Value::as_str)
                .map(str::to_string),
            bot,
        });
    }
    Ok(agents)
}

/// `GET /v1/agents/<id>/conversation` (SS4.2): the newest messages of the
/// agent thread projected to the v1 conversation-message keys
/// (`id`, `text`, `createdAt`, `author`, `status`, optional `turnId`).
///
/// Deliberately lossy MVP projection: thought rows (`:thought:` ids),
/// system rows and empty-text rows are dropped, at most 100 messages and
/// ~1.2 M chars are returned so the frame stays under the 2 MiB limit, and
/// `revision` is just the returned count (the real API derives it from the
/// event sequence — the integrator must replace this and the fixed
/// `readState`/`activeTurnId: null` with the real projection semantics).
fn load_conversation(ctx: &Ctx, agent_id: &str) -> Result<Value, RpcError> {
    let agents = load_agents(ctx)?;
    let Some(agent) = agents.iter().find(|row| row.id == agent_id) else {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    };
    let Some(thread_id) = agent
        .thread_id
        .clone()
        .filter(|value| !value.is_empty())
    else {
        return Ok(json!({
            "botId": agent_id,
            "threadId": Value::Null,
            "activeTurnId": Value::Null,
            "revision": 0,
            "messages": [],
            "readState": {"unreadCount": 0, "firstUnreadMessageId": Value::Null, "throughMessageId": Value::Null},
        }));
    };
    let escaped = thread_id.replace('\'', "''");
    let query = format!(
        "SELECT message_id, turn_id, author, status, created_at, message_json \
         FROM projection_thread_messages WHERE thread_id = '{escaped}' \
         ORDER BY created_at DESC, ordinal DESC LIMIT 500;"
    );
    let rows = sqlite_json_rows(ctx, &query)?;

    let mut newest_first: Vec<Value> = Vec::new();
    let mut chars: usize = 0;
    for row in &rows {
        if newest_first.len() >= 100 || chars > 1_200_000 {
            break;
        }
        let message_id = row.get("message_id").and_then(Value::as_str).unwrap_or("");
        if message_id.is_empty() || message_id.contains(":thought:") {
            continue;
        }
        let author = match row.get("author").and_then(Value::as_str) {
            Some("user") => "user",
            Some("assistant") => "assistant",
            Some("agent") => "agent",
            _ => continue,
        };
        let parsed: Value = row
            .get("message_json")
            .and_then(Value::as_str)
            .and_then(|text| serde_json::from_str::<Value>(text).ok())
            .unwrap_or(Value::Null);
        let text = truncate_chars(parsed.get("text").and_then(Value::as_str).unwrap_or(""), 50_000);
        if text.is_empty() {
            continue;
        }
        chars += text.chars().count();
        let status = match row.get("status").and_then(Value::as_str) {
            Some("failed") => "failed",
            Some("interrupted") => "interrupted",
            Some("streaming") => "streaming",
            _ => "completed",
        };
        let created_raw = row.get("created_at").and_then(Value::as_str).unwrap_or("");
        let created_at = if created_raw.is_empty() {
            "1970-01-01T00:00:00Z".to_string()
        } else {
            truncate_chars(created_raw, 160)
        };
        let mut message = json!({
            "id": message_id,
            "text": text,
            "createdAt": created_at,
            "author": author,
            "status": status,
        });
        if let Some(turn_id) = row
            .get("turn_id")
            .and_then(Value::as_str)
            .filter(|value| is_identifier(value))
        {
            message["turnId"] = json!(turn_id);
        }
        newest_first.push(message);
    }
    newest_first.reverse();
    let through_message_id: Value = newest_first
        .last()
        .and_then(|message| message.get("id"))
        .and_then(Value::as_str)
        .map(|id| json!(id))
        .unwrap_or(Value::Null);
    let revision = newest_first.len() as u64;
    Ok(json!({
        "botId": agent_id,
        "threadId": thread_id,
        "activeTurnId": Value::Null,
        "revision": revision,
        "messages": newest_first,
        "readState": {
            "unreadCount": 0,
            "firstUnreadMessageId": Value::Null,
            "throughMessageId": through_message_id,
        },
    }))
}

fn non_empty<'a>(value: &'a str, fallback: &'a str) -> &'a str {
    if value.is_empty() {
        fallback
    } else {
        value
    }
}

/// Inbound events-channel frames: acks and controls. There is no local
/// events socket in this MVP, so controls are acknowledged by silence
/// (returning no frames) — `runtime-snapshot-request` in particular needs a
/// snapshot source this module does not have yet.
fn handle_events(payload: &str) -> Vec<(String, String)> {
    match serde_json::from_str::<Value>(payload) {
        Ok(frame) => {
            let ty = frame.get("type").and_then(Value::as_str).unwrap_or("");
            eprintln!("rpc: events type={} result=ignored", truncate_chars(ty, 32));
        }
        Err(_) => eprintln!("rpc: events invalid_json result=error"),
    }
    Vec::new()
}

/// Files channel: no transfer support yet. Answer with the protocol
/// `file-cancel` for a `file-open`, else an rpc-style unsupported error when
/// a request id is present.
fn handle_files(payload: &str) -> Vec<(String, String)> {
    let Ok(frame) = serde_json::from_str::<Value>(payload) else {
        eprintln!("rpc: files invalid_json result=error");
        return Vec::new();
    };
    if let Some(transfer_id) = frame
        .get("transferId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
    {
        let cancel = json!({
            "version": 2,
            "type": "file-cancel",
            "transferId": transfer_id,
            "reason": "unsupported",
        });
        if let Ok(text) = serde_json::to_string(&cancel) {
            eprintln!("rpc: files unsupported result=error");
            return vec![("files".to_string(), text)];
        }
    }
    if let Some(request_id) = valid_request_id(&frame) {
        let error = RpcError::unsupported("files channel not supported yet");
        return vec![("files".to_string(), error_frame(&request_id, &error))];
    }
    eprintln!("rpc: files unsupported result=ignored");
    Vec::new()
}

/// Desktop channel: a stream proxy in the full protocol. MVP answers the
/// per-stream `error` control when a `streamId` is present, and an rpc-style
/// unsupported error when a request id is present.
fn handle_desktop(payload: &str) -> Vec<(String, String)> {
    let Ok(frame) = serde_json::from_str::<Value>(payload) else {
        eprintln!("rpc: desktop invalid_json result=error");
        return Vec::new();
    };
    if let Some(stream_id) = frame.get("streamId").and_then(Value::as_str) {
        let reply = json!({
            "type": "error",
            "streamId": stream_id,
            "message": "unsupported",
        });
        if let Ok(text) = serde_json::to_string(&reply) {
            eprintln!("rpc: desktop unsupported result=error");
            return vec![("desktop".to_string(), text)];
        }
    }
    if let Some(request_id) = valid_request_id(&frame) {
        let error = RpcError::unsupported("desktop channel not supported yet");
        return vec![("desktop".to_string(), error_frame(&request_id, &error))];
    }
    eprintln!("rpc: desktop unsupported result=ignored");
    Vec::new()
}

fn percent_decode(segment: &str) -> String {
    let bytes = segment.as_bytes();
    let mut out: Vec<u8> = Vec::with_capacity(bytes.len());
    let mut index = 0;
    while index < bytes.len() {
        if bytes[index] == b'%' && index + 2 < bytes.len() {
            let hi = hex_value(bytes[index + 1]);
            let lo = hex_value(bytes[index + 2]);
            if let (Some(hi), Some(lo)) = (hi, lo) {
                out.push((hi << 4) | lo);
                index += 3;
                continue;
            }
        }
        out.push(bytes[index]);
        index += 1;
    }
    String::from_utf8_lossy(&out).into_owned()
}

fn hex_value(byte: u8) -> Option<u8> {
    match byte {
        b'0'..=b'9' => Some(byte - b'0'),
        b'a'..=b'f' => Some(byte - b'a' + 10),
        b'A'..=b'F' => Some(byte - b'A' + 10),
        _ => None,
    }
}

/// RFC 3339 UTC timestamp from the system clock (no chrono dependency).
/// Falls back to the epoch on clock failure — never panics.
fn now_rfc3339() -> String {
    let secs = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|dur| dur.as_secs() as i64)
        .unwrap_or(0);
    let days = secs.div_euclid(86_400);
    let day_secs = secs.rem_euclid(86_400);
    let (hour, minute, second) = (day_secs / 3_600, (day_secs % 3_600) / 60, day_secs % 60);
    // Civil-from-days (Howard Hinnant's algorithm), euclid division keeps
    // negative inputs safe.
    let z = days + 719_468;
    let era = z.div_euclid(146_097);
    let doe = z.rem_euclid(146_097);
    let yoe = (doe - doe / 1_460 + doe / 36_524 - doe / 146_096) / 365;
    let mut year = yoe + era * 400;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let day = doy - (153 * mp + 2) / 5 + 1;
    let month = if mp < 10 { mp + 3 } else { mp - 9 };
    if month <= 2 {
        year += 1;
    }
    format!("{year:04}-{month:02}-{day:02}T{hour:02}:{minute:02}:{second:02}Z")
}
