//! `storage-v1` routes (contracts `team-protocol/storage-v1.ts`) plus the
//! `storage-disk-v1` disk probe (`storage-disk-v1.ts`):
//!
//! * `POST /v1/storage/usage` `{scope:"host"|"agent"|"conversation",
//!   agentId?, conversationId?, force?}` -> usage decoder shape
//!   (`breakdown`/`agents`/`conversations`/`files`/`freeBytes`/`truncated`).
//! * `POST /v1/storage/delete-file` `{fileId}` -> `{}`; only attachment
//!   drafts under `<user_data>/attachment-drafts/<id>/` created by this host
//!   can be removed.
//! * `POST /v1/storage/clear` `{category:"caches"|"logs"}` -> `{}`;
//!   `caches` empties only the upload staging dir (`file-transfers`),
//!   `logs` empties only `<user_data>/logs`. The database and everything
//!   outside those two host-owned dirs is never touched.
//! * `POST|GET /v1/storage/disk` -> `{freeBytes,totalBytes}` (nullable).
//!
//! Every id is identifier-validated (`[A-Za-z0-9:_-]{1,128}`): `..`, path
//! separators and absolute paths are rejected before any filesystem access,
//! and directory scans never follow symlinks.

use std::collections::BTreeMap;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;

use serde_json::{json, Value};

use crate::Ctx;

pub const MAX_FILES: usize = 2_000;
const MAX_AGENTS: usize = 500;
const EPOCH_AT: &str = "1970-01-01T00:00:00.000Z";

pub struct StorageError {
    pub code: String,
    pub message: String,
    pub status: u16,
}

impl StorageError {
    fn invalid(message: &str) -> Self {
        Self {
            code: "invalid_request".to_string(),
            message: message.to_string(),
            status: 400,
        }
    }
    fn not_found(message: &str) -> Self {
        Self {
            code: "not_found".to_string(),
            message: message.to_string(),
            status: 404,
        }
    }
    fn host_error(message: &str) -> Self {
        Self {
            code: "host_error".to_string(),
            message: message.to_string(),
            status: 500,
        }
    }
}

/// Same identifier pattern as `rpc.rs` (`is_identifier`): no separators, no
/// dots, so `../../etc/passwd` and absolute paths can never validate.
pub fn is_identifier(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 128
        && !value.contains("..")
        && value
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b':' || b == b'-')
}

pub fn base_dir(user_data: &Path) -> PathBuf {
    if user_data.is_file() {
        user_data
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or_else(|| user_data.to_path_buf())
    } else {
        user_data.to_path_buf()
    }
}

/// Mirrors `rpc.rs::db_path` (kept local so `rpc.rs` only gains match arms).
fn db_file(base: &Path, user_data: &Path) -> PathBuf {
    if user_data.is_file() {
        return user_data.to_path_buf();
    }
    let direct = base.join("openbot.db");
    if direct.is_file() {
        return direct;
    }
    let nested = base.join(".config/OpenBot/openbot.db");
    if nested.is_file() {
        return nested;
    }
    direct
}

fn db_sibling(db: &Path, suffix: &str) -> PathBuf {
    let mut os = db.as_os_str().to_owned();
    os.push(suffix);
    PathBuf::from(os)
}

fn db_bytes(db: &Path) -> u64 {
    ["", "-wal", "-shm"]
        .iter()
        .map(|suffix| {
            fs::metadata(db_sibling(db, suffix))
                .map(|md| md.len())
                .unwrap_or(0)
        })
        .fold(0u64, u64::saturating_add)
}

#[derive(Default, Clone, Copy)]
struct Scan {
    bytes: u64,
    files: u64,
}

