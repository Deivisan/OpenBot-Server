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
//! * `GET  /v1/compatibility`   -> `{appVersion, protocol:{minimum,maximum}, capabilities}`
//! * `GET  /v1/agents`          -> bot summaries from `projection_agents` (rusqlite, read-only)
//! * `GET  /v1/agents/status`   -> v1 agent-status object derived from the
//!   live ACP scopes (`Acp::active_scopes`), the per-agent queues and the
//!   persisted agent rows (no hardcoded phase/providers)
//! * `GET  /v1/agents/<id>/conversation` -> last messages projected from
//!   `projection_thread_messages` (v1 message keys; see load_conversation)
//! * `GET  /v1/agents/<id>/conversation-page?before=&around=&limit=` ->
//!   anchored page (query params, Bun `pageAnchor`/`pageLimit`) with
//!   `references`/`pageInfo`; same projection as `conversation`
//! * `POST /v1/conversation-files/search` `{query, cursor, limit?}` ->
//!   files of the agent chat messages whose name contains the query,
//!   newest first, from the real attachment projection
//! * `POST /v1/agents/<id>/messages` `{text, ...}` -> validates the
//!   payload/attachments synchronously, enqueues the delivery on the
//!   agent's queue and answers 202 with the queued-receipt body
//!   `{messageId, deliveries}` at once (Bun `route-agent-conversation` +
//!   `sendQueuedMessage`); the per-agent queue worker owns the turn in
//!   the background (persist + events, failure as `error`/`turn-completed`
//!   frames), so the reply reaches the client via the persisted page +
//!   events frames, never the receipt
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
//! * `POST .../messages` always queues (B5): there is no synchronous
//!   fast-path turn any more. A retry with the same `requestId`+payload
//!   replays the cached 202 (idempotency, SS4.1) and a retry carrying the
//!   same `clientMessageId` while the delivery is still queued/running
//!   returns the existing receipt — neither duplicates the turn.

pub(super) use std::path::{Path, PathBuf};
pub(super) use std::sync::Arc;

pub(super) use chrono::{DateTime, Utc};
pub(super) use openbot_core::settings;
pub(super) use openbot_core::threads;
pub(super) use openbot_core::*;
pub(super) use openbot_features_a::agent_access;
pub(super) use openbot_features_a::agent_folders;
pub(super) use openbot_features_a::agent_memories;
pub(super) use openbot_features_a::channels;
pub(super) use openbot_features_a::library_folders;
pub(super) use openbot_features_a::provider_settings;
pub(super) use openbot_features_a::routine_flows;
pub(super) use openbot_features_a::server_audit;
pub(super) use openbot_features_a::skills;
pub(super) use openbot_features_a::tasks;
pub(super) use openbot_features_b::agent_settings;
pub(super) use openbot_features_b::browser_profiles;
pub(super) use openbot_features_b::browser_proxies;
pub(super) use openbot_features_b::cache_settings;
pub(super) use openbot_features_b::channel_extras;
pub(super) use openbot_features_b::file_search;
pub(super) use openbot_features_b::host_admin_settings;
pub(super) use openbot_features_b::host_analytics;
pub(super) use openbot_features_b::host_files;
pub(super) use openbot_features_b::host_lifecycle;
pub(super) use openbot_features_b::host_update;
pub(super) use openbot_features_b::models;
pub(super) use openbot_features_b::pending_registry;
pub(super) use openbot_features_b::routine_recovery;
pub(super) use openbot_features_b::routines_once;
pub(super) use openbot_features_b::thread_archive;
pub(super) use openbot_features_b::thread_search;
pub(super) use openbot_features_b::workflows;
pub(super) use openbot_features_c::acp_registry;
pub(super) use openbot_features_c::active_queues;
pub(super) use openbot_features_c::admin_lists;
pub(super) use openbot_features_c::agent_transfer;
pub(super) use openbot_features_c::backup_models;
pub(super) use openbot_features_c::browser;
pub(super) use openbot_features_c::channel_folders;
pub(super) use openbot_features_c::chat_colors;
pub(super) use openbot_features_c::chat_history;
pub(super) use openbot_features_c::connectors;
pub(super) use openbot_features_c::crm_email;
pub(super) use openbot_features_c::custom_agents;
pub(super) use openbot_features_c::custom_providers;
pub(super) use openbot_features_c::honest_400;
pub(super) use openbot_features_c::host_admin;
pub(super) use openbot_features_c::host_surface;
pub(super) use openbot_features_c::host_voice_model;
pub(super) use openbot_features_c::instance_transfer;
pub(super) use openbot_features_c::instructions;
pub(super) use openbot_features_c::live_voice;
pub(super) use openbot_features_c::mcp_access;
pub(super) use openbot_features_c::mcp_servers;
pub(super) use openbot_features_c::media_approval_credits;
pub(super) use openbot_features_c::pending_prompts;
pub(super) use openbot_features_c::plan_card;
pub(super) use openbot_features_c::provider_accounts;
pub(super) use openbot_features_c::provider_admin;
pub(super) use openbot_features_c::push_notifications;
pub(super) use openbot_features_c::queue_hold;
pub(super) use openbot_features_c::remote_screen;
pub(super) use openbot_features_c::round3_real_caps;
pub(super) use openbot_features_c::routine_actions;
pub(super) use openbot_features_c::routine_quiet;
pub(super) use openbot_features_c::routine_results;
pub(super) use openbot_features_c::secrets;
pub(super) use openbot_features_c::side_question;
pub(super) use openbot_features_c::thread_requests;
pub(super) use openbot_features_c::thread_send;
pub(super) use openbot_features_c::unread_from;
pub(super) use openbot_features_c::user_files;
pub(super) use openbot_features_c::vault;
pub(super) use openbot_features_c::waits;
pub(super) use openbot_features_c::workflow_folders;
pub(super) use openbot_queue::entry::build_queued_entry;
pub(super) use openbot_queue::worker::ensure_queue_worker;
pub(super) use openbot_queue::worker::queue_changed_frames;
pub(super) use openbot_queue::worker::queue_snapshot;
pub(super) use openbot_signal::text_frames::text_frames;
pub(super) use serde_json::{json, Value};

