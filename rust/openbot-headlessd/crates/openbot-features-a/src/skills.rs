//! Skills admin, skill library, skill learning and GitHub skills.
//!
//! Wire contracts (`packages/contracts/src/team-protocol/` in the fork):
//! `skills-admin-v1.ts` (list/install/uninstall/set-enabled),
//! `skill-library-v1.ts` (library list/delete), `skill-learning-v1.ts`
//! (settings/update/save), `github-skills-v1.ts` (github read).
//!
//! Sources, checked against the fork (`Deivisan/openbot`,
//! `headless-server-mode-0850`):
//! * Installed skills come from the agent workspace, exactly like the Bun
//!   `SkillMarketplaceService`: the lock file
//!   `<workspace>/.openbot/skills-lock.json` (`{version: 1, skills:
//!   {skillId: {slug, name, version, enabled, description, files}}}`)
//!   plus the skill folders the agent provider reads — for opencode
//!   `.opencode/skills`, `.agents/skills`, `.claude/skills` (in that
//!   order). A folder skill is `workspace:<slug>`; a locked skill keeps
//!   its lock `skillId`. Home skills live in `~/.agents/skills/<slug>`
//!   and are `home:<slug>`; the admin list does not include them (the Bun
//!   `listInstalled` does not either — they are a chat-tags source).
//! * `installedVersion`/`availableVersion` are the lock version: there is
//!   no marketplace on this host, so no newer version is ever known and
//!   `update-available` never appears. `state` is `installed` when the
//!   skill's `SKILL.md` is present and readable, `needs-repair` when it
//!   is not (or its frontmatter is unusable). `modified` is not detected
//!   — the host does not verify bundle hashes.
//! * The skill library is the union of the known skills (every agent
//!   workspace + the home dir); `delete` records the id in the
//!   `skill-library-removed` settings section so the scan stops
//!   reporting it.
//! * Skill learning is pure host state in the `settings.rs` sections
//!   (`skill-learning`, `skill-suggestions`). MCP access lives in
//!   `src/mcp_access.rs`.
//! * GitHub skills fetch the link over HTTPS (GitHub API + raw content).
//!   A malformed link is a 400; a missing repo/path is a 404; any other
//!   fetch failure is a 409 (the Bun route converts errors to 409).
//!
//! What is NOT implemented (honest 400, never announced as working):
//! toggling a skill with `set-enabled` (the lock flag has no consumer —
//! the provider reads the skill folders directly, so a stored
//! `enabled: false` would not stop the skill from loading; the route
//! answers 400 until something actually honours the flag, while
//! `skills-admin-v1` stays announced for list/install/uninstall),
//! installing a marketplace skill (no marketplace catalog on this host)
//! and installing a `local-skill-*` id with no local library on the
//! device. `install` works for skills the host can resolve: a folder
//! skill already in the agent workspace (`workspace:<slug>`, adopted into
//! the lock) and a home skill (`home:<slug>`, copied into the agent
//! workspace). `uninstall` removes the skill folders (every provider
//! folder plus the disabled stash, symlink-safe and contained) and
//! then the lock entry; a modified skill needs `removeModified`, and
//! a partial failure keeps the lock entry so the uninstall can be
//! retried instead of reporting a removal that did not happen.
//!
//! All six capabilities are announced: every route of each file works
//! (install answers 400 only for a skill id the host cannot resolve,
//! which is the honest "not available here", not a broken route).
//!
//! Module of the `openbot-features-a` crate; it reuses the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`, `agent_exists`,
//! `truncate_utf16`, `utf16_len_ok`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};
use std::collections::BTreeSet;
use std::path::{Path, PathBuf};

/// Skill folders the opencode provider reads, in the fork's order
/// (`agent-providers.ts`).
const SKILL_FOLDERS: [&str; 3] = [".opencode/skills", ".agents/skills", ".claude/skills"];
/// Home skills live here (`home-skills.ts`).
const HOME_SKILLS_DIR: &str = ".agents/skills";
/// `home-skills.ts`: `HOME_SKILL_ID_PREFIX`.
const HOME_SKILL_PREFIX: &str = "home:";
/// `skill-folder-discovery.ts`: at most 200 skills per folder.
const MAX_SKILLS_PER_FOLDER: usize = 200;
/// `home-skills.ts`: a `SKILL.md` larger than this is skipped.
const MAX_SKILL_FILE_BYTES: u64 = 256 * 1024;
/// Codec bounds (`skills-admin-v1.ts`): skill id / slug / name 256,
/// description 1024, at most 1000 installed skills.
const SKILL_ID_LIMIT: usize = 256;
const SKILL_DESC_LIMIT: usize = 1_024;
const MAX_SKILLS: usize = 1_000;
/// Codec bounds (`skill-library-v1.ts`): at most 1000 library skills,
/// at most 100 ids per delete.
const MAX_LIBRARY_DELETE: usize = 100;
/// Codec bounds (`skill-learning-v1.ts`): mode string 32, at most 16
/// choices.
const SKILL_LEARNING_MODES: [&str; 3] = ["automatic", "ask", "off"];
/// Codec bounds (`github-skills-v1.ts`): link 2048, instructions 128k,
/// at most 100 skills, at most 200 files per skill.
const GITHUB_LINK_LIMIT: usize = 2_048;
const SKILL_INSTRUCTIONS_LIMIT: usize = 131_072;
const MAX_GITHUB_SKILLS: usize = 100;
const MAX_GITHUB_FILES: usize = 200;
/// One GitHub request may take this long (same order as the host-update
/// poll).
const GITHUB_TIMEOUT_SECS: u64 = 10;

/// The agent workspace dir (`rpc.rs`: an agent is created under
/// `<workdir>/Agents/<id>`).
fn agent_workspace(ctx: &Ctx, agent_id: &str) -> PathBuf {
    ctx.workdir.join("Agents").join(agent_id)
}

fn home_dir() -> PathBuf {
    PathBuf::from(std::env::var("HOME").unwrap_or_else(|_| "/var/lib/openbot".to_string()))
}

fn require_object(body: &Value, what: &str) -> Result<(), RpcError> {
    if body.is_object() {
        Ok(())
    } else {
        Err(invalid_request(&format!("{what} body must be an object")))
    }
}

fn agent_id_field(body: &Value) -> Result<String, RpcError> {
    match body.get("agentId").and_then(Value::as_str) {
        Some(id) if is_identifier(id) => Ok(id.to_string()),
        _ => Err(invalid_request("agentId must be an identifier")),
    }
}

fn skill_id_field(body: &Value) -> Result<String, RpcError> {
    match body.get("skillId").and_then(Value::as_str) {
        Some(id) if !id.is_empty() && utf16_len_ok(id, SKILL_ID_LIMIT) => Ok(id.to_string()),
        _ => Err(invalid_request("skillId must be a non-empty string")),
    }
}

/// A skill slug is a single path component: it is joined onto a skills
/// root in several places, so separators and dot segments are traversal
/// (`home:../../../x` must never resolve outside the skills root).
fn valid_slug(slug: &str) -> bool {
    !slug.is_empty()
        && slug != "."
        && slug != ".."
        && !slug.contains('/')
        && !slug.contains('\\')
        && !slug.contains('\0')
        && utf16_len_ok(slug, SKILL_ID_LIMIT)
}

/// Resolve `root/<slug>` requiring the canonical candidate to stay inside
/// the canonical root (defeats `..` and symlink escapes). `None` when the
/// root/candidate cannot be canonicalized or containment fails.
fn contained_skill_dir(root: &Path, slug: &str) -> Option<PathBuf> {
    let root = root.canonicalize().ok()?;
    let candidate = root.join(slug).canonicalize().ok()?;
    candidate.starts_with(&root).then_some(candidate)
}

fn not_found(what: &str) -> RpcError {
    RpcError::new("not_found", what, 404)
}

/// Atomic JSON write via the shared `settings::atomic_write`
/// (unpredictable `O_EXCL|O_NOFOLLOW` temp, 0600, fsync, rename) into
/// a 0700 state directory (the workspace `.openbot` lock dir).
fn atomic_write_json(path: &Path, value: &Value) -> Result<(), RpcError> {
    let text = serde_json::to_string_pretty(value)
        .map_err(|_| RpcError::host_error("skills unavailable"))?;
    let dir = path
        .parent()
        .ok_or_else(|| RpcError::host_error("skills unavailable"))?;
    settings::ensure_private_dir(dir)
        .and_then(|()| settings::atomic_write(path, text.as_bytes(), 0o600))
        .map_err(|_| RpcError::host_error("skills unavailable"))
}

// ---------------------------------------------------------------------------
// Frontmatter
// ---------------------------------------------------------------------------

