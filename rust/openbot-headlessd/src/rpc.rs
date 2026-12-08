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
//! * Chat streaming: `events` frames
//!   `{version:2, type:"event", sequence, payload:{...}}` per completed turn
//!   (wire `conversation-delta` with `botId`, then `turn-completed` and
//!   `conversation-invalidated`), emitted before the rpc response. Frame
//!   `sequence` is contiguous from 1 per process; the delta payload
//!   `revision` is the thread's persisted `last_event_sequence`, which must
//!   exceed the snapshot revision the client loaded (the client drops
//!   deltas with `revision <= snapshot.revision`).
//!
//! Implemented routes (current team-API shapes, internal dispatch only —
//! no listening port is opened here):
//! * `GET  /v1/compatibility`   -> `{appVersion, protocol:{minimum,maximum}, capabilities, absent}`
//! * `GET  /v1/agents`          -> bot summaries from `projection_agents` (rusqlite, read-only)
//! * `GET  /v1/agents/status`   -> minimal v1 agent-status object
//! * `GET  /v1/agents/<id>/conversation` -> last messages projected from
//!   `projection_thread_messages` (v1 message keys; see load_conversation)
//! * `GET  /v1/agents/<id>/conversation-page?before=&around=&limit=` ->
//!   anchored page (query params, Bun `pageAnchor`/`pageLimit`) with
//!   `references`/`pageInfo`; same projection as `conversation`
//! * `POST /v1/conversation-files/search` `{query, cursor, limit?}` ->
//!   files of the agent chat messages whose name contains the query,
//!   newest first, from the real attachment projection
//! * `POST /v1/agents/<id>/messages` `{text, ...}` -> persists the user
//!   message, runs `Acp::prompt`, persists the assistant answer, then
//!   answers 202 with the queued-receipt body `{messageId, deliveries}`
//!   only (Bun `route-agent-conversation`); the reply text reaches the
//!   client via the persisted page + events frames, not the receipt
//! * `GET  /v1/health|/v1/status` -> trivial ok (headlessd-style aliases)
//! * UI-state snapshots (POST reads + set subroutes, mirrored in
//!   `openbot-rust-ui-state.json`): `POST /v1/sidebar-folders[/actions]`,
//!   `POST /v1/hidden-agents[/set]`, `POST /v1/agent-colors[/set]`,
//!   `POST /v1/sidebar-pins[/set|/seed]`,
//!   `POST /v1/agent-notification-levels[/set|/server]`
//! * `GET  /v1/agents/conversation-reads` -> read states from
//!   `projection_thread_reads` joined to `projection_agents`
//! * `GET  /v1/channels` -> `projection_channels` rows + real counters from the channel projections
//! * `GET  /v1/browser/tabs` -> `[]` (no browser headless; valid per contract)
//! * `GET  /v1/remote-screen/capabilities` -> ready:false, no displays
//! * `POST /v1/admin/host/update/status` + `/check` -> live release check (remote install disabled)
//! * `GET  /v1/agents/models`, `POST /v1/agent-speed/models`,
//!   `POST /v1/model-steering/list` -> ACP model list (`Acp::models`)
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
//! * Protocol floor: peers whose `payload.capabilities` carry neither the
//!   v10 baseline marker (`capability-baseline-v1`) nor the v9
//!   long-capability-lists marker (`long-capability-lists-v1`) — the SS4.4
//!   markers — are rejected with 426 `client_update_required`, and
//!   `/v1/compatibility` advertises `protocol.minimum = 9`. No v4-v9
//!   down-conversion adapters; v9/v10 bodies pass through nearly unchanged.
//! * The `events` payloads are the wire key sets (`botId`, converted to
//!   `agentId` by the client); the negotiated-version event encoders may
//!   add/rename fields.
//! * `POST .../messages` here runs the turn synchronously but answers like
//!   the queued Bun API (202 + receipt); persistence failures are logged
//!   (generic code only) and never block the chat turn, so a missing DB
//!   degrades to events-only delivery instead of an error.

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;

use chrono::{DateTime, Utc};
use serde_json::{json, Value};

#[path = "agent_folders.rs"]
mod agent_folders;
#[path = "agent_settings.rs"]
mod agent_settings;
#[path = "settings.rs"]
mod settings;
// `opencode.json` read/write — the source of truth for provider API keys,
// custom providers and MCP servers (providers-design.md phase A). Atomic
// 0600 writes, unknown keys preserved, never logs key values. See the
// module header.
#[path = "opencode_config.rs"]
mod opencode_config;
#[path = "tasks.rs"]
mod tasks;
#[path = "thread_archive.rs"]
mod thread_archive;
#[path = "thread_requests.rs"]
mod thread_requests;
#[path = "thread_send.rs"]
mod thread_send;
#[path = "threads.rs"]
mod threads;
#[path = "waits.rs"]
mod waits;
// `pending-approval-v1` / `pending-prompts-v1`: one registry of held
// `session/request_permission` calls, read as approvals or question
// cards. See `pending_registry.rs` (and `pending_prompts.rs`).
#[path = "active_queues.rs"]
mod active_queues;
#[path = "agent_access.rs"]
mod agent_access;
#[path = "agent_memories.rs"]
mod agent_memories;
#[path = "chat_colors.rs"]
mod chat_colors;
#[path = "chat_history.rs"]
mod chat_history;
#[path = "custom_agents.rs"]
mod custom_agents;
#[path = "file_search.rs"]
mod file_search;
#[path = "pending_prompts.rs"]
mod pending_prompts;
// Push-notification routes (`push-notifications/*`): honest empty shapes,
// deliberately not announced — this host has no push sender or registration
// store. See src/push_notifications.rs.
#[path = "push_notifications.rs"]
mod push_notifications;
// Live voice and transcription (`live-voice-v1`, `live-voice-account-v1`,
// `voice-transcription-v1`): honest 400s (no voice engine, no audio path)
// plus the always-null live-voice account; none announced.
// See src/live_voice.rs.
#[path = "live_voice.rs"]
mod live_voice;
// Channel folders (`channel-folders-v1`): read/add/remove/browse over the
// `channel-folders` settings section plus a directory browser; announced.
// See src/channel_folders.rs.
#[path = "channel_folders.rs"]
mod channel_folders;
// Channel extras: the attention queue (`attention-queue-v1`, announced),
// notification rules (`notification-rules-v1`, served but not announced —
// no push sender), agent voices (`agent-voices-v1`, announced) and
// channel compact availability (served, always false, not announced).
// See src/channel_extras.rs.
#[path = "channel_extras.rs"]
mod channel_extras;
// Workflows (`workflows-v1` + step-settings/portable/pause/media/github):
// the graph store lives in the `workflows` settings section; CRUD,
// versions, pause, export and step-settings are real, execution is an
// honest 400 (no engine). `workflows-step-settings-v1`,
// `workflows-portable-v1` and `workflows-pause-v1` are announced;
// `workflows-v1` itself is not (execution does not work), nor are the
// media/github single-route capabilities. See src/workflows.rs.
#[path = "workflows.rs"]
mod workflows;
// Workflow folders (`workflow-folders-v1`): the snapshot lives in the
// `workflow-folders` settings section; one action mutates it. Announced.
// See src/workflow_folders.rs.
#[path = "workflow_folders.rs"]
mod workflow_folders;
// CRM + email (`crm-v1`, `email-v1`, `email-drafts-v1`,
// `email-templates-v1`): CRM/email overview and reads are honest empty
// shapes (no CRM/email service on this host), settings are real
// sections, drafts and templates are real stores. Only the
// drafts/templates capabilities are announced. See src/crm_email.rs.
#[path = "crm_email.rs"]
mod crm_email;
// Media approval credits (`media-approval-credits-v1`): settings/update
// over the `media-approval-credits` section. Announced.
// See src/media_approval_credits.rs.
#[path = "media_approval_credits.rs"]
mod media_approval_credits;
// Admin list routes (`/v1/admin/*`, `/v1/usage-credits/list`): honest
// empty shapes, deliberately not announced — this host has no source for
// any of them (and provider accounts must never travel to the app).
// See src/admin_lists.rs.
#[path = "admin_lists.rs"]
mod admin_lists;
// Provider accounts (rest of the family): honest empty reads and honest
// 400s for the flows, deliberately not announced — this host has no
// provider accounts. See src/provider_accounts.rs.
#[path = "provider_accounts.rs"]
mod provider_accounts;
// MCP servers (`mcp-v1.ts`): list/save/delete/toggle/test over the
// opencode config, plus the sign-in reads (empty) and the OAuth flows
// (honest 400 — no browser). See src/mcp_servers.rs.
#[path = "mcp_servers.rs"]
mod mcp_servers;
// Custom providers (`custom-provider-harness-choice-v1`,
// `custom-provider-edit-v1`, `custom-provider-harness-v1` and the plain
// `custom` routes of `providers-v1`): real CRUD over the opencode
// config, with a restart after every mutation. The three harness/edit
// capabilities are announced; the plain v1 routes share the store.
// See src/custom_providers.rs.
#[path = "custom_providers.rs"]
mod custom_providers;
// Provider admin (`providers-v1/v2/v4/v5/v8` minus code-login): API-key
// state/set/clear and provider-runtime snapshots, plus honest 400s for
// runtime downloads and code-login. None of `providers-v1..v8` is
// announced — they all carry code-login, which does not work headless.
// See src/provider_admin.rs.
#[path = "provider_admin.rs"]
mod provider_admin;
// Host analytics (`GET /v1/analytics`): real activity aggregation over
// the turn/session/message projections; token fields stay null — this host
// records no token usage. Not announced (`host-analytics`); see
// src/host_analytics.rs.
#[path = "host_analytics.rs"]
mod host_analytics;
// Host surface (`POST /v1/host/personality`, `POST /v1/client/focus`):
// honest empty shapes, deliberately not announced — this host collects or
// configures none of it. See src/host_surface.rs.
#[path = "host_surface.rs"]
mod host_surface;
// Host admin settings (`POST /v1/admin/host/appearance`,
// `POST /v1/admin/host/personality/update`, `POST /v1/admin/host/identity`):
// persisted in settings sections, announced — every route of each codec
// is served. See src/host_admin.rs.
#[path = "host_admin.rs"]
mod host_admin;
// Server audit log (`POST /v1/admin/host/audit`): the `server_audit_entries`
// table in `openbot.db`, written by `agent_access::set`; announced — the
// codec's only route is served. See src/server_audit.rs.
#[path = "server_audit.rs"]
mod server_audit;
// Host voice model (`host-voice-model-v1`): settings snapshot (every local
// model `missing`) + honest 400 on `change`; not announced — this host has
// no voice engine and no model store. See src/host_voice_model.rs.
#[path = "host_voice_model.rs"]
mod host_voice_model;
// Host files/servers (`local-servers-v1` list/create/delete,
// `workspace-directory-v1` list, `hosted-sites-v1` list/remove): the
// local-server registry, the workspace listing and the honest-empty
// hosted-sites shapes. `local-servers-v1` and `workspace-directory-v1`
// are announced; `hosted-sites-v1` is not (no central service).
// See src/host_files.rs.
#[path = "host_files.rs"]
mod host_files;
// Vault (`vault-v1`..`vault-v4`, `vault-import-v1`): the list answers
// the honest unavailable state and every mutation an honest 400 — this
// host has no encrypted vault store and no keystore for its key.
// Deliberately not announced. See src/vault.rs.
#[path = "vault.rs"]
mod vault;
// Full channel page (`channel-chats-v1` / `channel-delete-v1` /
// `channel-task-cancel-v1`): read, command (save/archive/restore/
// read/send/stop/resume/reassign/cancel), delete, memories, routines —
// plus the scheduler wake that runs queued channel tasks and fires due
// channel routines. The list route lives in this file (`load_channels`);
// push/live-voice/folders/attention/rules/voices live in their own
// modules. See src/channels.rs.
#[path = "channels.rs"]
mod channels;
// Secret flows this host cannot serve: password-manager connect/cancel/
// disconnect, routine webhook secrets, and the browser secret vault.
// All honest 400s, deliberately not announced. See src/secrets.rs.
#[path = "secrets.rs"]
mod secrets;
// Connector status (`POST /v1/admin/connectors/<name>/status`, WhatsApp
// `link/state` instead of `status`): each connector's honest
// disconnected shape, deliberately not announced — no connector is
// configured on this host. See src/connectors.rs.
#[path = "connectors.rs"]
mod connectors;
#[path = "pending_registry.rs"]
mod pending_registry;
// Skills, library, folders, learning and access (`skills-admin-v1`,
// `skill-library-v1`, `skill-learning-v1`, `library-folders-v1`,
// `github-skills-v1`, `mcp-access-v1`): real scans of the agent
// workspaces and the home skills dir, all six announced. See
// src/skills.rs, src/library_folders.rs and src/mcp_access.rs.
#[path = "library_folders.rs"]
mod library_folders;
#[path = "mcp_access.rs"]
mod mcp_access;
#[path = "skills.rs"]
mod skills;
// Browser surfaces (`browser-navigation`, `browser-user-control`,
// `browser-teach-v1`, `browser-page-state-v1`, `browser-permissions-v1`,
// `browser-http-sign-in-v1`, `browser-element-notes-v1`,
// `browser-sign-in-v1`, `browser-sign-in-storage-v1`, `browser-view`,
// `browser-secret-vault-v1`, `client-browser-v1`,
// `computer-activity-v1`): empty reads and honest 400s — this host has
// no browser engine. None is announced. See src/browser.rs.
#[path = "browser.rs"]
mod browser;
// Browser profiles (`browser-profiles-v1`,
// `browser-profiles-events-v1`): real store over the `browser_profiles`
// table, with the agent's choice on the agent record. Both announced —
// every route works. See src/browser_profiles.rs.
#[path = "browser_profiles.rs"]
mod browser_profiles;
// Browser proxies (`browser-proxies-v1`): real store over the
// `browser_proxies` tables, passwords in the 0600 settings section.
// Not announced — the `computer` route refuses (no member model).
// See src/browser_proxies.rs.
#[path = "browser_proxies.rs"]
mod browser_proxies;
// Remote screen (`remote-desktop-setup-v1`): the real unavailable status
// for `setup`, honest 400s for the session actions — no screen runtime
// on this host. Nothing announced. See src/remote_screen.rs.
#[path = "remote_screen.rs"]
mod remote_screen;
// Provider settings (`provider-default-v1`, `provider-use-v1`,
// `provider-environment-v1`, `provider-detection-v1`,
// `provider-model-source-v1`): host state in `settings.rs` sections,
// all five announced. See src/provider_settings.rs.
#[path = "plan_card.rs"]
mod plan_card;
#[path = "provider_settings.rs"]
mod provider_settings;
// Host admin settings B (`host-turn-limits-v1` +
// `host-turn-limits-events-v1`, `host-agent-limit-v1`,
// `host-signal-home-v1`, `host-update-early-access-v1`): host state in
// `settings.rs` sections, all five announced.
// See src/host_admin_settings.rs.
#[path = "host_admin_settings.rs"]
mod host_admin_settings;
#[path = "routine_actions.rs"]
mod routine_actions;
#[path = "routine_recovery.rs"]
mod routine_recovery;
#[path = "thread_search.rs"]
mod thread_search;
#[path = "unread_from.rs"]
mod unread_from;
#[path = "user_files.rs"]
mod user_files;

// `queue-hold-v1` projection plus the provider-restart hold store: the
// `restart-provider` / `cancel-provider-restart` routes are the hold
// source (see the module header). `sign-in` is still unserved.
#[path = "queue_hold.rs"]
mod queue_hold;
#[path = "routine_flows.rs"]
mod routine_flows;
#[path = "routines_once.rs"]
mod routines_once;

#[path = "routine_results.rs"]
mod routine_results;

// `routine-quiet-answers-v1`: quiet is decided per run from the run
// record (scheduled/script/webhook), not per routine — see
// src/routine_quiet.rs. A quiet run emits only `quiet-turn-completed`.
#[path = "routine_quiet.rs"]
mod routine_quiet;

#[path = "backup_models.rs"]
mod backup_models;
#[path = "instructions.rs"]
mod instructions;
#[path = "models.rs"]
mod models;

#[path = "host_update.rs"]
pub(crate) mod host_update;

#[path = "host_lifecycle.rs"]
pub(crate) mod host_lifecycle;

#[path = "cache_settings.rs"]
mod cache_settings;

#[derive(Clone)]
pub struct Ctx {
    pub acp: Arc<crate::acp::Acp>,
    pub workdir: PathBuf,
    pub user_data: PathBuf,
    pub turn: Arc<tokio::sync::Mutex<()>>,
    /// Live events channel (the remote pump). When present, a chat turn
    /// streams `turn-started` + `conversation-delta` frames as the agent
    /// produces text instead of one delta at the end. Tests pass `None`.
    ///
    /// It is a broadcast sender so the context survives Signal reconnects:
    /// each connection subscribes and forwards to its own rpc channel.
    pub events: Option<tokio::sync::broadcast::Sender<(String, String)>>,
    /// Upload staging, attachment drafts and download sources.
    pub files: Arc<crate::files::Store>,
}

/// Largest logical JSON frame the protocol allows (2 MiB).
const MAX_JSON_FRAME_BYTES: usize = 2 * 1024 * 1024;
/// Chat text bound from the v1 message validator (100k chars).
const MAX_TEXT_CHARS: usize = 100_000;
/// Default turn timeout, mirroring `v1_chat` in main.rs (180 s, cap 600 s).
const DEFAULT_TIMEOUT_S: u64 = 180;
const MAX_TIMEOUT_S: u64 = 600;

static EVENT_SEQUENCE: AtomicU64 = AtomicU64::new(1);

/// Orders sequence allocation with the actual channel send: two tasks that
/// allocate concurrently could otherwise put frame N+1 on the wire before N,
/// which the client treats as a fatal stream gap.
static EVENT_SEND_LOCK: std::sync::OnceLock<tokio::sync::Mutex<()>> = std::sync::OnceLock::new();

fn event_send_lock() -> &'static tokio::sync::Mutex<()> {
    EVENT_SEND_LOCK.get_or_init(|| tokio::sync::Mutex::new(()))
}

/// Allocates a sequence and pushes one `events` frame. Returns false when the
/// payload is too large (no sequence burned) or the channel is gone.
async fn emit_event(tx: &tokio::sync::broadcast::Sender<(String, String)>, payload: Value) -> bool {
    let payload_len = serde_json::to_string(&payload)
        .map(|t| t.len())
        .unwrap_or(usize::MAX);
    if payload_len.saturating_add(256) > MAX_JSON_FRAME_BYTES {
        eprintln!("rpc: op=event result=dropped_too_large");
        return false;
    }
    let _guard = event_send_lock().lock().await;
    let Some(frame) = event_frame(payload) else {
        return false;
    };
    // Err means "no subscriber right now" (Signal disconnected): the turn
    // still returns its frames in the RPC response, so nothing is lost.
    tx.send(("events".to_string(), frame)).is_ok()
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

#[derive(Debug)]
pub(super) struct RpcError {
    pub(super) code: String,
    pub(super) message: String,
    pub(super) status: u16,
}

impl RpcError {
    pub(super) fn new(code: &str, message: &str, status: u16) -> Self {
        Self {
            code: code.to_string(),
            message: truncate_chars(message, 512),
            status,
        }
    }
    fn unsupported(message: &str) -> Self {
        Self::new("unsupported_operation", message, 400)
    }
    pub(super) fn host_error(message: &str) -> Self {
        // Spec SS4.1: host-generated `host_error` maps to HTTP 500.
        Self::new("host_error", message, 500)
    }
}

fn truncate_chars(text: &str, max: usize) -> String {
    text.chars().take(max).collect()
}

/// Truncate to a UTF-16 code-unit budget. The client validators measure
/// string length in UTF-16 units (JS `.length`), so a char-count cut still
/// overflows when the text carries surrogate pairs (emoji): 240 chars with
/// one emoji is 241 units and the client rejects the whole event frame.
fn truncate_utf16(text: &str, max_units: usize) -> String {
    let mut units = 0usize;
    let mut end = text.len();
    for (idx, ch) in text.char_indices() {
        let width = ch.len_utf16();
        if units + width > max_units {
            end = idx;
            break;
        }
        units += width;
    }
    text[..end].to_string()
}

fn utf16_len_ok(text: &str, max_units: usize) -> bool {
    text.chars().map(char::len_utf16).sum::<usize>() <= max_units
}

/// `requestId`/`transferId` identifier: `[A-Za-z0-9:_-]{1,128}`.
pub(super) fn is_identifier(value: &str) -> bool {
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
        && bytes.all(|b| {
            b.is_ascii_lowercase()
                || b.is_ascii_digit()
                || matches!(b, b'.' | b'_' | b':' | b'/' | b'-')
        })
}

/// Spec §4.4 floor: a peer without the v10 baseline marker or the v9
/// long-capability-lists marker is below protocol 9, which this host does not
/// serve adapters for.
fn protocol_supported(caps: &[&str]) -> bool {
    caps.iter().any(|cap| {
        matches!(
            *cap,
            "capability-baseline-v1"
                | "team-capability-baseline"
                | "long-capability-lists-v1"
                | "long-capability-lists"
        )
    })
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
pub async fn handle(
    ctx: &Ctx,
    channel: &str,
    payload: crate::signal::Payload,
) -> Vec<(String, crate::signal::Payload)> {
    use crate::signal::Payload;
    let text = match payload {
        Payload::Text(text) => text,
        Payload::Binary(bytes) => {
            if channel_kind(channel) == ChannelKind::Files {
                return handle_file_chunk(ctx, &bytes);
            }
            // Binary is only meaningful on `files` today; desktop streams are
            // not implemented and rpc/events are JSON-only by protocol.
            eprintln!(
                "rpc: unexpected binary frame channel_len={} len={}",
                channel.len(),
                bytes.len()
            );
            return Vec::new();
        }
    };
    match channel_kind(channel) {
        ChannelKind::Rpc => handle_rpc(ctx, &text).await,
        ChannelKind::Events => text_frames(handle_events(ctx, &text).await),
        ChannelKind::Files => handle_files(ctx, &text),
        ChannelKind::Desktop => text_frames(handle_desktop(&text)),
        ChannelKind::Unknown => {
            eprintln!("rpc: unknown channel result=ignored");
            match serde_json::from_str::<Value>(&text) {
                Ok(frame) => match valid_request_id(&frame) {
                    Some(request_id) => {
                        let error = RpcError::unsupported("unsupported channel");
                        vec![(
                            channel.to_string(),
                            Payload::Text(error_frame(&request_id, &error)),
                        )]
                    }
                    None => Vec::new(),
                },
                Err(_) => Vec::new(),
            }
        }
    }
}

fn text_frames(frames: Vec<(String, String)>) -> Vec<(String, crate::signal::Payload)> {
    frames
        .into_iter()
        .map(|(kind, text)| (kind, crate::signal::Payload::Text(text)))
        .collect()
}

/// `files` channel control frames (`file-open`, `file-ack`, `file-complete`,
/// `file-cancel`) handled by the staging store.
fn handle_files(ctx: &Ctx, payload: &str) -> Vec<(String, crate::signal::Payload)> {
    let Ok(frame) = serde_json::from_str::<Value>(payload) else {
        eprintln!("rpc: files invalid_json result=error");
        return Vec::new();
    };
    let replies = ctx.files.control(&frame);
    let mut out = Vec::new();
    for reply in replies {
        match serde_json::to_string(&reply) {
            Ok(text) => out.push(("files".to_string(), crate::signal::Payload::Text(text))),
            Err(_) => eprintln!("rpc: files reply encode failed"),
        }
    }
    out
}

/// One binary file chunk: replies with an ack every megabyte or a cancel.
fn handle_file_chunk(ctx: &Ctx, bytes: &[u8]) -> Vec<(String, crate::signal::Payload)> {
    let replies = ctx.files.chunk(bytes);
    let mut out = Vec::new();
    for reply in replies {
        match serde_json::to_string(&reply) {
            Ok(text) => out.push(("files".to_string(), crate::signal::Payload::Text(text))),
            Err(_) => eprintln!("rpc: files reply encode failed"),
        }
    }
    out
}

/// Text-only convenience wrapper (tests).
#[cfg(test)]
pub async fn handle_text(ctx: &Ctx, channel: &str, payload: &str) -> Vec<(String, String)> {
    handle(
        ctx,
        channel,
        crate::signal::Payload::Text(payload.to_string()),
    )
    .await
    .into_iter()
    .filter_map(|(kind, payload)| payload.text().map(|text| (kind, text.to_string())))
    .collect()
}

/// One in-flight request: waiters subscribe and receive the same response
/// frame the executor produced (spec §4.1 idempotency).
struct IdempotencySlot {
    result: tokio::sync::watch::Sender<Option<String>>,
    /// Anchor receiver: `watch::Sender::send` fails (and drops the value)
    /// when no receiver exists, which would leave a late waiter waiting
    /// forever. Keeping one alive makes the final value always observable.
    _anchor: tokio::sync::watch::Receiver<Option<String>>,
}

impl IdempotencySlot {
    fn new() -> Self {
        let (result, anchor) = tokio::sync::watch::channel(None);
        Self {
            result,
            _anchor: anchor,
        }
    }

    fn finish(&self, frame: Option<String>) {
        let _ = self.result.send(frame);
    }

    async fn wait(&self) -> Option<String> {
        let mut rx = self.result.subscribe();
        if rx.borrow().is_none() {
            let _ = rx.changed().await;
        }
        let current = rx.borrow().clone();
        current
    }
}

#[derive(Default)]
struct Idempotency {
    /// Completed non-GET responses, oldest first (LRU by insertion).
    entries: std::collections::VecDeque<(String, String)>,
    chars: usize,
    in_flight: std::collections::HashMap<String, Arc<IdempotencySlot>>,
}

enum IdempotencyStart {
    Cached(String),
    Wait(Arc<IdempotencySlot>),
    Run(Arc<IdempotencySlot>),
}

/// Spec §4.1: ≤1000 entries / 4 Mi characters, non-GET only.
const KEPT_RESPONSES: usize = 1000;
const KEPT_RESPONSE_CHARS: usize = 4 * 1024 * 1024;

fn idempotency() -> &'static std::sync::Mutex<Idempotency> {
    static CACHE: std::sync::OnceLock<std::sync::Mutex<Idempotency>> = std::sync::OnceLock::new();
    CACHE.get_or_init(|| std::sync::Mutex::new(Idempotency::default()))
}

/// Locks the cache without ever propagating a poisoned lock (a poisoned cache
/// is still usable data, and this host must not abort over it).
fn idempotency_guard() -> std::sync::MutexGuard<'static, Idempotency> {
    idempotency().lock().unwrap_or_else(|e| e.into_inner())
}

fn idempotency_begin(request_id: &str) -> IdempotencyStart {
    let mut guard = idempotency_guard();
    if let Some((_, frame)) = guard.entries.iter().find(|(id, _)| id == request_id) {
        return IdempotencyStart::Cached(frame.clone());
    }
    if let Some(slot) = guard.in_flight.get(request_id) {
        return IdempotencyStart::Wait(Arc::clone(slot));
    }
    let slot = Arc::new(IdempotencySlot::new());
    guard
        .in_flight
        .insert(request_id.to_string(), Arc::clone(&slot));
    IdempotencyStart::Run(slot)
}

fn idempotency_finish(request_id: &str, slot: &Arc<IdempotencySlot>, frame: String, cache: bool) {
    slot.finish(Some(frame.clone()));
    let mut guard = idempotency_guard();
    guard.in_flight.remove(request_id);
    if !cache {
        return;
    }
    guard
        .entries
        .push_back((request_id.to_string(), frame.clone()));
    guard.chars = guard.chars.saturating_add(frame.len());
    while guard.entries.len() > KEPT_RESPONSES || guard.chars > KEPT_RESPONSE_CHARS {
        let Some((_, old)) = guard.entries.pop_front() else {
            break;
        };
        guard.chars = guard.chars.saturating_sub(old.len());
    }
}

/// Only non-GET `http.request` calls are cached (spec §4.1).
fn cacheable_write(payload: &Value) -> bool {
    payload
        .get("method")
        .and_then(Value::as_str)
        .map(|method| !method.eq_ignore_ascii_case("GET"))
        .unwrap_or(false)
}

async fn handle_rpc(ctx: &Ctx, payload: &str) -> Vec<(String, crate::signal::Payload)> {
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
        return text_frames(error_response(&request_id, &error));
    }
    let version_ok = frame.get("version").and_then(Value::as_u64) == Some(2);
    let type_ok = frame.get("type").and_then(Value::as_str) == Some("request");
    if !version_ok || !type_ok {
        let error = RpcError::new("protocol_error", "RPC frame is not a v2 request", 400);
        return text_frames(error_response(&request_id, &error));
    }
    let Some(operation) = frame
        .get("operation")
        .and_then(Value::as_str)
        .filter(|op| is_operation(op))
        .map(str::to_string)
    else {
        // Spec SS4.1: anything that is not a valid `http.request` operation
        // is an unsupported operation (400).
        let error = RpcError::unsupported("operation not supported");
        return text_frames(error_response(&request_id, &error));
    };
    let rpc_payload = frame.get("payload").cloned().unwrap_or(Value::Null);

    // Idempotency (spec §4.1): a retried non-GET request returns the cached
    // frame instead of re-running the turn; a concurrent duplicate joins the
    // in-flight operation.
    let cache_key = if operation == "http.request" && cacheable_write(&rpc_payload) {
        Some(request_id.clone())
    } else {
        None
    };
    let mut run_slot: Option<Arc<IdempotencySlot>> = None;
    if let Some(key) = cache_key.as_deref() {
        match idempotency_begin(key) {
            IdempotencyStart::Cached(frame) => {
                eprintln!("rpc: op={operation} result=cached");
                return vec![("rpc".to_string(), crate::signal::Payload::Text(frame))];
            }
            IdempotencyStart::Wait(slot) => {
                eprintln!("rpc: op={operation} result=joined");
                return slot
                    .wait()
                    .await
                    .map(|frame| text_frames(vec![("rpc".to_string(), frame)]))
                    .unwrap_or_default();
            }
            IdempotencyStart::Run(slot) => run_slot = Some(slot),
        }
    }

    // The protocol has exactly one RPC operation; anything else is
    // unsupported (mirrors the Bun peer's behaviour).
    let outcome = if operation == "http.request" {
        dispatch_http(ctx, &request_id, &rpc_payload).await
    } else {
        Err(RpcError::unsupported("operation not supported"))
    };

    let mut cacheable = false;
    let frames = match outcome {
        Ok((result, mut frames)) => {
            eprintln!("rpc: op={operation} result=ok");
            let frame = result_frame(&request_id, result);
            // Spec SS3.2/SS4.1: a logical frame over the 2 MiB JSON limit
            // is never sent; answer `response_too_large` (413) instead.
            if frame.len() > MAX_JSON_FRAME_BYTES {
                let error = RpcError::new(
                    "response_too_large",
                    "response frame exceeds the JSON limit",
                    413,
                );
                text_frames(error_response(&request_id, &error))
            } else {
                // Same bound for text frames produced alongside the response;
                // binary frames are already chunked below the message limit.
                frames.retain(|(_, payload)| match payload.text() {
                    Some(text) if text.len() > MAX_JSON_FRAME_BYTES => {
                        eprintln!("rpc: op=event result=dropped_too_large");
                        false
                    }
                    _ => true,
                });
                cacheable = true;
                frames.push(("rpc".to_string(), crate::signal::Payload::Text(frame)));
                frames
            }
        }
        Err(error) => {
            // 5xx are transient: they must be retried, not replayed.
            cacheable = error.status < 500;
            text_frames(error_response(&request_id, &error))
        }
    };

    if let (Some(key), Some(slot)) = (cache_key.as_deref(), run_slot.as_ref()) {
        let frame = frames
            .iter()
            .find(|(kind, _)| kind == "rpc")
            .and_then(|(_, payload)| payload.text())
            .map(str::to_string);
        match frame {
            Some(frame) => idempotency_finish(key, slot, frame, cacheable),
            None => slot.finish(None),
        }
    }
    frames
}

/// `http.request` dispatch. Returns `(result, event_frames)` where result is
/// `{status, body}` per SS4.1.
async fn dispatch_http(
    ctx: &Ctx,
    request_id: &str,
    payload: &Value,
) -> Result<(Value, Vec<(String, crate::signal::Payload)>), RpcError> {
    let Some(object) = payload.as_object() else {
        return Err(RpcError::unsupported(
            "http.request payload is not an object",
        ));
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
    // A staged upload used as this request's body (`POST /v1/attachments`).
    let body_transfer: Option<String> = object
        .get("bodyTransferId")
        .and_then(Value::as_str)
        .filter(|id| !id.is_empty())
        .map(str::to_string);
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
    // Query params live in the path string (Bun handlers read them from
    // `url.searchParams`, e.g. conversation-page `before`/`around`/`limit`).
    let query = query_params(raw_path);
    eprintln!("rpc: http {method} {}", truncate_chars(&normalized, 256));
    // Protocol floor (spec SS4.4): without the v10 baseline marker
    // (`capability-baseline-v1`) or the v9 long-capability-lists marker
    // (`long-capability-lists-v1`) the peer is below protocol 9, which this
    // host does not serve adapters for.
    let caps: Vec<&str> = object
        .get("capabilities")
        .and_then(Value::as_array)
        .map(|list| list.iter().filter_map(Value::as_str).collect())
        .unwrap_or_default();
    if !protocol_supported(&caps) {
        return Err(RpcError::new(
            "client_update_required",
            "client update required",
            426,
        ));
    }
    // Capability negotiation for the pending registry: a peer that
    // announces the approval UI may be asked to answer permission
    // requests (see `acp::PendingRequest`).
    ctx.acp.note_client_capabilities(&caps);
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
                    "protocol": {"minimum": 9, "maximum": 10},
                    // Only what this host actually serves: attachments go
                    // through the files channel, turn retry through the
                    // retry-turn route. Announcing a capability that has no
                    // handler is worse than omitting it (the app shows a
                    // button that fails).
                    "capabilities": [
                        "capability-baseline-v1",
                        "long-capability-lists-v1",
                        "media-attachments",
                        "eml-attachments",
                        "zip-attachments",
                        "mp4-attachments",
                        "svg-attachments",
                        "any-file-attachments",
                        "agent-turn-retry-v1",
                        "agent-pending-runtime-v1",
                        "conversation-pagination",
                        "agent-runtime-snapshots",
                        "attachment-preview-v1",
                        "sidebar-folders-v1",
                        "sidebar-pins-v1",
                        "agent-colors-v1",
                        "agent-hidden-v1",
                        "agent-notification-levels-v1",
                        "context-reset-v1",
                        "agent-memories-v1",
                        "agent-routines-v1",
                        "storage-v1",
                        "storage-disk-v1",
                        "storage-channel-v1",
                        "queue-edit-v1",
                        "agent-thread-queue-v1",
                        "queue-window-v1",
                        "queue-hold-v1",
                        "model-steering-v1",
                        "agent-threads-v1",
                        "agent-thread-reads-v1",
                        "agent-thread-pages-v1",
                        "message-delete-v1",
                        "message-pins-v1",
                        "agent-model-inputs-v1",
                        "model-visibility-v1",
                        "model-visibility-kept-v1",
                        "agent-archived-threads-v1",
                        "agent-thread-branches-v1",
                        "agent-tasks-v1",
                        "agent-queue-task-v1",
                        "machine-resources-v1",
                        "host-timezone-v1",
                        "agent-instructions-v1",
                        "background-processes-v1",
                        "agent-background-work-v1",
                        "agent-usage-limit-v1",
                        "agent-memory-limit-v1",
                        "agent-task-limit-v1",
                        "agent-fast-mode-v1",
                        "agent-speed-v1",
                        "agent-admin-v1",
                        "agent-host-settings-v1",
                        "agent-defaults-v1",
                        // Backup model order (agent-backup-models-v1): the
                        // optional per-choice `reasoningEffort` is part of
                        // the same route, so the effort capability
                        // (agent-backup-model-effort-v1) ships together.
                        "agent-backup-models-v1",
                        "agent-backup-model-effort-v1",
                        "prompt-cache-ttl-v1",
                        "prompt-cache-ttl-pi-v1",
                        "context-compaction-sizes-v1",
                        "claude-compact-window-v1",
                        "cache-expiry-compaction-v1",
                        "agent-session-settings-v1",
                        "agent-folders-v1",
                        "agent-thread-requests-v1",
                        "agent-waits-v1",
                        "agent-thread-replies-v1",
                        "agent-thread-files-v1",
                        "thread-message-search-v1",
                        "chat-colors-v1",
                        "agent-access-v1",
                        "conversation-file-search-v1",
                        "storage-user-files-v1",
                        "conversation-unread-from-v1",
                        "conversation-unread",
                        "chat-history-v1",
                        "agent-active-queues-v1",
                        "agent-activity",
                        "agent-plan-card-v1",
                        "agent-new-chat-v1",
                        "agent-builtin-memory-v1",
                        "routine-recovery-v1",
                        "routine-flow-stop-v1",
                        "routine-run-command-v1",
                        "routine-pause-reasons-v1",
                        "routine-run-place-v1",
                        "routines-once-v1",
                        "routine-flows-v1",
                        "routine-results-v1",
                        "routine-quiet-answers-v1",
                        "pending-approval-v1",
                        "pending-prompts-v1",
                        "provider-default-v1",
                        "provider-use-v1",
                        "provider-environment-v1",
                        "provider-detection-v1",
                        "provider-model-source-v1",
                        "host-appearance-v1",
                        "host-personality-v1",
                        "host-admin-v1",
                        "mcp-servers-v1",
                        "mcp-many-servers-v1",
                        "host-turn-limits-v1",
                        "host-turn-limits-events-v1",
                        "host-agent-limit-v1",
                        "host-signal-home-v1",
                        "host-update-early-access-v1",
                        "host-release-v1",
                        "server-audit-v1",
                        "custom-provider-harness-choice-v1",
                        "custom-provider-edit-v1",
                        "custom-provider-harness-v1",
                        "skills-admin-v1",
                        "skill-library-v1",
                        "skill-learning-v1",
                        "library-folders-v1",
                        "github-skills-v1",
                        "mcp-access-v1",
                        "local-servers-v1",
                        "workspace-directory-v1",
                        "attention-queue-v1",
                        "channel-folders-v1",
                        "agent-voices-v1",
                        "browser-profiles-v1",
                        "browser-profiles-events-v1",
                        "usage-credits-v1",
                        "email-drafts-v1",
                        "email-templates-v1",
                        "workflow-folders-v1",
                        "workflows-step-settings-v1",
                        "workflows-portable-v1",
                        "workflows-pause-v1",
                        "media-approval-credits-v1",
                        "channel-chats-v1",
                        "channel-delete-v1",
                        "channel-task-cancel-v1",
                    ],
                    // V10 `absent`: baseline capabilities this host never
                    // serves (host-admin design §5; Bun
                    // `team-api-server.ts:3669-3670`). `mac-apps-limit-v1`
                    // is absent off macOS and `workspace-only-process-
                    // limit-v1` is absent where processes cannot be
                    // confined; this host is a Linux chroot on Android, so
                    // both hold permanently. Deferred/blocked capabilities
                    // (key rotation, notification rules, instance transfer)
                    // are NOT absent: they are pending decisions, not
                    // confirmed never-servable.
                    "absent": [
                        "mac-apps-limit-v1",
                        "workspace-only-process-limit-v1",
                    ],
                }),
            ),
            Vec::new(),
        )),
        ("GET", ["v1", "health"]) | ("GET", ["v1", "status"]) => Ok((
            http_result(200, json!({"ok": true, "status": "ok"})),
            Vec::new(),
        )),
        ("POST", ["v1", "agents"]) => {
            let created = create_agent(ctx, &body).await?;
            Ok((http_result(201, created), Vec::new()))
        }
        ("PATCH", ["v1", "agents", agent_id]) => {
            let updated = update_agent(ctx, agent_id, &body).await?;
            Ok((http_result(200, updated), Vec::new()))
        }
        ("GET", ["v1", "agents"]) => {
            let agents = load_agents(ctx).await.map(|rows| {
                rows.iter()
                    .map(|row| row.bot.clone())
                    .collect::<Vec<Value>>()
            })?;
            Ok((http_result(200, Value::Array(agents)), Vec::new()))
        }
        ("DELETE", ["v1", "agents", agent_id]) => {
            // One transaction that also removes every child row of the
            // agent's threads (see `threads::delete_agent`); the old
            // two-statement script orphaned those rows.
            threads::delete_agent(ctx, agent_id).await?;
            notify_agents_changed(ctx).await;
            Ok((http_result(204, json!({})), Vec::new()))
        }
        // Agent instruction files (agent-instructions-v1): read/save the
        // AGENTS.md / CLAUDE.md of the agent's working directory; saves
        // carry optimistic-concurrency `expected` (409 on mismatch).
        ("POST", ["v1", "admin", "agents", "instructions"]) => {
            let snapshot = instructions::read_instructions(ctx, &body)?;
            Ok((http_result(200, snapshot), Vec::new()))
        }
        ("POST", ["v1", "admin", "agents", "instructions", "save"]) => {
            let snapshot = instructions::save_instructions(ctx, &body)?;
            Ok((http_result(200, snapshot), Vec::new()))
        }
        // Custom agents (custom-agents-v1): no spawner on this host, so all
        // three admin routes answer 400 before the body is read — the same
        // refusal Bun makes when its custom-agent service is absent.
        ("POST", ["v1", "admin", "custom-agents", "list"])
        | ("POST", ["v1", "admin", "custom-agents", "save"])
        | ("POST", ["v1", "admin", "custom-agents", "delete"]) => Err(custom_agents::unavailable()),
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
            let snapshot = load_conversation(ctx, agent_id).await?;
            Ok((http_result(200, snapshot), Vec::new()))
        }
        ("GET", ["v1", "agents", agent_id, "conversation-page"]) => {
            let page = load_conversation_page(ctx, agent_id, &query).await?;
            Ok((http_result(200, page), Vec::new()))
        }
        // thread-message-search-v1: conversation messages whose text holds
        // the query, over the same projection and exclusions as the fork
        // (`src/thread_search.rs`).
        ("POST", ["v1", "messages", "search-threads"]) => Ok((
            http_result(200, thread_search::search(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agents", agent_id, "messages"]) => {
            // Fast path unchanged: an idle agent with a free turn lock runs
            // synchronously and answers after the turn, as before. When a
            // turn is already running (or this agent still has queued work,
            // e.g. an entry held by an edit session), the message joins the
            // agent's queue instead of blocking: the caller gets the same
            // 202 receipt shape with status "queued" at once, a
            // `queue-changed` event announces the new snapshot, and the
            // per-agent worker drains the queue in order through the same
            // `send_chat` path.
            let idle =
                !crate::queue::is_busy(agent_id).await && matches!(ctx.turn.try_lock(), Ok(_guard));
            if idle {
                let sent = send_chat(ctx, request_id, agent_id, &body, false).await?;
                // Bun `route-agent-conversation` answers 202 with the queued
                // receipt only: `{messageId, deliveries:[{id, recipientBotId,
                // status, position}]}` (wire keys, client converts
                // `recipientBotId`). No reply/text extras — the persisted page
                // and the events frames carry the answer.
                let result_body = json!({
                    "messageId": sent.message_id,
                    "deliveries": [{
                        "id": sent.delivery_id,
                        "recipientBotId": sent.agent_id,
                        "recipientAgentId": sent.agent_id.clone(),
                        "status": "completed",
                        "position": 1,
                    }],
                });
                Ok((
                    http_result(202, result_body),
                    text_frames(sent.event_frames),
                ))
            } else {
                // A queued post for an agent that does not exist would 202 and
                // then die inside the worker; reject it here.
                if !agent_exists(ctx, agent_id).await {
                    return Err(RpcError::new("not_found", "agent not found", 404));
                }
                let entry = build_queued_entry(ctx, agent_id, &body)?;
                let position = crate::queue::enqueue(agent_id, entry.clone()).await;
                ensure_queue_worker(ctx, agent_id).await;
                let frames = queue_changed_frames(ctx, agent_id).await;
                let result_body = json!({
                    "messageId": entry.message_id,
                    "deliveries": [{
                        "id": entry.id,
                        "recipientBotId": agent_id,
                        "recipientAgentId": agent_id,
                        "status": "queued",
                        "position": position,
                    }],
                });
                Ok((http_result(202, result_body), frames))
            }
        }
        ("POST", ["v1", "agents", _agent_id, "interrupt"]) => {
            // `session/cancel` to the agent. The client ignores this body
            // (`ignoreResponse`), so a plain ok is enough; `cancelled=false`
            // means no session was warm (nothing to stop).
            let cancelled = ctx.acp.cancel().await;
            eprintln!("rpc: interrupt cancelled={cancelled}");
            Ok((
                http_result(200, json!({"ok": true, "cancelled": cancelled})),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "agents", agent_id, "retry-turn"])
        | ("POST", ["v1", "agents", agent_id, "retry-turn", "model"]) => {
            // Re-run the last user message of the thread. The reply reaches
            // the client through the events channel, not the response.
            let snapshot = load_conversation(ctx, agent_id).await?;
            let last_user = snapshot
                .get("messages")
                .and_then(Value::as_array)
                .and_then(|messages| {
                    messages.iter().rev().find(|message| {
                        matches!(
                            message.get("author").and_then(Value::as_str),
                            Some("user") | Some("agent")
                        )
                    })
                })
                .and_then(|message| message.get("text"))
                .and_then(Value::as_str)
                .map(str::to_string);
            match last_user {
                Some(text) => {
                    // `retry-turn/model` carries the model to retry on; apply
                    // it to the agent row first so send_chat picks it up.
                    if normalized.ends_with("/model") {
                        if let Some(model) = body.get("model").and_then(Value::as_str) {
                            let provider = model.split('/').next().unwrap_or("");
                            if !provider.is_empty() && model.len() <= 160 {
                                let _ = update_agent_runtime(
                                    ctx,
                                    agent_id,
                                    provider,
                                    model,
                                    body.get("reasoningEffort").and_then(Value::as_str),
                                )
                                .await;
                            }
                        }
                    }
                    let sent =
                        send_chat(ctx, request_id, agent_id, &json!({"text": text}), false).await?;
                    Ok((
                        http_result(200, json!({"ok": true})),
                        text_frames(sent.event_frames),
                    ))
                }
                None => Err(RpcError::new("not_found", "no user message to retry", 404)),
            }
        }
        // Model picker: the app persists provider/model/reasoningEffort per
        // agent while the agent keeps running (`agent-pending-runtime-v1`).
        ("POST", ["v1", "agent-pending-runtime", "update"]) => {
            let agent_id = body
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("agentId is required"))?;
            let provider = body
                .get("provider")
                .and_then(Value::as_str)
                .filter(|p| !p.is_empty() && p.len() <= 128)
                .ok_or_else(|| invalid_request("provider is required"))?;
            let model = body
                .get("model")
                .and_then(Value::as_str)
                .filter(|m| !m.is_empty() && m.len() <= 160)
                .ok_or_else(|| invalid_request("model is required"))?;
            let effort = body
                .get("reasoningEffort")
                .and_then(Value::as_str)
                .filter(|e| !e.is_empty() && e.len() <= 32);
            let combined = if model.contains('/') {
                model.to_string()
            } else {
                format!("{provider}/{model}")
            };
            update_agent_runtime(ctx, agent_id, provider, &combined, effort).await?;
            // Keep the live ACP session in step with the picker.
            let cwd = ctx.workdir.to_string_lossy().to_string();
            let _ = ctx.acp.set_model(&combined, &cwd).await;
            Ok((http_result(200, json!({})), Vec::new()))
        }
        // Read state: the app marks a conversation read/unread and expects the
        // resulting state back (badges). Failures (unknown agent, unreadable
        // DB) surface as errors instead of a zero state: a zero state after
        // marking unread would clear the badge the app just asked to raise.
        ("POST", ["v1", "agents", agent_id, "conversation", "read"])
        | ("POST", ["v1", "agents", agent_id, "conversation", "unread"]) => {
            let read = normalized.ends_with("/read");
            let through = body
                .get("throughMessageId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .map(str::to_string);
            let state = mark_conversation_read(
                ctx,
                agent_id,
                if read { through.as_deref() } else { None },
                read,
            )
            .await?;
            Ok((http_result(200, state), Vec::new()))
        }
        // Agent memories: list/create/update/delete (agent-memories-v1).
        ("GET", ["v1", "agents", agent_id, "memories"]) => {
            let memories = load_memories(ctx, agent_id).await;
            Ok((http_result(200, Value::Array(memories)), Vec::new()))
        }
        ("POST", ["v1", "agents", agent_id, "memories"]) => {
            let text = body
                .get("text")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|text| !text.is_empty() && text.chars().count() <= 4_000)
                .ok_or_else(|| invalid_request("text is required"))?;
            let memory = save_memory(ctx, agent_id, None, text).await?;
            notify_agent(ctx, "memories-changed", agent_id).await;
            Ok((http_result(200, memory), Vec::new()))
        }
        ("PATCH", ["v1", "agents", agent_id, "memories", memory_id]) => {
            let text = body
                .get("text")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|text| !text.is_empty() && text.chars().count() <= 4_000)
                .ok_or_else(|| invalid_request("text is required"))?;
            let memory = save_memory(ctx, agent_id, Some(memory_id), text).await?;
            notify_agent(ctx, "memories-changed", agent_id).await;
            Ok((http_result(200, memory), Vec::new()))
        }
        ("DELETE", ["v1", "agents", agent_id, "memories", memory_id]) => {
            let _ = agent_id;
            let _ = sqlite_exec(
                ctx,
                &format!(
                    "DELETE FROM projection_agent_memories WHERE memory_id = {};",
                    sql_lit(memory_id)
                ),
            )
            .await;
            notify_agent(ctx, "memories-changed", agent_id).await;
            Ok((http_result(204, json!({})), Vec::new()))
        }
        // Clear every memory of one agent (same codec, no `memoryId`). The
        // orphan selection rows go with them; `memories-changed` refreshes
        // the app like the per-id delete.
        ("DELETE", ["v1", "agents", agent_id, "memories"]) => {
            agent_memories::clear_memories(ctx, agent_id).await?;
            notify_agent(ctx, "memories-changed", agent_id).await;
            Ok((http_result(204, json!({})), Vec::new()))
        }
        // Paged review and the essential/searchable selection of the agent's
        // memories (agent-memories-v1). The listing is id-ordered and strips
        // `site`; the selection state is backed by
        // `agent_memory_selections`; `inclusion` is the revision-checked
        // toggle.
        ("POST", ["v1", "agent-memories", "page"]) => Ok((
            http_result(200, agent_memories::memory_page(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-memories", "selection"]) => Ok((
            http_result(200, agent_memories::memory_selection(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-memories", "inclusion"]) => Ok((
            http_result(200, agent_memories::memory_inclusion(ctx, &body).await?),
            Vec::new(),
        )),
        // Per-agent backup model order (agent-backup-models-v1): read the
        // configured fallback chain, or replace/clear it. The settings
        // shape is `{backupModels, usageLimitReturn}`; `backupModels` is
        // `null` until configured (the codec marks it nullable).
        ("POST", ["v1", "admin", "agents", "backup-models"]) => Ok((
            http_result(
                200,
                backup_models::backup_models_settings(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "backup-models", "update"]) => Ok((
            http_result(200, backup_models::backup_models_update(ctx, &body).await?),
            Vec::new(),
        )),
        // Agent session settings (agent-session-settings-v1): the ACP
        // `configOptions` snapshot plus this agent's persisted overrides.
        ("POST", ["v1", "admin", "agents", "session-settings"]) => {
            let agent_id = session_settings_agent_id(ctx, &body).await?;
            Ok((
                http_result(200, session_settings_body(ctx, &agent_id).await),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "admin", "agents", "session-settings", "set"]) => {
            let agent_id = session_settings_agent_id(ctx, &body).await?;
            let setting_id = session_setting_id(&body)?;
            let value = match body.get("value") {
                Some(Value::Bool(flag)) => Value::Bool(*flag),
                Some(Value::String(text)) if text.chars().count() <= 4096 => {
                    Value::String(text.clone())
                }
                _ => return Err(invalid_request("value is invalid")),
            };
            set_session_setting(ctx, &agent_id, &setting_id, &value).await?;
            Ok((
                http_result(200, session_settings_body(ctx, &agent_id).await),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "admin", "agents", "session-settings", "reset"]) => {
            let agent_id = session_settings_agent_id(ctx, &body).await?;
            let setting_id = session_setting_id(&body)?;
            reset_session_setting(ctx, &agent_id, &setting_id).await?;
            Ok((
                http_result(200, session_settings_body(ctx, &agent_id).await),
                Vec::new(),
            ))
        }
        // New chat: rotate the agent's thread and drop the ACP session so the
        // next turn starts with an empty context (context-reset-v1).
        ("POST", ["v1", "agent-context", "clear"]) => {
            let agent_id = body
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("agentId is required"))?;
            rotate_thread(ctx, agent_id).await?;
            ctx.acp.reset_session().await;
            Ok((http_result(200, json!({})), Vec::new()))
        }
        // Reactions: one emoji per message (`emoji: null` clears it).
        ("POST", ["v1", "agents", _agent_id, "reactions"]) => {
            let message_id = body
                .get("messageId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("messageId is required"))?;
            let emoji = match body.get("emoji") {
                None | Some(Value::Null) => None,
                Some(Value::String(text)) if !text.is_empty() && text.chars().count() <= 32 => {
                    Some(text.clone())
                }
                _ => return Err(invalid_request("emoji is invalid")),
            };
            set_reaction(ctx, message_id, emoji.as_deref()).await?;
            Ok((http_result(200, json!({})), Vec::new()))
        }
        // Per-agent limits the app edits (agent-usage-limit-v1,
        // agent-memory-limit-v1, agent-task-limit-v1, agent-fast-mode-v1,
        // agent-speed-v1 settings): handlers and the shared
        // `<userData>/settings/limits.json` store live in `limits.rs`. The
        // speed models list above stays on the ACP cache.
        ("POST", ["v1", "admin", "host", "agent-memory-limit"]) => Ok((
            http_result(200, crate::limits::memory_limit_get(&ctx.user_data)),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "agent-memory-limit", "update"]) => Ok((
            http_result(
                200,
                crate::limits::memory_limit_update(&ctx.user_data, &body)?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "task-limit"]) => Ok((
            http_result(200, crate::limits::task_limit_get(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "task-limit", "update"]) => Ok((
            http_result(200, crate::limits::task_limit_update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-fast-mode"]) => Ok((
            http_result(200, crate::limits::fast_mode_get(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-fast-mode", "update"]) => Ok((
            http_result(200, crate::limits::fast_mode_update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-speed"]) => Ok((
            http_result(200, crate::limits::speed_get(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-speed", "update"]) => Ok((
            http_result(200, crate::limits::speed_update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-usage-limit", "list"]) => Ok((
            http_result(200, crate::limits::usage_limit_snapshot(&ctx.user_data)),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-usage-limit", "switch"]) => Ok((
            http_result(200, crate::limits::usage_limit_switch(ctx, &body).await?),
            Vec::new(),
        )),
        // Delete one message (the app gates this on message-delete-v1).
        ("POST", ["v1", "messages", "delete"]) => {
            let message_id = body
                .get("messageId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("messageId is required"))?;
            delete_message(ctx, message_id).await?;
            Ok((http_result(200, json!({})), Vec::new()))
        }
        // Task-scoped delete (message-delete-v1 `task`): the same delete, but
        // the message must belong to the task's thread, so a stale taskId
        // cannot remove a message from another conversation.
        ("POST", ["v1", "messages", "delete-task"]) => {
            let agent_id = body
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("agentId is required"))?;
            let task_id = body
                .get("taskId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("taskId is required"))?;
            let message_id = body
                .get("messageId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("messageId is required"))?;
            let thread_id = threads::resolve_task_thread(ctx, agent_id, task_id, None).await?;
            let rows = sqlite_json_rows(
                ctx,
                &format!(
                    "SELECT 1 AS found FROM projection_thread_messages \
                     WHERE thread_id = {thread} AND message_id = {message} LIMIT 1;",
                    thread = sql_lit(&thread_id),
                    message = sql_lit(message_id)
                ),
            )
            .await?;
            if rows.is_empty() {
                return Err(RpcError::new("not_found", "message not found", 404));
            }
            delete_message(ctx, message_id).await?;
            Ok((http_result(200, json!({})), Vec::new()))
        }
        // Channel-scoped delete (message-delete-v1 `channel`). This host
        // serves no channel message store, so the only honest answer is 404:
        // the channel is unknown here, and returning 200 would claim a delete
        // that never happened.
        ("POST", ["v1", "channels", "messages", "delete"]) => {
            let channel_id = body
                .get("channelId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("channelId is required"))?;
            let known = threads::existing_tables(ctx, &["projection_channels"])
                .await
                .into_iter()
                .any(|table| table == "projection_channels");
            if known {
                let rows = sqlite_json_rows(
                    ctx,
                    &format!(
                        "SELECT 1 AS found FROM projection_channels WHERE channel_id = {} LIMIT 1;",
                        sql_lit(channel_id)
                    ),
                )
                .await
                .unwrap_or_default();
                if rows.is_empty() {
                    return Err(RpcError::new("not_found", "channel not found", 404));
                }
            }
            Err(RpcError::new("not_found", "channel message not found", 404))
        }
        // Thread window around one message (message-pins-v1 `readThread`):
        // the conversation slice the app shows when a pinned message is
        // opened, plus whether older/newer messages exist.
        ("POST", ["v1", "message-pins", "read-thread"]) => {
            let agent_id = body
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("agentId is required"))?;
            let message_id = body
                .get("messageId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("messageId is required"))?;
            let limit = body
                .get("limit")
                .and_then(Value::as_u64)
                .unwrap_or(50)
                .clamp(1, 200);
            let query = vec![
                ("around".to_string(), message_id.to_string()),
                ("limit".to_string(), limit.to_string()),
            ];
            let page = load_conversation_page(ctx, agent_id, &query).await?;
            let has_older = page
                .pointer("/pageInfo/hasOlder")
                .and_then(Value::as_bool)
                .unwrap_or(false);
            // The page IS the conversation snapshot plus a `pageInfo` tail;
            // the codec wants the snapshot without the paging metadata.
            let mut conversation = page.clone();
            if let Some(map) = conversation.as_object_mut() {
                map.remove("pageInfo");
            }
            // Newer messages exist when the newest message of the thread is
            // not the anchor itself.
            let has_newer = match resolve_thread(ctx, agent_id).await? {
                Some(thread_id) => threads::latest_message_id(ctx, &thread_id)
                    .await
                    .is_some_and(|latest| latest != message_id),
                None => false,
            };
            Ok((
                http_result(
                    200,
                    json!({
                        "conversation": conversation,
                        "hasOlder": has_older,
                        "hasNewer": has_newer,
                    }),
                ),
                Vec::new(),
            ))
        }
        // Message search: the app's search screen (no capability gate).
        ("GET", ["v1", "messages", "search"]) => {
            let query_text = query_get(&query, "q").unwrap_or_default();
            let limit = query_get(&query, "limit")
                .and_then(|value| value.parse::<usize>().ok())
                .unwrap_or(50)
                .clamp(1, 100);
            let offset = query_get(&query, "cursor")
                .and_then(|cursor| cursor.strip_prefix("offset:").map(str::to_string))
                .and_then(|value| value.parse::<usize>().ok())
                .unwrap_or(0);
            let page = search_messages(ctx, &query_text, limit, offset).await?;
            Ok((http_result(200, page), Vec::new()))
        }
        // Agent tasks (agent-tasks-v1): list/read/stop/close/reopen
        // over the thread registry; start/send run the turn through
        // the same dispatch as the messages route.
        ("POST", ["v1", "agent-tasks", "list"]) => {
            Ok((http_result(200, tasks::list(ctx, &body).await?), Vec::new()))
        }
        ("POST", ["v1", "agent-tasks", "read"]) => {
            Ok((http_result(200, tasks::read(ctx, &body).await?), Vec::new()))
        }
        ("POST", ["v1", "agent-tasks", "stop"]) => {
            Ok((http_result(200, tasks::stop(ctx, &body).await?), Vec::new()))
        }
        ("POST", ["v1", "agent-tasks", "close"]) => Ok((
            http_result(200, tasks::close(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-tasks", "reopen"]) => Ok((
            http_result(200, tasks::reopen(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-tasks", "start"]) => {
            let (task, frames) = tasks::start(ctx, &body).await?;
            Ok((http_result(200, task), frames))
        }
        ("POST", ["v1", "agent-tasks", "send"]) => {
            let (receipt, frames) = tasks::send(ctx, &body).await?;
            Ok((http_result(202, receipt), frames))
        }
        // agent-queue-task-v1: turn a queued delivery into a task (the
        // `start` shape). The task is created before the delivery is
        // cancelled so a turn can never be run twice.
        ("POST", ["v1", "agent-tasks", "from-queued-message"]) => {
            let (task, frames) = tasks::from_queued_message(ctx, &body).await?;
            Ok((http_result(200, task), frames))
        }
        // Attachments. The app streams the bytes over the `files` channel
        // first and then calls this route with `bodyTransferId`.
        ("POST", ["v1", "attachments"]) => {
            let Some(transfer_id) = body_transfer.as_deref() else {
                return Err(RpcError::new(
                    "invalid_request",
                    "bodyTransferId is required",
                    400,
                ));
            };
            let Some(staged) = ctx.files.take_staged(transfer_id) else {
                return Err(RpcError::new(
                    "invalid_request",
                    "upload not found or incomplete",
                    400,
                ));
            };
            let name = query_get(&query, "name");
            let mime = object.get("contentType").and_then(Value::as_str);
            match ctx.files.save_attachment(&staged, name.as_deref(), mime) {
                Ok(summary) => Ok((http_result(201, summary), Vec::new())),
                Err(fault) => {
                    eprintln!("rpc: attachment save failed code={}", fault.code);
                    Err(RpcError::new("invalid_attachment", &fault.message, 400))
                }
            }
        }
        // A non-JSON response is streamed over `files` and referenced from the
        // RPC result (`{status, body: null, file}`), per spec §4.1.
        ("GET", ["v1", "attachments", attachment_id])
        | ("GET", ["v1", "attachments", attachment_id, "preview"]) => {
            let Some(staged) = ctx.files.attachment(attachment_id) else {
                return Err(RpcError::new("not_found", "attachment not found", 404));
            };
            let transfer_id = new_uuid();
            let (open, chunks, complete) =
                crate::files::Store::download_frames(&staged, &transfer_id, Some(request_id));
            let mut frames = Vec::with_capacity(chunks.len() + 2);
            frames.push((
                "files".to_string(),
                crate::signal::Payload::Text(open.to_string()),
            ));
            for chunk in chunks {
                frames.push(("files".to_string(), crate::signal::Payload::Binary(chunk)));
            }
            frames.push((
                "files".to_string(),
                crate::signal::Payload::Text(complete.to_string()),
            ));
            Ok((
                json!({
                    "status": 200,
                    "body": Value::Null,
                    "file": {
                        "transferId": transfer_id,
                        "name": staged.name,
                        "mimeType": staged.mime,
                        "size": staged.size,
                    },
                }),
                frames,
            ))
        }
        ("DELETE", ["v1", "attachments", attachment_id]) => {
            if ctx.files.delete_attachment(attachment_id) {
                Ok((http_result(204, json!({})), Vec::new()))
            } else {
                Err(RpcError::new("not_found", "attachment not found", 404))
            }
        }
        // UI-state routes. The Bun handlers are POST-only reads (empty body);
        // GET is accepted too so a method variance cannot re-open the polling
        // loop. Mutations live on the /set, /actions, /seed and /server
        // subroutes, exactly as in the Bun route modules.
        ("GET" | "POST", ["v1", "sidebar-folders"]) => {
            let state = load_ui_state(ctx);
            Ok((http_result(200, state_layout_snapshot(&state)), Vec::new()))
        }
        ("POST", ["v1", "sidebar-folders", "actions"]) => Ok((
            http_result(200, route_sidebar_action(ctx, &body)?),
            Vec::new(),
        )),
        ("GET" | "POST", ["v1", "hidden-agents"]) => {
            let state = load_ui_state(ctx);
            Ok((http_result(200, state_hidden_snapshot(&state)), Vec::new()))
        }
        // Agent folders (agent-folders-v1): per-agent extra folders and
        // folder exclusions, browsing included (`agent_folders.rs`).
        ("POST", ["v1", "admin", "agents", "folders"]) => Ok((
            http_result(200, agent_folders::agent_folders_list(ctx, &body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "folders", "add"]) => Ok((
            http_result(200, agent_folders::agent_folders_add(ctx, &body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "folders", "remove"]) => Ok((
            http_result(200, agent_folders::agent_folders_remove(ctx, &body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "folders", "exclude"]) => Ok((
            http_result(200, agent_folders::agent_folders_exclude(ctx, &body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "folders", "include"]) => Ok((
            http_result(200, agent_folders::agent_folders_include(ctx, &body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "folders", "browse"]) => Ok((
            http_result(200, agent_folders::agent_folders_browse(ctx, &body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "hidden-agents", "set"]) => {
            Ok((http_result(200, route_hidden_set(ctx, &body)?), Vec::new()))
        }
        ("GET" | "POST", ["v1", "agent-colors"]) => {
            let state = load_ui_state(ctx);
            Ok((http_result(200, state_colors_snapshot(&state)), Vec::new()))
        }
        ("POST", ["v1", "agent-colors", "set"]) => {
            Ok((http_result(200, route_color_set(ctx, &body)?), Vec::new()))
        }
        ("GET" | "POST", ["v1", "sidebar-pins"]) => {
            let state = load_ui_state(ctx);
            Ok((http_result(200, state_pins_snapshot(&state)), Vec::new()))
        }
        ("POST", ["v1", "sidebar-pins", "set"]) | ("POST", ["v1", "sidebar-pins", "seed"]) => {
            Ok((http_result(200, route_pins_set(ctx, &body)?), Vec::new()))
        }
        ("GET" | "POST", ["v1", "agent-notification-levels"]) => {
            let state = load_ui_state(ctx);
            Ok((http_result(200, state_levels_snapshot(&state)), Vec::new()))
        }
        ("POST", ["v1", "agent-notification-levels", "set"]) => {
            Ok((http_result(200, route_level_set(ctx, &body)?), Vec::new()))
        }
        ("POST", ["v1", "agent-notification-levels", "server"]) => Ok((
            http_result(200, route_level_server(ctx, &body)?),
            Vec::new(),
        )),
        ("GET", ["v1", "agents", "conversation-reads"]) => Ok((
            http_result(200, load_conversation_reads(ctx).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "background-processes", "list"]) => {
            // Walks /proc: filesystem work that must not run on a worker.
            let processes = tokio::task::spawn_blocking(crate::procs::list_processes)
                .await
                .unwrap_or_default();
            Ok((
                http_result(200, json!({"processes": processes})),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "admin", "background-processes", "stop"]) => {
            let id = body
                .get("id")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_string();
            // SIGTERM plus up to 3 s of waiting: blocking work, off the
            // async runtime so a stubborn child cannot stall other requests.
            let stopped =
                tokio::task::spawn_blocking(move || crate::procs::stop_process(&id)).await;
            let outcome = match stopped {
                Ok(result) => result,
                Err(_) => Err(crate::procs::ProcsError::Host(
                    "stop task failed".to_string(),
                )),
            };
            match outcome {
                Ok(()) => Ok((http_result(200, json!({})), Vec::new())),
                Err(crate::procs::ProcsError::NotFound) => Err(RpcError::new(
                    "not_found",
                    "background process not found",
                    404,
                )),
                Err(crate::procs::ProcsError::Forbidden) => Err(RpcError::new(
                    "forbidden",
                    "process was not started by this host",
                    403,
                )),
                Err(crate::procs::ProcsError::Host(message)) => Err(RpcError::host_error(&message)),
            }
        }
        ("GET", ["v1", "browser", "tabs"]) => Ok((http_result(200, json!([])), Vec::new())),
        // Browser (`browser-navigation`, `browser-user-control`,
        // `browser-teach-v1`, `browser-page-state-v1`,
        // `browser-permissions-v1`, `browser-http-sign-in-v1`,
        // `browser-element-notes-v1`, `browser-sign-in-v1`,
        // `browser-sign-in-storage-v1`, `browser-view`,
        // `browser-secret-vault-v1`, `client-browser-v1`): the reads
        // answer the empty shapes and every action refuses — this host has
        // no browser engine, mirroring the Bun headless host. None is
        // announced. See src/browser.rs.
        ("GET", ["v1", "browser", "display"]) => Ok((
            http_result(200, browser::display(ctx, &body).await?),
            Vec::new(),
        )),
        ("GET", ["v1", "browser", "control"]) => Ok((
            http_result(200, browser::control(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "browser", "open"])
        | ("POST", ["v1", "browser", "activate"])
        | ("POST", ["v1", "browser", "navigate"])
        | ("POST", ["v1", "browser", "load"])
        | ("POST", ["v1", "browser", "reload"])
        | ("POST", ["v1", "browser", "close"])
        | ("POST", ["v1", "browser", "preview"])
        | ("POST", ["v1", "browser", "visible"])
        | ("POST", ["v1", "browser", "user-control"])
        | ("POST", ["v1", "browser", "user-control", "take"])
        | ("POST", ["v1", "browser", "user-control", "release"])
        | ("POST", ["v1", "browser", "teach", "start"])
        | ("POST", ["v1", "browser", "teach", "stop"])
        | ("POST", ["v1", "browser", "page-state"])
        | ("POST", ["v1", "browser", "stop"])
        | ("POST", ["v1", "browser", "permissions"])
        | ("POST", ["v1", "browser", "permissions", "answer"])
        | ("POST", ["v1", "browser", "http-sign-in"])
        | ("POST", ["v1", "browser", "http-sign-in", "answer"])
        | ("POST", ["v1", "browser", "element-notes"])
        | ("POST", ["v1", "browser", "element-notes", "take"])
        | ("POST", ["v1", "browser", "element-notes", "change"])
        | ("POST", ["v1", "browser", "sign-in"])
        | ("POST", ["v1", "browser", "sign-in", "storage"])
        | ("POST", ["v1", "browser", "view", "sessions"])
        | ("DELETE", ["v1", "browser", "view", "sessions", _])
        | ("POST", ["v1", "browser-secrets", "respond-and-save"])
        | ("POST", ["v1", "client-browser", "presence"])
        | ("POST", ["v1", "client-browser", "result"]) => Err(browser::unavailable()),
        // `computer-activity-v1`: no push service to notify, so no phone
        // is ever woken. See src/browser.rs.
        ("POST", ["v1", "client", "activity"]) => Ok((
            http_result(200, browser::activity(ctx, &body).await?),
            Vec::new(),
        )),
        ("GET", ["v1", "channels"]) => {
            Ok((http_result(200, load_channels(ctx).await?), Vec::new()))
        }
        // Full channel page (see src/channels.rs): read, command, delete,
        // memories, routines — the other 14 routes of the channel page,
        // next to the list route above. Announced as `channel-chats-v1`
        // (list/read/command), `channel-delete-v1` and
        // `channel-task-cancel-v1` (the fork's `ipc-chat-channels.ts`
        // names; the settings routes ride with the page, ungated).
        ("POST", ["v1", "channels", "read"]) => Ok((
            http_result(200, channels::read_channel(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "commands"]) => Ok((
            http_result(200, channels::command(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "delete"]) => Ok((
            http_result(204, channels::delete_channel(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "memories"]) => Ok((
            http_result(200, channels::list_memories(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "memories", "create"]) => Ok((
            http_result(201, channels::create_memory(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "memories", "update"]) => Ok((
            http_result(200, channels::update_memory(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "memories", "delete"]) => Ok((
            http_result(204, channels::delete_memory(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "memories", "clear"]) => Ok((
            http_result(204, channels::clear_memories(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "routines"]) => Ok((
            http_result(200, channels::list_routines(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "routines", "create"]) => Ok((
            http_result(201, channels::create_routine(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "routines", "update"]) => Ok((
            http_result(200, channels::update_routine(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "routines", "delete"]) => Ok((
            http_result(204, channels::delete_routine(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "routines", "test"]) => Ok((
            http_result(201, channels::test_routine(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "routines", "runs"]) => Ok((
            http_result(200, channels::list_routine_runs(ctx, &body).await?),
            Vec::new(),
        )),
        ("GET", ["v1", "remote-screen", "capabilities"]) => {
            Ok((http_result(200, remote_capabilities()), Vec::new()))
        }
        // Remote screen (`remote-desktop-setup-v1`): `setup` answers the
        // real unavailable status of this machine; the session actions
        // refuse — no screen runtime on this host. Nothing announced.
        // See src/remote_screen.rs.
        ("POST", ["v1", "remote-screen", "setup"]) => Ok((
            http_result(200, remote_screen::setup(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "remote-screen", "test"])
        | ("POST", ["v1", "remote-screen", "sessions"])
        | ("PUT", ["v1", "remote-screen", "display"])
        | ("DELETE", ["v1", "remote-screen", "sessions", _]) => Err(remote_screen::unavailable()),
        ("GET" | "POST", ["v1", "admin", "host", "update", "status"]) => Ok((
            http_result(200, host_update::status_snapshot(ctx)),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "update", "check"]) => Ok((
            http_result(200, host_update::check_now(ctx).await),
            Vec::new(),
        )),
        // `host-update-v1` start/cancel: this host never downloads or
        // installs a release (remote updates are disabled), so there is
        // never anything to start or cancel. See src/host_update.rs.
        ("POST", ["v1", "admin", "host", "update", "start"]) => {
            Err(host_update::remote_updates_disabled())
        }
        ("POST", ["v1", "admin", "host", "update", "cancel"]) => {
            Err(host_update::remote_updates_disabled())
        }
        ("POST", ["v1", "admin", "host", "update", "settings"]) => Ok((
            http_result(200, host_update::update_settings(ctx, &body).await?),
            Vec::new(),
        )),
        // `host-member-update-v1`: the same poller and snapshot as the
        // admin routes, without the `/admin/` prefix (member start takes
        // an empty request per the codec, and is disabled like admin
        // start). See src/host_update.rs.
        ("GET" | "POST", ["v1", "host", "update", "status"]) => Ok((
            http_result(200, host_update::status_snapshot(ctx)),
            Vec::new(),
        )),
        ("POST", ["v1", "host", "update", "check"]) => Ok((
            http_result(200, host_update::check_now(ctx).await),
            Vec::new(),
        )),
        ("POST", ["v1", "host", "update", "start"]) => Err(host_update::remote_updates_disabled()),
        // `host-release-v1`: the same poller as the update snapshot, with
        // `method: "host-manager"`. See src/host_update.rs.
        ("GET" | "POST", ["v1", "host", "release", "status"]) => Ok((
            http_result(200, host_update::release_snapshot()),
            Vec::new(),
        )),
        ("POST", ["v1", "host", "release", "check"]) => Ok((
            http_result(200, host_update::release_check_now().await),
            Vec::new(),
        )),
        ("GET", ["v1", "agents", "models"]) => {
            Ok((http_result(200, agent_models(ctx).await), Vec::new()))
        }
        ("GET" | "POST", ["v1", "agent-speed", "models"]) => {
            Ok((http_result(200, agent_speed_models(ctx).await), Vec::new()))
        }
        // `agent-fast-mode-v1` models. The Rust host reads models from the
        // ACP cache, which does not carry `fastServiceTier`; the Bun host
        // lists only models with a fast tier, and inventing `"standard"`
        // here would be a lie. An empty list is valid per the codec
        // (`{models: list(fastModel, 1000)}`).
        ("GET" | "POST", ["v1", "agent-fast-mode", "models"]) => {
            Ok((http_result(200, json!({"models": []})), Vec::new()))
        }
        ("POST", ["v1", "agent-model-inputs", "list"]) => Ok((
            http_result(200, models::route_model_inputs_list(ctx).await),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "model-visibility"]) => {
            let catalog = models::route_catalog(ctx).await;
            Ok((
                http_result(
                    200,
                    models::route_visibility_settings(ctx, &catalog, &body)?,
                ),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "admin", "host", "model-visibility", "update"]) => {
            let catalog = models::route_catalog(ctx).await;
            Ok((
                http_result(200, models::route_visibility_update(ctx, &catalog, &body)?),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "model-visibility", "listing"]) => {
            let catalog = models::route_catalog(ctx).await;
            Ok((
                http_result(200, models::visibility_listing_from(ctx, &catalog)),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "model-visibility", "kept"]) => {
            let catalog = models::route_catalog(ctx).await;
            Ok((
                http_result(200, models::visibility_kept_from(ctx, &catalog)),
                Vec::new(),
            ))
        }
        ("GET" | "POST", ["v1", "model-steering", "list"]) => {
            Ok((http_result(200, model_steering(ctx).await), Vec::new()))
        }
        // Message pins (message-pins-v1): list + set for the agent's thread.
        ("POST", ["v1", "message-pins", "list"]) => {
            let agent_id = body
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("agentId is required"))?;
            Ok((
                http_result(200, pinned_snapshot(ctx, agent_id).await),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "message-pins", "set"]) => {
            let agent_id = body
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("agentId is required"))?;
            let message_id = body
                .get("messageId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("messageId is required"))?;
            let pinned = body
                .get("pinned")
                .and_then(Value::as_bool)
                .ok_or_else(|| invalid_request("pinned is required"))?;
            set_message_pin(ctx, agent_id, message_id, pinned).await?;
            notify_agent(ctx, "message-pins-changed", agent_id).await;
            Ok((
                http_result(200, pinned_snapshot(ctx, agent_id).await),
                Vec::new(),
            ))
        }
        // Agent routines: CRUD, manual test and run history. The scheduler in
        // `scheduler_loop` fires the due ones even with no app connected.
        ("GET", ["v1", "agents", agent_id, "routines"]) => Ok((
            http_result(200, Value::Array(load_routines(ctx, agent_id).await)),
            Vec::new(),
        )),
        ("POST", ["v1", "agents", agent_id, "routines"]) => {
            let routine = save_routine(ctx, agent_id, None, &body).await?;
            notify_agent(ctx, "routines-changed", agent_id).await;
            Ok((http_result(200, routine), Vec::new()))
        }
        ("PATCH", ["v1", "agents", agent_id, "routines", routine_id]) => {
            let routine = save_routine(ctx, agent_id, Some(routine_id), &body).await?;
            notify_agent(ctx, "routines-changed", agent_id).await;
            Ok((http_result(200, routine), Vec::new()))
        }
        ("DELETE", ["v1", "agents", agent_id, "routines", routine_id]) => {
            delete_routine(ctx, agent_id, routine_id).await?;
            notify_agent(ctx, "routines-changed", agent_id).await;
            Ok((http_result(204, json!({})), Vec::new()))
        }
        ("POST", ["v1", "agents", agent_id, "routines", routine_id, "test"]) => {
            let run = run_routine_now(ctx, agent_id, routine_id, Some("test")).await?;
            Ok((http_result(200, run), Vec::new()))
        }
        ("GET", ["v1", "agents", agent_id, "routines", routine_id, "runs"]) => {
            let limit = query_get(&query, "limit")
                .and_then(|value| value.parse::<usize>().ok())
                .unwrap_or(50);
            let runs = list_routine_runs(ctx, agent_id, routine_id, limit).await;
            Ok((http_result(200, Value::Array(runs)), Vec::new()))
        }
        // Agent threads (agent-threads-v1 / agent-thread-reads-v1 /
        // agent-thread-pages-v1): rename/delete, read state, older pages.
        ("POST", ["v1", "agent-threads", "list-archived"]) => Ok((
            http_result(
                200,
                thread_archive::list_archived_threads(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-threads", "branches"]) => Ok((
            http_result(200, thread_archive::list_thread_branches(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-threads", "branch"]) => Ok((
            http_result(200, thread_archive::branch_thread(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-threads", "rename"]) => Ok((
            http_result(200, threads::rename_thread(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-threads", "delete"]) => Ok((
            http_result(200, threads::delete_thread(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-threads", "reads"]) => Ok((
            http_result(200, threads::list_thread_reads(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-threads", "read"]) => Ok((
            http_result(200, threads::mark_thread_read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-threads", "read-older"]) => Ok((
            http_result(200, threads::read_older(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-thread-requests", "list"]) => Ok((
            http_result(200, thread_requests::list(ctx, &body).await?),
            Vec::new(),
        )),
        // Agent waits (agent-waits-v1): open waits of an agent. No
        // producer lands waits yet, so the listing is honestly empty;
        // cancel stamps woken_at (unknown/already woken waits 404).
        ("POST", ["v1", "agent-waits", "list"]) => {
            Ok((http_result(200, waits::list(ctx, &body).await?), Vec::new()))
        }
        ("POST", ["v1", "agent-waits", "cancel"]) => Ok((
            http_result(200, waits::cancel(ctx, &body).await?),
            Vec::new(),
        )),
        // agent-thread-replies-v1 / agent-thread-files-v1: send into a
        // thread with attachment drafts and an optional reply target.
        // They validate and delegate to the one task turn (`tasks::start`
        // / `tasks::send`), so the receipt matches agent-tasks-v1.
        ("POST", ["v1", "agent-threads", "send-reply"]) => {
            let (receipt, frames) = thread_send::send_reply(ctx, &body).await?;
            Ok((http_result(202, receipt), frames))
        }
        ("POST", ["v1", "agent-threads", "start-with-files"]) => {
            let (task, frames) = thread_send::start_with_files(ctx, &body).await?;
            Ok((http_result(200, task), frames))
        }
        ("POST", ["v1", "agent-threads", "send-with-files"]) => {
            let (receipt, frames) = thread_send::send_with_files(ctx, &body).await?;
            Ok((http_result(202, receipt), frames))
        }
        // agent-plan-card-v1: the agent's plan-card preference (effective
        // value: own setting, else the host default). Unknown agent 404s,
        // a missing non-boolean 400s; both routes answer the same snapshot.
        ("POST", ["v1", "admin", "agents", "plan-card"]) => Ok((
            http_result(200, plan_card::read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "plan-card", "update"]) => Ok((
            http_result(200, plan_card::update(ctx, &body).await?),
            Vec::new(),
        )),
        // Routine recovery (routine-recovery-v1): the missed-run-aware
        // routine list/save and the run history, over the same projections
        // the scheduler uses (src/routine_recovery.rs).
        ("POST", ["v1", "admin", "routine-recovery", "routines", "list"]) => Ok((
            http_result(200, routine_recovery::list_routines(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "routine-recovery", "routines", "save"]) => Ok((
            http_result(200, routine_recovery::save_routine(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "routine-recovery", "runs"]) => Ok((
            http_result(200, routine_recovery::list_runs(ctx, &body).await?),
            Vec::new(),
        )),
        // Routine run surfaces (routine-flow-stop-v1,
        // routine-run-command-v1, routine-pause-reasons-v1,
        // routine-run-place-v1): stop a run in flight, the automation run
        // command, the deferred-run pause reasons and the per-routine run
        // place. The list routes answer POST with a JSON body (Bun's shape)
        // and GET with `?agentId=` so a plain shell reader gets the same
        // snapshot.
        ("POST", ["v1", "routine-flows", "runs", "stop"]) => Ok((
            http_result(200, routine_actions::stop(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "routines", "run-command"]) => Ok((
            http_result(200, routine_actions::run_command(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "routine-pause-reasons"]) | ("GET", ["v1", "routine-pause-reasons"]) => {
            let agent_id = routine_actions::request_agent_id(&body, &query)?;
            Ok((
                http_result(200, routine_actions::pause_reasons(ctx, &agent_id).await?),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "routine-run-places"]) | ("GET", ["v1", "routine-run-places"]) => {
            let agent_id = routine_actions::request_agent_id(&body, &query)?;
            Ok((
                http_result(200, routine_actions::list_run_places(ctx, &agent_id).await?),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "routine-run-places", "set"]) => Ok((
            http_result(200, routine_actions::set_run_place(ctx, &body).await?),
            Vec::new(),
        )),
        // One-shot routines (routines-once-v1): own lazy table
        // `projection_routine_once`. Create/update validate the instant and
        // the codec caps, the list stops at ROUTINES_ONCE_LIST_LIMIT.
        ("POST", ["v1", "routines-once", "list"]) => Ok((
            http_result(200, routines_once::list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "routines-once", "create"]) => Ok((
            http_result(200, routines_once::create(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "routines-once", "update"]) => Ok((
            http_result(200, routines_once::update(ctx, &body).await?),
            Vec::new(),
        )),
        // Routine flows (routine-flows-v1): the canvas snapshot, its node
        // positions and the handoff links between agents. Positions and
        // links persist in the lazily created `projection_routine_flow_*`
        // tables; the canvas also projects the routine runners.
        ("POST", ["v1", "routine-flows", "canvas"]) => Ok((
            http_result(200, routine_flows::canvas(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "routine-flows", "positions", "save"]) => Ok((
            http_result(200, routine_flows::save_position(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "routine-flows", "positions", "remove"]) => Ok((
            http_result(200, routine_flows::remove_position(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "routine-flows", "links", "connect"]) => Ok((
            http_result(200, routine_flows::connect(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "routine-flows", "links", "disconnect"]) => Ok((
            http_result(200, routine_flows::disconnect(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "routine-flows", "links", "update"]) => Ok((
            http_result(200, routine_flows::update_link(ctx, &body).await?),
            Vec::new(),
        )),
        // Agent active queues (agent-active-queues-v1): the real in-memory
        // queue per agent, only for agents that hold deliveries.
        ("POST", ["v1", "agent-active-queues", "list"]) => Ok((
            http_result(200, active_queues::list(ctx, &body).await?),
            Vec::new(),
        )),
        // Routine results (routine-results-v1): the destinations this host can
        // post a routine answer into (none: no messaging connector ships here)
        // and the per-routine destination preference under
        // <userData>/settings/; all three are admin POSTs in the codec and in
        // `packages/team-client`, and an update for a connection this host does
        // not have is a 400 (`invalid_request`). The two reads also answer to
        // GET for plain clients (routine refs from the query string).
        ("GET", ["v1", "admin", "routine-results", "options"])
        | ("POST", ["v1", "admin", "routine-results", "options"]) => {
            Ok((http_result(200, routine_results::options()), Vec::new()))
        }
        ("POST", ["v1", "admin", "routine-results", "destination"]) => Ok((
            http_result(200, routine_results::destination(ctx, &body)?),
            Vec::new(),
        )),
        ("GET", ["v1", "admin", "routine-results", "destination"]) => {
            let query_body = json!({
                "agentId": query_get(&query, "agentId"),
                "routineId": query_get(&query, "routineId"),
            });
            Ok((
                http_result(200, routine_results::destination(ctx, &query_body)?),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "admin", "routine-results", "destination", "update"]) => Ok((
            http_result(200, routine_results::update_destination(ctx, &body).await?),
            Vec::new(),
        )),
        // pending-approval-v1 / pending-prompts-v1: one registry of held
        // `session/request_permission` calls, read as approvals or
        // question cards. See src/pending_registry.rs and
        // src/pending_prompts.rs.
        ("POST", ["v1", "agent-approvals", "read"]) => Ok((
            http_result(200, pending_registry::read_approval(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "approvals", "respond"]) => Ok((
            http_result(204, pending_registry::respond_approval(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "prompts", "respond"]) => Ok((
            http_result(204, pending_registry::respond_prompt(ctx, &body).await?),
            Vec::new(),
        )),
        // `phone-feedback-v1`: the phone's accept of a held approval
        // with its diagnostics attached. Served but deliberately not
        // announced: the phone diagnostics have no consumer on this host
        // (no feedback sender). See src/pending_registry.rs.
        ("POST", ["v1", "agent-approvals", "send-phone-feedback"]) => Ok((
            http_result(
                204,
                pending_registry::send_phone_feedback(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-prompts", "list"]) => Ok((
            http_result(200, pending_prompts::list(ctx, &body).await?),
            Vec::new(),
        )),
        // Chat colors (chat-colors-v1): per-chat (agent) colors the app
        // edits, stored under <userData>/settings/; both routes are POST
        // adminRoutes in the codec (GET accepted for the read), and a
        // write for an agent this host does not list is a 404.
        ("GET" | "POST", ["v1", "chat-colors"]) => {
            Ok((http_result(200, chat_colors::read(ctx).await?), Vec::new()))
        }
        ("POST", ["v1", "chat-colors", "set"]) => Ok((
            http_result(200, chat_colors::set(ctx, &body).await?),
            Vec::new(),
        )),
        // agent-access-v1: the per-agent access levels and the roles that
        // grant them. The snapshot reports the paired owner's `mine` for
        // every listed agent; `set` is revision-guarded (409 conflict when
        // stale), an agent missing from the projection is a 404 and a
        // malformed body a 400 (src/agent_access.rs).
        ("POST", ["v1", "agent-access"]) => Ok((
            http_result(200, agent_access::read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-access", "set"]) => Ok((
            http_result(200, agent_access::set(ctx, &body).await?),
            Vec::new(),
        )),
        // Conversation file search (conversation-file-search-v1): files of
        // the agent chat messages whose name contains the query, newest
        // first, from the real attachment projection.
        ("POST", ["v1", "conversation-files", "search"]) => Ok((
            http_result(200, file_search::search(ctx, &body).await?),
            Vec::new(),
        )),
        // User files (storage-user-files-v1): free/total disk plus the real
        // bytes held by the attachment drafts; the scan never leaves
        // `<userData>/attachment-drafts` (see `user_files.rs`).
        ("GET" | "POST", ["v1", "storage", "user-files"]) => Ok((
            http_result(200, user_files::user_files(ctx).await),
            Vec::new(),
        )),
        // conversation-unread-from-v1: the read state a chat would have with
        // its cursor at `fromMessageId` — unread count strictly after it,
        // first unread id and the through cursor, over the same projections
        // and predicate `agent-thread-reads-v1` uses. No request cursor
        // falls back to the stored read state; a vanished cursor answers the
        // honest zero state (src/unread_from.rs).
        ("POST", ["v1", "conversations", "unread-from"]) => Ok((
            http_result(200, unread_from::unread_from(ctx, &body).await?),
            Vec::new(),
        )),
        // chat-history-v1: the agent delete is real and runs over the thread
        // projections (src/chat_history.rs, reusing `threads::delete_thread`);
        // the channel routes 404 because this host keeps no channel store, and
        // a 200 would claim work that never happened.
        ("POST", ["v1", "agent-history", "delete"]) => Ok((
            http_result(200, chat_history::delete_agent_history(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "context", "clear"])
        | ("POST", ["v1", "channels", "context", "compact"])
        | ("POST", ["v1", "channels", "history", "delete"]) => {
            Err(chat_history::channel_history_unsupported(&body))
        }
        // Cache/compaction settings the app edits (prompt-cache-ttl-v1 +
        // prompt-cache-ttl-pi-v1 alias, context-compaction-sizes-v1,
        // claude-compact-window-v1, cache-expiry-compaction-v1): shared file
        // under <userData>/settings/; reads are POST like the Bun admin
        // routes, updates validate against the codecs (400 invalid_request).
        ("POST", ["v1", "admin", "host", "prompt-cache-ttl"]) => Ok((
            http_result(200, cache_settings::prompt_cache_ttl(ctx)),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "prompt-cache-ttl", "update"]) => Ok((
            http_result(200, cache_settings::update_prompt_cache_ttl(ctx, &body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "context-compaction-sizes"]) => Ok((
            http_result(200, cache_settings::context_compaction_sizes(ctx)),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "context-compaction-sizes", "update"]) => Ok((
            http_result(
                200,
                cache_settings::update_context_compaction_size(ctx, &body)?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "claude-compact-window"]) => Ok((
            http_result(200, cache_settings::claude_compact_window(ctx)),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "claude-compact-window", "update"]) => Ok((
            http_result(
                200,
                cache_settings::update_claude_compact_window(ctx, &body)?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "cache-expiry-compaction"]) => Ok((
            http_result(200, cache_settings::cache_expiry_compaction(ctx)),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "cache-expiry-compaction", "update"]) => Ok((
            http_result(
                200,
                cache_settings::update_cache_expiry_compaction(ctx, &body)?,
            ),
            Vec::new(),
        )),
        // Provider settings (provider-default-v1, provider-use-v1,
        // provider-environment-v1, provider-detection-v1,
        // provider-model-source-v1): host state in `settings.rs`
        // sections; the detection scans probe the configured
        // addresses/folders. See src/provider_settings.rs.
        ("POST", ["v1", "admin", "host", "default-provider"]) => Ok((
            http_result(200, provider_settings::default_provider(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "default-provider", "update"]) => Ok((
            http_result(
                200,
                provider_settings::update_default_provider(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "provider-use", "list"]) => Ok((
            http_result(200, provider_settings::provider_use_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "provider-use", "set"]) => Ok((
            http_result(200, provider_settings::provider_use_set(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "provider-environment"]) => Ok((
            http_result(
                200,
                provider_settings::provider_environment(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "provider-environment", "update"]) => Ok((
            http_result(
                200,
                provider_settings::update_provider_environment(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "provider-detection", "settings"]) => Ok((
            http_result(
                200,
                provider_settings::detection_settings(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "provider-detection", "settings", "update"]) => Ok((
            http_result(
                200,
                provider_settings::update_detection_settings(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "provider-detection", "scan-model-servers"]) => Ok((
            http_result(
                200,
                provider_settings::scan_model_servers(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "provider-detection", "scan-agents"]) => Ok((
            http_result(200, provider_settings::scan_agents(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "provider-detection", "discover-models"]) => Ok((
            http_result(200, provider_settings::discover_models(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "providers", "model-sources"]) => Ok((
            http_result(200, provider_settings::model_sources(ctx, &body).await?),
            Vec::new(),
        )),
        // Account usage (`isV1AccountUsage` in v1.ts): this host has no
        // subscription plan, so the limits list is legitimately empty.
        // The scoped per-agent route exists in the current contract
        // (`scopedUsageRoute`) with the same shape.
        ("GET", ["v1", "agents", "usage"]) | ("GET", ["v1", "agents", _, "usage"]) => Ok((
            http_result(200, crate::hostinfo::account_usage()),
            Vec::new(),
        )),
        // Machine metrics (machine-resources-v1): the app reads with POST;
        // GET is accepted like the other admin reads.
        ("GET" | "POST", ["v1", "admin", "host", "machine", "metrics"]) => {
            let disk_path = if ctx.user_data.exists() {
                ctx.user_data.clone()
            } else {
                ctx.workdir.clone()
            };
            Ok((
                http_result(200, crate::hostinfo::machine_metrics(&disk_path).await),
                Vec::new(),
            ))
        }
        // Machine alert thresholds (machine-resources-v1). The host stores the
        // settings the app edits; it does not run an alert engine yet, so no
        // `machine-alert` events are emitted.
        ("GET" | "POST", ["v1", "admin", "host", "machine", "alerts"]) => {
            Ok((http_result(200, crate::hostinfo::alerts()), Vec::new()))
        }
        ("POST", ["v1", "admin", "host", "machine", "alerts", "update"]) => {
            let snapshot = crate::hostinfo::update_alerts(&body)
                .map_err(|error| RpcError::new(&error.code, &error.message, error.status))?;
            Ok((http_result(200, snapshot), Vec::new()))
        }
        // Agent admin/host settings + agent defaults (agent-admin-v1,
        // agent-host-settings-v1, agent-defaults-v1): POST admin reads and
        // updates over one own settings file (`agent_settings.rs`).
        ("POST", ["v1", "admin", "agents", "settings"]) => Ok((
            http_result(200, agent_settings::agent_settings_read(ctx, &body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "settings", "update"]) => Ok((
            http_result(
                200,
                agent_settings::agent_settings_update(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "host-settings"]) => Ok((
            http_result(200, agent_settings::host_settings_read(ctx, &body)?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "host-settings", "update"]) => Ok((
            http_result(200, agent_settings::host_settings_update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "defaults"]) => Ok((
            http_result(200, agent_settings::agent_defaults_read(ctx)),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "defaults", "update"]) => Ok((
            http_result(
                200,
                agent_settings::agent_defaults_update(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "defaults", "choice"]) => Ok((
            http_result(
                200,
                agent_settings::agent_defaults_choice(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        // agent-new-chat-v1 / agent-builtin-memory-v1: per-agent app settings
        // on the same section file. The new-chat flag is the effective
        // own ?? host default; builtin memory is a host flag defaulting to
        // true. Unknown agents 404, a missing non-boolean 400s.
        ("POST", ["v1", "admin", "agents", "new-chat"]) => Ok((
            http_result(200, agent_settings::new_chat_read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "new-chat", "update"]) => Ok((
            http_result(200, agent_settings::new_chat_update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "builtin-memory"]) => Ok((
            http_result(200, agent_settings::memory_read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "builtin-memory", "update"]) => Ok((
            http_result(200, agent_settings::memory_update(ctx, &body).await?),
            Vec::new(),
        )),
        // Host timezone (host-timezone-v1): POST read in the app, GET
        // accepted as well; updates rewrite /etc/localtime only when the
        // host opted in with OPENBOT_HEADLESS_ALLOW_HOST_WRITES=1.
        ("GET" | "POST", ["v1", "admin", "host", "timezone"]) => Ok((
            http_result(200, crate::hostinfo::host_timezone()),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "timezone", "update"]) => {
            let snapshot = crate::hostinfo::update_host_timezone(&body)
                .map_err(|error| RpcError::new(&error.code, &error.message, error.status))?;
            Ok((http_result(200, snapshot), Vec::new()))
        }
        // Host admin settings B (host-turn-limits-v1 +
        // host-turn-limits-events-v1, host-agent-limit-v1,
        // host-signal-home-v1, host-update-early-access-v1): host state in
        // `settings.rs` sections; the turn-limits update emits
        // `host-turn-limits-changed`.
        ("POST", ["v1", "admin", "host", "turn-limits"]) => Ok((
            http_result(
                200,
                host_admin_settings::turn_limits_settings(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "turn-limits", "update"]) => Ok((
            http_result(
                200,
                host_admin_settings::update_turn_limits(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "agent-limit"]) => Ok((
            http_result(
                200,
                host_admin_settings::agent_limit_settings(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "agent-limit", "update"]) => Ok((
            http_result(
                200,
                host_admin_settings::update_agent_limit(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "signal-home"]) => Ok((
            http_result(
                200,
                host_admin_settings::signal_home_settings(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "signal-home", "update"]) => Ok((
            http_result(
                200,
                host_admin_settings::update_signal_home(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "update", "early-access"]) => Ok((
            http_result(
                200,
                host_admin_settings::early_access_read(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "update", "early-access", "set"]) => Ok((
            http_result(
                200,
                host_admin_settings::set_early_access(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        // Storage (storage-v1 + storage-disk-v1): usage/clear/delete-file
        // live in `storage.rs`; only host-created staging/drafts/logs are
        // ever removed there, never the database.
        ("POST", ["v1", "storage", "usage"]) => {
            let usage = crate::storage::usage(ctx, &body)
                .await
                .map_err(|e| RpcError::new(e.code.as_str(), &e.message, e.status))?;
            Ok((http_result(200, usage), Vec::new()))
        }
        ("POST", ["v1", "storage", "delete-file"]) => {
            crate::storage::delete_file(ctx, &body)
                .map_err(|e| RpcError::new(e.code.as_str(), &e.message, e.status))?;
            Ok((http_result(200, json!({})), Vec::new()))
        }
        ("POST", ["v1", "storage", "clear"]) => {
            crate::storage::clear(ctx, &body)
                .map_err(|e| RpcError::new(e.code.as_str(), &e.message, e.status))?;
            Ok((http_result(200, json!({})), Vec::new()))
        }
        ("GET" | "POST", ["v1", "storage", "channel-files"]) => {
            let files = crate::storage_quotas::channel_files_route(ctx, &body)
                .map_err(|e| RpcError::new(e.code.as_str(), &e.message, e.status))?;
            Ok((http_result(200, files), Vec::new()))
        }
        ("GET" | "POST", ["v1", "storage", "disk"]) => Ok((
            http_result(200, crate::storage::disk(ctx).await),
            Vec::new(),
        )),
        // Message queue (queue-edit-v1 + agent-thread-queue-v1): the
        // per-agent queue filled by busy `messages` posts. Mutations answer
        // the shapes the app decodes (ignoreResponse for cancel/steer/
        // update/reorder, the snapshot for queue/edit) and announce the new
        // snapshot on the events channel as `queue-changed`.
        ("GET", ["v1", "agents", agent_id, "queue"]) => {
            let snapshot = queue_snapshot(agent_id).await;
            Ok((http_result(200, snapshot), Vec::new()))
        }
        ("POST", ["v1", "agents", agent_id, "queue", "cancel"]) => {
            let delivery_id = queue_delivery_id(&body)?;
            if !crate::queue::cancel(agent_id, &delivery_id).await {
                return Err(RpcError::new("not_found", "queued message not found", 404));
            }
            // Cancelling the head can unblock the line; the worker may have
            // exited while that entry was held.
            ensure_queue_worker(ctx, agent_id).await;
            let frames = queue_changed_frames(ctx, agent_id).await;
            Ok((http_result(200, json!({})), frames))
        }
        ("POST", ["v1", "agents", agent_id, "queue", "steer"]) => {
            let delivery_id = queue_delivery_id(&body)?;
            let _expected_turn = body
                .get("expectedTurnId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("expectedTurnId is required"))?;
            // The running turn id is generated inside `send_chat`, so the
            // expected turn cannot be matched here; steer accepts the
            // delivery and moves it to the front of the queued line.
            if !crate::queue::steer(agent_id, &delivery_id).await {
                return Err(RpcError::new("not_found", "queued message not found", 404));
            }
            ensure_queue_worker(ctx, agent_id).await;
            let frames = queue_changed_frames(ctx, agent_id).await;
            Ok((http_result(200, json!({})), frames))
        }
        ("POST", ["v1", "agents", agent_id, "queue", "update"]) => {
            let delivery_id = queue_delivery_id(&body)?;
            let text = queue_required_text(&body)?;
            let keep = queue_id_list(&body, "keepAttachmentIds", 10)?;
            let drafts = queue_id_list(&body, "attachmentDraftIds", 10)?;
            let (summaries, draft_ids) = resolve_draft_summaries(ctx, &drafts)?;
            if !crate::queue::update(
                agent_id,
                &delivery_id,
                Some(&text),
                Some(&keep),
                summaries,
                draft_ids,
            )
            .await
            {
                return Err(RpcError::new("not_found", "queued message not found", 404));
            }
            let frames = queue_changed_frames(ctx, agent_id).await;
            Ok((http_result(200, json!({})), frames))
        }
        ("POST", ["v1", "agents", agent_id, "queue", "edit"]) => {
            let delivery_id = queue_delivery_id(&body)?;
            let edit_id = body
                .get("editId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("editId is required"))?;
            let action = body.get("action").and_then(Value::as_str).unwrap_or("");
            let applied = match action {
                "begin" => crate::queue::edit_begin(agent_id, &delivery_id, edit_id).await,
                "cancel" => crate::queue::edit_cancel(agent_id, &delivery_id, edit_id).await,
                "retain-attachments" => {
                    let drafts = queue_id_list(&body, "attachmentDraftIds", 10)?;
                    let (summaries, draft_ids) = resolve_draft_summaries(ctx, &drafts)?;
                    crate::queue::edit_retain(agent_id, &delivery_id, edit_id, summaries, draft_ids)
                        .await
                }
                "save" => {
                    let text = queue_required_text(&body)?;
                    let keep = queue_id_list(&body, "keepAttachmentIds", 10)?;
                    let drafts = queue_id_list(&body, "attachmentDraftIds", 10)?;
                    let (summaries, draft_ids) = resolve_draft_summaries(ctx, &drafts)?;
                    crate::queue::edit_save(
                        agent_id,
                        &delivery_id,
                        edit_id,
                        &text,
                        &keep,
                        summaries,
                        draft_ids,
                    )
                    .await
                }
                _ => return Err(invalid_request("action is invalid")),
            };
            if !applied {
                return Err(RpcError::new("not_found", "queued message not found", 404));
            }
            // Saving/cancelling an edit can unblock a held head entry.
            ensure_queue_worker(ctx, agent_id).await;
            let snapshot = queue_snapshot(agent_id).await;
            let frames = queue_changed_frames(ctx, agent_id).await;
            Ok((http_result(200, snapshot), frames))
        }
        ("POST", ["v1", "agents", agent_id, "queue", "reorder"]) => {
            let delivery_ids = queue_id_list(&body, "deliveryIds", 100)?;
            crate::queue::reorder(agent_id, &delivery_ids).await;
            ensure_queue_worker(ctx, agent_id).await;
            let frames = queue_changed_frames(ctx, agent_id).await;
            Ok((http_result(200, json!({})), frames))
        }
        // Provider restart hold (queue-hold-v1): the app announces a
        // provider CLI restart and the queue snapshot carries the hold
        // until the app cancels it. This host has no provider-swap
        // lifecycle of its own, so the hold lives until
        // `cancel-restart`; there is no automatic expiry.
        ("POST", ["v1", "agents", agent_id, "providers", "restart"]) => {
            let provider = body
                .get("provider")
                .and_then(Value::as_str)
                .filter(|provider| queue_hold::is_provider_id(provider))
                .ok_or_else(|| invalid_request("provider is required"))?;
            queue_hold::set_restart(agent_id, provider);
            let snapshot = queue_snapshot(agent_id).await;
            let frames = queue_changed_frames(ctx, agent_id).await;
            Ok((http_result(200, snapshot), frames))
        }
        ("POST", ["v1", "agents", agent_id, "providers", "cancel-restart"]) => {
            queue_hold::clear(agent_id);
            let snapshot = queue_snapshot(agent_id).await;
            let frames = queue_changed_frames(ctx, agent_id).await;
            Ok((http_result(200, snapshot), frames))
        }
        // Thread queue projection (`agent-thread-queue-v1`): this host has
        // one conversation thread per agent, so the agent's queue is the
        // single thread entry (taskId = its thread id when known).
        ("POST", ["v1", "agent-thread-queue", "list"]) => {
            let list_agent = body
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("agentId is required"))?;
            let snapshot = queue_snapshot(list_agent).await;
            let deliveries = snapshot
                .get("deliveries")
                .cloned()
                .unwrap_or_else(|| json!([]));
            let task_id = agent_thread_id(ctx, list_agent)
                .await
                .unwrap_or_else(|| list_agent.to_string());
            Ok((
                http_result(
                    200,
                    json!({
                        "agentId": list_agent,
                        "threads": [{"taskId": task_id, "deliveries": deliveries}],
                    }),
                ),
                Vec::new(),
            ))
        }
        ("POST", ["v1", "agent-thread-queue", "reorder"]) => {
            let list_agent = body
                .get("agentId")
                .and_then(Value::as_str)
                .filter(|id| is_identifier(id))
                .ok_or_else(|| invalid_request("agentId is required"))?;
            let delivery_ids = queue_id_list(&body, "deliveryIds", 100)?;
            crate::queue::reorder(list_agent, &delivery_ids).await;
            let frames = queue_changed_frames(ctx, list_agent).await;
            Ok((http_result(200, json!({})), frames))
        }
        // Push notifications (`push-notifications/*`): the app probes these
        // every sync burst (android-registration 124x in the 2026-12-08
        // measurement). All answer the codec's empty shape because this
        // host has no push sender or registration store; none is an
        // announced capability. See src/push_notifications.rs.
        ("POST", ["v1", "push-notifications", "android-registration"]) => Ok((
            http_result(200, push_notifications::register(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "push-notifications", "android-registration", "remove"]) => Ok((
            http_result(200, push_notifications::remove(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "push-notifications", "registration"]) => Ok((
            http_result(200, push_notifications::register(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "push-notifications", "registration", "remove"]) => Ok((
            http_result(200, push_notifications::remove(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "push-notifications", "threads"]) => Ok((
            http_result(200, push_notifications::threads(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "push-notifications", "voice-call"]) => Ok((
            http_result(200, push_notifications::voice_call(ctx, &body).await?),
            Vec::new(),
        )),
        // Live-activity registrations (`live-activity-push-v1`,
        // `live-activity-push-android-v1`): same honest empty shape as
        // push registrations — no sender, no store. Not announced.
        // See src/push_notifications.rs.
        ("POST", ["v1", "live-activity", "android-registration"]) => Ok((
            http_result(200, push_notifications::register(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "live-activity", "android-registration", "remove"]) => Ok((
            http_result(200, push_notifications::remove(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "live-activity", "registration"]) => Ok((
            http_result(200, push_notifications::register(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "live-activity", "registration", "remove"]) => Ok((
            http_result(200, push_notifications::remove(ctx, &body).await?),
            Vec::new(),
        )),
        // Live voice (`live-voice-v1`, `live-voice-account-v1`) and voice
        // transcription (`voice-transcription-v1`): no voice engine and no
        // audio path, so start/stop/transcribe are honest 400s; the live
        // voice account is always null (no provider accounts). None is an
        // announced capability. See src/live_voice.rs.
        ("POST", ["v1", "live-voice", "start"]) => Ok((
            http_result(200, live_voice::start(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "live-voice", "stop"]) => Ok((
            http_result(200, live_voice::stop(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "accounts", "live-voice"]) => Ok((
            http_result(200, live_voice::account_settings(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "accounts", "live-voice", "update"]) => Ok((
            http_result(200, live_voice::account_update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "voice", "transcribe"]) => Ok((
            http_result(200, live_voice::transcribe(ctx, &body).await?),
            Vec::new(),
        )),
        // Channel folders (`channel-folders-v1`): read/add/remove/browse;
        // announced. See src/channel_folders.rs.
        ("POST", ["v1", "admin", "channels", "folders"]) => Ok((
            http_result(200, channel_folders::read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "channels", "folders", "add"]) => Ok((
            http_result(200, channel_folders::add(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "channels", "folders", "remove"]) => Ok((
            http_result(200, channel_folders::remove(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "channels", "folders", "browse"]) => Ok((
            http_result(200, channel_folders::browse(ctx, &body).await?),
            Vec::new(),
        )),
        // Channel extras: the attention queue (`attention-queue-v1`,
        // announced — real items from the held permission registry),
        // notification rules (`notification-rules-v1`, served but not
        // announced — no push sender), agent voices
        // (`agent-voices-v1`, announced) and channel compact
        // availability (served, always false, not announced).
        // See src/channel_extras.rs.
        ("POST", ["v1", "attention-queue", "list"]) => Ok((
            http_result(200, channel_extras::attention_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "notification-rules"]) => Ok((
            http_result(
                200,
                channel_extras::notification_rules_read(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "notification-rules", "defaults"]) => Ok((
            http_result(
                200,
                channel_extras::notification_rules_defaults(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "notification-rules", "exception"]) => Ok((
            http_result(
                200,
                channel_extras::notification_rules_exception(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "notification-rules", "exception", "remove"]) => Ok((
            http_result(
                200,
                channel_extras::notification_rules_remove_exception(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-voices"]) => Ok((
            http_result(200, channel_extras::agent_voices_read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "agent-voices", "set"]) => Ok((
            http_result(200, channel_extras::agent_voices_set(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "channels", "context", "compact-availability"]) => Ok((
            http_result(200, channel_extras::compact_availability(ctx, &body).await?),
            Vec::new(),
        )),

        // Workflows (`workflows-v1`, 66 probes on list): the graph store
        // lives in the `workflows` settings section — list/get/create/
        // rename/delete/save-graph/versions/version-graph/restore-version
        // are real, runs is the empty page, run is a 404 and the run
        // lifecycle is an honest 400 (no engine). `workflows-v1` is not
        // an announced capability (execution does not work); the
        // step-settings/portable/pause routes below are announced, the
        // media/github ones are not. See src/workflows.rs.
        ("POST", ["v1", "workflows", "list"]) => Ok((
            http_result(200, workflows::list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "get"]) => Ok((
            http_result(200, workflows::get(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "create"]) => Ok((
            http_result(200, workflows::create(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "rename"]) => Ok((
            http_result(200, workflows::rename(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "delete"]) => Ok((
            http_result(200, workflows::delete(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "save-graph"]) => Ok((
            http_result(200, workflows::save_graph(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "versions"]) => Ok((
            http_result(200, workflows::versions(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "version-graph"]) => Ok((
            http_result(200, workflows::version_graph(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "restore-version"]) => Ok((
            http_result(200, workflows::restore_version(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "runs"]) => Ok((
            http_result(200, workflows::runs(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "run"]) => Ok((
            http_result(200, workflows::run(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "start-run"]) => Ok((
            http_result(200, workflows::start_run(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "run-step"]) => Ok((
            http_result(200, workflows::run_step(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "stop-step"]) => Ok((
            http_result(200, workflows::stop_step(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "stop-run"]) => Ok((
            http_result(200, workflows::stop_run(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "retry-step"]) => Ok((
            http_result(200, workflows::retry_step(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "decide"]) => Ok((
            http_result(200, workflows::decide(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "rotate-webhook-secret"]) => Ok((
            http_result(200, workflows::rotate_webhook_secret(ctx, &body).await?),
            Vec::new(),
        )),
        // Workflow step settings (`workflows-step-settings-v1`): the
        // step's stored node fields (or null). Announced.
        ("POST", ["v1", "workflows", "step-settings"]) => Ok((
            http_result(200, workflows::step_settings(ctx, &body).await?),
            Vec::new(),
        )),
        // Workflow portable export (`workflows-portable-v1`): the stored
        // workflow serialized as text. Announced.
        ("POST", ["v1", "workflows", "export"]) => Ok((
            http_result(200, workflows::export(ctx, &body).await?),
            Vec::new(),
        )),
        // Workflow pause (`workflows-pause-v1`): flips the stored paused
        // flag. Announced.
        ("POST", ["v1", "workflows", "pause"]) => Ok((
            http_result(200, workflows::pause(ctx, &body).await?),
            Vec::new(),
        )),
        // Workflow media (`workflows-media-v1`): honest 400, no media
        // generation on this host. Not announced.
        ("POST", ["v1", "workflows", "media", "keep-picture"]) => Ok((
            http_result(200, workflows::keep_picture(ctx, &body).await?),
            Vec::new(),
        )),
        // Workflow GitHub (`workflows-github-v1`): honest 400s, no GitHub
        // integration and no runs on this host. Not announced.
        ("POST", ["v1", "workflows", "github", "catalog"]) => Ok((
            http_result(200, workflows::github_catalog(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "github", "options"]) => Ok((
            http_result(200, workflows::github_options(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "github", "history"]) => Ok((
            http_result(200, workflows::github_history(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflows", "github", "run-last-event"]) => Ok((
            http_result(200, workflows::github_run_last_event(ctx, &body).await?),
            Vec::new(),
        )),
        // Admin list routes: the app probes these every sync burst
        // (local-servers 63x, usage-credits and provider accounts 7x
        // each, messaging overview 2-3x, password managers 1x in the
        // 2026-12-08 measurement). Each answers the codec's empty shape
        // because this host has no source for it — and provider accounts
        // must never travel to the app. None is an announced capability
        // except `usage-credits-v1` (the empty `{"accounts": []}` decodes).
        // See src/admin_lists.rs. (`POST /v1/admin/skills/list` used to
        // live here too; it is now served by src/skills.rs.)
        // Local servers (`local-servers-v1`, 63 probes): the list answers
        // the stored snapshot from the registry, and create/delete write
        // it. Announced — all three routes work (the registry only
        // records names; see src/host_files.rs).
        ("POST", ["v1", "admin", "host", "local-servers"]) => Ok((
            http_result(200, host_files::local_servers(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "local-servers", "create"]) => Ok((
            http_result(200, host_files::local_servers_create(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "local-servers", "delete"]) => Ok((
            http_result(200, host_files::local_servers_delete(ctx, &body).await?),
            Vec::new(),
        )),
        // Browser profiles (`browser-profiles-v1`,
        // `browser-profiles-events-v1`): real store over the
        // `browser_profiles` table. Announced — every route works.
        // See src/browser_profiles.rs.
        ("POST", ["v1", "admin", "browser-profiles"]) => Ok((
            http_result(200, browser_profiles::list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-profiles", "create"]) => Ok((
            http_result(200, browser_profiles::create(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-profiles", "update"]) => Ok((
            http_result(200, browser_profiles::update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-profiles", "clear"]) => Ok((
            http_result(200, browser_profiles::clear(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-profiles", "delete"]) => Ok((
            http_result(200, browser_profiles::delete(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "browser-profile"]) => Ok((
            http_result(200, browser_profiles::agent(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "agents", "browser-profile", "update"]) => Ok((
            http_result(200, browser_profiles::update_agent(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "browser", "tab-profiles"]) => Ok((
            http_result(200, browser_profiles::tabs(ctx, &body).await?),
            Vec::new(),
        )),
        // Browser proxies (`browser-proxies-v1`): real store over the
        // `browser_proxies` tables, passwords in the 0600 settings
        // section. Not announced — the `computer` route refuses (no
        // member model). See src/browser_proxies.rs.
        ("POST", ["v1", "admin", "browser-proxies"]) => Ok((
            http_result(200, browser_proxies::list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-proxies", "save"]) => Ok((
            http_result(200, browser_proxies::save(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-proxies", "delete"]) => Ok((
            http_result(200, browser_proxies::delete(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-profiles", "proxy"]) => Ok((
            http_result(200, browser_proxies::set_profile_proxy(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "browser-proxies", "computer"]) => Ok((
            http_result(200, browser_proxies::computer(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "skills", "list"]) => Ok((
            http_result(200, skills::list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "skills", "install"]) => Ok((
            http_result(200, skills::install(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "skills", "uninstall"]) => Ok((
            http_result(200, skills::uninstall(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "skills", "set-enabled"]) => Ok((
            http_result(200, skills::set_enabled(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "skills", "library", "list"]) => Ok((
            http_result(200, skills::library_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "skills", "library", "delete"]) => Ok((
            http_result(200, skills::library_delete(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "skill-learning"]) => Ok((
            http_result(200, skills::learning_settings(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "skill-learning", "update"]) => Ok((
            http_result(200, skills::learning_update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "skill-suggestions", "save"]) => Ok((
            http_result(200, skills::learning_save(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "skills", "github", "read"]) => Ok((
            http_result(200, skills::github_read(ctx, &body).await?),
            Vec::new(),
        )),
        // Library folders (`POST /v1/library-folders`, `/actions`): the
        // snapshot lives in the `library-folders` settings section; one
        // action mutates it. See src/library_folders.rs.
        ("POST", ["v1", "library-folders"]) => Ok((
            http_result(200, library_folders::read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "library-folders", "actions"]) => Ok((
            http_result(200, library_folders::actions(ctx, &body).await?),
            Vec::new(),
        )),
        // Workflow folders (`POST /v1/workflow-folders`, `/actions`):
        // the snapshot lives in the `workflow-folders` settings section;
        // one action mutates it. Announced (`workflow-folders-v1`).
        // See src/workflow_folders.rs.
        ("POST", ["v1", "workflow-folders"]) => Ok((
            http_result(200, workflow_folders::read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "workflow-folders", "actions"]) => Ok((
            http_result(200, workflow_folders::actions(ctx, &body).await?),
            Vec::new(),
        )),
        // MCP access (`POST /v1/mcp-access`, `/set`): who may use each
        // MCP server, stored in the `mcp-access` settings section. See
        // src/mcp_access.rs.
        ("POST", ["v1", "mcp-access"]) => Ok((
            http_result(200, mcp_access::read(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "mcp-access", "set"]) => Ok((
            http_result(200, mcp_access::set(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "usage-credits", "list"]) => Ok((
            http_result(200, admin_lists::usage_credits(ctx, &body).await?),
            Vec::new(),
        )),
        // CRM (`crm-v1`): overview/customers/payments/activity are honest
        // empty shapes (no CRM service on this host); apply/source-connect/
        // disconnect/sync are honest 400s; settings/set-settings are real
        // (the `crm` section, `{enabled}`). Not announced — the reads
        // would show an empty CRM the user cannot act on. See
        // src/crm_email.rs.
        ("POST", ["v1", "crm", "overview"]) => Ok((
            http_result(200, crm_email::crm_overview(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "customers"]) => Ok((
            http_result(200, crm_email::crm_customers(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "payments"]) => Ok((
            http_result(200, crm_email::crm_payments(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "activity"]) => Ok((
            http_result(200, crm_email::crm_activity(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "apply"]) => Ok((
            http_result(200, crm_email::crm_apply(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "source-connect"]) => Ok((
            http_result(200, crm_email::crm_source_connect(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "source-disconnect"]) => Ok((
            http_result(200, crm_email::crm_source_disconnect(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "sync"]) => Ok((
            http_result(200, crm_email::crm_source_sync(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "settings"]) => Ok((
            http_result(200, crm_email::crm_settings(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "crm", "set-settings"]) => Ok((
            http_result(200, crm_email::crm_set_settings(ctx, &body).await?),
            Vec::new(),
        )),
        // Email (`email-v1`, `email-drafts-v1`, `email-templates-v1`):
        // settings are real (the `email` section, `{enabled}`);
        // overview/list are honest empty shapes; detect/add/update/
        // remove/thread/apply/send/enhance are honest 400s (no email
        // service on this host). Drafts and templates are real stores in
        // the `email-drafts` and `email-templates` sections. Only the
        // drafts/templates capabilities are announced. See src/crm_email.rs.
        ("POST", ["v1", "email", "settings"]) => Ok((
            http_result(200, crm_email::email_settings(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "set-settings"]) => Ok((
            http_result(200, crm_email::email_set_settings(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "overview"]) => Ok((
            http_result(200, crm_email::email_overview(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "list"]) => Ok((
            http_result(200, crm_email::email_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "detect"]) => Ok((
            http_result(200, crm_email::email_detect(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "add"]) => Ok((
            http_result(200, crm_email::email_add_account(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "update"]) => Ok((
            http_result(200, crm_email::email_update_account(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "remove"]) => Ok((
            http_result(200, crm_email::email_remove_account(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "thread"]) => Ok((
            http_result(200, crm_email::email_thread(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "apply"]) => Ok((
            http_result(200, crm_email::email_apply(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "send"]) => Ok((
            http_result(200, crm_email::email_send(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "enhance"]) => Ok((
            http_result(200, crm_email::email_enhance(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "save-draft"]) => Ok((
            http_result(200, crm_email::email_save_draft(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "delete-draft"]) => Ok((
            http_result(200, crm_email::email_delete_draft(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "templates"]) => Ok((
            http_result(200, crm_email::email_templates(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "save-template"]) => Ok((
            http_result(200, crm_email::email_save_template(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "remove-template"]) => Ok((
            http_result(200, crm_email::email_remove_template(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "save-signature"]) => Ok((
            http_result(200, crm_email::email_save_signature(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "email", "remove-signature"]) => Ok((
            http_result(200, crm_email::email_remove_signature(ctx, &body).await?),
            Vec::new(),
        )),
        // Media approval credits (`media-approval-credits-v1`):
        // settings/update over the `media-approval-credits` section.
        // Announced. See src/media_approval_credits.rs.
        ("POST", ["v1", "admin", "host", "media-approval-credits"]) => Ok((
            http_result(200, media_approval_credits::settings(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "host", "media-approval-credits", "update"]) => Ok((
            http_result(200, media_approval_credits::update(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "accounts", "list"]) => Ok((
            http_result(200, admin_lists::provider_accounts(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "accounts", "usage"]) => Ok((
            http_result(200, admin_lists::provider_usage(ctx, &body).await?),
            Vec::new(),
        )),
        // Provider accounts (rest of the family): the reads answer the
        // codec's empty shape — this host has no accounts — and the flows
        // that need an account are an honest 400. None is an announced
        // capability. See src/provider_accounts.rs.
        ("POST", ["v1", "admin", "providers", "accounts", "models"]) => Ok((
            http_result(200, provider_accounts::models(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "accounts", "pool"]) => Ok((
            http_result(200, provider_accounts::pool_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "accounts", "pool", "strategy"]) => Ok((
            http_result(
                200,
                provider_accounts::pool_strategy_list(ctx, &body).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "usage-reset", "list"]) => Ok((
            http_result(200, provider_accounts::usage_reset_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "accounts", "sign-in", "start"])
        | ("POST", ["v1", "admin", "providers", "accounts", "sign-in", "status"])
        | ("POST", ["v1", "admin", "providers", "accounts", "sign-in", "cancel"])
        | ("POST", ["v1", "admin", "providers", "accounts", "rename"])
        | ("POST", ["v1", "admin", "providers", "accounts", "remove"])
        | ("POST", ["v1", "admin", "providers", "accounts", "agent"])
        | ("POST", ["v1", "admin", "providers", "accounts", "code", "start"])
        | ("POST", ["v1", "admin", "providers", "accounts", "code", "submit"])
        | ("POST", ["v1", "admin", "providers", "accounts", "code", "status"])
        | ("POST", ["v1", "admin", "providers", "accounts", "code", "cancel"])
        | ("POST", ["v1", "admin", "providers", "accounts", "key", "connect"])
        | ("POST", ["v1", "admin", "providers", "accounts", "pool", "update"])
        | ("POST", ["v1", "admin", "providers", "accounts", "pool", "strategy", "update"])
        | ("POST", ["v1", "admin", "sign-in-relay", "provider-account", "start"])
        | ("POST", ["v1", "admin", "sign-in-relay", "provider-account", "v2", "start"])
        | ("POST", ["v1", "admin", "providers", "usage-reset", "consume"]) => {
            Err(provider_accounts::unavailable())
        }
        // Custom providers: real CRUD over the opencode config; a
        // save/delete/update restarts the agent session. The three
        // harness/edit capabilities are announced; the plain v1 routes
        // share the store. See src/custom_providers.rs.
        ("POST", ["v1", "admin", "providers", "custom-harness-choice", "list"]) => Ok((
            http_result(
                200,
                custom_providers::list(ctx, &body, custom_providers::Variant::HarnessChoice)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-harness-choice", "save"]) => Ok((
            http_result(
                200,
                custom_providers::save(ctx, &body, custom_providers::Variant::HarnessChoice)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-harness-choice", "delete"]) => Ok((
            http_result(
                200,
                custom_providers::delete(ctx, &body, custom_providers::Variant::HarnessChoice)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-harness-choice", "update"]) => Ok((
            http_result(
                200,
                custom_providers::update(ctx, &body, custom_providers::Variant::HarnessChoice)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-edit", "list"]) => Ok((
            http_result(
                200,
                custom_providers::list(ctx, &body, custom_providers::Variant::Edit).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-edit", "save"]) => Ok((
            http_result(
                200,
                custom_providers::save(ctx, &body, custom_providers::Variant::Edit).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-edit", "delete"]) => Ok((
            http_result(
                200,
                custom_providers::delete(ctx, &body, custom_providers::Variant::Edit).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-edit", "update"]) => Ok((
            http_result(
                200,
                custom_providers::update(ctx, &body, custom_providers::Variant::Edit).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-harness", "list"]) => Ok((
            http_result(
                200,
                custom_providers::list(ctx, &body, custom_providers::Variant::Harness).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-harness", "save"]) => Ok((
            http_result(
                200,
                custom_providers::save(ctx, &body, custom_providers::Variant::Harness).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom-harness", "delete"]) => Ok((
            http_result(
                200,
                custom_providers::delete(ctx, &body, custom_providers::Variant::Harness).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom", "list"]) => Ok((
            http_result(
                200,
                custom_providers::list(ctx, &body, custom_providers::Variant::Plain).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom", "save"]) => Ok((
            http_result(
                200,
                custom_providers::save(ctx, &body, custom_providers::Variant::Plain).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "custom", "delete"]) => Ok((
            http_result(
                200,
                custom_providers::delete(ctx, &body, custom_providers::Variant::Plain).await?,
            ),
            Vec::new(),
        )),
        // Provider admin (`providers-v1/v2/v4/v5/v8` minus code-login):
        // API-key state/set/clear and runtime snapshots; downloads and
        // code-login are honest 400s. None of `providers-v1..v8` is
        // announced — they all carry code-login. See
        // src/provider_admin.rs.
        ("POST", ["v1", "admin", "providers", "api-key", "state"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_state(ctx, &body, provider_admin::ApiKeyVersion::V1)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "api-key", "set"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_set(ctx, &body, provider_admin::ApiKeyVersion::V1).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "api-key", "clear"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_clear(ctx, &body, provider_admin::ApiKeyVersion::V1)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v5", "api-key", "state"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_state(ctx, &body, provider_admin::ApiKeyVersion::V5)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v5", "api-key", "set"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_set(ctx, &body, provider_admin::ApiKeyVersion::V5).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v5", "api-key", "clear"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_clear(ctx, &body, provider_admin::ApiKeyVersion::V5)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v8", "api-key", "state"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_state(ctx, &body, provider_admin::ApiKeyVersion::V8)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v8", "api-key", "set"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_set(ctx, &body, provider_admin::ApiKeyVersion::V8).await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v8", "api-key", "clear"]) => Ok((
            http_result(
                200,
                provider_admin::api_key_clear(ctx, &body, provider_admin::ApiKeyVersion::V8)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "runtimes", "status"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_status(ctx, &body, provider_admin::RuntimesVersion::V1)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "runtimes", "cancel"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_cancel(ctx, &body, provider_admin::RuntimesVersion::V1)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "runtimes", "check-updates"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_check(ctx, &body, provider_admin::RuntimesVersion::V1)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v2", "runtimes", "status"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_status(ctx, &body, provider_admin::RuntimesVersion::V2)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v2", "runtimes", "cancel"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_cancel(ctx, &body, provider_admin::RuntimesVersion::V2)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v2", "runtimes", "check-updates"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_check(ctx, &body, provider_admin::RuntimesVersion::V2)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v4", "runtimes", "status"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_status(ctx, &body, provider_admin::RuntimesVersion::V4)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v4", "runtimes", "cancel"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_cancel(ctx, &body, provider_admin::RuntimesVersion::V4)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v4", "runtimes", "check-updates"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_check(ctx, &body, provider_admin::RuntimesVersion::V4)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v5", "runtimes", "status"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_status(ctx, &body, provider_admin::RuntimesVersion::V5)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v5", "runtimes", "cancel"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_cancel(ctx, &body, provider_admin::RuntimesVersion::V5)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v5", "runtimes", "check-updates"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_check(ctx, &body, provider_admin::RuntimesVersion::V5)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v8", "runtimes", "status"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_status(ctx, &body, provider_admin::RuntimesVersion::V8)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v8", "runtimes", "cancel"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_cancel(ctx, &body, provider_admin::RuntimesVersion::V8)
                    .await?,
            ),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "providers", "v8", "runtimes", "check-updates"]) => Ok((
            http_result(
                200,
                provider_admin::runtimes_check(ctx, &body, provider_admin::RuntimesVersion::V8)
                    .await?,
            ),
            Vec::new(),
        )),
        // Runtime downloads: this host never downloads a provider
        // runtime, so every version answers the same honest 400.
        ("POST", ["v1", "admin", "providers", "runtimes", "download"])
        | ("POST", ["v1", "admin", "providers", "v2", "runtimes", "download"])
        | ("POST", ["v1", "admin", "providers", "v4", "runtimes", "download"])
        | ("POST", ["v1", "admin", "providers", "v5", "runtimes", "download"])
        | ("POST", ["v1", "admin", "providers", "v8", "runtimes", "download"]) => {
            Err(provider_admin::download_unavailable())
        }
        // Code-login: a browser sign-in flow does not work headless, so
        // every version and step answers the same honest 400.
        ("POST", ["v1", "admin", "providers", "code-login", "start"])
        | ("POST", ["v1", "admin", "providers", "code-login", "cancel"])
        | ("POST", ["v1", "admin", "providers", "v3", "code-login", "start"])
        | ("POST", ["v1", "admin", "providers", "v3", "code-login", "submit"])
        | ("POST", ["v1", "admin", "providers", "v3", "code-login", "cancel"])
        | ("POST", ["v1", "admin", "providers", "v4", "code-login", "start"])
        | ("POST", ["v1", "admin", "providers", "v4", "code-login", "submit"])
        | ("POST", ["v1", "admin", "providers", "v4", "code-login", "cancel"])
        | ("POST", ["v1", "admin", "providers", "v5", "code-login", "start"])
        | ("POST", ["v1", "admin", "providers", "v5", "code-login", "submit"])
        | ("POST", ["v1", "admin", "providers", "v5", "code-login", "cancel"])
        | ("POST", ["v1", "admin", "providers", "v8", "code-login", "start"])
        | ("POST", ["v1", "admin", "providers", "v8", "code-login", "submit"])
        | ("POST", ["v1", "admin", "providers", "v8", "code-login", "cancel"]) => {
            Err(provider_admin::code_login_unavailable())
        }
        ("POST", ["v1", "admin", "connectors", "messaging", "overview"]) => Ok((
            http_result(200, admin_lists::messaging_overview(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "password-managers", "list"]) => Ok((
            http_result(200, admin_lists::password_managers(ctx, &body).await?),
            Vec::new(),
        )),
        // Password-manager flows (`password-managers-v1` connect/cancel/
        // disconnect): no password-manager integration on this host, so
        // every flow is an honest 400. Deliberately not announced.
        // See src/secrets.rs.
        ("POST", ["v1", "admin", "password-managers", "connect"])
        | ("POST", ["v1", "admin", "password-managers", "cancel"])
        | ("POST", ["v1", "admin", "password-managers", "disconnect"]) => {
            Err(secrets::password_managers_unavailable())
        }
        // Vault (`vault-v1`..`vault-v4`, `vault-import-v1`): the list
        // answers the honest unavailable state and every mutation an
        // honest 400 — no encrypted vault store on this host.
        // Deliberately not announced. See src/vault.rs.
        ("POST", ["v1", "admin", "vault", "list"])
        | ("POST", ["v1", "admin", "vault", "v2", "list"])
        | ("POST", ["v1", "admin", "vault", "v3", "list"])
        | ("POST", ["v1", "admin", "vault", "v4", "list"]) => {
            Ok((http_result(200, vault::list()), Vec::new()))
        }
        ("POST", ["v1", "admin", "vault", "save"])
        | ("POST", ["v1", "admin", "vault", "delete"])
        | ("POST", ["v1", "admin", "vault", "reveal"])
        | ("POST", ["v1", "admin", "vault", "reset"])
        | ("POST", ["v1", "admin", "vault", "v2", "save"])
        | ("POST", ["v1", "admin", "vault", "v2", "delete"])
        | ("POST", ["v1", "admin", "vault", "v2", "reveal"])
        | ("POST", ["v1", "admin", "vault", "v2", "reset"])
        | ("POST", ["v1", "admin", "vault", "v3", "save"])
        | ("POST", ["v1", "admin", "vault", "v3", "delete"])
        | ("POST", ["v1", "admin", "vault", "v3", "reveal"])
        | ("POST", ["v1", "admin", "vault", "v3", "reset"])
        | ("POST", ["v1", "admin", "vault", "v3", "codes"])
        | ("POST", ["v1", "admin", "vault", "v4", "save"])
        | ("POST", ["v1", "admin", "vault", "v4", "delete"])
        | ("POST", ["v1", "admin", "vault", "v4", "reveal"])
        | ("POST", ["v1", "admin", "vault", "v4", "reset"])
        | ("POST", ["v1", "admin", "vault", "v4", "codes"])
        | ("POST", ["v1", "admin", "vault", "import"]) => Err(vault::unavailable()),
        // Routine webhook secrets (`webhook-agent-secret-v1`,
        // `webhook-sender-secret-v1`): no webhook routines are stored on
        // this host, so both routes are honest 400s. Deliberately not
        // announced. See src/secrets.rs.
        ("POST", ["v1", "admin", "events", "routines", "give-secret-to-agent"])
        | ("POST", ["v1", "admin", "events", "routines", "set-secret"]) => {
            Err(secrets::webhook_unavailable())
        }
        // Browser secret vault (`browser-secret-vault-v1`): no browser
        // engine on this host, so the respond-and-save route is an honest
        // 400. Deliberately not announced. See src/secrets.rs.
        ("POST", ["v1", "browser-secrets", "respond-and-save"]) => {
            Err(secrets::browser_vault_unavailable())
        }
        // Host surface: host/personality (5) answers the stored response
        // style (default natural) and client/focus (2-3) is a POST answered
        // with the empty object because focus takes no action. Client/focus
        // is not an announced capability; host/personality is
        // (`host-personality-v1`, whose update lives in src/host_admin.rs).
        // Analytics moved to src/host_analytics.rs (real activity
        // aggregation, `host-analytics` not announced).
        // MCP servers moved to src/mcp_servers.rs (the real list,
        // `mcp-servers-v1` + `mcp-many-servers-v1` announced).
        // See src/host_surface.rs.
        ("GET", ["v1", "analytics"]) => Ok((
            http_result(200, host_analytics::analytics(ctx, &body, &query).await?),
            Vec::new(),
        )),
        // Per-agent analytics: the same real aggregation as
        // `GET /v1/analytics`, with the path agentId injected as the
        // `agentId` query filter (it wins over any query `agentId`).
        // Not announced: `agent-analytics` shares the host report's
        // missing usage producer (tokens null/0), same as
        // `host-analytics`. See src/host_analytics.rs.
        ("GET", ["v1", "agents", agent_id, "analytics"]) => {
            let mut q: Vec<(String, String)> = query
                .iter()
                .filter(|(k, _)| k != "agentId")
                .cloned()
                .collect();
            q.insert(0, ("agentId".to_string(), agent_id.to_string()));
            Ok((
                http_result(200, host_analytics::analytics(ctx, &body, &q).await?),
                Vec::new(),
            ))
        }
        // MCP servers (`mcp-v1.ts`): the list is the bare array of stored
        // configs; save/delete/toggle answer the full list; test probes
        // the config and counts tools. Announced as `mcp-servers-v1` and
        // `mcp-many-servers-v1` (limit 100). See src/mcp_servers.rs.
        ("GET", ["v1", "mcp-servers"]) => Ok((
            http_result(200, mcp_servers::list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "mcp-servers", "save"]) => Ok((
            http_result(200, mcp_servers::save(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "mcp-servers", "delete"]) => Ok((
            http_result(200, mcp_servers::delete(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "mcp-servers", "toggle"]) => Ok((
            http_result(200, mcp_servers::toggle(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "mcp-servers", "test"]) => Ok((
            http_result(200, mcp_servers::test(ctx, &body).await?),
            Vec::new(),
        )),
        // MCP sign-in (`mcp-sign-in-v1.ts`): the reads answer the empty
        // sign-ins list (nothing is signed in); the OAuth flows are an
        // honest 400 — sign-in needs a browser this host has none of.
        // Not an announced capability.
        ("POST", ["v1", "admin", "mcp-servers", "sign-ins"]) => Ok((
            http_result(200, mcp_servers::sign_ins_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "mcp-servers", "sign-out"]) => Ok((
            http_result(200, mcp_servers::sign_out(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "mcp-servers", "sign-in", "start"])
        | ("POST", ["v1", "admin", "mcp-servers", "sign-in", "status"])
        | ("POST", ["v1", "admin", "mcp-servers", "sign-in", "cancel"]) => {
            Err(mcp_servers::sign_in_unavailable())
        }
        ("POST", ["v1", "host", "personality"]) => Ok((
            http_result(200, host_surface::personality(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "client", "focus"]) => Ok((
            http_result(200, host_surface::client_focus(ctx, &body).await?),
            Vec::new(),
        )),
        // Host admin appearance (`host-appearance-v1`): the app sets the
        // server appearance; the value is stored in a settings section.
        // See src/host_admin.rs.
        ("POST", ["v1", "admin", "host", "appearance"]) => Ok((
            http_result(200, host_admin::appearance(ctx, &body).await?),
            Vec::new(),
        )),
        // Host admin personality update (`host-personality-v1`): the app
        // sets the response style; the settings route above reads the same
        // section. See src/host_admin.rs.
        ("POST", ["v1", "admin", "host", "personality", "update"]) => Ok((
            http_result(200, host_admin::personality_update(ctx, &body).await?),
            Vec::new(),
        )),
        // Host admin identity (`host-admin-v1`): the app sets the server
        // name and logo; the values are merged into a settings section.
        // See src/host_admin.rs.
        ("POST", ["v1", "admin", "host", "identity"]) => Ok((
            http_result(200, host_admin::identity(ctx, &body).await?),
            Vec::new(),
        )),
        // Server audit log (`server-audit-v1`): the newest 500 entries of
        // the `server_audit_entries` table, written by `agent_access::set`.
        // Announced — the codec's only route is served.
        // See src/server_audit.rs.
        ("POST", ["v1", "admin", "host", "audit"]) => Ok((
            http_result(200, server_audit::read(ctx, &body).await?),
            Vec::new(),
        )),
        // Host voice model (`host-voice-model-v1`): the settings snapshot
        // is real (every local model is `missing` — this host has no voice
        // engine and no model files); `change` is an honest 400 because no
        // action can take effect. Deliberately not announced.
        // See src/host_voice_model.rs.
        ("POST", ["v1", "admin", "host", "voice-model"]) => {
            Ok((http_result(200, host_voice_model::snapshot()), Vec::new()))
        }
        ("POST", ["v1", "admin", "host", "voice-model", "change"]) => {
            Err(host_voice_model::change_unavailable())
        }
        // Host restart (`host-restart-v1`): the app asks the host to
        // restart; the host answers `{}` and exits gracefully, and the
        // module watchdog resurrects it. Served but not announced: the
        // exit + resurrection is untested on a device. See
        // src/host_lifecycle.rs.
        ("POST", ["v1", "admin", "host", "restart"]) => Ok((
            http_result(200, host_lifecycle::restart(ctx, &body).await?),
            Vec::new(),
        )),
        // Server safe-mode reason (`server-safe-mode-v1`): the reason the
        // host is in safe mode. GET, not POST — the app and the desktop
        // safe-mode server both use GET. Served but not announced: this
        // host never enters safe mode, so the honest answer is a 400.
        // See src/host_lifecycle.rs.
        ("GET", ["v1", "server", "safe-mode"]) => Ok((
            http_result(200, host_lifecycle::safe_mode_reason(ctx, &body).await?),
            Vec::new(),
        )),
        // Workspace directory (`workspace-directory-v1`): one directory
        // listing of the agent workspace (the host workdir). Announced.
        // See src/host_files.rs.
        ("POST", ["v1", "workspace-directory"]) => Ok((
            http_result(200, host_files::workspace_directory(ctx, &body).await?),
            Vec::new(),
        )),
        // Hosted sites (`hosted-sites-v1`): the list is the honest empty
        // (this host uploads no sites) and remove is an honest 400.
        // Deliberately not announced — the sites live on the central
        // service, which this host cannot reach. See src/host_files.rs.
        ("POST", ["v1", "hosted-sites", "list"]) => Ok((
            http_result(200, host_files::hosted_sites_list(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "hosted-sites", "delete"]) => Ok((
            http_result(200, host_files::hosted_sites_remove(ctx, &body).await?),
            Vec::new(),
        )),
        // Connector status (`POST /v1/admin/connectors/<name>/status`, 1
        // probe each): answers each connector's honest disconnected shape
        // because no connector is configured on this host; not an
        // announced capability. WhatsApp has no `status` route — the app
        // probes `link/state`, answered with the idle shape.
        // See src/connectors.rs.
        ("POST", ["v1", "admin", "connectors", "whatsapp", "link", "state"]) => Ok((
            http_result(200, connectors::link_state(ctx, &body).await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "connectors", "github", "status"]) => Ok((
            http_result(200, connectors::status(ctx, &body, "github").await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "connectors", "onepassword", "status"]) => Ok((
            http_result(200, connectors::status(ctx, &body, "onepassword").await?),
            Vec::new(),
        )),
        ("POST", ["v1", "admin", "connectors", "bitwarden", "status"]) => Ok((
            http_result(200, connectors::status(ctx, &body, "bitwarden").await?),
            Vec::new(),
        )),
        _ => Err(RpcError::unsupported(
            "route not supported by the Rust host yet",
        )),
    }
}

fn http_result(status: u64, body: Value) -> Value {
    json!({"status": status, "body": body})
}

/// Builds the queue entry for a busy `messages` post, validating like
/// `send_chat` does before its turn (text bound, attachment drafts must
/// resolve) so an invalid message is rejected here instead of failing
/// later inside the worker.
fn build_queued_entry(
    ctx: &Ctx,
    _agent_id: &str,
    body: &Value,
) -> Result<crate::queue::QueuedMessage, RpcError> {
    let text = body
        .get("text")
        .or_else(|| body.get("message"))
        .or_else(|| body.get("content"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .trim()
        .to_string();
    if text.is_empty() {
        return Err(RpcError::new("invalid_request", "text is required", 400));
    }
    if text.chars().count() > MAX_TEXT_CHARS {
        return Err(RpcError::new("invalid_request", "text is too long", 400));
    }
    let mut draft_ids = Vec::new();
    let mut summaries = Vec::new();
    if let Some(ids) = body.get("attachmentDraftIds").and_then(Value::as_array) {
        for id in ids.iter().filter_map(Value::as_str) {
            if ctx.files.attachment(id).is_none() {
                return Err(invalid_request("attachment draft not found"));
            }
            match ctx.files.summary(id) {
                Some(summary) => {
                    summaries.push(summary);
                    draft_ids.push(id.to_string());
                }
                None => return Err(invalid_request("attachment draft is unreadable")),
            }
        }
    }
    Ok(crate::queue::QueuedMessage {
        id: new_uuid(),
        message_id: new_uuid(),
        client_message_id: body
            .get("clientMessageId")
            .and_then(Value::as_str)
            .filter(|id| is_identifier(id))
            .map(str::to_string),
        text,
        attachments: summaries,
        attachment_draft_ids: draft_ids,
        reply_to_message_id: body
            .get("replyToMessageId")
            .and_then(Value::as_str)
            .filter(|value| is_identifier(value))
            .map(str::to_string),
        status: "queued".to_string(),
        editing: false,
        edit_id: None,
        turn_id: None,
        created_at: now_rfc3339_millis(),
        body: body.clone(),
    })
}

/// Queue snapshot with the provider-restart hold applied, when one is set
/// for the agent (`queue-hold-v1`). Every snapshot the app reads — the
/// queue route, the thread-queue list, the edit reply, the queue-changed
/// frames and the worker's post-turn event — goes through here so the hold
/// can never appear on one surface and be missing on another. `sign-in`
/// is not served, so its flag stays false.
async fn queue_snapshot(agent_id: &str) -> Value {
    let mut snapshot = crate::queue::snapshot(agent_id).await;
    let hold = queue_hold::current(agent_id);
    queue_hold::apply(&mut snapshot, hold.as_ref(), false, false);
    snapshot
}

/// `queue-changed` event frames for a dispatch response: broadcast live
/// when an events sink exists, otherwise returned inline like the
/// synchronous turn frames `send_chat` collects. The payload carries
/// `botId` (wire key) at the top and the full snapshot (which itself
/// carries `botId`/`agentId` plus both recipient keys per delivery).
async fn queue_changed_frames(ctx: &Ctx, agent_id: &str) -> Vec<(String, crate::signal::Payload)> {
    let snapshot = queue_snapshot(agent_id).await;
    let payload = json!({
        "type": "queue-changed",
        "botId": agent_id,
        "agentId": agent_id,
        "snapshot": snapshot,
    });
    if let Some(events) = ctx.events.as_ref() {
        let _ = emit_event(events, payload).await;
        Vec::new()
    } else {
        match event_frame(payload) {
            Some(frame) => vec![("events".to_string(), crate::signal::Payload::Text(frame))],
            None => Vec::new(),
        }
    }
}

/// Extracts a `turnId` from a v2 events-channel frame text, if any.
/// The turn itself reports its id in `turn-started` / `conversation-delta`
/// / `turn-completed` payloads (and the failure frame carries it under
/// `retry.turnId`); the worker harvests it so the `error` frame's retry
/// target is the turn the app actually saw, not an invented id.
fn frame_turn_id(frame: &str) -> Option<String> {
    let value: Value = serde_json::from_str(frame).ok()?;
    let candidate = value
        .pointer("/payload/turnId")
        .or_else(|| value.pointer("/payload/retry/turnId"))
        .or_else(|| value.get("turnId"))?;
    candidate
        .as_str()
        .filter(|id| !id.is_empty())
        .map(str::to_string)
}

/// Guard held for the whole drain loop: on ANY exit path (normal break,
/// early return, panic unwinding through the task) it releases the worker
/// slot and puts a `running` entry back to `queued`, so a dead worker can
/// never wedge the agent's queue with `worker_running` claimed and the head
/// stuck `running` forever (P0.6). Drop cannot await and must not build a
/// runtime, so it only records the cleanup (agent + claimed epoch +
/// delivery) in the queue's stale list; the next `claim_worker_epoch`
/// applies it under the queue lock — and only while the recorded epoch is
/// still the current one, so a dead worker never clears its replacement's
/// slot. The normal loop exit disarms the guard (`forget`) after releasing
/// through the async path; the guard only fires when the loop did not reach
/// that point.
struct QueueWorkerGuard {
    agent: String,
    /// Epoch claimed by this loop; identifies the slot it owns.
    epoch: u64,
    /// Delivery currently marked running by this loop, if any. Cleared
    /// once the entry is finished, so Drop never resurrects a done row.
    running_delivery: Option<String>,
}

impl QueueWorkerGuard {
    fn new(agent: &str, epoch: u64) -> Self {
        Self {
            agent: agent.to_string(),
            epoch,
            running_delivery: None,
        }
    }

    fn note_running(&mut self, delivery_id: &str) {
        self.running_delivery = Some(delivery_id.to_string());
    }

    fn note_finished(&mut self) {
        self.running_delivery = None;
    }
}

impl Drop for QueueWorkerGuard {
    fn drop(&mut self) {
        crate::queue::note_stale_worker(
            &self.agent,
            self.epoch,
            self.running_delivery.take().as_deref(),
        );
    }
}

/// Per-turn deadline for a queued turn, derived from the same body
/// knobs `send_chat` reads (`timeout_s`/`timeout`/`timeoutSec`, default
/// `DEFAULT_TIMEOUT_S`, cap `MAX_TIMEOUT_S`) plus one extra turn
/// allowance: `Acp::prompt` internally retries ONCE after a transport
/// restart with the same per-attempt timeout, so a single
/// `MAX_TIMEOUT_S` deadline could cut a healthy long turn mid-retry.
/// Doubling the cap is the file's existing constants, not a new number.
fn queued_turn_timeout_s(body: &Value) -> u64 {
    let per_turn = body
        .get("timeout_s")
        .or_else(|| body.get("timeout"))
        .or_else(|| body.get("timeoutSec"))
        .and_then(Value::as_u64)
        .filter(|value| *value > 0)
        .unwrap_or(DEFAULT_TIMEOUT_S)
        .min(MAX_TIMEOUT_S);
    per_turn.saturating_mul(2)
}

/// Drains already-buffered events-channel frames looking for the turn id
/// the turn reported itself (`turn-started` is emitted live before the
/// prompt). Non-blocking: whatever is in the buffer at failure time is
/// what the turn managed to say; an empty harvest falls back to the
/// entry's ids in `emit_queued_turn_failure`.
fn drain_reported_turn_id(
    rx: &mut tokio::sync::broadcast::Receiver<(String, String)>,
) -> (Option<String>, bool) {
    let mut found: Option<String> = None;
    // True once the turn itself reported the failure on the events channel.
    // The synchronous path emits `error`/`turn_failed` when a prompt fails,
    // and the worker used to emit the same pair again — the app then showed
    // two retry cards for one failed turn.
    let mut saw_error = false;
    loop {
        match rx.try_recv() {
            Ok((kind, text)) => {
                if kind != "events" {
                    continue;
                }
                if !saw_error {
                    saw_error =
                        serde_json::from_str::<Value>(&text).is_ok_and(|value| {
                            value.get("type").and_then(Value::as_str) == Some("error")
                                || (value.get("payload").and_then(Value::as_object).is_some_and(
                                    |p| p.get("type").and_then(Value::as_str) == Some("error"),
                                ))
                        });
                }
                if found.is_none() {
                    found = frame_turn_id(&text);
                }
            }
            Err(tokio::sync::broadcast::error::TryRecvError::Empty) => break,
            Err(tokio::sync::broadcast::error::TryRecvError::Lagged(_)) => {
                // Buffer overflowed past us: keep draining what remains.
                continue;
            }
            Err(tokio::sync::broadcast::error::TryRecvError::Closed) => break,
        }
    }
    (found, saw_error)
}

/// How long a cancelled queued turn gets to unwind before the agent child is
/// killed. Cancellation is a notification; the child still has to answer the
/// in-flight prompt, and killing it is the only hard guarantee.
const QUEUED_TURN_CANCEL_GRACE_S: u64 = 10;

/// Outcome of one queued turn under the worker deadline.
enum QueuedTurn {
    /// The turn ran to completion.
    Finished(SentChat),
    /// The turn ran and failed; `send_chat` already emitted its own frames.
    Failed(RpcError),
    /// The deadline expired. The turn was cancelled and awaited, never
    /// dropped mid-prompt, so the failure frame is still ours to emit.
    TimedOut,
}

/// Runs one queued turn without ever dropping a live ACP prompt.
///
/// `tokio::time::timeout(.., send_chat(..))` looked simple but dropped the
/// future on expiry, which releases the turn lock (a `MutexGuard` owned by
/// `send_chat`) while the agent child is still answering the prompt: the next
/// turn then interleaves with it and the first answer lands on the new turn's
/// stream. Here the turn owns its own task; on expiry the agent is asked to
/// cancel and the task is awaited, so the lock is only ever released by the
/// prompt that actually holds it. If the child refuses to unwind, it is
/// killed — the next turn restarts it — because a wedged prompt must not be
/// allowed to answer into a later turn.
async fn run_queued_turn(
    ctx: &Ctx,
    agent: &str,
    body: &Value,
    deadline_s: u64,
    grace_s: u64,
) -> QueuedTurn {
    let mut task = {
        let ctx = ctx.clone();
        let agent = agent.to_string();
        let body = body.clone();
        tokio::spawn(async move { send_chat(&ctx, "", &agent, &body, false).await })
    };
    let deadline = std::time::Duration::from_secs(deadline_s);
    match tokio::time::timeout(deadline, &mut task).await {
        // The join itself failed: the turn task panicked or was aborted, so
        // nothing else will report for it.
        Ok(Ok(Ok(sent))) => QueuedTurn::Finished(sent),
        Ok(Ok(Err(error))) => QueuedTurn::Failed(error),
        Ok(Err(_join)) => QueuedTurn::Failed(RpcError::host_error("agent turn task failed")),
        Err(_) => {
            eprintln!("rpc: queued turn timed out after {deadline_s}s; cancelling the agent turn");
            let _ = ctx.acp.cancel().await;
            let grace = std::time::Duration::from_secs(grace_s);
            match tokio::time::timeout(grace, &mut task).await {
                // The turn finished while cancelling: report what it did. An
                // error here already emitted its own frames, so it goes
                // through the deduping `Failed` arm.
                Ok(Ok(Ok(sent))) => QueuedTurn::Finished(sent),
                Ok(Ok(Err(error))) => QueuedTurn::Failed(error),
                Ok(Err(_)) | Err(_) => {
                    eprintln!("rpc: cancelled turn did not unwind; killing the agent child");
                    ctx.acp.shutdown_now();
                    QueuedTurn::TimedOut
                }
            }
        }
    }
}

/// Spawns the per-agent drain worker when the queue has runnable work and
/// none is running yet. The worker replays each entry through `send_chat`
/// in FIFO order, forwards the collected event frames to the live channel
/// (streamed deltas already went there during the turn), announces
/// `queue-changed` after every step, and — when a queued turn fails —
/// emits the same `error` frame (with `retry`) the synchronous path
/// emits, so a failed queued turn is never dropped silently (P0.5). A
/// per-turn deadline plus a Drop guard keep a hung or panicking worker
/// from wedging the queue forever (P0.6).
async fn ensure_queue_worker(ctx: &Ctx, agent_id: &str) {
    let Some(epoch) = crate::queue::claim_worker_epoch(agent_id).await else {
        return;
    };
    let ctx = ctx.clone();
    let agent = agent_id.to_string();
    tokio::spawn(async move {
        // Armed from the first loop iteration: any exit that skips the
        // normal release (panic, future cancellation) drops the guard,
        // which records the cleanup for the next claim to apply.
        let mut guard = QueueWorkerGuard::new(&agent, epoch);
        loop {
            let Some(entry) = crate::queue::peek_head(&agent).await else {
                if crate::queue::release_worker(&agent).await {
                    continue;
                }
                // Normal exit: the slot is already released, so disarm
                // the guard instead of letting Drop replay the cleanup.
                guard.note_finished();
                std::mem::forget(guard);
                break;
            };
            // Wait for the turn lock before marking the entry running so
            // the snapshot never shows `running` for a turn still queued
            // behind another agent's. `send_chat` re-acquires the same
            // lock itself; the brief release here is safe because new
            // posts see the busy queue and enqueue behind this worker.
            {
                let _turn_guard = ctx.turn.lock().await;
            }
            if !crate::queue::mark_running(&agent, &entry.id).await {
                continue;
            }
            guard.note_running(&entry.id);
            // The retry target the app can act on: prefer the entry's own
            // turn id; when the turn never recorded one, harvest the id
            // the turn itself reports on the events channel. `turn-started`
            // goes out live BEFORE the prompt runs, so on failure the id
            // is already on the wire: subscribe before the turn and drain
            // the receiver on the failure path.
            let mut turn_id: Option<String> = entry.turn_id.clone().filter(|id| !id.is_empty());
            let mut events_rx = ctx.events.as_ref().map(|events| events.subscribe());
            let deadline_s = queued_turn_timeout_s(&entry.body);
            let outcome = run_queued_turn(
                &ctx,
                &agent,
                &entry.body,
                deadline_s,
                QUEUED_TURN_CANCEL_GRACE_S,
            )
            .await;
            match outcome {
                QueuedTurn::Finished(sent) => {
                    // `SentChat::message_id` IS the turn uuid (the user
                    // message id mirrors the turn id in send_chat).
                    if turn_id.is_none() {
                        turn_id = Some(sent.message_id.clone());
                    }
                    if let Some(events) = ctx.events.as_ref() {
                        for (kind, payload) in text_frames(sent.event_frames) {
                            if kind != "events" {
                                continue;
                            }
                            let Some(text) = payload.text() else { continue };
                            // Re-allocate the sequence at send time. These
                            // frames were built during the turn, so their
                            // numbers are older than anything emitted since;
                            // forwarding them as-is can put N+1 on the wire
                            // before N, and the client treats a gap as fatal.
                            // Re-emitting the payload under the send lock keeps
                            // allocation and delivery ordered.
                            if let Ok(value) = serde_json::from_str::<Value>(text) {
                                if let Some(payload) = value.get("payload") {
                                    let _ = emit_event(events, payload.clone()).await;
                                }
                            }
                        }
                    }
                }
                QueuedTurn::Failed(error) => {
                    eprintln!(
                        "rpc: queued turn failed code={} status={}",
                        error.code, error.status
                    );
                    let mut saw_error = false;
                    if let Some(rx) = events_rx.as_mut() {
                        let (reported, already) = drain_reported_turn_id(rx);
                        saw_error = already;
                        if turn_id.is_none() {
                            turn_id = reported;
                        }
                    }
                    // The turn emits its own failure frame; only speak up when
                    // it did not, or the app gets two retry cards.
                    if !saw_error {
                        emit_queued_turn_failure(&ctx, &agent, &entry, turn_id.as_deref()).await;
                    }
                }
                QueuedTurn::TimedOut => {
                    eprintln!("rpc: queued turn timed out after {}s", deadline_s);
                    // The turn was cancelled before it could finish, so it
                    // never emitted its own failure frame: report here.
                    if let Some(rx) = events_rx.as_mut() {
                        let (reported, _) = drain_reported_turn_id(rx);
                        if turn_id.is_none() {
                            turn_id = reported;
                        }
                    }
                    emit_queued_turn_failure(&ctx, &agent, &entry, turn_id.as_deref()).await;
                }
            }
            crate::queue::finish(&agent, &entry.id).await;
            guard.note_finished();
            if let Some(events) = ctx.events.as_ref() {
                let snapshot = queue_snapshot(&agent).await;
                let _ = emit_event(
                    events,
                    json!({
                        "type": "queue-changed",
                        "botId": agent,
                        "agentId": agent,
                        "snapshot": snapshot,
                    }),
                )
                .await;
            }
        }
    });
}

/// Emits the same failure frame the synchronous turn path emits on a
/// prompt error (`rpc.rs` `turn_failed` + `retry`), so a queued turn
/// that fails reaches the app instead of vanishing from the queue
/// silently (P0.5). The retry turn id is `entry.turn_id` when recorded;
/// otherwise the caller passes the id the turn itself reported
/// (harvested from its event frames); the last resort is the entry's
/// receipt message id, which `send_chat` uses AS the turn uuid — never
/// an empty string, which the app rejects. Also emits the matching
/// `turn-completed` (failed) frame the sync path sends, when a turn id
/// is known to pair it with.
async fn emit_queued_turn_failure(
    ctx: &Ctx,
    agent: &str,
    entry: &crate::queue::QueuedMessage,
    reported_turn_id: Option<&str>,
) {
    let Some(events) = ctx.events.as_ref() else {
        return;
    };
    let turn_id = entry
        .turn_id
        .as_deref()
        .filter(|id| !id.is_empty())
        .or_else(|| reported_turn_id.filter(|id| !id.is_empty()))
        .unwrap_or(&entry.message_id);
    // The sync path reports the real thread id in `turn-completed`; using
    // the agent id here would make the app close the wrong conversation.
    let thread_id = resolve_thread(ctx, agent)
        .await
        .ok()
        .flatten()
        .unwrap_or_default();
    let _ = emit_event(
        events,
        json!({
            "type": "error",
            "botId": agent,
            "code": "turn_failed",
            "message": "O agente não conseguiu concluir este turno.",
            "retry": {
                "turnId": turn_id,
                "attempts": 1,
                "models": [],
            },
        }),
    )
    .await;
    let _ = emit_event(
        events,
        json!({
            "type": "turn-completed",
            "botId": agent,
            "threadId": thread_id,
            "turnId": turn_id,
            "status": "failed",
        }),
    )
    .await;
}

fn queue_delivery_id(body: &Value) -> Result<String, RpcError> {
    body.get("deliveryId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .map(str::to_string)
        .ok_or_else(|| invalid_request("deliveryId is required"))
}

fn queue_required_text(body: &Value) -> Result<String, RpcError> {
    let text = body
        .get("text")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|text| !text.is_empty() && text.chars().count() <= MAX_TEXT_CHARS)
        .ok_or_else(|| invalid_request("text is required"))?;
    Ok(text.to_string())
}

/// Identifier list from a queue request body (missing key = empty list),
/// capped at `cap` entries like the app's validators.
fn queue_id_list(body: &Value, key: &str, cap: usize) -> Result<Vec<String>, RpcError> {
    match body.get(key) {
        None | Some(Value::Null) => Ok(Vec::new()),
        Some(Value::Array(items)) => {
            if items.len() > cap {
                return Err(invalid_request("list is too long"));
            }
            items
                .iter()
                .map(|item| {
                    item.as_str()
                        .filter(|id| is_identifier(id))
                        .map(str::to_string)
                        .ok_or_else(|| invalid_request("identifier list is invalid"))
                })
                .collect()
        }
        Some(_) => Err(invalid_request("identifier list is invalid")),
    }
}

/// Resolves attachment draft ids to summaries + ids, failing like
/// `send_chat` when a draft is unknown or unreadable.
fn resolve_draft_summaries(
    ctx: &Ctx,
    ids: &[String],
) -> Result<(Vec<Value>, Vec<String>), RpcError> {
    let mut summaries = Vec::new();
    let mut draft_ids = Vec::new();
    for id in ids {
        if ctx.files.attachment(id).is_none() {
            return Err(invalid_request("attachment draft not found"));
        }
        match ctx.files.summary(id) {
            Some(summary) => {
                summaries.push(summary);
                draft_ids.push(id.clone());
            }
            None => return Err(invalid_request("attachment draft is unreadable")),
        }
    }
    Ok((summaries, draft_ids))
}

/// One attachment resolved from a draft id: the wire summary, the stored
/// path and its sha256 (for `projection_attachments`).
struct AttachmentRow {
    summary: Value,
    path: String,
    sha256: String,
}

fn query_get(query: &[(String, String)], key: &str) -> Option<String> {
    query
        .iter()
        .find(|(k, _)| k == key)
        .map(|(_, v)| v.clone())
        .filter(|v| !v.is_empty())
}

struct SentChat {
    /// User message id (the turn uuid; Bun receipts carry the user message).
    message_id: String,
    delivery_id: String,
    agent_id: String,
    event_frames: Vec<(String, String)>,
}

/// One chat turn through the existing ACP client — the same call the local
/// `POST /v1/chat` handler makes (`Acp::prompt(text, workdir, timeout)`),
/// serialised by a process-wide turn lock. A quiet turn (routine runs that
/// `routine_quiet::run_is_quiet` marks) still runs and persists its
/// answer, but emits no live notification event: no `turn-started`, no
/// streamed delta, no retry card — only one `quiet-turn-completed`
/// (`origin: "routine"`). User turns, retries, queued turns and task
/// messages always pass `false`.
async fn send_chat(
    ctx: &Ctx,
    _request_id: &str,
    agent_id: &str,
    body: &Value,
    quiet: bool,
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
    // Attachment drafts: each id must resolve to a stored file. The summary
    // is persisted with the message and the paths go to the agent as a text
    // block (the ACP agent reads them from the local filesystem).
    let mut attachments: Vec<AttachmentRow> = Vec::new();
    if let Some(ids) = body.get("attachmentDraftIds").and_then(Value::as_array) {
        for id in ids.iter().filter_map(Value::as_str) {
            let Some(staged) = ctx.files.attachment(id) else {
                return Err(RpcError::new(
                    "invalid_request",
                    "attachment draft not found",
                    400,
                ));
            };
            let Some(summary) = ctx.files.summary(id) else {
                return Err(RpcError::new(
                    "invalid_request",
                    "attachment draft is unreadable",
                    400,
                ));
            };
            attachments.push(AttachmentRow {
                summary,
                path: staged.path.to_string_lossy().to_string(),
                sha256: crate::files::sha256_file(&staged.path).unwrap_or_default(),
            });
        }
    }
    let prompt_text = if attachments.is_empty() {
        text.clone()
    } else {
        let mut listing = String::new();
        for attachment in &attachments {
            let name = attachment
                .summary
                .get("name")
                .and_then(Value::as_str)
                .unwrap_or("file");
            let mime = attachment
                .summary
                .get("mimeType")
                .and_then(Value::as_str)
                .unwrap_or("application/octet-stream");
            listing.push_str(&format!("- {name} ({mime}): {}\n", attachment.path));
        }
        format!("{text}\n\n[Anexos]\n{listing}")
    };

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
    match load_agents(ctx).await {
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

    // Ids mirror the Bun projection rows: the turn uuid is both the user
    // message id and the turn id; the assistant answer is `<turn>:assistant`.
    let turn_id = new_uuid();
    let user_message_id = turn_id.clone();
    let assistant_message_id = format!("{turn_id}:assistant");
    let delivery_id = new_uuid();
    let reply_to: Option<String> = body
        .get("replyToMessageId")
        .and_then(Value::as_str)
        .filter(|value| is_identifier(value))
        .map(str::to_string);
    let user_created_at = now_rfc3339_millis();

    let cwd = ctx.workdir.to_string_lossy().to_string();
    let _turn = ctx.turn.lock().await;

    // The agent's own model wins over whatever the shared ACP session had
    // (each agent keeps its model in projection_agents). Best-effort: a model
    // switch failure must not block the turn.
    if let Some(model) = agent_model(ctx, &resolved_agent).await {
        let current = ctx
            .acp
            .models()
            .get("currentModelId")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        if model != current {
            match ctx.acp.set_model(&model, &cwd).await {
                Ok(_) => eprintln!("rpc: agent model applied len={}", model.len()),
                Err(_) => eprintln!("rpc: agent model switch failed"),
            }
        }
    }

    // Persist the user message BEFORE the prompt (single BEGIN IMMEDIATE
    // transaction over the projection tables; see persist_turn_user). Any
    // failure is logged generically and never blocks the turn.
    let prep = prepare_persist(ctx, &thread_id).await;
    if prep.thread_exists {
        let _ = persist_turn_user(
            ctx,
            &thread_id,
            &turn_id,
            &user_message_id,
            &delivery_id,
            &text,
            &user_created_at,
            reply_to.as_deref(),
            prep.sender_member.as_ref(),
            &attachments,
        )
        .await;
    }

    // Live streaming: turn-started plus one delta per agent chunk, emitted
    // while the turn runs. Without a sink (local/test contexts) the reply is
    // emitted as a single delta after the turn, as before.
    let base_seq = prep.base_seq;
    // A quiet turn streams nothing live: no `turn-started`, no deltas.
    // The reply is still collected from `prompt()` and persisted below.
    let delta_task = if quiet {
        None
    } else if let Some(events) = ctx.events.clone() {
        let (chunk_tx, mut chunk_rx) = tokio::sync::mpsc::unbounded_channel::<String>();
        ctx.acp.set_chunk_sink(Some(chunk_tx));
        let _ = emit_event(
            &events,
            json!({
                "type": "turn-started",
                "botId": resolved_agent,
                "threadId": thread_id,
                "turnId": turn_id,
            }),
        )
        .await;
        let agent = resolved_agent.clone();
        let thread = thread_id.clone();
        let turn = turn_id.clone();
        let message = assistant_message_id.clone();
        let created = user_created_at.clone();
        Some(tokio::spawn(async move {
            let mut count: u64 = 0;
            while let Some(chunk) = chunk_rx.recv().await {
                if chunk.is_empty() {
                    continue;
                }
                count += 1;
                let payload = json!({
                    "type": "conversation-delta",
                    "botId": agent,
                    "threadId": thread,
                    "turnId": turn,
                    "messageId": message,
                    "delta": chunk,
                    "createdAt": created,
                    "revision": base_seq.saturating_add(2).saturating_add(count),
                });
                if !emit_event(&events, payload).await {
                    break;
                }
            }
            count
        }))
    } else {
        None
    };

    // Attribute this turn's permission requests: while the turn runs, a
    // `session/request_permission` may pend for the user instead of
    // auto-answering (see `acp::PendingRequest`).
    ctx.acp.set_turn_context(crate::acp::TurnContext {
        agent_id: resolved_agent.clone(),
        thread_id: thread_id.clone(),
        turn_id: turn_id.clone(),
        cwd: cwd.clone(),
    });

    let (reply, stop_reason) = match ctx.acp.prompt(&prompt_text, &cwd, timeout_s).await {
        Ok(pair) => pair,
        Err(_) => {
            // Deliberately generic: agent errors can embed paths/prompts.
            eprintln!("rpc: op=chat.send result=error");
            ctx.acp.set_chunk_sink(None);
            // The turn is over: release held permission requests so none
            // stays blocked on an answer that will never come.
            ctx.acp.cancel_all_pending().await;
            ctx.acp.clear_turn_context();
            if let Some(task) = delta_task {
                let _ = task.await;
            }
            if let Some(events) = ctx.events.as_ref() {
                if quiet {
                    // No retry card for a quiet run: only the quiet
                    // completion, so the app knows the turn ended.
                    let _ = emit_event(
                        events,
                        routine_quiet::quiet_turn_completed(
                            &resolved_agent,
                            &thread_id,
                            &turn_id,
                            "failed",
                        ),
                    )
                    .await;
                } else {
                    // The app turns this into the "try again" card on the message,
                    // with `retry-turn` behind it.
                    let _ = emit_event(
                        events,
                        json!({
                            "type": "error",
                            "botId": resolved_agent,
                            "code": "turn_failed",
                            "message": "O agente não conseguiu concluir este turno.",
                            "retry": {
                                "turnId": turn_id,
                                "attempts": 1,
                                "models": [],
                            },
                        }),
                    )
                    .await;
                    let _ = emit_event(
                        events,
                        json!({
                            "type": "turn-completed",
                            "botId": resolved_agent,
                            "threadId": thread_id,
                            "turnId": turn_id,
                            "status": "failed",
                        }),
                    )
                    .await;
                }
            }
            return Err(RpcError::host_error("agent prompt failed"));
        }
    };

    ctx.acp.set_chunk_sink(None);
    // The turn is over: release held permission requests so none stays
    // blocked on an answer that will never come.
    ctx.acp.cancel_all_pending().await;
    ctx.acp.clear_turn_context();
    let streamed = match delta_task {
        Some(task) => task.await.unwrap_or(0),
        None => 0,
    };
    let streamed_revision = if streamed > 0 {
        base_seq.saturating_add(2).saturating_add(streamed)
    } else {
        0
    };

    // Persist the assistant answer AFTER the turn, in its own transaction,
    // bumping the thread revision (`projection_threads.last_event_sequence`)
    // so snapshot/page revisions and the delta revision stay coherent. The
    // row's sequence must land above every streamed delta revision.
    let assistant_created_at = now_rfc3339_millis();
    let persisted_seq: Option<u64> = if prep.thread_exists && !reply.is_empty() {
        persist_turn_assistant(
            ctx,
            &thread_id,
            &turn_id,
            &assistant_message_id,
            &user_message_id,
            &reply,
            &assistant_created_at,
            &user_created_at,
            streamed_revision,
        )
        .await
    } else {
        None
    };

    // Events frames (wire `botId` keys). The delta `revision` is the
    // persisted thread sequence when available, else the pre-turn thread
    // sequence + 2 (user+assistant slots), so it stays ahead of the
    // snapshot revision the client loaded before sending.
    let mut event_frames = Vec::new();
    let push_event = |payload: Value, frames: &mut Vec<(String, String)>| {
        // Size-check the payload BEFORE allocating a sequence: the client
        // treats any sequence gap as a fatal stream error, so a dropped
        // oversized frame must not burn a sequence number.
        let payload_len = serde_json::to_string(&payload)
            .map(|t| t.len())
            .unwrap_or(usize::MAX);
        if payload_len.saturating_add(256) > MAX_JSON_FRAME_BYTES {
            eprintln!("rpc: op=event result=dropped_too_large");
            return;
        }
        if let Some(frame) = event_frame(payload) {
            frames.push(("events".to_string(), frame));
        }
    };
    if !quiet && streamed == 0 && !reply.is_empty() {
        let revision = persisted_seq.unwrap_or_else(|| prep.base_seq.saturating_add(2));
        push_event(
            json!({
                "type": "conversation-delta",
                "botId": resolved_agent,
                "threadId": thread_id,
                "turnId": turn_id,
                "messageId": assistant_message_id,
                "delta": reply,
                "createdAt": assistant_created_at,
                "revision": revision,
            }),
            &mut event_frames,
        );
    }
    let completed_status = if stop_reason == "cancelled" {
        "interrupted"
    } else if reply.is_empty() && stop_reason != "end_turn" {
        "failed"
    } else {
        "completed"
    };
    if quiet {
        // The only event a quiet run emits: the app reads it as a
        // `turn-completed` with `quiet: true`. No delta carries the
        // answer text, and no invalidation nudges a re-fetch.
        if let Some(events) = ctx.events.as_ref() {
            let _ = emit_event(
                events,
                routine_quiet::quiet_turn_completed(
                    &resolved_agent,
                    &thread_id,
                    &turn_id,
                    completed_status,
                ),
            )
            .await;
        }
    } else {
        push_event(
            json!({
                "type": "turn-completed",
                "botId": resolved_agent,
                "threadId": thread_id,
                "turnId": turn_id,
                "status": completed_status,
            }),
            &mut event_frames,
        );
        if let Some(seq) = persisted_seq {
            push_event(
                json!({
                    "type": "conversation-invalidated",
                    "botId": resolved_agent,
                    "revision": seq,
                }),
                &mut event_frames,
            );
        }
    }

    Ok(SentChat {
        message_id: user_message_id,
        delivery_id,
        agent_id: resolved_agent,
        event_frames,
    })
}

/// Allocate the next contiguous events-channel `sequence` (starts at 1 for
/// the first frame of this process, matching a fresh peer `lastEventSequence`
/// of 0; the client errors on any gap, so sequences are never skipped).
fn next_event_sequence() -> u64 {
    EVENT_SEQUENCE.fetch_add(1, Ordering::SeqCst)
}

fn event_frame(payload: Value) -> Option<String> {
    let frame = json!({
        "version": 2,
        "type": "event",
        "sequence": next_event_sequence(),
        "payload": payload,
    });
    serde_json::to_string(&frame).ok()
}

struct AgentRow {
    id: String,
    thread_id: Option<String>,
    bot: Value,
}

pub(super) fn db_path(user_data: &Path) -> PathBuf {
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

pub(super) const SQLITE_READ_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(5);
pub(super) const SQLITE_WRITE_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(10);

/// Persistent `rusqlite` connections, one per database path, so a burst of
/// reads no longer spawns a `sqlite3` CLI per query. The CLI used to be the
/// bottleneck: ~30 requests spawned 100+ processes and individual requests
/// hit the client's 15 s deadline. A connection is reopened when the file
/// at the path is replaced (dev/ino change), so a scratch database in tests
/// is never read through a handle to a deleted file.
static DB_CONNECTIONS: std::sync::OnceLock<
    std::sync::Mutex<std::collections::HashMap<PathBuf, CachedDb>>,
> = std::sync::OnceLock::new();

struct CachedDb {
    conn: Arc<std::sync::Mutex<rusqlite::Connection>>,
    dev: u64,
    ino: u64,
}

/// Open (or reuse) the persistent connection for `db`. A read refuses
/// instead of creating a missing database, matching the old `-readonly`
/// CLI invocation; a write creates it, matching `-bail`.
fn db_connection(
    db: &Path,
    readonly: bool,
) -> Result<Arc<std::sync::Mutex<rusqlite::Connection>>, ()> {
    use std::os::unix::fs::MetadataExt;
    if readonly && !db.is_file() {
        return Err(());
    }
    let cache =
        DB_CONNECTIONS.get_or_init(|| std::sync::Mutex::new(std::collections::HashMap::new()));
    let mut guard = cache.lock().map_err(|_| ())?;
    if let Some(cached) = guard.get(db) {
        if let Ok(meta) = std::fs::metadata(db) {
            if cached.dev == meta.dev() && cached.ino == meta.ino() {
                return Ok(Arc::clone(&cached.conn));
            }
        }
    }
    let conn = rusqlite::Connection::open(db).map_err(|_| ())?;
    // The 5 s busy timeout the CLI used to get via `-cmd ".timeout 5000"`.
    conn.busy_timeout(std::time::Duration::from_millis(5000))
        .map_err(|_| ())?;
    let (dev, ino) = std::fs::metadata(db)
        .map(|meta| (meta.dev(), meta.ino()))
        .unwrap_or((0, 0));
    let conn = Arc::new(std::sync::Mutex::new(conn));
    guard.insert(
        db.to_path_buf(),
        CachedDb {
            conn: Arc::clone(&conn),
            dev,
            ino,
        },
    );
    Ok(conn)
}

/// Convert one rusqlite cell to the JSON value the `sqlite3 -json` CLI
/// would have printed for the same cell.
fn rusqlite_value_to_json(value: rusqlite::types::Value) -> Value {
    match value {
        rusqlite::types::Value::Null => Value::Null,
        rusqlite::types::Value::Integer(i) => Value::from(i),
        rusqlite::types::Value::Real(f) => serde_json::Number::from_f64(f)
            .map(Value::Number)
            .unwrap_or(Value::Null),
        rusqlite::types::Value::Text(s) => Value::String(s),
        rusqlite::types::Value::Blob(bytes) => {
            Value::String(String::from_utf8_lossy(&bytes).into_owned())
        }
    }
}

/// A synthetic `std::process::Output` with an exit-code status, so the
/// callers keep parsing the exact shape they got from the CLI.
fn sqlite_output(stdout: Vec<u8>, success: bool) -> std::process::Output {
    use std::os::unix::process::ExitStatusExt;
    std::process::Output {
        status: std::process::ExitStatus::from_raw(if success { 0 } else { 256 }),
        stdout,
        stderr: Vec::new(),
    }
}

/// Run one SQL statement/script against the persistent `rusqlite`
/// connection for `db`, returning the same `std::process::Output` shape
/// the callers already parse. This replaces the per-query `sqlite3` CLI
/// spawn: a burst of reads no longer forks a process per query. The
/// `args` are the CLI flags the callers used to pass: `-json` runs the
/// SQL as a query and returns the rows as a JSON array (an empty result
/// set yields empty stdout, like the CLI), `-bail` runs the script and
/// reports failure via a non-zero status, `-readonly` fails instead of
/// creating a missing database, and `-cmd ".timeout 5000"` is a no-op
/// (the connection carries a 5 s busy timeout). `timeout` bounds the
/// wait for the connection lock; the SQLite lock wait itself is bounded
/// by the busy timeout, and the callers also abandon the blocking task
/// at the same `timeout`. Generic errors only — SQL text and paths are
/// never logged.
pub(super) fn run_sqlite_cli_sync(
    db: &Path,
    args: &[String],
    stdin_data: Option<&str>,
    timeout: std::time::Duration,
) -> Result<std::process::Output, ()> {
    let as_json = args.iter().any(|arg| arg == "-json");
    let readonly = args.iter().any(|arg| arg == "-readonly");
    let Some(sql) = stdin_data else {
        return Err(());
    };
    let conn = db_connection(db, readonly)?;
    // Bound the wait on the connection lock: a turn write can hold it for
    // the length of one transaction, and the callers abandon the blocking
    // task at the same `timeout`.
    let start = std::time::Instant::now();
    let guard = loop {
        match conn.try_lock() {
            Ok(guard) => break guard,
            Err(std::sync::TryLockError::Poisoned(_)) => return Err(()),
            Err(std::sync::TryLockError::WouldBlock) => {
                if start.elapsed() >= timeout {
                    eprintln!("rpc: sqlite lock timeout");
                    return Err(());
                }
                std::thread::sleep(std::time::Duration::from_millis(5));
            }
        }
    };
    if as_json {
        let mut stmt = guard.prepare(sql).map_err(|_| ())?;
        let columns: Vec<String> = stmt
            .column_names()
            .iter()
            .map(|name| name.to_string())
            .collect();
        let mut rows = stmt.query([]).map_err(|_| ())?;
        let mut out: Vec<Value> = Vec::new();
        while let Some(row) = rows.next().map_err(|_| ())? {
            let mut obj = serde_json::Map::new();
            for (i, name) in columns.iter().enumerate() {
                let cell: rusqlite::types::Value = row.get(i).map_err(|_| ())?;
                obj.insert(name.clone(), rusqlite_value_to_json(cell));
            }
            out.push(Value::Object(obj));
        }
        // The CLI prints nothing at all for an empty result set.
        let stdout = if out.is_empty() {
            Vec::new()
        } else {
            serde_json::to_vec(&out).map_err(|_| ())?
        };
        Ok(sqlite_output(stdout, true))
    } else {
        if guard.execute_batch(sql).is_err() {
            // A failed script must not leave the persistent connection
            // inside an open transaction (the CLI process exited and
            // rolled back); reset it before the next caller.
            let _ = guard.execute_batch("ROLLBACK;");
            return Ok(sqlite_output(Vec::new(), false));
        }
        Ok(sqlite_output(Vec::new(), true))
    }
}

/// Run one read-only query through the persistent `rusqlite` connection
/// (`-json` output shape) on a blocking thread with a timeout. On any
/// failure the caller gets a generic host error.
async fn sqlite_json_rows(ctx: &Ctx, query: &str) -> Result<Vec<Value>, RpcError> {
    let db = db_path(&ctx.user_data);
    let owned_query = query.to_string();
    let joined = tokio::time::timeout(
        SQLITE_READ_TIMEOUT,
        tokio::task::spawn_blocking(move || {
            let args = vec!["-readonly".to_string(), "-json".to_string()];
            run_sqlite_cli_sync(&db, &args, Some(&owned_query), SQLITE_READ_TIMEOUT)
        }),
    )
    .await;
    let output = match joined {
        Ok(Ok(Ok(output))) => output,
        Ok(Ok(Err(()))) => {
            eprintln!("rpc: sqlite3 query failed");
            return Err(RpcError::host_error("database unavailable"));
        }
        Ok(Err(_)) => {
            eprintln!("rpc: sqlite3 task failed");
            return Err(RpcError::host_error("database unavailable"));
        }
        Err(_) => {
            eprintln!("rpc: sqlite3 timeout");
            return Err(RpcError::host_error("database unavailable"));
        }
    };
    if !output.status.success() {
        eprintln!("rpc: sqlite3 query failed");
        return Err(RpcError::host_error("database unavailable"));
    }
    // `sqlite3 -json` prints nothing at all for an empty result set.
    if output.stdout.iter().all(|byte| byte.is_ascii_whitespace()) {
        return Ok(Vec::new());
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

/// SQL string literal with single quotes doubled (the only escape SQLite
/// string literals need; JSON payloads are already \-escaped by serde).
pub(super) fn sql_lit(value: &str) -> String {
    format!("'{}'", value.replace('\'', "''"))
}

struct PersistPrep {
    thread_exists: bool,
    base_seq: u64,
    sender_member: Option<Value>,
}

/// Best-effort pre-turn reads for persistence: whether the thread row
/// exists in `projection_threads` (the FK target), its current revision,
/// and the `senderMember` object of the latest user message in the thread
/// (reused verbatim so inserted rows mirror existing ones). Any failure
/// yields `thread_exists = false` and persistence is skipped.
async fn prepare_persist(ctx: &Ctx, thread_id: &str) -> PersistPrep {
    let escaped = sql_lit(thread_id);
    let query = format!(
        "SELECT (SELECT last_event_sequence FROM projection_threads WHERE thread_id = {escaped}) AS thread_seq, \
         (SELECT json_extract(message_json, '$.senderMember') FROM projection_thread_messages \
          WHERE thread_id = {escaped} AND author = 'user' \
          AND json_extract(message_json, '$.senderMember') IS NOT NULL \
          ORDER BY ordinal DESC LIMIT 1) AS sender_json;"
    );
    match sqlite_json_rows(ctx, &query).await {
        Ok(rows) => {
            let Some(row) = rows.first() else {
                return PersistPrep {
                    thread_exists: false,
                    base_seq: 0,
                    sender_member: None,
                };
            };
            let base_seq = row.get("thread_seq").and_then(Value::as_u64).unwrap_or(0);
            let thread_exists = row.get("thread_seq").is_some_and(Value::is_number);
            let sender_member = row
                .get("sender_json")
                .and_then(Value::as_str)
                .and_then(|text| serde_json::from_str::<Value>(text).ok())
                .filter(|value| {
                    value
                        .get("id")
                        .and_then(Value::as_str)
                        .is_some_and(is_identifier)
                        && value.get("name").and_then(Value::as_str).is_some()
                });
            PersistPrep {
                thread_exists,
                base_seq,
                sender_member,
            }
        }
        Err(_) => PersistPrep {
            thread_exists: false,
            base_seq: 0,
            sender_member: None,
        },
    }
}

/// Run a write script (BEGIN IMMEDIATE ... COMMIT) through the persistent
/// `rusqlite` connection on a blocking thread with a timeout. Returns
/// stdout on success.
async fn sqlite_exec(ctx: &Ctx, script: &str) -> Result<String, ()> {
    let db = db_path(&ctx.user_data);
    let owned = script.to_string();
    let joined = tokio::time::timeout(
        SQLITE_WRITE_TIMEOUT,
        tokio::task::spawn_blocking(move || {
            run_sqlite_cli_sync(
                &db,
                &["-bail".to_string()],
                Some(&owned),
                SQLITE_WRITE_TIMEOUT,
            )
        }),
    )
    .await;
    match joined {
        Ok(Ok(Ok(output))) if output.status.success() => {
            Ok(String::from_utf8_lossy(&output.stdout).into_owned())
        }
        _ => Err(()),
    }
}

/// Persist the user message of a turn BEFORE the prompt runs. One
/// transaction: `ordinal`/`last_event_sequence` are computed by subqueries
/// inside the same `BEGIN IMMEDIATE`, and the insert only fires when the
/// FK target thread row exists. Message JSON mirrors existing user rows
/// (`id, author, source, text, senderMember, attachments, replyToMessageId,
/// delivery, createdAt, status, reactions, reaction, turnId`; item_type
/// NULL, status completed, delivery completed). Best-effort: failures are
/// logged generically and reported as `false`, never blocking chat.
#[allow(clippy::too_many_arguments)]
/// One `projection_attachments` row per attachment, linked to the message and
/// carrying the row's `last_event_sequence` — the same shape the desktop app
/// writes (`owner_kind = 'thread-message'`, `owner_id = message_id`).
fn attachment_rows_sql(
    thread_id: &str,
    message_id: &str,
    created_at: &str,
    attachments: &[AttachmentRow],
) -> String {
    let tid = sql_lit(thread_id);
    let mid = sql_lit(message_id);
    let created = sql_lit(created_at);
    let mut out = String::new();
    for attachment in attachments {
        let Some(id) = attachment.summary.get("id").and_then(Value::as_str) else {
            continue;
        };
        if id.is_empty() {
            continue;
        }
        let name = attachment
            .summary
            .get("name")
            .and_then(Value::as_str)
            .unwrap_or("file");
        let mut meta = attachment.summary.clone();
        if let Some(map) = meta.as_object_mut() {
            map.insert("path".to_string(), json!(attachment.path));
            map.insert("sha256".to_string(), json!(attachment.sha256));
            map.insert("createdAt".to_string(), json!(created_at));
        }
        let meta_text = meta.to_string();
        out.push_str(&format!(
            "INSERT INTO projection_attachments                (attachment_id, owner_kind, owner_id, name, path, metadata_json, created_at, last_event_sequence)              SELECT {aid}, 'thread-message', {mid}, {name}, {path}, {meta}, {created},                (SELECT last_event_sequence FROM projection_thread_messages                  WHERE thread_id = {tid} AND message_id = {mid})              WHERE EXISTS (SELECT 1 FROM projection_thread_messages                  WHERE thread_id = {tid} AND message_id = {mid});\n",
            aid = sql_lit(id),
            mid = mid,
            name = sql_lit(name),
            path = sql_lit(&attachment.path),
            meta = sql_lit(&meta_text),
            created = created,
            tid = tid,
        ));
    }
    out
}

// Flat signature mirrors the persist payload; a wrapper struct adds no clarity.
#[allow(clippy::too_many_arguments)]
async fn persist_turn_user(
    ctx: &Ctx,
    thread_id: &str,
    turn_id: &str,
    message_id: &str,
    delivery_id: &str,
    text: &str,
    created_at: &str,
    reply_to: Option<&str>,
    sender_member: Option<&Value>,
    attachments: &[AttachmentRow],
) -> bool {
    let summaries: Vec<Value> = attachments.iter().map(|a| a.summary.clone()).collect();
    let mut message = json!({
        "id": message_id,
        "author": "user",
        "source": "user",
        "text": text,
        "attachments": summaries,
        "replyToMessageId": reply_to,
        "delivery": {"id": delivery_id, "status": "completed", "position": Value::Null},
        "createdAt": created_at,
        "status": "completed",
        "reactions": [],
        "reaction": Value::Null,
        "turnId": turn_id,
    });
    if let Some(sender) = sender_member {
        // Insert after `text` to mirror the stored key order of user rows.
        if let Some(map) = message.as_object_mut() {
            let mut rebuilt = serde_json::Map::new();
            let keys: Vec<String> = map.keys().cloned().collect();
            for key in keys {
                let value = map.remove(&key).unwrap_or(Value::Null);
                rebuilt.insert(key.clone(), value);
                if key == "text" {
                    rebuilt.insert("senderMember".to_string(), sender.clone());
                }
            }
            *map = rebuilt;
        }
    }
    let message_json = match serde_json::to_string(&message) {
        Ok(text) => text,
        Err(_) => return false,
    };
    let tid = sql_lit(thread_id);
    let next_seq = "(SELECT COALESCE(MAX(s), 0) + 1 FROM (SELECT MAX(last_event_sequence) AS s FROM projection_threads UNION ALL SELECT MAX(last_event_sequence) FROM projection_thread_messages))";
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_thread_messages \
           (thread_id, message_id, turn_id, author, status, item_type, created_at, ordinal, message_json, last_event_sequence, group_start, group_first, group_id, turn_rank) \
         SELECT {tid}, {mid}, {turn}, 'user', 'completed', NULL, {created}, \
           (SELECT COALESCE(MAX(ordinal), 0) + 1 FROM projection_thread_messages WHERE thread_id = {tid}), \
           {body}, {seq}, {created}, \
           (SELECT COALESCE(MAX(ordinal), 0) + 1 FROM projection_thread_messages WHERE thread_id = {tid}), \
           {group}, 0 \
         WHERE EXISTS (SELECT 1 FROM projection_threads WHERE thread_id = {tid});\n\
         COMMIT;\n",
        tid = tid,
        mid = sql_lit(message_id),
        turn = sql_lit(turn_id),
        created = sql_lit(created_at),
        body = sql_lit(&message_json),
        seq = next_seq,
        group = sql_lit(&format!("turn:{turn_id}")),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: persist user message failed");
        return false;
    }
    // Attachment rows in their own statements: a projection without the
    // attachments table still keeps the message.
    let rows_sql = attachment_rows_sql(thread_id, message_id, created_at, attachments);
    if !rows_sql.is_empty() {
        let script = format!("BEGIN IMMEDIATE;\n{rows_sql}COMMIT;\n");
        if sqlite_exec(ctx, &script).await.is_err() {
            eprintln!("rpc: persist attachments failed");
        }
    }
    true
}

/// Persist the assistant answer AFTER the prompt completes, in one
/// transaction, and bump `projection_threads.last_event_sequence` (plus
/// `updated_at`, clearing `active_turn_id`) to the assistant row's
/// sequence so page/snapshot revisions move with the delta revision.
/// Message JSON mirrors existing `final_answer` rows minus the optional
/// `trace` object (commentary rows omit it too). Returns the assistant
/// row's `last_event_sequence` (the delta/invalidated revision).
#[allow(clippy::too_many_arguments)]
async fn persist_turn_assistant(
    ctx: &Ctx,
    thread_id: &str,
    turn_id: &str,
    message_id: &str,
    user_message_id: &str,
    text: &str,
    created_at: &str,
    user_created_at: &str,
    min_seq: u64,
) -> Option<u64> {
    let message = json!({
        "id": message_id,
        "turnId": turn_id,
        "author": "assistant",
        "text": text,
        "createdAt": created_at,
        "status": "completed",
        "itemType": "final_answer",
        "reactions": [],
        "reaction": Value::Null,
    });
    let message_json = serde_json::to_string(&message).ok()?;
    let tid = sql_lit(thread_id);
    let next_seq = format!(
        "(SELECT COALESCE(MAX(s), 0) + 1 FROM (SELECT MAX(last_event_sequence) AS s FROM projection_threads UNION ALL SELECT MAX(last_event_sequence) FROM projection_thread_messages UNION ALL SELECT {min_seq}))"
    );
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_thread_messages \
           (thread_id, message_id, turn_id, author, status, item_type, created_at, ordinal, message_json, last_event_sequence, group_start, group_first, group_id, turn_rank) \
         SELECT {tid}, {mid}, {turn}, 'assistant', 'completed', 'final_answer', {created}, \
           (SELECT COALESCE(MAX(ordinal), 0) + 1 FROM projection_thread_messages WHERE thread_id = {tid}), \
           {body}, {seq}, \
           COALESCE((SELECT group_start FROM projection_thread_messages WHERE thread_id = {tid} AND message_id = {user_mid}), {user_created}), \
           COALESCE((SELECT group_first FROM projection_thread_messages WHERE thread_id = {tid} AND message_id = {user_mid}), \
                    (SELECT COALESCE(MAX(ordinal), 0) + 1 FROM projection_thread_messages WHERE thread_id = {tid})), \
           {group}, 3 \
         WHERE EXISTS (SELECT 1 FROM projection_threads WHERE thread_id = {tid});\n\
         UPDATE projection_threads SET \
           last_event_sequence = COALESCE((SELECT last_event_sequence FROM projection_thread_messages WHERE thread_id = {tid} AND message_id = {mid}), last_event_sequence), \
           updated_at = {created}, active_turn_id = NULL \
         WHERE thread_id = {tid};\n\
         COMMIT;\n\
         SELECT last_event_sequence FROM projection_thread_messages WHERE thread_id = {tid} AND message_id = {mid};\n",
        tid = tid,
        mid = sql_lit(message_id),
        user_mid = sql_lit(user_message_id),
        turn = sql_lit(turn_id),
        created = sql_lit(created_at),
        user_created = sql_lit(user_created_at),
        body = sql_lit(&message_json),
        seq = next_seq,
        group = sql_lit(&format!("turn:{turn_id}")),
    );
    match sqlite_exec(ctx, &script).await {
        Ok(stdout) => {
            let seq = stdout
                .lines()
                .rev()
                .find_map(|line| line.trim().parse::<u64>().ok());
            if seq.is_none() {
                eprintln!("rpc: persist assistant message failed");
            }
            seq
        }
        Err(_) => {
            eprintln!("rpc: persist assistant message failed");
            None
        }
    }
}

// ---- message pins -----------------------------------------------------------

/// True when the agent exists in the projection (checked before queueing work,
/// so a post for an unknown agent is a 404 instead of a doomed queued turn).
pub(super) async fn agent_exists(ctx: &Ctx, agent_id: &str) -> bool {
    sqlite_json_rows(
        ctx,
        &format!(
            "SELECT COUNT(*) AS found FROM projection_agents WHERE agent_id = {agent};",
            agent = sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default()
    .first()
    .and_then(|row| row.get("found"))
    .and_then(Value::as_i64)
    .unwrap_or(0)
        > 0
}

/// The agent's current thread id, or `None` when the agent has no thread yet.
async fn agent_thread_id(ctx: &Ctx, agent_id: &str) -> Option<String> {
    sqlite_json_rows(
        ctx,
        &format!(
            "SELECT thread_id FROM projection_agents WHERE agent_id = {agent} LIMIT 1;",
            agent = sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default()
    .first()
    .and_then(|row| row.get("thread_id"))
    .and_then(Value::as_str)
    .filter(|id| !id.is_empty())
    .map(str::to_string)
}

/// `{agentId, pins}` — the shape of `PinnedMessagesSnapshot`.
async fn pinned_snapshot(ctx: &Ctx, agent_id: &str) -> Value {
    let mut pins = Vec::new();
    if let Some(thread_id) = agent_thread_id(ctx, agent_id).await {
        let rows = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT p.message_id, p.pinned_at, p.pinned_by_kind, p.pinned_by_id, \
                        m.author, m.message_json, m.created_at, t.title \
                 FROM projection_pinned_thread_messages p \
                 LEFT JOIN projection_thread_messages m \
                   ON m.message_id = p.message_id AND m.thread_id = p.thread_id \
                 LEFT JOIN projection_threads t ON t.thread_id = p.thread_id \
                 WHERE p.thread_id = {thread} \
                 ORDER BY p.pinned_at DESC, p.message_id DESC LIMIT 200;",
                thread = sql_lit(&thread_id)
            ),
        )
        .await
        .unwrap_or_default();
        for row in rows {
            let Some(message_id) = row.get("message_id").and_then(Value::as_str) else {
                continue;
            };
            let text = row
                .get("message_json")
                .and_then(Value::as_str)
                .and_then(|text| serde_json::from_str::<Value>(text).ok())
                .and_then(|message| {
                    message
                        .get("text")
                        .and_then(Value::as_str)
                        .map(str::to_string)
                })
                .unwrap_or_default();
            if text.is_empty() {
                continue;
            }
            let author = match row.get("author").and_then(Value::as_str) {
                Some("user") => "user",
                _ => "agent",
            };
            let pinned_by = match row.get("pinned_by_kind").and_then(Value::as_str) {
                Some("agent") => json!({
                    "kind": "agent",
                    "agentId": row.get("pinned_by_id").cloned().unwrap_or(Value::Null),
                }),
                _ => json!({"kind": "person", "sender": Value::Null}),
            };
            pins.push(json!({
                "messageId": message_id,
                "taskId": Value::Null,
                "threadTitle": row.get("title").cloned().filter(|v| !v.is_null()),
                "pinnedAt": row.get("pinned_at").cloned().unwrap_or(Value::Null),
                "pinnedBy": pinned_by,
                "author": author,
                "sender": Value::Null,
                "senderAgentId": Value::Null,
                "createdAt": row.get("created_at").cloned().unwrap_or(Value::Null),
                "text": text.chars().take(1_000).collect::<String>(),
            }));
        }
    }
    json!({"agentId": agent_id, "pins": pins})
}

/// Pins or unpins one message of the agent's current thread.
async fn set_message_pin(
    ctx: &Ctx,
    agent_id: &str,
    message_id: &str,
    pinned: bool,
) -> Result<(), RpcError> {
    let thread_id = agent_thread_id(ctx, agent_id)
        .await
        .ok_or_else(|| RpcError::new("not_found", "the agent has no conversation yet", 404))?;
    if pinned {
        let exists = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT COUNT(*) AS found FROM projection_thread_messages \
                 WHERE message_id = {message} AND thread_id = {thread};",
                message = sql_lit(message_id),
                thread = sql_lit(&thread_id)
            ),
        )
        .await
        .unwrap_or_default()
        .first()
        .and_then(|row| row.get("found"))
        .and_then(Value::as_i64)
        .unwrap_or(0);
        if exists == 0 {
            return Err(RpcError::new("not_found", "message not found", 404));
        }
        let count = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT COUNT(*) AS pinned FROM projection_pinned_thread_messages \
                 WHERE thread_id = {thread};",
                thread = sql_lit(&thread_id)
            ),
        )
        .await
        .unwrap_or_default()
        .first()
        .and_then(|row| row.get("pinned"))
        .and_then(Value::as_i64)
        .unwrap_or(0);
        if count >= 50 {
            return Err(invalid_request("too many pinned messages"));
        }
        let script = format!(
            "INSERT OR REPLACE INTO projection_pinned_thread_messages \
               (thread_id, message_id, pinned_at, pinned_by_kind, pinned_by_id, pinned_by_name) \
             VALUES ({thread}, {message}, {now}, 'person', NULL, NULL);",
            thread = sql_lit(&thread_id),
            message = sql_lit(message_id),
            now = sql_lit(&now_rfc3339()),
        );
        if sqlite_exec(ctx, &script).await.is_err() {
            eprintln!("rpc: pin write failed");
            return Err(RpcError::host_error("cannot pin the message"));
        }
    } else {
        let script = format!(
            "DELETE FROM projection_pinned_thread_messages \
             WHERE thread_id = {thread} AND message_id = {message};",
            thread = sql_lit(&thread_id),
            message = sql_lit(message_id),
        );
        if sqlite_exec(ctx, &script).await.is_err() {
            eprintln!("rpc: pin delete failed");
            return Err(RpcError::host_error("cannot unpin the message"));
        }
    }
    Ok(())
}

// ---- routines ---------------------------------------------------------------

/// `Routine[]` for one agent, joined with its trigger row.
async fn load_routines(ctx: &Ctx, agent_id: &str) -> Vec<Value> {
    let query = format!(
        "SELECT r.routine_id, r.agent_id, r.name, r.instruction, r.active, r.timezone, \
                r.created_at, r.updated_at, r.limit_policy, r.missed_policy, r.run_in, \
                t.trigger_id, t.schedule_json, t.next_run_at, \
                t.created_at AS trigger_created_at, t.updated_at AS trigger_updated_at \
         FROM projection_agent_routines r \
         LEFT JOIN projection_routine_triggers t ON t.routine_id = r.routine_id \
         WHERE r.agent_id = {agent} \
           AND COALESCE(json_extract(t.schedule_json, '$.kind'), '') <> 'once' \
         ORDER BY r.created_at DESC, r.routine_id DESC LIMIT 200;",
        agent = sql_lit(agent_id)
    );
    sqlite_json_rows(ctx, &query)
        .await
        .unwrap_or_default()
        .iter()
        .filter_map(routine_wire)
        .collect()
}

/// One `Routine` from the joined projection row (`isRoutine` in the app).
fn routine_wire(row: &Value) -> Option<Value> {
    let id = row.get("routine_id").and_then(Value::as_str)?;
    let agent_id = row.get("agent_id").and_then(Value::as_str)?;
    let name = row.get("name").and_then(Value::as_str)?;
    let instruction = row.get("instruction").and_then(Value::as_str)?;
    let timezone = row.get("timezone").and_then(Value::as_str)?;
    let schedule: Value = row
        .get("schedule_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str(text).ok())
        .unwrap_or_else(|| json!({"kind": "daily", "time": "09:00"}));
    // The recurring-list wire contract has no `once` schedule (one-shots are
    // served by the routines-once routes) and requires a trigger row: either
    // defect invalidates the whole list response on the client.
    let trigger_id = row.get("trigger_id").and_then(Value::as_str)?;
    if trigger_id.is_empty() || schedule.get("kind").and_then(Value::as_str) == Some("once") {
        return None;
    }
    let mut routine = json!({
        "id": id,
        "agentId": agent_id,
        "botId": agent_id,
        "name": name,
        "instruction": instruction,
        "active": row.get("active").and_then(Value::as_i64).unwrap_or(0) != 0,
        "timezone": timezone,
        "trigger": {
            "id": trigger_id,
            "routineId": id,
            "schedule": schedule,
            "nextRunAt": row.get("next_run_at").cloned().unwrap_or(Value::Null),
            "createdAt": row.get("trigger_created_at").cloned().unwrap_or(Value::Null),
            "updatedAt": row.get("trigger_updated_at").cloned().unwrap_or(Value::Null),
        },
        "createdAt": row.get("created_at").cloned().unwrap_or(Value::Null),
        "updatedAt": row.get("updated_at").cloned().unwrap_or(Value::Null),
    });
    let map = routine.as_object_mut()?;
    for (key, column) in [
        ("limitPolicy", "limit_policy"),
        ("missedPolicy", "missed_policy"),
        ("runIn", "run_in"),
    ] {
        if let Some(value) = row
            .get(column)
            .and_then(Value::as_str)
            .filter(|v| !v.is_empty())
        {
            map.insert(key.to_string(), json!(value));
        }
    }
    Some(routine)
}

/// `RoutineRun` from `projection_routine_runs`.
fn routine_run_wire(row: &Value) -> Option<Value> {
    let id = row.get("run_id").and_then(Value::as_str)?;
    let mut run = json!({
        "id": id,
        "agentId": row.get("agent_id").cloned().unwrap_or(Value::Null),
        "botId": row.get("agent_id").cloned().unwrap_or(Value::Null),
        "routineId": row.get("routine_id").cloned().unwrap_or(Value::Null),
        "triggerId": row.get("trigger_id").cloned().filter(|v| !v.is_null()),
        "kind": row.get("run_kind").cloned().unwrap_or(Value::Null),
        "scheduledFor": row.get("scheduled_for").cloned().unwrap_or(Value::Null),
        "routineName": row.get("routine_name").cloned().unwrap_or(Value::Null),
        "instruction": row.get("instruction").cloned().unwrap_or(Value::Null),
        "status": row.get("status").cloned().unwrap_or(Value::Null),
        "error": row.get("error").cloned().unwrap_or(Value::Null),
        "createdAt": row.get("created_at").cloned().unwrap_or(Value::Null),
        "updatedAt": row.get("updated_at").cloned().unwrap_or(Value::Null),
        "deliveryId": row.get("delivery_id").cloned().filter(|v| !v.is_null()),
    });
    let map = run.as_object_mut()?;
    if let Some(source) = row.get("run_source").and_then(Value::as_str) {
        map.insert("source".to_string(), json!(source));
    }
    if let Some(count) = row
        .get("missed_count")
        .and_then(Value::as_i64)
        .filter(|n| *n >= 1)
    {
        map.insert(
            "missed".to_string(),
            json!({
                "count": count,
                "until": row.get("missed_until").cloned().filter(|v| !v.is_null()),
            }),
        );
    }
    Some(run)
}

async fn load_routine_row(ctx: &Ctx, agent_id: &str, routine_id: &str) -> Result<Value, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT r.routine_id, r.agent_id, r.name, r.instruction, r.active, r.timezone, \
                    r.created_at, r.updated_at, r.limit_policy, r.missed_policy, r.run_in, \
                    t.trigger_id, t.schedule_json, t.next_run_at, \
                    t.created_at AS trigger_created_at, t.updated_at AS trigger_updated_at \
             FROM projection_agent_routines r \
             LEFT JOIN projection_routine_triggers t ON t.routine_id = r.routine_id \
             WHERE r.routine_id = {routine} AND r.agent_id = {agent} LIMIT 1;",
            routine = sql_lit(routine_id),
            agent = sql_lit(agent_id),
        ),
    )
    .await
    .unwrap_or_default();
    rows.first()
        .and_then(routine_wire)
        .ok_or_else(|| RpcError::new("not_found", "routine not found", 404))
}

fn bounded_text(body: &Value, key: &str, max: usize) -> Option<String> {
    body.get(key)
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|text| !text.is_empty() && text.chars().count() <= max)
        .map(str::to_string)
}

/// Creates (`routine_id: None`) or updates one routine, recomputing
/// `nextRunAt` from the schedule in the routine's own timezone.
async fn save_routine(
    ctx: &Ctx,
    agent_id: &str,
    routine_id: Option<&str>,
    body: &Value,
) -> Result<Value, RpcError> {
    let existing = match routine_id {
        Some(id) => Some(load_routine_row(ctx, agent_id, id).await?),
        None => None,
    };
    let pick = |key: &str| -> Option<String> {
        bounded_text(body, key, 4_000).or_else(|| {
            existing
                .as_ref()
                .and_then(|routine| routine.get(key))
                .and_then(Value::as_str)
                .map(str::to_string)
        })
    };
    let name = pick("name").ok_or_else(|| invalid_request("name is required"))?;
    if name.chars().count() > 120 {
        return Err(invalid_request("name is too long"));
    }
    let instruction =
        pick("instruction").ok_or_else(|| invalid_request("instruction is required"))?;
    let timezone = pick("timezone").ok_or_else(|| invalid_request("timezone is required"))?;
    let schedule = body
        .get("schedule")
        .cloned()
        .or_else(|| {
            existing
                .as_ref()
                .and_then(|routine| routine.get("trigger"))
                .and_then(|trigger| trigger.get("schedule"))
                .cloned()
        })
        .ok_or_else(|| invalid_request("schedule is required"))?;
    let active = body
        .get("active")
        .and_then(Value::as_bool)
        .or_else(|| {
            existing
                .as_ref()
                .and_then(|routine| routine.get("active"))
                .and_then(Value::as_bool)
        })
        .unwrap_or(true);
    let limit_policy = pick("limitPolicy").unwrap_or_else(|| "wait".to_string());
    let missed_policy = pick("missedPolicy").unwrap_or_else(|| "skip".to_string());
    let run_in = pick("runIn").unwrap_or_else(|| "chat".to_string());
    if !["wait", "skip"].contains(&limit_policy.as_str()) {
        return Err(invalid_request("limitPolicy is invalid"));
    }
    if !["skip", "run-once"].contains(&missed_policy.as_str()) {
        return Err(invalid_request("missedPolicy is invalid"));
    }
    if !["chat", "thread"].contains(&run_in.as_str()) {
        return Err(invalid_request("runIn is invalid"));
    }
    let now = Utc::now();
    let next = crate::routines::next_occurrence(&schedule, &timezone, now)
        .map_err(|reason| invalid_request(&reason))?;
    let now_text = now_rfc3339();
    let next_text = rfc3339_millis(next);

    let routine_id = routine_id.map(str::to_string).unwrap_or_else(new_uuid);
    let trigger_id = existing
        .as_ref()
        .and_then(|routine| routine.get("trigger"))
        .and_then(|trigger| trigger.get("id"))
        .and_then(Value::as_str)
        .filter(|id| !id.is_empty())
        .map(str::to_string)
        .unwrap_or_else(new_uuid);
    let created_at = existing
        .as_ref()
        .and_then(|routine| routine.get("createdAt"))
        .and_then(Value::as_str)
        .unwrap_or(&now_text)
        .to_string();
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_agent_routines \
           (routine_id, agent_id, name, instruction, active, timezone, created_at, updated_at, \
            last_event_sequence, limit_policy, missed_policy, run_in) \
         VALUES ({routine}, {agent}, {name}, {instruction}, {active}, {timezone}, {created}, {now}, \
           COALESCE((SELECT MAX(last_event_sequence) FROM projection_agent_routines), 0) + 1, \
           {limit_policy}, {missed_policy}, {run_in}) \
         ON CONFLICT(routine_id) DO UPDATE SET name = excluded.name, \
           instruction = excluded.instruction, active = excluded.active, \
           timezone = excluded.timezone, updated_at = excluded.updated_at, \
           limit_policy = excluded.limit_policy, missed_policy = excluded.missed_policy, \
           run_in = excluded.run_in;\n\
         INSERT INTO projection_routine_triggers \
           (trigger_id, routine_id, schedule_json, next_run_at, created_at, updated_at, last_event_sequence) \
         VALUES ({trigger}, {routine}, {schedule}, {next}, {created}, {now}, \
           COALESCE((SELECT MAX(last_event_sequence) FROM projection_routine_triggers), 0) + 1) \
         ON CONFLICT(routine_id) DO UPDATE SET schedule_json = excluded.schedule_json, \
           next_run_at = excluded.next_run_at, updated_at = excluded.updated_at;\n\
         COMMIT;\n",
        routine = sql_lit(&routine_id),
        agent = sql_lit(agent_id),
        name = sql_lit(&name),
        instruction = sql_lit(&instruction),
        active = i32::from(active),
        timezone = sql_lit(&timezone),
        created = sql_lit(&created_at),
        now = sql_lit(&now_text),
        limit_policy = sql_lit(&limit_policy),
        missed_policy = sql_lit(&missed_policy),
        run_in = sql_lit(&run_in),
        trigger = sql_lit(&trigger_id),
        schedule = sql_lit(&schedule.to_string()),
        next = sql_lit(&next_text),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: routine save failed");
        return Err(RpcError::host_error("cannot save the routine"));
    }
    load_routine_row(ctx, agent_id, &routine_id).await
}

async fn delete_routine(ctx: &Ctx, agent_id: &str, routine_id: &str) -> Result<(), RpcError> {
    // SQLite foreign keys are off by default, so the trigger goes first.
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         DELETE FROM projection_routine_triggers WHERE routine_id = {routine};\n\
         DELETE FROM projection_agent_routines WHERE routine_id = {routine} AND agent_id = {agent};\n\
         COMMIT;\n",
        routine = sql_lit(routine_id),
        agent = sql_lit(agent_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: routine delete failed");
        return Err(RpcError::host_error("cannot delete the routine"));
    }
    Ok(())
}

async fn insert_routine_run(
    ctx: &Ctx,
    routine: &Value,
    kind: &str,
    source: Option<&str>,
    scheduled_for: &str,
) -> Result<String, RpcError> {
    let run_id = new_uuid();
    let now = now_rfc3339();
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_routine_runs \
           (run_id, routine_id, agent_id, trigger_id, run_kind, scheduled_for, routine_name, \
            instruction, delivery_id, status, error, created_at, updated_at, last_event_sequence, \
            missed_count, missed_until, run_source) \
         VALUES ({run}, {routine}, {agent}, {trigger}, {kind}, {scheduled}, {name}, {instruction}, \
           NULL, 'queued', NULL, {now}, {now}, \
           COALESCE((SELECT MAX(last_event_sequence) FROM projection_routine_runs), 0) + 1, \
           NULL, NULL, {source});\n\
         COMMIT;\n",
        run = sql_lit(&run_id),
        routine = sql_lit(
            routine
                .get("id")
                .and_then(Value::as_str)
                .unwrap_or_default()
        ),
        agent = sql_lit(
            routine
                .get("agentId")
                .and_then(Value::as_str)
                .unwrap_or_default()
        ),
        trigger = match routine
            .get("trigger")
            .and_then(|trigger| trigger.get("id"))
            .and_then(Value::as_str)
            .filter(|id| !id.is_empty())
        {
            Some(id) => sql_lit(id),
            None => "NULL".to_string(),
        },
        kind = sql_lit(kind),
        scheduled = sql_lit(scheduled_for),
        name = sql_lit(
            routine
                .get("name")
                .and_then(Value::as_str)
                .unwrap_or("Routine")
        ),
        instruction = sql_lit(
            routine
                .get("instruction")
                .and_then(Value::as_str)
                .unwrap_or_default()
        ),
        now = sql_lit(&now),
        source = match source {
            Some(source) => sql_lit(source),
            None => "NULL".to_string(),
        },
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: routine run insert failed");
        return Err(RpcError::host_error("cannot record the routine run"));
    }
    Ok(run_id)
}

async fn finish_routine_run(ctx: &Ctx, run_id: &str, status: &str, error: Option<&str>) {
    let script = format!(
        "UPDATE projection_routine_runs SET status = {status}, error = {error}, \
         updated_at = {now} WHERE run_id = {run};",
        status = sql_lit(status),
        error = match error {
            Some(error) => sql_lit(&error.chars().take(500).collect::<String>()),
            None => "NULL".to_string(),
        },
        now = sql_lit(&now_rfc3339()),
        run = sql_lit(run_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: routine run update failed");
    }
}

async fn load_routine_run(ctx: &Ctx, run_id: &str) -> Result<Value, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT run_id, routine_id, agent_id, trigger_id, run_kind, scheduled_for, \
                    routine_name, instruction, delivery_id, status, error, created_at, \
                    updated_at, missed_count, missed_until, run_source \
             FROM projection_routine_runs WHERE run_id = {run} LIMIT 1;",
            run = sql_lit(run_id)
        ),
    )
    .await
    .unwrap_or_default();
    rows.first()
        .and_then(routine_run_wire)
        .ok_or_else(|| RpcError::new("not_found", "routine run not found", 404))
}

/// Runs the routine's instruction as a normal agent turn, then records the
/// outcome on the run row. Whether the run is quiet comes from the stored
/// run record (`routine_quiet::run_is_quiet`): a scheduled run is quiet,
/// a manual test is not. A quiet run still persists its answer; it just
/// emits no live notification event (see `send_chat`).
async fn execute_routine_run(ctx: &Ctx, routine: &Value, run_id: &str) {
    finish_routine_run(ctx, run_id, "running", None).await;
    let agent_id = routine
        .get("agentId")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_string();
    let instruction = routine
        .get("instruction")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_string();
    let quiet = load_routine_run(ctx, run_id)
        .await
        .map(|run| {
            routine_quiet::run_is_quiet(
                run.get("kind").and_then(Value::as_str).unwrap_or(""),
                run.get("source").and_then(Value::as_str),
            )
        })
        .unwrap_or(false);
    let result = send_chat(ctx, "", &agent_id, &json!({"text": instruction}), quiet).await;
    match result {
        Ok(_) => finish_routine_run(ctx, run_id, "succeeded", None).await,
        Err(error) => {
            let message = error.message.clone();
            finish_routine_run(ctx, run_id, "failed", Some(&message)).await;
        }
    }
}

async fn run_routine_now(
    ctx: &Ctx,
    agent_id: &str,
    routine_id: &str,
    source: Option<&str>,
) -> Result<Value, RpcError> {
    let routine = load_routine_row(ctx, agent_id, routine_id).await?;
    let run_id = insert_routine_run(ctx, &routine, "manual", source, &now_rfc3339()).await?;
    execute_routine_run(ctx, &routine, &run_id).await;
    load_routine_run(ctx, &run_id).await
}

async fn list_routine_runs(
    ctx: &Ctx,
    agent_id: &str,
    routine_id: &str,
    limit: usize,
) -> Vec<Value> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT run_id, routine_id, agent_id, trigger_id, run_kind, scheduled_for, \
                    routine_name, instruction, delivery_id, status, error, created_at, \
                    updated_at, missed_count, missed_until, run_source \
             FROM projection_routine_runs \
             WHERE routine_id = {routine} AND agent_id = {agent} \
             ORDER BY created_at DESC, run_id DESC LIMIT {limit};",
            routine = sql_lit(routine_id),
            agent = sql_lit(agent_id),
            limit = limit.clamp(1, 200),
        ),
    )
    .await
    .unwrap_or_default();
    rows.iter().filter_map(routine_run_wire).collect()
}

/// One scheduler pass: fires every trigger that is due. Serialised by
/// [`SCHEDULER_LOCK`] so overlapping ticks cannot run the same routine twice.
pub async fn scheduler_tick(ctx: &Ctx) {
    let _guard = SCHEDULER_LOCK
        .get_or_init(|| tokio::sync::Mutex::new(()))
        .lock()
        .await;
    let now = Utc::now();
    let due = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT r.routine_id, r.agent_id, r.name, r.instruction, r.active, r.timezone, \
                    r.created_at, r.updated_at, r.limit_policy, r.missed_policy, r.run_in, \
                    t.trigger_id, t.schedule_json, t.next_run_at, \
                    t.created_at AS trigger_created_at, t.updated_at AS trigger_updated_at \
             FROM projection_routine_triggers t \
             JOIN projection_agent_routines r ON r.routine_id = t.routine_id \
             WHERE r.active = 1 AND t.next_run_at <= {now} \
             ORDER BY t.next_run_at LIMIT 8;",
            now = sql_lit(&rfc3339_millis(now)),
        ),
    )
    .await
    .unwrap_or_default();
    for row in due {
        let Some(routine) = routine_wire(&row) else {
            continue;
        };
        let routine_id = routine
            .get("id")
            .and_then(Value::as_str)
            .unwrap_or_default();
        let scheduled_for = routine
            .get("trigger")
            .and_then(|trigger| trigger.get("nextRunAt"))
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_string();
        let schedule = routine
            .get("trigger")
            .and_then(|trigger| trigger.get("schedule"))
            .cloned()
            .unwrap_or(Value::Null);
        let timezone = routine
            .get("timezone")
            .and_then(Value::as_str)
            .unwrap_or("UTC");
        // Advance the trigger first: a failing run must not make the routine
        // fire again on the next tick.
        match crate::routines::next_occurrence(&schedule, timezone, now) {
            Ok(next) => {
                let script = format!(
                    "UPDATE projection_routine_triggers SET next_run_at = {next}, updated_at = {now} \
                     WHERE routine_id = {routine};",
                    next = sql_lit(&rfc3339_millis(next)),
                    now = sql_lit(&now_rfc3339()),
                    routine = sql_lit(routine_id),
                );
                let _ = sqlite_exec(ctx, &script).await;
            }
            Err(_) => {
                // A one-off schedule that has passed: retire the routine.
                let script = format!(
                    "UPDATE projection_agent_routines SET active = 0, updated_at = {now} \
                     WHERE routine_id = {routine};",
                    now = sql_lit(&now_rfc3339()),
                    routine = sql_lit(routine_id),
                );
                let _ = sqlite_exec(ctx, &script).await;
            }
        }
        // "skip" means: drop this occurrence when a run is still going.
        if routine.get("limitPolicy").and_then(Value::as_str) == Some("skip") {
            let busy = sqlite_json_rows(
                ctx,
                &format!(
                    "SELECT COUNT(*) AS running FROM projection_routine_runs \
                     WHERE routine_id = {routine} AND status IN ('queued', 'running');",
                    routine = sql_lit(routine_id)
                ),
            )
            .await
            .unwrap_or_default()
            .first()
            .and_then(|row| row.get("running"))
            .and_then(Value::as_i64)
            .unwrap_or(0);
            if busy > 0 {
                if let Ok(run_id) =
                    insert_routine_run(ctx, &routine, "scheduled", None, &scheduled_for).await
                {
                    finish_routine_run(
                        ctx,
                        &run_id,
                        "cancelled",
                        Some("the previous run was still going"),
                    )
                    .await;
                }
                continue;
            }
        }
        let run = insert_routine_run(ctx, &routine, "scheduled", None, &scheduled_for).await;
        if let Ok(run_id) = run {
            execute_routine_run(ctx, &routine, &run_id).await;
        }
    }
    // Channel work, after the agent routines: fire due channel routines
    // and run queued channel tasks (the `send` route only enqueues).
    channels::wake_channel_work(ctx).await;
}

static SCHEDULER_LOCK: std::sync::OnceLock<tokio::sync::Mutex<()>> = std::sync::OnceLock::new();

/// Background loop: one tick every 30 s. Runs until the process exits.
pub async fn scheduler_loop(ctx: Arc<Ctx>) {
    // Align to the next half minute so a restart does not shift the cadence.
    tokio::time::sleep(std::time::Duration::from_secs(20)).await;
    loop {
        scheduler_tick(&ctx).await;
        tokio::time::sleep(std::time::Duration::from_secs(30)).await;
    }
}

/// `agents-changed` carries the whole list, which is what the app's decoder
/// expects (`{type:"agents-changed", agents: ClientAgentSummary[]}`).
async fn notify_agents_changed(ctx: &Ctx) {
    let Some(events) = ctx.events.as_ref() else {
        return;
    };
    let agents = load_agents(ctx)
        .await
        .map(|rows| {
            rows.iter()
                .map(|row| row.bot.clone())
                .collect::<Vec<Value>>()
        })
        .unwrap_or_default();
    let _ = emit_event(events, json!({"type": "agents-changed", "agents": agents})).await;
}

/// Emits one of the app's per-agent change events (`routines-changed`,
/// `memories-changed`, `agents-changed`).
async fn notify_agent(ctx: &Ctx, kind: &str, agent_id: &str) {
    if let Some(events) = ctx.events.as_ref() {
        let _ = emit_event(events, json!({"type": kind, "agentId": agent_id})).await;
    }
}

fn rfc3339_millis(value: DateTime<Utc>) -> String {
    value.to_rfc3339_opts(chrono::SecondsFormat::Millis, true)
}

/// `AgentMemory[]` for one agent (wire keys match `isAgentMemory`). Shared
/// with `agent_memories.rs` (page listing and the essential-bytes budget);
/// the cap sits above the largest configured agent memory limit (512), so a
/// page never silently loses rows.
pub(super) async fn load_memories(ctx: &Ctx, agent_id: &str) -> Vec<Value> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT memory_id, text, origin, source_turn_id, created_at, updated_at, site \
             FROM projection_agent_memories WHERE agent_id = {} \
             ORDER BY updated_at DESC, memory_id DESC LIMIT 1024;",
            sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default();
    rows.iter()
        .filter_map(|row| {
            let id = row.get("memory_id").and_then(Value::as_str)?;
            let text = row.get("text").and_then(Value::as_str)?;
            let origin = match row.get("origin").and_then(Value::as_str) {
                Some("automatic") => "automatic",
                _ => "manual",
            };
            let site = row.get("site").and_then(Value::as_str);
            let mut memory = json!({
                "id": id,
                "agentId": agent_id,
                "text": text,
                "origin": origin,
                "sourceTurnId": row.get("source_turn_id").cloned().filter(|v| !v.is_null()),
                "createdAt": row.get("created_at").cloned().unwrap_or(Value::Null),
                "updatedAt": row.get("updated_at").cloned().unwrap_or(Value::Null),
            });
            if let Some(site) = site.filter(|site| !site.is_empty()) {
                if let Some(map) = memory.as_object_mut() {
                    map.insert("site".to_string(), json!(site));
                }
            }
            Some(memory)
        })
        .collect()
}

/// Creates (no `memory_id`) or updates one manual memory and returns the row.
async fn save_memory(
    ctx: &Ctx,
    agent_id: &str,
    memory_id: Option<&str>,
    text: &str,
) -> Result<Value, RpcError> {
    let now = now_rfc3339();
    let normalized: String = text
        .to_lowercase()
        .split_whitespace()
        .collect::<Vec<_>>()
        .join(" ");
    let (id, created_at) = match memory_id {
        Some(id) => {
            let rows = sqlite_json_rows(
                ctx,
                &format!(
                    "SELECT created_at FROM projection_agent_memories WHERE memory_id = {} LIMIT 1;",
                    sql_lit(id)
                ),
            )
            .await
            .unwrap_or_default();
            let created = rows
                .first()
                .and_then(|row| row.get("created_at"))
                .and_then(Value::as_str)
                .unwrap_or(&now)
                .to_string();
            (id.to_string(), created)
        }
        None => (new_uuid(), now.clone()),
    };
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_agent_memories \n\
           (memory_id, agent_id, text, normalized_text, origin, source_turn_id, created_at, updated_at, last_event_sequence) \n\
         VALUES ({id}, {agent}, {text}, {normalized}, 'manual', NULL, {created}, {now}, \n\
           COALESCE((SELECT MAX(last_event_sequence) FROM projection_agent_memories), 0) + 1) \n\
         ON CONFLICT(memory_id) DO UPDATE SET text = excluded.text, \n\
           normalized_text = excluded.normalized_text, updated_at = excluded.updated_at;\n\
         COMMIT;\n",
        id = sql_lit(&id),
        agent = sql_lit(agent_id),
        text = sql_lit(text),
        normalized = sql_lit(&normalized),
        created = sql_lit(&created_at),
        now = sql_lit(&now),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: memory save failed");
        return Err(RpcError::host_error("cannot save the memory"));
    }
    Ok(json!({
        "id": id,
        "agentId": agent_id,
        "text": text,
        "origin": "manual",
        "sourceTurnId": Value::Null,
        "createdAt": created_at,
        "updatedAt": now,
    }))
}

/// Starts a new thread for the agent and points the agent row at it. History
/// stays in the old thread rows; the app reads the new (empty) thread.
async fn rotate_thread(ctx: &Ctx, agent_id: &str) -> Result<(), RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT agent_json FROM projection_agents WHERE agent_id = {} LIMIT 1;",
            sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default();
    let Some(row) = rows.first() else {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    };
    let mut agent: Value = row
        .get("agent_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str(text).ok())
        .unwrap_or_else(|| json!({"id": agent_id}));
    let name = agent
        .get("name")
        .and_then(Value::as_str)
        .unwrap_or("Chat")
        .to_string();
    let thread_id = format!("openbot-thread-{}", new_uuid());
    let now = now_rfc3339_millis();
    if let Some(map) = agent.as_object_mut() {
        map.insert("threadId".to_string(), json!(thread_id));
        map.insert("updatedAt".to_string(), json!(now));
    }
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_threads \n\
           (thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence) \n\
         VALUES ({thread}, {agent}, {title}, NULL, {now}, {now}, 0);\n\
         UPDATE projection_agents SET thread_id = {thread}, updated_at = {now}, agent_json = {json} \n\
         WHERE agent_id = {agent};\n\
         COMMIT;\n",
        thread = sql_lit(&thread_id),
        agent = sql_lit(agent_id),
        title = sql_lit(&name),
        now = sql_lit(&now),
        json = sql_lit(&agent.to_string()),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: context clear failed");
        return Err(RpcError::host_error("cannot start a new chat"));
    }
    Ok(())
}

/// One reaction per message, stored in the message JSON (`reaction` key) the
/// same way the desktop projection does.
async fn set_reaction(ctx: &Ctx, message_id: &str, emoji: Option<&str>) -> Result<(), RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT message_json FROM projection_thread_messages WHERE message_id = {} LIMIT 1;",
            sql_lit(message_id)
        ),
    )
    .await
    .unwrap_or_default();
    let Some(row) = rows.first() else {
        return Err(RpcError::new("not_found", "message not found", 404));
    };
    let mut message: Value = row
        .get("message_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str(text).ok())
        .unwrap_or(Value::Null);
    let Some(map) = message.as_object_mut() else {
        return Err(RpcError::new("not_found", "message not found", 404));
    };
    map.insert(
        "reaction".to_string(),
        match emoji {
            Some(emoji) => json!({"emoji": emoji}),
            None => Value::Null,
        },
    );
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         UPDATE projection_thread_messages SET message_json = {json} WHERE message_id = {id};\n\
         COMMIT;\n",
        json = sql_lit(&message.to_string()),
        id = sql_lit(message_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: reaction write failed");
        return Err(RpcError::host_error("cannot store the reaction"));
    }
    Ok(())
}

/// Removes one message and its attachment rows.
async fn delete_message(ctx: &Ctx, message_id: &str) -> Result<(), RpcError> {
    // Attachment rows first, best-effort: an older DB may not have the table
    // and that must not block deleting the message itself.
    let _ = sqlite_exec(
        ctx,
        &format!(
            "DELETE FROM projection_attachments WHERE owner_kind = 'thread-message' AND owner_id = {id};",
            id = sql_lit(message_id)
        ),
    )
    .await;
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         DELETE FROM projection_thread_messages WHERE message_id = {id};\n\
         COMMIT;\n",
        id = sql_lit(message_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: delete message failed");
        return Err(RpcError::host_error("cannot delete the message"));
    }
    Ok(())
}

/// `GET /v1/messages/search?q=&limit=&cursor=` — `{results, total, nextCursor}`.
/// Cursor is a plain offset (`offset:<n>`), enough for the app's paging.
async fn search_messages(
    ctx: &Ctx,
    query_text: &str,
    limit: usize,
    offset: usize,
) -> Result<Value, RpcError> {
    let needle = query_text.trim();
    if needle.is_empty() {
        return Ok(json!({"results": [], "total": 0, "nextCursor": null}));
    }
    let escaped = needle
        .replace('\\', "\\\\")
        .replace('%', "\\%")
        .replace('_', "\\_");
    let sql = format!(
        "SELECT m.thread_id, m.message_id, m.author, m.status, m.created_at, m.ordinal, \
                m.message_json, a.agent_id \
         FROM projection_thread_messages m \
         JOIN projection_agents a ON a.thread_id = m.thread_id \
         WHERE json_extract(m.message_json, '$.text') LIKE {like} ESCAPE '\\' \
         ORDER BY m.created_at DESC, m.ordinal DESC LIMIT {fetch} OFFSET {offset};",
        like = sql_lit(&format!("%{escaped}%")),
        fetch = limit + 1,
        offset = offset,
    );
    let rows = sqlite_json_rows(ctx, &sql).await.unwrap_or_default();
    let mut results = Vec::new();
    for row in rows.iter().take(limit) {
        let Some((message, _)) = project_message_row(row) else {
            continue;
        };
        let agent_id = row.get("agent_id").and_then(Value::as_str).unwrap_or("");
        results.push(json!({"agentId": agent_id, "message": message}));
    }
    let next_cursor = if rows.len() > limit {
        Some(format!("offset:{}", offset + limit))
    } else {
        None
    };
    Ok(json!({
        "results": results,
        "total": offset + results.len(),
        "nextCursor": next_cursor,
    }))
}

/// Default model for a new agent: the most recently touched agent's model,
/// else whatever the ACP session already loaded.
async fn default_agent_model(ctx: &Ctx) -> String {
    let rows = sqlite_json_rows(
        ctx,
        "SELECT model FROM projection_agents WHERE model <> '' \
         ORDER BY updated_at DESC LIMIT 1;",
    )
    .await
    .unwrap_or_default();
    rows.first()
        .and_then(|row| row.get("model"))
        .and_then(Value::as_str)
        .map(str::to_string)
        .or_else(|| {
            ctx.acp
                .models()
                .get("currentModelId")
                .and_then(Value::as_str)
                .map(str::to_string)
        })
        .unwrap_or_else(|| "opencode/default".to_string())
}

/// `POST /v1/agents` — the app's "new agent" flow. Writes the thread row and
/// the agent row (projection tables only, never the mailbox store) and
/// returns the same `AgentSummary` shape the list route serves.
async fn create_agent(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let name = body
        .get("name")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|name| !name.is_empty() && name.chars().count() <= 80)
        .ok_or_else(|| invalid_request("name is required"))?
        .to_string();
    let description: String = body
        .get("description")
        .and_then(Value::as_str)
        .unwrap_or("")
        .chars()
        .take(2_000)
        .collect();
    let id = format!("agent-{}", new_uuid());
    let thread_id = format!("openbot-thread-{id}");
    let model = body
        .get("model")
        .and_then(Value::as_str)
        .filter(|model| !model.is_empty() && model.len() <= 160)
        .map(str::to_string)
        .unwrap_or_default();
    let model = if model.is_empty() {
        default_agent_model(ctx).await
    } else {
        model
    };
    let provider = body
        .get("provider")
        .and_then(Value::as_str)
        .filter(|provider| !provider.is_empty() && provider.len() <= 128)
        .map(str::to_string)
        .unwrap_or_else(|| model.split('/').next().unwrap_or("opencode").to_string());
    let effort = body
        .get("reasoningEffort")
        .and_then(Value::as_str)
        .filter(|effort| !effort.is_empty() && effort.len() <= 32)
        .unwrap_or("medium")
        .to_string();
    let seed = body
        .get("avatarSeed")
        .and_then(Value::as_str)
        .map(|seed| snapshot_avatar_seed(seed, &id))
        .unwrap_or_else(|| snapshot_avatar_seed("", &id));
    let hue = body
        .get("avatarHue")
        .map(snapshot_avatar_hue)
        .unwrap_or(Value::Null);
    let now = now_rfc3339_millis();
    let workspace = ctx.workdir.join("Agents").join(&id);
    let _ = std::fs::create_dir_all(&workspace);
    let agent = json!({
        "id": id,
        "name": name,
        "title": "",
        "description": description,
        "notifications": true,
        "provider": provider,
        "model": model,
        "reasoningEffort": effort,
        "threadId": thread_id,
        "workspacePath": workspace.to_string_lossy(),
        "preview": "",
        "updatedAt": now,
        "avatarSeed": seed,
        "avatarHue": hue,
        "avatarColor": Value::Null,
        "avatarUrl": Value::Null,
        "access": "full",
        "computerUse": true,
        "backupModels": {"automatic": true, "order": [{"provider": provider, "model": model}]},
    });
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_threads \n\
           (thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence) \n\
         VALUES ({thread}, {agent}, {title}, NULL, {now}, {now}, 0);\n\
         INSERT INTO projection_agents \n\
           (agent_id, thread_id, model, updated_at, sort_order, agent_json, last_event_sequence) \n\
         SELECT {agent}, {thread}, {model}, {now}, \n\
           COALESCE((SELECT MAX(sort_order) FROM projection_agents), -1) + 1, {json}, 0;\n\
         COMMIT;\n",
        thread = sql_lit(&thread_id),
        agent = sql_lit(&id),
        title = sql_lit(&name),
        now = sql_lit(&now),
        model = sql_lit(&model),
        json = sql_lit(&agent.to_string()),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: create agent failed");
        return Err(RpcError::host_error("cannot create the agent"));
    }
    Ok(agent)
}

/// `PATCH /v1/agents/<id>` — profile and runtime edits (name, description,
/// notifications, model/provider/effort).
async fn update_agent(ctx: &Ctx, agent_id: &str, body: &Value) -> Result<Value, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT agent_json, model FROM projection_agents WHERE agent_id = {} LIMIT 1;",
            sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default();
    let Some(row) = rows.first() else {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    };
    let mut agent: Value = row
        .get("agent_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str(text).ok())
        .unwrap_or_else(|| json!({"id": agent_id}));
    let current_model = row
        .get("model")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    let mut model = current_model.clone();
    let now = now_rfc3339_millis();
    if let Some(map) = agent.as_object_mut() {
        if let Some(name) = body
            .get("name")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|name| !name.is_empty() && name.chars().count() <= 80)
        {
            map.insert("name".to_string(), json!(name));
        }
        if let Some(description) = body.get("description").and_then(Value::as_str) {
            let description: String = description.chars().take(2_000).collect();
            map.insert("description".to_string(), json!(description));
        }
        if let Some(notifications) = body.get("notifications").and_then(Value::as_bool) {
            map.insert("notifications".to_string(), json!(notifications));
        }
        if let Some(provider) = body
            .get("provider")
            .and_then(Value::as_str)
            .filter(|provider| !provider.is_empty() && provider.len() <= 128)
        {
            map.insert("provider".to_string(), json!(provider));
        }
        if let Some(effort) = body
            .get("reasoningEffort")
            .and_then(Value::as_str)
            .filter(|effort| !effort.is_empty() && effort.len() <= 32)
        {
            map.insert("reasoningEffort".to_string(), json!(effort));
        }
        if let Some(new_model) = body
            .get("model")
            .and_then(Value::as_str)
            .filter(|value| !value.is_empty() && value.len() <= 160)
        {
            model = new_model.to_string();
            map.insert("model".to_string(), json!(new_model));
        }
        map.insert("updatedAt".to_string(), json!(now));
    }
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         UPDATE projection_agents SET model = {model}, updated_at = {now}, agent_json = {json} \n\
         WHERE agent_id = {agent};\n\
         COMMIT;\n",
        model = sql_lit(&model),
        now = sql_lit(&now),
        json = sql_lit(&agent.to_string()),
        agent = sql_lit(agent_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: update agent failed");
        return Err(RpcError::host_error("cannot update the agent"));
    }
    Ok(agent)
}

/// `model` field of one agent (`provider/model`), read from the projection.
async fn agent_model(ctx: &Ctx, agent_id: &str) -> Option<String> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT model FROM projection_agents WHERE agent_id = {} LIMIT 1;",
            sql_lit(agent_id)
        ),
    )
    .await
    .ok()?;
    rows.first()
        .and_then(|row| row.get("model"))
        .and_then(Value::as_str)
        .filter(|model| !model.is_empty())
        .map(str::to_string)
}

async fn load_agents(ctx: &Ctx) -> Result<Vec<AgentRow>, RpcError> {
    let query = "SELECT agent_id, thread_id, model, updated_at, agent_json \
                 FROM projection_agents ORDER BY sort_order ASC, agent_id ASC LIMIT 500;";
    let rows_owned = sqlite_json_rows(ctx, query).await?;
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

/// Order key shared by the conversation/page queries (the Bun
/// `ORDER_KEY_COLUMNS`): group_start, group_first, group_id, turn_rank,
/// created_at, ordinal, message_id. Nullable group columns fall back to
/// the row's own created_at/ordinal so legacy rows still order sanely.
const PAGE_ORDER_KEY: &str = "COALESCE(group_start, created_at), COALESCE(group_first, ordinal), COALESCE(group_id, ''), COALESCE(turn_rank, 0), created_at, ordinal, message_id";
/// Same key with DESC per column (a trailing DESC alone would only
/// apply to `message_id`).
const PAGE_ORDER_KEY_DESC: &str = "COALESCE(group_start, created_at) DESC, COALESCE(group_first, ordinal) DESC, COALESCE(group_id, '') DESC, COALESCE(turn_rank, 0) DESC, created_at DESC, ordinal DESC, message_id DESC";
/// Visibility filter shared by `conversation` and `conversation-page`
/// (the pre-existing MVP projection): user/assistant/agent rows with
/// non-empty text, thought-step rows excluded.
const PAGE_VISIBLE_FILTER: &str = "author IN ('user', 'assistant', 'agent') AND message_id NOT LIKE '%:thought:%' AND message_id NOT LIKE '%:thought' AND COALESCE(json_extract(message_json, '$.text'), '') <> ''";
/// Visibility filter shared by the thread read-state queries (the
/// `threads.rs` batch and `unread_from.rs`): agent-written messages with
/// non-empty text, thought rows and commentary excluded — the same
/// "unread" the Bun host counts for the sidebar badge.
const READ_VISIBLE_FILTER: &str = "author IN ('assistant', 'agent') AND message_id NOT LIKE '%:thought:%' AND message_id NOT LIKE '%:thought' AND COALESCE(json_extract(message_json, '$.text'), '') <> '' AND COALESCE(item_type, '') != 'commentary'";
const PAGE_COLUMNS: &str =
    "message_id, turn_id, author, status, created_at, ordinal, group_start, group_first, group_id, turn_rank, message_json";

/// Persists the model/provider/effort picked in the app on the agent row.
pub(super) async fn update_agent_runtime(
    ctx: &Ctx,
    agent_id: &str,
    provider: &str,
    model: &str,
    effort: Option<&str>,
) -> Result<(), RpcError> {
    let effort_sql = match effort {
        Some(effort) => format!(", '$.reasoningEffort', {}", sql_lit(effort)),
        None => String::new(),
    };
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         UPDATE projection_agents SET \n\
           model = {model},\n\
           agent_json = json_set(agent_json, '$.model', {model}, '$.provider', {provider}{effort}),\n\
           updated_at = {now}\n\
         WHERE agent_id = {agent};\n\
         COMMIT;\n",
        model = sql_lit(model),
        provider = sql_lit(provider),
        effort = effort_sql,
        now = sql_lit(&now_rfc3339()),
        agent = sql_lit(agent_id),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: agent runtime update failed");
        return Err(RpcError::host_error("cannot update the agent model"));
    }
    Ok(())
}

/// Marks the conversation read up to `through` (latest message when absent)
/// or clears the read state. Single-user host: any member id in the row works
/// for our own `conversation-reads` projection. The answer is always the
/// resulting state recomputed from the stored cursor
/// (`threads::conversation_read_state`): after marking unread the cursor is
/// gone, so every visible agent message of the thread counts as unread —
/// the old code answered `unreadCount: 0` here, which contradicted the badge
/// the app shows from the same state.
async fn mark_conversation_read(
    ctx: &Ctx,
    agent_id: &str,
    through: Option<&str>,
    read: bool,
) -> Result<Value, RpcError> {
    let Some(thread_id) = resolve_thread(ctx, agent_id).await? else {
        return Ok(empty_read_state(Value::Null));
    };
    let tid = sql_lit(&thread_id);
    if !read {
        let _ = sqlite_exec(
            ctx,
            &format!("DELETE FROM projection_thread_reads WHERE thread_id = {tid};"),
        )
        .await;
        return Ok(threads::conversation_read_state(ctx, &thread_id).await);
    }
    let through_id = match through {
        Some(id) => id.to_string(),
        None => {
            let rows = sqlite_json_rows(
                ctx,
                &format!(
                    "SELECT message_id FROM projection_thread_messages                      WHERE thread_id = {tid} ORDER BY ordinal DESC LIMIT 1;"
                ),
            )
            .await
            .unwrap_or_default();
            rows.first()
                .and_then(|row| row.get("message_id"))
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_string()
        }
    };
    let member = {
        let rows = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT COALESCE(                   (SELECT member_id FROM projection_thread_reads WHERE thread_id = {tid} LIMIT 1),                   (SELECT json_extract(message_json, '$.senderMember.id') FROM projection_thread_messages                      WHERE thread_id = {tid} AND json_extract(message_json, '$.senderMember.id') IS NOT NULL                      ORDER BY ordinal DESC LIMIT 1),                   'local') AS member;"
            ),
        )
        .await
        .unwrap_or_default();
        rows.first()
            .and_then(|row| row.get("member"))
            .and_then(Value::as_str)
            .unwrap_or("local")
            .to_string()
    };
    if through_id.is_empty() {
        return Ok(threads::conversation_read_state(ctx, &thread_id).await);
    }
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_thread_reads (thread_id, member_id, through_message_id, updated_at) \n\
         SELECT {tid}, {member}, {through}, {now} \n\
         WHERE EXISTS (SELECT 1 FROM projection_threads WHERE thread_id = {tid}) \n\
         ON CONFLICT(thread_id, member_id) DO UPDATE SET \n\
           through_message_id = excluded.through_message_id, updated_at = excluded.updated_at;\n\
         COMMIT;\n",
        tid = tid,
        member = sql_lit(&member),
        through = sql_lit(&through_id),
        now = sql_lit(&now_rfc3339()),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: conversation read write failed");
    }
    Ok(threads::conversation_read_state(ctx, &thread_id).await)
}

fn empty_read_state(through: Value) -> Value {
    json!({
        "unreadCount": 0,
        "firstUnreadMessageId": Value::Null,
        "throughMessageId": through,
    })
}

struct ThreadMeta {
    revision: u64,
    active_turn_id: Option<String>,
}

/// Thread revision/active turn from `projection_threads` — the same
/// source the Bun API uses (`readConversationRevision` =
/// `last_event_sequence`, conversation-queries.ts:294-302). Missing
/// thread row or DB failure degrades to revision 0 / no active turn.
async fn load_thread_meta(ctx: &Ctx, agent_id: &str, thread_id: &str) -> ThreadMeta {
    let query = format!(
        "SELECT last_event_sequence, active_turn_id FROM projection_threads \
         WHERE thread_id = {} AND agent_id = {} LIMIT 1;",
        sql_lit(thread_id),
        sql_lit(agent_id)
    );
    match sqlite_json_rows(ctx, &query).await {
        Ok(rows) => {
            let Some(row) = rows.first() else {
                return ThreadMeta {
                    revision: 0,
                    active_turn_id: None,
                };
            };
            ThreadMeta {
                revision: row
                    .get("last_event_sequence")
                    .and_then(Value::as_u64)
                    .unwrap_or(0),
                active_turn_id: row
                    .get("active_turn_id")
                    .and_then(Value::as_str)
                    .filter(|value| !value.is_empty() && is_identifier(value))
                    .map(str::to_string),
            }
        }
        Err(_) => ThreadMeta {
            revision: 0,
            active_turn_id: None,
        },
    }
}

/// Resolve agent -> thread id. `Ok(None)` = agent has no thread;
/// unknown agent is a 404 (mirrors `requireListedAgent`).
async fn resolve_thread(ctx: &Ctx, agent_id: &str) -> Result<Option<String>, RpcError> {
    let agents = load_agents(ctx).await?;
    let Some(agent) = agents.iter().find(|row| row.id == agent_id) else {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    };
    Ok(agent.thread_id.clone().filter(|value| !value.is_empty()))
}

/// Project one `projection_thread_messages` row to the wire message keys
/// (`id`, `text`, `createdAt`, `author`, `status`, optional `turnId`) —
/// the exact projection the pre-existing `conversation` route used, now
/// shared with `conversation-page`. Returns the message plus its
/// `replyToMessageId` (for `references` resolution), if any.
fn project_message_row(row: &Value) -> Option<(Value, Option<String>)> {
    let message_id = row.get("message_id").and_then(Value::as_str).unwrap_or("");
    if message_id.is_empty() || message_id.contains(":thought") {
        return None;
    }
    let author = match row.get("author").and_then(Value::as_str) {
        Some("user") => "user",
        Some("assistant") => "assistant",
        Some("agent") => "agent",
        _ => return None,
    };
    let parsed: Value = row
        .get("message_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str::<Value>(text).ok())
        .unwrap_or(Value::Null);
    let text = truncate_chars(
        parsed.get("text").and_then(Value::as_str).unwrap_or(""),
        50_000,
    );
    if text.is_empty() {
        return None;
    }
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
    let reply_to = parsed
        .get("replyToMessageId")
        .and_then(Value::as_str)
        .filter(|value| is_identifier(value))
        .map(str::to_string);
    Some((message, reply_to))
}

/// `GET /v1/agents/<id>/conversation` (SS4.2): the newest messages of the
/// agent thread. `revision`/`activeTurnId` now come from
/// `projection_threads` (Bun semantics) instead of the returned count, so
/// delta revisions compare coherently against the loaded snapshot.
async fn load_conversation(ctx: &Ctx, agent_id: &str) -> Result<Value, RpcError> {
    let Some(thread_id) = resolve_thread(ctx, agent_id).await? else {
        return Ok(json!({
            "botId": agent_id,
            "threadId": Value::Null,
            "activeTurnId": Value::Null,
            "revision": 0,
            "messages": [],
            "readState": empty_read_state(Value::Null),
        }));
    };
    load_conversation_for_thread(ctx, agent_id, &thread_id).await
}

/// Conversation snapshot of one specific thread of an agent (the body
/// of `load_conversation` once the thread is resolved).
async fn load_conversation_for_thread(
    ctx: &Ctx,
    agent_id: &str,
    thread_id: &str,
) -> Result<Value, RpcError> {
    let meta = load_thread_meta(ctx, agent_id, thread_id).await;
    let query = format!(
        "SELECT {PAGE_COLUMNS} FROM projection_thread_messages \
         WHERE thread_id = {} AND {PAGE_VISIBLE_FILTER} \
         ORDER BY {PAGE_ORDER_KEY_DESC} LIMIT 500;",
        sql_lit(thread_id)
    );
    let rows = sqlite_json_rows(ctx, &query).await?;

    let mut newest_first: Vec<Value> = Vec::new();
    let mut chars: usize = 0;
    for row in &rows {
        if newest_first.len() >= 100 || chars > 1_200_000 {
            break;
        }
        let Some((message, _)) = project_message_row(row) else {
            continue;
        };
        chars += message
            .get("text")
            .and_then(Value::as_str)
            .map(|t| t.chars().count())
            .unwrap_or(0);
        newest_first.push(message);
    }
    newest_first.reverse();
    let through_message_id: Value = newest_first
        .last()
        .and_then(|message| message.get("id"))
        .and_then(Value::as_str)
        .map(|id| json!(id))
        .unwrap_or(Value::Null);
    Ok(json!({
        "botId": agent_id,
        "threadId": thread_id,
        "activeTurnId": meta.active_turn_id,
        "revision": meta.revision,
        "messages": newest_first,
        "readState": empty_read_state(through_message_id),
    }))
}

enum PageAnchor {
    Latest,
    Before(String),
    Around(String),
}

/// Parse `before`/`around`/`limit` query params exactly like the Bun
/// handler (`pageAnchor`/`pageLimit`, request-helpers.ts:633-650):
/// both anchors at once is a 400, limit defaults to 50 and must be 1..=100.
fn parse_page_params(query: &[(String, String)]) -> Result<(PageAnchor, usize), RpcError> {
    let get = |key: &str| -> Option<String> {
        query
            .iter()
            .find(|(k, _)| k == key)
            .map(|(_, v)| v.clone())
            .filter(|v| !v.is_empty())
    };
    let before = get("before");
    let around = get("around");
    if before.is_some() && around.is_some() {
        return Err(invalid_request("choose one conversation page anchor"));
    }
    let anchor = match (before, around) {
        (Some(cursor), None) => PageAnchor::Before(cursor),
        (None, Some(message_id)) => PageAnchor::Around(message_id),
        _ => PageAnchor::Latest,
    };
    let limit = match get("limit") {
        None => 50,
        Some(raw) => {
            let value: usize = raw
                .parse()
                .map_err(|_| invalid_request("conversation page limit is invalid"))?;
            if !(1..=100).contains(&value) {
                return Err(invalid_request("conversation page limit is invalid"));
            }
            value
        }
    };
    Ok((anchor, limit))
}

/// SQL tuple literal of a row's effective order key, for row-value
/// comparisons `(keys) < (values)` in anchor queries.
fn row_key_tuple(row: &Value) -> String {
    let created = row.get("created_at").and_then(Value::as_str).unwrap_or("");
    let group_start = row
        .get("group_start")
        .and_then(Value::as_str)
        .filter(|v| !v.is_empty())
        .unwrap_or(created);
    let ordinal = row.get("ordinal").and_then(Value::as_i64).unwrap_or(0);
    let group_first = row
        .get("group_first")
        .and_then(Value::as_i64)
        .unwrap_or(ordinal);
    let group_id = row.get("group_id").and_then(Value::as_str).unwrap_or("");
    let turn_rank = row.get("turn_rank").and_then(Value::as_i64).unwrap_or(0);
    let message_id = row.get("message_id").and_then(Value::as_str).unwrap_or("");
    format!(
        "({}, {}, {}, {}, {}, {}, {})",
        sql_lit(group_start),
        group_first,
        sql_lit(group_id),
        turn_rank,
        sql_lit(created),
        ordinal,
        sql_lit(message_id)
    )
}

async fn fetch_message_row(
    ctx: &Ctx,
    thread_id: &str,
    message_id: &str,
) -> Result<Option<Value>, RpcError> {
    let query = format!(
        "SELECT {PAGE_COLUMNS} FROM projection_thread_messages \
         WHERE thread_id = {} AND message_id = {} LIMIT 1;",
        sql_lit(thread_id),
        sql_lit(message_id)
    );
    let rows = sqlite_json_rows(ctx, &query).await?;
    Ok(rows.into_iter().next())
}

fn empty_conversation_page(agent_id: &str, thread_id: Option<&str>, meta: &ThreadMeta) -> Value {
    json!({
        "botId": agent_id,
        "threadId": thread_id,
        "activeTurnId": meta.active_turn_id,
        "revision": meta.revision,
        "messages": [],
        "references": {},
        "pageInfo": {"hasOlder": false, "olderCursor": Value::Null},
        "readState": empty_read_state(Value::Null),
    })
}

/// `GET /v1/agents/<id>/conversation-page` (Bun
/// `route-agent-conversation.ts:56-79`): anchored page over the same
/// projection as `conversation`, plus `references` (reply targets outside
/// the page) and `pageInfo {hasOlder, olderCursor}`. The cursor issued
/// here is the oldest message id of the page; `before=<id>` returns the
/// `limit` visible messages strictly older than it. Wire keys are the
/// provider-aware conversation-page set (`botId`, `threadId`,
/// `activeTurnId`, `revision`, `messages`, `references`, `pageInfo`,
/// `readState`).
async fn load_conversation_page(
    ctx: &Ctx,
    agent_id: &str,
    query: &[(String, String)],
) -> Result<Value, RpcError> {
    let (anchor, limit) = parse_page_params(query)?;
    let Some(thread_id) = resolve_thread(ctx, agent_id).await? else {
        let meta = ThreadMeta {
            revision: 0,
            active_turn_id: None,
        };
        return Ok(empty_conversation_page(agent_id, None, &meta));
    };
    let meta = load_thread_meta(ctx, agent_id, &thread_id).await;
    let tid = sql_lit(&thread_id);

    // Raw rows in chronological order for the requested window.
    let chrono_rows: Vec<Value> = match anchor {
        PageAnchor::Latest => {
            let rows = sqlite_json_rows(
                ctx,
                &format!(
                    "SELECT {PAGE_COLUMNS} FROM projection_thread_messages \
                     WHERE thread_id = {tid} AND {PAGE_VISIBLE_FILTER} \
                     ORDER BY {PAGE_ORDER_KEY_DESC} LIMIT {};",
                    limit + 1
                ),
            )
            .await?;
            rows.into_iter().take(limit).rev().collect()
        }
        PageAnchor::Before(cursor) => {
            let Some(cursor_row) = fetch_message_row(ctx, &thread_id, &cursor).await? else {
                return Err(invalid_request("invalid conversation page cursor"));
            };
            let key = row_key_tuple(&cursor_row);
            let rows = sqlite_json_rows(
                ctx,
                &format!(
                    "SELECT {PAGE_COLUMNS} FROM projection_thread_messages \
                     WHERE thread_id = {tid} AND {PAGE_VISIBLE_FILTER} \
                     AND ({PAGE_ORDER_KEY}) < ({key}) \
                     ORDER BY {PAGE_ORDER_KEY_DESC} LIMIT {};",
                    limit + 1
                ),
            )
            .await?;
            rows.into_iter().take(limit).rev().collect()
        }
        PageAnchor::Around(message_id) => {
            let Some(anchor_row) = fetch_message_row(ctx, &thread_id, &message_id).await? else {
                return Ok(empty_conversation_page(agent_id, Some(&thread_id), &meta));
            };
            let key = row_key_tuple(&anchor_row);
            let newer = sqlite_json_rows(
                ctx,
                &format!(
                    "SELECT {PAGE_COLUMNS} FROM projection_thread_messages \
                     WHERE thread_id = {tid} AND {PAGE_VISIBLE_FILTER} \
                     AND ({PAGE_ORDER_KEY}) >= ({key}) \
                     ORDER BY {PAGE_ORDER_KEY_DESC} LIMIT {};",
                    limit + 1
                ),
            )
            .await?;
            let older = sqlite_json_rows(
                ctx,
                &format!(
                    "SELECT {PAGE_COLUMNS} FROM projection_thread_messages \
                     WHERE thread_id = {tid} AND {PAGE_VISIBLE_FILTER} \
                     AND ({PAGE_ORDER_KEY}) < ({key}) \
                     ORDER BY {PAGE_ORDER_KEY_DESC} LIMIT {};",
                    limit + 1
                ),
            )
            .await?;
            let older_take = older.len().min(limit / 2);
            let room = limit.saturating_sub(older_take);
            let mut out: Vec<Value> = older.into_iter().take(older_take).rev().collect();
            out.extend(newer.into_iter().rev().take(room));
            out
        }
    };

    // Project (same keys as `conversation`), keeping the raw row of the
    // oldest projected message for the hasOlder probe below.
    let mut projected: Vec<(Value, Value, Option<String>)> = Vec::new();
    for row in &chrono_rows {
        if let Some((message, reply_to)) = project_message_row(row) {
            projected.push((row.clone(), message, reply_to));
        }
    }
    // Frame-size guard mirroring the conversation route: drop the oldest
    // messages while the page text exceeds ~1.2 M chars.
    let mut total_chars: usize = projected
        .iter()
        .map(|(_, m, _)| {
            m.get("text")
                .and_then(Value::as_str)
                .map(|t| t.chars().count())
                .unwrap_or(0)
        })
        .sum();
    while projected.len() > 1 && total_chars > 1_200_000 {
        let (_, dropped, _) = projected.remove(0);
        total_chars = total_chars.saturating_sub(
            dropped
                .get("text")
                .and_then(Value::as_str)
                .map(|t| t.chars().count())
                .unwrap_or(0),
        );
    }

    let messages: Vec<Value> = projected.iter().map(|(_, m, _)| m.clone()).collect();
    let page_ids: Vec<String> = messages
        .iter()
        .filter_map(|m| m.get("id").and_then(Value::as_str).map(str::to_string))
        .collect();

    // references: reply targets that are not themselves on the page.
    let mut references = serde_json::Map::new();
    let mut wanted: Vec<String> = Vec::new();
    for (_, _, reply_to) in &projected {
        if let Some(target) = reply_to {
            if !page_ids.contains(target) && !wanted.contains(target) {
                wanted.push(target.clone());
            }
        }
    }
    if !wanted.is_empty() {
        let list = wanted
            .iter()
            .map(|id| sql_lit(id))
            .collect::<Vec<_>>()
            .join(", ");
        if let Ok(rows) = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT {PAGE_COLUMNS} FROM projection_thread_messages \
                 WHERE thread_id = {tid} AND {PAGE_VISIBLE_FILTER} \
                 AND message_id IN ({list});"
            ),
        )
        .await
        {
            for row in &rows {
                if let Some((message, _)) = project_message_row(row) {
                    if let Some(id) = message.get("id").and_then(Value::as_str) {
                        references.insert(id.to_string(), message);
                    }
                }
            }
        }
    }

    // pageInfo: is there any visible message older than the page start?
    let mut has_older = false;
    let mut older_cursor: Value = Value::Null;
    if let Some((oldest_raw, oldest_message, _)) = projected.first() {
        let key = row_key_tuple(oldest_raw);
        if let Ok(rows) = sqlite_json_rows(
            ctx,
            &format!(
                "SELECT 1 AS one FROM projection_thread_messages \
                 WHERE thread_id = {tid} AND {PAGE_VISIBLE_FILTER} \
                 AND ({PAGE_ORDER_KEY}) < ({key}) LIMIT 1;"
            ),
        )
        .await
        {
            has_older = !rows.is_empty();
        }
        if has_older {
            older_cursor = oldest_message
                .get("id")
                .and_then(Value::as_str)
                .map(|id| json!(id))
                .unwrap_or(Value::Null);
        }
    }

    let through: Value = messages
        .last()
        .and_then(|m| m.get("id"))
        .and_then(Value::as_str)
        .map(|id| json!(id))
        .unwrap_or(Value::Null);
    Ok(json!({
        "botId": agent_id,
        "threadId": thread_id,
        "activeTurnId": meta.active_turn_id,
        "revision": meta.revision,
        "messages": messages,
        "references": Value::Object(references),
        "pageInfo": {"hasOlder": has_older, "olderCursor": older_cursor},
        "readState": empty_read_state(through),
    }))
}

// ---------------------------------------------------------------------------
// UI-state routes (sidebar folders, hidden agents, colours, pins and
// notification levels). The Bun host keeps these in separate userData JSON
// stores (`openbot-sidebar-layout-v1.json`, `openbot-agent-notification-
// levels-v1.json`, `openbot-sidebar-pins-v1.json` — application-services.ts
// :606-628, wired at :1479/:1669/:1675) and colours/hidden flags on the
// agent record. Writing SQLite projection rows from here could corrupt the
// Bun-owned projections, so this host mirrors the same snapshots in one own
// file (`openbot-rust-ui-state.json` in the Ctx user_data dir, atomic
// tmp+rename write, mode 600) with lazy load/save. Wire shapes follow the
// optional-route codecs in `packages/contracts/src/team-protocol/`
// (sidebar-folders-v1.ts, agent-hidden-v1.ts, agent-colors-v1.ts,
// sidebar-pins-v1.ts, agent-notification-levels-v1.ts) and the Bun route
// modules under `src/main/team-api/route-*.ts` (POST reads, /set mutations).

const UI_STATE_FILE: &str = "openbot-rust-ui-state.json";
/// Cap shared by the hidden/colours/pins/levels codecs (1000 entries).
const UI_STATE_LIST_CAP: usize = 1000;
const NOTIFICATION_LEVELS: [&str; 3] = ["all", "needs-me", "nothing"];

pub(super) fn invalid_request(message: &str) -> RpcError {
    RpcError::new("invalid_request", message, 400)
}

fn epoch_secs() -> u64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|dur| dur.as_secs())
        .unwrap_or(0)
}

fn ui_state_path(ctx: &Ctx) -> PathBuf {
    let dir = if ctx.user_data.is_file() {
        ctx.user_data
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or_else(|| ctx.user_data.clone())
    } else {
        ctx.user_data.clone()
    };
    dir.join(UI_STATE_FILE)
}

fn default_ui_state() -> Value {
    json!({
        "version": 1,
        "hiddenAgents": [],
        "agentColors": [],
        "notificationLevels": {"server": null, "agents": []},
        "sidebarPins": {"items": [], "folderItems": [], "updatedAt": null},
        "sidebarLayout": {
            "revision": 0,
            "sections": [],
            "order": ["people", "unassigned"],
            "agentAssignments": {},
            "agentOrder": [],
        },
    })
}

/// Lazy load: missing/corrupt file yields defaults (never an error, so a
/// damaged mirror cannot wedge the polling routes). Unknown keys are kept.
fn load_ui_state(ctx: &Ctx) -> Value {
    let path = ui_state_path(ctx);
    let text = match std::fs::read_to_string(&path) {
        Ok(text) => text,
        Err(_) => return default_ui_state(),
    };
    match serde_json::from_str::<Value>(&text) {
        Ok(value) if value.is_object() => {
            let mut state = default_ui_state();
            if let (Some(dst), Some(src)) = (state.as_object_mut(), value.as_object()) {
                for (key, val) in src {
                    dst.insert(key.clone(), val.clone());
                }
            }
            state
        }
        _ => {
            eprintln!("rpc: ui state unreadable; using defaults");
            default_ui_state()
        }
    }
}

/// Atomic save: write a 0600 temp file in the same directory, fsync, rename.
fn save_ui_state(ctx: &Ctx, state: &Value) -> Result<(), RpcError> {
    let path = ui_state_path(ctx);
    let tmp = path.with_extension("json.tmp");
    let text =
        serde_json::to_string(state).map_err(|_| RpcError::host_error("ui state unavailable"))?;
    let _ = std::fs::remove_file(&tmp);
    let write_result = (|| -> std::io::Result<()> {
        let mut opts = std::fs::OpenOptions::new();
        opts.write(true).create(true).truncate(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            opts.mode(0o600);
        }
        let mut file = opts.open(&tmp)?;
        use std::io::Write;
        file.write_all(text.as_bytes())?;
        file.sync_all()?;
        Ok(())
    })();
    if write_result.is_err() {
        eprintln!("rpc: ui state save failed");
        return Err(RpcError::host_error("ui state unavailable"));
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = std::fs::set_permissions(&tmp, std::fs::Permissions::from_mode(0o600));
    }
    std::fs::rename(&tmp, &path).map_err(|_| {
        eprintln!("rpc: ui state save failed");
        RpcError::host_error("ui state unavailable")
    })
}

// ---- agent session settings (agent-session-settings-v1) --------------------
//
// The Bun host reads the ACP `configOptions` of the live session, persists a
// per-agent override on `set`, applies it with `session/set_config_option`
// and drops the override on `reset` (backend/agent/session-settings.ts). This
// host keeps the same contract: options come from the cached ACP snapshot
// (`Acp::config_options`), overrides live in
// `<userData>/settings/session-settings.json` (atomic tmp+rename, 0600;
// corrupt/missing yields `{}`), and `set` applies through
// `Acp::set_config_option`. The codec (`agent-session-settings-v1.ts`) caps
// overrides at 64 entries and option lists at 64.

fn session_settings_path(ctx: &Ctx) -> PathBuf {
    let dir = if ctx.user_data.is_file() {
        ctx.user_data
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or_else(|| ctx.user_data.clone())
    } else {
        ctx.user_data.clone()
    };
    dir.join("settings").join("session-settings.json")
}

/// All persisted overrides: `{agentId: {settingId: bool|string}}`. A missing
/// or corrupt file reads as empty (never an error, mirroring `load_ui_state`).
fn load_session_setting_overrides(ctx: &Ctx) -> serde_json::Map<String, Value> {
    let text = match std::fs::read_to_string(session_settings_path(ctx)) {
        Ok(text) => text,
        Err(_) => return serde_json::Map::new(),
    };
    match serde_json::from_str::<Value>(&text) {
        Ok(Value::Object(map)) => map,
        _ => serde_json::Map::new(),
    }
}

/// Atomic save (tmp+rename in the same dir, 0600), like `save_ui_state`.
fn save_session_setting_overrides(
    ctx: &Ctx,
    overrides: &serde_json::Map<String, Value>,
) -> Result<(), RpcError> {
    let path = session_settings_path(ctx);
    if let Some(parent) = path.parent() {
        let _ = std::fs::create_dir_all(parent);
    }
    let tmp = path.with_extension("json.tmp");
    let text = serde_json::to_string(&Value::Object(overrides.clone()))
        .map_err(|_| RpcError::host_error("session settings unavailable"))?;
    let _ = std::fs::remove_file(&tmp);
    let write_result = (|| -> std::io::Result<()> {
        let mut opts = std::fs::OpenOptions::new();
        opts.write(true).create(true).truncate(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            opts.mode(0o600);
        }
        let mut file = opts.open(&tmp)?;
        use std::io::Write;
        file.write_all(text.as_bytes())?;
        file.sync_all()?;
        Ok(())
    })();
    if write_result.is_err() {
        eprintln!("rpc: session settings save failed");
        return Err(RpcError::host_error("session settings unavailable"));
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = std::fs::set_permissions(&tmp, std::fs::Permissions::from_mode(0o600));
    }
    std::fs::rename(&tmp, &path).map_err(|_| {
        eprintln!("rpc: session settings save failed");
        RpcError::host_error("session settings unavailable")
    })
}

/// The persisted overrides of one agent (empty object when none).
fn agent_session_setting_overrides(ctx: &Ctx, agent_id: &str) -> Value {
    load_session_setting_overrides(ctx)
        .get(agent_id)
        .cloned()
        .filter(|value| value.is_object())
        .unwrap_or_else(|| json!({}))
}

/// The `agentId` of a session-settings request: required codec identifier,
/// and the agent must exist in the projection (404 otherwise, Bun parity).
async fn session_settings_agent_id(ctx: &Ctx, body: &Value) -> Result<String, RpcError> {
    let agent_id = body
        .get("agentId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .ok_or_else(|| invalid_request("agentId is required"))?
        .to_string();
    if !agent_exists(ctx, &agent_id).await {
        return Err(RpcError::new("agent_not_found", "agent not found", 404));
    }
    Ok(agent_id)
}

/// The `settingId` of a set/reset request (codec: non-empty, <= 256 chars).
fn session_setting_id(body: &Value) -> Result<String, RpcError> {
    body.get("settingId")
        .and_then(Value::as_str)
        .filter(|id| !id.is_empty() && id.chars().count() <= 256)
        .map(str::to_string)
        .ok_or_else(|| invalid_request("settingId is invalid"))
}

/// The response body shared by read/set/reset:
/// `{agentId, providerIdentity, pending, overrides, options}`.
async fn session_settings_body(ctx: &Ctx, agent_id: &str) -> Value {
    let overrides = agent_session_setting_overrides(ctx, agent_id);
    let mut options = crate::acp::session_settings_snapshot(&ctx.acp.config_options());
    if options.is_empty() {
        // No live ACP session yet (agent not started): return the persisted
        // overrides as a boolean-free empty surface instead of erroring, so
        // the settings screen renders with whatever was saved locally.
        options = Vec::new();
    }
    let pending = overrides.as_object().map(|map| {
        map.iter().any(|(id, value)| {
            options
                .iter()
                .find(|option| option.get("id").and_then(Value::as_str) == Some(id.as_str()))
                .and_then(|option| option.get("currentValue"))
                .map(|current| current != value)
                .unwrap_or(true)
        })
    });
    json!({
        "agentId": agent_id,
        "providerIdentity": session_settings_provider_identity(ctx, agent_id).await,
        "pending": pending.unwrap_or(false),
        "overrides": overrides,
        "options": options,
    })
}

/// `acp:<customAgentId>` for acp-provider agents, else the provider — the
/// same identity the Bun `sessionSettingsIdentity` derives. This host runs a
/// single ACP agent, so anything not explicitly another provider is `acp:`.
async fn session_settings_provider_identity(ctx: &Ctx, agent_id: &str) -> String {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT model FROM projection_agents WHERE agent_id = {agent} LIMIT 1;",
            agent = sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default();
    let model = rows
        .first()
        .and_then(|row| row.get("model"))
        .and_then(Value::as_str)
        .unwrap_or("");
    let provider = model.split('/').next().unwrap_or("");
    if provider.is_empty() || provider == "acp" {
        let custom = model.split('/').nth(1).unwrap_or("");
        format!("acp:{custom}")
    } else {
        provider.to_string()
    }
}

/// Validate + persist + apply one override. Unknown setting → 400 (Bun
/// `sessionSettingUnavailable`); wrong-typed/out-of-list value → 400 (Bun
/// `sessionSettingInvalid`). Applying goes through the ACP
/// `session/set_config_option`; a transport failure keeps the persisted
/// override (it re-applies on the next session, `pending` stays true).
async fn set_session_setting(
    ctx: &Ctx,
    agent_id: &str,
    setting_id: &str,
    value: &Value,
) -> Result<(), RpcError> {
    let options = crate::acp::session_settings_snapshot(&ctx.acp.config_options());
    let option = options
        .iter()
        .find(|candidate| candidate.get("id").and_then(Value::as_str) == Some(setting_id));
    let Some(option) = option else {
        return Err(invalid_request("session setting is unavailable"));
    };
    let valid = match option.get("type").and_then(Value::as_str) {
        Some("boolean") => value.is_boolean(),
        Some("select") => value
            .as_str()
            .map(|text| {
                option
                    .get("options")
                    .and_then(Value::as_array)
                    .map(|choices| {
                        choices
                            .iter()
                            .any(|c| c.get("value").and_then(Value::as_str) == Some(text))
                    })
                    .unwrap_or(false)
            })
            .unwrap_or(false),
        _ => false,
    };
    if !valid {
        return Err(invalid_request("session setting value is invalid"));
    }
    let mut all = load_session_setting_overrides(ctx);
    let mut mine = all
        .get(agent_id)
        .and_then(Value::as_object)
        .cloned()
        .unwrap_or_default();
    if mine.len() >= 64 && !mine.contains_key(setting_id) {
        return Err(invalid_request("session setting overrides are full"));
    }
    mine.insert(setting_id.to_string(), value.clone());
    all.insert(agent_id.to_string(), Value::Object(mine));
    save_session_setting_overrides(ctx, &all)?;
    let cwd = ctx.workdir.to_string_lossy().to_string();
    if let Err(error) = ctx.acp.set_config_option(setting_id, value, &cwd).await {
        eprintln!("rpc: session setting {setting_id} not applied live: {error}");
    }
    Ok(())
}

/// Drop one override. Unknown setting ids are a no-op success (Bun deletes
/// unconditionally); the response re-reads the snapshot so `currentValue`
/// falls back to the session default on the next `read`.
async fn reset_session_setting(
    ctx: &Ctx,
    agent_id: &str,
    setting_id: &str,
) -> Result<(), RpcError> {
    let mut all = load_session_setting_overrides(ctx);
    let mut mine = all
        .get(agent_id)
        .and_then(Value::as_object)
        .cloned()
        .unwrap_or_default();
    mine.remove(setting_id);
    if mine.is_empty() {
        all.remove(agent_id);
    } else {
        all.insert(agent_id.to_string(), Value::Object(mine));
    }
    save_session_setting_overrides(ctx, &all)
}

/// Codec identifier: non-empty, <= 128 chars, no whitespace/control chars.
fn valid_state_id(value: &str) -> bool {
    !value.is_empty()
        && value.chars().count() <= 128
        && value.chars().all(|c| !c.is_control() && !c.is_whitespace())
}

fn body_id(body: &Value, key: &str) -> Option<String> {
    let value = body.get(key)?.as_str()?;
    if valid_state_id(value) {
        Some(value.to_string())
    } else {
        None
    }
}

/// Nullable identifier field: missing or null -> `Some(None)`.
fn body_nullable_id(body: &Value, key: &str) -> Option<Option<String>> {
    match body.get(key) {
        None | Some(Value::Null) => Some(None),
        Some(Value::String(value)) if valid_state_id(value) => Some(Some(value.clone())),
        _ => None,
    }
}

/// `#rrggbb` lowercase hex (agent-colors-v1.ts COLOR_PATTERN).
fn valid_color(value: &str) -> bool {
    value.len() == 7
        && value.starts_with('#')
        && value[1..]
            .chars()
            .all(|c| c.is_ascii_digit() || ('a'..='f').contains(&c))
}

fn valid_level(value: &str) -> bool {
    NOTIFICATION_LEVELS.contains(&value)
}

fn state_array_mut<'a>(state: &'a mut Value, key: &str) -> Option<&'a mut Vec<Value>> {
    let map = state.as_object_mut()?;
    let entry = map
        .entry(key.to_string())
        .or_insert_with(|| Value::Array(Vec::new()));
    if !entry.is_array() {
        *entry = Value::Array(Vec::new());
    }
    entry.as_array_mut()
}

fn state_hidden_snapshot(state: &Value) -> Value {
    let agents = state
        .get("hiddenAgents")
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .take(UI_STATE_LIST_CAP)
                .filter_map(|entry| {
                    let agent_id = entry
                        .get("agentId")
                        .and_then(Value::as_str)
                        .filter(|s| valid_state_id(s))?;
                    let hidden_at = entry
                        .get("hiddenAt")
                        .and_then(Value::as_str)
                        .filter(|s| !s.is_empty() && s.chars().count() <= 64)?;
                    Some(json!({
                        "agentId": agent_id,
                        "hiddenAt": truncate_chars(hidden_at, 64),
                    }))
                })
                .collect::<Vec<Value>>()
        })
        .unwrap_or_default();
    json!({"agents": agents})
}

fn state_colors_snapshot(state: &Value) -> Value {
    let agents = state
        .get("agentColors")
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .take(UI_STATE_LIST_CAP)
                .filter_map(|entry| {
                    let agent_id = entry
                        .get("agentId")
                        .and_then(Value::as_str)
                        .filter(|s| valid_state_id(s))?;
                    let color = entry
                        .get("color")
                        .and_then(Value::as_str)
                        .filter(|s| valid_color(s))?;
                    Some(json!({"agentId": agent_id, "color": color}))
                })
                .collect::<Vec<Value>>()
        })
        .unwrap_or_default();
    json!({"agents": agents})
}

fn state_levels_snapshot(state: &Value) -> Value {
    let levels = state.get("notificationLevels");
    let server: Value = match levels.and_then(|l| l.get("server")) {
        Some(Value::String(s)) if valid_level(s) => json!(s),
        _ => Value::Null,
    };
    let agents = levels
        .and_then(|l| l.get("agents"))
        .and_then(Value::as_array)
        .map(|list| {
            list.iter()
                .take(UI_STATE_LIST_CAP)
                .filter_map(|entry| {
                    let agent_id = entry
                        .get("agentId")
                        .and_then(Value::as_str)
                        .filter(|s| valid_state_id(s))?;
                    let level = entry
                        .get("level")
                        .and_then(Value::as_str)
                        .filter(|s| valid_level(s))?;
                    Some(json!({"agentId": agent_id, "level": level}))
                })
                .collect::<Vec<Value>>()
        })
        .unwrap_or_default();
    json!({"server": server, "agents": agents})
}

fn sanitize_pins(list: &[Value]) -> Vec<Value> {
    list.iter()
        .take(UI_STATE_LIST_CAP)
        .filter_map(|entry| {
            let kind = entry
                .get("kind")
                .and_then(Value::as_str)
                .filter(|k| *k == "agent" || *k == "channel")?;
            let id = entry
                .get("id")
                .and_then(Value::as_str)
                .filter(|s| valid_state_id(s))?;
            Some(json!({"kind": kind, "id": id}))
        })
        .collect()
}

/// Strict pin-list parse for requests: every entry must be valid.
fn parse_pins_value(value: &Value) -> Option<Vec<Value>> {
    let list = value.as_array()?;
    if list.len() > UI_STATE_LIST_CAP {
        return None;
    }
    let mut out = Vec::with_capacity(list.len());
    for entry in list {
        let kind = entry.get("kind").and_then(Value::as_str)?;
        if kind != "agent" && kind != "channel" {
            return None;
        }
        let id = entry
            .get("id")
            .and_then(Value::as_str)
            .filter(|s| valid_state_id(s))?;
        out.push(json!({"kind": kind, "id": id}));
    }
    Some(out)
}

fn state_pins_snapshot(state: &Value) -> Value {
    let pins = state.get("sidebarPins");
    let items = pins
        .and_then(|p| p.get("items"))
        .and_then(Value::as_array)
        .map(|list| sanitize_pins(list))
        .unwrap_or_default();
    let folder_items = pins
        .and_then(|p| p.get("folderItems"))
        .and_then(Value::as_array)
        .map(|list| sanitize_pins(list))
        .unwrap_or_default();
    let updated_at: Value = match pins.and_then(|p| p.get("updatedAt")) {
        Some(Value::String(s)) if !s.is_empty() && s.chars().count() <= 64 => {
            json!(truncate_chars(s, 64))
        }
        _ => Value::Null,
    };
    json!({"items": items, "folderItems": folder_items, "updatedAt": updated_at})
}

/// Sanitized sidebar layout parts: (sections, order, assignments, agentOrder, revision).
// Tuple mirrors the sidebar wire shape; naming it would add indirection.
#[allow(clippy::type_complexity)]
fn layout_parts(
    layout: Option<&Value>,
) -> (
    Vec<Value>,
    Vec<String>,
    serde_json::Map<String, Value>,
    Vec<String>,
    u64,
) {
    let fallback = Value::Null;
    let layout = layout.unwrap_or(&fallback);
    let mut sections = Vec::new();
    if let Some(list) = layout.get("sections").and_then(Value::as_array) {
        for section in list.iter().take(100) {
            let Some(id) = section
                .get("id")
                .and_then(Value::as_str)
                .filter(|s| valid_state_id(s))
            else {
                continue;
            };
            let Some(name) = section
                .get("name")
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty() && s.chars().count() <= 40)
            else {
                continue;
            };
            if sections
                .iter()
                .any(|s: &Value| s.get("id").and_then(Value::as_str) == Some(id))
            {
                continue;
            }
            let mut cleaned = json!({"id": id, "name": truncate_chars(name, 40)});
            if let Some(parent) = section
                .get("parentId")
                .and_then(Value::as_str)
                .filter(|s| valid_state_id(s))
            {
                cleaned["parentId"] = json!(parent);
            }
            sections.push(cleaned);
        }
    }
    let read_ids = |key: &str| -> Vec<String> {
        layout
            .get(key)
            .and_then(Value::as_array)
            .map(|list| {
                list.iter()
                    .take(10_000)
                    .filter_map(|v| v.as_str().filter(|s| valid_state_id(s)).map(str::to_string))
                    .collect()
            })
            .unwrap_or_default()
    };
    let mut assignments = serde_json::Map::new();
    if let Some(map) = layout.get("agentAssignments").and_then(Value::as_object) {
        for (agent_id, section_id) in map.iter().take(10_000) {
            if valid_state_id(agent_id) {
                if let Some(sec) = section_id.as_str().filter(|s| valid_state_id(s)) {
                    assignments.insert(agent_id.clone(), json!(sec));
                }
            }
        }
    }
    let revision = layout.get("revision").and_then(Value::as_u64).unwrap_or(0);
    // The app validator requires a complete section order: the built-in
    // people/unassigned plus every section id, exactly once.
    let raw_order = read_ids("order");
    let mut order: Vec<String> = Vec::new();
    let push_complete = |id: &String, out: &mut Vec<String>| {
        let known = id == "people"
            || id == "unassigned"
            || sections
                .iter()
                .any(|s| s.get("id").and_then(Value::as_str) == Some(id.as_str()));
        if known && !out.contains(id) {
            out.push(id.clone());
        }
    };
    for id in raw_order.iter() {
        push_complete(id, &mut order);
    }
    for id in ["people".to_string(), "unassigned".to_string()] {
        push_complete(&id, &mut order);
    }
    for section in &sections {
        if let Some(id) = section
            .get("id")
            .and_then(Value::as_str)
            .map(str::to_string)
        {
            push_complete(&id, &mut order);
        }
    }
    let mut agent_order: Vec<String> = Vec::new();
    for id in read_ids("agentOrder") {
        if !agent_order.contains(&id) {
            agent_order.push(id);
        }
    }
    (sections, order, assignments, agent_order, revision)
}

fn build_layout_value(
    revision: u64,
    sections: &[Value],
    order: &[String],
    assignments: &serde_json::Map<String, Value>,
    agent_order: &[String],
) -> Value {
    json!({
        "revision": revision,
        "sections": sections,
        "order": order,
        "agentAssignments": Value::Object(assignments.clone()),
        "agentOrder": agent_order,
    })
}

fn state_layout_snapshot(state: &Value) -> Value {
    let (sections, order, assignments, agent_order, revision) =
        layout_parts(state.get("sidebarLayout"));
    build_layout_value(revision, &sections, &order, &assignments, &agent_order)
}

fn route_hidden_set(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(agent_id) = body_id(body, "agentId") else {
        return Err(invalid_request("agentId is required"));
    };
    let Some(hidden) = body.get("hidden").and_then(Value::as_bool) else {
        return Err(invalid_request("hidden is required"));
    };
    let mut state = load_ui_state(ctx);
    {
        let Some(list) = state_array_mut(&mut state, "hiddenAgents") else {
            return Err(RpcError::host_error("ui state unavailable"));
        };
        if hidden {
            let known = list
                .iter()
                .any(|e| e.get("agentId").and_then(Value::as_str) == Some(agent_id.as_str()));
            if !known {
                if list.len() >= UI_STATE_LIST_CAP {
                    return Err(invalid_request("hidden agents limit reached"));
                }
                list.push(json!({"agentId": agent_id, "hiddenAt": now_rfc3339()}));
            }
        } else {
            list.retain(|e| e.get("agentId").and_then(Value::as_str) != Some(agent_id.as_str()));
        }
    }
    save_ui_state(ctx, &state)?;
    Ok(state_hidden_snapshot(&state))
}

fn route_color_set(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(agent_id) = body_id(body, "agentId") else {
        return Err(invalid_request("agentId is required"));
    };
    let color: Option<String> = match body.get("color") {
        None | Some(Value::Null) => None,
        Some(Value::String(s)) if valid_color(s) => Some(s.clone()),
        _ => return Err(invalid_request("color is invalid")),
    };
    let mut state = load_ui_state(ctx);
    {
        let Some(list) = state_array_mut(&mut state, "agentColors") else {
            return Err(RpcError::host_error("ui state unavailable"));
        };
        list.retain(|e| e.get("agentId").and_then(Value::as_str) != Some(agent_id.as_str()));
        if let Some(color) = color {
            if list.len() >= UI_STATE_LIST_CAP {
                return Err(invalid_request("agent colors limit reached"));
            }
            list.push(json!({"agentId": agent_id, "color": color}));
        }
    }
    save_ui_state(ctx, &state)?;
    Ok(state_colors_snapshot(&state))
}

fn notification_agents_mut(state: &mut Value) -> Option<&mut Vec<Value>> {
    let map = state.as_object_mut()?;
    let entry = map
        .entry("notificationLevels".to_string())
        .or_insert_with(|| json!({"server": null, "agents": []}));
    if !entry.is_object() {
        *entry = json!({"server": null, "agents": []});
    }
    let levels = entry.as_object_mut()?;
    let agents = levels
        .entry("agents".to_string())
        .or_insert_with(|| Value::Array(Vec::new()));
    if !agents.is_array() {
        *agents = Value::Array(Vec::new());
    }
    agents.as_array_mut()
}

/// Nullable level field: missing/null -> `Some(None)`.
fn body_nullable_level(body: &Value, key: &str) -> Option<Option<String>> {
    match body.get(key) {
        None | Some(Value::Null) => Some(None),
        Some(Value::String(s)) if valid_level(s) => Some(Some(s.clone())),
        _ => None,
    }
}

fn route_level_set(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(agent_id) = body_id(body, "agentId") else {
        return Err(invalid_request("agentId is required"));
    };
    let Some(level) = body_nullable_level(body, "level") else {
        return Err(invalid_request("level is invalid"));
    };
    let mut state = load_ui_state(ctx);
    {
        let Some(list) = notification_agents_mut(&mut state) else {
            return Err(RpcError::host_error("ui state unavailable"));
        };
        list.retain(|e| e.get("agentId").and_then(Value::as_str) != Some(agent_id.as_str()));
        if let Some(level) = level {
            if list.len() >= UI_STATE_LIST_CAP {
                return Err(invalid_request("notification levels limit reached"));
            }
            list.push(json!({"agentId": agent_id, "level": level}));
        }
    }
    save_ui_state(ctx, &state)?;
    Ok(state_levels_snapshot(&state))
}

fn route_level_server(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(level) = body_nullable_level(body, "level") else {
        return Err(invalid_request("level is invalid"));
    };
    let mut state = load_ui_state(ctx);
    {
        let Some(map) = state.as_object_mut() else {
            return Err(RpcError::host_error("ui state unavailable"));
        };
        let entry = map
            .entry("notificationLevels".to_string())
            .or_insert_with(|| json!({"server": null, "agents": []}));
        if !entry.is_object() {
            *entry = json!({"server": null, "agents": []});
        }
        if let Some(levels) = entry.as_object_mut() {
            levels.insert(
                "server".to_string(),
                match level {
                    Some(level) => json!(level),
                    None => Value::Null,
                },
            );
        }
    }
    save_ui_state(ctx, &state)?;
    Ok(state_levels_snapshot(&state))
}

fn route_pins_set(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(items) = body.get("items").and_then(parse_pins_value) else {
        return Err(invalid_request("items is invalid"));
    };
    let folder_items: Option<Vec<Value>> = match body.get("folderItems") {
        None => None,
        Some(value) => {
            Some(parse_pins_value(value).ok_or_else(|| invalid_request("folderItems is invalid"))?)
        }
    };
    let mut state = load_ui_state(ctx);
    {
        let Some(map) = state.as_object_mut() else {
            return Err(RpcError::host_error("ui state unavailable"));
        };
        let entry = map
            .entry("sidebarPins".to_string())
            .or_insert_with(|| json!({"items": [], "folderItems": [], "updatedAt": null}));
        if !entry.is_object() {
            *entry = json!({"items": [], "folderItems": [], "updatedAt": null});
        }
        if let Some(pins) = entry.as_object_mut() {
            pins.insert("items".to_string(), Value::Array(items));
            if let Some(folder_items) = folder_items {
                pins.insert("folderItems".to_string(), Value::Array(folder_items));
            }
            pins.insert("updatedAt".to_string(), json!(now_rfc3339()));
        }
    }
    save_ui_state(ctx, &state)?;
    Ok(state_pins_snapshot(&state))
}

/// Sidebar folder actions (`sidebar-folders/actions`). Minimal semantics:
/// sections/order/assignments/agentOrder are maintained as plain lists;
/// `revision` increments once per successful action.
fn route_sidebar_action(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let Some(kind) = body.get("type").and_then(Value::as_str) else {
        return Err(invalid_request("type is required"));
    };
    let kind = kind.to_string();
    let mut state = load_ui_state(ctx);
    let layout_in = state.get("sidebarLayout").cloned().unwrap_or(Value::Null);
    let (mut sections, mut order, mut assignments, mut agent_order, revision) =
        layout_parts(Some(&layout_in));
    let next_revision = revision.saturating_add(1);
    let folder_name = |b: &Value| -> Option<String> {
        b.get("name")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty() && s.chars().count() <= 40)
            .map(|s| truncate_chars(s, 40))
    };
    let section_index = |sections: &[Value], id: &str| -> Option<usize> {
        sections
            .iter()
            .position(|s| s.get("id").and_then(Value::as_str) == Some(id))
    };

    match kind.as_str() {
        "create" => {
            let Some(name) = folder_name(body) else {
                return Err(invalid_request("name is invalid"));
            };
            if sections.len() >= 100 {
                return Err(invalid_request("sidebar sections limit reached"));
            }
            let parent = body_nullable_id(body, "parentId")
                .ok_or_else(|| invalid_request("parentId is invalid"))?;
            if let Some(parent_id) = &parent {
                if section_index(&sections, parent_id).is_none() {
                    return Err(invalid_request("parent section not found"));
                }
            }
            let agent = body_nullable_id(body, "agentId")
                .ok_or_else(|| invalid_request("agentId is invalid"))?;
            let base = format!("folder-{}-{}", epoch_secs(), next_revision);
            let mut id = base.clone();
            let mut suffix = 2u64;
            while section_index(&sections, &id).is_some() {
                id = format!("{base}-{suffix}");
                suffix = suffix.saturating_add(1);
            }
            let mut section = json!({"id": id, "name": name});
            if let Some(parent_id) = parent {
                section["parentId"] = json!(parent_id);
            }
            sections.push(section);
            order.push(id.clone());
            if let Some(agent_id) = agent {
                assignments.insert(agent_id.clone(), json!(id));
                if !agent_order.contains(&agent_id) {
                    agent_order.push(agent_id);
                }
            }
        }
        "rename" => {
            let Some(section_id) = body_id(body, "sectionId") else {
                return Err(invalid_request("sectionId is required"));
            };
            let Some(name) = folder_name(body) else {
                return Err(invalid_request("name is invalid"));
            };
            let Some(section) = sections
                .iter_mut()
                .find(|s| s.get("id").and_then(Value::as_str) == Some(section_id.as_str()))
            else {
                return Err(invalid_request("section not found"));
            };
            section["name"] = json!(name);
        }
        "delete" => {
            let Some(section_id) = body_id(body, "sectionId") else {
                return Err(invalid_request("sectionId is required"));
            };
            if section_index(&sections, &section_id).is_none() {
                return Err(invalid_request("section not found"));
            }
            sections.retain(|s| s.get("id").and_then(Value::as_str) != Some(section_id.as_str()));
            for section in sections.iter_mut() {
                if section.get("parentId").and_then(Value::as_str) == Some(section_id.as_str()) {
                    if let Some(map) = section.as_object_mut() {
                        map.remove("parentId");
                    }
                }
            }
            order.retain(|id| id != &section_id);
            let stale: Vec<String> = assignments
                .iter()
                .filter(|(_, v)| v.as_str() == Some(section_id.as_str()))
                .map(|(k, _)| k.clone())
                .collect();
            for key in stale {
                assignments.remove(&key);
            }
        }
        "move" => {
            let Some(section_id) = body_id(body, "sectionId") else {
                return Err(invalid_request("sectionId is required"));
            };
            let direction = body
                .get("direction")
                .and_then(Value::as_str)
                .filter(|d| *d == "up" || *d == "down")
                .ok_or_else(|| invalid_request("direction is invalid"))?;
            let steps = body.get("steps").and_then(Value::as_u64).unwrap_or(1);
            if !(1..=102).contains(&steps) {
                return Err(invalid_request("steps is invalid"));
            }
            let Some(pos) = order.iter().position(|id| id == &section_id) else {
                return Err(invalid_request("section not found"));
            };
            let last = order.len() - 1;
            let target = if direction == "up" {
                pos.saturating_sub(steps as usize)
            } else {
                pos.saturating_add(steps as usize).min(last)
            };
            let id = order.remove(pos);
            order.insert(target, id);
        }
        "assign" => {
            let Some(agent_id) = body_id(body, "agentId") else {
                return Err(invalid_request("agentId is required"));
            };
            let section = body_nullable_id(body, "sectionId")
                .ok_or_else(|| invalid_request("sectionId is invalid"))?;
            match section {
                Some(section_id) => {
                    if section_index(&sections, &section_id).is_none() {
                        return Err(invalid_request("section not found"));
                    }
                    assignments.insert(agent_id.clone(), json!(section_id));
                }
                None => {
                    assignments.remove(&agent_id);
                }
            }
            if !agent_order.contains(&agent_id) {
                agent_order.push(agent_id);
            }
        }
        "move-agent" => {
            let Some(agent_id) = body_id(body, "agentId") else {
                return Err(invalid_request("agentId is required"));
            };
            let section = body_nullable_id(body, "sectionId")
                .ok_or_else(|| invalid_request("sectionId is invalid"))?;
            let before = body_nullable_id(body, "beforeAgentId")
                .ok_or_else(|| invalid_request("beforeAgentId is invalid"))?;
            match section {
                Some(section_id) => {
                    if section_index(&sections, &section_id).is_none() {
                        return Err(invalid_request("section not found"));
                    }
                    assignments.insert(agent_id.clone(), json!(section_id));
                }
                None => {
                    assignments.remove(&agent_id);
                }
            }
            if let Some(pos) = agent_order.iter().position(|id| id == &agent_id) {
                agent_order.remove(pos);
            }
            let insert_at = before
                .as_ref()
                .and_then(|b| agent_order.iter().position(|id| id == b))
                .unwrap_or(agent_order.len());
            agent_order.insert(insert_at, agent_id);
        }
        "nest" => {
            let Some(section_id) = body_id(body, "sectionId") else {
                return Err(invalid_request("sectionId is required"));
            };
            let parent = body_nullable_id(body, "parentId")
                .ok_or_else(|| invalid_request("parentId is invalid"))?;
            let before = body_nullable_id(body, "beforeSectionId")
                .ok_or_else(|| invalid_request("beforeSectionId is invalid"))?;
            if let Some(parent_id) = &parent {
                if parent_id == &section_id || section_index(&sections, parent_id).is_none() {
                    return Err(invalid_request("parent section not found"));
                }
            }
            let Some(section) = sections
                .iter_mut()
                .find(|s| s.get("id").and_then(Value::as_str) == Some(section_id.as_str()))
            else {
                return Err(invalid_request("section not found"));
            };
            match parent {
                Some(parent_id) => {
                    section["parentId"] = json!(parent_id);
                }
                None => {
                    if let Some(map) = section.as_object_mut() {
                        map.remove("parentId");
                    }
                }
            }
            if let Some(before_id) = before {
                if let Some(pos) = order.iter().position(|id| id == &section_id) {
                    let id = order.remove(pos);
                    let at = order
                        .iter()
                        .position(|x| x == &before_id)
                        .unwrap_or(order.len());
                    order.insert(at, id);
                }
            }
        }
        _ => return Err(invalid_request("unknown sidebar action")),
    }

    let layout = build_layout_value(next_revision, &sections, &order, &assignments, &agent_order);
    if let Some(map) = state.as_object_mut() {
        map.insert("sidebarLayout".to_string(), layout.clone());
    }
    save_ui_state(ctx, &state)?;
    Ok(layout)
}

/// `GET /v1/agents/conversation-reads`: map agentId -> read state (v1
/// `isV1ConversationReadStates` shape). `throughMessageId` comes from
/// `projection_thread_reads` (latest row per thread wins); unread counts are
/// not recomputed by this host, so they are reported as 0/null.
async fn load_conversation_reads(ctx: &Ctx) -> Result<Value, RpcError> {
    let agents = load_agents(ctx).await?;
    let rows = sqlite_json_rows(
        ctx,
        "SELECT thread_id, through_message_id, updated_at \
         FROM projection_thread_reads ORDER BY updated_at DESC LIMIT 5000;",
    )
    .await?;
    let mut through_by_thread: Vec<(String, String)> = Vec::new();
    for row in &rows {
        let Some(thread_id) = row
            .get("thread_id")
            .and_then(Value::as_str)
            .filter(|s| valid_state_id(s))
        else {
            continue;
        };
        if through_by_thread.iter().any(|(t, _)| t == thread_id) {
            continue;
        }
        let through = row
            .get("through_message_id")
            .and_then(Value::as_str)
            .unwrap_or("");
        through_by_thread.push((thread_id.to_string(), truncate_chars(through, 128)));
    }
    let mut out = serde_json::Map::new();
    for agent in &agents {
        let through: Value = agent
            .thread_id
            .as_ref()
            .and_then(|tid| {
                through_by_thread
                    .iter()
                    .find(|(t, _)| t == tid)
                    .map(|(_, v)| v.clone())
            })
            .filter(|v| !v.is_empty())
            .map(|v| json!(v))
            .unwrap_or(Value::Null);
        out.insert(
            agent.id.clone(),
            json!({
                "unreadCount": 0,
                "firstUnreadMessageId": Value::Null,
                "throughMessageId": through,
            }),
        );
    }
    Ok(Value::Object(out))
}

/// `GET /v1/channels`: one item per `projection_channels` row, shaped per
/// channels-v1.ts `channelResponse` list decoder. The counters come from
/// the channel projections the Bun host writes into the same database
/// (migration 0018): unread messages after the read cursor in
/// `projection_channel_reads`, running tasks in `projection_channel_tasks`,
/// and the latest listed message in `projection_channel_messages`. A table
/// this host never saw (old database, no channel traffic yet) degrades to
/// the honest empty value — 0 counters, no preview, an empty list when the
/// channels table itself is missing — never an error for a missing
/// projection. The Bun host additionally strips markdown from the preview
/// text; this host reports the raw text, truncated to the same 200
/// UTF-16-unit budget.
async fn load_channels(ctx: &Ctx) -> Result<Value, RpcError> {
    let tables = threads::existing_tables(
        ctx,
        &[
            "projection_channels",
            "projection_channel_messages",
            "projection_channel_tasks",
            "projection_channel_reads",
        ],
    )
    .await;
    if !threads::has_table(&tables, "projection_channels") {
        return Ok(Value::Array(Vec::new()));
    }
    let has_messages = threads::has_table(&tables, "projection_channel_messages");
    let has_reads = threads::has_table(&tables, "projection_channel_reads");
    let has_tasks = threads::has_table(&tables, "projection_channel_tasks");
    let rows = sqlite_json_rows(
        ctx,
        if has_messages {
            "SELECT c.channel_id AS channel_id, c.channel_json AS channel_json, \
             (SELECT m.message_json FROM projection_channel_messages AS m \
              WHERE m.channel_id = c.channel_id \
                AND (instr(m.message_json, '\"deleted\"') = 0 \
                  OR json_extract(m.message_json, '$.deleted') IS NOT 1) \
                AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'plan' \
                AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'subagents' \
                AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'commentary' \
              ORDER BY m.sequence DESC, m.message_id DESC LIMIT 1) AS latest_json \
             FROM projection_channels AS c ORDER BY c.channel_id ASC LIMIT 500;"
        } else {
            "SELECT channel_id, channel_json FROM projection_channels \
             ORDER BY channel_id ASC LIMIT 500;"
        },
    )
    .await?;
    let unread = if has_messages && has_reads {
        channel_unread_counts(ctx).await?
    } else {
        HashMap::new()
    };
    let running = if has_tasks {
        channel_running_tasks(ctx).await?
    } else {
        HashMap::new()
    };
    let mut out = Vec::new();
    for row in &rows {
        let Some(parsed) = row
            .get("channel_json")
            .and_then(Value::as_str)
            .and_then(|text| serde_json::from_str::<Value>(text).ok())
        else {
            continue;
        };
        let id = row
            .get("channel_id")
            .and_then(Value::as_str)
            .filter(|s| valid_state_id(s))
            .or_else(|| {
                parsed
                    .get("id")
                    .and_then(Value::as_str)
                    .filter(|s| valid_state_id(s))
            });
        let Some(id) = id else {
            continue;
        };
        let members: Vec<Value> = parsed
            .get("members")
            .and_then(Value::as_array)
            .map(|list| {
                list.iter()
                    .take(500)
                    .filter_map(|m| {
                        m.get("agentId")
                            .and_then(Value::as_str)
                            .filter(|s| valid_state_id(s))
                            .map(|a| json!({"agentId": a}))
                    })
                    .collect()
            })
            .unwrap_or_default();
        let lead_agent_id: Value = match parsed.get("leadAgentId") {
            Some(Value::String(s)) if valid_state_id(s) => json!(s),
            _ => Value::Null,
        };
        let created_at = parsed
            .get("createdAt")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .map(|s| truncate_chars(s, 80))
            .unwrap_or_else(|| "1970-01-01T00:00:00Z".to_string());
        out.push(json!({
            "id": id,
            "name": truncate_chars(parsed.get("name").and_then(Value::as_str).unwrap_or(""), 80),
            "title": truncate_chars(parsed.get("title").and_then(Value::as_str).unwrap_or(""), 120),
            "instructions": truncate_chars(
                parsed.get("instructions").and_then(Value::as_str).unwrap_or(""),
                2_000,
            ),
            "members": members,
            "leadAgentId": lead_agent_id,
            "archived": parsed.get("archived").and_then(Value::as_bool).unwrap_or(false),
            "revision": parsed.get("revision").and_then(Value::as_u64).unwrap_or(0),
            "createdAt": created_at,
            "unreadCount": unread.get(id).copied().unwrap_or(0),
            "activeTasks": running.get(id).copied().unwrap_or(0),
            "lastMessage": channel_preview(
                row.get("latest_json")
                    .and_then(Value::as_str)
                    .and_then(|text| serde_json::from_str::<Value>(text).ok())
                    .as_ref(),
            ),
        }));
    }
    Ok(Value::Array(out))
}

/// Unread messages per channel, mirroring the Bun store's `UNREAD_COUNT_SQL`
/// (`src/backend/channel-store.ts`): messages after the newest read cursor
/// for the channel, excluding deleted rows, the readers' own messages, and
/// the system item types the list never counts. This host serves one user
/// (the paired phone), so the cursor is the newest `through_sequence` on
/// the channel and the readers are its owners; when nobody has read the
/// channel yet, any member-authored message is the owner's.
async fn channel_unread_counts(ctx: &Ctx) -> Result<HashMap<String, u64>, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        "SELECT m.channel_id AS channel_id, COUNT(*) AS unread \
         FROM projection_channel_messages AS m \
         WHERE m.sequence > COALESCE( \
           (SELECT MAX(r.through_sequence) FROM projection_channel_reads AS r \
            WHERE r.channel_id = m.channel_id), 0) \
           AND (instr(m.message_json, '\"deleted\"') = 0 \
             OR json_extract(m.message_json, '$.deleted') IS NOT 1) \
           AND NOT EXISTS ( \
             SELECT 1 FROM projection_channel_reads AS r2 \
             WHERE r2.channel_id = m.channel_id \
               AND r2.member_id = json_extract(m.message_json, '$.author.id')) \
           AND NOT ( \
             COALESCE(json_extract(m.message_json, '$.author.kind'), '') = 'member' \
             AND NOT EXISTS ( \
               SELECT 1 FROM projection_channel_reads AS r3 \
               WHERE r3.channel_id = m.channel_id)) \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'plan' \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'subagents' \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'channel-change' \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'context-reset' \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') != 'commentary' \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') NOT LIKE 'channel-routing-event:%' \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') NOT LIKE 'mcp-sign-in:%' \
           AND COALESCE(json_extract(m.message_json, '$.message.itemType'), '') NOT LIKE 'setting-link:%' \
         GROUP BY m.channel_id;",
    )
    .await?;
    Ok(counts_by_channel(&rows, "unread"))
}

/// Running tasks per channel (`projection_channel_tasks`, state `running`),
/// mirroring the Bun store's `TASK_COUNTS_SQL`.
async fn channel_running_tasks(ctx: &Ctx) -> Result<HashMap<String, u64>, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        "SELECT channel_id, \
           COALESCE(SUM(json_extract(task_json, '$.state') = 'running'), 0) AS running \
         FROM projection_channel_tasks GROUP BY channel_id;",
    )
    .await?;
    Ok(counts_by_channel(&rows, "running"))
}

/// `{channel_id: count}` from an aggregate query's rows.
fn counts_by_channel(rows: &[Value], key: &str) -> HashMap<String, u64> {
    let mut out = HashMap::new();
    for row in rows {
        if let (Some(channel), Some(count)) = (
            row.get("channel_id").and_then(Value::as_str),
            row.get(key).and_then(Value::as_u64),
        ) {
            out.insert(channel.to_string(), count);
        }
    }
    out
}

/// Preview of the latest listed channel message, per channels-v1.ts
/// `preview`: `{authorName, text, at}`, or null when the stored message
/// has no usable author, text, or date. Mirrors the Bun store's
/// `previewText` fallbacks (question, attachment, plain message).
fn channel_preview(latest: Option<&Value>) -> Value {
    let Some(message) = latest else {
        return Value::Null;
    };
    let author_name = message
        .get("author")
        .and_then(|author| author.get("name"))
        .and_then(Value::as_str)
        .filter(|name| !name.trim().is_empty());
    let text = message
        .get("message")
        .and_then(|inner| inner.get("text"))
        .and_then(Value::as_str);
    let at = message
        .get("message")
        .and_then(|inner| inner.get("createdAt"))
        .and_then(Value::as_str)
        .filter(|date| !date.is_empty());
    let (Some(name), Some(text), Some(at)) = (author_name, text, at) else {
        return Value::Null;
    };
    let preview = if !text.trim().is_empty() {
        truncate_utf16(text, 200)
    } else if message
        .get("message")
        .and_then(|inner| inner.get("questionPrompt"))
        .and_then(Value::as_str)
        .is_some_and(|prompt| !prompt.is_empty())
    {
        "Asked a question".to_string()
    } else if message
        .get("message")
        .and_then(|inner| inner.get("attachments"))
        .and_then(Value::as_array)
        .is_some_and(|attachments| !attachments.is_empty())
    {
        "Sent an attachment".to_string()
    } else {
        "Sent a message".to_string()
    };
    json!({
        "authorName": truncate_utf16(name, 120),
        "text": preview,
        "at": truncate_utf16(at, 80),
    })
}

/// `GET /v1/remote-screen/capabilities` (v1 `isV1RemoteCapabilities`):
/// valid object with the screen off — not ready, no displays.
fn remote_capabilities() -> Value {
    json!({
        "ready": false,
        "platform": "linux",
        "unattended": false,
        "runtime": "sunshine-moonlight",
        "protocolVersion": 2,
        "displays": [],
        "selectedDisplayId": Value::Null,
        "activeSessions": 0,
        "maxSessions": 1,
    })
}

// `POST /v1/admin/host/update/status` + `/check` live in `host_update`:
// the status is the cached release check (see the module header), and
// `check` polls GitHub releases on demand.

/// ACP model entries as `(id, name)`, tolerating both cached shapes
/// (`Acp::models`: `{availableModels:[{modelId,name}], currentModelId}` or a
/// raw list). Empty until the ACP session has reported its model option.
fn acp_model_entries(ctx: &Ctx) -> Vec<(String, String)> {
    let models = ctx.acp.models();
    let list: Vec<Value> = match &models {
        Value::Array(items) => items.clone(),
        Value::Object(map) => map
            .get("availableModels")
            .and_then(Value::as_array)
            .or_else(|| map.get("models").and_then(Value::as_array))
            .cloned()
            .unwrap_or_default(),
        _ => Vec::new(),
    };
    let mut out = Vec::new();
    for entry in &list {
        let Some(raw_id) = entry
            .get("modelId")
            .and_then(Value::as_str)
            .or_else(|| entry.get("id").and_then(Value::as_str))
            .or_else(|| entry.get("model").and_then(Value::as_str))
            .filter(|s| !s.is_empty())
        else {
            continue;
        };
        let id = truncate_chars(raw_id, 160);
        let name = entry
            .get("name")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .map(|s| truncate_chars(s, 160))
            .unwrap_or_else(|| id.clone());
        out.push((id, name));
        if out.len() >= 1000 {
            break;
        }
    }
    out
}

/// Provider label for model lists: the first agent's provider when the DB is
/// readable, else `opencode` (this host's ACP provider).
async fn models_provider(ctx: &Ctx) -> String {
    match load_agents(ctx).await {
        Ok(rows) => rows
            .first()
            .and_then(|row| row.bot.get("provider"))
            .and_then(Value::as_str)
            .filter(|s| valid_state_id(s))
            .map(|s| truncate_chars(s, 64))
            .unwrap_or_else(|| "opencode".to_string()),
        Err(_) => "opencode".to_string(),
    }
}

/// `GET /v1/agents/models`: array of model options (v1 `isV1AgentModelOption`
/// keys). The ACP cache carries no descriptions/efforts, so description is
/// empty and the only advertised effort is the host default `medium`.
async fn agent_models(ctx: &Ctx) -> Value {
    let provider = models_provider(ctx).await;
    Value::Array(
        acp_model_entries(ctx)
            .iter()
            .map(|(id, name)| {
                json!({
                    "provider": provider,
                    "id": id,
                    "name": name,
                    "description": "",
                    "defaultReasoningEffort": "medium",
                    "supportedReasoningEfforts": ["medium"],
                })
            })
            .collect(),
    )
}

/// `POST /v1/agent-speed/models`: `{models:[{provider,id,fastServiceTier}]}`.
/// The ACP cache has no service-tier metadata; every model is listed with
/// the plain `standard` tier so the picker mirrors the model list.
async fn agent_speed_models(ctx: &Ctx) -> Value {
    let provider = models_provider(ctx).await;
    json!({
        "models": acp_model_entries(ctx)
            .iter()
            .map(|(id, _)| json!({
                "provider": provider,
                "id": id,
                "fastServiceTier": "standard",
            }))
            .collect::<Vec<Value>>(),
    })
}

/// `POST /v1/model-steering/list`: `{models:[{provider,id}]}` from the same
/// ACP cache (the Bun host filters to models that can steer turns, which
/// the ACP cache does not record).
async fn model_steering(ctx: &Ctx) -> Value {
    let provider = models_provider(ctx).await;
    json!({
        "models": acp_model_entries(ctx)
            .iter()
            .map(|(id, _)| json!({"provider": provider, "id": id}))
            .collect::<Vec<Value>>(),
    })
}

fn non_empty<'a>(value: &'a str, fallback: &'a str) -> &'a str {
    if value.is_empty() {
        fallback
    } else {
        value
    }
}

/// Inbound events-channel frames: acks and controls. `event-ack` stays
/// ignored (advisory only). `event-control` with a
/// `runtime-snapshot-request` control is answered with a full
/// `runtime-snapshot` event frame built from the DB (agents roster +
/// latest persisted message per agent), mirroring the Bun
/// `#sendRuntimeSnapshot` path (team-api-server.ts:2788-2791, 2896-2940).
/// Wire snapshot keys are the provider-aware set (`bots`, `botId` in
/// `latestMessages`, ...; provider-aware-codec.ts:1859-1919, 791-821);
/// the client converts them to current `agents`/`agentId` keys.
async fn handle_events(ctx: &Ctx, payload: &str) -> Vec<(String, String)> {
    let frame: Value = match serde_json::from_str(payload) {
        Ok(frame) => frame,
        Err(_) => {
            eprintln!("rpc: events invalid_json result=error");
            return Vec::new();
        }
    };
    let frame_type = frame.get("type").and_then(Value::as_str).unwrap_or("");
    let control_type: &str = if frame_type == "event-control" {
        frame
            .get("control")
            .and_then(|c| c.get("type"))
            .and_then(Value::as_str)
            .unwrap_or("")
    } else if frame_type == "runtime-snapshot-request" {
        frame_type
    } else {
        ""
    };
    if control_type != "runtime-snapshot-request" {
        eprintln!("rpc: events result=ignored");
        return Vec::new();
    }
    match build_runtime_snapshot(ctx).await {
        Some(frame_text) => vec![("events".to_string(), frame_text)],
        None => {
            eprintln!("rpc: events snapshot result=error");
            Vec::new()
        }
    }
}

/// `avatarSeed` must match `^[a-z0-9:-]{1,128}$` on the wire
/// (provider-aware runtime-bot validator); sanitize anything else.
fn snapshot_avatar_seed(seed: &str, fallback_id: &str) -> String {
    let cleaned: String = seed
        .chars()
        .map(|c| {
            let lower = c.to_ascii_lowercase();
            if lower.is_ascii_lowercase() || lower.is_ascii_digit() || lower == ':' || lower == '-'
            {
                lower
            } else {
                '-'
            }
        })
        .collect();
    let cleaned = truncate_chars(cleaned.trim_matches('-'), 128);
    if cleaned.is_empty() {
        truncate_chars(
            &fallback_id
                .chars()
                .map(|c| {
                    let lower = c.to_ascii_lowercase();
                    if lower.is_ascii_lowercase()
                        || lower.is_ascii_digit()
                        || lower == ':'
                        || lower == '-'
                    {
                        lower
                    } else {
                        '-'
                    }
                })
                .collect::<String>(),
            128,
        )
    } else {
        cleaned
    }
}

fn snapshot_avatar_hue(value: &Value) -> Value {
    match value.as_u64() {
        Some(hue) if [0, 30, 55, 100, 150, 185, 215, 245, 280, 320].contains(&hue) => json!(hue),
        _ => Value::Null,
    }
}

/// Build the `runtime-snapshot` event frame (wire shape) from the DB:
/// roster entries sanitized to the runtime-bot validator, and
/// `latestMessages` = latest visible persisted message per agent thread
/// (text truncated to the 240-char wire limit). The snapshot is trimmed
/// to the 256 KiB transport budget (AGENT_RUNTIME_SNAPSHOT_BYTES_LIMIT)
/// before a sequence number is allocated, so the frame sequence stream
/// never gains a gap from a dropped snapshot.
/// Queue-derived activity for the runtime snapshot: the host's only live
/// per-agent turn state is the in-memory queue (the `projection_turns` /
/// `projection_thread_activities` tables are not written by this host, and
/// `projection_threads.active_turn_id` is never set to a turn id), so the
/// snapshot's `activeTurns`, `work` and `backgroundWork` are aggregated
/// from the queue snapshots instead of the projections.
///
/// * `activeTurns`: one `{botId, threadId, turnId}` per running delivery
///   whose agent has a thread; the turn id is the delivery's `turnId` or,
///   when the worker has not recorded one yet, its `messageId` (the same
///   fallback the queue worker uses).
/// * `work`: one `{id, botId, turnId, status, text, error}` per delivery
///   (running or queued); queued work reports `status: "starting"` and a
///   null turn (no turn has started), running work `"running"`. `text` is
///   the delivery text truncated to 240 UTF-16 units, the runtime
///   snapshot's text budget.
/// * `backgroundWork`: one `{botId, taskId: null, since}` per agent with
///   pending work, `since` = the oldest delivery's creation time as epoch
///   milliseconds. `taskId` is null because queue deliveries are not tasks
///   (tasks live in `projection_agent_threads`); the entry exists so the
///   app can badge an agent that owes work while it is not the active one.
///
/// Pure over its inputs so the shape is unit-tested without a live queue.
fn snapshot_activity(
    thread_by_agent: &[(String, String)],
    queue_snapshots: &[Value],
) -> (Vec<Value>, Vec<Value>, Vec<Value>) {
    let mut active_turns = Vec::new();
    let mut work = Vec::new();
    let mut background_work = Vec::new();
    for snap in queue_snapshots {
        let Some(agent_id) = snap.get("botId").and_then(Value::as_str) else {
            continue;
        };
        if agent_id.is_empty() || !is_identifier(agent_id) {
            continue;
        }
        let Some(deliveries) = snap.get("deliveries").and_then(Value::as_array) else {
            continue;
        };
        if deliveries.is_empty() {
            continue;
        }
        // `since` = when this agent's background work started (oldest
        // delivery). An agent whose deliveries carry no parseable creation
        // time gets no background-work entry.
        let mut since: Option<i64> = None;
        for delivery in deliveries {
            if let Some(created) = delivery.get("createdAt").and_then(Value::as_str) {
                if let Ok(ts) = DateTime::parse_from_rfc3339(created) {
                    let ms = ts.timestamp_millis();
                    since = Some(match since {
                        Some(prev) => prev.min(ms),
                        None => ms,
                    });
                }
            }
        }
        if let Some(ms) = since {
            background_work.push(json!({
                "botId": agent_id,
                "taskId": Value::Null,
                "since": ms,
            }));
        }
        for delivery in deliveries {
            let id = delivery.get("id").and_then(Value::as_str).unwrap_or("");
            if id.is_empty() || !is_identifier(id) {
                continue;
            }
            let status = delivery.get("status").and_then(Value::as_str).unwrap_or("");
            let text = delivery.get("text").and_then(Value::as_str).unwrap_or("");
            let turn_id = delivery
                .get("turnId")
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty())
                .map(str::to_string)
                .or_else(|| {
                    if status == "running" {
                        delivery
                            .get("messageId")
                            .and_then(Value::as_str)
                            .filter(|s| !s.is_empty())
                            .map(str::to_string)
                    } else {
                        None
                    }
                });
            work.push(json!({
                "id": id,
                "botId": agent_id,
                "turnId": turn_id.clone().map(Value::String).unwrap_or(Value::Null),
                "status": if status == "running" { "running" } else { "starting" },
                "text": truncate_utf16(text, 240),
                "error": Value::Null,
            }));
            if status == "running" {
                if let (Some(thread_id), Some(turn)) = (
                    thread_by_agent
                        .iter()
                        .find(|(a, _)| a == agent_id)
                        .map(|(_, t)| t.as_str()),
                    turn_id.as_deref(),
                ) {
                    if is_identifier(thread_id) && is_identifier(turn) {
                        active_turns.push(json!({
                            "botId": agent_id,
                            "threadId": thread_id,
                            "turnId": turn,
                        }));
                    }
                }
            }
        }
    }
    (active_turns, work, background_work)
}

async fn build_runtime_snapshot(ctx: &Ctx) -> Option<String> {
    let agents = load_agents(ctx).await.unwrap_or_default();
    let mut bots: Vec<Value> = Vec::new();
    let mut thread_ids: Vec<String> = Vec::new();
    for agent in &agents {
        let updated_at: Value = match agent.bot.get("updatedAt") {
            Some(Value::String(s)) if !s.is_empty() && utf16_len_ok(s, 160) => json!(s),
            _ => Value::Null,
        };
        let avatar_url: Value = match agent.bot.get("avatarUrl") {
            Some(Value::String(s)) if !s.is_empty() && utf16_len_ok(s, 2_048) => json!(s),
            _ => Value::Null,
        };
        let avatar_hue = agent
            .bot
            .get("avatarHue")
            .map(snapshot_avatar_hue)
            .unwrap_or(Value::Null);
        bots.push(json!({
            "id": truncate_utf16(&agent.id, 128),
            "name": truncate_utf16(
                agent.bot.get("name").and_then(Value::as_str).unwrap_or(&agent.id),
                80,
            ),
            "notifications": agent.bot.get("notifications").and_then(Value::as_bool).unwrap_or(true),
            "preview": truncate_utf16(
                agent.bot.get("preview").and_then(Value::as_str).unwrap_or(""),
                240,
            ),
            "updatedAt": updated_at,
            "avatarSeed": snapshot_avatar_seed(
                agent.bot.get("avatarSeed").and_then(Value::as_str).unwrap_or(""),
                &agent.id,
            ),
            "avatarHue": avatar_hue,
            "avatarUrl": avatar_url,
        }));
        if let Some(thread_id) = &agent.thread_id {
            if !thread_id.is_empty() {
                thread_ids.push(thread_id.clone());
            }
        }
    }

    // Latest visible persisted message per agent thread, in one query.
    let mut latest_messages: Vec<Value> = Vec::new();
    if !thread_ids.is_empty() {
        let list = thread_ids
            .iter()
            .map(|id| sql_lit(id))
            .collect::<Vec<_>>()
            .join(", ");
        let query = format!(
            "SELECT thread_id, message_id, created_at, \
             substr(COALESCE(json_extract(message_json, '$.text'), ''), 1, 240) AS text \
             FROM (SELECT thread_id, message_id, created_at, message_json, ROW_NUMBER() OVER \
                   (PARTITION BY thread_id ORDER BY ordinal DESC) AS rn \
                   FROM projection_thread_messages \
                   WHERE thread_id IN ({list}) AND {PAGE_VISIBLE_FILTER}) \
             WHERE rn = 1;"
        );
        if let Ok(rows) = sqlite_json_rows(ctx, &query).await {
            let thread_to_agent: Vec<(String, String)> = agents
                .iter()
                .filter_map(|a| a.thread_id.as_ref().map(|t| (t.clone(), a.id.clone())))
                .collect();
            for row in &rows {
                let Some(thread_id) = row.get("thread_id").and_then(Value::as_str) else {
                    continue;
                };
                let Some((_, agent_id)) = thread_to_agent.iter().find(|(t, _)| t == thread_id)
                else {
                    continue;
                };
                let message_id = row.get("message_id").and_then(Value::as_str).unwrap_or("");
                if message_id.is_empty() || !is_identifier(agent_id) {
                    continue;
                }
                latest_messages.push(json!({
                    "botId": agent_id,
                    "id": truncate_utf16(message_id, 128),
                    "text": truncate_utf16(row.get("text").and_then(Value::as_str).unwrap_or(""), 240),
                    "createdAt": truncate_utf16(row.get("created_at").and_then(Value::as_str).unwrap_or(""), 160),
                }));
            }
        }
    }

    // Queue-derived activity: the only live per-agent turn state the host
    // has (see `snapshot_activity`). One snapshot read per agent with
    // pending work; agents with an empty queue contribute nothing.
    let mut queue_snapshots = Vec::new();
    for agent_id in crate::queue::active_agents().await {
        queue_snapshots.push(crate::queue::snapshot(&agent_id).await);
    }
    let thread_by_agent: Vec<(String, String)> = agents
        .iter()
        .filter_map(|a| a.thread_id.as_ref().map(|t| (a.id.clone(), t.clone())))
        .collect();
    let (active_turns, work, background_work) =
        snapshot_activity(&thread_by_agent, &queue_snapshots);

    let mut snapshot = json!({
        "bots": bots,
        "activeTurns": active_turns,
        "work": work,
        "backgroundWork": background_work,
        "latestMessages": latest_messages,
        "attentionComplete": true,
        "pendingPrompts": [],
        "pendingApprovals": [],
        "pendingBrowserTakeovers": [],
        "failedTurns": [],
    });
    // Trim to the snapshot transport budget before allocating a sequence.
    const SNAPSHOT_BUDGET: usize = 256 * 1024;
    loop {
        let size = serde_json::to_string(&snapshot)
            .map(|t| t.len())
            .unwrap_or(usize::MAX);
        if size <= SNAPSHOT_BUDGET {
            break;
        }
        let trimmed = snapshot
            .get_mut("latestMessages")
            .and_then(Value::as_array_mut)
            .and_then(|list| {
                if list.is_empty() {
                    None
                } else {
                    Some(list.pop())
                }
            })
            .is_some()
            || snapshot
                .get_mut("bots")
                .and_then(Value::as_array_mut)
                .and_then(|list| {
                    if list.is_empty() {
                        None
                    } else {
                        Some(list.pop())
                    }
                })
                .is_some();
        if !trimmed {
            break;
        }
    }
    let payload = json!({"type": "runtime-snapshot", "snapshot": snapshot});
    event_frame(payload)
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

/// Parse the query string of a `http.request` path (`?a=b&c=d`) into
/// decoded key/value pairs. `+` decodes to space (form encoding), `%XX`
/// percent-decoding applies to both keys and values.
fn query_params(raw_path: &str) -> Vec<(String, String)> {
    let Some(query) = raw_path.split('?').nth(1) else {
        return Vec::new();
    };
    let mut out = Vec::new();
    for pair in query.split('&') {
        if pair.is_empty() {
            continue;
        }
        let (key, value) = match pair.split_once('=') {
            Some((k, v)) => (k, v),
            None => (pair, ""),
        };
        out.push((
            percent_decode(&key.replace('+', " ")),
            percent_decode(&value.replace('+', " ")),
        ));
        if out.len() >= 64 {
            break;
        }
    }
    out
}

static UUID_COUNTER: AtomicU64 = AtomicU64::new(0);

/// Random-looking uuid (v4 layout) from clock nanos + pid + a process
/// counter — uniqueness is what matters here (ids, not secrets). No
/// `rand` dependency; never panics.
fn new_uuid() -> String {
    fn next_rand(mut x: u64) -> u64 {
        x ^= x >> 12;
        x ^= x << 25;
        x ^= x >> 27;
        x.wrapping_mul(0x2545_F491_4F6C_DD1D)
    }
    let nanos = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| (d.as_secs() ^ d.subsec_nanos() as u64).wrapping_mul(1_000_000_007))
        .unwrap_or(0x9E37_79B9_7F4A_7C15);
    let seed = nanos
        ^ ((std::process::id() as u64) << 32)
        ^ UUID_COUNTER
            .fetch_add(1, Ordering::SeqCst)
            .wrapping_mul(0x9E37_79B9_7F4A_7C15);
    let a = next_rand(seed);
    let b = next_rand(a ^ 0xA076_1D64_78BD_642F);
    // Version-4 layout: version nibble in group 3, variant bits in group 4.
    format!(
        "{:08x}-{:04x}-{:04x}-{:04x}-{:012x}",
        (a >> 32) as u32,
        ((a >> 16) & 0xFFFF) as u16,
        ((a & 0x0FFF) | 0x4000) as u16,
        (((b >> 48) & 0x3FFF) | 0x8000) as u16,
        b & 0xFFFF_FFFF_FFFF
    )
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

/// Same as [`now_rfc3339`] plus milliseconds — the `created_at` format of
/// existing `projection_thread_messages` rows (`2026-12-07T04:23:37.984Z`).
fn now_rfc3339_millis() -> String {
    let dur = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap_or_default();
    let base = now_rfc3339();
    // `now_rfc3339` ends with `Z` and has no fractional part; splice the
    // millisecond field in before it.
    match base.strip_suffix('Z') {
        Some(stem) => format!("{stem}.{:03}Z", dur.subsec_millis()),
        None => base,
    }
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

    fn http_request(request_id: &str, method: &str, path: &str, body: Value) -> String {
        json!({
            "version": 2,
            "type": "request",
            "requestId": request_id,
            "operation": "http.request",
            "payload": {
                "method": method,
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        })
        .to_string()
    }

    fn only_rpc_frame(frames: &[(String, String)]) -> Value {
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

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
        let first: Value =
            serde_json::from_str(&event_frame(json!({"botId": "a"})).unwrap()).unwrap();
        let second: Value =
            serde_json::from_str(&event_frame(json!({"botId": "b"})).unwrap()).unwrap();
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

        let v1 = json!({"version": 1, "type": "request", "requestId": "r1", "operation": "http.request"});
        let frame = only_rpc_frame(&handle_text(&ctx, "rpc", &v1.to_string()).await);
        assert_eq!(frame["requestId"], "r1");
        assert_eq!(frame["error"]["code"], "protocol_error");
        assert_eq!(frame["error"]["status"], 400);

        let bad_op =
            json!({"version": 2, "type": "request", "requestId": "r2", "operation": "UPPER"});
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
    async fn compatibility_absent_lists_unservable_markers() {
        // V10 `absent` (host-admin design §5): the two baseline markers
        // this host can never serve — not macOS, and the chroot cannot
        // confine processes. Neither may be announced either.
        let dir = scratch("rpc-compat-absent");
        let ctx = ctx_for(&dir);
        let frame = only_rpc_frame(
            &handle_text(
                &ctx,
                "rpc",
                &http_request("c1", "GET", "/v1/compatibility", Value::Null),
            )
            .await,
        );
        assert_eq!(frame["result"]["status"], 200);
        let body = &frame["result"]["body"];
        let absent: Vec<&str> = body
            .get("absent")
            .and_then(Value::as_array)
            .map(|list| list.iter().filter_map(Value::as_str).collect())
            .unwrap_or_default();
        assert_eq!(
            absent,
            ["mac-apps-limit-v1", "workspace-only-process-limit-v1"]
        );
        let capabilities: Vec<&str> = body
            .get("capabilities")
            .and_then(Value::as_array)
            .map(|list| list.iter().filter_map(Value::as_str).collect())
            .unwrap_or_default();
        assert!(!capabilities.contains(&"mac-apps-limit-v1"));
        assert!(!capabilities.contains(&"workspace-only-process-limit-v1"));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn compatibility_announces_queue_window_v1() {
        // queue-window-v1 is a contract marker: the queue snapshot already
        // carries the 1-based `position` on every delivery (queue.rs), so
        // the capability is the announcement itself.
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
            capabilities
                .iter()
                .any(|capability| capability.as_str() == Some("queue-window-v1")),
            "queue-window-v1 must be announced: {capabilities:?}"
        );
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
        // The first set hides "a".
        let first = only_rpc_frame(
            &handle_text(
                &ctx,
                "rpc",
                &json!({
                    "version": 2,
                    "type": "request",
                    "requestId": "idem-set-1",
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
        // The retry carries a different body but the same requestId: the cached
        // frame wins and "b" must not be hidden.
        let retry = only_rpc_frame(
            &handle_text(
                &ctx,
                "rpc",
                &json!({
                    "version": 2,
                    "type": "request",
                    "requestId": "idem-set-1",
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
        assert_eq!(retry, first, "replay must return the cached frame");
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
        let ids: Vec<Option<&str>> = hidden
            .iter()
            .map(|entry| entry.get("agentId").and_then(Value::as_str))
            .collect();
        assert_eq!(ids, vec![Some("a")]);
        let _ = std::fs::remove_dir_all(&dir);
    }

    fn agent_fixture_db(dir: &Path) {
        let db = dir.join("openbot.db");
        let status = std::process::Command::new("sqlite3")
            .arg(&db)
            .arg(
                "CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
                 title TEXT NOT NULL, active_turn_id TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL, \
                 last_event_sequence INTEGER NOT NULL);\
                 CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
                 model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
                 agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 INSERT INTO projection_threads VALUES ('t-old','agent-old','Old',NULL,'2026-01-01T00:00:00.000Z',\
                 '2026-01-01T00:00:00.000Z',0);\
                 INSERT INTO projection_agents VALUES ('agent-old','t-old','opencode/old-model',\
                 '2026-01-01T00:00:00.000Z',0,\
                 '{\"id\":\"agent-old\",\"name\":\"Old\",\"title\":\"\",\"description\":\"\",\"notifications\":true,\"model\":\"opencode/old-model\",\"reasoningEffort\":\"medium\",\"threadId\":\"t-old\",\"workspacePath\":\"/tmp/old\",\"preview\":\"\",\"updatedAt\":null,\"avatarSeed\":\"old\",\"avatarHue\":null,\"avatarUrl\":null}',0);",
            )
            .status()
            .expect("sqlite3");
        assert!(status.success(), "agent fixture");
    }

    #[tokio::test]
    async fn message_pins_list_set_and_unpin() {
        let dir = scratch("rpc-pins");
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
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
            .status()
            .expect("sqlite3");
        assert!(status.success(), "pins fixture");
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
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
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
            .status()
            .expect("sqlite3");
        assert!(status.success(), "conversation unread fixture");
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
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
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
            .status()
            .expect("sqlite3");
        assert!(status.success(), "routines fixture");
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
        let left = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
                "SELECT (SELECT COUNT(*) FROM projection_agent_routines) || '|' || \
                 (SELECT COUNT(*) FROM projection_routine_triggers);",
            )
            .output()
            .expect("sqlite3 read");
        assert_eq!(String::from_utf8_lossy(&left.stdout).trim(), "0|0");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn memories_create_list_update_delete() {
        let dir = scratch("rpc-memories");
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
                "CREATE TABLE projection_agent_memories (memory_id TEXT PRIMARY KEY, \
                 agent_id TEXT NOT NULL, text TEXT NOT NULL, normalized_text TEXT NOT NULL, \
                 origin TEXT NOT NULL, source_turn_id TEXT, created_at TEXT NOT NULL, \
                 updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL, site TEXT, \
                 UNIQUE(agent_id, normalized_text));",
            )
            .status()
            .expect("sqlite3");
        assert!(status.success(), "memories fixture");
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
        let out = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
                "SELECT (SELECT COUNT(*) FROM projection_threads) || '|' || \
                 (SELECT COUNT(*) FROM projection_agents a JOIN projection_threads t \
                   ON t.thread_id = a.thread_id WHERE a.agent_id = 'agent-old');",
            )
            .output()
            .expect("sqlite3 read");
        // old thread + the new one, and the agent points at the new thread
        assert_eq!(String::from_utf8_lossy(&out.stdout).trim(), "2|1");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn reactions_and_message_delete_write_the_projection() {
        let dir = scratch("rpc-react");
        let db = dir.join("openbot.db");
        let status = std::process::Command::new("sqlite3")
            .arg(&db)
            .arg(
                "CREATE TABLE projection_thread_messages (thread_id TEXT, message_id TEXT, \
                 author TEXT, status TEXT, created_at TEXT, ordinal INTEGER, \
                 message_json TEXT NOT NULL);\
                 INSERT INTO projection_thread_messages VALUES ('t-1','m-1','user','completed',\
                 '2026-01-01T00:00:00.000Z',1,'{\"id\":\"m-1\",\"text\":\"oi\",\"reactions\":[],\"reaction\":null}');",
            )
            .status()
            .expect("sqlite3");
        assert!(status.success(), "reaction fixture");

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
        assert_eq!(reacted["result"]["status"], 200, "{reacted}");
        let read = std::process::Command::new("sqlite3")
            .arg(&db)
            .arg("SELECT json_extract(message_json,'$.reaction.emoji') FROM projection_thread_messages WHERE message_id='m-1';")
            .output()
            .expect("sqlite3 read");
        assert_eq!(String::from_utf8_lossy(&read.stdout).trim(), "❤");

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
        let left = std::process::Command::new("sqlite3")
            .arg(&db)
            .arg("SELECT COUNT(*) FROM projection_thread_messages;")
            .output()
            .expect("sqlite3 read");
        assert_eq!(String::from_utf8_lossy(&left.stdout).trim(), "0");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn message_search_finds_text_and_pages() {
        let dir = scratch("rpc-search");
        let db = dir.join("openbot.db");
        let status = std::process::Command::new("sqlite3")
            .arg(&db)
            .arg(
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
            .status()
            .expect("sqlite3");
        assert!(status.success(), "search fixture");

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

        let out = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(format!(
                "SELECT model || '|' || json_extract(agent_json,'$.name') FROM projection_agents WHERE agent_id = '{id}';"
            ))
            .output()
            .expect("sqlite3 read");
        assert_eq!(
            String::from_utf8_lossy(&out.stdout).trim(),
            "opencode/new-model|Pesquisador 2"
        );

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
        let left = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(format!(
                "SELECT (SELECT COUNT(*) FROM projection_agents WHERE agent_id = '{id}') || '|' || \
                 (SELECT COUNT(*) FROM projection_threads WHERE agent_id = '{id}');"
            ))
            .output()
            .expect("sqlite3 read");
        assert_eq!(String::from_utf8_lossy(&left.stdout).trim(), "0|0");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn model_picker_updates_the_agent_row() {
        let dir = scratch("rpc-model");
        let db = dir.join("openbot.db");
        let created = std::process::Command::new("sqlite3")
            .arg(&db)
            .arg(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
                 model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
                 agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 INSERT INTO projection_agents VALUES ('agent-1','thread-1','old/model',\
                 '2026-01-01T00:00:00.000Z',0,\
                 '{\"id\":\"agent-1\",\"model\":\"old/model\",\"provider\":\"old\"}',0);",
            )
            .status()
            .expect("sqlite3");
        assert!(created.success(), "sqlite3 fixture");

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

        let out = std::process::Command::new("sqlite3")
            .arg(&db)
            .arg(
                "SELECT model || '|' || json_extract(agent_json,'$.provider') || '|' \
                 || json_extract(agent_json,'$.reasoningEffort') FROM projection_agents \
                 WHERE agent_id = 'agent-1';",
            )
            .output()
            .expect("sqlite3 read");
        assert_eq!(
            String::from_utf8_lossy(&out.stdout).trim(),
            "opencode/deepseek-v4.1-flash|opencode|high"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn attachment_upload_and_download_roundtrip() {
        use crate::signal::Payload;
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
        // Holding the turn lock forces `messages` posts onto the queue
        // (and keeps the worker parked before it can mark anything
        // running), so every assertion below is deterministic.
        let dir = scratch("rpc-queue");
        let agent = format!("agent-{}", new_uuid());
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(format!(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
                 model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
                 agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 INSERT INTO projection_agents VALUES ('{agent}', NULL, 'opencode/x', NULL, 0, \
                 '{{\"id\":\"{agent}\"}}', 0);"
            ))
            .status()
            .expect("sqlite3");
        assert!(status.success(), "queue fixture");
        let ctx = ctx_for(&dir);
        let _held_turn = ctx.turn.lock().await;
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
        assert_eq!(updated["result"]["status"], 200, "{updated}");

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
        assert_eq!(steered["result"]["status"], 200, "{steered}");
        let after_steer = crate::queue::snapshot(&agent).await;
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
        assert_eq!(reordered["result"]["status"], 200, "{reordered}");
        let after_reorder = crate::queue::snapshot(&agent).await;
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
        assert_eq!(cancelled["result"]["status"], 200, "{cancelled}");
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
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(format!(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
                 model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
                 agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 INSERT INTO projection_agents VALUES ('{agent}', NULL, 'opencode/x', NULL, 0, \
                 '{{\"id\":\"{agent}\"}}', 0);"
            ))
            .status()
            .expect("sqlite3");
        assert!(status.success(), "queue-hold fixture");
        let ctx = ctx_for(&dir);
        let _held_turn = ctx.turn.lock().await;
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
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(format!(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
                 model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
                 agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 INSERT INTO projection_agents VALUES ('{agent}', NULL, 'opencode/x', NULL, 0, \
                 '{{\"id\":\"{agent}\"}}', 0);"
            ))
            .status()
            .expect("sqlite3");
        assert!(status.success(), "queue-fail fixture");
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
        crate::queue::enqueue(&agent, entry).await;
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
            let snapshot = crate::queue::snapshot(&agent).await;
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
            if !has_running && !has_entry && !crate::queue::is_busy(&agent).await {
                break;
            }
            assert!(
                tokio::time::Instant::now() < drain_deadline,
                "queue wedged after failed turn: {snapshot}"
            );
            tokio::time::sleep(std::time::Duration::from_millis(25)).await;
        }
        let snapshot = crate::queue::snapshot(&agent).await;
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
            !crate::queue::is_busy(&agent).await,
            "worker slot must be free"
        );

        // The queue accepts new work afterwards (the slot is not wedged):
        // a fresh entry can be claimed and drained (and also fails fast).
        let second = match build_queued_entry(&ctx, &agent, &json!({"text": "second will fail"})) {
            Ok(entry) => entry,
            Err(_) => panic!("second entry must build"),
        };
        crate::queue::enqueue(&agent, second).await;
        ensure_queue_worker(&ctx, &agent).await;
        // Wait until the worker has claimed the slot before polling
        // `is_busy`, so the not-yet-spawned window cannot read as idle.
        let claim_deadline = tokio::time::Instant::now() + std::time::Duration::from_secs(10);
        loop {
            match crate::queue::snapshot(&agent).await["deliveries"]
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
                    let snap = crate::queue::snapshot(&agent).await;
                    let gone = snap["deliveries"]
                        .as_array()
                        .cloned()
                        .unwrap_or_default()
                        .iter()
                        .all(|d| d.get("status").and_then(Value::as_str) != Some("running"));
                    if gone && !crate::queue::is_busy(&agent).await {
                        break;
                    }
                    tokio::time::sleep(std::time::Duration::from_millis(25)).await;
                }
            }
        }
        let drain2 = tokio::time::Instant::now() + std::time::Duration::from_secs(10);
        loop {
            if !crate::queue::is_busy(&agent).await {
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
        let _ = handle_text(&ctx, "events", &control.to_string()).await;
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

        // Compatibility announces the four blocks (+ the pi alias of the TTL).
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
            assert!(caps.iter().any(|c| c == cap), "missing capability {cap}");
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

    fn session_settings_fixture_db(dir: &Path) {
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
        assert!(status.success(), "session settings fixture");
    }

    #[tokio::test]
    async fn session_settings_routes_read_set_reset() {
        let dir = scratch("rpc-session-settings");
        session_settings_fixture_db(&dir);
        let ctx = ctx_for(&dir);
        let read = |id: &str, body: Value| {
            http_request(id, "POST", "/v1/admin/agents/session-settings", body)
        };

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
        let frame = only_rpc_frame(
            &handle_text(&ctx, "rpc", &read("ss-2", json!({"agentId": "ghost"}))).await,
        );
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
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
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
            .status()
            .expect("sqlite3");
        assert!(status.success(), "task fixture");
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

        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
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
            .status()
            .expect("sqlite3");
        assert!(status.success(), "channel fixture");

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
        let held = ctx.turn.clone().lock_owned().await;
        let outcome = tokio::time::timeout(
            std::time::Duration::from_secs(5),
            run_queued_turn(&ctx, "agent-deadline", &json!({"text": "hi"}), 0, 0),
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
}
