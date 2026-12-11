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
//! Export/summary hardening (S3, defense in depth): the stored
//! `workspacePath` is untrusted input, so before any walk it is
//! canonicalized and refused when it is, contains, or sits inside
//! host state — the userData directory (except the agent's own
//! designated `workspaces/<id>` / `agents/<id>` subtree), the host
//! home itself or an ancestor of it, a sensitive home subtree
//! (`.config`, `.ssh`, `.gnupg`, `.aws`, …), another agent's
//! `~/OpenBot/Agents/<id>` folder, or a system root (`/etc`,
//! `/root`, `/proc`, `/sys`, `/dev`). A blanket refusal of every
//! path inside home would break the default agent workspace
//! (`~/OpenBot/Agents/<id>`) and ordinary project folders, so home
//! descendants are refused only where they are dangerous; userData
//! descendants get no such allowance outside the designated
//! subtree. The lexical (symlink-unresolved) path is checked too,
//! so a stored path pointing into userData is refused even when a
//! symlink would resolve it elsewhere, and a symlink resolving
//! into host state is refused by the canonical check. Export
//! refuses with a 400 naming the agent; the summary folds a refused
//! workspace to zero counts, like a missing one, so it leaks not
//! even file counts of host state. On top of that, the archive-path
//! denylist (`is_unsafe_archive_path`) excludes credential-shaped
//! names at any depth, and every exported entry's bytes are
//! scanned for obvious secret patterns (`contains_secret_pattern`:
//! PEM private keys, known token prefixes, JWTs, bearer tokens and
//! credential assignments with long values) with a fail-closed 400
//! naming the entry — never a silent exclusion, which would ship
//! an incomplete package, and never a manifest warning field, which
//! the v1 manifest schema does not define. The scan is a last line
//! of defense, not a guarantee: a secret in an unrecognized shape
//! can still pass, which is why the workspace guard and the
//! denylist come first.
//!
//! Earlier hardening (round-3 review FX-C): a symlinked skill
//! root must canonicalize inside the workspace and the avatar must
//! canonicalize inside `avatars/agents/<validated-id>/` under
//! userData, so neither can pull `settings`/`opencode.json` (or any
//! other host file) into the package; every exported file is then
//! opened `O_NOFOLLOW` (Unix) and size-checked on the open
//! descriptor. That closes only the final-component walk-to-read
//! swap (the file itself replaced by a symlink/FIFO): `O_NOFOLLOW`
//! does not govern intermediate path components, so an intermediate
//! directory swapped for a symlink between the walk and the open
//! would still be followed, and only the descriptor size check
//! stands in the way of shipping the wrong same-sized file. That
//! intermediate-directory swap is a documented residue, not a
//! closed hole — closing it needs a dirfd/`openat2`-style walk this
//! host does not have. Database errors in counts, routines or
//! memories fail the request instead of answering an incomplete
//! 200, as does a file that vanished or
//! changed size since the walk. The manifest is kept importable:
//! `provider` must be in the closed Bun list (anything else is a 400
//! naming the agent — silently remapping it to `opencode` would
//! import the agent onto a different provider than configured),
//! `model` must be non-empty, an out-of-enum `reasoningEffort`
//! exports as `medium`, routine schedules must pass the Bun
//! `isRoutineSchedule`, and `avatarHue` (summary and manifest alike)
//! is restricted to `AVATAR_HUES`, anything else exporting as null.
//!
//! None of the three capabilities (`instance-transfer-v1`,
//! `instance-transfer-chunks-v1`, `instance-transfer-full-copy-v1`) is
//! announced, and none may be until the whole flow exists: announcing
//! any of them lights up the client's entire transfer UI, which would
//! then fail at import. This is the served-but-not-announced pattern
//! of `notification-rules-v1`. The unserved routes keep the dispatch
//! fallback (400 `unsupported_operation`).

use std::collections::{HashMap, HashSet};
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

/// The codec `list(agent, 500)` cap on the summary's `agents`.
/// `load_agents` already limits its query to 500 rows; the cap is
/// restated here so the summary shape holds even if that limit moves.
const SUMMARY_AGENT_LIMIT: usize = 500;

/// `POST /v1/instance-transfer/summary`: the per-agent transfer
/// summary. The body is never read, like the Bun route.
pub async fn summary(ctx: &Ctx, _body: &Value) -> Result<Value, RpcError> {
    let agents = load_agents(ctx).await?;
    let routines = counts_by_agent(ctx, "projection_agent_routines").await?;
    let memories = counts_by_agent(ctx, "projection_agent_memories").await?;
    let mut out = Vec::with_capacity(agents.len().min(SUMMARY_AGENT_LIMIT));
    for agent in agents.iter().take(SUMMARY_AGENT_LIMIT) {
        let bot = &agent.bot;
        let text = |key: &str| bot.get(key).and_then(Value::as_str).unwrap_or("");
        // An empty workspace path counts as empty; the walk never
        // falls back to the process cwd. (`load_agents` truncates the
        // stored path to 512 chars, so a longer real path walks
        // nothing and also counts as empty.)
        let workspace = text("workspacePath");
        // A workspace refused as host state (or missing/unreadable)
        // counts as empty: the summary must not leak even the file
        // counts of userData or home. See the module header (S3).
        let (skill_count, file_count, file_bytes) =
            match validated_workspace(ctx, &agent.id, workspace) {
                WorkspaceCheck::Ok(root) => {
                    let (files, bytes) = workspace_files(&root);
                    (skill_count(&root), files, bytes)
                }
                _ => (0, 0, 0),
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

/// `avatarHue` is `nullable(count)` in the codec, but the manifest
/// schema only accepts `AVATAR_HUES`; summary and export share the
/// restriction so the two never disagree. Anything else — a hue
/// outside the enum, a fractional or non-numeric stored value —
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
        Some(n) if AVATAR_HUES.contains(&n) => json!(n),
        _ => Value::Null,
    }
}

/// `COUNT(*) GROUP BY agent_id` over a projection table. A database
/// error (missing table included) propagates: answering zero counts
/// would be an incomplete 200 the client cannot tell from truth, and
/// `load_agents` already fails the same way when its table is gone.
/// `table` is always a literal here.
async fn counts_by_agent(ctx: &Ctx, table: &str) -> Result<HashMap<String, u64>, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!("SELECT agent_id, COUNT(*) AS n FROM {table} GROUP BY agent_id;"),
    )
    .await?;
    let mut counts = HashMap::new();
    for row in &rows {
        let Some(agent_id) = row.get("agent_id").and_then(Value::as_str) else {
            continue;
        };
        let n = row
            .get("n")
            .and_then(Value::as_u64)
            .or_else(|| {
                row.get("n")
                    .and_then(Value::as_i64)
                    .map(|n| n.max(0) as u64)
            })
            .unwrap_or(0);
        counts.insert(agent_id.to_string(), n);
    }
    Ok(counts)
}