/// Recursive size/count without following symlinks. `exclude_dirs` /
/// `exclude_files` only apply to direct children of `root` (used when the
/// workdir contains or equals `user_data`, so the host subdirs and the DB
/// are not double-counted as workspace bytes).
fn scan_dir_excluding(root: &Path, exclude_dirs: &[&str], exclude_files: &[&str]) -> Scan {
    let mut scan = Scan::default();
    let Ok(md) = fs::symlink_metadata(root) else {
        return scan;
    };
    if !md.is_dir() {
        if md.is_file() || md.file_type().is_symlink() {
            scan.bytes = md.len();
            scan.files = 1;
        }
        return scan;
    }
    let mut stack = vec![root.to_path_buf()];
    while let Some(dir) = stack.pop() {
        let Ok(entries) = fs::read_dir(&dir) else {
            continue;
        };
        for entry in entries.flatten() {
            let path = entry.path();
            let Ok(md) = fs::symlink_metadata(&path) else {
                continue;
            };
            let ft = md.file_type();
            if path.parent() == Some(root) {
                let name = entry.file_name();
                let name = name.to_string_lossy();
                if ft.is_dir() && exclude_dirs.contains(&name.as_ref()) {
                    continue;
                }
                if !ft.is_dir() && exclude_files.contains(&name.as_ref()) {
                    continue;
                }
            }
            if ft.is_symlink() {
                scan.bytes = scan.bytes.saturating_add(md.len());
                scan.files = scan.files.saturating_add(1);
            } else if ft.is_dir() {
                stack.push(path);
            } else {
                scan.bytes = scan.bytes.saturating_add(md.len());
                scan.files = scan.files.saturating_add(1);
            }
        }
    }
    scan
}

fn scan_dir(root: &Path) -> Scan {
    scan_dir_excluding(root, &[], &[])
}

fn workspace_scan(workdir: &Path, base: &Path, db: &Path) -> Scan {
    let overlap = workdir.starts_with(base) || base.starts_with(workdir);
    if !overlap {
        return scan_dir(workdir);
    }
    let mut exclude_files: Vec<String> = Vec::new();
    if workdir == base {
        if let Some(name) = db.file_name().map(|n| n.to_string_lossy().into_owned()) {
            exclude_files.push(name.clone());
            exclude_files.push(format!("{name}-wal"));
            exclude_files.push(format!("{name}-shm"));
        }
    }
    let dirs: Vec<&str> = vec!["attachment-drafts", "file-transfers", "logs"];
    let files: Vec<&str> = exclude_files.iter().map(String::as_str).collect();
    scan_dir_excluding(workdir, &dirs, &files)
}

/// Per-agent workspace dir under `user_data`, if one exists. The id is
/// identifier-validated by callers, so the join cannot escape `base`.
fn agent_dir(base: &Path, agent_id: &str) -> Option<PathBuf> {
    [
        base.join("workspaces").join(agent_id),
        base.join("agents").join(agent_id),
    ]
    .into_iter()
    .find(|cand| cand.is_dir())
}

fn agent_scan(base: &Path, workdir: &Path, db: &Path, agent_id: &str) -> Scan {
    match agent_dir(base, agent_id) {
        Some(dir) => scan_dir(&dir),
        None => workspace_scan(workdir, base, db),
    }
}

fn discover_agents(base: &Path) -> Vec<String> {
    let mut ids = Vec::new();
    for root in [base.join("workspaces"), base.join("agents")] {
        let Ok(entries) = fs::read_dir(&root) else {
            continue;
        };
        for entry in entries.flatten() {
            let name = entry.file_name();
            let name = name.to_string_lossy();
            if is_identifier(&name) && entry.path().is_dir() && !ids.iter().any(|id| id == &*name) {
                ids.push(name.into_owned());
            }
        }
    }
    ids.sort();
    ids
}

fn agent_row(base: &Path, workdir: &Path, db: &Path, agent_id: &str) -> Value {
    let scan = agent_scan(base, workdir, db, agent_id);
    json!({
        "agentId": agent_id,
        "bytes": scan.bytes,
        "fileCount": scan.files,
        "conversationCount": 0,
    })
}

fn bounded(text: &str, max: usize) -> String {
    text.chars().take(max).collect()
}

fn rfc3339_millis(time: std::time::SystemTime) -> String {
    chrono::DateTime::<chrono::Utc>::from(time)
        .format("%Y-%m-%dT%H:%M:%S%.3fZ")
        .to_string()
}

fn mime_for_name(name: &str) -> &'static str {
    let ext = name
        .rsplit_once('.')
        .map(|(_, e)| e.to_ascii_lowercase())
        .unwrap_or_default();
    match ext.as_str() {
        "png" => "image/png",
        "jpg" | "jpeg" => "image/jpeg",
        "gif" => "image/gif",
        "webp" => "image/webp",
        "avif" => "image/avif",
        "svg" => "image/svg+xml",
        "pdf" => "application/pdf",
        "txt" => "text/plain",
        "md" | "markdown" => "text/markdown",
        "json" | "jsonl" => "application/json",
        "csv" => "text/csv",
        "mp4" => "video/mp4",
        "zip" => "application/zip",
        "eml" => "message/rfc822",
        _ => "application/octet-stream",
    }
}

