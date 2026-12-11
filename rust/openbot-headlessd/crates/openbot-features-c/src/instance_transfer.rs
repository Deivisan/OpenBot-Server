//! Instance transfer (`instance-transfer-v1`): only the summary is real.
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
//! Everything else in the family stays unserved on purpose:
//!
//! * Export (`export`, the `instance-transfer-chunks-v1` export routes
//!   and `instance-transfer-full-copy-v1` export-begin) is a delimited
//!   future project: it needs the archive writer, the redaction pass
//!   and the chunk/full-copy staging this host does not have.
//! * Import/apply (`stage`, `apply`, `discard`, the chunk upload
//!   routes and full-copy `apply`) depends on an owner decision: it
//!   creates agents, routines, memories and files from an uploaded
//!   archive, which is a trust decision, not just missing code.
//!
//! None of the three capabilities (`instance-transfer-v1`,
//! `instance-transfer-chunks-v1`, `instance-transfer-full-copy-v1`) is
//! announced, and none may be until the whole flow exists: announcing
//! any of them lights up the client's entire transfer UI, which would
//! then fail at export/import. This is the served-but-not-announced
//! pattern of `notification-rules-v1`. The unserved routes keep the
//! dispatch fallback (400 `unsupported_operation`).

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
            files.iter().map(|(_, size)| *size).sum(),
        ),
        None => (0, 0),
    }
}

/// The Bun `walk`: depth-first, symlinks never followed (a symlink is
/// neither dir nor file to `Dirent`/`file_type`), unsafe archive paths
/// skipped, and — for the workspace walk — the skipped prefixes
/// pruned. Missing directories are skipped; any other I/O error fails
/// the whole walk (`None`), like the Bun `Effect` failure the summary
/// folds to empty. Returns `(relative path, size)` per regular file.
fn walk(root: &Path, workspace: bool) -> Option<Vec<(String, u64)>> {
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
                    Ok(info) => files.push((relative, info.len())),
                    Err(err) if err.kind() == std::io::ErrorKind::NotFound => continue,
                    Err(_) => return None,
                }
            }
        }
    }
    Some(files)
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

/// The Bun `skillFolders` count: slugs under the managed folders that
/// are directories holding a top-level `SKILL.md` and no ownership
/// marker, deduplicated by slug in scan order (an invalid first copy
/// does not block a valid second one), with skill packs from the lock
/// merged into their parent slug. Any hard error folds to 0, like the
/// Bun summary's `orElseSucceed(() => [])`.
fn skill_count(workspace: &Path) -> u64 {
    skill_slugs(workspace).map(|skills| skills.len() as u64).unwrap_or(0)
}

fn skill_slugs(workspace: &Path) -> Option<HashSet<String>> {
    let mut skills: HashSet<String> = HashSet::new();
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
            if skills.contains(&slug) || is_unsafe_archive_path(&slug) {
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
            let managed = files.iter().any(|(name, _)| name == OWNERSHIP_MARKER);
            let has_skill_md = files.iter().any(|(name, _)| name == "SKILL.md");
            if managed || !has_skill_md {
                continue;
            }
            skills.insert(slug);
        }
    }
    // Pack merge: children fold into the pack slug, so they stop
    // counting on their own (`readPackFolders` over the skills lock).
    for (slug, children) in read_pack_folders(workspace) {
        if skills.contains(&slug) {
            for child in &children {
                skills.remove(child);
            }
        }
    }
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

        // Only summary is served; the rest of the family keeps the
        // honest dispatch fallback.
        for path in [
            "/v1/instance-transfer/export",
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
}
