//! Instance transfer (`instance-transfer-v1`): summary and the v1
//! export are real; import is not.
//!
//! `POST /v1/instance-transfer/summary` answers the exact codec shape
//! (`packages/contracts/src/team-protocol/instance-transfer-v1.ts`):
//! `{agents: [{id, name, title, avatarSeed, avatarHue, skillCount,
//! routineCount, memoryCount, fileCount, fileBytes}]}` — ten fields per
//! agent, `avatarUrl` dropped by the codec. The Bun route is admin-only
//! and never reads the body (`route-instance-transfer.ts`); this host
//! has no member roles, so the arm serves it like the other admin
//! routes and ignores the body. Counts mirror
//! `InstanceTransferService.summary` (`instance-transfer-service.ts`):
//! skills from the managed folders, routines/memories from the
//! projection tables, files from a workspace walk that skips
//! `.openbot` and the managed skill folders.
//!
//! `POST /v1/instance-transfer/export` builds the same archive the
//! Bun `prepareExport` builds for the remote (100 MiB) limits — a
//! stored ZIP (`zip_store.rs`, the `ZipPassThrough` subset) whose
//! first entry is the `openbot-transfer.json` manifest
//! (`instance-transfer-manifest.ts`), then per agent the avatar file,
//! the skill folders and, with `includeFiles`, the workspace files —
//! and streams it back over the `files` channel exactly like an
//! attachment download (`download_frames`, `{status, body: null,
//! file}`), the non-JSON response shape of spec SS4.1. Deliberate
//! limits of this lane, each an honest 400 or a documented omission
//! rather than a silent half-export:
//!
//! * `includeSettings: true` is refused per request. Settings (MCP
//!   servers, custom providers/agents, sidebar, routine flows) are
//!   not ported, and exporting without them — or with them but
//!   without the Bun secret-redaction pass — would be a false 200 or
//!   a credential leak. Only `includeSettings: false` exports, with
//!   `settings: null` in the manifest, like the Bun.
//! * `shared` is always `null` and no `shared/` entries are written.
//!   The Bun shared root is `~/OpenBot/Shared`; this host has no such
//!   folder, and its nearest analogue is the userData directory,
//!   which holds `openbot.db` and the settings — exporting that
//!   would leak the whole host state. Nothing from userData, the
//!   database, the settings or the opencode config ever enters the
//!   package; the only userData file read is the agent's own avatar
//!   under `avatars/agents/<id>/`, the convention the duplicate
//!   route already uses.
//! * `includeHistory`, `includeChannelMessages` and
//!   `includeServerPreferences` (accepted by the Bun input parser
//!   beyond the v1 codec fields) are refused when true: history,
//!   channel export and server preferences are not ported. Channels,
//!   `exporter`, `sharedSkills`, `serverPreferences`,
//!   `serverIdentity` and `memberPreferences` are therefore omitted
//!   (all optional in the manifest; the Bun omits them in this mode
//!   too, except channels, which stay a future project), and
//!   `signedIn` is `[]` because this host has no signed-in-provider
//!   store to read — never invented.
//! * Per-agent optional fields with no Rust source are omitted, as
//!   the Bun omits them when absent: `preferences` and
//!   `webhookRoutines` (no port), routine `checkScript` (no column),
//!   memory `inclusion` (no selection store). The optional identity
//!   fields the stored agent JSON does carry (`avatarColor`,
//!   `chatColor`, `liveVoice`, `spokenVoice`, `busyMessageMode`,
//!   `taskLimit`) are copied when valid.
//!
//! Everything else in the family stays unserved on purpose:
//!
//! * The chunked and full-copy export routes
//!   (`instance-transfer-chunks-v1`, `instance-transfer-full-copy-v1`)
//!   are a delimited future project: they need the staging and
//!   resume machinery this host does not have.
//! * Import/apply (`stage`, `apply`, `discard`, the chunk upload
//!   routes and full-copy `apply`) depends on an owner decision: it
//!   creates agents, routines, memories and files from an uploaded
//!   archive, which is a trust decision, not just missing code.
//!
//! None of the three capabilities (`instance-transfer-v1`,
//! `instance-transfer-chunks-v1`, `instance-transfer-full-copy-v1`) is
//! announced, and none may be until the whole flow exists: announcing
//! any of them lights up the client's entire transfer UI, which would
//! then fail at import. This is the served-but-not-announced pattern
//! of `notification-rules-v1`. The unserved routes keep the dispatch
//! fallback (400 `unsupported_operation`).

use std::collections::HashMap;
use std::path::{Path, PathBuf};

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// The managed skill folders (`MANAGED_SKILL_FOLDERS` in
/// `packages/contracts/src/agent-providers.ts`), in Bun scan order.
/// Deliberately not the `skills.rs` definition, which also counts
/// `.opencode/skills`.
const MANAGED_SKILL_FOLDERS: [&str; 2] = [".agents/skills", ".claude/skills"];

/// Workspace-relative prefixes the file walk never enters
/// (`WORKSPACE_SKIPPED` in `instance-transfer-service.ts`), matched
/// case-insensitively.
const WORKSPACE_SKIPPED: [&str; 3] = [".openbot", ".agents/skills", ".claude/skills"];

/// A skill folder carrying this marker is host-managed and does not
/// count (`OWNERSHIP_MARKER`, `.openbot-managed.json`).
const OWNERSHIP_MARKER: &str = ".openbot-managed.json";

/// The codec `count` ceiling: a JS safe integer.
const MAX_COUNT: u64 = 9_007_199_254_740_991;

/// `POST /v1/instance-transfer/summary`: the per-agent transfer
/// summary. The body is never read, like the Bun route.
pub async fn summary(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    let agents = load_agents(ctx).await?;
    let routines = counts_by_agent(ctx, "projection_agent_routines").await;
    let memories = counts_by_agent(ctx, "projection_agent_memories").await;
    let mut out = Vec::with_capacity(agents.len());
    for agent in &agents {
        let bot = &agent.bot;
        let text = |key: &str| bot.get(key).and_then(Value::as_str).unwrap_or("");
        // An empty workspace path counts as empty; the walk never
        // falls back to the process cwd. (`load_agents` truncates the
        // stored path to 512 chars, so a longer real path walks
        // nothing and also counts as empty.)
        let workspace = text("workspacePath");
        let (skill_count, file_count, file_bytes) = if workspace.is_empty() {
            (0, 0, 0)
        } else {
            let root = Path::new(workspace);
            let (files, bytes) = workspace_files(root);
            (skill_count(root), files, bytes)
        };
        out.push(json!({
            "id": truncate_utf16(&agent.id, 128),
            "name": truncate_utf16(text("name"), 80),
            "title": truncate_utf16(text("title"), 120),
            "avatarSeed": truncate_utf16(text("avatarSeed"), 128),
            "avatarHue": valid_hue(bot.get("avatarHue")),
            "skillCount": count(skill_count),
            "routineCount": count(routines.get(&agent.id).copied().unwrap_or(0)),
            "memoryCount": count(memories.get(&agent.id).copied().unwrap_or(0)),
            "fileCount": count(file_count),
            "fileBytes": count(file_bytes),
        }));
    }
    Ok(json!({ "agents": out }))
}

/// Clamp a count to the codec's safe-integer range.
fn count(value: u64) -> u64 {
    value.min(MAX_COUNT)
}

/// `avatarHue` is `nullable(count)` in the codec; anything that is not
/// a non-negative safe integer (integral floats included, as in JS)
/// degrades to null instead of failing the whole summary.
/// `load_agents` passes the stored value through raw.
fn valid_hue(value: Option<&Value>) -> Value {
    let hue = value.and_then(|value| {
        if let Some(n) = value.as_u64() {
            return Some(n);
        }
        let f = value.as_f64()?;
        if f.is_finite() && f.fract() == 0.0 && (0.0..=MAX_COUNT as f64).contains(&f) {
            Some(f as u64)
        } else {
            None
        }
    });
    match hue {
        Some(n) if n <= MAX_COUNT => json!(n),
        _ => Value::Null,
    }
}