fn file_row(
    id: &str,
    name: &str,
    size: u64,
    mime: &str,
    created_at: &str,
    status: &str,
    deletable: bool,
) -> Value {
    let name = bounded(name, 255);
    let mime = bounded(mime, 255);
    let summary = crate::files::attachment_json(id, &name, size, &mime);
    json!({
        "id": id,
        "name": name,
        "size": size,
        "kind": summary["kind"],
        "mimeType": mime,
        "previewKind": summary["previewKind"],
        "previewUrl": summary["previewUrl"],
        "source": "attachment",
        "agentId": Value::Null,
        "conversation": Value::Null,
        "messageId": Value::Null,
        "createdAt": bounded(created_at, 64),
        "status": status,
        "deletable": deletable,
    })
}

/// Attachment drafts created by this host: `<drafts>/<id>/<file>` plus the
/// `<drafts>/<id>.json` metadata written by `files::Store`. A metadata path
/// that escapes `<drafts>/<id>/` is reported as `missing`, never followed.
pub fn list_files(base: &Path) -> Vec<Value> {
    let drafts = base.join("attachment-drafts");
    let mut rows: BTreeMap<String, Value> = BTreeMap::new();
    let Ok(entries) = fs::read_dir(&drafts) else {
        return Vec::new();
    };
    let mut names: Vec<std::ffi::OsString> = entries.flatten().map(|e| e.file_name()).collect();
    names.sort();

    // Bare draft dirs (also the shape a hand-made/scratch store takes).
    for name in &names {
        let id = name.to_string_lossy().into_owned();
        if !is_identifier(&id) || id.ends_with(".json") {
            continue;
        }
        let dir = drafts.join(&id);
        if !dir.is_dir() {
            continue;
        }
        let Ok(files) = fs::read_dir(&dir) else {
            continue;
        };
        let mut inner: Vec<_> = files.flatten().collect();
        inner.sort_by_key(|e| e.file_name());
        for entry in inner {
            let path = entry.path();
            let Ok(md) = fs::symlink_metadata(&path) else {
                continue;
            };
            if md.file_type().is_symlink() || !md.is_file() {
                continue;
            }
            let fname = entry.file_name().to_string_lossy().into_owned();
            let created = entry
                .metadata()
                .and_then(|md| md.modified())
                .map(rfc3339_millis)
                .unwrap_or_else(|_| EPOCH_AT.to_string());
            rows.insert(
                id.clone(),
                file_row(
                    &id,
                    &fname,
                    md.len(),
                    mime_for_name(&fname),
                    &created,
                    "available",
                    true,
                ),
            );
            break;
        }
    }

    // Metadata written by `save_attachment` wins over the bare-dir row.
    for name in &names {
        let fname = name.to_string_lossy().into_owned();
        let Some(id) = fname.strip_suffix(".json") else {
            continue;
        };
        if !is_identifier(id) {
            continue;
        }
        let Ok(text) = fs::read_to_string(drafts.join(&fname)) else {
            continue;
        };
        let Ok(meta) = serde_json::from_str::<Value>(&text) else {
            continue;
        };
        if meta.get("id").and_then(Value::as_str) != Some(id) {
            continue;
        }
        let attach_name = meta.get("name").and_then(Value::as_str).unwrap_or("");
        let mime = meta
            .get("mimeType")
            .and_then(Value::as_str)
            .unwrap_or("application/octet-stream");
        let created = meta
            .get("createdAt")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty() && s.len() <= 64)
            .unwrap_or(EPOCH_AT);
        let meta_path = meta.get("path").and_then(Value::as_str).map(PathBuf::from);
        let inside = meta_path
            .as_ref()
            .is_some_and(|path| is_deletable_attachment(path, &drafts, id));
        let (size, status, deletable) = match (inside, &meta_path) {
            (true, Some(path)) if path.is_file() => (
                fs::metadata(path).map(|md| md.len()).unwrap_or(0),
                "available",
                true,
            ),
            _ => (
                meta.get("size").and_then(Value::as_u64).unwrap_or(0),
                "missing",
                false,
            ),
        };
        rows.insert(
            id.to_string(),
            file_row(id, attach_name, size, mime, created, status, deletable),
        );
    }
    rows.into_values().collect()
}