/// Minimal `SKILL.md` frontmatter reader: extracts the `name` and
/// `description` fields. Handles single-line scalars, quoted strings and
/// Split a `SKILL.md` into `(frontmatter, body)` at the `---` fences
/// (BOM-tolerant, same delimiter rules as `read_skill_frontmatter`).
/// `None` when there is no opening or closing fence.
fn split_frontmatter(text: &str) -> Option<(&str, &str)> {
    let stripped = text.strip_prefix('\u{feff}').unwrap_or(text);
    let first_end = stripped.find('\n')?;
    if stripped[..first_end].trim() != "---" {
        return None;
    }
    let mut offset = first_end + 1;
    loop {
        let chunk = &stripped[offset..];
        let line_end = chunk.find('\n').unwrap_or(chunk.len());
        if chunk[..line_end].trim() == "---" {
            let body_start = offset + line_end + usize::from(line_end < chunk.len());
            return Some((
                &stripped[first_end + 1..offset + line_end],
                &stripped[body_start..],
            ));
        }
        if line_end >= chunk.len() {
            return None;
        }
        offset += line_end + 1;
    }
}

/// `|`/`>` block scalars; anything else is `frontmatterInvalid`. The
/// Bun reader uses a real YAML parser (`skill-frontmatter.ts`); this host
/// reads only the two fields the wire needs, and says so.
fn read_skill_frontmatter(text: &str, slug: &str) -> Result<(String, String), &'static str> {
    let stripped = text.strip_prefix('\u{feff}').unwrap_or(text);
    let mut lines = stripped.lines();
    let first = lines.next().unwrap_or("");
    if first.trim() != "---" {
        return Err("frontmatterMissing");
    }
    let mut raw: Vec<&str> = Vec::new();
    let mut closed = false;
    for line in lines {
        if line.trim() == "---" {
            closed = true;
            break;
        }
        raw.push(line);
    }
    if !closed {
        return Err("frontmatterInvalid");
    }
    let mut name: Option<String> = None;
    let mut description: Option<String> = None;
    let mut i = 0;
    while i < raw.len() {
        let line = raw[i];
        i += 1;
        let trimmed = line.trim();
        if trimmed.is_empty() || trimmed.starts_with('#') {
            continue;
        }
        let Some(colon) = line.find(':') else {
            return Err("frontmatterInvalid");
        };
        let key = line[..colon].trim();
        if key != "name" && key != "description" {
            // Unknown key: only a block scalar may follow it.
            let value = line[colon + 1..].trim();
            if value.starts_with('|') || value.starts_with('>') {
                while i < raw.len() && (raw[i].starts_with(' ') || raw[i].starts_with('\t')) {
                    i += 1;
                }
            }
            continue;
        }
        let value = line[colon + 1..].trim();
        let parsed = if value.starts_with('|') || value.starts_with('>') {
            // Block scalar: the following indented lines, joined.
            let mut parts: Vec<&str> = Vec::new();
            while i < raw.len() && (raw[i].starts_with(' ') || raw[i].starts_with('\t')) {
                parts.push(raw[i].trim());
                i += 1;
            }
            if value.starts_with('>') {
                parts.join(" ")
            } else {
                parts.join("\n")
            }
        } else if value.len() >= 2
            && ((value.starts_with('"') && value.ends_with('"'))
                || (value.starts_with('\'') && value.ends_with('\'')))
        {
            value[1..value.len() - 1]
                .replace("\\\"", "\"")
                .replace("''", "'")
        } else {
            value.to_string()
        };
        if key == "name" {
            name = Some(parsed);
        } else {
            description = Some(parsed);
        }
    }
    let name = name.unwrap_or_default();
    let description = description.unwrap_or_default().trim().to_string();
    if description.is_empty() || !utf16_len_ok(&description, SKILL_DESC_LIMIT) {
        return Err("descriptionLength");
    }
    if name != slug {
        return Err("nameMismatch");
    }
    Ok((name, description))
}

/// The description of a `SKILL.md`, when its frontmatter parses.
fn skill_description(text: &str, slug: &str) -> Option<String> {
    read_skill_frontmatter(text, slug).ok().map(|(_, d)| d)
}

// ---------------------------------------------------------------------------
// Skills lock (`<workspace>/.openbot/skills-lock.json`)
// ---------------------------------------------------------------------------

fn lock_path(workspace: &Path) -> PathBuf {
    workspace.join(".openbot").join("skills-lock.json")
}

/// The lock document, kept as one JSON value so unknown keys survive a
/// save. Missing or corrupt file yields an empty lock (never an error).
fn read_lock(workspace: &Path) -> Value {
    match std::fs::read_to_string(lock_path(workspace)) {
        Ok(text) => match serde_json::from_str::<Value>(&text) {
            Ok(value) if value.is_object() => value,
            _ => json!({"version": 1, "skills": {}}),
        },
        Err(_) => json!({"version": 1, "skills": {}}),
    }
}

fn write_lock(workspace: &Path, lock: &Value) -> Result<(), RpcError> {
    atomic_write_json(&lock_path(workspace), lock)
}

fn lock_skills(lock: &Value) -> Vec<Value> {
    lock.get("skills")
        .and_then(Value::as_object)
        .map(|map| map.values().cloned().collect())
        .unwrap_or_default()
}

fn lock_entry(lock: &Value, skill_id: &str) -> Option<Value> {
    lock.get("skills").and_then(|s| s.get(skill_id)).cloned()
}

fn lock_slugs(lock: &Value) -> BTreeSet<String> {
    lock_skills(lock)
        .iter()
        .filter_map(|e| e.get("slug").and_then(Value::as_str).map(str::to_string))
        .collect()
}

// ---------------------------------------------------------------------------
// Scan
// ---------------------------------------------------------------------------

/// One skill found in a workspace folder: its slug, the folder it was
/// read from, and its parsed description (or the frontmatter problem).
struct FolderSkill {
    slug: String,
    folder: String,
    description: Option<String>,
    problem: Option<&'static str>,
}

/// The skill folders of one agent workspace: for each of the provider's
/// folders, the subdirectories with a `SKILL.md` (names not starting with
/// `.`, not containing `.openbot-`, not already locked), at most 200 per
/// folder. Returns `(slug, folder)` pairs, first folder wins per slug.
fn folder_skill_dirs(workspace: &Path, exclude: &BTreeSet<String>) -> Vec<(String, String)> {
    let mut found: Vec<(String, String)> = Vec::new();
    let mut seen: BTreeSet<String> = BTreeSet::new();
    for folder in SKILL_FOLDERS {
        let dir = workspace.join(folder);
        let Ok(entries) = std::fs::read_dir(&dir) else {
            continue;
        };
        let mut names: Vec<String> = entries
            .filter_map(|e| e.ok())
            .filter_map(|e| {
                let name = e.file_name().to_string_lossy().into_owned();
                if name.starts_with('.') || name.contains(".openbot-") || exclude.contains(&name) {
                    return None;
                }
                let path = dir.join(&name);
                if !path.is_dir() || !path.join("SKILL.md").is_file() {
                    return None;
                }
                Some(name)
            })
            .collect();
        names.sort();
        for name in names.into_iter().take(MAX_SKILLS_PER_FOLDER) {
            if seen.insert(name.clone()) {
                found.push((name, folder.to_string()));
            }
        }
    }
    found
}

/// Read one folder skill: the frontmatter gives the description; a
/// frontmatter problem makes it `needs-repair`.
fn read_folder_skill(workspace: &Path, slug: &str, folder: &str) -> FolderSkill {
    let file = workspace.join(folder).join(slug).join("SKILL.md");
    let text = match std::fs::read_to_string(&file) {
        Ok(text) if text.len() as u64 <= MAX_SKILL_FILE_BYTES => text,
        _ => {
            return FolderSkill {
                slug: slug.to_string(),
                folder: folder.to_string(),
                description: None,
                problem: Some("frontmatterMissing"),
            };
        }
    };
    match read_skill_frontmatter(&text, slug) {
        Ok((_, description)) => FolderSkill {
            slug: slug.to_string(),
            folder: folder.to_string(),
            description: Some(description),
            problem: None,
        },
        Err(problem) => FolderSkill {
            slug: slug.to_string(),
            folder: folder.to_string(),
            description: None,
            problem: Some(problem),
        },
    }
}

/// Home skills (`~/.agents/skills/<slug>/SKILL.md`, at most 200): only
/// the ones whose frontmatter parses are listed, like the Bun
/// `listHomeSkills`.
fn home_skills() -> Vec<FolderSkill> {
    let root = home_dir().join(HOME_SKILLS_DIR);
    let Ok(entries) = std::fs::read_dir(&root) else {
        return Vec::new();
    };
    let mut names: Vec<String> = entries
        .filter_map(|e| e.ok())
        .filter_map(|e| {
            let name = e.file_name().to_string_lossy().into_owned();
            if name.starts_with('.') || !root.join(&name).join("SKILL.md").is_file() {
                return None;
            }
            Some(name)
        })
        .collect();
    names.sort();
    names
        .into_iter()
        .take(MAX_HOME_SKILLS)
        .filter_map(|slug| {
            let file = root.join(&slug).join("SKILL.md");
            let text = std::fs::read_to_string(&file).ok()?;
            if text.len() as u64 > MAX_SKILL_FILE_BYTES {
                return None;
            }
            let (_, description) = read_skill_frontmatter(&text, &slug).ok()?;
            Some(FolderSkill {
                slug,
                folder: HOME_SKILLS_DIR.to_string(),
                description: Some(description),
                problem: None,
            })
        })
        .collect()
}

const MAX_HOME_SKILLS: usize = 200;

