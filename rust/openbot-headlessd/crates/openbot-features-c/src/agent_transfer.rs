//! Agent transfer (`agent-import-v1`, `agent-import-v2`,
//! `hermes-import-v1`, `agent-install-v1`, `agent-publish-v1`,
//! `agent-update-v1`): an honest 400, not a fake import / install /
//! publish pipeline.
//!
//! Wire contracts: `packages/contracts/src/team-protocol/agent-import-v1.ts`
//! (`AGENT_IMPORT_ROUTES` / `AGENT_IMPORT_CODECS`),
//! `agent-import-v2.ts`, `hermes-import-v1.ts`, `agent-install-v1.ts`,
//! `agent-publish-v1.ts` and `agent-update-v1.ts` — fifteen POST routes
//! in total. `acp-registry-v1` is deliberately NOT here: lane L7 owns it
//! (`acp_registry.rs`, arms in `dispatch_part4`).
//!
//! This host has no producer for any of these routes:
//!
//! * Agent import (v1/v2) needs the Bun `agentImport` service: staging an
//!   export zip (v1, up to 100 MiB) or chunked upload parts (v2, 8 MiB
//!   chunks) on disk, parsing the export, and creating agents and channels
//!   from it. This host has no upload staging area and no import service.
//! * Hermes import needs the Bun `hermesImport` service: reading the
//!   Hermes home directory (`~/.hermes` profiles) and mapping profiles to
//!   agents. This host has no Hermes home to read and no such service.
//! * Marketplace install / template install / marketplace update / template
//!   publish need the Bun `marketplaceAgents` service (verified purchase
//!   receipts, marketplace listing fetch) and the `agentTemplates` service
//!   (template store, `expectedUpdatedAt` optimistic concurrency, share
//!   URLs). Marketplace install/publish is a **refused family** in
//!   ROADMAP P1.5, so none of it is implemented here on purpose: no
//!   download, no receipt verification, no agent created from a listing,
//!   no publication.
//!
//! The Bun team API answers exactly the same way when its service or the
//! capability is absent: `routeAgentImport`, `routeHermesImport`,
//! `routeAgentInstall` and `routeAgentPublish` check the service and the
//! capability *before* parsing the body and throw `400` (`…Unsupported`).
//! So this module mirrors that: every route is a `400 invalid_request`
//! with the Bun `error.team.*` message, regardless of the body, and none
//! of the six capabilities is announced in `/v1/compatibility`. A 200
//! with an empty preview (or an echo of the request) would claim an
//! import/install pipeline that does not exist.
//!
//! The request/response shapes below are the contract shapes, kept as
//! typed structs so a future real implementation (or the next lane) can
//! reuse them — and so the unit tests pin them. The handlers never parse
//! the body; the parse is tested directly against the structs.

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde::{Deserialize, Serialize};

/// Agent import (`agent-import-v1` + `agent-import-v2`): 400
/// `invalid_request`, with the Bun `error.team.agentImportUnsupported`
/// message. Covers the v1 `stage` / `apply` / `discard` routes and the
/// v2 `open` / `chunk` / `stage` routes — Bun throws the same error for
/// both versions when the import service or capability is absent.
pub fn unavailable_import() -> RpcError {
    invalid_request("Importing agents is not supported by this connection.")
}

/// Hermes import (`hermes-import-v1`): 400 `invalid_request`, with the
/// Bun `error.team.hermesImportUnsupported` message. Covers the `read` /
/// `apply` / `discard` routes.
pub fn unavailable_hermes() -> RpcError {
    invalid_request("This connection cannot import Hermes profiles from the server.")
}

/// Agent install (`agent-install-v1`): 400 `invalid_request`, with the
/// Bun `error.team.agentInstallUnsupported` message. Covers
/// `install-marketplace` and `install-template`.
pub fn unavailable_install() -> RpcError {
    invalid_request("Adding agents is not supported by this connection.")
}

/// Agent publish (`agent-publish-v1`): 400 `invalid_request`, with the
/// Bun `error.team.agentPublishUnsupported` message. Covers
/// `template-preview`, `template-publish` and `template-unpublish`.
pub fn unavailable_publish() -> RpcError {
    invalid_request("Publishing agents is not supported by this connection.")
}

/// Agent update (`agent-update-v1`): 400 `invalid_request`, with the
/// Bun `error.team.agentUpdateUnsupported` message. Covers
/// `update-marketplace`.
pub fn unavailable_update() -> RpcError {
    invalid_request("Updating agents is not supported by this connection.")
}

// ---------------------------------------------------------------------------
// Request / response shapes (contract codecs, wire field names in camelCase).
// Lengths, key patterns and list maxima live in the contract codecs
// (`admin-wire` decoders, `ipc-agent-import.ts`, `ipc-hermes-import.ts`)
// and are enforced by a real implementation, not by these structs.
// ---------------------------------------------------------------------------