/// `COUNT(*) GROUP BY agent_id` over a projection table, degrading to
/// no counts when the table does not exist yet (the `load_memories`
/// `unwrap_or_default` precedent). `table` is always a literal here.
async fn counts_by_agent(ctx: &Ctx, table: &str) -> HashMap<String, u64> {
    let rows = sqlite_json_rows(
        ctx,
        &format!("SELECT agent_id, COUNT(*) AS n FROM {table} GROUP BY agent_id;"),
    )
    .await
    .unwrap_or_default();
    let mut counts = HashMap::new();
    for row in &rows {
        let Some(agent_id) = row.get("agent_id").and_then(Value::as_str) else {
            continue;
        };
        let n = row
            .get("n")
            .and_then(Value::as_u64)
            .or_else(|| row.get("n").and_then(Value::as_i64).map(|n| n.max(0) as u64))
            .unwrap_or(0);
        counts.insert(agent_id.to_string(), n);
    }
    counts
}

/// `(fileCount, fileBytes)` for a workspace: the Bun `workspaceFiles`
/// walk. A missing workspace (or any hard walk error, which the Bun
/// summary also folds to `[]` via `orElseSucceed`) counts as empty.
fn workspace_files(root: &Path) -> (u64, u64) {
    match walk(root, true) {
        Some(files) => (
            files.len() as u64,
            files.iter().map(|file| file.size).sum(),
        ),
        None => (0, 0),
    }
}

/// One walked file: workspace-relative name (`/`-separated), the
/// path to read it from, its size, and whether any execute bit is
/// set (the Bun `executable`, from `lstat` mode).
struct WalkFile {
    name: String,
    path: PathBuf,
    size: u64,
    executable: bool,
}

/// The Bun `walk`: depth-first, symlinks never followed (a symlink is
/// neither dir nor file to `Dirent`/`file_type`), unsafe archive paths
/// skipped, and — for the workspace walk — the skipped prefixes
/// pruned. Missing directories are skipped; any other I/O error fails
/// the whole walk (`None`), like the Bun `Effect` failure the summary
/// folds to empty and the export propagates. Sorted by name, like
/// the Bun (`localeCompare`; byte order here, which only differs for
/// names a locale would interleave — counts and archive contents are
/// the same set either way).
fn walk(root: &Path, workspace: bool) -> Option<Vec<WalkFile>> {
    let mut files = Vec::new();
    let mut pending: Vec<(PathBuf, String)> = vec![(root.to_path_buf(), String::new())];
    while let Some((directory, prefix)) = pending.pop() {
        let listed = match std::fs::read_dir(&directory) {
            Ok(listed) => listed,
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => continue,
            Err(_) => return None,
        };
        for entry in listed {
            let entry = entry.ok()?;
            let name = entry.file_name().to_string_lossy().into_owned();
            let relative = if prefix.is_empty() {
                name
            } else {
                format!("{prefix}/{name}")
            };
            if (workspace && is_workspace_skipped(&relative)) || is_unsafe_archive_path(&relative)
            {
                continue;
            }
            let file_type = entry.file_type().ok()?;
            if file_type.is_dir() {
                pending.push((entry.path(), relative));
            } else if file_type.is_file() {
                match std::fs::symlink_metadata(entry.path()) {
                    Ok(info) => files.push(WalkFile {
                        name: relative,
                        path: entry.path(),
                        size: info.len(),
                        executable: is_executable(&info),
                    }),
                    Err(err) if err.kind() == std::io::ErrorKind::NotFound => continue,
                    Err(_) => return None,
                }
            }
        }
    }
    files.sort_by(|a, b| a.name.cmp(&b.name));
    Some(files)
}

/// Any execute bit, the Bun `(mode & 0o111) !== 0`.
#[cfg(unix)]
fn is_executable(info: &std::fs::Metadata) -> bool {
    use std::os::unix::fs::MetadataExt;
    info.mode() & 0o111 != 0
}

#[cfg(not(unix))]
fn is_executable(_info: &std::fs::Metadata) -> bool {
    false
}

/// `isWorkspaceSkipped`: the relative path, lowercased, is a skipped
/// prefix or lives under one.
fn is_workspace_skipped(relative: &str) -> bool {
    let lower = relative.to_lowercase();
    WORKSPACE_SKIPPED
        .iter()
        .any(|skipped| lower == *skipped || lower.starts_with(&format!("{skipped}/")))
}

/// `isUnsafeArchivePath` (`skill-package.ts`): empty/`.`/`..` parts,
/// `.git` or `node_modules` anywhere, a `.env*` file, a
/// `private…key` file, or an archive extension.
fn is_unsafe_archive_path(relative: &str) -> bool {
    let parts: Vec<&str> = relative.split('/').collect();
    let file = parts.last().copied().unwrap_or("").to_lowercase();
    relative.is_empty()
        || relative.starts_with('/')
        || parts
            .iter()
            .any(|part| part.is_empty() || *part == "." || *part == "..")
        || parts.contains(&".git")
        || parts.contains(&"node_modules")
        || file.starts_with(".env")
        || is_private_key_name(&file)
        || [".zip", ".tar", ".tgz", ".gz", ".7z", ".rar"]
            .iter()
            .any(|ext| file.ends_with(ext))
}

/// The Bun `/private.*key/iu` on the lowercased file name.
fn is_private_key_name(file: &str) -> bool {
    match file.find("private") {
        Some(at) => file[at + "private".len()..].contains("key"),
        None => false,
    }
}

/// The Bun `skillFolders` count for the summary. Any hard error
/// folds to 0, like the Bun summary's `orElseSucceed(() => [])`.
fn skill_count(workspace: &Path) -> u64 {
    skill_folders(workspace)
        .map(|skills| skills.len() as u64)
        .unwrap_or(0)
}

/// The Bun `skillFolders`: slugs under the managed folders that are
/// directories holding a top-level `SKILL.md` and no ownership
/// marker, deduplicated by slug in scan order (an invalid first copy
/// does not block a valid second one), with skill packs from the
/// lock merged into their parent slug (child files renamed under
/// `skills/<child>/` inside the pack). Sorted by slug, like the Bun.
/// `None` is a hard walk error: the summary folds it to empty, the
/// export propagates it.
fn skill_folders(workspace: &Path) -> Option<Vec<(String, Vec<WalkFile>)>> {
    let mut skills: Vec<(String, Vec<WalkFile>)> = Vec::new();
    for folder in MANAGED_SKILL_FOLDERS {
        let root = workspace.join(folder);
        let listed = match std::fs::read_dir(&root) {
            Ok(listed) => listed,
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => continue,
            Err(_) => return None,
        };
        for entry in listed {
            let entry = entry.ok()?;
            let slug = entry.file_name().to_string_lossy().into_owned();
            if skills.iter().any(|(known, _)| *known == slug) || is_unsafe_archive_path(&slug) {
                continue;
            }
            // `stat`, not `lstat`: the Bun check follows a symlinked
            // skill directory (the walk inside it still does not
            // follow symlinks).
            match std::fs::metadata(entry.path()) {
                Ok(info) if info.is_dir() => {}
                Ok(_) => continue,
                Err(err) if err.kind() == std::io::ErrorKind::NotFound => continue,
                Err(_) => return None,
            }
            let files = walk(&entry.path(), false)?;
            let managed = files.iter().any(|file| file.name == OWNERSHIP_MARKER);
            let has_skill_md = files.iter().any(|file| file.name == "SKILL.md");
            if managed || !has_skill_md {
                continue;
            }
            skills.push((slug, files));
        }
    }
    // Pack merge: children fold into the pack slug, so they stop
    // counting on their own (`readPackFolders` over the skills lock).
    for (slug, children) in read_pack_folders(workspace) {
        if !skills.iter().any(|(known, _)| *known == slug) {
            continue;
        }
        for child in &children {
            let Some(child_at) = skills.iter().position(|(known, _)| known == child) else {
                continue;
            };
            let (_, child_files) = skills.remove(child_at);
            // Re-located after each removal: indices shift as
            // children fold in.
            let Some(pack_at) = skills.iter().position(|(known, _)| *known == slug) else {
                break;
            };
            for mut file in child_files {
                file.name = format!("skills/{child}/{}", file.name);
                skills[pack_at].1.push(file);
            }
        }
    }
    skills.sort_by(|a, b| a.0.cmp(&b.0));
    Some(skills)
}