// Keep the tuple/slice patterns in small matches: rustc's usefulness
// analysis grows sharply across unrelated string patterns in one match.
// Start a new group around 16 patterns, counting OR alternatives; keep
// larger, existing shared-handler arms in groups of their own.
// Groups are ordered, just like arms: only a miss advances to the next
// group. Handlers stay in the caller, so `?`, `return` and `.await` behave
// as they did in a single match.
macro_rules! route_groups {
    ($request:expr; $fallback:expr; $({$($arms:tt)*})+) => {{
        let request = $request;
        'matched: {
            $(
                'unmatched: {
                    break 'matched match request {
                        $($arms)*
                        _ => break 'unmatched,
                    };
                }
            )+
            $fallback
        }
    }};
}

#[cfg(test)]
#[test]
fn route_groups_preserve_precedence_errors_and_fallback() {
    fn route(method: &str, seg: &[&str]) -> Result<&'static str, &'static str> {
        route_groups! { (method, seg); Err("unsupported");
        {
            ("GET" | "POST", ["v1", "reserved"]) => Err("reserved"),
        } {
            ("GET", ["v1", _id]) => Ok("resource"),
        }
        }
    }

    assert_eq!(route("GET", &["v1", "reserved"]), Err("reserved"));
    assert_eq!(route("POST", &["v1", "reserved"]), Err("reserved"));
    assert_eq!(route("GET", &["v1", "other"]), Ok("resource"));
    assert_eq!(route("POST", &["v1", "other"]), Err("unsupported"));
}

#[test]
fn compressed_peer_capabilities_restore_baseline_approvals() {
    // v10 peer serving the approval UI: the baseline marker is filtered
    // out of `capabilities`, and only unserved baseline capabilities are
    // listed in `absent`. The approval capability must be restored.
    let compressed = ["long-capability-lists-v1", "pending-prompts-v1"];
    let peer = peer_capabilities(&compressed, &[]);
    assert!(peer.contains(&"pending-prompts-v1"));
    assert!(peer.contains(&"pending-approval-v1"));
    // A v10 peer that does not serve approvals lists it in `absent`.
    let peer = peer_capabilities(&compressed, &["pending-approval-v1"]);
    assert!(!peer.contains(&"pending-approval-v1"));
    // A legacy flat peer carries the baseline marker; nothing is inferred.
    let flat = ["capability-baseline-v1", "pending-approval-v1"];
    let peer = peer_capabilities(&flat, &[]);
    assert!(peer.contains(&"pending-approval-v1"));
    let flat_without = ["capability-baseline-v1", "long-capability-lists-v1"];
    let peer = peer_capabilities(&flat_without, &[]);
    assert!(!peer.contains(&"pending-approval-v1"));
}