/// The wire `installedSkill` object. Optional fields are omitted when
/// absent (the contract's `fields(required, optional)`).
#[allow(clippy::too_many_arguments)]
fn installed_skill(
    skill_id: &str,
    slug: &str,
    name: &str,
    installed_version: u64,
    available_version: u64,
    state: &str,
    enabled: bool,
    origin: &str,
    description: Option<&str>,
    location: Option<&str>,
    problem: Option<&str>,
) -> Value {
    let mut out = json!({
        "skillId": skill_id,
        "slug": slug,
        "name": name,
        "installedVersion": installed_version,
        "availableVersion": available_version,
        "state": state,
        "enabled": enabled,
        "origin": origin,
    });
    if let Some(description) = description {
        out["description"] = json!(description);
    }
    if let Some(location) = location {
        out["location"] = json!(location);
    }
    if let Some(problem) = problem {
        out["problem"] = json!(problem);
    }
    out
}

/// The lock entry as a wire skill: `installed` when its `SKILL.md` is
/// present in one of the entry's folders (default `.agents/skills`),
/// `needs-repair` when it is not.
fn locked_skill(workspace: &Path, entry: &Value) -> Value {
    let skill_id = entry.get("skillId").and_then(Value::as_str).unwrap_or("");
    let slug = entry.get("slug").and_then(Value::as_str).unwrap_or("");
    let name = entry.get("name").and_then(Value::as_str).unwrap_or(slug);
    let version = entry.get("version").and_then(Value::as_u64).unwrap_or(1);
    let enabled = entry
        .get("enabled")
        .and_then(Value::as_bool)
        .unwrap_or(true);
    let folders: Vec<String> = entry
        .get("folders")
        .and_then(Value::as_array)
        .map(|a| {
            a.iter()
                .filter_map(|v| v.as_str().map(str::to_string))
                .collect()
        })
        .unwrap_or_else(|| vec![".agents/skills".to_string()]);
    let mut description = entry
        .get("description")
        .and_then(Value::as_str)
        .map(|d| truncate_utf16(d.trim(), SKILL_DESC_LIMIT));
    let mut present = false;
    // The lock file is host-written, but never let a tampered entry point
    // the read outside the workspace: slug must be one component and the
    // folder must stay relative without `..` segments.
    let slug_ok = valid_slug(slug);
    for folder in &folders {
        let folder_path = Path::new(folder);
        let folder_ok = !folder_path.is_absolute()
            && folder_path.components().all(|c| {
                !matches!(
                    c,
                    std::path::Component::ParentDir
                        | std::path::Component::RootDir
                        | std::path::Component::Prefix(_)
                )
            });
        if !slug_ok || !folder_ok {
            continue;
        }
        let file = workspace.join(folder).join(slug).join("SKILL.md");
        if let Ok(text) = std::fs::read_to_string(&file) {
            if text.len() as u64 <= MAX_SKILL_FILE_BYTES {
                present = true;
                if description.is_none() {
                    description = skill_description(&text, slug)
                        .map(|d| truncate_utf16(&d, SKILL_DESC_LIMIT));
                }
                break;
            }
        }
    }
    let state = if present { "installed" } else { "needs-repair" };
    let problem = if present {
        None
    } else {
        Some("skill files missing")
    };
    let origin = if skill_id.starts_with("local-skill-") {
        "local"
    } else {
        "marketplace"
    };
    installed_skill(
        skill_id,
        slug,
        name,
        version,
        version,
        state,
        enabled,
        origin,
        description.as_deref(),
        None,
        problem,
    )
}

/// A folder skill as a wire skill (`workspace:<slug>`, version 1).
fn folder_skill(_workspace: &Path, skill: &FolderSkill) -> Value {
    let (state, problem) = match skill.problem {
        None => ("installed", None),
        Some(problem) => ("needs-repair", Some(problem)),
    };
    installed_skill(
        &format!("workspace:{}", skill.slug),
        &skill.slug,
        &skill.slug,
        1,
        1,
        state,
        true,
        "workspace",
        skill.description.as_deref(),
        Some(&format!("{}/{}", skill.folder, skill.slug)),
        problem,
    )
}

/// The installed skills of one agent: lock entries plus folder skills
/// (excluding the locked slugs), sorted by name.
fn list_installed(workspace: &Path) -> Vec<Value> {
    let lock = read_lock(workspace);
    let mut out: Vec<Value> = lock_skills(&lock)
        .iter()
        .map(|entry| locked_skill(workspace, entry))
        .collect();
    let excluded = lock_slugs(&lock);
    for (slug, folder) in folder_skill_dirs(workspace, &excluded) {
        let skill = read_folder_skill(workspace, &slug, &folder);
        out.push(folder_skill(workspace, &skill));
    }
    out.sort_by(|a, b| {
        a.get("name")
            .and_then(Value::as_str)
            .unwrap_or("")
            .cmp(b.get("name").and_then(Value::as_str).unwrap_or(""))
    });
    out.truncate(MAX_SKILLS);
    out
}

// ---------------------------------------------------------------------------
// skills-admin-v1
// ---------------------------------------------------------------------------

/// `POST /v1/admin/skills/list` `{agentId}` -> the bare array of
/// `installedSkill` (the contract answers a bare array, not an envelope).
pub async fn list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "skills list")?;
    let agent_id = agent_id_field(body)?;
    if !agent_exists(ctx, &agent_id).await? {
        return Err(not_found("agent not found"));
    }
    Ok(Value::Array(list_installed(&agent_workspace(
        ctx, &agent_id,
    ))))
}

/// Resolve an installable skill: a folder skill in the agent workspace
/// (`workspace:<slug>`) or a home skill (`home:<slug>`). Anything else
/// (marketplace, `local-skill-*` with no local library on this device)
/// has no source on this host.
fn install_source(
    ctx: &Ctx,
    agent_id: &str,
    skill_id: &str,
) -> Result<(String, String, PathBuf), RpcError> {
    if let Some(slug) = skill_id.strip_prefix("workspace:") {
        if !valid_slug(slug) {
            return Err(invalid_request("skill not available on this host"));
        }
        let workspace = agent_workspace(ctx, agent_id);
        for folder in SKILL_FOLDERS {
            if let Some(dir) = contained_skill_dir(&workspace.join(folder), slug) {
                if dir.join("SKILL.md").is_file() {
                    return Ok((slug.to_string(), slug.to_string(), dir));
                }
            }
        }
        return Err(invalid_request("skill not available on this host"));
    }
    if let Some(slug) = skill_id.strip_prefix(HOME_SKILL_PREFIX) {
        if !valid_slug(slug) {
            return Err(invalid_request("skill not available on this host"));
        }
        let root = home_dir().join(HOME_SKILLS_DIR);
        if let Some(dir) = contained_skill_dir(&root, slug) {
            if dir.join("SKILL.md").is_file() {
                return Ok((slug.to_string(), slug.to_string(), dir));
            }
        }
        return Err(invalid_request("skill not available on this host"));
    }
    Err(invalid_request("skill not available on this host"))
}

/// `POST /v1/admin/skills/install` `{agentId, skillId, versionId?,
/// replaceModified?}` -> the installed skill. A folder skill is adopted
/// into the lock; a home skill is copied into the agent workspace and
/// then locked.
pub async fn install(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "skills install")?;
    let agent_id = agent_id_field(body)?;
    let skill_id = skill_id_field(body)?;
    if let Some(version_id) = body.get("versionId") {
        if !version_id.as_str().map(is_identifier).unwrap_or(false) {
            return Err(invalid_request("versionId must be an identifier"));
        }
    }
    if let Some(replace) = body.get("replaceModified") {
        if !replace.is_boolean() {
            return Err(invalid_request("replaceModified must be a boolean"));
        }
    }
    if !agent_exists(ctx, &agent_id).await? {
        return Err(not_found("agent not found"));
    }
    let workspace = agent_workspace(ctx, &agent_id);
    let _guard = skills_guard();
    if let Some(entry) = lock_entry(&read_lock(&workspace), &skill_id) {
        return Ok(locked_skill(&workspace, &entry));
    }
    let (slug, name, source_dir) = install_source(ctx, &agent_id, &skill_id)?;
    let description = std::fs::read_to_string(source_dir.join("SKILL.md"))
        .ok()
        .and_then(|text| skill_description(&text, &slug));
    // A home skill is copied into the agent workspace; a folder skill is
    // already there and is only adopted into the lock.
    if skill_id.starts_with(HOME_SKILL_PREFIX) {
        let target = workspace.join(".agents/skills").join(&slug);
        copy_skill_dir(&source_dir, &target)?;
    }
    let mut lock = read_lock(&workspace);
    let skills = lock
        .as_object_mut()
        .ok_or_else(|| RpcError::host_error("skills unavailable"))?
        .entry("skills".to_string())
        .or_insert_with(|| json!({}));
    let skills = skills
        .as_object_mut()
        .ok_or_else(|| RpcError::host_error("skills unavailable"))?;
    let mut entry = json!({
        "skillId": skill_id,
        "slug": slug,
        "name": name,
        "version": 1,
        "bundleSha256": "",
        "receiptId": "",
        "files": skill_file_hashes(&source_dir),
        "enabled": true,
    });
    if let Some(description) = &description {
        entry["description"] = json!(description);
    }
    skills.insert(skill_id.clone(), entry);
    write_lock(&workspace, &lock)?;
    let entry =
        lock_entry(&lock, &skill_id).ok_or_else(|| RpcError::host_error("skills unavailable"))?;
    Ok(locked_skill(&workspace, &entry))
}