/// `(pack slug, child folders)` from `.openbot/skills-lock.json`.
/// Any failure — missing, unparsable, wrong version, malformed entry —
/// means no packs, like the Bun `orElseSucceed(() => new Map())`.
/// Only the fields the merge reads are validated (`slug`, `folders`
/// with the `<slug>-` prefix); the full Bun `isLockEntry` shape is not
/// re-checked, which only matters for a lock this host never wrote.
fn read_pack_folders(workspace: &Path) -> Vec<(String, Vec<String>)> {
    let Some(lock) = std::fs::read_to_string(workspace.join(".openbot/skills-lock.json"))
        .ok()
        .and_then(|text| serde_json::from_str::<Value>(&text).ok())
    else {
        return Vec::new();
    };
    if lock.get("version").and_then(Value::as_u64) != Some(1) {
        return Vec::new();
    }
    let Some(entries) = lock.get("skills").and_then(Value::as_object) else {
        return Vec::new();
    };
    let mut packs = Vec::new();
    for entry in entries.values() {
        let Some(slug) = entry.get("slug").and_then(Value::as_str) else {
            return Vec::new();
        };
        match entry.get("folders") {
            None => {}
            Some(Value::Array(folders)) => {
                let mut children = Vec::with_capacity(folders.len());
                for folder in folders {
                    let Some(folder) = folder.as_str() else {
                        return Vec::new();
                    };
                    if !folder.starts_with(&format!("{slug}-")) {
                        return Vec::new();
                    }
                    children.push(folder.to_string());
                }
                packs.push((slug.to_string(), children));
            }
            Some(_) => return Vec::new(),
        }
    }
    packs
}

/// The remote export ceiling (`INSTANCE_TRANSFER_REMOTE_BYTES`):
/// 100 MiB. The Bun checks the counted payload bytes against it
/// before writing; this host also counts the manifest and avatar
/// bytes the Bun leaves out and re-checks the finished archive, so
/// the file that leaves is never over the ceiling.
const EXPORT_LIMIT_BYTES: u64 = 100 * 1024 * 1024;

/// The archive entry ceiling (`INSTANCE_TRANSFER_LIMITS.files`),
/// manifest included, like the Bun `entries.length + 1` check.
const EXPORT_LIMIT_FILES: usize = 50_000;

/// The manifest entry name (`INSTANCE_TRANSFER_MANIFEST`).
const MANIFEST_NAME: &str = "openbot-transfer.json";

/// Manifest schema ceilings (`INPUT_LIMITS` / the manifest arrays):
/// skills slice at 32 like the Bun export; routines and memories
/// slice at their schema maxima so the package stays importable
/// (the Bun exports them uncapped and its importer then skips the
/// whole agent — slicing loses less).
const MAX_EXPORT_SKILLS: usize = 32;
const MAX_EXPORT_ROUTINES: usize = 64;
const MAX_EXPORT_MEMORIES: usize = 512;

/// The only `avatarHue` values the manifest schema accepts
/// (`AVATAR_HUES`); anything else exports as null instead of making
/// the agent undecodable on import.
const AVATAR_HUES: [u64; 10] = [0, 30, 55, 100, 150, 185, 215, 245, 280, 320];

/// The parsed v1 export request (`parseExportInstanceInput`).
struct ExportInput {
    agent_ids: Vec<String>,
    include_files: bool,
}

/// Parse the export body with the Bun semantics: `agentIds` a unique
/// non-empty list of at most 500 identifiers (bounded strings),
/// `includeFiles`/`includeSettings` booleans, and the three
/// beyond-v1 flags boolean when present. Settings, history, channel
/// messages and server preferences are then refused honestly (see
/// the module header) instead of silently omitted.
fn parse_export_input(body: &Value) -> Result<ExportInput, RpcError> {
    let Some(object) = body.as_object() else {
        return Err(invalid_request("Invalid export request."));
    };
    let agent_ids: Option<Vec<String>> = object
        .get("agentIds")
        .and_then(Value::as_array)
        .filter(|ids| !ids.is_empty() && ids.len() <= 500)
        .and_then(|ids| {
            ids.iter()
                .map(|id| {
                    id.as_str()
                        .filter(|id| !id.is_empty() && utf16_len_ok(id, 128))
                        .map(str::to_string)
                })
                .collect()
        })
        .filter(|ids: &Vec<String>| {
            let mut seen = std::collections::HashSet::new();
            ids.iter().all(|id| seen.insert(id.clone()))
        });
    let Some(agent_ids) = agent_ids else {
        return Err(invalid_request("Invalid agent selection."));
    };
    let (Some(include_files), Some(include_settings)) = (
        object.get("includeFiles").and_then(Value::as_bool),
        object.get("includeSettings").and_then(Value::as_bool),
    ) else {
        return Err(invalid_request("Invalid export request."));
    };
    for flag in [
        "includeHistory",
        "includeChannelMessages",
        "includeServerPreferences",
    ] {
        match object.get(flag) {
            None | Some(Value::Bool(false)) => {}
            Some(Value::Bool(true)) => {
                return Err(invalid_request(
                    "Exporting history, channel messages or server preferences \
                     is not supported by this host yet.",
                ));
            }
            Some(_) => return Err(invalid_request("Invalid export request.")),
        }
    }
    if include_settings {
        return Err(invalid_request(
            "Exporting settings is not supported by this host yet: MCP servers, \
             custom providers and the other settings are not ported, and an \
             export without them would silently drop them. Export with \
             includeSettings set to false.",
        ));
    }
    Ok(ExportInput {
        agent_ids,
        include_files,
    })
}

/// `isAgentImportKey`: at most 64 chars of `[a-z0-9-]`, starting and
/// ending alphanumeric. An agent id that is not a valid key exports
/// under `agent-<n>` instead, like the Bun.
fn is_agent_import_key(value: &str) -> bool {
    let bytes = value.as_bytes();
    !bytes.is_empty()
        && utf16_len_ok(value, 64)
        && bytes
            .iter()
            .all(|byte| byte.is_ascii_lowercase() || byte.is_ascii_digit() || *byte == b'-')
        && bytes[0].is_ascii_alphanumeric()
        && bytes[bytes.len() - 1].is_ascii_alphanumeric()
}

/// One archive entry waiting to be written: manifest bytes held in
/// memory, everything else read from its path at write time (a file
/// that vanished since the walk is skipped, the Bun `gone` count —
/// its warning has no channel in the v1 file response, so it is
/// dropped with the entry).
enum EntrySource {
    Bytes(Vec<u8>),
    File(PathBuf),
}

struct PendingEntry {
    name: String,
    size: u64,
    executable: Option<bool>,
    source: EntrySource,
}

/// The Bun remote-too-large message (`transferRemoteTooLarge`),
/// answered 400 like every `prepareExport` failure on the route.
fn export_too_large() -> RpcError {
    invalid_request(
        "A transfer file for a joined server must be under 100 MB. \
         Turn off workspace files, or export fewer agents.",
    )
}