// CR-004: the dispatch slices, helpers and tests live in submodules
// under `rpc/` so no single file (or dispatch function) grows back
// into the multi-thousand-line monolith that OOM-killed rustc.
mod dispatch_part1;
mod dispatch_part2;
mod dispatch_part3;
mod dispatch_part4;
mod helpers_agents;
mod helpers_state;
#[cfg(test)]
mod tests_1;
#[cfg(test)]
mod tests_2;
#[cfg(test)]
mod tests_3;
#[cfg(test)]
mod tests_common;

use dispatch_part1::dispatch_part1;
use dispatch_part2::dispatch_part2;
use dispatch_part3::dispatch_part3;
use dispatch_part4::dispatch_part4;
use helpers_agents::*;
use helpers_state::*;

// Public paths preserved from the pre-split `rpc.rs` (callers use
// `openbot_rpc::rpc::scheduler_loop`).
pub use helpers_agents::{scheduler_loop, scheduler_tick};
// `limits.rs` applies a model switch to the live scoped session.
pub(crate) use helpers_agents::agent_scope;

// `opencode.json` read/write — the source of truth for provider API keys,
// custom providers and MCP servers (providers-design.md phase A). Atomic
// 0600 writes, unknown keys preserved, never logs key values. See the
// module header.
// `pending-approval-v1` / `pending-prompts-v1`: one registry of held
// `session/request_permission` calls, read as approvals or question
// cards. See `pending_registry.rs` (and `pending_prompts.rs`).
// Push-notification routes (`push-notifications/*`): honest empty shapes,
// deliberately not announced — this host has no push sender or registration
// store. See src/push_notifications.rs.
// Live voice and transcription (`live-voice-v1`, `live-voice-account-v1`,
// `voice-transcription-v1`): honest 400s (no voice engine, no audio
// path) plus the always-null live-voice account; none announced.
// See src/live_voice.rs. The side question (`side-question-v1` +
// `side-question-threads-v1`) is real — a disposable tool-less agent
// process answers out-of-band, `taskId` selects that task's thread —
// and announced. See src/side_question.rs.
// Channel folders (`channel-folders-v1`): read/add/remove/browse over the
// `channel-folders` settings section plus a directory browser; announced.
// See src/channel_folders.rs.
// Channel extras: the attention queue (`attention-queue-v1`, announced),
// notification rules (`notification-rules-v1`, served but not announced —
// no push sender), agent voices (`agent-voices-v1`, announced) and
// channel compact availability (always false — no channel context
// threads to compact — and not announced).
// See src/channel_extras.rs.
// Workflows (`workflows-v1` + step-settings/portable/pause/media/github):
// the graph store lives in the `workflows` settings section; CRUD,
// versions, pause, export and step-settings are real, execution is an
// honest 400 (no engine). The media catalogs/credits are the honest
// empty shapes (no provider signed in). `workflows-step-settings-v1`,
// `workflows-portable-v1` and `workflows-pause-v1` are announced;
// `workflows-v1` itself is not (execution does not work), nor are the
// media/github single-route capabilities. See src/workflows.rs.
// Workflow folders (`workflow-folders-v1`): the snapshot lives in the
// `workflow-folders` settings section; one action mutates it. Announced.
// See src/workflow_folders.rs.
// CRM + email (`crm-v1`, `email-v1`, `email-drafts-v1`,
// `email-templates-v1`, `email-signature-cards-v1`): CRM/email overview
// and reads are honest empty shapes (no CRM/email service on this host),
// settings are real sections, drafts, templates, signature cards and
// pictures are real stores. Only the drafts/templates/signature-cards
// capabilities are announced. See src/crm_email.rs.
// Media approval credits (`media-approval-credits-v1`): settings/update
// over the `media-approval-credits` section. Announced.
// See src/media_approval_credits.rs.
// Media approval choice (`media-approval-choice-v1`): `read` is the true
// empty (`{media: null, hold: null}`), `respond`/`hold` are always 409,
// `muted`/`muted/read` share the credits section's `askWhenBlocked`
// (`muted = !askWhenBlocked`, one source of truth — the separate
// `media-approval-muted` section is gone). Not announced — no media
// offer can ever be pending without a media engine.
// See src/agent_settings.rs.
// Routine check scripts (`routine-check-scripts-v1`): the list is the true
// empty over the real routine store, remove answers `{routineId}` for a
// routine that exists. Not announced — no check script can ever be set.
// See src/agent_settings.rs.
// Channel picture (`channel-picture-v1`): a known channel has no picture
// (GET 404), PUT/DELETE are honest 400s (no image store). Not announced.
// See src/agent_settings.rs.
// History extent (`history-extent-v1`): the direct-conversation page is an
// honest 400 (no DM store). Not announced. See src/agent_settings.rs.
// Dashboard (`dashboard-v1`): honest 400s (no dashboard store). Not
// announced. See src/host_analytics.rs.
// Event routines (`events-v1`) and webhook tests (`webhook-tests-v1`):
// honest 400s (no events service: no webhook routine store, no webhook
// receiver). Not announced. See src/host_admin_settings.rs.
// Admin list routes (`/v1/admin/*`, `/v1/usage-credits/list`): honest
// empty shapes, deliberately not announced — this host has no source for
// any of them (and provider accounts must never travel to the app).
// See src/admin_lists.rs.
// Provider accounts (rest of the family): honest empty reads and honest
// 400s for the flows, deliberately not announced — this host has no
// provider accounts. See src/provider_accounts.rs.
// MCP servers (`mcp-v1.ts`): list/save/delete/toggle/test over the
// opencode config, plus the sign-in reads (empty) and the OAuth flows
// (honest 400 — no browser). See src/mcp_servers.rs.
// Custom providers (`custom-provider-harness-choice-v1`,
// `custom-provider-edit-v1`, `custom-provider-harness-v1` and the plain
// `custom` routes of `providers-v1`): real CRUD over the opencode
// config, with a restart after every mutation. The three harness/edit
// capabilities are announced; the plain v1 routes share the store.
// See src/custom_providers.rs.
// Provider admin (`providers-v1/v2/v4/v5/v8` minus code-login): API-key
// state/set/clear and provider-runtime snapshots, plus honest 400s for
// runtime downloads and code-login. None of `providers-v1..v8` is
// announced — they all carry code-login, which does not work headless.
// See src/provider_admin.rs.
// Host analytics (`GET /v1/analytics`): real activity aggregation over
// the turn/session/message projections; token fields stay null — this host
// records no token usage. Not announced (`host-analytics`); see
// src/host_analytics.rs.
// Host surface (`POST /v1/host/personality`, `POST /v1/client/focus`):
// honest empty shapes, deliberately not announced — this host collects or
// configures none of it. See src/host_surface.rs.
// Host admin settings (`POST /v1/admin/host/appearance`,
// `POST /v1/admin/host/personality/update`, `POST /v1/admin/host/identity`):
// persisted in settings sections, announced — every route of each codec
// is served. Remote chat content (`remote-chat-content-v1`,
// `POST /v1/host/remote-chat-content` +
// `POST /v1/admin/host/remote-chat-content/update`) is a real `{enabled}`
// settings section, announced too. See src/host_admin.rs.
// Server audit log (`POST /v1/admin/host/audit`): the `server_audit_entries`
// table in `openbot.db`, written by `agent_access::set`; announced — the
// codec's only route is served. See src/server_audit.rs.
// Host voice model (`host-voice-model-v1`): settings snapshot (every local
// model `missing`) + honest 400 on `change`; not announced — this host has
// no voice engine and no model store. See src/host_voice_model.rs.
// Host files/servers (`local-servers-v1` list/create/delete,
// `workspace-directory-v1` list, `hosted-sites-v1` list/remove): the
// local-server registry, the workspace listing and the honest-empty
// hosted-sites shapes. `local-servers-v1` and `workspace-directory-v1`
// are announced; `hosted-sites-v1` is not (no central service).
// See src/host_files.rs.
// Vault (`vault-v1`..`vault-v4`, `vault-import-v1`): the list answers
// the honest unavailable state and every mutation an honest 400 — this
// host has no encrypted vault store and no keystore for its key.
// Deliberately not announced. See src/vault.rs.
// Full channel page (`channel-chats-v1` / `channel-delete-v1` /
// `channel-task-cancel-v1`): read, command (save/archive/restore/
// read/send/stop/resume/reassign/cancel), delete, memories, routines —
// plus the scheduler wake that runs queued channel tasks and fires due
// channel routines. The list route lives in this file (`load_channels`);
// push/live-voice/folders/attention/rules/voices live in their own
// modules. See src/channels.rs.
// Secret flows this host cannot serve: password-manager connect/cancel/
// disconnect, routine webhook secrets, and the browser secret vault.
// All honest 400s, deliberately not announced. See src/secrets.rs.
// Connector status (`POST /v1/admin/connectors/<name>/status`, WhatsApp
// `link/state` instead of `status`): each connector's honest
// disconnected shape, deliberately not announced — no connector is
// configured on this host. See src/connectors.rs.
// Skills, library, folders, learning and access (`skills-admin-v1`,
// `skill-library-v1`, `skill-learning-v1`, `library-folders-v1`,
// `github-skills-v1`, `mcp-access-v1`): real scans of the agent
// workspaces and the home skills dir, all six announced. See
// src/skills.rs, src/library_folders.rs and src/mcp_access.rs.
// Browser surfaces (`browser-navigation`, `browser-user-control`,
// `browser-teach-v1`, `browser-page-state-v1`, `browser-permissions-v1`,
// `browser-http-sign-in-v1`, `browser-element-notes-v1`,
// `browser-sign-in-v1`, `browser-sign-in-storage-v1`, `browser-view`,
// `browser-secret-vault-v1`, `client-browser-v1`,
// `computer-activity-v1`): empty reads and honest 400s — this host has
// no browser engine. None is announced. See src/browser.rs.
// Browser profiles (`browser-profiles-v1`,
// `browser-profiles-events-v1`): real store over the `browser_profiles`
// table, with the agent's choice on the agent record. Both announced —
// every route works. See src/browser_profiles.rs.
// Browser proxies (`browser-proxies-v1`): real store over the
// `browser_proxies` tables, passwords in the 0600 settings section.
// Not announced — the `computer` route refuses (no member model).
// See src/browser_proxies.rs.
// Remote screen (`remote-desktop-setup-v1`): the real unavailable status
// for `setup`, honest 400s for the session actions — no screen runtime
// on this host. Nothing announced. See src/remote_screen.rs.
// Provider settings (`provider-default-v1`, `provider-use-v1`,
// `provider-environment-v1`, `provider-detection-v1`,
// `provider-model-source-v1`): host state in `settings.rs` sections,
// all five announced. See src/provider_settings.rs.
// Host admin settings B (`host-turn-limits-v1` +
// `host-turn-limits-events-v1`, `host-agent-limit-v1`,
// `host-signal-home-v1`, `host-update-early-access-v1`): host state in
// `settings.rs` sections, all five announced.
// See src/host_admin_settings.rs.