/// One agent in an import preview (`AGENT_IMPORT_PREVIEW.agents`).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct AgentImportPreviewAgent {
    pub key: String,
    pub name: String,
    pub title: String,
    pub description: String,
    pub skill_count: u64,
    pub routine_count: u64,
    pub memory_count: u64,
    pub file_count: u64,
    pub file_bytes: u64,
    pub name_exists: bool,
}

/// One channel in an import preview (`AGENT_IMPORT_PREVIEW.channels`).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct AgentImportPreviewChannel {
    pub key: String,
    pub name: String,
    pub title: String,
    pub member_keys: Vec<String>,
    pub lead_key: Option<String>,
    pub memory_count: u64,
    pub routine_count: u64,
}

/// The staged-import preview: response of `agent-import-v1` `stage` and
/// `agent-import-v2` `stage`. The v1 `stage` request itself is the raw
/// export zip (up to 100 MiB), not JSON, so it has no request struct.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct AgentImportPreview {
    pub token: String,
    pub source_app: String,
    pub exported_at: Option<String>,
    pub agents: Vec<AgentImportPreviewAgent>,
    pub channels: Vec<AgentImportPreviewChannel>,
    pub warnings: Vec<String>,
}

/// Request of `agent-import-v1` `apply`: the staged token, the selected
/// agent/channel keys, and the timezone new routines are created in.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ApplyAgentImportRequest {
    pub token: String,
    pub keys: Vec<String>,
    pub channel_keys: Vec<String>,
    pub timezone: String,
}

/// One skipped agent or channel in an import result.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ImportSkipped {
    pub key: String,
    pub name: String,
    pub reason: String,
}

/// One channel created by an import (`AgentImportResult.channels`).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct AgentImportChannel {
    pub id: String,
    pub name: String,
}

/// An agent created by an install, update or import: `{agentId, name}`.
/// Shared by the install/update responses and the import result agents.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct InstalledAgent {
    pub agent_id: String,
    pub name: String,
}

/// Response of `agent-import-v1` `apply` and `hermes-import-v1` `apply`:
/// created agents/channels, skipped entries and warnings. The Hermes
/// result always carries empty `channels` / `skippedChannels`.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct AgentImportResult {
    pub agents: Vec<InstalledAgent>,
    pub skipped: Vec<ImportSkipped>,
    pub channels: Vec<AgentImportChannel>,
    pub skipped_channels: Vec<ImportSkipped>,
    pub warnings: Vec<String>,
}

/// Request of the `discard` routes (`agent-import-v1` and
/// `hermes-import-v1` share the shape): drop the staged preview.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DiscardImportRequest {
    pub token: String,
}

/// Request of `agent-import-v2` `open`: the total upload size in bytes.
/// Response is [`OpenUploadResponse`].
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct OpenUploadRequest {
    pub size: u64,
}

/// Response of `agent-import-v2` `open`: the upload id the chunk and
/// stage routes refer to.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct OpenUploadResponse {
    pub upload_id: String,
}

/// Query of `agent-import-v2` `chunk`: `?upload=<id>&offset=<n>`, built
/// by `agentImportV2ChunkPath` in the contract. The chunk itself travels
/// as the raw request body (up to 8 MiB), not as JSON.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct AgentImportV2ChunkQuery {
    pub upload: String,
    pub offset: u64,
}

impl AgentImportV2ChunkQuery {
    /// Parses the chunk query the way Bun does: `offset` must be digits
    /// only and a safe integer, `upload` a non-empty identifier
    /// (at most 128 UTF-16 units, the `identifier` bound in
    /// `admin-wire`).
    pub fn from_query(query: &[(String, String)]) -> Result<Self, RpcError> {
        let upload = query
            .iter()
            .find(|(key, _)| key == "upload")
            .map(|(_, value)| value.as_str())
            .unwrap_or("");
        let offset = query
            .iter()
            .find(|(key, _)| key == "offset")
            .map(|(_, value)| value.as_str())
            .unwrap_or("");
        if upload.is_empty() || !utf16_len_ok(upload, 128) {
            return Err(invalid_request("upload is invalid"));
        }
        if offset.is_empty() || !offset.bytes().all(|byte| byte.is_ascii_digit()) {
            return Err(invalid_request("offset is invalid"));
        }
        let offset: u64 = offset
            .parse()
            .map_err(|_| invalid_request("offset is invalid"))?;
        if offset > 9_007_199_254_740_991 {
            return Err(invalid_request("offset is invalid"));
        }
        Ok(Self {
            upload: upload.to_string(),
            offset,
        })
    }
}