/// `(fileCount, fileBytes)` for a workspace: the Bun `workspaceFiles`
/// walk. A missing workspace (or any hard walk error, which the Bun
/// summary also folds to `[]` via `orElseSucceed`) counts as empty.
fn workspace_files(root: &Path) -> (u64, u64) {
    match walk(root, true) {
        Some(files) => (
            files.len() as u64,
            files
                .iter()
                .fold(0u64, |total, file| total.saturating_add(file.size)),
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
            if (workspace && is_workspace_skipped(&relative)) || is_unsafe_archive_path(&relative) {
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
/// `private…key` file, or an archive extension — plus, beyond the
/// Bun, the credential-shaped names a workspace or skill folder must
/// never carry into a package, matched case-insensitively on every
/// path component at any depth (a `secrets/` folder is refused as
/// a whole, not just the files whose own names look sensitive):
/// the exact names `settings.json`, `auth.json`, `opencode.json`,
/// `opencode.jsonc`, `config.json`, `hosts.yml`/`hosts.yaml` (the
/// `gh` credential store), `.netrc`/`_netrc`, `.npmrc`, `.pypirc`,
/// `.git-credentials`, `.dockercfg` and `.htpasswd`, their backups
/// (`.bak`/`.backup`/`.old`/`.orig`/`.save` — a backup copy holds
/// the same secrets as the file it backs up), any `*.pem`/`*.key`/
/// `*.p12`/`*.pfx`/`*.keystore`/`*.jks`, database files (`*.db`,
/// `*.sqlite`, `*.sqlite3` and their `-wal`/`-shm`/`-journal`
/// sidecars, `openbot.db` included), `id_rsa*`/`id_ed25519*`/
/// `id_ecdsa*`/`id_dsa*`, `service-account*.json`, any name carrying
/// a bounded `secret`/`secrets` or `credential`/`credentials` word
/// (`my-secret.txt`, `credentials.json`; `secretary.md` passes),
/// any `.env*`/`*.env`, and any path through a `.ssh`, `.gnupg`,
/// `.aws`, `.azure`, `.kube`, `.docker` or `.password-store`
/// component — and any backslash in the path, which a Windows
/// importer would read as a separator (zip-slip).
fn is_unsafe_archive_path(relative: &str) -> bool {
    let parts: Vec<&str> = relative.split('/').collect();
    let file = parts.last().copied().unwrap_or("").to_lowercase();
    relative.is_empty()
        || relative.starts_with('/')
        || relative.contains('\\')
        || parts
            .iter()
            .any(|part| part.is_empty() || *part == "." || *part == "..")
        || parts.contains(&".git")
        || parts.contains(&"node_modules")
        || parts.iter().any(|part| {
            [
                ".ssh",
                ".gnupg",
                ".aws",
                ".azure",
                ".kube",
                ".docker",
                ".password-store",
            ]
            .iter()
            .any(|dir| part.eq_ignore_ascii_case(dir))
                || is_sensitive_name(&part.to_lowercase())
        })
        || [".zip", ".tar", ".tgz", ".gz", ".7z", ".rar"]
            .iter()
            .any(|ext| file.ends_with(ext))
}

/// One lowercased path component against the credential-shaped
/// denylist (see `is_unsafe_archive_path`).
fn is_sensitive_name(name: &str) -> bool {
    // A backup of a credential-shaped name is that name for this
    // filter; any other suffix (`.md`, say) is a different file.
    let mut base = name;
    loop {
        match [".bak", ".backup", ".old", ".orig", ".save"]
            .iter()
            .find_map(|suffix| base.strip_suffix(suffix))
        {
            Some(stripped) => base = stripped,
            None => break,
        }
    }
    matches!(
        base,
        "settings.json"
            | "auth.json"
            | "opencode.json"
            | "opencode.jsonc"
            | "config.json"
            | "hosts.yml"
            | "hosts.yaml"
            | ".netrc"
            | "_netrc"
            | ".npmrc"
            | ".pypirc"
            | ".git-credentials"
            | ".dockercfg"
            | ".htpasswd"
            | "openbot.db"
    ) || name.starts_with(".env")
        || base.ends_with(".env")
        || [
            ".pem",
            ".key",
            ".p12",
            ".pfx",
            ".keystore",
            ".jks",
            ".db",
            ".sqlite",
            ".sqlite3",
        ]
        .iter()
        .any(|ext| base.ends_with(ext))
        || base.contains(".db-")
        || base.contains(".sqlite-")
        || ["id_rsa", "id_ed25519", "id_ecdsa", "id_dsa"]
            .iter()
            .any(|prefix| base.starts_with(prefix))
        || (base.starts_with("service-account") && base.ends_with(".json"))
        || contains_bounded_word(base, "secret")
        || contains_bounded_word(base, "credential")
        || is_private_key_name(base)
}

/// `word` (or its plural `words`) as a bounded word in `name`: not
/// glued to another letter on either side, so `my-secret.txt` and
/// `secrets.json` match but `secretary.md` does not.
fn contains_bounded_word(name: &str, word: &str) -> bool {
    let bytes = name.as_bytes();
    let mut from = 0;
    while let Some(at) = name[from..].find(word) {
        let start = from + at;
        let mut end = start + word.len();
        if bytes.get(end) == Some(&b's') {
            end += 1;
        }
        let before_ok = start == 0 || !bytes[start - 1].is_ascii_alphabetic();
        let after_ok = end >= bytes.len() || !bytes[end].is_ascii_alphabetic();
        if before_ok && after_ok {
            return true;
        }
        from = start + 1;
    }
    false
}

/// The Bun `/private.*key/iu` on the lowercased file name.
fn is_private_key_name(file: &str) -> bool {
    match file.find("private") {
        Some(at) => file[at + "private".len()..].contains("key"),
        None => false,
    }
}

/// `O_NOFOLLOW` for the target Unix. No `libc` dependency in this
/// crate, so the values are spelled out: Linux/Android
/// `0400000` (octal), macOS/iOS `0x0100`. Other Unixes get 0 — the
/// canonical-prefix and descriptor-size checks still apply, only
/// the final-component symlink refusal is lost there.
#[cfg(unix)]
const O_NOFOLLOW: i32 = if cfg!(any(target_os = "macos", target_os = "ios")) {
    0x0100
} else if cfg!(any(target_os = "linux", target_os = "android")) {
    0o400_000
} else {
    0
};

/// `O_NONBLOCK`, so opening a FIFO swapped in since the walk cannot
/// block the export; the descriptor check below then refuses it.
/// Linux/Android `04000` (octal), macOS/iOS `0x0004`, else 0.
#[cfg(unix)]
const O_NONBLOCK: i32 = if cfg!(any(target_os = "macos", target_os = "ios")) {
    0x0004
} else if cfg!(any(target_os = "linux", target_os = "android")) {
    0o4_000
} else {
    0
};

/// Open a file for export without following a final-component
/// symlink. Non-Unix fallback (documented): a plain open — the
/// descriptor type/size checks in the callers still run, but a
/// symlink swapped in after the walk would be followed there. The
/// host targets Unix (Android/Linux), where `O_NOFOLLOW` applies.
fn open_no_follow(path: &Path) -> std::io::Result<std::fs::File> {
    let mut options = std::fs::OpenOptions::new();
    options.read(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.custom_flags(O_NOFOLLOW | O_NONBLOCK);
    }
    options.open(path)
}

/// Read an export entry from disk, refusing anything that is not
/// exactly the regular file the walk measured: a vanished file, a
/// final-component symlink/FIFO/device swapped in since the walk
/// (`O_NOFOLLOW`/`O_NONBLOCK` — an intermediate directory swapped
/// for a symlink is the documented residue in the module header),
/// or a size that changed (checked on the open descriptor, and
/// again on the bytes actually read, bounded at `expected + 1`)
/// all fail the export instead of shipping a package whose
/// manifest references bytes that are not there — or are no
/// longer the counted ones.
fn read_entry_file(path: &Path, expected: u64) -> Result<Vec<u8>, RpcError> {
    use std::io::Read;
    let unreadable = || invalid_request("A file in the export could not be read.");
    let file = open_no_follow(path).map_err(|_| unreadable())?;
    let info = file.metadata().map_err(|_| unreadable())?;
    if !info.is_file() || info.len() != expected {
        return Err(unreadable());
    }
    let mut data = Vec::with_capacity(expected.min(1024 * 1024) as usize);
    file.take(expected.saturating_add(1))
        .read_to_end(&mut data)
        .map_err(|_| unreadable())?;
    if data.len() as u64 != expected {
        return Err(unreadable());
    }
    Ok(data)
}

/// Read a small host file (`skills-lock.json`) with the same
/// no-follow discipline and a hard size cap, checked on the open
/// descriptor. `None` on any failure; the caller folds that to its
/// documented default.
fn read_file_capped(path: &Path, cap: u64) -> Option<Vec<u8>> {
    use std::io::Read;
    let file = open_no_follow(path).ok()?;
    let info = file.metadata().ok()?;
    if !info.is_file() || info.len() > cap {
        return None;
    }
    let mut data = Vec::with_capacity(info.len() as usize);
    file.take(cap.saturating_add(1))
        .read_to_end(&mut data)
        .ok()?;
    if data.len() as u64 > cap {
        return None;
    }
    Some(data)
}

/// Outcome of validating a stored `workspacePath` before any walk
/// (S3, module header). `Missing` keeps the historical behavior —
/// a workspace that does not exist walks empty and the export
/// still succeeds; `Refused` is host state and never walks.
enum WorkspaceCheck {
    Ok(PathBuf),
    Missing,
    Refused,
    Unreadable,
}

/// The userData directory that actually holds host state, mirroring
/// `db_path`: a `user_data` pointing at the database file means its
/// parent; a database under `.config/OpenBot/` means that nested
/// directory is the userData root (and its parent is ordinary home
/// territory); otherwise `user_data` itself.
fn user_data_root(ctx: &Ctx) -> PathBuf {
    let base = if ctx.user_data.is_file() {
        match ctx.user_data.parent() {
            Some(parent) => parent.to_path_buf(),
            None => ctx.user_data.clone(),
        }
    } else {
        ctx.user_data.clone()
    };
    let nested = base.join(".config/OpenBot");
    if !base.join("openbot.db").is_file() && nested.join("openbot.db").is_file() {
        nested
    } else {
        base
    }
}

/// The host home directory: `$HOME`, then `%USERPROFILE%`, then the
/// headless fallback the rest of the host uses.
fn host_home() -> PathBuf {
    for var in ["HOME", "USERPROFILE"] {
        if let Ok(value) = std::env::var(var) {
            if !value.is_empty() {
                return PathBuf::from(value);
            }
        }
    }
    PathBuf::from("/var/lib/openbot")
}

/// Lexically normalized absolute form of `path` (`.` dropped, `..`
/// popped where possible, relative paths anchored at the cwd); no
/// filesystem access, so symlinks stay unresolved. This is the
/// stored path as written, checked alongside its canonical form.
fn normalize_absolute(path: &Path) -> PathBuf {
    use std::path::Component;
    let absolute = if path.is_absolute() {
        path.to_path_buf()
    } else {
        std::env::current_dir()
            .unwrap_or_else(|_| PathBuf::from("/"))
            .join(path)
    };
    let mut out = PathBuf::new();
    for component in absolute.components() {
        match component {
            Component::CurDir => {}
            Component::ParentDir => {
                out.pop();
            }
            other => out.push(other.as_os_str()),
        }
    }
    out
}

/// Validate the stored workspace before the summary/export walks.
/// Both the lexical path (as stored, normalized) and the canonical
/// path (symlinks resolved) must pass `workspace_is_host_state`
/// against their matching roots: the lexical check refuses a
/// stored path pointing into userData even if a symlink resolves
/// it elsewhere, the canonical check refuses a symlink resolving
/// into host state from an innocent-looking stored path.
fn validated_workspace(ctx: &Ctx, agent_id: &str, workspace: &str) -> WorkspaceCheck {
    if workspace.is_empty() {
        return WorkspaceCheck::Missing;
    }
    let stored = Path::new(workspace);
    let canonical = match std::fs::canonicalize(stored) {
        Ok(path) => path,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => {
            return WorkspaceCheck::Missing;
        }
        Err(_) => return WorkspaceCheck::Unreadable,
    };
    if !canonical.is_dir() {
        return WorkspaceCheck::Unreadable;
    }
    let user_data = user_data_root(ctx);
    let home = host_home();
    let lexical_refused = workspace_is_host_state(
        &normalize_absolute(stored),
        &normalize_absolute(&user_data),
        Some(&normalize_absolute(&home)),
        agent_id,
    );
    let canonical_user_data =
        std::fs::canonicalize(&user_data).unwrap_or_else(|_| normalize_absolute(&user_data));
    let canonical_home = std::fs::canonicalize(&home).ok();
    let canonical_refused = workspace_is_host_state(
        &canonical,
        &canonical_user_data,
        canonical_home.as_deref(),
        agent_id,
    );
    if lexical_refused || canonical_refused {
        WorkspaceCheck::Refused
    } else {
        WorkspaceCheck::Ok(canonical)
    }
}

/// Is `candidate` host state that must never be walked for export?
/// `candidate`, `user_data` and `home` must already be in the same
/// form (all lexical-normalized or all canonical). Rules, in order:
///
/// * the candidate is, contains, or sits inside userData — refused,
///   except the agent's own designated subtree
///   (`<userData>/workspaces/<id>` or `<userData>/agents/<id>`, the
///   per-agent dirs `storage::agent_dir` knows), which is the one
///   legitimate workspace location inside userData;
/// * the candidate is or contains the home directory — refused
///   (an ancestor of home contains userData and every credential
///   store under it);
/// * inside home: a sensitive first component (`.config`, `.ssh`,
///   `.gnupg`, `.aws`, `.azure`, `.kube`, `.docker`,
///   `.password-store`), the all-agents parents `OpenBot`,
///   `OpenBot/Agents`, `OpenBot/Workspaces`, or another agent's
///   `OpenBot/Agents/<other>` / `OpenBot/Workspaces/<other>` folder
///   — refused. Ordinary home descendants (the default
///   `~/OpenBot/Agents/<own id>`, a project folder) are allowed:
///   refusing all of home would break the default workspace;
/// * a system root (`/etc`, `/root`, `/proc`, `/sys`, `/dev`) or a
///   path inside one — refused.
fn workspace_is_host_state(
    candidate: &Path,
    user_data: &Path,
    home: Option<&Path>,
    agent_id: &str,
) -> bool {
    if candidate == user_data || user_data.starts_with(candidate) {
        return true;
    }
    if candidate.starts_with(user_data) {
        let designated = is_safe_avatar_id(agent_id)
            && ["workspaces", "agents"]
                .iter()
                .any(|tree| candidate.starts_with(user_data.join(tree).join(agent_id)));
        return !designated;
    }
    if let Some(home) = home {
        if candidate == home || home.starts_with(candidate) {
            return true;
        }
        if let Ok(relative) = candidate.strip_prefix(home) {
            let parts: Vec<String> = relative
                .components()
                .map(|part| part.as_os_str().to_string_lossy().to_lowercase())
                .collect();
            if let Some(first) = parts.first() {
                if [
                    ".config",
                    ".ssh",
                    ".gnupg",
                    ".aws",
                    ".azure",
                    ".kube",
                    ".docker",
                    ".password-store",
                ]
                .contains(&first.as_str())
                {
                    return true;
                }
            }
            if parts.first().map(String::as_str) == Some("openbot") {
                match parts.len() {
                    // ~/OpenBot itself holds every agent plus Shared.
                    1 => return true,
                    2 if ["agents", "workspaces"].contains(&parts[1].as_str()) => {
                        return true;
                    }
                    _ if ["agents", "workspaces"].contains(&parts[1].as_str()) => {
                        // Another agent's folder is not this agent's
                        // workspace. (The stored id is compared
                        // case-insensitively: the parts are lowered.)
                        if parts[2] != agent_id.to_lowercase() {
                            return true;
                        }
                    }
                    _ => {}
                }
            }
        }
    }
    ["/etc", "/root", "/proc", "/sys", "/dev"]
        .iter()
        .any(|root| candidate == Path::new(root) || candidate.starts_with(root))
}

/// Obvious secret patterns in exported bytes (S3, module header):
/// returns a short kind label for the refusal message, never any
/// of the matched content. Deliberately specific shapes only — PEM
/// private-key headers, known provider token prefixes with a long
/// token body, AWS access key ids, Google API keys, JWTs, bearer
/// tokens and credential assignments (`api_key = …`, `token: …`)
/// with a long value — so ordinary documents, hashes and lockfiles
/// do not false-positive. This is a last line of defense behind
/// the workspace guard and the name denylist, not a guarantee that
/// no secret can pass.
fn contains_secret_pattern(data: &[u8]) -> Option<&'static str> {
    let lower: Vec<u8> = data.iter().map(u8::to_ascii_lowercase).collect();
    // PEM private key: `-----BEGIN … PRIVATE KEY-----` (also the
    // PGP `PRIVATE KEY BLOCK-----` form).
    if contains_bytes(&lower, b"-----begin") && contains_bytes(&lower, b"private key") {
        return Some("a PEM private key");
    }
    // Known token prefixes; each needs a long token body after it
    // and a non-token byte before it, so words merely containing
    // the prefix (`risk-management` contains `sk-`) do not match.
    for (prefix, min_body) in [
        ("ghp_", 30),
        ("gho_", 30),
        ("ghu_", 30),
        ("ghs_", 30),
        ("ghr_", 30),
        ("github_pat_", 30),
        ("glpat-", 16),
        ("sk-ant-", 24),
        ("sk-", 32),
        ("xoxb-", 16),
        ("xoxp-", 16),
        ("xoxa-", 16),
        ("xoxr-", 16),
        ("xoxs-", 16),
    ] {
        if token_after_prefix(&lower, prefix.as_bytes(), min_body) {
            return Some("a provider access token");
        }
    }
    // Case-sensitive shapes, checked on the original bytes: AWS
    // access key id (`AKIA` + 16) and Google API key (`AIza` + 35).
    if token_after_prefix(data, b"AKIA", 16) || token_after_prefix(data, b"AIza", 35) {
        return Some("a cloud access key");
    }
    if contains_jwt(&lower) {
        return Some("a JSON web token");
    }
    if token_after_prefix(&lower, b"bearer ", 24) {
        return Some("a bearer token");
    }
    if contains_credential_assignment(&lower) {
        return Some("a credential assignment");
    }
    None
}

/// Plain substring search over bytes.
fn contains_bytes(haystack: &[u8], needle: &[u8]) -> bool {
    find_bytes(haystack, needle, 0).is_some()
}

/// First occurrence of `needle` in `haystack` at or after `from`.
/// First-byte scan, so scanning a 100 MiB export entry per pattern
/// stays a simple byte loop instead of a window compare per byte.
fn find_bytes(haystack: &[u8], needle: &[u8], from: usize) -> Option<usize> {
    if needle.is_empty() || from + needle.len() > haystack.len() {
        return None;
    }
    let last_start = haystack.len() - needle.len();
    let mut at = from;
    while at <= last_start {
        let offset = haystack[at..=last_start]
            .iter()
            .position(|byte| *byte == needle[0])?;
        at += offset;
        if haystack[at..at + needle.len()] == *needle {
            return Some(at);
        }
        at += 1;
    }
    None
}

/// Bytes that can appear in an opaque token body.
fn is_token_byte(byte: u8) -> bool {
    byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'_' | b'.' | b'+' | b'/' | b'=')
}

/// `prefix` occurring with a token body of at least `min_body`
/// token bytes right after it, and not glued to a preceding token
/// byte (so the prefix is a token start, not part of a word).
fn token_after_prefix(data: &[u8], prefix: &[u8], min_body: usize) -> bool {
    let mut from = 0;
    while let Some(start) = find_bytes(data, prefix, from) {
        let body_at = start + prefix.len();
        let glued = start > 0 && is_token_byte(data[start - 1]);
        let body_len = data[body_at..]
            .iter()
            .take_while(|byte| is_token_byte(**byte))
            .count();
        // Only the head of the body matters for the placeholder
        // check; do not copy a megabyte-long token run.
        let body: Vec<u8> = data[body_at..body_at + body_len.min(256)]
            .iter()
            .map(u8::to_ascii_lowercase)
            .collect();
        let placeholder = ["example", "placeholder", "your-", "your_", "xxxx"]
            .iter()
            .any(|marker| contains_bytes(&body, marker.as_bytes()));
        if !glued && body_len >= min_body && !placeholder {
            return true;
        }
        from = start + 1;
    }
    false
}

/// A JWT: `eyJ…` header segment, dot, payload segment, dot,
/// signature segment, each a real token run.
fn contains_jwt(lower: &[u8]) -> bool {
    let mut from = 0;
    while let Some(start) = find_bytes(lower, b"eyj", from) {
        let glued = start > 0 && is_token_byte(lower[start - 1]);
        if !glued {
            let mut segments = 0;
            let mut cursor = start;
            while segments < 3 {
                let run = lower[cursor..]
                    .iter()
                    .take_while(|byte| is_token_byte(**byte) && **byte != b'.')
                    .count();
                if run < 10 {
                    break;
                }
                segments += 1;
                cursor += run;
                if segments < 3 {
                    if lower.get(cursor) != Some(&b'.') {
                        break;
                    }
                    cursor += 1;
                }
            }
            if segments == 3 {
                return true;
            }
        }
        from = start + 1;
    }
    false
}

/// A credential keyword assigned a long value: `api_key = "…"`,
/// `token: …`, `"password": "…"`. The value must be at least 16
/// token bytes and not an obvious placeholder, so documentation
/// examples (`token: your-token-here`, `password = "changeme"`)
/// pass while a pasted real credential refuses the export.
fn contains_credential_assignment(lower: &[u8]) -> bool {
    // `(keyword, minimum value length, value must contain a digit)`.
    // The bare `secret`/`token` words get a stricter bar than the
    // specific credential names: source code assigns variables
    // called `token` from function calls all the time, and a value
    // with no digit at 20+ bytes is far more likely an identifier
    // than a pasted token.
    const KEYWORDS: [(&str, usize, bool); 14] = [
        ("api_key", 16, false),
        ("apikey", 16, false),
        ("api-key", 16, false),
        ("access_key", 16, false),
        ("access-key", 16, false),
        ("auth_token", 16, false),
        ("auth-token", 16, false),
        ("client_secret", 16, false),
        ("client-secret", 16, false),
        ("private_key", 16, false),
        ("password", 16, false),
        ("passwd", 16, false),
        ("secret", 20, true),
        ("token", 20, true),
    ];
    for (keyword, min_value, needs_digit) in KEYWORDS {
        let needle = keyword.as_bytes();
        let mut from = 0;
        while let Some(start) = find_bytes(lower, needle, from) {
            // Not glued to a preceding letter: `mypassword` is a
            // different word. (A preceding quote or underscore is
            // the usual JSON/env shape and stays a match.)
            let glued = start > 0 && lower[start - 1].is_ascii_alphabetic();
            from = start + 1;
            if glued {
                continue;
            }
            // Skip to the `=`/`:` separator, allowing quotes and
            // spaces (`"api_key": "…"`, `API_KEY=…`).
            let mut cursor = start + needle.len();
            let separator = loop {
                match lower.get(cursor) {
                    Some(b'=' | b':') => break Some(cursor),
                    Some(b' ' | b'\t' | b'"' | b'\'') if cursor - (start + needle.len()) < 8 => {
                        cursor += 1;
                    }
                    _ => break None,
                }
            };
            let Some(separator) = separator else {
                continue;
            };
            let mut value_at = separator + 1;
            while matches!(lower.get(value_at), Some(b' ' | b'\t' | b'"' | b'\'')) {
                value_at += 1;
            }
            let value: Vec<u8> = lower[value_at..]
                .iter()
                .take(512)
                .take_while(|byte| is_token_byte(**byte))
                .copied()
                .collect();
            if value.len() < min_value || (needs_digit && !value.iter().any(u8::is_ascii_digit)) {
                continue;
            }
            let placeholder = [
                "example",
                "placeholder",
                "your-",
                "your_",
                "changeme",
                "redacted",
                "xxxx",
                "todo",
            ]
            .iter()
            .any(|marker| contains_bytes(&value, marker.as_bytes()));
            if !placeholder {
                return true;
            }
        }
    }
    false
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
///
/// Beyond the Bun: the skill root is canonicalized and must stay
/// inside the canonical workspace. A symlinked skill root pointing
/// outside (at userData, say, where `settings`/`opencode.json`
/// live) is skipped, never walked — `fs::metadata` following the
/// link is exactly the escape this closes. A link to another folder
/// inside the workspace still counts, walked by its canonical path.
fn skill_folders(workspace: &Path) -> Option<Vec<(String, Vec<WalkFile>)>> {
    let canonical_workspace = match std::fs::canonicalize(workspace) {
        Ok(path) => path,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Some(Vec::new()),
        Err(_) => return None,
    };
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
            // follow symlinks) — but only while the canonical root
            // stays inside the workspace (see the fn doc).
            match std::fs::metadata(entry.path()) {
                Ok(info) if info.is_dir() => {}
                Ok(_) => continue,
                Err(err) if err.kind() == std::io::ErrorKind::NotFound => continue,
                Err(_) => return None,
            }
            let canonical_root = match std::fs::canonicalize(entry.path()) {
                Ok(path) if path.starts_with(&canonical_workspace) => path,
                Ok(_) => continue,
                Err(err) if err.kind() == std::io::ErrorKind::NotFound => continue,
                Err(_) => return None,
            };
            let files = walk(&canonical_root, false)?;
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

/// Read ceiling for `skills-lock.json`: a pack index, never a data
/// file. Anything larger is not a lock this host wrote.
const MAX_SKILLS_LOCK_BYTES: u64 = 1024 * 1024;

/// `(pack slug, child folders)` from `.openbot/skills-lock.json`.
/// Any failure — missing, unparsable, wrong version, malformed entry —
/// means no packs, like the Bun `orElseSucceed(() => new Map())`.
/// Only the fields the merge reads are validated (`slug`, `folders`
/// with the `<slug>-` prefix); the full Bun `isLockEntry` shape is not
/// re-checked, which only matters for a lock this host never wrote.
/// The read is capped and no-follow, and the canonical lock must
/// stay under the workspace's own `.openbot`, so a symlinked lock
/// (or `.openbot`) cannot point the parser at a host file.
fn read_pack_folders(workspace: &Path) -> Vec<(String, Vec<String>)> {
    let path = workspace.join(".openbot/skills-lock.json");
    let contained = std::fs::canonicalize(workspace)
        .ok()
        .zip(std::fs::canonicalize(&path).ok())
        .is_some_and(|(root, lock)| lock.starts_with(root.join(".openbot")));
    if !contained {
        return Vec::new();
    }
    let Some(lock) = read_file_capped(&path, MAX_SKILLS_LOCK_BYTES)
        .and_then(|bytes| serde_json::from_slice::<Value>(&bytes).ok())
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

/// The closed provider list the manifest schema accepts
/// (`AGENT_PROVIDERS` in `packages/contracts/src/agent-providers.ts`,
/// guarded by `isAgentProvider`). A stored provider outside it —
/// `openai`, a foreign/custom provider id — cannot be represented,
/// so the export refuses with a 400 naming the agent instead of
/// silently remapping it to `opencode` (module header).
const AGENT_PROVIDERS: [&str; 18] = [
    "codex",
    "claude",
    "grok",
    "opencode",
    "antigravity",
    "cursor",
    "cline",
    "pi",
    "muse",
    "inception",
    "deepseek",
    "openrouter",
    "hermes",
    "acp",
    "kimi",
    "devin",
    "copilot",
    "mistral",
];

/// The `reasoningEffort` enum the manifest schema accepts
/// (`AGENT_REASONING_EFFORTS`, guarded by `isReasoningEffort`);
/// anything else exports as `medium`, the `load_agents` default.
const REASONING_EFFORTS: [&str; 8] = [
    "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra",
];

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
/// memory, everything else read from its path at write time. A file
/// that vanished or changed since the walk fails the export (the
/// Bun `gone` skip would ship a manifest referencing entries that
/// are not in the archive, with no warning channel in the v1 file
/// response to say so).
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
async fn build_export(ctx: &Ctx, body: &Value, limit: u64, path: &Path) -> Result<u64, RpcError> {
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
    let raw_agents = raw_agent_json(ctx, &input.agent_ids).await?;

    // Import keys: a real id that is a valid key keeps it, and those
    // keys are reserved up front so a fallback `agent-<n>` for an
    // invalid id can never collide with a selected agent's real key
    // (or with an earlier fallback).
    let mut used_keys: HashSet<String> = selected
        .iter()
        .map(|agent| agent.id.clone())
        .filter(|id| is_agent_import_key(id))
        .collect();

    let mut entries: Vec<PendingEntry> = Vec::new();
    let mut manifest_agents: Vec<Value> = Vec::with_capacity(selected.len());
    for (index, agent) in selected.iter().enumerate() {
        let key = if is_agent_import_key(&agent.id) {
            agent.id.clone()
        } else {
            let mut n = index + 1;
            loop {
                let candidate = format!("agent-{n}");
                if used_keys.insert(candidate.clone()) {
                    break candidate;
                }
                n += 1;
            }
        };
        let prefix = format!("agents/{key}/");
        let bot = &agent.bot;
        let text = |field: &str| bot.get(field).and_then(Value::as_str).unwrap_or("");

        // Manifest importability, checked before any file work: the
        // provider must be in the closed schema list and the model
        // non-empty (`name(256)`), or the whole agent would be
        // undecodable on import. Both refuse with a 400 naming the
        // agent; an out-of-enum reasoning effort is the one field
        // with a safe default (`medium`).
        let provider = text("provider");
        if !AGENT_PROVIDERS.contains(&provider) {
            return Err(invalid_request(&format!(
                "Agent {} uses provider \"{provider}\", which the transfer \
                 manifest cannot represent. Change the agent's provider or \
                 export without it.",
                agent.id
            )));
        }
        let model = truncate_utf16(text("model"), 256);
        if model.is_empty() {
            return Err(invalid_request(&format!(
                "Agent {} has no model, which the transfer manifest \
                 requires. Set a model or export without it.",
                agent.id
            )));
        }
        let reasoning_effort = match text("reasoningEffort") {
            effort if REASONING_EFFORTS.contains(&effort) => effort,
            _ => "medium",
        };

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
        // never the process cwd, the summary rule. A workspace
        // pointing at host state (userData, home, …) refuses the
        // whole export before any walk (S3, module header); a
        // missing workspace walks empty, as before.
        let workspace = text("workspacePath");
        let root_buf = match validated_workspace(ctx, &agent.id, workspace) {
            WorkspaceCheck::Ok(root) => Some(root),
            WorkspaceCheck::Missing => None,
            WorkspaceCheck::Refused => {
                return Err(invalid_request(&format!(
                    "Agent {} has a workspace that points at host state \
                     (the userData directory, the host home or a system \
                     directory), so it cannot be exported. Move the \
                     workspace to the agent's own folder or export \
                     without it.",
                    agent.id
                )));
            }
            WorkspaceCheck::Unreadable => {
                return Err(invalid_request(
                    "The agent workspace could not be read for the export.",
                ));
            }
        };
        let mut skill_paths: Vec<String> = Vec::new();
        if let Some(root) = root_buf.as_deref() {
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
        if input.include_files {
            if let Some(root) = root_buf.as_deref() {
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
        }

        // Database errors fail the export: routines or memories
        // silently missing would be an incomplete 200.
        let (routines, one_time) = export_routines(ctx, &agent.id).await?;
        let memories = export_memories(ctx, &agent.id).await?;

        let mut manifest_agent = json!({
            "key": key,
            "name": truncate_utf16(text("name"), 80),
            "title": truncate_utf16(text("title"), 120),
            "description": truncate_utf16(text("description"), 2_000),
            "avatarSeed": truncate_utf16(text("avatarSeed"), 128),
            "avatarHue": export_hue(bot.get("avatarHue")),
            "avatar": avatar,
            "provider": provider,
            "model": model,
            "reasoningEffort": reasoning_effort,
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
        if let (Some(map), Some(raw)) = (manifest_agent.as_object_mut(), raw_agents.get(&agent.id))
        {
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
    // manifest and avatar bytes counted too. Checked addition: an
    // overflowing total is over the ceiling, never a wrapped small
    // number that slips past it.
    let counted = entries
        .iter()
        .try_fold(0u64, |total, entry| total.checked_add(entry.size));
    if entries.len() > EXPORT_LIMIT_FILES || counted.is_none_or(|total| total > limit) {
        return Err(export_too_large());
    }

    let file = create_transfer_file(path)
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

/// Create the temporary archive owner-only (`0600` on Unix) and
/// exclusively: the path is a fresh UUID in the temp dir, so an
/// existing file there is never truncated or followed. The archive
/// carries the agent's files; it must not be world-readable while
/// it waits to stream. Non-Unix fallback: plain exclusive create.
fn create_transfer_file(path: &Path) -> std::io::Result<std::fs::File> {
    let mut options = std::fs::OpenOptions::new();
    options.write(true).create_new(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    options.open(path)
}

/// Stream the pending entries into the archive. Every entry must
/// still be exactly what was counted — a vanished, swapped or
/// resized file aborts the export before the 200, instead of
/// shipping a manifest that references missing entries. Every
/// entry's bytes (the manifest included: routines and memories are
/// user text and can carry a pasted credential) are also scanned
/// for obvious secret patterns, fail-closed (S3, module header):
/// the refusal names the entry and the pattern kind, never the
/// matched content, and the partial archive is removed by the
/// caller like any other export failure.
fn write_entries<W: std::io::Write>(
    writer: &mut crate::zip_store::ZipWriter<W>,
    entries: &[PendingEntry],
) -> Result<(), RpcError> {
    for entry in entries {
        let data: Vec<u8> = match &entry.source {
            EntrySource::Bytes(bytes) => {
                if bytes.len() as u64 != entry.size {
                    return Err(RpcError::host_error("cannot write the transfer file"));
                }
                bytes.clone()
            }
            EntrySource::File(path) => read_entry_file(path, entry.size)?,
        };
        if let Some(kind) = contains_secret_pattern(&data) {
            return Err(invalid_request(&format!(
                "Export refused: {} appears to contain {} and would \
                 leak it in the transfer file. Remove or redact it, \
                 then export again.",
                entry.name, kind
            )));
        }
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

/// The manifest `avatarHue`: one of `AVATAR_HUES` or null — the
/// same restriction the summary applies (`valid_hue`).
fn export_hue(value: Option<&Value>) -> Value {
    valid_hue(value)
}

/// The stored agent JSON per selected id, for the optional fields
/// the projection drops. A missing row just means no optional
/// fields; a database error fails the export like the other reads.
async fn raw_agent_json(
    ctx: &Ctx,
    agent_ids: &[String],
) -> Result<HashMap<String, Value>, RpcError> {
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
    .await?;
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
    Ok(raw)
}

/// `(recurring, one-time)` manifest routines for one agent, the Bun
/// `transferRoutine` split on `schedule.kind === "once"`. Read raw
/// from the projections (the wire projection drops one-shots and
/// requires a trigger row; the export needs both kinds). A database
/// error fails the export; a row that cannot form a valid manifest
/// routine (missing text, a schedule `isRoutineSchedule` refuses)
/// is left out instead of invalidating the agent.
async fn export_routines(ctx: &Ctx, agent_id: &str) -> Result<(Vec<Value>, Vec<Value>), RpcError> {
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
    .await?;
    let mut routines = Vec::new();
    let mut one_time = Vec::new();
    for row in &rows {
        let text = |field: &str| row.get(field).and_then(Value::as_str);
        let (Some(key), Some(name), Some(instruction), Some(timezone), Some(schedule)) = (
            text("routine_id").filter(|key| !key.is_empty() && utf16_len_ok(key, 128)),
            text("name").filter(|name| !name.is_empty() && utf16_len_ok(name, 80)),
            text("instruction").filter(|text| !text.is_empty() && utf16_len_ok(text, 100_000)),
            text("timezone").filter(|timezone| utf16_len_ok(timezone, 64)),
            text("schedule_json")
                .and_then(|text| serde_json::from_str::<Value>(text).ok())
                .filter(is_routine_schedule),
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
    Ok((routines, one_time))
}

/// Manifest memories for one agent: the `load_memories` query and
/// order, but a database error fails the export instead of
/// degrading to no memories. The manifest memory text is 1..=500;
/// a stored text outside that would make the whole agent
/// undecodable on import, so it is left out instead.
async fn export_memories(ctx: &Ctx, agent_id: &str) -> Result<Vec<Value>, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT memory_id, text, origin, source_turn_id, created_at, updated_at, site \
             FROM projection_agent_memories WHERE agent_id = {} \
             ORDER BY updated_at DESC, memory_id DESC LIMIT 1024;",
            sql_lit(agent_id)
        ),
    )
    .await?;
    Ok(rows
        .iter()
        .filter_map(|row| row.get("text").and_then(Value::as_str))
        .filter(|text| !text.is_empty() && utf16_len_ok(text, 500))
        .take(MAX_EXPORT_MEMORIES)
        .map(|text| json!({ "text": text }))
        .collect())
}

/// The Bun `isRoutineSchedule` (`ipc-routines.ts`), kind by kind.
/// Extra fields are ignored, like the Bun guard. `anchorAt` uses
/// `Date.parse` there; here an RFC 3339 timestamp (what this host
/// stores) or a bare valid date is accepted, which covers the
/// stored shapes without inventing a JS date parser.
fn is_routine_schedule(value: &Value) -> bool {
    let Some(kind) = value.get("kind").and_then(Value::as_str) else {
        return false;
    };
    let int = |field: &str, min: i64, max: i64| {
        value.get(field).is_some_and(|field| {
            field
                .as_i64()
                .or_else(|| {
                    field
                        .as_f64()
                        .filter(|f| f.fract() == 0.0)
                        .map(|f| f as i64)
                })
                .is_some_and(|n| (min..=max).contains(&n))
        })
    };
    let time = |field: &str| {
        value
            .get(field)
            .and_then(Value::as_str)
            .is_some_and(is_routine_time)
    };
    match kind {
        "hourly" => int("minute", 0, 59),
        "daily" | "weekdays" => time("time"),
        "weekly" => int("weekday", 0, 6) && time("time"),
        "monthly" => int("day", 1, 31) && time("time"),
        "interval" => {
            int("amount", 1, 100_000)
                && matches!(
                    value.get("unit").and_then(Value::as_str),
                    Some("minutes" | "hours" | "days")
                )
                && value
                    .get("anchorAt")
                    .and_then(Value::as_str)
                    .is_some_and(is_parseable_date)
        }
        "advanced" => {
            value
                .get("months")
                .and_then(Value::as_array)
                .is_some_and(|months| {
                    !months.is_empty()
                        && months.iter().all(|month| {
                            month
                                .as_i64()
                                .or_else(|| {
                                    month
                                        .as_f64()
                                        .filter(|f| f.fract() == 0.0)
                                        .map(|f| f as i64)
                                })
                                .is_some_and(|n| (1..=12).contains(&n))
                        })
                })
                && value.get("days").is_some_and(is_routine_day_selection)
                && value.get("time").is_some_and(is_routine_time_selection)
        }
        "custom" => value
            .get("expression")
            .and_then(Value::as_str)
            .is_some_and(|expression| !expression.is_empty() && utf16_len_ok(expression, 255)),
        "once" => {
            value
                .get("date")
                .and_then(Value::as_str)
                .is_some_and(is_routine_date)
                && time("time")
        }
        _ => false,
    }
}

/// The Bun `isRoutineTime`: `HH:MM`, 00:00–23:59, zero-padded.
fn is_routine_time(value: &str) -> bool {
    let bytes = value.as_bytes();
    bytes.len() == 5
        && bytes[2] == b':'
        && bytes
            .iter()
            .enumerate()
            .all(|(at, byte)| at == 2 || byte.is_ascii_digit())
        && value[..2].parse::<u32>().is_ok_and(|hour| hour <= 23)
        && value[3..].parse::<u32>().is_ok_and(|minute| minute <= 59)
}

/// The Bun `isRoutineDate`: a real `YYYY-MM-DD` calendar date
/// (2026-02-30 is not one).
fn is_routine_date(value: &str) -> bool {
    let mut parts = value.split('-');
    let (Some(year), Some(month), Some(day), None) =
        (parts.next(), parts.next(), parts.next(), parts.next())
    else {
        return false;
    };
    if year.len() != 4 || month.len() != 2 || day.len() != 2 {
        return false;
    }
    let (Ok(year), Ok(month), Ok(day)) = (
        year.parse::<i64>(),
        month.parse::<u32>(),
        day.parse::<u32>(),
    ) else {
        return false;
    };
    let leap = year % 4 == 0 && (year % 100 != 0 || year % 400 == 0);
    let days_in_month = match month {
        1 | 3 | 5 | 7 | 8 | 10 | 12 => 31,
        4 | 6 | 9 | 11 => 30,
        2 if leap => 29,
        2 => 28,
        _ => return false,
    };
    (1..=days_in_month).contains(&day)
}

/// `Date.parse` approximation for `anchorAt` (see
/// `is_routine_schedule`): RFC 3339, or a bare valid date.
fn is_parseable_date(value: &str) -> bool {
    chrono::DateTime::parse_from_rfc3339(value).is_ok() || is_routine_date(value)
}

/// The Bun `isRoutineDaySelection`.
fn is_routine_day_selection(value: &Value) -> bool {
    match value.get("kind").and_then(Value::as_str) {
        Some("every-day") => true,
        Some(kind @ ("days-of-week" | "days-of-month")) => {
            let (min, max) = if kind == "days-of-week" {
                (0, 6)
            } else {
                (1, 31)
            };
            value
                .get("days")
                .and_then(Value::as_array)
                .is_some_and(|days| {
                    !days.is_empty()
                        && days.iter().all(|day| {
                            day.as_i64()
                                .or_else(|| {
                                    day.as_f64().filter(|f| f.fract() == 0.0).map(|f| f as i64)
                                })
                                .is_some_and(|n| (min..=max).contains(&n))
                        })
                })
        }
        _ => false,
    }
}

/// The Bun `isRoutineTimeSelection`.
fn is_routine_time_selection(value: &Value) -> bool {
    match value.get("kind").and_then(Value::as_str) {
        Some("at-time") => value
            .get("time")
            .and_then(Value::as_str)
            .is_some_and(is_routine_time),
        Some("every") => {
            value
                .get("amount")
                .and_then(Value::as_i64)
                .or_else(|| {
                    value
                        .get("amount")
                        .and_then(Value::as_f64)
                        .filter(|f| f.fract() == 0.0)
                        .map(|f| f as i64)
                })
                .is_some_and(|n| (1..=100_000).contains(&n))
                && matches!(
                    value.get("unit").and_then(Value::as_str),
                    Some("minutes" | "hours")
                )
        }
        _ => false,
    }
}

/// An agent id that is safe as one path component under
/// `avatars/agents/`: bounded `[A-Za-z0-9._-]`, never `.`/`..` and
/// never dot-led. The raw id is never joined into a path unchecked —
/// an id carrying `../` would walk out of the avatar tree into the
/// rest of userData.
fn is_safe_avatar_id(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 128
        && !value.starts_with('.')
        && value
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'_' | b'.'))
}

/// The agent's avatar file, when the stored `avatarUrl` names one
/// (`openbot-avatar://agent/<id>?v=<uuid-v4>&type=<mime>`, the Bun
/// `parseAgentAvatarUrl`) and the file exists under
/// `<userData>/avatars/agents/<id>/<version>.<ext>` — the same
/// convention and userData handling as the duplicate route. Returns
/// `(extension, path, size)`; anything else is no avatar, never an
/// error and never another userData file.
///
/// Containment: the id must be a safe single component
/// (`is_safe_avatar_id`), the file itself must not be a symlink
/// (`symlink_metadata`), and its canonical path must stay under
/// `<canonical userData>/avatars/agents/<id>/` — a symlinked
/// `avatars`/`agents`/`<id>` directory pointing elsewhere in (or
/// out of) userData resolves outside that prefix and is refused.
/// The canonical path is what gets read, `O_NOFOLLOW`, at write time.
fn resolve_avatar(ctx: &Ctx, agent: &AgentRow) -> Option<(&'static str, PathBuf, u64)> {
    if !is_safe_avatar_id(&agent.id) {
        return None;
    }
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
    let dir = user_data_root(ctx);
    let path = dir
        .join("avatars")
        .join("agents")
        .join(&agent.id)
        .join(format!("{version}.{extension}"));
    // `lstat`, not `stat`: a symlinked avatar file is no avatar,
    // even when its target is a regular file.
    let info = std::fs::symlink_metadata(&path).ok()?;
    if !info.is_file() {
        return None;
    }
    let canonical_dir = std::fs::canonicalize(&dir).ok()?;
    let canonical_path = std::fs::canonicalize(&path).ok()?;
    let avatar_root = canonical_dir.join("avatars").join("agents").join(&agent.id);
    if !canonical_path.starts_with(&avatar_root) {
        return None;
    }
    Some((extension, canonical_path, info.len()))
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
    use openbot_core::acp::Acp;
    use std::sync::Arc;

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{}", new_uuid()));
        std::fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

    fn ctx_for(dir: &Path) -> Ctx {
        // userData is its own subtree of the scratch dir, so a
        // workspace under `dir` is outside host state (S3) and the
        // fixtures model the real layout instead of a workspace
        // nested inside userData.
        Ctx {
            acp: Arc::new(Acp::new("/nonexistent-acp-agent".to_string())),
            workdir: dir.to_path_buf(),
            user_data: dir.join("user-data"),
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
        std::fs::create_dir_all(dir.join("user-data")).expect("create user-data dir");
        let conn =
            rusqlite::Connection::open(dir.join("user-data/openbot.db")).expect("open fixture db");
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
            "avatarHue": 215,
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
        // Credential-shaped names and a backslash (zip-slip on
        // Windows) never enter the package either.
        write(&root.join("settings.json"), "hidden");
        write(&root.join("sub/auth.json"), "hidden");
        write(&root.join("cert.pem"), "hidden");
        write(&root.join("id_rsa"), "hidden");
        write(&root.join("id_rsa.pub"), "hidden");
        write(&root.join("back\\slash.txt"), "hidden");
        // Skills: alpha counts (deduplicated across both folders),
        // delta counts, beta has no SKILL.md, gamma is managed.
        write(&root.join(".agents/skills/alpha/SKILL.md"), "# alpha");
        write(&root.join(".agents/skills/alpha/extra.md"), "extra");
        write(&root.join(".claude/skills/alpha/SKILL.md"), "# alpha copy");
        write(&root.join(".claude/skills/delta/SKILL.md"), "# delta");
        write(&root.join(".agents/skills/beta/README.md"), "no skill");
        write(&root.join(".agents/skills/gamma/SKILL.md"), "# gamma");
        write(
            &root.join(".agents/skills/gamma/.openbot-managed.json"),
            "{}",
        );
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
                "avatarHue": 215,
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
    async fn summary_caps_the_agent_list_at_the_codec_limit() {
        let dir = scratch("instance-transfer-summary-cap");
        // 501 stored agents: the codec list caps at 500, in stored
        // (sort_order) order, so the last agent is the one dropped.
        let mut sql = String::from(
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, \
             thread_id TEXT, model TEXT, updated_at TEXT, agent_json TEXT, \
             sort_order INTEGER); \
             CREATE TABLE projection_agent_routines (routine_id TEXT, agent_id TEXT); \
             CREATE TABLE projection_agent_memories (memory_id TEXT, agent_id TEXT);",
        );
        for n in 0..=SUMMARY_AGENT_LIMIT {
            sql.push_str(&format!(
                "INSERT INTO projection_agents VALUES \
                 ('agent-{n}','t','m','2026-01-05T10:00:00.000Z',\
                 '{{\"id\":\"agent-{n}\",\"name\":\"A{n}\",\"workspacePath\":\"\"}}',{n});"
            ));
        }
        sqlite(&dir, &sql);
        let ctx = ctx_for(&dir);
        let frame = rpc(&ctx, "POST", "/v1/instance-transfer/summary", json!({})).await;
        let agents = result_body(&frame)["agents"]
            .as_array()
            .expect("agents array")
            .clone();
        assert_eq!(agents.len(), SUMMARY_AGENT_LIMIT, "{agents:?}");
        assert_eq!(agents[0]["id"], "agent-0");
        assert_eq!(
            agents[SUMMARY_AGENT_LIMIT - 1]["id"],
            format!("agent-{}", SUMMARY_AGENT_LIMIT - 1)
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn summary_degrades_without_projection_tables_or_workspace() {
        let dir = scratch("instance-transfer-degraded");
        // Empty routines/memories tables count as 0, and a workspace
        // path that does not exist counts as empty. (Missing tables
        // are a database error now, covered separately.)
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
                 CREATE TABLE projection_agent_routines (routine_id TEXT, agent_id TEXT); \
                 CREATE TABLE projection_agent_memories (memory_id TEXT, agent_id TEXT); \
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
            &dir.join(format!("user-data/avatars/agents/agent-1/{version}.png")),
            "PNGDATA",
        );
        // Host state that must never enter the package.
        write(&dir.join("user-data/settings.json"), "{\"secret\":true}");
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
                   ('r-2','{{\"kind\":\"once\",\"date\":\"2026-12-20\",\"time\":\"12:00\"}}'); \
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
        // The temporary archive is owner-only while it exists.
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(&path)
                .expect("archive metadata")
                .permissions()
                .mode();
            assert_eq!(mode & 0o777, 0o600, "transfer file mode");
        }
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
            json!(["agents/agent-1/skills/alpha", "agents/agent-1/skills/delta"])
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
                "schedule": {"kind": "once", "date": "2026-12-20", "time": "12:00"},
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

    /// Seed the agents table plus `extra_ddl` (the routines /
    /// triggers / memories tables, or a deliberate subset of them
    /// for the database-error test).
    fn seed_agents(dir: &Path, agents: &[Value], extra_ddl: &str) {
        let mut sql = format!(
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, \
             thread_id TEXT, model TEXT, updated_at TEXT, agent_json TEXT, \
             sort_order INTEGER); {extra_ddl}"
        );
        for (index, agent) in agents.iter().enumerate() {
            sql.push_str(&format!(
                "INSERT INTO projection_agents VALUES ({},'t',{},\
                 '2026-01-05T10:00:00.000Z',{},{index});",
                sql_lit(agent["id"].as_str().expect("agent id")),
                sql_lit(agent["model"].as_str().unwrap_or("")),
                sql_lit(&agent.to_string()),
            ));
        }
        sqlite(dir, &sql);
    }

    const EXPORT_TABLES: &str = "CREATE TABLE projection_agent_routines \
        (routine_id TEXT, agent_id TEXT, name TEXT, instruction TEXT, \
         active INTEGER, timezone TEXT, limit_policy TEXT, \
         missed_policy TEXT, run_in TEXT); \
        CREATE TABLE projection_routine_triggers (routine_id TEXT, \
         schedule_json TEXT); \
        CREATE TABLE projection_agent_memories (memory_id TEXT, \
         agent_id TEXT, text TEXT, origin TEXT, source_turn_id TEXT, \
         created_at TEXT, updated_at TEXT, site TEXT);";

    fn exportable_agent(id: &str, workspace: &Path) -> Value {
        json!({
            "id": id,
            "name": "Agent",
            "provider": "opencode",
            "model": "some/model",
            "reasoningEffort": "high",
            "workspacePath": workspace.to_string_lossy(),
        })
    }

    fn export_body(agent_ids: Value) -> Value {
        json!({
            "agentIds": agent_ids,
            "includeFiles": true,
            "includeSettings": false,
        })
    }

    #[test]
    fn hue_is_restricted_to_the_enum_and_unsafe_names_are_refused() {
        assert_eq!(valid_hue(Some(&json!(215))), json!(215));
        assert_eq!(valid_hue(Some(&json!(215.0))), json!(215));
        assert_eq!(
            valid_hue(Some(&json!(210))),
            Value::Null,
            "outside AVATAR_HUES"
        );
        assert_eq!(valid_hue(Some(&json!(0))), json!(0));
        assert_eq!(valid_hue(Some(&json!("215"))), Value::Null);
        assert_eq!(valid_hue(None), Value::Null);

        for unsafe_name in [
            "settings.json",
            "sub/Auth.JSON",
            "opencode.json",
            "opencode.jsonc",
            "sub/deep/config.json",
            "Config.JSON",
            // A `.bak` backup holds the same secrets as its file.
            "sub/settings.json.bak",
            "auth.json.bak",
            "opencode.jsonc.bak",
            "config.json.bak",
            "cert.PEM",
            "tls/server.key",
            "id_rsa",
            "id_rsa_backup",
            "id_ed25519",
            "id_ed25519.pub",
            "sub/id_ed25519_backup",
            "credentials",
            "credentials.json",
            "sub/Credentials.txt",
            ".ssh/known_hosts",
            "sub/.SSH/notes.txt",
            "a/.ssh/b.txt",
            "a\\b.txt",
            "sub\\settings.json",
            // S3 denylist: credential stores, databases and
            // secret-shaped names at any depth, case-insensitive,
            // on directory components too.
            "hosts.yml",
            "sub/Hosts.YAML",
            ".netrc",
            "sub/_netrc",
            ".npmrc",
            ".pypirc",
            ".git-credentials",
            "openbot.db",
            "data/app.db",
            "data/app.db-wal",
            "cache.sqlite",
            "cache.sqlite3",
            "my-secret.txt",
            "secrets/notes.txt",
            "sub/client-credentials.json",
            "prod.env",
            "cert.p12",
            "keystore.jks",
            "id_ecdsa",
            "service-account-prod.json",
            ".gnupg/notes.txt",
            "sub/.aws/notes.txt",
            ".kube/config-copy.txt",
        ] {
            assert!(is_unsafe_archive_path(unsafe_name), "{unsafe_name}");
        }
        // `auth.json.md` stays safe on purpose: the `.md` suffix
        // makes it a document about auth, not the auth store and
        // not a backup copy of it (unlike `.bak` above) — the same
        // reason `settings.json.md`/`config.json.md` pass. The
        // content scan (`contains_secret_pattern`) is the layer
        // that catches a secret pasted into such a document.
        for safe_name in [
            "notes.txt",
            "auth.json.md",
            "settings.json.md",
            "sub/config.json.md",
            "ssh/notes.txt",
            "monkey",
            "secretary.md",
            "tokenizer.py",
            "keyboard.txt",
        ] {
            assert!(!is_unsafe_archive_path(safe_name), "{safe_name}");
        }
    }

    #[test]
    fn routine_schedule_validation_matches_the_bun_guard() {
        for valid in [
            json!({"kind": "hourly", "minute": 0}),
            json!({"kind": "daily", "time": "09:00"}),
            json!({"kind": "weekdays", "time": "23:59"}),
            json!({"kind": "weekly", "weekday": 6, "time": "09:00"}),
            json!({"kind": "monthly", "day": 31, "time": "09:00"}),
            json!({"kind": "interval", "amount": 60, "unit": "minutes",
                   "anchorAt": "2030-01-01T00:00:00Z"}),
            json!({"kind": "advanced", "months": [1, 12],
                   "days": {"kind": "days-of-week", "days": [1, 5]},
                   "time": {"kind": "every", "amount": 2, "unit": "hours"}}),
            json!({"kind": "advanced", "months": [6],
                   "days": {"kind": "every-day"},
                   "time": {"kind": "at-time", "time": "08:30"}}),
            json!({"kind": "custom", "expression": "0 9 * * 1"}),
            json!({"kind": "once", "date": "2024-02-29", "time": "12:00"}),
        ] {
            assert!(is_routine_schedule(&valid), "{valid}");
        }
        for invalid in [
            json!({"kind": "hourly", "minute": 60}),
            json!({"kind": "daily", "time": "24:00"}),
            json!({"kind": "daily", "time": "9:00"}),
            json!({"kind": "weekly", "weekday": 7, "time": "09:00"}),
            json!({"kind": "monthly", "day": 0, "time": "09:00"}),
            json!({"kind": "interval", "amount": 0, "unit": "minutes",
                   "anchorAt": "2030-01-01T00:00:00Z"}),
            json!({"kind": "interval", "amount": 60, "unit": "weeks",
                   "anchorAt": "2030-01-01T00:00:00Z"}),
            json!({"kind": "interval", "amount": 60, "unit": "minutes",
                   "anchorAt": "not a date"}),
            json!({"kind": "advanced", "months": [],
                   "days": {"kind": "every-day"},
                   "time": {"kind": "at-time", "time": "08:30"}}),
            json!({"kind": "advanced", "months": [1],
                   "days": {"kind": "days-of-week", "days": [7]},
                   "time": {"kind": "at-time", "time": "08:30"}}),
            json!({"kind": "advanced", "months": [1],
                   "days": {"kind": "every-day"},
                   "time": {"kind": "every", "amount": 2, "unit": "days"}}),
            json!({"kind": "custom", "expression": ""}),
            json!({"kind": "custom", "expression": "x".repeat(256)}),
            json!({"kind": "once", "date": "2026-02-29", "time": "12:00"}),
            // The pre-guard fixture shape: no `date`/`time`, no import.
            json!({"kind": "once", "at": "2026-12-20T12:00:00.000Z"}),
            json!({"kind": "bogus", "time": "09:00"}),
            json!("daily"),
        ] {
            assert!(!is_routine_schedule(&invalid), "{invalid}");
        }
    }

    #[test]
    fn write_entries_refuses_vanished_resized_and_symlinked_files() {
        let dir = scratch("instance-transfer-write-entries");
        let real = dir.join("a.txt");
        write(&real, "abc");
        let entry = |path: PathBuf, size: u64| PendingEntry {
            name: "agents/a/workspace/a.txt".to_string(),
            size,
            executable: Some(false),
            source: EntrySource::File(path),
        };
        let attempt = |entries: &[PendingEntry]| {
            let mut out = Vec::new();
            let mut writer = crate::zip_store::ZipWriter::new(&mut out);
            write_entries(&mut writer, entries)
        };

        assert!(attempt(&[entry(real.clone(), 3)]).is_ok(), "exact file");
        assert!(attempt(&[entry(real.clone(), 2)]).is_err(), "resized");
        assert!(
            attempt(&[entry(dir.join("gone.txt"), 3)]).is_err(),
            "vanished since the walk is an error, not a skip"
        );
        #[cfg(unix)]
        {
            let link = dir.join("link.txt");
            std::os::unix::fs::symlink(&real, &link).expect("symlink");
            assert!(
                attempt(&[entry(link, 3)]).is_err(),
                "O_NOFOLLOW refuses the swapped-in symlink"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn symlinked_skill_root_outside_the_workspace_is_never_exported() {
        let dir = scratch("instance-transfer-skill-symlink");
        let workspace = dir.join("workspace-1");
        write(&workspace.join(".agents/skills/alpha/SKILL.md"), "# alpha");
        // A skill root symlinked at host state outside the workspace:
        // following it would export the settings/opencode config.
        let outside = dir.join("user-data");
        write(&outside.join("SKILL.md"), "# evil");
        write(&outside.join("opencode.json"), "{\"secret\":true}");
        write(&outside.join("settings.json"), "{\"secret\":true}");
        std::fs::create_dir_all(workspace.join(".agents/skills")).expect("skills dir");
        std::os::unix::fs::symlink(&outside, workspace.join(".agents/skills/evil"))
            .expect("symlink skill root");
        seed_agents(
            &dir,
            &[exportable_agent("agent-1", &workspace)],
            EXPORT_TABLES,
        );
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "POST", "/v1/instance-transfer/summary", json!({})).await;
        let agents = result_body(&frame)["agents"].as_array().expect("agents");
        assert_eq!(
            agents[0]["skillCount"], 1,
            "evil does not count: {agents:?}"
        );

        let entries = build(
            &ctx,
            &dir,
            export_body(json!(["agent-1"])),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect("export builds");
        let names: Vec<&str> = entries.iter().map(|(name, _)| name.as_str()).collect();
        assert!(
            names.contains(&"agents/agent-1/skills/alpha/SKILL.md"),
            "{names:?}"
        );
        for (name, data) in &entries {
            assert!(!name.contains("evil"), "{name} leaks the symlinked skill");
            assert!(
                !String::from_utf8_lossy(data).contains("secret"),
                "{name} leaks host state"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn symlinked_avatar_and_traversal_id_yield_no_avatar() {
        let dir = scratch("instance-transfer-avatar-symlink");
        let workspace = dir.join("workspace-1");
        export_fixture(&dir, &workspace);
        // Replace the avatar file with a symlink at the settings.
        let version = "123e4567-e89b-42d3-a456-426614174000";
        let avatar = dir.join(format!("user-data/avatars/agents/agent-1/{version}.png"));
        std::fs::remove_file(&avatar).expect("remove avatar");
        std::os::unix::fs::symlink(dir.join("user-data/settings.json"), &avatar)
            .expect("symlink avatar");
        let ctx = ctx_for(&dir);

        let entries = build(
            &ctx,
            &dir,
            export_body(json!(["agent-1"])),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect("export builds");
        assert!(
            entries.iter().all(|(name, _)| !name.contains("avatar")),
            "no avatar entry: {entries:?}"
        );
        assert_eq!(manifest_of(&entries)["agents"][0]["avatar"], Value::Null);
        for (name, data) in &entries {
            assert!(
                !String::from_utf8_lossy(data).contains("secret"),
                "{name} leaks the settings through the avatar symlink"
            );
        }

        // A traversal id is never joined into the avatar path, even
        // when the file it would reach exists.
        write(
            &dir.join(format!("user-data/avatars/agent-1/{version}.png")),
            "PNGDATA",
        );
        let traversal = AgentRow {
            id: "../agent-1".to_string(),
            thread_id: None,
            bot: json!({
                "avatarUrl": format!(
                    "openbot-avatar://agent/../agent-1?v={version}&type=image/png"
                ),
            }),
        };
        assert!(resolve_avatar(&ctx, &traversal).is_none());
        assert!(!is_safe_avatar_id("../agent-1"));
        assert!(!is_safe_avatar_id("a/b"));
        assert!(!is_safe_avatar_id(".."));
        assert!(is_safe_avatar_id("agent-1"));

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn provider_model_and_reasoning_are_validated_for_the_manifest() {
        // Provider outside the closed list: 400 naming the agent,
        // never a silent remap to opencode.
        let dir = scratch("instance-transfer-provider");
        let mut agent = exportable_agent("agent-1", Path::new(""));
        agent["provider"] = json!("openai");
        agent["model"] = json!("gpt-x");
        seed_agents(&dir, &[agent], EXPORT_TABLES);
        let ctx = ctx_for(&dir);
        let err = build(
            &ctx,
            &dir,
            export_body(json!(["agent-1"])),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect_err("openai is not a manifest provider");
        assert_eq!(err.status, 400);
        assert!(err.message.contains("agent-1"), "{}", err.message);
        assert!(err.message.contains("openai"), "{}", err.message);
        let _ = std::fs::remove_dir_all(&dir);

        // Empty model: the manifest `name(256)` refuses it too.
        let dir = scratch("instance-transfer-model");
        let mut agent = exportable_agent("agent-1", Path::new(""));
        agent["model"] = json!("");
        seed_agents(&dir, &[agent], EXPORT_TABLES);
        let ctx = ctx_for(&dir);
        let err = build(
            &ctx,
            &dir,
            export_body(json!(["agent-1"])),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect_err("empty model refused");
        assert_eq!(err.status, 400);
        assert!(err.message.contains("agent-1"), "{}", err.message);
        let _ = std::fs::remove_dir_all(&dir);

        // Out-of-enum reasoning effort exports as medium.
        let dir = scratch("instance-transfer-reasoning");
        let mut agent = exportable_agent("agent-1", Path::new(""));
        agent["reasoningEffort"] = json!("turbo");
        seed_agents(&dir, &[agent], EXPORT_TABLES);
        let ctx = ctx_for(&dir);
        let entries = build(
            &ctx,
            &dir,
            export_body(json!(["agent-1"])),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect("export builds");
        let manifest = manifest_of(&entries);
        assert_eq!(manifest["agents"][0]["provider"], "opencode");
        assert_eq!(manifest["agents"][0]["reasoningEffort"], "medium");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn fallback_import_key_never_collides_with_a_real_key() {
        let dir = scratch("instance-transfer-key-collision");
        // The invalid id comes first: its naive fallback `agent-1`
        // is the second agent's real key.
        seed_agents(
            &dir,
            &[
                exportable_agent("Bad Agent!", Path::new("")),
                exportable_agent("agent-1", Path::new("")),
            ],
            EXPORT_TABLES,
        );
        let ctx = ctx_for(&dir);
        let entries = build(
            &ctx,
            &dir,
            export_body(json!(["Bad Agent!", "agent-1"])),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect("export builds");
        let manifest = manifest_of(&entries);
        let keys: Vec<&str> = manifest["agents"]
            .as_array()
            .expect("agents")
            .iter()
            .map(|agent| agent["key"].as_str().expect("key"))
            .collect();
        assert_eq!(keys, ["agent-2", "agent-1"]);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn database_errors_fail_summary_and_export_instead_of_degrading() {
        // Summary counts: no routines/memories tables is an error,
        // not zero counts.
        let dir = scratch("instance-transfer-db-summary");
        seed_agents(&dir, &[exportable_agent("agent-1", Path::new(""))], "");
        let ctx = ctx_for(&dir);
        let frame = rpc(&ctx, "POST", "/v1/instance-transfer/summary", json!({})).await;
        assert_eq!(frame["error"]["status"], 500, "{frame}");
        let _ = std::fs::remove_dir_all(&dir);

        // Export routines: memories present, routines/triggers gone.
        let dir = scratch("instance-transfer-db-routines");
        seed_agents(
            &dir,
            &[exportable_agent("agent-1", Path::new(""))],
            "CREATE TABLE projection_agent_memories (memory_id TEXT, \
             agent_id TEXT, text TEXT, origin TEXT, source_turn_id TEXT, \
             created_at TEXT, updated_at TEXT, site TEXT);",
        );
        let ctx = ctx_for(&dir);
        let err = build(
            &ctx,
            &dir,
            export_body(json!(["agent-1"])),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect_err("missing routines table fails the export");
        assert_eq!(err.status, 500);
        let _ = std::fs::remove_dir_all(&dir);

        // Export memories: routines present, memories gone.
        let dir = scratch("instance-transfer-db-memories");
        seed_agents(
            &dir,
            &[exportable_agent("agent-1", Path::new(""))],
            "CREATE TABLE projection_agent_routines (routine_id TEXT, \
             agent_id TEXT, name TEXT, instruction TEXT, active INTEGER, \
             timezone TEXT, limit_policy TEXT, missed_policy TEXT, \
             run_in TEXT); \
             CREATE TABLE projection_routine_triggers (routine_id TEXT, \
             schedule_json TEXT);",
        );
        let ctx = ctx_for(&dir);
        let err = build(
            &ctx,
            &dir,
            export_body(json!(["agent-1"])),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect_err("missing memories table fails the export");
        assert_eq!(err.status, 500);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn invalid_schedule_routines_are_left_out_of_the_manifest() {
        let dir = scratch("instance-transfer-schedule");
        seed_agents(
            &dir,
            &[exportable_agent("agent-1", Path::new(""))],
            EXPORT_TABLES,
        );
        sqlite(
            &dir,
            "INSERT INTO projection_agent_routines VALUES \
               ('r-bad','agent-1','Bad','Do it',1,'UTC',NULL,NULL,NULL), \
               ('r-good','agent-1','Good','Do it',1,'UTC',NULL,NULL,NULL), \
               ('r-once','agent-1','Once','Do it',1,'UTC',NULL,NULL,NULL); \
             INSERT INTO projection_routine_triggers VALUES \
               ('r-bad','{\"kind\":\"daily\",\"time\":\"25:00\"}'), \
               ('r-good','{\"kind\":\"hourly\",\"minute\":30}'), \
               ('r-once','{\"kind\":\"once\",\"at\":\"2026-12-20T12:00:00.000Z\"}');",
        );
        let ctx = ctx_for(&dir);
        let entries = build(
            &ctx,
            &dir,
            export_body(json!(["agent-1"])),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect("export builds");
        let manifest = manifest_of(&entries);
        let routines = manifest["agents"][0]["routines"]
            .as_array()
            .expect("routines");
        assert_eq!(routines.len(), 1, "{routines:?}");
        assert_eq!(routines[0]["key"], "r-good");
        assert!(
            manifest["agents"][0].get("oneTimeRoutines").is_none(),
            "the invalid once routine is dropped: {manifest}"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn symlinked_or_oversized_skills_lock_means_no_packs() {
        let lock = json!({
            "version": 1,
            "skills": {"pack": {"slug": "pack", "folders": ["pack-child"]}},
        })
        .to_string();
        let skills = |workspace: &Path| {
            write(&workspace.join(".agents/skills/pack/SKILL.md"), "# pack");
            write(
                &workspace.join(".agents/skills/pack-child/SKILL.md"),
                "# child",
            );
            write(&workspace.join(".agents/skills/solo/SKILL.md"), "# solo");
        };

        // Symlinked lock pointing outside the workspace: no merge,
        // pack + pack-child + solo all count on their own.
        let dir = scratch("instance-transfer-lock-symlink");
        let workspace = dir.join("workspace-1");
        skills(&workspace);
        write(&dir.join("outside-lock.json"), &lock);
        std::fs::create_dir_all(workspace.join(".openbot")).expect(".openbot dir");
        std::os::unix::fs::symlink(
            dir.join("outside-lock.json"),
            workspace.join(".openbot/skills-lock.json"),
        )
        .expect("symlink lock");
        store_fixture(&dir, &workspace);
        let ctx = ctx_for(&dir);
        let frame = rpc(&ctx, "POST", "/v1/instance-transfer/summary", json!({})).await;
        let agents = result_body(&frame)["agents"].as_array().expect("agents");
        assert_eq!(agents[0]["skillCount"], 3, "{agents:?}");
        let _ = std::fs::remove_dir_all(&dir);

        // Oversized lock: over the read cap, no merge either.
        let dir = scratch("instance-transfer-lock-oversized");
        let workspace = dir.join("workspace-1");
        skills(&workspace);
        let padded = format!(
            "{{\"version\":1,\"skills\":{{\"pack\":{{\"slug\":\"pack\",\
             \"folders\":[\"pack-child\"]}}}},\"pad\":\"{}\"}}",
            "x".repeat(1_100_000)
        );
        write(&workspace.join(".openbot/skills-lock.json"), &padded);
        store_fixture(&dir, &workspace);
        let ctx = ctx_for(&dir);
        let frame = rpc(&ctx, "POST", "/v1/instance-transfer/summary", json!({})).await;
        let agents = result_body(&frame)["agents"].as_array().expect("agents");
        assert_eq!(agents[0]["skillCount"], 3, "{agents:?}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn workspace_host_state_rules_cover_userdata_home_and_system_roots() {
        let user_data = Path::new("/home/host/.config/OpenBot");
        let home = Path::new("/home/host");
        let refused = |candidate: &str| {
            workspace_is_host_state(Path::new(candidate), user_data, Some(home), "agent-1")
        };
        // userData itself, an ancestor of it, and anything inside
        // it outside the agent's designated subtree.
        for candidate in [
            "/home/host/.config/OpenBot",
            "/home/host/.config",
            "/home/host",
            "/home",
            "/",
            "/home/host/.config/OpenBot/settings",
            "/home/host/.config/OpenBot/workspaces",
            "/home/host/.config/OpenBot/workspaces/agent-2",
            "/home/host/.config/OpenBot/agents/agent-2/files",
            // Sensitive home subtrees and the all-agents parents.
            "/home/host/.ssh",
            "/home/host/.gnupg",
            "/home/host/.aws",
            "/home/host/OpenBot",
            "/home/host/OpenBot/Agents",
            "/home/host/OpenBot/Agents/agent-2",
            "/home/host/OpenBot/Workspaces/agent-2/project",
            // System roots.
            "/etc",
            "/etc/openbot",
            "/root",
            "/proc",
        ] {
            assert!(refused(candidate), "{candidate} must be refused");
        }
        // The designated own-agent subtrees, the default workspace
        // under home, and ordinary folders inside or outside home.
        for candidate in [
            "/home/host/.config/OpenBot/workspaces/agent-1",
            "/home/host/.config/OpenBot/agents/agent-1/project",
            "/home/host/OpenBot/Agents/agent-1",
            "/home/host/OpenBot/Agents/agent-1/project",
            "/home/host/projects/thing",
            "/srv/workspaces/agent-1",
            "/tmp/scratch/workspace-1",
        ] {
            assert!(!refused(candidate), "{candidate} must be allowed");
        }
    }

    #[tokio::test]
    async fn export_refuses_workspace_pointing_at_userdata() {
        // The stored workspacePath is the userData directory
        // itself: the export refuses before any walk, and the
        // summary counts nothing instead of leaking host-state
        // file counts.
        let dir = scratch("instance-transfer-workspace-userdata");
        let user_data = dir.join("user-data");
        write(&user_data.join("settings/mcp.json"), "{\"secret\":true}");
        write(&user_data.join("notes.txt"), "host state");
        seed_agents(
            &dir,
            &[exportable_agent("agent-1", &user_data)],
            EXPORT_TABLES,
        );
        let ctx = ctx_for(&dir);

        let frame = rpc(&ctx, "POST", "/v1/instance-transfer/summary", json!({})).await;
        let agents = result_body(&frame)["agents"].as_array().expect("agents");
        assert_eq!(agents[0]["fileCount"], 0, "{agents:?}");
        assert_eq!(agents[0]["fileBytes"], 0, "{agents:?}");
        assert_eq!(agents[0]["skillCount"], 0, "{agents:?}");

        let err = build(
            &ctx,
            &dir,
            export_body(json!(["agent-1"])),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect_err("userData workspace refused");
        assert_eq!(err.status, 400);
        assert!(err.message.contains("agent-1"), "{}", err.message);
        assert!(err.message.contains("host state"), "{}", err.message);
        let _ = std::fs::remove_dir_all(&dir);

        // Inside userData but not the agent's designated subtree
        // (here: the settings folder) is refused the same way,
        // while the designated subtree exports normally.
        let dir = scratch("instance-transfer-workspace-settings");
        let settings = dir.join("user-data/settings");
        write(&settings.join("mcp.json"), "{\"secret\":true}");
        seed_agents(
            &dir,
            &[exportable_agent("agent-1", &settings)],
            EXPORT_TABLES,
        );
        let ctx = ctx_for(&dir);
        let err = build(
            &ctx,
            &dir,
            export_body(json!(["agent-1"])),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect_err("settings workspace refused");
        assert_eq!(err.status, 400);
        let _ = std::fs::remove_dir_all(&dir);

        let dir = scratch("instance-transfer-workspace-designated");
        let workspace = dir.join("user-data/workspaces/agent-1");
        write(&workspace.join("notes.txt"), "mine");
        seed_agents(
            &dir,
            &[exportable_agent("agent-1", &workspace)],
            EXPORT_TABLES,
        );
        let ctx = ctx_for(&dir);
        let entries = build(
            &ctx,
            &dir,
            export_body(json!(["agent-1"])),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect("designated workspace exports");
        let names: Vec<&str> = entries.iter().map(|(name, _)| name.as_str()).collect();
        assert!(
            names.contains(&"agents/agent-1/workspace/notes.txt"),
            "{names:?}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn symlinked_workspace_into_userdata_is_refused() {
        // An innocent-looking stored path that resolves into
        // userData: the canonical check refuses it.
        let dir = scratch("instance-transfer-workspace-symlink");
        write(&dir.join("user-data/notes.txt"), "host state");
        let link = dir.join("workspace-link");
        std::os::unix::fs::symlink(dir.join("user-data"), &link).expect("symlink workspace");
        seed_agents(&dir, &[exportable_agent("agent-1", &link)], EXPORT_TABLES);
        let ctx = ctx_for(&dir);
        let err = build(
            &ctx,
            &dir,
            export_body(json!(["agent-1"])),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect_err("symlinked userData workspace refused");
        assert_eq!(err.status, 400);
        assert!(err.message.contains("host state"), "{}", err.message);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn denylisted_files_never_enter_the_export() {
        let dir = scratch("instance-transfer-denylist");
        let workspace = dir.join("workspace-1");
        write(&workspace.join("notes.txt"), "keep me");
        for banned in [
            "hosts.yml",
            ".netrc",
            "openbot.db",
            "data.sqlite",
            "sub/Hosts.YML",
            "sub/my-secret.txt",
            "secrets/notes.txt",
            ".env.local",
        ] {
            write(&workspace.join(banned), "hidden");
        }
        seed_agents(
            &dir,
            &[exportable_agent("agent-1", &workspace)],
            EXPORT_TABLES,
        );
        let ctx = ctx_for(&dir);
        let entries = build(
            &ctx,
            &dir,
            export_body(json!(["agent-1"])),
            EXPORT_LIMIT_BYTES,
        )
        .await
        .expect("export builds");
        let names: Vec<&str> = entries.iter().map(|(name, _)| name.as_str()).collect();
        assert!(
            names.contains(&"agents/agent-1/workspace/notes.txt"),
            "{names:?}"
        );
        for (name, data) in &entries {
            assert!(
                !String::from_utf8_lossy(data).contains("hidden"),
                "{name} leaks a denylisted file"
            );
        }
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn secret_scan_catches_obvious_patterns_and_passes_benign_text() {
        for secret in [
            "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n",
            "-----BEGIN RSA PRIVATE KEY-----\nabc\n",
            "token is ghp_0123456789abcdefghijklmnopqrstuvwx ok",
            "github_pat_0123456789abcdefghijklmnopqrstuvwx",
            "sk-ant-api03-0123456789abcdefghijklmnopqrstuv",
            "AKIA0123456789ABCDEF",
            "AIza0123456789abcdefghijklmnopqrstuvwxy",
            "Authorization: Bearer 0123456789abcdefghijklmnopqrstuv",
            "api_key = \"0123456789abcdefghij\"",
            "\"password\": \"correct-horse-battery\"",
            "token = abcdef0123456789abcdef01",
            "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature0123456789",
        ] {
            assert!(
                contains_secret_pattern(secret.as_bytes()).is_some(),
                "{secret:?} must be caught"
            );
        }
        for benign in [
            "Likes coffee. Lives in Feira.",
            // A sha256 hex digest and a git sha are not tokens.
            "sha256 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
            "commit 0123456789abcdef0123456789abcdef01234567",
            // Placeholders and short values pass.
            "api_key = \"your-api-key-here-please\"",
            "token: example-token-value-0123456789",
            "password = \"changeme\"",
            "token = fetch_access_token_from_store()",
            "the risk-management secretary wrote tokenizer notes",
        ] {
            assert!(
                contains_secret_pattern(benign.as_bytes()).is_none(),
                "{benign:?} must pass"
            );
        }
    }

    #[tokio::test]
    async fn export_fails_closed_on_secret_content() {
        // A PEM private key pasted into an innocently named file:
        // the name denylist cannot see it, the content scan
        // refuses the whole export and names the entry, never the
        // key material.
        let dir = scratch("instance-transfer-secret-content");
        let workspace = dir.join("workspace-1");
        write(&workspace.join("notes.txt"), "keep me");
        write(
            &workspace.join("backup-notes.md"),
            "-----BEGIN OPENSSH PRIVATE KEY-----\nZmFrZS1rZXktbWF0ZXJpYWw=\n\
             -----END OPENSSH PRIVATE KEY-----\n",
        );
        seed_agents(
            &dir,
            &[exportable_agent("agent-1", &workspace)],
            EXPORT_TABLES,
        );
        let ctx = ctx_for(&dir);
        let path = dir.join("secret.zip");
        let err = build_export(
            &ctx,
            &export_body(json!(["agent-1"])),
            EXPORT_LIMIT_BYTES,
            &path,
        )
        .await
        .expect_err("secret content refused");
        assert_eq!(err.status, 400);
        assert!(err.message.contains("backup-notes.md"), "{}", err.message);
        assert!(
            !err.message.contains("ZmFrZS1rZXktbWF0ZXJpYWw="),
            "the refusal must not echo the secret: {}",
            err.message
        );
        assert!(!path.exists(), "no partial archive left behind");
        let _ = std::fs::remove_dir_all(&dir);
    }
}