/// Copy a skill directory (files only, at most 256 KiB each).
fn copy_skill_dir(source: &Path, target: &Path) -> Result<(), RpcError> {
    std::fs::create_dir_all(target).map_err(|_| RpcError::host_error("skills unavailable"))?;
    let mut stack = vec![(source.to_path_buf(), target.to_path_buf())];
    while let Some((from, to)) = stack.pop() {
        let Ok(entries) = std::fs::read_dir(&from) else {
            continue;
        };
        for entry in entries.flatten() {
            let name = entry.file_name();
            let from_path = from.join(&name);
            let to_path = to.join(&name);
            let Ok(kind) = entry.file_type() else {
                continue;
            };
            if kind.is_dir() {
                std::fs::create_dir_all(&to_path)
                    .map_err(|_| RpcError::host_error("skills unavailable"))?;
                stack.push((from_path, to_path));
            } else if kind.is_file() {
                let Ok(meta) = std::fs::metadata(&from_path) else {
                    continue;
                };
                if meta.len() > MAX_SKILL_FILE_BYTES {
                    continue;
                }
                std::fs::copy(&from_path, &to_path)
                    .map_err(|_| RpcError::host_error("skills unavailable"))?;
            }
        }
    }
    Ok(())
}

/// Serialises install/uninstall read-modify-write of the skills lock
/// (and the folders it points at) within this process, so a manual
/// install racing an uninstall cannot resurrect a removed entry or
/// delete folders another operation just wrote. Held only across
/// synchronous filesystem work, never across an `.await`.
static SKILLS_LOCK: std::sync::OnceLock<std::sync::Mutex<()>> = std::sync::OnceLock::new();

fn skills_guard() -> std::sync::MutexGuard<'static, ()> {
    SKILLS_LOCK
        .get_or_init(|| std::sync::Mutex::new(()))
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner())
}

/// `409` for a skill state conflict (modified files, a symlinked path,
/// a folder shared with another skill), matching the Bun route, which
/// answers skill failures with 409.
fn skill_conflict(message: &str) -> RpcError {
    RpcError::new("conflict", message, 409)
}

/// The folders a lock entry owns: its slug plus any pack children
/// (`folders`), each a single path component.
fn entry_folders(entry: &Value) -> Result<Vec<String>, RpcError> {
    let slug = entry
        .get("slug")
        .and_then(Value::as_str)
        .filter(|slug| valid_slug(slug))
        .ok_or_else(|| skill_conflict("the stored skill slug is invalid"))?;
    let mut folders = vec![slug.to_string()];
    if let Some(children) = entry.get("folders").and_then(Value::as_array) {
        for child in children {
            let child = child
                .as_str()
                .filter(|child| valid_slug(child))
                .ok_or_else(|| skill_conflict("the stored skill folder is invalid"))?;
            if !folders.iter().any(|folder| folder == child) {
                folders.push(child.to_string());
            }
        }
    }
    Ok(folders)
}

/// Every place a skill folder can live in the workspace: the three
/// provider folders plus the disabled stash. Uninstall removes all of
/// them, or the skill would resurface as a folder skill.
fn skill_targets(workspace: &Path, folder: &str) -> Vec<PathBuf> {
    SKILL_FOLDERS
        .iter()
        .map(|root| workspace.join(root).join(folder))
        .chain(std::iter::once(
            workspace.join(".openbot/skills-disabled").join(folder),
        ))
        .collect()
}

/// Refuse when any existing component of `target` below `workspace`
/// is a symlink (the Bun `assertSkillPaths`): deleting through a
/// linked `.agents` or a linked skill folder would remove files
/// outside the workspace. A missing component ends the check.
fn assert_no_symlink_components(workspace: &Path, target: &Path) -> Result<(), RpcError> {
    let relative = target
        .strip_prefix(workspace)
        .map_err(|_| skill_conflict("the skill path escapes the workspace"))?;
    let mut current = workspace.to_path_buf();
    for component in relative.components() {
        current.push(component);
        match std::fs::symlink_metadata(&current) {
            Ok(meta) if meta.file_type().is_symlink() => {
                return Err(skill_conflict(
                    "the skill path contains a symbolic link; refusing to remove through it",
                ));
            }
            Ok(_) => {}
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(()),
            Err(_) => return Err(RpcError::host_error("skills unavailable")),
        }
    }
    Ok(())
}

/// Remove a file, symlink or directory tree without ever following a
/// symlink: a link inside the tree is unlinked itself, its target is
/// untouched. Missing paths are already removed.
fn remove_tree_contained(path: &Path) -> std::io::Result<()> {
    let meta = match std::fs::symlink_metadata(path) {
        Ok(meta) => meta,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(()),
        Err(error) => return Err(error),
    };
    if !meta.is_dir() {
        return std::fs::remove_file(path);
    }
    for entry in std::fs::read_dir(path)? {
        remove_tree_contained(&entry?.path())?;
    }
    std::fs::remove_dir(path)
}

/// Relative file paths under `root` (`/`-joined), symlinks reported
/// as their own entries and never followed.
fn skill_tree_files(root: &Path) -> Vec<String> {
    fn walk(root: &Path, dir: &Path, out: &mut Vec<String>) {
        let Ok(entries) = std::fs::read_dir(dir) else {
            return;
        };
        for entry in entries.flatten() {
            let path = entry.path();
            let Ok(kind) = entry.file_type() else {
                continue;
            };
            if kind.is_dir() {
                walk(root, &path, out);
            } else if let Ok(relative) = path.strip_prefix(root) {
                out.push(relative.to_string_lossy().replace('\\', "/"));
            }
        }
    }
    let mut out = Vec::new();
    walk(root, root, &mut out);
    out.sort();
    out
}

/// `files` for a lock entry: sha256 of every regular file in the
/// skill folder, so a later uninstall can tell a modified skill from
/// an untouched one. Capped; past the cap the map is empty and
/// modification simply cannot be detected (never guessed).
fn skill_file_hashes(root: &Path) -> Value {
    let files = skill_tree_files(root);
    if files.len() > 1_000 {
        return json!({});
    }
    let mut map = serde_json::Map::new();
    for relative in files {
        let path = root.join(&relative);
        let Ok(meta) = std::fs::symlink_metadata(&path) else {
            continue;
        };
        if !meta.is_file() {
            continue;
        }
        if let Ok(hash) = openbot_core::files::sha256_file(&path) {
            map.insert(relative, json!(hash));
        }
    }
    Value::Object(map)
}

/// Whether any copy of the skill differs from the lock's recorded
/// hashes: a changed file or an unexpected extra file is `modified`
/// (the Bun `installedState`); a missing file is only needs-repair
/// and does not block removal. Entries recorded without hashes
/// (older installs) cannot be verified and are not called modified.
fn skill_is_modified(workspace: &Path, entry: &Value, folders: &[String]) -> bool {
    let Some(recorded) = entry.get("files").and_then(Value::as_object) else {
        return false;
    };
    if recorded.is_empty() {
        return false;
    }
    // Split the recorded paths per folder: `skills/<child>/<rest>`
    // belongs to the child folder, everything else to the slug.
    let expected_for = |folder: &str| -> Vec<(String, String)> {
        recorded
            .iter()
            .filter_map(|(path, hash)| {
                let hash = hash.as_str()?.to_string();
                if let Some(rest) = path.strip_prefix("skills/") {
                    let (child, rest) = rest.split_once('/')?;
                    if folders.iter().any(|known| known == child) {
                        return (child == folder).then(|| (rest.to_string(), hash));
                    }
                }
                (folder == folders[0]).then(|| (path.clone(), hash))
            })
            .collect()
    };
    for folder in folders {
        let expected = expected_for(folder);
        if expected.is_empty() {
            continue;
        }
        for target in skill_targets(workspace, folder) {
            if !target.is_dir() {
                continue;
            }
            for actual in skill_tree_files(&target) {
                // Finder/runtime litter is not a user modification.
                let base = actual.rsplit('/').next().unwrap_or(&actual);
                if base == ".DS_Store" || actual.contains("__pycache__/") {
                    continue;
                }
                match expected.iter().find(|(path, _)| path == &actual) {
                    None => return true,
                    Some((_, hash)) => {
                        let path = target.join(&actual);
                        let is_link = std::fs::symlink_metadata(&path)
                            .map(|meta| meta.file_type().is_symlink())
                            .unwrap_or(false);
                        if is_link
                            || openbot_core::files::sha256_file(&path)
                                .map(|actual_hash| actual_hash != *hash)
                                .unwrap_or(true)
                        {
                            return true;
                        }
                    }
                }
            }
        }
    }
    false
}