/// Response of `agent-import-v2` `chunk`: bytes received so far.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ChunkResponse {
    pub received: u64,
}

/// Request of `agent-import-v2` `stage`: stage the finished upload into
/// a preview. Response is [`AgentImportPreview`].
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct StageUploadRequest {
    pub upload_id: String,
}

// ---------------------------------------------------------------------------
// hermes-import-v1
// ---------------------------------------------------------------------------

/// Item kind in a Hermes profile (`HERMES_IMPORT_ITEM_KINDS`).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum HermesImportItemKind {
    Instructions,
    Memories,
    Skills,
    Skill,
    BuiltInSkills,
    McpServer,
    Routines,
    Routine,
    Terminal,
    Gateway,
    Secrets,
    History,
}

/// Item status in a Hermes profile (`HERMES_IMPORT_ITEM_STATUSES`).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum HermesImportItemStatus {
    Ready,
    Approve,
    Skipped,
}

/// Skip reason in a Hermes profile (`HERMES_IMPORT_REASONS`).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum HermesImportReason {
    DefaultSoul,
    Scripts,
    UnsafeFile,
    InvalidSkill,
    DuplicateSkill,
    BuiltIn,
    McpOff,
    McpNameTaken,
    RoutineSchedule,
    RoutineScript,
    TerminalBackend,
    Gateway,
    Secrets,
    History,
}

/// One importable item in a Hermes profile.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct HermesImportItem {
    pub id: String,
    pub kind: HermesImportItemKind,
    pub status: HermesImportItemStatus,
    pub names: Vec<String>,
    pub count: u64,
    pub reason: Option<HermesImportReason>,
}

/// The agent a Hermes profile is already linked to, if any.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct HermesImportProfileAgent {
    pub id: String,
    pub name: String,
}

/// One Hermes profile in the read preview.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct HermesImportProfile {
    pub key: String,
    pub name: String,
    pub path: String,
    pub model: Option<String>,
    pub agent: Option<HermesImportProfileAgent>,
    pub items: Vec<HermesImportItem>,
}

/// The Hermes read preview: response of `hermes-import-v1` `read`
/// (nullable — `null` when there is no Hermes home to read). The `read`
/// request itself is empty.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct HermesImportPreview {
    pub token: String,
    pub home: String,
    pub profiles: Vec<HermesImportProfile>,
}

/// One profile selection in an `apply` request: the profile key and the
/// item ids allowed in.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ApplyHermesImportProfile {
    pub key: String,
    pub allow: Vec<String>,
}

/// Request of `hermes-import-v1` `apply`. Response is
/// [`AgentImportResult`] (with empty channels).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ApplyHermesImportRequest {
    pub token: String,
    pub profiles: Vec<ApplyHermesImportProfile>,
}

// ---------------------------------------------------------------------------
// agent-install-v1 / agent-update-v1
// ---------------------------------------------------------------------------

/// Request of `install-marketplace`: the listing to install, the
/// timezone new routines are created in, and the verified purchase
/// receipt. Response is [`InstalledAgent`].
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct InstallMarketplaceRequest {
    pub listing_id: String,
    pub timezone: String,
    pub receipt_id: String,
}

/// Request of `install-template`: the template to install, the timezone
/// new routines are created in, and the template version the client saw
/// (`expectedUpdatedAt`, optimistic concurrency). Response is
/// [`InstalledAgent`].
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct InstallTemplateRequest {
    pub template_id: String,
    pub timezone: String,
    pub expected_updated_at: String,
}

/// Request of `update-marketplace`: the agent to update, the listing to
/// update it from, and the timezone. Bun reuses the marketplace install
/// parser with a generated receipt id. Response is [`InstalledAgent`].
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct UpdateMarketplaceRequest {
    pub agent_id: String,
    pub listing_id: String,
    pub timezone: String,
}

// ---------------------------------------------------------------------------
// agent-publish-v1
// ---------------------------------------------------------------------------

/// Avatar image mime type in a template preview (base64 data alongside).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub enum AvatarMimeType {
    #[serde(rename = "image/png")]
    Png,
    #[serde(rename = "image/jpeg")]
    Jpeg,
    #[serde(rename = "image/webp")]
    Webp,
}

/// Avatar image in a template preview: mime type plus base64 data
/// (at most 699,052 chars, 512 KiB of image bytes).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct AvatarImage {
    pub mime_type: AvatarMimeType,
    pub data: String,
}

/// A skill in a template preview, tagged by `kind`: a marketplace skill
/// (referenced by id) or an embedded one (markdown included).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "kind")]
pub enum TemplateSkill {
    #[serde(rename = "marketplace")]
    Marketplace {
        #[serde(rename = "skillId")]
        skill_id: String,
        #[serde(rename = "versionId")]
        version_id: String,
        slug: String,
        name: String,
        version: u64,
    },
    #[serde(rename = "embedded")]
    Embedded {
        slug: String,
        name: String,
        markdown: String,
    },
}