/// `POST /v1/instance-transfer/export`: build the archive and stream
/// it over the `files` channel, the attachment-download pattern.
/// The temporary file is removed once the frames are built, like
/// the Bun route removes its export path after sending.
pub async fn export(
    ctx: &Ctx,
    body: &Value,
    request_id: &str,
) -> Result<(Value, Vec<(String, openbot_signal::signal::Payload)>), RpcError> {
    let path = std::env::temp_dir().join(format!("openbot-transfer-{}.zip", new_uuid()));
    let built = build_export(ctx, body, EXPORT_LIMIT_BYTES, &path).await;
    let size = match built {
        Ok(size) => size,
        Err(err) => {
            let _ = std::fs::remove_file(&path);
            return Err(err);
        }
    };
    let staged = openbot_core::files::Staged {
        path: path.clone(),
        name: "openbot-transfer.zip".to_string(),
        mime: "application/zip".to_string(),
        size,
    };
    let transfer_id = new_uuid();
    let (open, chunks, complete) =
        openbot_core::files::Store::download_frames(&staged, &transfer_id, Some(request_id));
    let _ = std::fs::remove_file(&path);
    let mut frames = Vec::with_capacity(chunks.len() + 2);
    frames.push((
        "files".to_string(),
        openbot_signal::signal::Payload::Text(open.to_string()),
    ));
    for chunk in chunks {
        frames.push((
            "files".to_string(),
            openbot_signal::signal::Payload::Binary(chunk),
        ));
    }
    frames.push((
        "files".to_string(),
        openbot_signal::signal::Payload::Text(complete.to_string()),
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

/// Build the export archive at `path`, returning its size. `limit`
/// is the byte ceiling (100 MiB in production; injectable so the
/// ceiling test needs no 100 MiB fixture). On error no partial
/// archive is left behind.
async fn build_export(
    ctx: &Ctx,
    body: &Value,
    limit: u64,
    path: &Path,
) -> Result<u64, RpcError> {
    let input = parse_export_input(body)?;
    let agents = load_agents(ctx).await?;
    let mut selected: Vec<&AgentRow> = Vec::with_capacity(input.agent_ids.len());
    for id in &input.agent_ids {
        let Some(agent) = agents.iter().find(|agent| agent.id == *id) else {
            // The Bun `agentNotInExport`, a 400 on the route.
            return Err(invalid_request(
                "The selection names an agent that is not in the export.",
            ));
        };
        selected.push(agent);
    }
    let raw_agents = raw_agent_json(ctx, &input.agent_ids).await;

    let mut entries: Vec<PendingEntry> = Vec::new();
    let mut manifest_agents: Vec<Value> = Vec::with_capacity(selected.len());
    for (index, agent) in selected.iter().enumerate() {
        let key = if is_agent_import_key(&agent.id) {
            agent.id.clone()
        } else {
            format!("agent-{}", index + 1)
        };
        let prefix = format!("agents/{key}/");
        let bot = &agent.bot;
        let text = |field: &str| bot.get(field).and_then(Value::as_str).unwrap_or("");

        // Avatar: only the agent's own file under
        // `<userData>/avatars/agents/<id>/`, when the stored URL
        // names one and the file is there (the Bun `resolveAvatar`).
        let mut avatar: Value = Value::Null;
        if let Some((extension, avatar_path, size)) = resolve_avatar(ctx, agent) {
            let name = format!("{prefix}avatar.{extension}");
            avatar = json!(name);
            entries.push(PendingEntry {
                name,
                size,
                executable: None,
                source: EntrySource::File(avatar_path),
            });
        }

        // Skills always export (not gated on `includeFiles`), sliced
        // at the Bun limit. An empty workspace path walks nothing —
        // never the process cwd, the summary rule.
        let workspace = text("workspacePath");
        let root = Path::new(workspace);
        let mut skill_paths: Vec<String> = Vec::new();
        if !workspace.is_empty() {
            let folders = skill_folders(root).ok_or_else(|| {
                invalid_request("The agent workspace could not be read for the export.")
            })?;
            for (slug, files) in folders.into_iter().take(MAX_EXPORT_SKILLS) {
                let folder = format!("{prefix}skills/{slug}");
                skill_paths.push(folder.clone());
                for file in files {
                    entries.push(PendingEntry {
                        name: format!("{folder}/{}", file.name),
                        size: file.size,
                        executable: None,
                        source: EntrySource::File(file.path),
                    });
                }
            }
        }

        // Workspace files only with `includeFiles`, and only when
        // there is at least one (otherwise `files: null`, the Bun).
        let mut files_field: Value = Value::Null;
        if input.include_files && !workspace.is_empty() {
            let files = walk(root, true).ok_or_else(|| {
                invalid_request("The agent workspace could not be read for the export.")
            })?;
            if !files.is_empty() {
                let folder = format!("{prefix}workspace");
                files_field = json!(folder);
                for file in files {
                    entries.push(PendingEntry {
                        name: format!("{folder}/{}", file.name),
                        size: file.size,
                        executable: Some(file.executable),
                        source: EntrySource::File(file.path),
                    });
                }
            }
        }

        let (routines, one_time) = export_routines(ctx, &agent.id).await;
        let memories: Vec<Value> = load_memories(ctx, &agent.id)
            .await
            .iter()
            .filter_map(|memory| memory.get("text").and_then(Value::as_str))
            // The manifest memory text is 1..=500; a stored text
            // outside that would make the whole agent undecodable
            // on import, so it is left out instead.
            .filter(|text| !text.is_empty() && utf16_len_ok(text, 500))
            .take(MAX_EXPORT_MEMORIES)
            .map(|text| json!({ "text": text }))
            .collect();

        let mut manifest_agent = json!({
            "key": key,
            "name": truncate_utf16(text("name"), 80),
            "title": truncate_utf16(text("title"), 120),
            "description": truncate_utf16(text("description"), 2_000),
            "avatarSeed": truncate_utf16(text("avatarSeed"), 128),
            "avatarHue": export_hue(bot.get("avatarHue")),
            "avatar": avatar,
            "provider": text("provider"),
            "model": truncate_utf16(text("model"), 256),
            "reasoningEffort": text("reasoningEffort"),
            "notifications": bot
                .get("notifications")
                .and_then(Value::as_bool)
                .unwrap_or(true),
            "skills": skill_paths,
            "files": files_field,
            "routines": routines,
            "memories": memories,
        });
        if !one_time.is_empty() {
            if let Some(map) = manifest_agent.as_object_mut() {
                map.insert("oneTimeRoutines".to_string(), json!(one_time));
            }
        }
        // Optional identity fields the stored agent JSON carries but
        // the `load_agents` projection drops, copied when valid (the
        // Bun omits them when absent).
        if let (Some(map), Some(raw)) = (
            manifest_agent.as_object_mut(),
            raw_agents.get(&agent.id),
        ) {
            for field in ["avatarColor", "chatColor", "liveVoice", "spokenVoice"] {
                if let Some(value) = raw
                    .get(field)
                    .and_then(Value::as_str)
                    .filter(|value| !value.is_empty())
                {
                    map.insert(field.to_string(), json!(value));
                }
            }
            if let Some(mode) = raw
                .get("busyMessageMode")
                .and_then(Value::as_str)
                .filter(|mode| matches!(*mode, "queue" | "steer"))
            {
                map.insert("busyMessageMode".to_string(), json!(mode));
            }
            if let Some(task_limit) = raw.get("taskLimit").and_then(|value| {
                value
                    .as_u64()
                    .or_else(|| {
                        value
                            .as_f64()
                            .filter(|f| f.fract() == 0.0 && *f >= 0.0)
                            .map(|f| f as u64)
                    })
                    .filter(|limit| (1..=4).contains(limit))
            }) {
                map.insert("taskLimit".to_string(), json!(task_limit));
            }
        }
        manifest_agents.push(manifest_agent);
    }

    // `settings: null` (refused above when requested), `shared:
    // null` always (module header), `signedIn: []` (no store).
    let manifest = json!({
        "format": "openbot-instance-transfer",
        "version": 1,
        "source": {
            "appVersion": env!("CARGO_PKG_VERSION"),
            "exportedAt": now_rfc3339_millis(),
        },
        "agents": manifest_agents,
        "settings": Value::Null,
        "shared": Value::Null,
        "signedIn": [],
    });
    let manifest_bytes = serde_json::to_string_pretty(&manifest)
        .map(String::into_bytes)
        .unwrap_or_default();
    entries.insert(
        0,
        PendingEntry {
            name: MANIFEST_NAME.to_string(),
            size: manifest_bytes.len() as u64,
            executable: None,
            source: EntrySource::Bytes(manifest_bytes),
        },
    );

    // The Bun pre-check (entry count and counted bytes), with the
    // manifest and avatar bytes counted too.
    let counted: u64 = entries.iter().map(|entry| entry.size).sum();
    if entries.len() > EXPORT_LIMIT_FILES || counted > limit {
        return Err(export_too_large());
    }

    let file = std::fs::File::create(path)
        .map_err(|_| RpcError::host_error("cannot create the transfer file"))?;
    let mut writer = crate::zip_store::ZipWriter::new(std::io::BufWriter::new(file));
    let written = write_entries(&mut writer, &entries);
    let size = match written {
        Ok(()) => writer
            .finish()
            .map_err(|_| RpcError::host_error("cannot write the transfer file")),
        Err(err) => Err(err),
    };
    match size {
        Ok(size) if size <= limit => Ok(size),
        Ok(_) => {
            let _ = std::fs::remove_file(path);
            Err(export_too_large())
        }
        Err(err) => {
            let _ = std::fs::remove_file(path);
            Err(err)
        }
    }
}

/// Stream the pending entries into the archive. A file that vanished
/// since the walk is skipped (the Bun `gone`); any other read or
/// write failure aborts the export.
fn write_entries<W: std::io::Write>(
    writer: &mut crate::zip_store::ZipWriter<W>,
    entries: &[PendingEntry],
) -> Result<(), RpcError> {
    for entry in entries {
        let data: Vec<u8> = match &entry.source {
            EntrySource::Bytes(bytes) => bytes.clone(),
            EntrySource::File(path) => match std::fs::read(path) {
                Ok(data) => data,
                Err(err) if err.kind() == std::io::ErrorKind::NotFound => continue,
                Err(_) => {
                    return Err(invalid_request(
                        "A file in the export could not be read.",
                    ));
                }
            },
        };
        writer
            .add(&crate::zip_store::ZipEntry {
                name: &entry.name,
                data: &data,
                executable: entry.executable,
            })
            .map_err(|_| RpcError::host_error("cannot write the transfer file"))?;
    }
    Ok(())
}

/// The manifest `avatarHue`: one of `AVATAR_HUES` or null.
fn export_hue(value: Option<&Value>) -> Value {
    match valid_hue(value).as_u64() {
        Some(hue) if AVATAR_HUES.contains(&hue) => json!(hue),
        _ => Value::Null,
    }
}

/// The stored agent JSON per selected id, for the optional fields
/// the projection drops. A missing table or row just means no
/// optional fields, never a failed export.
async fn raw_agent_json(ctx: &Ctx, agent_ids: &[String]) -> HashMap<String, Value> {
    let list = agent_ids
        .iter()
        .map(|id| sql_lit(id))
        .collect::<Vec<_>>()
        .join(", ");
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT agent_id, agent_json FROM projection_agents \
             WHERE agent_id IN ({list});"
        ),
    )
    .await
    .unwrap_or_default();
    let mut raw = HashMap::new();
    for row in &rows {
        let (Some(id), Some(parsed)) = (
            row.get("agent_id").and_then(Value::as_str),
            row.get("agent_json")
                .and_then(Value::as_str)
                .and_then(|text| serde_json::from_str::<Value>(text).ok()),
        ) else {
            continue;
        };
        raw.insert(id.to_string(), parsed);
    }
    raw
}

/// `(recurring, one-time)` manifest routines for one agent, the Bun
/// `transferRoutine` split on `schedule.kind === "once"`. Read raw
/// from the projections (the wire projection drops one-shots and
/// requires a trigger row; the export needs both kinds). A missing
/// table degrades to no routines, the summary precedent; a row that
/// cannot form a valid manifest routine (missing text, unparsable
/// schedule) is left out instead of invalidating the agent.
async fn export_routines(ctx: &Ctx, agent_id: &str) -> (Vec<Value>, Vec<Value>) {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT r.routine_id, r.name, r.instruction, r.active, r.timezone, \
                    r.limit_policy, r.missed_policy, r.run_in, t.schedule_json \
             FROM projection_agent_routines r \
             LEFT JOIN projection_routine_triggers t ON t.routine_id = r.routine_id \
             WHERE r.agent_id = {} ORDER BY r.routine_id ASC;",
            sql_lit(agent_id)
        ),
    )
    .await
    .unwrap_or_default();
    let mut routines = Vec::new();
    let mut one_time = Vec::new();
    for row in &rows {
        let text = |field: &str| row.get(field).and_then(Value::as_str);
        let (Some(key), Some(name), Some(instruction), Some(timezone), Some(schedule)) = (
            text("routine_id").filter(|key| !key.is_empty() && utf16_len_ok(key, 128)),
            text("name").filter(|name| !name.is_empty() && utf16_len_ok(name, 80)),
            text("instruction")
                .filter(|text| !text.is_empty() && utf16_len_ok(text, 100_000)),
            text("timezone").filter(|timezone| utf16_len_ok(timezone, 64)),
            text("schedule_json")
                .and_then(|text| serde_json::from_str::<Value>(text).ok())
                .filter(Value::is_object),
        ) else {
            continue;
        };
        let mut routine = json!({
            "key": key,
            "name": name,
            "instruction": instruction,
            "active": row.get("active").and_then(Value::as_i64).unwrap_or(0) != 0,
            "timezone": timezone,
            "schedule": schedule,
        });
        if let Some(map) = routine.as_object_mut() {
            for (field, column, known) in [
                ("limitPolicy", "limit_policy", &["wait", "skip"][..]),
                ("missedPolicy", "missed_policy", &["skip", "run-once"][..]),
                ("runIn", "run_in", &["chat", "thread"][..]),
            ] {
                if let Some(value) = text(column).filter(|value| known.contains(&value)) {
                    map.insert(field.to_string(), json!(value));
                }
            }
        }
        if schedule.get("kind").and_then(Value::as_str) == Some("once") {
            if one_time.len() < MAX_EXPORT_ROUTINES {
                one_time.push(routine);
            }
        } else if routines.len() < MAX_EXPORT_ROUTINES {
            routines.push(routine);
        }
    }
    (routines, one_time)
}