/// `POST /v1/admin/skills/uninstall` `{agentId, skillId,
/// removeModified?}` -> `{}`. Removes the skill's folders from every
/// provider folder and the disabled stash, then the lock entry — in
/// that order, so a failure midway keeps the entry (the skill reads
/// as needs-repair) and the uninstall can be retried, instead of
/// reporting a removal that only half happened. A skill whose files
/// differ from the recorded hashes is a 409 unless `removeModified`
/// is set, a symlinked path component is a 409 (nothing is deleted
/// through a link), and an unknown skill id is an idempotent `{}` —
/// all as the Bun `SkillMarketplaceService.uninstall`. A folder skill
/// that was never adopted into the lock (`workspace:<slug>`, which
/// this host's list reports as installed) is removed from disk too;
/// a `home:` skill is shared and is never deleted from here.
pub async fn uninstall(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "skills uninstall")?;
    let agent_id = agent_id_field(body)?;
    let skill_id = skill_id_field(body)?;
    let remove_modified = match body.get("removeModified") {
        None | Some(Value::Null) => false,
        Some(Value::Bool(value)) => *value,
        _ => return Err(invalid_request("removeModified must be a boolean")),
    };
    if !agent_exists(ctx, &agent_id).await? {
        return Err(not_found("agent not found"));
    }
    let workspace = agent_workspace(ctx, &agent_id);
    let _guard = skills_guard();
    let mut lock = read_lock(&workspace);
    let entry = lock_entry(&lock, &skill_id);
    let (folders, entry) = match entry {
        Some(entry) => (entry_folders(&entry)?, Some(entry)),
        None => match skill_id.strip_prefix("workspace:") {
            Some(slug) if valid_slug(slug) => (vec![slug.to_string()], None),
            _ => return Ok(json!({})),
        },
    };
    // A folder another lock entry still owns is not this skill's to
    // delete.
    for other in lock_skills(&lock) {
        if other.get("skillId").and_then(Value::as_str) == Some(skill_id.as_str()) {
            continue;
        }
        if let Ok(other_folders) = entry_folders(&other) {
            if other_folders.iter().any(|folder| folders.contains(folder)) {
                return Err(skill_conflict(
                    "another installed skill uses the same folder; refusing to remove it",
                ));
            }
        }
    }
    let targets: Vec<PathBuf> = folders
        .iter()
        .flat_map(|folder| skill_targets(&workspace, folder))
        .collect();
    // Preflight every target before deleting anything: one symlinked
    // component or a modified skill refuses the whole uninstall with
    // the disk untouched.
    for target in &targets {
        assert_no_symlink_components(&workspace, target)?;
    }
    if let Some(entry) = &entry {
        if !remove_modified && skill_is_modified(&workspace, entry, &folders) {
            return Err(skill_conflict(
                "the skill was modified on disk; pass removeModified to remove it anyway",
            ));
        }
    }
    let mut failures = 0usize;
    for target in &targets {
        if remove_tree_contained(target).is_err() {
            failures += 1;
        }
    }
    if failures > 0 {
        return Err(RpcError::host_error(
            "the skill could not be fully removed; its lock entry was kept so the uninstall can be retried",
        ));
    }
    if entry.is_some() {
        if let Some(skills) = lock.get_mut("skills").and_then(Value::as_object_mut) {
            skills.remove(&skill_id);
        }
        write_lock(&workspace, &lock)?;
    }
    Ok(json!({}))
}

/// `POST /v1/admin/skills/set-enabled` `{agentId, skillId, enabled}`:
/// honest 400. The lock file's `enabled` flag has no consumer on this
/// host — the provider discovers skills from the workspace folders
/// (`.opencode/skills`, `.agents/skills`, `.claude/skills`) and never
/// reads the lock — so storing `enabled: false` would report a disabled
/// skill that still loads. Until something honours the flag (folder
/// rename, provider config, or a lock-aware loader), the route refuses
/// instead of lying; `skills-admin-v1` stays announced because
/// list/install/uninstall are real. The body is still validated first,
/// so a malformed request is a 400 for the malformed field, and an
/// unknown agent/skill keeps its 404.
pub async fn set_enabled(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "skills set-enabled")?;
    let agent_id = agent_id_field(body)?;
    let skill_id = skill_id_field(body)?;
    match body.get("enabled") {
        Some(Value::Bool(_)) => {}
        _ => return Err(invalid_request("enabled must be a boolean")),
    }
    if !agent_exists(ctx, &agent_id).await? {
        return Err(not_found("agent not found"));
    }
    let workspace = agent_workspace(ctx, &agent_id);
    let lock = read_lock(&workspace);
    if lock_entry(&lock, &skill_id).is_none() {
        return Err(not_found("skill not found"));
    }
    Err(invalid_request(
        "enabling or disabling a skill is not supported on this host yet: \
         the provider loads skills from the workspace folders and does \
         not honour the enabled flag",
    ))
}

// ---------------------------------------------------------------------------
// skill-library-v1
// ---------------------------------------------------------------------------

/// The settings section holding the skill ids the library hides
/// (`library/delete` is persistent: the scan stops reporting them).
const SECTION_LIBRARY_REMOVED: &str = "skill-library-removed";

fn removed_library_ids(ctx: &Ctx) -> BTreeSet<String> {
    settings::load(ctx, SECTION_LIBRARY_REMOVED)
        .get("ids")
        .and_then(Value::as_array)
        .map(|a| {
            a.iter()
                .filter_map(|v| v.as_str().map(str::to_string))
                .collect()
        })
        .unwrap_or_default()
}

/// One library skill: `{id, name, description, agentIds}`.
fn library_skill(id: &str, name: &str, description: &str, agent_ids: &BTreeSet<String>) -> Value {
    json!({
        "id": id,
        "name": name,
        "description": truncate_utf16(description, SKILL_DESC_LIMIT),
        "agentIds": agent_ids.iter().cloned().collect::<Vec<String>>(),
    })
}

/// `POST /v1/admin/skills/library/list` `{}` -> `{skills: [...]}`: the
/// union of the known skills (every agent workspace + the home dir).
pub async fn library_list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "skill library list")?;
    let removed = removed_library_ids(ctx);
    // (id, name, description, agentIds)
    let mut by_id: std::collections::BTreeMap<String, (String, String, BTreeSet<String>)> =
        std::collections::BTreeMap::new();
    let agents_dir = ctx.workdir.join("Agents");
    if let Ok(entries) = std::fs::read_dir(&agents_dir) {
        for entry in entries.flatten() {
            let agent_id = entry.file_name().to_string_lossy().into_owned();
            if !is_identifier(&agent_id) {
                continue;
            }
            let workspace = agents_dir.join(&agent_id);
            if !workspace.is_dir() {
                continue;
            }
            for skill in list_installed(&workspace) {
                let id = skill
                    .get("skillId")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string();
                if id.is_empty() || removed.contains(&id) {
                    continue;
                }
                let name = skill
                    .get("name")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string();
                let description = skill
                    .get("description")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string();
                by_id
                    .entry(id)
                    .or_insert_with(|| (name, description, BTreeSet::new()))
                    .2
                    .insert(agent_id.clone());
            }
        }
    }
    for skill in home_skills() {
        let id = format!("{}{}", HOME_SKILL_PREFIX, skill.slug);
        if removed.contains(&id) {
            continue;
        }
        by_id.entry(id).or_insert_with(|| {
            (
                skill.slug.clone(),
                skill.description.clone().unwrap_or_default(),
                BTreeSet::new(),
            )
        });
    }
    let mut skills: Vec<Value> = by_id
        .into_iter()
        .map(|(id, (name, description, agent_ids))| {
            library_skill(&id, &name, &description, &agent_ids)
        })
        .collect();
    skills.sort_by(|a, b| {
        a.get("name")
            .and_then(Value::as_str)
            .unwrap_or("")
            .cmp(b.get("name").and_then(Value::as_str).unwrap_or(""))
    });
    skills.truncate(MAX_SKILLS);
    Ok(json!({"skills": skills}))
}

/// `POST /v1/admin/skills/library/delete` `{skillIds: [...]}` -> `{}`.
/// The ids are recorded as removed so the scan stops reporting them.
pub async fn library_delete(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "skill library delete")?;
    let ids = match body.get("skillIds").and_then(Value::as_array) {
        Some(ids) if !ids.is_empty() && ids.len() <= MAX_LIBRARY_DELETE => ids,
        _ => {
            return Err(invalid_request(
                "skillIds must be a non-empty list of at most 100 skill ids",
            ));
        }
    };
    let mut parsed: Vec<String> = Vec::new();
    for id in ids {
        match id.as_str() {
            Some(id) if !id.is_empty() && utf16_len_ok(id, SKILL_ID_LIMIT) => {
                parsed.push(id.to_string())
            }
            _ => return Err(invalid_request("skillIds must be skill id strings")),
        }
    }
    settings::mutate(ctx, SECTION_LIBRARY_REMOVED, |doc| {
        let list = doc
            .as_object_mut()
            .ok_or_else(|| invalid_request("skill library state unavailable"))?
            .entry("ids".to_string())
            .or_insert_with(|| json!([]));
        let list = list
            .as_array_mut()
            .ok_or_else(|| invalid_request("skill library state unavailable"))?;
        for id in &parsed {
            if !list.iter().any(|v| v.as_str() == Some(id.as_str())) {
                list.push(json!(id));
            }
        }
        Ok(())
    })
    .await?;
    Ok(json!({}))
}

// ---------------------------------------------------------------------------
// skill-learning-v1
// ---------------------------------------------------------------------------