fn nearest_existing(path: &Path) -> PathBuf {
    let mut cur = path.to_path_buf();
    loop {
        if cur.exists() {
            return cur;
        }
        match cur.parent() {
            Some(parent) => cur = parent.to_path_buf(),
            None => return PathBuf::from("/"),
        }
    }
}

/// True only when `path` canonicalises to a real file directly under
/// `<drafts>/<id>/`. A symlink pointing outside the drafts dir, or any
/// canonicalisation failure, reports "not deletable" (`false`): never
/// treated as allowed.
pub fn is_deletable_attachment(path: &Path, drafts: &Path, id: &str) -> bool {
    let (Ok(real_path), Ok(real_drafts)) = (fs::canonicalize(path), fs::canonicalize(drafts))
    else {
        return false;
    };
    let parent = real_path.parent();
    parent.is_some_and(|p| p.starts_with(&real_drafts) && p.file_name().is_some_and(|n| n == id))
}

/// Parses `df -k -P` output: `Filesystem 1K-blocks Used Available ...`.
pub fn parse_df_k(text: &str) -> (Option<u64>, Option<u64>) {
    for line in text.lines() {
        if line.starts_with("Filesystem") {
            continue;
        }
        let fields: Vec<&str> = line.split_whitespace().collect();
        if fields.len() < 4 {
            continue;
        }
        let total = fields[1]
            .parse::<u64>()
            .ok()
            .and_then(|k| k.checked_mul(1024));
        let free = fields[3]
            .parse::<u64>()
            .ok()
            .and_then(|k| k.checked_mul(1024));
        if total.is_some() || free.is_some() {
            return (free, total);
        }
    }
    (None, None)
}

fn disk_usage(path: &Path) -> (Option<u64>, Option<u64>) {
    let probe = nearest_existing(path);
    let Ok(output) = Command::new("df").args(["-k", "-P"]).arg(&probe).output() else {
        return (None, None);
    };
    if !output.status.success() {
        return (None, None);
    }
    parse_df_k(&String::from_utf8_lossy(&output.stdout))
}

fn breakdown_row(category: &str, bytes: u64, removable: bool) -> Value {
    json!({"category": category, "bytes": bytes, "removable": removable})
}

fn optional_id(body: &Value, key: &str) -> Result<Option<String>, StorageError> {
    match body.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::String(text)) if is_identifier(text) => Ok(Some(text.clone())),
        _ => Err(StorageError::invalid("storage identifier is invalid")),
    }
}

/// `usage` validate phase: the only part that runs on the async runtime.
/// Everything below (workdir scan, draft listing, the `df` probe) is moved
/// to a blocking thread by `usage` — a huge workdir must not pin a worker.
struct UsageRequest {
    scope: String,
    agent_id: Option<String>,
    conversation_id: Option<String>,
}

fn parse_usage_request(body: &Value) -> Result<UsageRequest, StorageError> {
    if body.as_object().is_none() {
        return Err(StorageError::invalid(
            "storage usage request must be an object",
        ));
    }
    let scope = body
        .get("scope")
        .and_then(Value::as_str)
        .filter(|s| matches!(*s, "host" | "agent" | "conversation"))
        .ok_or_else(|| StorageError::invalid("scope is invalid"))?
        .to_string();
    let agent_id = optional_id(body, "agentId")?;
    let conversation_id = optional_id(body, "conversationId")?;
    if let Some(force) = body.get("force") {
        if !force.is_null() && !force.is_boolean() {
            return Err(StorageError::invalid("force is invalid"));
        }
    }
    if scope == "agent" && agent_id.is_none() {
        return Err(StorageError::invalid("agentId is required"));
    }
    if scope == "conversation" && conversation_id.is_none() {
        return Err(StorageError::invalid("conversationId is required"));
    }
    Ok(UsageRequest {
        scope,
        agent_id,
        conversation_id,
    })
}