/// The agent's avatar file, when the stored `avatarUrl` names one
/// (`openbot-avatar://agent/<id>?v=<uuid-v4>&type=<mime>`, the Bun
/// `parseAgentAvatarUrl`) and the file exists under
/// `<userData>/avatars/agents/<id>/<version>.<ext>` — the same
/// convention and userData handling as the duplicate route. Returns
/// `(extension, path, size)`; anything else is no avatar, never an
/// error and never another userData file.
fn resolve_avatar(ctx: &Ctx, agent: &AgentRow) -> Option<(&'static str, PathBuf, u64)> {
    let url = agent.bot.get("avatarUrl").and_then(Value::as_str)?;
    let rest = url.strip_prefix("openbot-avatar://agent/")?;
    let (id_part, query) = rest.split_once('?')?;
    if id_part != agent.id {
        return None;
    }
    let mut version = None;
    let mut mime_type = None;
    for pair in query.split('&') {
        let (key, value) = pair.split_once('=')?;
        match key {
            "v" => version = Some(value),
            "type" => mime_type = Some(value),
            _ => {}
        }
    }
    let (version, mime_type) = (version?, mime_type?);
    if !is_uuid_v4(version) {
        return None;
    }
    let extension = match mime_type {
        "image/png" => "png",
        "image/jpeg" => "jpg",
        "image/webp" => "webp",
        _ => return None,
    };
    let dir = if ctx.user_data.is_file() {
        ctx.user_data.parent()?.to_path_buf()
    } else {
        ctx.user_data.clone()
    };
    let path = dir
        .join("avatars")
        .join("agents")
        .join(&agent.id)
        .join(format!("{version}.{extension}"));
    let info = std::fs::metadata(&path).ok()?;
    if !info.is_file() {
        return None;
    }
    Some((extension, path, info.len()))
}