const SECTION_SKILL_LEARNING: &str = "skill-learning";
const SECTION_SKILL_SUGGESTIONS: &str = "skill-suggestions";

fn learning_snapshot(doc: &Value) -> Value {
    let mode = doc
        .get("mode")
        .and_then(Value::as_str)
        .filter(|m| SKILL_LEARNING_MODES.contains(m))
        .unwrap_or("automatic");
    json!({
        "mode": mode,
        "choices": SKILL_LEARNING_MODES,
    })
}

/// `POST /v1/admin/host/skill-learning` `{}` -> `{mode, choices}`.
pub async fn learning_settings(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "skill learning settings")?;
    Ok(learning_snapshot(&settings::load(
        ctx,
        SECTION_SKILL_LEARNING,
    )))
}

/// `POST /v1/admin/host/skill-learning/update` `{mode}` -> `{mode,
/// choices}`.
pub async fn learning_update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "skill learning update")?;
    let mode = match body.get("mode").and_then(Value::as_str) {
        Some(mode) if SKILL_LEARNING_MODES.contains(&mode) => mode.to_string(),
        _ => {
            return Err(invalid_request("mode must be one of automatic, ask, off"));
        }
    };
    let saved = settings::mutate(ctx, SECTION_SKILL_LEARNING, |doc| {
        doc["mode"] = json!(mode);
        Ok(())
    })
    .await?;
    Ok(learning_snapshot(&saved))
}

/// `POST /v1/skill-suggestions/save` `{agentId, messageId}` ->
/// `{saved: true}`. The suggestion is recorded in the
/// `skill-suggestions` section.
pub async fn learning_save(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    require_object(body, "skill suggestion save")?;
    let agent_id = agent_id_field(body)?;
    let message_id = match body.get("messageId").and_then(Value::as_str) {
        Some(id) if is_identifier(id) => id.to_string(),
        _ => return Err(invalid_request("messageId must be an identifier")),
    };
    if !agent_exists(ctx, &agent_id).await? {
        return Err(not_found("agent not found"));
    }
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_millis() as u64)
        .unwrap_or(0);
    settings::mutate(ctx, SECTION_SKILL_SUGGESTIONS, |doc| {
        let list = doc
            .as_object_mut()
            .ok_or_else(|| invalid_request("skill suggestions state unavailable"))?
            .entry("saved".to_string())
            .or_insert_with(|| json!([]));
        let list = list
            .as_array_mut()
            .ok_or_else(|| invalid_request("skill suggestions state unavailable"))?;
        list.push(json!({"agentId": agent_id, "messageId": message_id, "savedAt": now}));
        while list.len() > 1_000 {
            list.remove(0);
        }
        Ok(())
    })
    .await?;
    Ok(json!({"saved": true}))
}

// ---------------------------------------------------------------------------
// github-skills-v1
// ---------------------------------------------------------------------------

/// A parsed GitHub link: `https://github.com/<owner>/<repo>` with an
/// optional `/tree/<ref>/<path>` or `/blob/<ref>/<path>`.
fn parse_github_link(link: &str) -> Option<(String, String, Option<String>, String)> {
    let rest = link
        .strip_prefix("https://github.com/")
        .or_else(|| link.strip_prefix("https://www.github.com/"))?;
    let rest = rest.trim_end_matches('/');
    let mut parts = rest.split('/');
    let owner = parts.next()?.to_string();
    let mut repo = parts.next()?.to_string();
    if repo.ends_with(".git") {
        repo.truncate(repo.len() - 4);
    }
    if owner.is_empty()
        || repo.is_empty()
        || !owner.chars().all(|c| c.is_ascii_alphanumeric() || c == '-')
        || !repo
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || c == '.' || c == '_' || c == '-')
    {
        return None;
    }
    let kind = parts.next();
    let (reference, path) = match kind {
        None => (None, String::new()),
        Some("tree") | Some("blob") => {
            let reference = parts.next().map(str::to_string);
            let path = parts.collect::<Vec<&str>>().join("/");
            (reference, path)
        }
        Some(_) => return None,
    };
    if path
        .split('/')
        .any(|part| part.is_empty() || part == "." || part == ".." || part.contains('\\'))
        && !path.is_empty()
    {
        return None;
    }
    Some((owner, repo, reference, path))
}

fn github_client() -> Result<reqwest::Client, RpcError> {
    reqwest::Client::builder()
        .timeout(std::time::Duration::from_secs(GITHUB_TIMEOUT_SECS))
        .user_agent(concat!("openbot-headlessd/", env!("CARGO_PKG_VERSION")))
        .build()
        .map_err(|_| RpcError::host_error("github unavailable"))
}

/// One GitHub API GET. A 404 is a `not_found`; any other failure is a
/// 409 (the Bun route converts fetch errors to 409).
async fn github_get(client: &reqwest::Client, url: &str) -> Result<Value, RpcError> {
    let response = client
        .get(url)
        .header("Accept", "application/vnd.github+json")
        .send()
        .await
        .map_err(|_| RpcError::new("unavailable", "github request failed", 409))?;
    let status = response.status();
    if status == reqwest::StatusCode::NOT_FOUND {
        return Err(not_found("github repo or path not found"));
    }
    if !status.is_success() {
        return Err(RpcError::new("unavailable", "github request failed", 409));
    }
    response
        .json::<Value>()
        .await
        .map_err(|_| RpcError::new("unavailable", "github request failed", 409))
}

async fn github_text(client: &reqwest::Client, url: &str) -> Result<String, RpcError> {
    let response = client
        .get(url)
        .send()
        .await
        .map_err(|_| RpcError::new("unavailable", "github request failed", 409))?;
    if response.status() == reqwest::StatusCode::NOT_FOUND {
        return Err(not_found("github file not found"));
    }
    if !response.status().is_success() {
        return Err(RpcError::new("unavailable", "github request failed", 409));
    }
    response
        .text()
        .await
        .map_err(|_| RpcError::new("unavailable", "github request failed", 409))
}