/// Blocking half of `usage` (P0.1): recursive scans, draft listing and the
/// `df` probe — filesystem and subprocess work that must never run on the
/// async runtime.
fn usage_blocking(base: &Path, workdir: &Path, db: &Path, request: &UsageRequest) -> Value {
    let UsageRequest {
        scope,
        agent_id,
        conversation_id,
    } = request;
    let (free_bytes, _total) = disk_usage(base);
    let all_files = list_files(base);
    let mut truncated = all_files.len() > MAX_FILES;
    let files: Vec<Value> = match scope.as_str() {
        "host" => all_files.clone(),
        "agent" => all_files
            .iter()
            .filter(|f| f.get("agentId").and_then(Value::as_str) == agent_id.as_deref())
            .cloned()
            .collect(),
        _ => all_files
            .iter()
            .filter(|f| {
                f.get("conversation")
                    .and_then(|c| c.get("id"))
                    .and_then(Value::as_str)
                    == conversation_id.as_deref()
            })
            .cloned()
            .collect(),
    };
    let mut files = files;
    if files.len() > MAX_FILES {
        truncated = true;
        files.truncate(MAX_FILES);
    }
    let filtered_file_bytes: u64 = files
        .iter()
        .filter_map(|f| f.get("size").and_then(Value::as_u64))
        .fold(0u64, u64::saturating_add);

    let (breakdown, agents) = match scope.as_str() {
        "agent" => {
            let id = agent_id.as_deref().unwrap_or_default();
            let scan = agent_scan(base, workdir, db, id);
            (
                vec![
                    breakdown_row("workspaces", scan.bytes, false),
                    breakdown_row("attachments", filtered_file_bytes, false),
                    breakdown_row("generated", 0, false),
                    breakdown_row("chats", 0, false),
                    breakdown_row("downloads", 0, false),
                    breakdown_row("caches", 0, true),
                    breakdown_row("runtimes", 0, false),
                    breakdown_row("logs", 0, true),
                ],
                vec![agent_row(base, workdir, db, id)],
            )
        }
        "conversation" => {
            let agents = match agent_id.as_deref() {
                Some(id) => vec![agent_row(base, workdir, db, id)],
                None => Vec::new(),
            };
            (
                vec![
                    breakdown_row("workspaces", 0, false),
                    breakdown_row("attachments", filtered_file_bytes, false),
                    breakdown_row("generated", 0, false),
                    breakdown_row("chats", 0, false),
                    breakdown_row("downloads", 0, false),
                    breakdown_row("caches", 0, true),
                    breakdown_row("runtimes", 0, false),
                    breakdown_row("logs", 0, true),
                ],
                agents,
            )
        }
        _ => {
            let mut agents: Vec<Value> = discover_agents(base)
                .iter()
                .map(|id| agent_row(base, workdir, db, id))
                .collect();
            if agents.len() > MAX_AGENTS {
                truncated = true;
                agents.truncate(MAX_AGENTS);
            }
            (
                vec![
                    breakdown_row("workspaces", workspace_scan(workdir, base, db).bytes, false),
                    breakdown_row(
                        "attachments",
                        scan_dir(&base.join("attachment-drafts")).bytes,
                        false,
                    ),
                    breakdown_row("generated", scan_dir(&base.join("generated")).bytes, false),
                    breakdown_row("chats", db_bytes(db), false),
                    breakdown_row("downloads", scan_dir(&base.join("downloads")).bytes, false),
                    breakdown_row("caches", scan_dir(&base.join("file-transfers")).bytes, true),
                    breakdown_row("runtimes", scan_dir(&base.join("runtimes")).bytes, false),
                    breakdown_row("logs", scan_dir(&base.join("logs")).bytes, true),
                ],
                agents,
            )
        }
    };

    json!({
        "scope": scope,
        "agentId": agent_id,
        "conversationId": conversation_id,
        "scannedAt": chrono::Utc::now().format("%Y-%m-%dT%H:%M:%S%.3fZ").to_string(),
        "freeBytes": free_bytes,
        "breakdown": breakdown,
        "agents": agents,
        "conversations": [],
        "files": files,
        "truncated": truncated,
    })
}

pub async fn usage(ctx: &Ctx, body: &Value) -> Result<Value, StorageError> {
    let request = parse_usage_request(body)?;
    let base = base_dir(&ctx.user_data);
    let workdir = ctx.workdir.clone();
    let db = db_file(&base, &ctx.user_data);
    tokio::task::spawn_blocking(move || usage_blocking(&base, &workdir, &db, &request))
        .await
        .map_err(|_| StorageError::host_error("storage usage task failed"))
}