/// A UUID v4: 8-4-4-4-12 hex, version nibble `4`, variant
/// `8`/`9`/`a`/`b` (the rpc.rs copy, kept local so the feature
/// crate does not depend on the dispatcher).
fn is_uuid_v4(value: &str) -> bool {
    let bytes = value.as_bytes();
    if bytes.len() != 36 {
        return false;
    }
    for (index, byte) in bytes.iter().enumerate() {
        match index {
            8 | 13 | 18 | 23 => {
                if *byte != b'-' {
                    return false;
                }
            }
            14 => {
                if *byte != b'4' {
                    return false;
                }
            }
            19 => {
                if !matches!(byte, b'8' | b'9' | b'a' | b'b' | b'A' | b'B') {
                    return false;
                }
            }
            _ => {
                if !byte.is_ascii_hexdigit() {
                    return false;
                }
            }
        }
    }
    true
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::HashSet;
    use openbot_core::acp::Acp;
    use std::sync::Arc;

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

    fn only_rpc_frame(frames: &[(String, String)]) -> Value {
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    /// One RPC round-trip with a fresh requestId (the idempotency
    /// cache is process-wide, so reused ids would replay frames).
    async fn rpc(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("instance-transfer-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": method,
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

    fn sqlite(dir: &Path, sql: &str) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        if let Err(err) = conn.execute_batch(sql) {
            panic!("fixture seed failed for {sql}: {err}");
        }
    }

    fn write(path: &Path, contents: &str) {
        std::fs::create_dir_all(path.parent().expect("file has a parent"))
            .expect("create parent dir");
        std::fs::write(path, contents).expect("write fixture file");
    }

    /// Two agents: `agent-1` with a workspace, routines and memories;
    /// `agent-2` with no workspace and an invalid hue. The routines
    /// and memories tables exist; a second test covers their absence.
    fn store_fixture(dir: &Path, workspace: &Path) {
        let agent1 = json!({
            "id": "agent-1",
            "name": "Alpha",
            "title": "First agent",
            "avatarSeed": "seed-1",
            "avatarHue": 210,
            "avatarUrl": "https://example.invalid/avatar.png",
            "workspacePath": workspace.to_string_lossy(),
        });
        let agent2 = json!({
            "id": "agent-2",
            "name": "Beta",
            "title": "",
            "avatarHue": "red",
            "workspacePath": "",
        });
        sqlite(
            dir,
            &format!(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, \
                 thread_id TEXT, model TEXT, updated_at TEXT, agent_json TEXT, \
                 sort_order INTEGER); \
                 CREATE TABLE projection_agent_routines (routine_id TEXT, agent_id TEXT); \
                 CREATE TABLE projection_agent_memories (memory_id TEXT, agent_id TEXT); \
                 INSERT INTO projection_agents VALUES \
                   ('agent-1','t-1','m','2026-01-05T10:00:00.000Z',{},1), \
                   ('agent-2','t-2','m','2026-01-05T10:00:00.000Z',{},2); \
                 INSERT INTO projection_agent_routines VALUES \
                   ('r-1','agent-1'),('r-2','agent-1'),('r-3','agent-2'); \
                 INSERT INTO projection_agent_memories VALUES \
                   ('m-1','agent-1'),('m-2','agent-1'),('m-3','agent-1');",
                sql_lit(&agent1.to_string()),
                sql_lit(&agent2.to_string()),
            ),
        );
    }

    /// A workspace exercising every skip rule: counted files, the
    /// skipped prefixes, unsafe names, symlinks, and skills that do
    /// and do not count.
    fn workspace_fixture(root: &Path) {
        // Counted: a.txt (3) + sub/b.txt (2) + .agents/notes.md (4).
        write(&root.join("a.txt"), "abc");
        write(&root.join("sub/b.txt"), "de");
        write(&root.join(".agents/notes.md"), "note");
        // Skipped prefixes (case-insensitive) and unsafe paths.
        write(&root.join(".openbot/secret.txt"), "hidden");
        write(&root.join(".OPENBOT/upper.txt"), "hidden");
        write(&root.join("node_modules/pkg/index.js"), "hidden");
        write(&root.join(".git/config"), "hidden");
        write(&root.join(".env"), "hidden");
        write(&root.join("archive.zip"), "hidden");
        write(&root.join("my-private-key.pem"), "hidden");
        // Skills: alpha counts (deduplicated across both folders),
        // delta counts, beta has no SKILL.md, gamma is managed.
        write(&root.join(".agents/skills/alpha/SKILL.md"), "# alpha");
        write(&root.join(".agents/skills/alpha/extra.md"), "extra");
        write(&root.join(".claude/skills/alpha/SKILL.md"), "# alpha copy");
        write(&root.join(".claude/skills/delta/SKILL.md"), "# delta");
        write(&root.join(".agents/skills/beta/README.md"), "no skill");
        write(&root.join(".agents/skills/gamma/SKILL.md"), "# gamma");
        write(&root.join(".agents/skills/gamma/.openbot-managed.json"), "{}");
        // Symlinks are never followed by the file walk.
        #[cfg(unix)]
        {
            std::os::unix::fs::symlink(root.join("a.txt"), root.join("link.txt"))
                .expect("symlink file");
            std::os::unix::fs::symlink(root.join("sub"), root.join("linkdir"))
                .expect("symlink dir");
        }
    }

    #[tokio::test]
    async fn summary_counts_agents_skills_routines_memories_and_files() {
        let dir = scratch("instance-transfer-summary");
        let workspace = dir.join("workspace-1");
        workspace_fixture(&workspace);
        store_fixture(&dir, &workspace);
        let ctx = ctx_for(&dir);

        // The body is ignored, like the Bun route.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/instance-transfer/summary",
            json!({"ignored": true}),
        )
        .await;
        let agents = result_body(&frame)["agents"]
            .as_array()
            .expect("agents array")
            .clone();
        assert_eq!(agents.len(), 2, "{agents:?}");

        // Exactly the ten codec fields; avatarUrl is dropped.
        let keys: HashSet<&str> = agents[0]
            .as_object()
            .expect("agent object")
            .keys()
            .map(String::as_str)
            .collect();
        assert_eq!(
            keys,
            HashSet::from([
                "id",
                "name",
                "title",
                "avatarSeed",
                "avatarHue",
                "skillCount",
                "routineCount",
                "memoryCount",
                "fileCount",
                "fileBytes",
            ])
        );
        assert_eq!(
            agents[0],
            json!({
                "id": "agent-1",
                "name": "Alpha",
                "title": "First agent",
                "avatarSeed": "seed-1",
                "avatarHue": 210,
                "skillCount": 2,
                "routineCount": 2,
                "memoryCount": 3,
                "fileCount": 3,
                "fileBytes": 9,
            })
        );
        // No workspace: every workspace count is 0 (never the cwd),
        // the invalid hue degrades to null, the seed falls back to
        // the id, and the routine still counts.
        assert_eq!(
            agents[1],
            json!({
                "id": "agent-2",
                "name": "Beta",
                "title": "",
                "avatarSeed": "agent-2",
                "avatarHue": null,
                "skillCount": 0,
                "routineCount": 1,
                "memoryCount": 0,
                "fileCount": 0,
                "fileBytes": 0,
            })
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn summary_degrades_without_projection_tables_or_workspace() {
        let dir = scratch("instance-transfer-degraded");
        // Only the agents table: routines/memories degrade to 0, and
        // a workspace path that does not exist counts as empty.
        let agent = json!({
            "id": "agent-1",
            "name": "Alpha",
            "avatarHue": 1.5,
            "workspacePath": dir.join("no-such-workspace").to_string_lossy(),
        });
        sqlite(
            &dir,
            &format!(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, \
                 thread_id TEXT, model TEXT, updated_at TEXT, agent_json TEXT, \
                 sort_order INTEGER); \
                 INSERT INTO projection_agents VALUES \
                   ('agent-1','t-1','m','2026-01-05T10:00:00.000Z',{},1);",
                sql_lit(&agent.to_string()),
            ),
        );
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "POST", "/v1/instance-transfer/summary", json!({})).await;
        let agents = result_body(&frame)["agents"].as_array().expect("agents");
        assert_eq!(agents.len(), 1);
        assert_eq!(agents[0]["avatarHue"], Value::Null, "fractional hue");
        assert_eq!(agents[0]["skillCount"], 0);
        assert_eq!(agents[0]["routineCount"], 0);
        assert_eq!(agents[0]["memoryCount"], 0);
        assert_eq!(agents[0]["fileCount"], 0);
        assert_eq!(agents[0]["fileBytes"], 0);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn summary_merges_skill_packs_from_the_lock() {
        let dir = scratch("instance-transfer-pack");
        let workspace = dir.join("workspace-1");
        write(&workspace.join(".agents/skills/pack/SKILL.md"), "# pack");
        write(
            &workspace.join(".agents/skills/pack-child/SKILL.md"),
            "# child",
        );
        write(&workspace.join(".agents/skills/solo/SKILL.md"), "# solo");
        write(
            &workspace.join(".openbot/skills-lock.json"),
            &json!({
                "version": 1,
                "skills": {
                    "pack": {"slug": "pack", "folders": ["pack-child"]},
                },
            })
            .to_string(),
        );
        store_fixture(&dir, &workspace);
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "POST", "/v1/instance-transfer/summary", json!({})).await;
        let agents = result_body(&frame)["agents"].as_array().expect("agents");
        // pack + solo; pack-child folds into the pack.
        assert_eq!(agents[0]["skillCount"], 2, "{agents:?}");
        // The lock lives under the skipped .openbot prefix.
        assert_eq!(agents[0]["fileCount"], 0, "{agents:?}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn transfer_capabilities_stay_unannounced_and_routes_unserved() {
        let dir = scratch("instance-transfer-caps");
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "GET", "/v1/compatibility", Value::Null).await;
        let capabilities = result_body(&frame)["capabilities"]
            .as_array()
            .expect("capabilities array")
            .clone();
        for name in [
            "instance-transfer-v1",
            "instance-transfer-chunks-v1",
            "instance-transfer-full-copy-v1",
        ] {
            assert!(
                !capabilities.iter().any(|cap| cap.as_str() == Some(name)),
                "{name} must not be announced: {capabilities:?}"
            );
        }

        // Summary and the v1 export are served (export has its own
        // tests above); the rest of the family keeps the honest
        // dispatch fallback.
        for path in [
            "/v1/instance-transfer/stage",
            "/v1/instance-transfer/apply",
            "/v1/instance-transfer/discard",
            "/v1/instance-transfer-chunks/upload/begin",
            "/v1/instance-transfer-chunks/export/begin",
            "/v1/instance-transfer-full-copy/export/begin",
            "/v1/instance-transfer-full-copy/apply",
        ] {
            let frame = rpc(&ctx, "POST", path, json!({})).await;
            assert_eq!(frame["error"]["status"], 400, "{path}: {frame}");
            assert_eq!(
                frame["error"]["code"], "unsupported_operation",
                "{path}: {frame}"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Read a stored ZIP back: `(name, data)` per local header, in
    /// archive order, verifying each CRC against the payload.
    fn read_zip(bytes: &[u8]) -> Vec<(String, Vec<u8>)> {
        let u16_at = |at: usize| u16::from_le_bytes([bytes[at], bytes[at + 1]]) as usize;
        let u32_at = |at: usize| {
            u32::from_le_bytes([bytes[at], bytes[at + 1], bytes[at + 2], bytes[at + 3]])
        };
        let mut entries = Vec::new();
        let mut at = 0;
        while at + 4 <= bytes.len() && u32_at(at) == 0x0403_4B50 {
            assert_eq!(u16_at(at + 8), 0, "stored method");
            let crc = u32_at(at + 14);
            let size = u32_at(at + 18) as usize;
            assert_eq!(size, u32_at(at + 22) as usize, "stored sizes match");
            let name_len = u16_at(at + 26);
            let extra_len = u16_at(at + 28);
            let name_at = at + 30;
            let data_at = name_at + name_len + extra_len;
            let name = String::from_utf8(bytes[name_at..name_at + name_len].to_vec())
                .expect("entry name is UTF-8");
            let data = bytes[data_at..data_at + size].to_vec();
            assert_eq!(crate::zip_store::crc32(&data), crc, "CRC of {name}");
            entries.push((name, data));
            at = data_at + size;
        }
        // The central directory and end record close the archive.
        assert_eq!(u32_at(at), 0x0201_4B50, "central directory follows");
        let end = bytes.len() - 22;
        assert_eq!(u32_at(end), 0x0605_4B50, "end record");
        assert_eq!(u16_at(end + 10), entries.len(), "entry count");
        entries
    }

    fn manifest_of(entries: &[(String, Vec<u8>)]) -> Value {
        assert_eq!(entries[0].0, "openbot-transfer.json", "manifest first");
        serde_json::from_slice(&entries[0].1).expect("manifest parses")
    }

    /// Full export fixture: one agent with workspace, avatar file,
    /// recurring + one-time routines and memories, on the real
    /// projection columns the export reads.
    fn export_fixture(dir: &Path, workspace: &Path) {
        workspace_fixture(workspace);
        let version = "123e4567-e89b-42d3-a456-426614174000";
        write(
            &dir.join(format!("avatars/agents/agent-1/{version}.png")),
            "PNGDATA",
        );
        // Host state that must never enter the package.
        write(&dir.join("settings.json"), "{\"secret\":true}");
        let agent = json!({
            "id": "agent-1",
            "name": "Alpha",
            "title": "First agent",
            "description": "Does things",
            "provider": "opencode",
            "model": "some/model",
            "reasoningEffort": "high",
            "notifications": false,
            "avatarSeed": "seed-1",
            "avatarHue": 215,
            "avatarUrl": format!(
                "openbot-avatar://agent/agent-1?v={version}&type=image/png"
            ),
            "avatarColor": "#00ff88",
            "busyMessageMode": "queue",
            "taskLimit": 2,
            "workspacePath": workspace.to_string_lossy(),
        });
        sqlite(
            dir,
            &format!(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, \
                 thread_id TEXT, model TEXT, updated_at TEXT, agent_json TEXT, \
                 sort_order INTEGER); \
                 CREATE TABLE projection_agent_routines (routine_id TEXT, agent_id TEXT, \
                 name TEXT, instruction TEXT, active INTEGER, timezone TEXT, \
                 limit_policy TEXT, missed_policy TEXT, run_in TEXT); \
                 CREATE TABLE projection_routine_triggers (routine_id TEXT, \
                 schedule_json TEXT); \
                 CREATE TABLE projection_agent_memories (memory_id TEXT, agent_id TEXT, \
                 text TEXT, origin TEXT, source_turn_id TEXT, created_at TEXT, \
                 updated_at TEXT, site TEXT); \
                 INSERT INTO projection_agents VALUES \
                   ('agent-1','t-1','some/model','2026-01-05T10:00:00.000Z',{},1); \
                 INSERT INTO projection_agent_routines VALUES \
                   ('r-1','agent-1','Morning','Check mail',1,'America/Fortaleza',\
                    'wait','run-once','chat'), \
                   ('r-2','agent-1','Once','Remind me',0,'America/Fortaleza',\
                    NULL,NULL,NULL); \
                 INSERT INTO projection_routine_triggers VALUES \
                   ('r-1','{{\"kind\":\"daily\",\"time\":\"09:00\"}}'), \
                   ('r-2','{{\"kind\":\"once\",\"at\":\"2026-12-20T12:00:00.000Z\"}}'); \
                 INSERT INTO projection_agent_memories VALUES \
                   ('m-1','agent-1','Likes coffee','manual',NULL,\
                    '2026-01-05T10:00:00.000Z','2026-01-05T10:00:00.000Z',NULL), \
                   ('m-2','agent-1','Lives in Feira','manual',NULL,\
                    '2026-01-05T10:00:00.000Z','2026-01-06T10:00:00.000Z',NULL);",
                sql_lit(&agent.to_string()),
            ),
        );
    }

    async fn build(
        ctx: &Ctx,
        dir: &Path,
        body: Value,
        limit: u64,
    ) -> Result<Vec<(String, Vec<u8>)>, RpcError> {
        let path = dir.join(format!("export-{}.zip", new_uuid()));
        let size = build_export(ctx, &body, limit, &path).await?;
        let bytes = std::fs::read(&path).expect("archive written");
        assert_eq!(size as usize, bytes.len());
        let _ = std::fs::remove_file(&path);
        Ok(read_zip(&bytes))
    }

    #[tokio::test]
    async fn export_packages_agent_skills_files_avatar_routines_and_memories() {
        let dir = scratch("instance-transfer-export");
        let workspace = dir.join("workspace-1");
        export_fixture(&dir, &workspace);
        let ctx = ctx_for(&dir);

        let entries = build(
            &ctx,
            &dir,
            json!({
                "agentIds": ["agent-1"],
                "includeFiles": true,
                "includeSettings": false,
            }),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect("export builds");
        let names: Vec<&str> = entries.iter().map(|(name, _)| name.as_str()).collect();

        // Manifest, avatar, skills (alpha once, delta; beta/gamma
        // excluded), then the safe workspace files.
        assert_eq!(
            names,
            [
                "openbot-transfer.json",
                "agents/agent-1/avatar.png",
                "agents/agent-1/skills/alpha/SKILL.md",
                "agents/agent-1/skills/alpha/extra.md",
                "agents/agent-1/skills/delta/SKILL.md",
                "agents/agent-1/workspace/.agents/notes.md",
                "agents/agent-1/workspace/a.txt",
                "agents/agent-1/workspace/sub/b.txt",
            ],
            "{names:?}"
        );
        // No host state, unsafe path or skipped prefix leaks in.
        for name in &names {
            for banned in [
                "openbot.db",
                "settings",
                ".env",
                ".openbot",
                "node_modules",
                ".git",
                "archive.zip",
                "private-key",
                "shared/",
                "secret.txt",
            ] {
                assert!(!name.contains(banned), "{name} leaks {banned}");
            }
        }
        let avatar = &entries[1].1;
        assert_eq!(avatar, b"PNGDATA");

        let manifest = manifest_of(&entries);
        assert_eq!(manifest["format"], "openbot-instance-transfer");
        assert_eq!(manifest["version"], 1);
        assert_eq!(manifest["settings"], Value::Null);
        assert_eq!(manifest["shared"], Value::Null);
        assert_eq!(manifest["signedIn"], json!([]));
        assert!(manifest["source"]["exportedAt"].is_string());
        let agents = manifest["agents"].as_array().expect("agents");
        assert_eq!(agents.len(), 1);
        let agent = &agents[0];
        assert_eq!(agent["key"], "agent-1");
        assert_eq!(agent["name"], "Alpha");
        assert_eq!(agent["title"], "First agent");
        assert_eq!(agent["description"], "Does things");
        assert_eq!(agent["avatarSeed"], "seed-1");
        assert_eq!(agent["avatarHue"], 215);
        assert_eq!(agent["avatar"], "agents/agent-1/avatar.png");
        assert_eq!(agent["provider"], "opencode");
        assert_eq!(agent["model"], "some/model");
        assert_eq!(agent["reasoningEffort"], "high");
        assert_eq!(agent["notifications"], false);
        assert_eq!(agent["avatarColor"], "#00ff88");
        assert_eq!(agent["busyMessageMode"], "queue");
        assert_eq!(agent["taskLimit"], 2);
        assert_eq!(
            agent["skills"],
            json!([
                "agents/agent-1/skills/alpha",
                "agents/agent-1/skills/delta"
            ])
        );
        assert_eq!(agent["files"], "agents/agent-1/workspace");
        // Recurring and one-time routines split, policies carried.
        assert_eq!(
            agent["routines"],
            json!([{
                "key": "r-1",
                "name": "Morning",
                "instruction": "Check mail",
                "active": true,
                "timezone": "America/Fortaleza",
                "schedule": {"kind": "daily", "time": "09:00"},
                "limitPolicy": "wait",
                "missedPolicy": "run-once",
                "runIn": "chat",
            }])
        );
        assert_eq!(
            agent["oneTimeRoutines"],
            json!([{
                "key": "r-2",
                "name": "Once",
                "instruction": "Remind me",
                "active": false,
                "timezone": "America/Fortaleza",
                "schedule": {"kind": "once", "at": "2026-12-20T12:00:00.000Z"},
            }])
        );
        let mut memories: Vec<&str> = agent["memories"]
            .as_array()
            .expect("memories")
            .iter()
            .map(|memory| memory["text"].as_str().expect("memory text"))
            .collect();
        memories.sort_unstable();
        assert_eq!(memories, ["Likes coffee", "Lives in Feira"]);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn export_without_files_keeps_skills_and_nulls_the_files_field() {
        let dir = scratch("instance-transfer-export-nofiles");
        let workspace = dir.join("workspace-1");
        export_fixture(&dir, &workspace);
        let ctx = ctx_for(&dir);

        let entries = build(
            &ctx,
            &dir,
            json!({
                "agentIds": ["agent-1"],
                "includeFiles": false,
                "includeSettings": false,
            }),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect("export builds");
        let names: Vec<&str> = entries.iter().map(|(name, _)| name.as_str()).collect();
        assert!(
            names.iter().all(|name| !name.contains("/workspace/")),
            "{names:?}"
        );
        assert!(
            names.contains(&"agents/agent-1/skills/alpha/SKILL.md"),
            "skills export regardless of includeFiles: {names:?}"
        );
        let manifest = manifest_of(&entries);
        assert_eq!(manifest["agents"][0]["files"], Value::Null);
        assert_eq!(manifest["shared"], Value::Null);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn export_refuses_settings_history_unknown_agents_and_bad_input() {
        let dir = scratch("instance-transfer-export-refuse");
        let workspace = dir.join("workspace-1");
        export_fixture(&dir, &workspace);
        let ctx = ctx_for(&dir);

        // Settings: the honest per-request 400, never a silent omit.
        let err = build(
            &ctx,
            &dir,
            json!({
                "agentIds": ["agent-1"],
                "includeFiles": true,
                "includeSettings": true,
            }),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect_err("settings refused");
        assert_eq!(err.status, 400);
        assert_eq!(err.code, "invalid_request");
        assert!(err.message.contains("includeSettings"), "{}", err.message);

        // Beyond-v1 flags the Bun parser accepts are refused too.
        let err = build(
            &ctx,
            &dir,
            json!({
                "agentIds": ["agent-1"],
                "includeFiles": false,
                "includeSettings": false,
                "includeHistory": true,
            }),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect_err("history refused");
        assert_eq!(err.status, 400);

        // Unknown agent id: the Bun 400, not a 404 and not a skip.
        let err = build(
            &ctx,
            &dir,
            json!({
                "agentIds": ["agent-1", "ghost"],
                "includeFiles": false,
                "includeSettings": false,
            }),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect_err("unknown agent refused");
        assert_eq!(err.status, 400);
        assert_eq!(
            err.message,
            "The selection names an agent that is not in the export."
        );

        // Malformed selections and flags, the Bun parse errors.
        for body in [
            json!({"agentIds": [], "includeFiles": true, "includeSettings": false}),
            json!({
                "agentIds": ["agent-1", "agent-1"],
                "includeFiles": true,
                "includeSettings": false,
            }),
            json!({"agentIds": ["agent-1"], "includeFiles": "yes", "includeSettings": false}),
            json!({"agentIds": ["agent-1"], "includeFiles": true}),
            json!({}),
        ] {
            let err = build(&ctx, &dir, body.clone(), EXPORT_LIMIT_BYTES)
                .await
                .expect_err("bad input refused");
            assert_eq!(err.status, 400, "{body}");
            assert_eq!(err.code, "invalid_request", "{body}");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn export_enforces_the_byte_ceiling() {
        let dir = scratch("instance-transfer-export-ceiling");
        let workspace = dir.join("workspace-1");
        export_fixture(&dir, &workspace);
        let ctx = ctx_for(&dir);
        let body = json!({
            "agentIds": ["agent-1"],
            "includeFiles": true,
            "includeSettings": false,
        });

        // A tiny injected ceiling: the counted payload alone exceeds
        // it, so nothing is written.
        let path = dir.join("too-large.zip");
        let err = build_export(&ctx, &body, 64, &path)
            .await
            .expect_err("ceiling enforced");
        assert_eq!(err.status, 400);
        assert!(err.message.contains("100 MB"), "{}", err.message);
        assert!(!path.exists(), "no partial archive left behind");

        // The same export fits under the real ceiling.
        let entries = build(&ctx, &dir, body, EXPORT_LIMIT_BYTES)
            .await
            .expect("export fits");
        assert!(!entries.is_empty());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn export_streams_over_the_files_channel_like_a_download() {
        let dir = scratch("instance-transfer-export-rpc");
        let workspace = dir.join("workspace-1");
        export_fixture(&dir, &workspace);
        let ctx = ctx_for(&dir);

        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("instance-transfer-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": "POST",
                "path": "/v1/instance-transfer/export",
                "body": {
                    "agentIds": ["agent-1"],
                    "includeFiles": false,
                    "includeSettings": false,
                },
                "capabilities": ["capability-baseline-v1"],
            },
        });
        // `handle_text` drops binary payloads, so the zip chunks are
        // not visible here; the file-open/file-complete text frames
        // and the rpc file reference are the wire contract.
        let frames = handle_text(&ctx, "rpc", &request.to_string()).await;
        let frame = only_rpc_frame(&frames);
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(frame["result"]["body"], Value::Null);
        assert_eq!(frame["result"]["file"]["name"], "openbot-transfer.zip");
        assert_eq!(frame["result"]["file"]["mimeType"], "application/zip");
        assert!(
            frame["result"]["file"]["size"].as_u64().unwrap_or(0) > 0,
            "{frame}"
        );
        let transfer_id = frame["result"]["file"]["transferId"]
            .as_str()
            .expect("transfer id")
            .to_string();
        let files: Vec<Value> = frames
            .iter()
            .filter(|(kind, _)| kind == "files")
            .map(|(_, text)| serde_json::from_str(text).expect("files frame is JSON"))
            .collect();
        assert_eq!(files.len(), 2, "{files:?}");
        assert_eq!(files[0]["type"], "file-open");
        assert_eq!(files[0]["transferId"], transfer_id);
        assert_eq!(files[0]["mimeType"], "application/zip");
        assert_eq!(files[0]["size"], frame["result"]["file"]["size"]);
        assert_eq!(files[1]["type"], "file-complete");
        assert_eq!(files[1]["transferId"], transfer_id);

        // The settings refusal also holds through the dispatch arm.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/instance-transfer/export",
            json!({
                "agentIds": ["agent-1"],
                "includeFiles": false,
                "includeSettings": true,
            }),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }
}