/// Interval unit for `interval` and `every` schedules.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum IntervalUnit {
    Minutes,
    Hours,
    Days,
}

/// Interval unit for the `every` time in an `advanced` schedule
/// (no `days` there).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum TimeUnit {
    Minutes,
    Hours,
}

/// Day selector of an `advanced` schedule.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "kind")]
pub enum AdvancedDays {
    #[serde(rename = "every-day")]
    EveryDay,
    #[serde(rename = "days-of-week")]
    DaysOfWeek { days: Vec<u64> },
    #[serde(rename = "days-of-month")]
    DaysOfMonth { days: Vec<u64> },
}

/// Time selector of an `advanced` schedule.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "kind")]
pub enum AdvancedTime {
    #[serde(rename = "at-time")]
    AtTime { time: String },
    #[serde(rename = "every")]
    Every { amount: u64, unit: TimeUnit },
}

/// A routine schedule in a template preview, tagged by `kind`.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "kind")]
pub enum TemplateSchedule {
    #[serde(rename = "hourly")]
    Hourly { minute: u64 },
    #[serde(rename = "daily")]
    Daily { time: String },
    #[serde(rename = "weekdays")]
    Weekdays { time: String },
    #[serde(rename = "weekly")]
    Weekly { weekday: u64, time: String },
    #[serde(rename = "monthly")]
    Monthly { day: u64, time: String },
    #[serde(rename = "interval")]
    Interval {
        amount: u64,
        unit: IntervalUnit,
        #[serde(rename = "anchorAt")]
        anchor_at: String,
    },
    #[serde(rename = "advanced")]
    Advanced {
        months: Vec<u64>,
        days: AdvancedDays,
        time: AdvancedTime,
    },
    #[serde(rename = "custom")]
    Custom { expression: String },
}

/// A routine in a template preview.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TemplateRoutine {
    pub name: String,
    pub instruction: String,
    pub active: bool,
    pub schedule: TemplateSchedule,
}

/// A publication: response of `template-publish`, and the `publication`
/// field of a preview when the agent is already published.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Publication {
    pub template_id: String,
    pub share_url: String,
    pub published_at: String,
}

/// Response of `template-preview`: everything the marketplace listing
/// would show for the agent.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TemplatePreview {
    pub agent_id: String,
    pub name: String,
    pub title: String,
    pub description: String,
    pub avatar_seed: String,
    pub avatar_hue: Option<u64>,
    pub avatar_image: Option<AvatarImage>,
    pub skills: Vec<TemplateSkill>,
    pub routines: Vec<TemplateRoutine>,
    pub updated_at: Option<String>,
    pub publication: Option<Publication>,
    pub skills_error: Option<String>,
}

/// Request of `template-preview` and `template-unpublish`: the agent.
/// The preview response is [`TemplatePreview`]; unpublish answers `{}`.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TemplateAgentRequest {
    pub agent_id: String,
}