/// `GET|POST /v1/storage/disk`: the `df` probe runs on a blocking thread, so
/// a slow filesystem cannot pin an async worker (same rule as `usage`).
pub async fn disk(ctx: &Ctx) -> Value {
    let base = base_dir(&ctx.user_data);
    tokio::task::spawn_blocking(move || {
        let (free_bytes, total_bytes) = disk_usage(&base);
        json!({"freeBytes": free_bytes, "totalBytes": total_bytes})
    })
    .await
    .unwrap_or_else(|_| json!({"freeBytes": null, "totalBytes": null}))
}

/// Removes the *contents* of one host-owned dir (`file-transfers` staging
/// or `logs`), keeping the dir itself. The root itself must be a real
/// directory: a symlinked root (or a non-directory) is refused, never
/// followed, so a planted `logs -> /somewhere/else` link cannot turn a
/// clear into deleting the link target's contents. Child symlinks are
/// unlinked, never followed (`remove_dir_all` on a real child dir also
/// unlinks symlinks inside it instead of following them). A missing root
/// is nothing to clear; any removal failure is reported, not hidden
/// behind a success reply.
fn clear_dir(root: &Path) -> Result<(), StorageError> {
    let md = match fs::symlink_metadata(root) {
        Ok(md) => md,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(()),
        Err(_) => {
            return Err(StorageError::host_error(
                "cannot inspect the storage directory",
            ))
        }
    };
    if md.file_type().is_symlink() || !md.is_dir() {
        eprintln!(
            "storage: refusing to clear {}: not a real directory (symlink or file)",
            root.display()
        );
        return Err(StorageError::host_error(
            "storage directory is a symlink; refusing to clear it",
        ));
    }
    let entries = fs::read_dir(root)
        .map_err(|_| StorageError::host_error("cannot read the storage directory"))?;
    let mut failed = false;
    for entry in entries {
        let Ok(entry) = entry else {
            failed = true;
            continue;
        };
        let path = entry.path();
        let removed = match fs::symlink_metadata(&path) {
            Ok(md) if md.is_dir() && !md.file_type().is_symlink() => fs::remove_dir_all(&path),
            Ok(_) => fs::remove_file(&path),
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(()),
            Err(e) => Err(e),
        };
        if removed.is_err() {
            failed = true;
        }
    }
    if failed {
        Err(StorageError::host_error(
            "some storage entries could not be removed",
        ))
    } else {
        Ok(())
    }
}

/// Per-root lock so two concurrent clears of the same directory
/// serialise instead of racing `remove_dir_all` over each other's
/// entries (which reported spurious failures).
fn clear_lock(root: &Path) -> std::sync::Arc<std::sync::Mutex<()>> {
    static LOCKS: std::sync::OnceLock<
        std::sync::Mutex<std::collections::HashMap<PathBuf, std::sync::Arc<std::sync::Mutex<()>>>>,
    > = std::sync::OnceLock::new();
    let locks = LOCKS.get_or_init(|| std::sync::Mutex::new(std::collections::HashMap::new()));
    let mut guard = locks.lock().unwrap_or_else(|e| e.into_inner());
    if guard.len() > 64 {
        guard.retain(|_, lock| std::sync::Arc::strong_count(lock) > 1);
    }
    guard
        .entry(root.to_path_buf())
        .or_insert_with(|| std::sync::Arc::new(std::sync::Mutex::new(())))
        .clone()
}

pub fn clear(ctx: &Ctx, body: &Value) -> Result<Value, StorageError> {
    let category = body
        .get("category")
        .and_then(Value::as_str)
        .filter(|c| matches!(*c, "caches" | "logs"))
        .ok_or_else(|| StorageError::invalid("category is invalid"))?;
    let base = base_dir(&ctx.user_data);
    // Only dirs this host creates: upload staging for `caches`, the log
    // dir for `logs`. Never the DB, never attachment drafts, never
    // anything else under `user_data`.
    let root = if category == "caches" {
        base.join("file-transfers")
    } else {
        base.join("logs")
    };
    let lock = clear_lock(&root);
    let _guard = lock.lock().unwrap_or_else(|e| e.into_inner());
    clear_dir(&root)?;
    Ok(json!({}))
}

/// [`clear`] on a blocking thread, for async callers (directory
/// removal is sync IO and can be slow on a large staging dir).
pub async fn clear_async(ctx: &Ctx, body: &Value) -> Result<Value, StorageError> {
    let ctx = ctx.clone();
    let body = body.clone();
    tokio::task::spawn_blocking(move || clear(&ctx, &body))
        .await
        .map_err(|_| StorageError::host_error("storage clear task failed"))?
}