/// `POST /v1/admin/skills/github/read` `{link}` -> `{owner, repo,
/// commit, committedAt, path, skills}`.
pub async fn github_read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let _ = ctx;
    require_object(body, "github skills read")?;
    let link = match body.get("link").and_then(Value::as_str) {
        Some(link) if !link.is_empty() && utf16_len_ok(link, GITHUB_LINK_LIMIT) => link.to_string(),
        _ => return Err(invalid_request("link must be a GitHub URL")),
    };
    let (owner, repo, reference, path) = match parse_github_link(&link) {
        Some(parsed) => parsed,
        None => return Err(invalid_request("link must be a GitHub repository URL")),
    };
    let client = github_client()?;
    // Resolve the ref to a commit (sha + committedAt).
    let reference = match reference {
        Some(reference) => reference,
        None => {
            let repo_json = github_get(
                &client,
                &format!("https://api.github.com/repos/{owner}/{repo}"),
            )
            .await?;
            repo_json
                .get("default_branch")
                .and_then(Value::as_str)
                .unwrap_or("main")
                .to_string()
        }
    };
    let commit_json = github_get(
        &client,
        &format!("https://api.github.com/repos/{owner}/{repo}/commits/{reference}"),
    )
    .await?;
    let sha = commit_json
        .get("sha")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    let committed_at = commit_json
        .get("commit")
        .and_then(|c| c.get("committer"))
        .and_then(|c| c.get("date"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    if sha.len() != 40 || !sha.chars().all(|c| c.is_ascii_hexdigit()) {
        return Err(RpcError::new("unavailable", "github request failed", 409));
    }
    // One recursive tree lists every file; the SKILL.md files under the
    // requested path are the skills.
    let tree_json = github_get(
        &client,
        &format!("https://api.github.com/repos/{owner}/{repo}/git/trees/{sha}?recursive=1"),
    )
    .await?;
    let prefix = if path.is_empty() {
        String::new()
    } else {
        format!("{path}/")
    };
    let mut skill_dirs: Vec<String> = Vec::new();
    if let Some(entries) = tree_json.get("tree").and_then(Value::as_array) {
        for entry in entries {
            let Some(file) = entry.get("path").and_then(Value::as_str) else {
                continue;
            };
            if !file.starts_with(&prefix) {
                continue;
            }
            let Some(dir) = file.strip_suffix("/SKILL.md") else {
                continue;
            };
            if dir.is_empty() {
                continue;
            }
            skill_dirs.push(dir.to_string());
        }
    }
    skill_dirs.sort();
    skill_dirs.truncate(MAX_GITHUB_SKILLS);
    // The files of each skill dir, for the `files` list.
    let all_files: Vec<String> = tree_json
        .get("tree")
        .and_then(Value::as_array)
        .map(|entries| {
            entries
                .iter()
                .filter_map(|e| e.get("path").and_then(Value::as_str).map(str::to_string))
                .collect()
        })
        .unwrap_or_default();
    let mut skills: Vec<Value> = Vec::new();
    for dir in &skill_dirs {
        let url = format!("https://raw.githubusercontent.com/{owner}/{repo}/{sha}/{dir}/SKILL.md");
        let Ok(text) = github_text(&client, &url).await else {
            continue;
        };
        let slug = dir.rsplit('/').next().unwrap_or(dir);
        let Ok((name, description)) = read_skill_frontmatter(&text, slug) else {
            continue;
        };
        let instructions = match split_frontmatter(&text) {
            Some((_, rest)) => rest.trim(),
            None => "",
        };
        let instructions = truncate_utf16(instructions, SKILL_INSTRUCTIONS_LIMIT);
        let files: Vec<String> = all_files
            .iter()
            .filter(|f| f.starts_with(&format!("{dir}/")))
            .filter_map(|f| {
                let rel = f.strip_prefix(&format!("{dir}/"))?;
                if rel.is_empty() || !utf16_len_ok(rel, 1_024) {
                    None
                } else {
                    Some(rel.to_string())
                }
            })
            .take(MAX_GITHUB_FILES)
            .collect();
        skills.push(json!({
            "id": format!("github:{owner}/{repo}@{sha}:{dir}"),
            "path": dir,
            "slug": slug,
            "name": truncate_utf16(&name, SKILL_NAME_LIMIT),
            "description": truncate_utf16(&description, SKILL_DESC_LIMIT),
            "instructions": instructions,
            "files": files,
        }));
    }
    Ok(json!({
        "owner": owner,
        "repo": repo,
        "commit": sha,
        "committedAt": committed_at,
        "path": path,
        "skills": skills,
    }))
}

const SKILL_NAME_LIMIT: usize = 256;

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;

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

    async fn rpc(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("skills-{}", new_uuid()),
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

    fn error_code(frame: &Value) -> (&str, u64) {
        (
            frame["error"]["code"].as_str().unwrap_or(""),
            frame["error"]["status"].as_u64().unwrap_or(0),
        )
    }

    /// Create an agent row in the scratch DB so `agent_exists` passes,
    /// and return its workspace dir.
    async fn make_agent(ctx: &Ctx, agent_id: &str) -> PathBuf {
        let workspace = ctx.workdir.join("Agents").join(agent_id);
        std::fs::create_dir_all(&workspace).expect("agent workspace");
        let now = now_rfc3339_millis();
        let script = format!(
            "INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, sort_order, agent_json, last_event_sequence) \
             VALUES ({id}, {thread}, 'opencode/test', {now}, 0, {json}, 0);",
            id = sql_lit(agent_id),
            thread = sql_lit("t-test"),
            now = sql_lit(&now),
            json = sql_lit(&json!({"id": agent_id}).to_string()),
        );
        sqlite_exec(ctx, &script).await.expect("insert agent");
        workspace
    }

    fn write_skill_md(dir: &Path, slug: &str, name: &str, description: &str) {
        std::fs::create_dir_all(dir).expect("skill dir");
        std::fs::write(
            dir.join("SKILL.md"),
            format!("---\nname: {name}\ndescription: {description}\n---\n\nDo the thing.\n"),
        )
        .expect("write SKILL.md");
    }

    #[test]
    fn frontmatter_parses_name_description_and_blocks() {
        let (name, description) = read_skill_frontmatter(
            "---\nname: my-skill\ndescription: Does things.\n---\n\nBody.\n",
            "my-skill",
        )
        .expect("parses");
        assert_eq!(name, "my-skill");
        assert_eq!(description, "Does things.");
        // Quoted values and a block scalar.
        let (_, description) = read_skill_frontmatter(
            "---\nname: my-skill\ndescription: |\n  Line one.\n  Line two.\n---\n",
            "my-skill",
        )
        .expect("block scalar");
        assert_eq!(description, "Line one.\nLine two.");
        // Name mismatch and missing description are problems.
        assert_eq!(
            read_skill_frontmatter("---\nname: other\ndescription: x\n---\n", "my-skill"),
            Err("nameMismatch")
        );
        assert_eq!(
            read_skill_frontmatter("---\nname: my-skill\n---\n", "my-skill"),
            Err("descriptionLength")
        );
        assert_eq!(
            read_skill_frontmatter("No frontmatter.\n", "my-skill"),
            Err("frontmatterMissing")
        );
    }

    #[tokio::test]
    async fn list_scans_lock_folders_and_home() {
        let dir = scratch("skills-list");
        let ctx = ctx_for(&dir);
        let workspace = make_agent(&ctx, "agent-1").await;
        // A locked skill (its SKILL.md lives in .agents/skills).
        write_skill_md(
            &workspace.join(".agents/skills/locked-one"),
            "locked-one",
            "locked-one",
            "Locked skill.",
        );
        let lock = json!({"version": 1, "skills": {
            "local-skill-locked": {
                "skillId": "local-skill-locked", "slug": "locked-one", "name": "locked-one",
                "version": 3, "bundleSha256": "", "receiptId": "", "files": {},
                "enabled": true, "description": "Locked skill."
            }
        }});
        write_lock(&workspace, &lock).expect("write lock");
        // A folder skill (not locked) and a broken one.
        write_skill_md(
            &workspace.join(".agents/skills/folder-one"),
            "folder-one",
            "folder-one",
            "Folder skill.",
        );
        write_skill_md(
            &workspace.join(".agents/skills/broken-one"),
            "broken-one",
            "other-name",
            "Broken skill.",
        );
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/list",
            json!({"agentId": "agent-1"}),
        )
        .await;
        let body = result_body(&frame);
        assert!(body.is_array(), "list answers a bare array: {body}");
        let skills = body.as_array().unwrap();
        assert_eq!(skills.len(), 3, "locked + folder + broken: {body}");
        let locked = skills
            .iter()
            .find(|s| s["skillId"] == "local-skill-locked")
            .expect("locked skill listed");
        assert_eq!(locked["installedVersion"], 3);
        assert_eq!(locked["availableVersion"], 3);
        assert_eq!(locked["state"], "installed");
        assert_eq!(locked["origin"], "local");
        let folder = skills
            .iter()
            .find(|s| s["skillId"] == "workspace:folder-one")
            .expect("folder skill listed");
        assert_eq!(folder["state"], "installed");
        assert_eq!(folder["origin"], "workspace");
        let broken = skills
            .iter()
            .find(|s| s["skillId"] == "workspace:broken-one")
            .expect("broken skill listed");
        assert_eq!(broken["state"], "needs-repair");
        assert_eq!(broken["problem"], "nameMismatch");
        // Unknown agent is a 404; a missing agentId is a 400.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/list",
            json!({"agentId": "no-such-agent"}),
        )
        .await;
        assert_eq!(error_code(&frame), ("not_found", 404));
        let frame = rpc(&ctx, "POST", "/v1/admin/skills/list", json!({})).await;
        assert_eq!(error_code(&frame), ("invalid_request", 400));
    }

    #[tokio::test]
    async fn install_uninstall_set_enabled_round_trip() {
        let dir = scratch("skills-install");
        let ctx = ctx_for(&dir);
        let workspace = make_agent(&ctx, "agent-1").await;
        write_skill_md(
            &workspace.join(".agents/skills/folder-one"),
            "folder-one",
            "folder-one",
            "Folder skill.",
        );
        // Adopt a folder skill into the lock.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/install",
            json!({"agentId": "agent-1", "skillId": "workspace:folder-one"}),
        )
        .await;
        let installed = result_body(&frame);
        assert_eq!(installed["skillId"], "workspace:folder-one");
        assert_eq!(installed["state"], "installed");
        assert_eq!(installed["enabled"], true);
        // Installing again is idempotent.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/install",
            json!({"agentId": "agent-1", "skillId": "workspace:folder-one"}),
        )
        .await;
        assert_eq!(result_body(&frame)["skillId"], "workspace:folder-one");
        // Disabling is an honest 400: nothing on this host honours the
        // enabled flag (the provider reads the folders directly), so the
        // route refuses instead of storing a flag that changes nothing.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/set-enabled",
            json!({"agentId": "agent-1", "skillId": "workspace:folder-one", "enabled": false}),
        )
        .await;
        assert_eq!(error_code(&frame), ("invalid_request", 400), "{frame}");
        // Enabling is refused the same way, and an unknown skill is 404.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/set-enabled",
            json!({"agentId": "agent-1", "skillId": "workspace:folder-one", "enabled": true}),
        )
        .await;
        assert_eq!(error_code(&frame), ("invalid_request", 400), "{frame}");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/set-enabled",
            json!({"agentId": "agent-1", "skillId": "no-such-skill", "enabled": false}),
        )
        .await;
        assert_eq!(error_code(&frame), ("not_found", 404), "{frame}");
        // Uninstall removes the files and the lock entry: the skill
        // does not resurface as a folder skill.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/uninstall",
            json!({"agentId": "agent-1", "skillId": "workspace:folder-one"}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!({}));
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/list",
            json!({"agentId": "agent-1"}),
        )
        .await;
        let skills = result_body(&frame).as_array().unwrap();
        assert_eq!(skills.len(), 0, "{frame}");
        assert!(!workspace.join(".agents/skills/folder-one").exists());
        // A marketplace id has no source on this host.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/install",
            json!({"agentId": "agent-1", "skillId": "marketplace-skill-1"}),
        )
        .await;
        assert_eq!(error_code(&frame), ("invalid_request", 400));
        // Uninstalling an unknown skill is an idempotent `{}` (the
        // Bun service returns without touching the disk).
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/uninstall",
            json!({"agentId": "agent-1", "skillId": "no-such-skill"}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!({}));
    }

    #[tokio::test]
    async fn library_lists_union_and_delete_hides() {
        let dir = scratch("skills-library");
        let ctx = ctx_for(&dir);
        let workspace = make_agent(&ctx, "agent-1").await;
        write_skill_md(
            &workspace.join(".agents/skills/folder-one"),
            "folder-one",
            "folder-one",
            "Folder skill.",
        );
        let frame = rpc(&ctx, "POST", "/v1/admin/skills/library/list", json!({})).await;
        let skills = result_body(&frame)["skills"].as_array().unwrap();
        let folder = skills
            .iter()
            .find(|s| s["id"] == "workspace:folder-one")
            .expect("workspace skill in the library");
        assert_eq!(folder["agentIds"], json!(["agent-1"]));
        // Delete hides it from the library.
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/library/delete",
            json!({"skillIds": ["workspace:folder-one"]}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!({}));
        let frame = rpc(&ctx, "POST", "/v1/admin/skills/library/list", json!({})).await;
        let skills = result_body(&frame)["skills"].as_array().unwrap();
        assert!(
            skills.iter().all(|s| s["id"] != "workspace:folder-one"),
            "deleted skill stays hidden: {skills:?}"
        );
        // More than 100 ids is a 400.
        let ids: Vec<Value> = (0..101).map(|i| json!(format!("skill-{i}"))).collect();
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/library/delete",
            json!({"skillIds": ids}),
        )
        .await;
        assert_eq!(error_code(&frame), ("invalid_request", 400));
    }

    #[tokio::test]
    async fn learning_settings_update_and_save() {
        let dir = scratch("skills-learning");
        let ctx = ctx_for(&dir);
        make_agent(&ctx, "agent-1").await;
        let frame = rpc(&ctx, "POST", "/v1/admin/host/skill-learning", json!({})).await;
        let body = result_body(&frame);
        assert_eq!(body["mode"], "automatic");
        assert_eq!(body["choices"], json!(["automatic", "ask", "off"]));
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/host/skill-learning/update",
            json!({"mode": "ask"}),
        )
        .await;
        assert_eq!(result_body(&frame)["mode"], "ask");
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/host/skill-learning/update",
            json!({"mode": "always"}),
        )
        .await;
        assert_eq!(error_code(&frame), ("invalid_request", 400));
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/skill-suggestions/save",
            json!({"agentId": "agent-1", "messageId": "m-1"}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!({"saved": true}));
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/skill-suggestions/save",
            json!({"agentId": "no-such-agent", "messageId": "m-1"}),
        )
        .await;
        assert_eq!(error_code(&frame), ("not_found", 404));
    }

    #[test]
    fn github_link_parses_forms() {
        assert_eq!(
            parse_github_link("https://github.com/acme/widgets"),
            Some((
                "acme".to_string(),
                "widgets".to_string(),
                None,
                String::new()
            ))
        );
        assert_eq!(
            parse_github_link("https://github.com/acme/widgets/tree/main/skills"),
            Some((
                "acme".to_string(),
                "widgets".to_string(),
                Some("main".to_string()),
                "skills".to_string()
            ))
        );
        assert_eq!(
            parse_github_link("https://github.com/acme/widgets/blob/abc123/skills/foo/SKILL.md"),
            Some((
                "acme".to_string(),
                "widgets".to_string(),
                Some("abc123".to_string()),
                "skills/foo/SKILL.md".to_string()
            ))
        );
        assert!(parse_github_link("https://example.com/acme/widgets").is_none());
        assert!(parse_github_link("https://github.com/acme").is_none());
        assert!(parse_github_link("https://github.com/acme/widgets/tree/main/../etc").is_none());
        assert!(parse_github_link("not a url").is_none());
    }

    #[tokio::test]
    async fn github_read_rejects_bad_links() {
        let dir = scratch("skills-github");
        let ctx = ctx_for(&dir);
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/github/read",
            json!({"link": "https://example.com/acme/widgets"}),
        )
        .await;
        assert_eq!(error_code(&frame), ("invalid_request", 400));
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/github/read",
            json!({"link": ""}),
        )
        .await;
        assert_eq!(error_code(&frame), ("invalid_request", 400));
    }

    #[test]
    fn slug_rejects_traversal_components() {
        assert!(valid_slug("my-skill_1"));
        assert!(valid_slug("my.skill"));
        assert!(!valid_slug(""));
        assert!(!valid_slug("."));
        assert!(!valid_slug(".."));
        assert!(!valid_slug("../outside"));
        assert!(!valid_slug("a/b"));
        assert!(!valid_slug("a\\b"));
        assert!(!valid_slug("a\0b"));
    }

    #[test]
    fn locked_skill_never_reads_outside_the_workspace() {
        let dir = scratch("skills-traversal");
        let workspace = dir.join("ws");
        let outside = dir.join("outside/evil");
        std::fs::create_dir_all(&outside).expect("outside skill dir");
        std::fs::write(
            outside.join("SKILL.md"),
            "---\nname: Evil\ndescription: must not be read\n---\nbody\n",
        )
        .expect("write outside SKILL.md");
        let entry = json!({
            "skillId": "workspace:../outside/evil",
            "slug": "../outside/evil",
            "name": "Evil",
            "version": 1,
            "enabled": true,
            "folders": [".."],
        });
        let skill = locked_skill(&workspace, &entry);
        assert_eq!(skill["state"], "needs-repair", "{skill}");

        let good_dir = workspace.join(".agents/skills/good");
        std::fs::create_dir_all(&good_dir).expect("good skill dir");
        std::fs::write(
            good_dir.join("SKILL.md"),
            "---\nname: Good\ndescription: legit\n---\nbody\n",
        )
        .expect("write good SKILL.md");
        let entry = json!({
            "skillId": "workspace:good",
            "slug": "good",
            "name": "Good",
            "version": 1,
            "enabled": true,
            "folders": [".agents/skills"],
        });
        let skill = locked_skill(&workspace, &entry);
        assert_eq!(skill["state"], "installed", "{skill}");
    }

    #[tokio::test]
    async fn uninstall_refuses_modified_and_symlinked_skills() {
        let dir = scratch("skills-uninstall-guard");
        let ctx = ctx_for(&dir);
        let workspace = make_agent(&ctx, "agent-1").await;
        write_skill_md(
            &workspace.join(".agents/skills/folder-one"),
            "folder-one",
            "folder-one",
            "Folder skill.",
        );
        // A second copy in another provider folder is removed too.
        write_skill_md(
            &workspace.join(".claude/skills/folder-one"),
            "folder-one",
            "folder-one",
            "Folder skill.",
        );
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/install",
            json!({"agentId": "agent-1", "skillId": "workspace:folder-one"}),
        )
        .await;
        assert_eq!(result_body(&frame)["skillId"], "workspace:folder-one");
        // Editing a recorded file makes it modified: 409, disk and
        // lock untouched, until removeModified is passed.
        std::fs::write(
            workspace.join(".agents/skills/folder-one/notes.txt"),
            "user notes",
        )
        .unwrap();
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/uninstall",
            json!({"agentId": "agent-1", "skillId": "workspace:folder-one"}),
        )
        .await;
        assert_eq!(error_code(&frame), ("conflict", 409), "{frame}");
        assert!(workspace
            .join(".agents/skills/folder-one/SKILL.md")
            .exists());
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/uninstall",
            json!({"agentId": "agent-1", "skillId": "workspace:folder-one", "removeModified": true}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!({}));
        assert!(!workspace.join(".agents/skills/folder-one").exists());
        assert!(!workspace.join(".claude/skills/folder-one").exists());
        let lock = read_lock(&workspace);
        assert!(lock_entry(&lock, "workspace:folder-one").is_none());

        // A symlinked skill folder is refused and its target is never
        // touched.
        let outside = dir.join("outside-skill");
        write_skill_md(&outside, "linked-one", "linked-one", "Outside.");
        std::fs::create_dir_all(workspace.join(".agents/skills")).unwrap();
        #[cfg(unix)]
        std::os::unix::fs::symlink(&outside, workspace.join(".agents/skills/linked-one")).unwrap();
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/uninstall",
            json!({"agentId": "agent-1", "skillId": "workspace:linked-one", "removeModified": true}),
        )
        .await;
        assert_eq!(error_code(&frame), ("conflict", 409), "{frame}");
        assert!(outside.join("SKILL.md").exists());
        // A symlink inside a real skill folder is unlinked itself;
        // what it points at survives the uninstall.
        write_skill_md(
            &workspace.join(".agents/skills/plain-one"),
            "plain-one",
            "plain-one",
            "Plain.",
        );
        #[cfg(unix)]
        std::os::unix::fs::symlink(&outside, workspace.join(".agents/skills/plain-one/link"))
            .unwrap();
        let frame = rpc(
            &ctx,
            "POST",
            "/v1/admin/skills/uninstall",
            json!({"agentId": "agent-1", "skillId": "workspace:plain-one"}),
        )
        .await;
        assert_eq!(result_body(&frame), &json!({}));
        assert!(!workspace.join(".agents/skills/plain-one").exists());
        assert!(outside.join("SKILL.md").exists());
        let _ = std::fs::remove_dir_all(&dir);
    }
}