/// Request of `template-publish`: the agent and the share card image
/// (base64 PNG, nullable — required on the wire, `null` means no card).
/// Response is [`Publication`].
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PublishTemplateRequest {
    pub agent_id: String,
    pub card: Option<String>,
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use serde_json::{json, Value};
    use std::{
        path::{Path, PathBuf},
        sync::Arc,
    };

    const IMPORT_MESSAGE: &str = "Importing agents is not supported by this connection.";
    const HERMES_MESSAGE: &str = "This connection cannot import Hermes profiles from the server.";
    const INSTALL_MESSAGE: &str = "Adding agents is not supported by this connection.";
    const PUBLISH_MESSAGE: &str = "Publishing agents is not supported by this connection.";
    const UPDATE_MESSAGE: &str = "Updating agents is not supported by this connection.";

    const CAPABILITIES: [&str; 6] = [
        "agent-import-v1",
        "agent-import-v2",
        "hermes-import-v1",
        "agent-install-v1",
        "agent-publish-v1",
        "agent-update-v1",
    ];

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

    /// One `http.request` round-trip with a fresh requestId (the idempotency
    /// cache is process-wide, so reused ids would replay cached frames).
    async fn rpc_frame(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("agent-transfer-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": method,
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        let frames = handle_text(ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(key, _)| key == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    /// The honest-400 shape: 400 `invalid_request` with the Bun message
    /// and no `result`, whatever the body.
    fn assert_unavailable(frame: &Value, message: &str, path: &str, body: &Value) {
        assert_eq!(frame["error"]["status"], 400, "{path} {body}: {frame}");
        assert_eq!(
            frame["error"]["code"], "invalid_request",
            "{path} {body}: {frame}"
        );
        assert_eq!(frame["error"]["message"], message, "{path} {body}: {frame}");
        assert!(
            frame.get("result").is_none(),
            "{path} {body} must not claim success: {frame}"
        );
    }

    /// The route answers the honest 400 for a well-formed body, an empty
    /// body and garbage alike — the service check comes before any parse.
    async fn assert_route_unavailable(ctx: &Ctx, path: &str, message: &str, well_formed: Value) {
        for body in [well_formed, json!({}), json!("not an object")] {
            let frame = rpc_frame(ctx, "POST", path, body.clone()).await;
            assert_unavailable(&frame, message, path, &body);
        }
    }

    fn sample_preview_json() -> Value {
        json!({
            "token": "tok-1",
            "sourceApp": "OpenBot",
            "exportedAt": "2026-12-11T00:00:00Z",
            "agents": [{
                "key": "agent-a", "name": "Agent A", "title": "Title A",
                "description": "Desc", "skillCount": 2, "routineCount": 1,
                "memoryCount": 0, "fileCount": 3, "fileBytes": 4096,
                "nameExists": false,
            }],
            "channels": [{
                "key": "chan-a", "name": "Chan A", "title": "Title C",
                "memberKeys": ["agent-a"], "leadKey": null,
                "memoryCount": 0, "routineCount": 0,
            }],
            "warnings": ["w1"],
        })
    }

    fn sample_hermes_preview_json() -> Value {
        json!({
            "token": "tok-1",
            "home": "/home/user/.hermes",
            "profiles": [{
                "key": "profile-1", "name": "Profile 1",
                "path": "/home/user/.hermes/profiles/profile-1",
                "model": "opencode/claude",
                "agent": {"id": "a1", "name": "Agent A"},
                "items": [
                    {
                        "id": "instructions", "kind": "instructions",
                        "status": "ready", "names": ["SOUL.md"],
                        "count": 1, "reason": null,
                    },
                    {
                        "id": "skills-x", "kind": "skills", "status": "approve",
                        "names": ["s1"], "count": 1, "reason": "duplicateSkill",
                    },
                ],
            }],
        })
    }

    fn sample_template_preview_json() -> Value {
        json!({
            "agentId": "a1", "name": "Agent A", "title": "Title",
            "description": "Desc", "avatarSeed": "seed-1", "avatarHue": 120,
            "avatarImage": {"mimeType": "image/png", "data": "iVBORw0KGgo="},
            "skills": [
                {
                    "kind": "marketplace", "skillId": "s1", "versionId": "v1",
                    "slug": "s1", "name": "Skill 1", "version": 2,
                },
                {"kind": "embedded", "slug": "s2", "name": "Skill 2", "markdown": "# hi"},
            ],
            "routines": [
                {
                    "name": "R1", "instruction": "do it", "active": true,
                    "schedule": {"kind": "daily", "time": "09:00"},
                },
                {
                    "name": "R2", "instruction": "do it weekly", "active": false,
                    "schedule": {
                        "kind": "advanced", "months": [1, 2],
                        "days": {"kind": "days-of-week", "days": [1, 5]},
                        "time": {"kind": "every", "amount": 2, "unit": "hours"},
                    },
                },
            ],
            "updatedAt": "2026-12-11T00:00:00Z",
            "publication": null,
            "skillsError": null,
        })
    }

    #[tokio::test]
    async fn agent_import_stage_is_an_honest_400() {
        let dir = scratch("agent-transfer-import-stage");
        let ctx = ctx_for(&dir);
        assert_route_unavailable(&ctx, "/v1/agent-import/stage", IMPORT_MESSAGE, json!({})).await;

        // The stage request is the raw export zip, not JSON; the response
        // shape is the preview.
        let preview: AgentImportPreview =
            serde_json::from_value(sample_preview_json()).expect("preview parses");
        assert_eq!(preview.token, "tok-1");
        assert_eq!(preview.agents.len(), 1);
        assert_eq!(preview.agents[0].skill_count, 2);
        assert_eq!(preview.channels[0].lead_key, None);
        let mut missing_token = sample_preview_json();
        missing_token.as_object_mut().unwrap().remove("token");
        assert!(serde_json::from_value::<AgentImportPreview>(missing_token).is_err());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_import_apply_is_an_honest_400() {
        let dir = scratch("agent-transfer-import-apply");
        let ctx = ctx_for(&dir);
        assert_route_unavailable(
            &ctx,
            "/v1/agent-import/apply",
            IMPORT_MESSAGE,
            json!({"token": "tok-1", "keys": ["agent-a"], "channelKeys": [], "timezone": "America/Fortaleza"}),
        )
        .await;

        let request: ApplyAgentImportRequest = serde_json::from_value(json!({
            "token": "tok-1", "keys": ["agent-a"], "channelKeys": ["chan-a"],
            "timezone": "America/Fortaleza",
        }))
        .expect("apply request parses");
        assert_eq!(request.keys, vec!["agent-a"]);
        assert!(serde_json::from_value::<ApplyAgentImportRequest>(
            json!({"token": "tok-1", "channelKeys": [], "timezone": "America/Fortaleza"})
        )
        .is_err());
        assert!(serde_json::from_value::<ApplyAgentImportRequest>(
            json!({"token": "tok-1", "keys": "agent-a", "channelKeys": [], "timezone": "America/Fortaleza"})
        )
        .is_err());
        let result: AgentImportResult = serde_json::from_value(json!({
            "agents": [{"agentId": "a1", "name": "Agent A"}],
            "skipped": [{"key": "agent-b", "name": "Agent B", "reason": "name taken"}],
            "channels": [{"id": "c1", "name": "Chan A"}],
            "skippedChannels": [],
            "warnings": [],
        }))
        .expect("apply result parses");
        assert_eq!(result.agents[0].agent_id, "a1");
        assert_eq!(result.skipped[0].reason, "name taken");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_import_discard_is_an_honest_400() {
        let dir = scratch("agent-transfer-import-discard");
        let ctx = ctx_for(&dir);
        assert_route_unavailable(
            &ctx,
            "/v1/agent-import/discard",
            IMPORT_MESSAGE,
            json!({"token": "tok-1"}),
        )
        .await;

        let request: DiscardImportRequest =
            serde_json::from_value(json!({"token": "tok-1"})).expect("discard request parses");
        assert_eq!(request.token, "tok-1");
        assert!(serde_json::from_value::<DiscardImportRequest>(json!({})).is_err());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_import_v2_open_is_an_honest_400() {
        let dir = scratch("agent-transfer-import-v2-open");
        let ctx = ctx_for(&dir);
        assert_route_unavailable(
            &ctx,
            "/v1/agent-import/v2/open",
            IMPORT_MESSAGE,
            json!({"size": 1024}),
        )
        .await;

        let request: OpenUploadRequest =
            serde_json::from_value(json!({"size": 1024})).expect("open request parses");
        assert_eq!(request.size, 1024);
        assert!(serde_json::from_value::<OpenUploadRequest>(json!({"size": -1})).is_err());
        let response: OpenUploadResponse =
            serde_json::from_value(json!({"uploadId": "u1"})).expect("open response parses");
        assert_eq!(response.upload_id, "u1");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_import_v2_chunk_is_an_honest_400() {
        let dir = scratch("agent-transfer-import-v2-chunk");
        let ctx = ctx_for(&dir);
        // The chunk travels as raw bytes with ?upload=&offset=; the
        // dispatcher strips the query before matching, and the service
        // check comes before any offset validation.
        for path in [
            "/v1/agent-import/v2/chunk?upload=u1&offset=0",
            "/v1/agent-import/v2/chunk?upload=u1&offset=abc",
            "/v1/agent-import/v2/chunk",
        ] {
            let frame = rpc_frame(&ctx, "POST", path, json!({})).await;
            assert_unavailable(&frame, IMPORT_MESSAGE, path, &json!({}));
        }

        let query = AgentImportV2ChunkQuery::from_query(&[
            ("upload".to_string(), "u1".to_string()),
            ("offset".to_string(), "8".to_string()),
        ])
        .expect("chunk query parses");
        assert_eq!(query.upload, "u1");
        assert_eq!(query.offset, 8);
        for bad in [
            vec![],
            vec![("offset".to_string(), "0".to_string())],
            vec![
                ("upload".to_string(), "u1".to_string()),
                ("offset".to_string(), "abc".to_string()),
            ],
            vec![
                ("upload".to_string(), "u1".to_string()),
                ("offset".to_string(), "-1".to_string()),
            ],
            vec![
                ("upload".to_string(), "u1".to_string()),
                ("offset".to_string(), "9007199254740992".to_string()),
            ],
            vec![
                ("upload".to_string(), "u".repeat(129)),
                ("offset".to_string(), "0".to_string()),
            ],
        ] {
            assert!(
                AgentImportV2ChunkQuery::from_query(&bad).is_err(),
                "{bad:?}"
            );
        }
        let response: ChunkResponse =
            serde_json::from_value(json!({"received": 8})).expect("chunk response parses");
        assert_eq!(response.received, 8);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_import_v2_stage_is_an_honest_400() {
        let dir = scratch("agent-transfer-import-v2-stage");
        let ctx = ctx_for(&dir);
        assert_route_unavailable(
            &ctx,
            "/v1/agent-import/v2/stage",
            IMPORT_MESSAGE,
            json!({"uploadId": "u1"}),
        )
        .await;

        let request: StageUploadRequest =
            serde_json::from_value(json!({"uploadId": "u1"})).expect("stage request parses");
        assert_eq!(request.upload_id, "u1");
        assert!(serde_json::from_value::<StageUploadRequest>(json!({})).is_err());
        let preview: AgentImportPreview =
            serde_json::from_value(sample_preview_json()).expect("preview parses");
        assert_eq!(preview.source_app, "OpenBot");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn hermes_import_read_is_an_honest_400() {
        let dir = scratch("agent-transfer-hermes-read");
        let ctx = ctx_for(&dir);
        assert_route_unavailable(&ctx, "/v1/hermes-import/read", HERMES_MESSAGE, json!({})).await;

        // The read request is empty; the response is a nullable preview.
        let preview: HermesImportPreview =
            serde_json::from_value(sample_hermes_preview_json()).expect("preview parses");
        assert_eq!(preview.home, "/home/user/.hermes");
        assert_eq!(
            preview.profiles[0].items[1].reason,
            Some(HermesImportReason::DuplicateSkill)
        );
        let none: Option<HermesImportPreview> =
            serde_json::from_value(Value::Null).expect("null preview parses");
        assert_eq!(none, None);
        let mut bad_kind = sample_hermes_preview_json();
        bad_kind["profiles"][0]["items"][0]["kind"] = json!("other");
        assert!(serde_json::from_value::<HermesImportPreview>(bad_kind).is_err());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn hermes_import_apply_is_an_honest_400() {
        let dir = scratch("agent-transfer-hermes-apply");
        let ctx = ctx_for(&dir);
        assert_route_unavailable(
            &ctx,
            "/v1/hermes-import/apply",
            HERMES_MESSAGE,
            json!({"token": "tok-1", "profiles": [{"key": "profile-1", "allow": ["instructions"]}]}),
        )
        .await;

        let request: ApplyHermesImportRequest = serde_json::from_value(json!({
            "token": "tok-1",
            "profiles": [{"key": "profile-1", "allow": ["instructions", "skills-x"]}],
        }))
        .expect("apply request parses");
        assert_eq!(request.profiles[0].allow.len(), 2);
        assert!(serde_json::from_value::<ApplyHermesImportRequest>(
            json!({"token": "tok-1", "profiles": [{"key": "profile-1", "allow": "instructions"}]})
        )
        .is_err());
        let result: AgentImportResult = serde_json::from_value(json!({
            "agents": [{"agentId": "a1", "name": "Agent A"}],
            "skipped": [],
            "channels": [],
            "skippedChannels": [],
            "warnings": ["w1"],
        }))
        .expect("hermes result parses");
        assert!(result.channels.is_empty());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn hermes_import_discard_is_an_honest_400() {
        let dir = scratch("agent-transfer-hermes-discard");
        let ctx = ctx_for(&dir);
        assert_route_unavailable(
            &ctx,
            "/v1/hermes-import/discard",
            HERMES_MESSAGE,
            json!({"token": "tok-1"}),
        )
        .await;

        let request: DiscardImportRequest =
            serde_json::from_value(json!({"token": "tok-1"})).expect("discard request parses");
        assert_eq!(request.token, "tok-1");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_install_marketplace_is_an_honest_400() {
        let dir = scratch("agent-transfer-install-marketplace");
        let ctx = ctx_for(&dir);
        assert_route_unavailable(
            &ctx,
            "/v1/admin/agents/install-marketplace",
            INSTALL_MESSAGE,
            json!({"listingId": "l1", "timezone": "America/Fortaleza", "receiptId": "r1"}),
        )
        .await;

        let request: InstallMarketplaceRequest = serde_json::from_value(json!({
            "listingId": "l1", "timezone": "America/Fortaleza", "receiptId": "r1",
        }))
        .expect("install request parses");
        assert_eq!(request.receipt_id, "r1");
        assert!(serde_json::from_value::<InstallMarketplaceRequest>(
            json!({"listingId": "l1", "timezone": "America/Fortaleza"})
        )
        .is_err());
        let installed: InstalledAgent =
            serde_json::from_value(json!({"agentId": "a1", "name": "Agent A"}))
                .expect("install response parses");
        assert_eq!(installed.agent_id, "a1");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_install_template_is_an_honest_400() {
        let dir = scratch("agent-transfer-install-template");
        let ctx = ctx_for(&dir);
        assert_route_unavailable(
            &ctx,
            "/v1/admin/agents/install-template",
            INSTALL_MESSAGE,
            json!({"templateId": "t1", "timezone": "America/Fortaleza", "expectedUpdatedAt": "2026-12-11T00:00:00Z"}),
        )
        .await;

        let request: InstallTemplateRequest = serde_json::from_value(json!({
            "templateId": "t1",
            "timezone": "America/Fortaleza",
            "expectedUpdatedAt": "2026-12-11T00:00:00Z",
        }))
        .expect("install-template request parses");
        assert_eq!(request.template_id, "t1");
        assert!(serde_json::from_value::<InstallTemplateRequest>(
            json!({"templateId": "t1", "timezone": "America/Fortaleza"})
        )
        .is_err());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_publish_preview_is_an_honest_400() {
        let dir = scratch("agent-transfer-publish-preview");
        let ctx = ctx_for(&dir);
        assert_route_unavailable(
            &ctx,
            "/v1/admin/agents/template-preview",
            PUBLISH_MESSAGE,
            json!({"agentId": "a1"}),
        )
        .await;

        let request: TemplateAgentRequest =
            serde_json::from_value(json!({"agentId": "a1"})).expect("preview request parses");
        assert_eq!(request.agent_id, "a1");
        assert!(serde_json::from_value::<TemplateAgentRequest>(json!({})).is_err());
        let preview: TemplatePreview =
            serde_json::from_value(sample_template_preview_json()).expect("preview parses");
        assert_eq!(preview.avatar_hue, Some(120));
        assert!(matches!(
            preview.skills[0],
            TemplateSkill::Marketplace { version: 2, .. }
        ));
        assert!(matches!(
            preview.routines[1].schedule,
            TemplateSchedule::Advanced { .. }
        ));
        assert_eq!(preview.publication, None);
        let mut bad_skill = sample_template_preview_json();
        bad_skill["skills"][0]["kind"] = json!("other");
        assert!(serde_json::from_value::<TemplatePreview>(bad_skill).is_err());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_publish_publish_is_an_honest_400() {
        let dir = scratch("agent-transfer-publish-publish");
        let ctx = ctx_for(&dir);
        assert_route_unavailable(
            &ctx,
            "/v1/admin/agents/template-publish",
            PUBLISH_MESSAGE,
            json!({"agentId": "a1", "card": null}),
        )
        .await;

        let request: PublishTemplateRequest =
            serde_json::from_value(json!({"agentId": "a1", "card": null}))
                .expect("publish request parses");
        assert_eq!(request.card, None);
        assert!(serde_json::from_value::<PublishTemplateRequest>(
            json!({"agentId": "a1", "card": 42})
        )
        .is_err());
        let publication: Publication = serde_json::from_value(json!({
            "templateId": "t1",
            "shareUrl": "https://openbot.run/t/t1",
            "publishedAt": "2026-12-11T00:00:00Z",
        }))
        .expect("publication parses");
        assert_eq!(publication.template_id, "t1");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_publish_unpublish_is_an_honest_400() {
        let dir = scratch("agent-transfer-publish-unpublish");
        let ctx = ctx_for(&dir);
        assert_route_unavailable(
            &ctx,
            "/v1/admin/agents/template-unpublish",
            PUBLISH_MESSAGE,
            json!({"agentId": "a1"}),
        )
        .await;

        let request: TemplateAgentRequest =
            serde_json::from_value(json!({"agentId": "a1"})).expect("unpublish request parses");
        assert_eq!(request.agent_id, "a1");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn agent_update_marketplace_is_an_honest_400() {
        let dir = scratch("agent-transfer-update-marketplace");
        let ctx = ctx_for(&dir);
        assert_route_unavailable(
            &ctx,
            "/v1/admin/agents/update-marketplace",
            UPDATE_MESSAGE,
            json!({"agentId": "a1", "listingId": "l1", "timezone": "America/Fortaleza"}),
        )
        .await;

        let request: UpdateMarketplaceRequest = serde_json::from_value(json!({
            "agentId": "a1", "listingId": "l1", "timezone": "America/Fortaleza",
        }))
        .expect("update request parses");
        assert_eq!(request.agent_id, "a1");
        assert!(serde_json::from_value::<UpdateMarketplaceRequest>(
            json!({"listingId": "l1", "timezone": "America/Fortaleza"})
        )
        .is_err());
        let installed: InstalledAgent =
            serde_json::from_value(json!({"agentId": "a1", "name": "Agent A"}))
                .expect("update response parses");
        assert_eq!(installed.name, "Agent A");

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// The honest failure comes with no capability announcement: the app
    /// must not be told the host can import, install or publish agents.
    #[tokio::test]
    async fn compatibility_does_not_announce_transfer() {
        let dir = scratch("agent-transfer-compat");
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(&ctx, "GET", "/v1/compatibility", Value::Null).await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let capabilities = frame["result"]["body"]["capabilities"]
            .as_array()
            .expect("capabilities array");
        for capability in CAPABILITIES {
            assert!(
                !capabilities.iter().any(|cap| cap == capability),
                "{capability} must not be announced: {frame}"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