/// [`delete_file`] on a blocking thread, for async callers.
pub async fn delete_file_async(ctx: &Ctx, body: &Value) -> Result<Value, StorageError> {
    let ctx = ctx.clone();
    let body = body.clone();
    tokio::task::spawn_blocking(move || delete_file(&ctx, &body))
        .await
        .map_err(|_| StorageError::host_error("storage delete task failed"))?
}

pub fn delete_file(ctx: &Ctx, body: &Value) -> Result<Value, StorageError> {
    let file_id = body
        .get("fileId")
        .and_then(Value::as_str)
        .filter(|id| is_identifier(id))
        .ok_or_else(|| StorageError::invalid("fileId is invalid"))?;
    // `Store::delete_attachment` re-validates the id and only ever removes
    // `<drafts>/<id>/` + `<drafts>/<id>.json`.
    if ctx.files.delete_attachment(file_id) {
        Ok(json!({}))
    } else {
        Err(StorageError::not_found("stored file not found"))
    }
}

// NOTE: HTTP-surface tests moved to openbot-rpc (src/core_http_tests.rs)
// in the crate split: openbot-core cannot dev-depend on openbot-rpc
// (dev-dep cycle duplicates the core types under test).

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Arc;

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{}", crate::new_uuid()));
        fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

    /// `StorageError` has no `Debug`, so `expect` cannot be used on
    /// these results directly.
    fn ok(result: Result<Value, StorageError>, what: &str) {
        if let Err(error) = result {
            panic!("{what}: {} {}", error.code, error.message);
        }
    }

    fn ctx_for(dir: &Path) -> Ctx {
        Ctx {
            acp: Arc::new(crate::acp::Acp::new("/nonexistent-acp-agent".to_string())),
            workdir: dir.to_path_buf(),
            user_data: dir.to_path_buf(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(crate::files::Store::new(dir)),
        }
    }

    #[test]
    fn clear_refuses_a_symlinked_root_and_keeps_the_target() {
        let dir = scratch("storage-clear-root-link");
        let outside = scratch("storage-clear-outside");
        fs::write(outside.join("keep.txt"), "keep").expect("seed outside");
        // A planted `logs` symlink pointing outside user_data.
        std::os::unix::fs::symlink(&outside, dir.join("logs")).expect("plant symlink");
        let ctx = ctx_for(&dir);
        let result = clear(&ctx, &json!({"category": "logs"}));
        assert!(result.is_err(), "symlinked root must be refused");
        assert_eq!(
            fs::read_to_string(outside.join("keep.txt")).expect("outside file"),
            "keep",
            "the symlink target must be untouched"
        );
        let _ = fs::remove_dir_all(&dir);
        let _ = fs::remove_dir_all(&outside);
    }

    #[test]
    fn clear_unlinks_child_symlinks_without_following_them() {
        let dir = scratch("storage-clear-child-link");
        let outside = scratch("storage-clear-child-outside");
        fs::write(outside.join("keep.txt"), "keep").expect("seed outside");
        let logs = dir.join("logs");
        fs::create_dir_all(logs.join("sub")).expect("create logs");
        fs::write(logs.join("a.log"), "a").expect("seed log");
        fs::write(logs.join("sub/b.log"), "b").expect("seed nested log");
        std::os::unix::fs::symlink(&outside, logs.join("escape")).expect("plant child symlink");
        std::os::unix::fs::symlink(&outside, logs.join("sub/escape")).expect("plant nested link");
        let ctx = ctx_for(&dir);
        ok(clear(&ctx, &json!({"category": "logs"})), "clear real dir");
        assert!(logs.is_dir(), "the root itself stays");
        assert_eq!(fs::read_dir(&logs).expect("read logs").count(), 0);
        assert_eq!(
            fs::read_to_string(outside.join("keep.txt")).expect("outside file"),
            "keep",
            "child symlink targets must be untouched"
        );
        // Clearing again (now empty) and clearing a missing dir both pass.
        ok(clear(&ctx, &json!({"category": "logs"})), "clear empty dir");
        ok(
            clear(&ctx, &json!({"category": "caches"})),
            "clear missing dir",
        );
        let _ = fs::remove_dir_all(&dir);
        let _ = fs::remove_dir_all(&outside);
    }
}