// `queue-hold-v1` projection plus the provider-restart hold store: the
// `restart-provider` / `cancel-provider-restart` routes are the hold
// source (see the module header). `sign-in` is still unserved.

// `routine-quiet-answers-v1`: quiet is decided per run from the run
// record (scheduled/script/webhook), not per routine — see
// src/routine_quiet.rs. A quiet run emits only `quiet-turn-completed`.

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

/// The capabilities a peer actually supports, reconstructed from a v10
/// compressed list. `encodeTeamCapabilitiesV10` removes every baseline
/// capability (`since <= 9`) from `capabilities`; the ones the peer does
/// not serve go to `absent`, and the ones it does serve appear nowhere.
/// `capability-baseline-v1` is itself a baseline capability, so its absence
/// from `capabilities` marks the compressed form. The only baseline
/// capability this host consumes is `pending-approval-v1` (the v9
/// placement); `pending-prompts-v1` is a v10 capability and stays explicit.
fn peer_capabilities<'a>(caps: &[&'a str], absent: &[&'a str]) -> Vec<&'a str> {
    let compressed =
        !caps.contains(&"capability-baseline-v1") && !caps.contains(&"team-capability-baseline");
    let mut peer: Vec<&str> = caps.to_vec();
    if compressed
        && !absent.contains(&"pending-approval-v1")
        && !peer.contains(&"pending-approval-v1")
    {
        peer.push("pending-approval-v1");
    }
    peer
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
    payload: openbot_signal::signal::Payload,
) -> Vec<(String, openbot_signal::signal::Payload)> {
    use openbot_signal::signal::Payload;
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

/// `files` channel control frames (`file-open`, `file-ack`, `file-complete`,
/// `file-cancel`) handled by the staging store.
fn handle_files(ctx: &Ctx, payload: &str) -> Vec<(String, openbot_signal::signal::Payload)> {
    let Ok(frame) = serde_json::from_str::<Value>(payload) else {
        eprintln!("rpc: files invalid_json result=error");
        return Vec::new();
    };
    let replies = ctx.files.control(&frame);
    let mut out = Vec::new();
    for reply in replies {
        match serde_json::to_string(&reply) {
            Ok(text) => out.push((
                "files".to_string(),
                openbot_signal::signal::Payload::Text(text),
            )),
            Err(_) => eprintln!("rpc: files reply encode failed"),
        }
    }
    out
}

/// One binary file chunk: replies with an ack every megabyte or a cancel.
fn handle_file_chunk(ctx: &Ctx, bytes: &[u8]) -> Vec<(String, openbot_signal::signal::Payload)> {
    let replies = ctx.files.chunk(bytes);
    let mut out = Vec::new();
    for reply in replies {
        match serde_json::to_string(&reply) {
            Ok(text) => out.push((
                "files".to_string(),
                openbot_signal::signal::Payload::Text(text),
            )),
            Err(_) => eprintln!("rpc: files reply encode failed"),
        }
    }
    out
}

/// Text-only convenience wrapper used by cross-crate unit tests.
/// Not `#[cfg(test)]`: dependencies are compiled without `cfg(test)`, so a
/// test-gated definition here is invisible to the feature crates' tests
/// (E0432 in 59 files after the crate split).
pub async fn handle_text(ctx: &Ctx, channel: &str, payload: &str) -> Vec<(String, String)> {
    handle(
        ctx,
        channel,
        openbot_signal::signal::Payload::Text(payload.to_string()),
    )
    .await
    .into_iter()
    .filter_map(|(kind, payload)| payload.text().map(|text| (kind, text.to_string())))
    .collect()
}

/// One in-flight request: waiters subscribe and receive the same response
/// frame the executor produced (spec §4.1 idempotency).
enum IdempotencyStart {
    Cached(String),
    Wait(Arc<IdempotencySlot>),
    Run(Arc<IdempotencySlot>),
}

/// Spec §4.1: ≤1000 entries / 4 Mi characters, non-GET only.
const KEPT_RESPONSES: usize = 1000;
const KEPT_RESPONSE_CHARS: usize = 4 * 1024 * 1024;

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

/// Canonical JSON for hashing: object keys sorted recursively, so two
/// serialisations of the same payload hash alike regardless of the key
/// order the peer happened to send.
fn canonical_json(value: &Value, out: &mut String) {
    match value {
        Value::Object(map) => {
            let mut keys: Vec<&String> = map.keys().collect();
            keys.sort();
            out.push('{');
            for (index, key) in keys.iter().enumerate() {
                if index > 0 {
                    out.push(',');
                }
                out.push_str(&serde_json::to_string(key).unwrap_or_default());
                out.push(':');
                canonical_json(&map[*key], out);
            }
            out.push('}');
        }
        Value::Array(items) => {
            out.push('[');
            for (index, item) in items.iter().enumerate() {
                if index > 0 {
                    out.push(',');
                }
                canonical_json(item, out);
            }
            out.push(']');
        }
        other => out.push_str(&other.to_string()),
    }
}

/// FNV-1a (64-bit) over the canonical payload. A plain non-crypto hash
/// is enough here: it only separates cache entries, it authenticates
/// nothing, and no new dependency is worth a cache key.
fn payload_hash(payload: &Value) -> u64 {
    let mut canonical = String::new();
    canonical_json(payload, &mut canonical);
    let mut hash: u64 = 0xcbf2_9ce4_8422_2325;
    for byte in canonical.as_bytes() {
        hash ^= u64::from(*byte);
        hash = hash.wrapping_mul(0x0000_0100_0000_01b3);
    }
    hash
}

/// Idempotency cache key: the request id *and* a hash of the payload.
/// Keying on the request id alone replayed the first response for a
/// reused id carrying a different request (the second write silently
/// never ran); with the hash, only a true retry (same id, same payload)
/// replays or joins, and a different payload under a reused id executes
/// as its own request.
///
/// Limitation: peer identity is not available at this layer (`handle_rpc`
/// sees only the frame), so the key cannot include which peer sent it.
/// Two peers reusing the same request id with the same payload would
/// share an entry; request ids are peer-generated UUIDs in practice, so
/// the collision needs a deliberate or broken peer. Scoping by peer
/// needs the transport to pass an identity down — out of scope here.
fn idempotency_key(request_id: &str, payload: &Value) -> String {
    format!("{request_id}\u{1f}{:016x}", payload_hash(payload))
}

/// Only non-GET `http.request` calls are cached (spec §4.1).
fn cacheable_write(payload: &Value) -> bool {
    payload
        .get("method")
        .and_then(Value::as_str)
        .map(|method| !method.eq_ignore_ascii_case("GET"))
        .unwrap_or(false)
}

async fn handle_rpc(ctx: &Ctx, payload: &str) -> Vec<(String, openbot_signal::signal::Payload)> {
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
    // in-flight operation. The key carries a payload hash (see
    // `idempotency_key`), so a reused request id with a different payload
    // is a new request, not a replay of the first one.
    let cache_key = if operation == "http.request" && cacheable_write(&rpc_payload) {
        Some(idempotency_key(&request_id, &rpc_payload))
    } else {
        None
    };
    let mut run_slot: Option<Arc<IdempotencySlot>> = None;
    if let Some(key) = cache_key.as_deref() {
        match idempotency_begin(key) {
            IdempotencyStart::Cached(frame) => {
                eprintln!("rpc: op={operation} result=cached");
                return vec![(
                    "rpc".to_string(),
                    openbot_signal::signal::Payload::Text(frame),
                )];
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
                frames.push((
                    "rpc".to_string(),
                    openbot_signal::signal::Payload::Text(frame),
                ));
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

/// Parsed once and borrowed by all four ordered dispatch slices.
#[derive(Clone, Copy)]
struct DispatchRequest<'a> {
    method: &'a str,
    seg: &'a [&'a str],
    body: &'a Value,
    query: &'a [(String, String)],
    request_id: &'a str,
    normalized: &'a str,
    body_transfer: &'a Option<String>,
    object: &'a serde_json::Map<String, Value>,
}

/// `http.request` dispatch. Returns `(result, event_frames)` where result is
/// `{status, body}` per SS4.1.
async fn dispatch_http(
    ctx: &Ctx,
    request_id: &str,
    payload: &Value,
) -> Result<(Value, Vec<(String, openbot_signal::signal::Payload)>), RpcError> {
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
    let absent: Vec<&str> = object
        .get("absent")
        .and_then(Value::as_array)
        .map(|list| list.iter().filter_map(Value::as_str).collect())
        .unwrap_or_default();
    // Capability negotiation for the pending registry: a peer that
    // announces the approval UI may be asked to answer permission
    // requests (see `acp::PendingRequest`). A v10 peer sends the baseline
    // compressed: `capability-baseline-v1` is omitted and only the
    // baseline capabilities it does NOT serve are listed in `absent`
    // (`encodeTeamCapabilitiesV10` in `team-protocol/current.ts`), so the
    // marker's absence is what tells a compressed list from a flat one.
    ctx.acp
        .note_client_capabilities(&peer_capabilities(&caps, &absent));
    let segments: Vec<String> = normalized
        .split('/')
        .filter(|seg| !seg.is_empty())
        .map(percent_decode)
        .collect();

    let seg: Vec<&str> = segments.iter().map(String::as_str).collect();
    let request = DispatchRequest {
        method: &method,
        seg: &seg,
        body: &body,
        query: &query,
        request_id,
        normalized: &normalized,
        body_transfer: &body_transfer,
        object,
    };
    if let Some(r) = dispatch_part1(ctx, request).await? {
        return Ok(r);
    }
    if let Some(r) = dispatch_part2(ctx, request).await? {
        return Ok(r);
    }
    if let Some(r) = dispatch_part3(ctx, request).await? {
        return Ok(r);
    }
    dispatch_part4(ctx, request).await
}
