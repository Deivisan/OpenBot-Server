//! Server audit log — `server-audit-v1` (`POST /v1/admin/host/audit`).
//!
//! Wire shapes follow `packages/contracts/src/team-protocol/server-audit-v1.ts`
//! and the IPC mirror (`ipc-server-audit.ts`): one POST admin route answering
//! `{entries: [{id, at, actor: {id, name} | null, change}]}` (newest first,
//! at most 500). The desktop keeps the log in a JSON preference file
//! (`openbot-server-audit-v1.json`); this host keeps it in a SQLite table
//! (`server_audit_entries` in `openbot.db`, created lazily), which is the
//! store the host-admin design assigns to this lane.
//!
//! The only producer on this host is `agent_access::set`: a saved change to
//! `everyone`/`roles` records the `role-created` / `role-renamed` /
//! `role-deleted` / `role-member` / `agent-level` changes the desktop's
//! `agentAccessAuditChanges` derives from a before/after diff (same order:
//! named, members, levels, deleted; the `everyone` unlisted level is
//! `manage`, a role's unlisted level is `none`). This host has no team
//! membership mutations, so `member-joined` / `member-removed` /
//! `member-role` can never be recorded here — the read route answers what
//! was actually recorded, and those kinds simply never appear. Entries are
//! recorded with `actor: null`: the caller is the paired owner and the host
//! holds no member identity for it.
//!
//! Recording is best-effort and never fails a mutation: a database failure
//! is logged generically and the mutation still succeeds. Reading is
//! equally forgiving — a missing table or an unreadable log answers
//! `{entries: []}`, like the desktop store starting empty when its file
//! does not decode. Rows that fail validation on read are skipped, never
//! served.
//!
//! Declared as a submodule of `rpc` (see the `#[path]` on the
//! `mod server_audit` in rpc.rs) so it can reuse the dispatch helpers
//! (`Ctx`, `RpcError`, `invalid_request`, `is_identifier`, `utf16_len_ok`,
//! `sql_lit`, `sqlite_json_rows`, `sqlite_exec`, `new_uuid`).

use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};
use std::collections::HashMap;

/// Codec bounds: `list(entry, 500)`, `string(200)` on names,
/// `string(40)` on `at`, `kind` at most 64 chars.
const ENTRY_LIMIT: usize = 500;
const NAME_LIMIT: usize = 200;
const TIME_LIMIT: usize = 40;
const KIND_LIMIT: usize = 64;

/// Levels the `agent-level` change accepts.
const LEVELS: [&str; 4] = ["none", "view", "chat", "manage"];
/// Roles the member changes accept.
const MEMBER_ROLES: [&str; 2] = ["admin", "member"];

const SCHEMA_SQL: &str = "\
    CREATE TABLE IF NOT EXISTS server_audit_entries (\
    seq INTEGER PRIMARY KEY AUTOINCREMENT, \
    id TEXT NOT NULL UNIQUE, \
    at TEXT NOT NULL, \
    actor_json TEXT, \
    change_json TEXT NOT NULL\
    );";

/// The agent-access state a diff compares: the saved `everyone` levels and
/// roles, as stored (validated values only, no listed-agent filter).
pub struct AgentAccessState {
    pub everyone: serde_json::Map<String, Value>,
    pub roles: Vec<Value>,
}

/// `{id, name}` with the name cut to the codec bound (JS string length:
/// UTF-16 units), mirroring the desktop's `serverAuditText`.
fn audit_name(id: &str, name: &str) -> Value {
    let mut cut = String::new();
    for character in name.chars() {
        if cut.chars().map(char::len_utf16).sum::<usize>() + character.len_utf16() > NAME_LIMIT {
            break;
        }
        cut.push(character);
    }
    json!({"id": id, "name": cut})
}

/// A `{id, name}` from a role object, or `None` when it does not parse.
fn role_name(role: &Value) -> Option<(String, String)> {
    let object = role.as_object()?;
    let id = object.get("id")?.as_str().filter(|id| is_identifier(id))?;
    let name = object.get("name")?.as_str()?;
    Some((id.to_string(), name.to_string()))
}

/// The validated `everyone`/role-`agents` levels of one side of the diff.
fn levels_of(map: &serde_json::Map<String, Value>) -> HashMap<String, String> {
    map.iter()
        .filter_map(|(agent_id, level)| {
            level
                .as_str()
                .filter(|level| LEVELS.contains(level))
                .map(|level| (agent_id.clone(), level.to_string()))
        })
        .collect()
}

/// The `agent-level` changes between two level maps (`role` is `null` for
/// `everyone`); an agent missing from a map holds `unlisted`.
fn level_changes(
    role: Option<Value>,
    from: &HashMap<String, String>,
    to: &HashMap<String, String>,
    unlisted: &str,
    agent_name: &dyn Fn(&str) -> String,
) -> Vec<Value> {
    let mut ids: Vec<&String> = from.keys().chain(to.keys()).collect();
    ids.sort();
    ids.dedup();
    ids.into_iter()
        .filter_map(|agent_id| {
            let old = from.get(agent_id).map(String::as_str).unwrap_or(unlisted);
            let new = to.get(agent_id).map(String::as_str).unwrap_or(unlisted);
            if old == new {
                return None;
            }
            Some(json!({
                "kind": "agent-level",
                "role": role,
                "agent": audit_name(agent_id, &agent_name(agent_id)),
                "from": old,
                "to": new,
            }))
        })
        .collect()
}

/// The agent-access changes between two saved states, in the desktop's
/// order: named (created/renamed), members, levels, deleted. Member ids
/// have no directory on this host, so a member's name is its id.
pub fn agent_access_changes(
    before: &AgentAccessState,
    after: &AgentAccessState,
    agent_name: &dyn Fn(&str) -> String,
) -> Vec<Value> {
    let mut named = Vec::new();
    let mut members = Vec::new();
    let mut levels = level_changes(
        None,
        &levels_of(&before.everyone),
        &levels_of(&after.everyone),
        "manage",
        agent_name,
    );
    let previous: HashMap<String, &Value> = before
        .roles
        .iter()
        .filter_map(|role| {
            role.get("id")
                .and_then(Value::as_str)
                .map(|id| (id.to_string(), role))
        })
        .collect();
    let mut next_ids = std::collections::HashSet::new();
    for role in &after.roles {
        let Some((role_id, role_name_text)) = role_name(role) else {
            continue;
        };
        next_ids.insert(role_id.clone());
        let name = audit_name(&role_id, &role_name_text);
        let old = previous.get(&role_id);
        match old {
            None => named.push(json!({"kind": "role-created", "role": name})),
            Some(old_role) => {
                if let Some((_, old_name)) = role_name(old_role) {
                    if old_name != role_name_text {
                        named.push(json!({
                            "kind": "role-renamed",
                            "roleId": role_id,
                            "from": old_name,
                            "to": role_name_text,
                        }));
                    }
                }
            }
        }
        let old_members: std::collections::HashSet<&str> = old
            .and_then(|old_role| old_role.get("memberIds").and_then(Value::as_array))
            .map(|list| {
                list.iter()
                    .filter_map(|id| id.as_str())
                    .collect::<std::collections::HashSet<&str>>()
            })
            .unwrap_or_default();
        let new_members: std::collections::HashSet<&str> = role
            .get("memberIds")
            .and_then(Value::as_array)
            .map(|list| {
                list.iter()
                    .filter_map(|id| id.as_str())
                    .collect::<std::collections::HashSet<&str>>()
            })
            .unwrap_or_default();
        let mut added: Vec<&&str> = new_members.difference(&old_members).collect();
        added.sort();
        for id in added {
            members.push(json!({
                "kind": "role-member",
                "role": name,
                "member": audit_name(id, id),
                "added": true,
            }));
        }
        let mut removed: Vec<&&str> = old_members.difference(&new_members).collect();
        removed.sort();
        for id in removed {
            members.push(json!({
                "kind": "role-member",
                "role": name,
                "member": audit_name(id, id),
                "added": false,
            }));
        }
        let old_agents = old
            .and_then(|old_role| old_role.get("agents").and_then(Value::as_object))
            .cloned()
            .unwrap_or_default();
        let new_agents = role
            .get("agents")
            .and_then(Value::as_object)
            .cloned()
            .unwrap_or_default();
        levels.extend(level_changes(
            Some(name),
            &levels_of(&old_agents),
            &levels_of(&new_agents),
            "none",
            agent_name,
        ));
    }
    let mut deleted: Vec<Value> = before
        .roles
        .iter()
        .filter_map(|role| {
            let (role_id, role_name_text) = role_name(role)?;
            if next_ids.contains(&role_id) {
                return None;
            }
            Some(json!({"kind": "role-deleted", "role": audit_name(&role_id, &role_name_text)}))
        })
        .collect();
    let mut changes = named;
    changes.append(&mut members);
    changes.append(&mut levels);
    changes.append(&mut deleted);
    changes
}

/// Append `changes` to the log (one transaction, pruned to the newest
/// `ENTRY_LIMIT`). Best-effort: a database failure is logged generically
/// and never fails the caller.
pub async fn record(ctx: &Ctx, changes: &[Value]) {
    if changes.is_empty() {
        return;
    }
    let now = chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Millis, true);
    let mut script = String::from("BEGIN IMMEDIATE;\n");
    script.push_str(SCHEMA_SQL);
    script.push('\n');
    for change in changes {
        let Ok(change_json) = serde_json::to_string(change) else {
            continue;
        };
        script.push_str(&format!(
            "INSERT INTO server_audit_entries (id, at, actor_json, change_json) VALUES ({}, {}, NULL, {});\n",
            sql_lit(&new_uuid()),
            sql_lit(&now),
            sql_lit(&change_json),
        ));
    }
    script.push_str(&format!(
        "DELETE FROM server_audit_entries WHERE seq NOT IN \
         (SELECT seq FROM server_audit_entries ORDER BY seq DESC LIMIT {ENTRY_LIMIT});\n",
    ));
    script.push_str("COMMIT;\n");
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("server_audit: record failed");
    }
}

/// A `{id, name}` from a stored value, or `None` when it does not parse.
fn valid_name(value: &Value) -> Option<(String, String)> {
    let object = value.as_object()?;
    let id = object.get("id")?.as_str().filter(|id| is_identifier(id))?;
    let name = object
        .get("name")?
        .as_str()
        .filter(|name| utf16_len_ok(name, NAME_LIMIT))?;
    Some((id.to_string(), name.to_string()))
}

/// One stored change, decoded like the contract's `change` decoder:
/// a known kind validates strictly (a bad payload drops the row), an
/// unknown kind answers `{kind}` only.
fn decode_change(value: &Value) -> Option<Value> {
    let object = value.as_object()?;
    let kind = object
        .get("kind")?
        .as_str()
        .filter(|kind| !kind.is_empty() && utf16_len_ok(kind, KIND_LIMIT))?;
    let name = |key: &str| {
        object
            .get(key)
            .and_then(valid_name)
            .map(|(id, name)| audit_name(&id, &name))
    };
    let member_role = |key: &str| {
        object
            .get(key)
            .and_then(Value::as_str)
            .filter(|role| MEMBER_ROLES.contains(role))
    };
    let level = |key: &str| {
        object
            .get(key)
            .and_then(Value::as_str)
            .filter(|level| LEVELS.contains(level))
    };
    match kind {
        "member-joined" => {
            let member = name("member")?;
            let role = member_role("role")?;
            Some(json!({"kind": kind, "member": member, "role": role}))
        }
        "member-removed" => {
            let member = name("member")?;
            Some(json!({"kind": kind, "member": member}))
        }
        "member-role" => {
            let member = name("member")?;
            let from = member_role("from")?;
            let to = member_role("to")?;
            Some(json!({"kind": kind, "member": member, "from": from, "to": to}))
        }
        "role-created" | "role-deleted" => {
            let role = name("role")?;
            Some(json!({"kind": kind, "role": role}))
        }
        "role-renamed" => {
            let role_id = object
                .get("roleId")?
                .as_str()
                .filter(|id| is_identifier(id))?;
            let from = object
                .get("from")?
                .as_str()
                .filter(|text| utf16_len_ok(text, NAME_LIMIT))?;
            let to = object
                .get("to")?
                .as_str()
                .filter(|text| utf16_len_ok(text, NAME_LIMIT))?;
            Some(json!({"kind": kind, "roleId": role_id, "from": from, "to": to}))
        }
        "role-member" => {
            let role = name("role")?;
            let member = name("member")?;
            let added = object.get("added")?.as_bool()?;
            Some(json!({"kind": kind, "role": role, "member": member, "added": added}))
        }
        "agent-level" => {
            let role = match object.get("role") {
                None | Some(Value::Null) => Value::Null,
                Some(role) => valid_name(role).map(|(id, name)| audit_name(&id, &name))?,
            };
            let agent = name("agent")?;
            let from = level("from")?;
            let to = level("to")?;
            Some(json!({"kind": kind, "role": role, "agent": agent, "from": from, "to": to}))
        }
        _ => Some(json!({"kind": kind})),
    }
}

/// One stored row decoded into a log entry, or `None` when it does not
/// parse (the desktop's `decodeEntries` drops such rows too).
fn decode_entry(row: &Value) -> Option<Value> {
    let id = row.get("id")?.as_str().filter(|id| is_identifier(id))?;
    let at = row
        .get("at")?
        .as_str()
        .filter(|at| utf16_len_ok(at, TIME_LIMIT))
        .filter(|at| chrono::DateTime::parse_from_rfc3339(at).is_ok())?;
    let actor = match row.get("actor_json") {
        None | Some(Value::Null) => Value::Null,
        Some(Value::String(text)) => {
            let parsed: Value = serde_json::from_str(text).ok()?;
            valid_name(&parsed).map(|(id, name)| audit_name(&id, &name))?
        }
        Some(_) => return None,
    };
    let change_text = row.get("change_json")?.as_str()?;
    let change: Value = serde_json::from_str(change_text).ok()?;
    let change = decode_change(&change)?;
    Some(json!({"id": id, "at": at, "actor": actor, "change": change}))
}

/// `POST /v1/admin/host/audit`: the audit log, newest first. A missing
/// table or an unreadable log answers an empty log (never a 500).
pub async fn read(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    // Codec `empty`: any JSON object (unknown keys are tolerated).
    if !body.is_object() {
        return Err(invalid_request("invalid server audit request"));
    }
    let rows = match sqlite_json_rows(
        ctx,
        "SELECT id, at, actor_json, change_json FROM server_audit_entries \
         ORDER BY seq DESC LIMIT 500;",
    )
    .await
    {
        Ok(rows) => rows,
        Err(_) => {
            eprintln!("server_audit: audit log unreadable; answering empty");
            return Ok(json!({"entries": []}));
        }
    };
    let entries: Vec<Value> = rows.iter().filter_map(decode_entry).collect();
    Ok(json!({"entries": entries}))
}

// ---------------------------------------------------------------------------
// Tests (no provider, no network, no agent spawned)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{new_uuid}"));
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
            "requestId": format!("server-audit-{}", new_uuid()),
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

    fn fixture_db(dir: &Path) {
        let status = std::process::Command::new("sqlite3")
            .arg(dir.join("openbot.db"))
            .arg(
                "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
                 model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
                 agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
                 INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x', \
                 '2026-01-01T00:00:00.000Z',0,'{\\\"id\\\":\\\"agent-1\\\",\\\"name\\\":\\\"One\\\"}',0);\
                 INSERT INTO projection_agents VALUES ('agent-2','t-2','opencode/x', \
                 '2026-01-01T00:00:00.000Z',1,'{\\\"id\\\":\\\"agent-2\\\",\\\"name\\\":\\\"Two\\\"}',0);",
            )
            .status()
            .expect("sqlite3");
        assert!(status.success(), "server audit fixture");
    }

    fn audit_entries(frame: &Value) -> Vec<Value> {
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");
        frame["result"]["body"]["entries"]
            .as_array()
            .expect("entries array")
            .clone()
    }

    /// A fresh host answers an empty log (no database, no table, no 500).
    #[tokio::test]
    async fn read_answers_an_empty_log_on_a_fresh_host() {
        let dir = scratch("server-audit-empty");
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(&ctx, "POST", "/v1/admin/host/audit", json!({})).await;
        assert_eq!(audit_entries(&frame), Vec::<Value>::new(), "{frame}");
    }

    /// The diff between two saved agent-access states, in the desktop's
    /// order: named, members, levels, deleted.
    #[test]
    fn access_changes_differs_before_and_after() {
        let before = AgentAccessState {
            everyone: serde_json::from_value(json!({"agent-1": "view"})).unwrap(),
            roles: vec![
                json!({"id": "role-1", "name": "Ops", "agents": {"agent-1": "chat"}, "memberIds": ["m1"]}),
                json!({"id": "role-2", "name": "Gone", "agents": {}, "memberIds": []}),
            ],
        };
        let after = AgentAccessState {
            everyone: serde_json::from_value(json!({"agent-1": "view", "agent-2": "chat"}))
                .unwrap(),
            roles: vec![
                json!({"id": "role-1", "name": "Ops 2", "agents": {"agent-1": "chat"}, "memberIds": []}),
            ],
        };
        let changes = agent_access_changes(&before, &after, &|id| id.to_string());
        let kinds: Vec<&str> = changes
            .iter()
            .map(|change| change["kind"].as_str().unwrap())
            .collect();
        assert_eq!(
            kinds,
            ["role-renamed", "role-member", "agent-level", "role-deleted"],
            "{changes:?}"
        );
        assert_eq!(changes[0]["from"], "Ops");
        assert_eq!(changes[0]["to"], "Ops 2");
        assert_eq!(changes[1]["added"], false);
        assert_eq!(changes[2]["agent"]["id"], "agent-2");
        assert_eq!(changes[2]["from"], "manage");
        assert_eq!(changes[2]["to"], "chat");
        assert_eq!(changes[3]["role"]["id"], "role-2");
    }

    /// An agent-access `set` records its changes; the read route serves
    /// them newest first, and a second `set` appends on top.
    #[tokio::test]
    async fn agent_access_set_records_and_read_serves_newest_first() {
        let dir = scratch("server-audit-set");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-access/set",
            json!({
                "revision": 0,
                "everyone": {"agent-2": "chat"},
                "roles": [{"id": "role-1", "name": "Ops", "agents": {"agent-1": "view"}, "memberIds": []}],
            }),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");

        let frame = rpc_frame(&ctx, "POST", "/v1/admin/host/audit", json!({})).await;
        let entries = audit_entries(&frame);
        let kinds: Vec<&str> = entries
            .iter()
            .map(|entry| entry["change"]["kind"].as_str().unwrap())
            .collect();
        assert_eq!(
            kinds,
            ["agent-level", "agent-level", "role-created"],
            "{entries:?}"
        );
        assert_eq!(entries[0]["change"]["agent"]["name"], "One", "{entries:?}");
        assert_eq!(entries[0]["change"]["from"], "none");
        assert_eq!(entries[0]["change"]["to"], "view");
        assert!(
            entries.iter().all(|entry| entry["actor"].is_null()),
            "{entries:?}"
        );

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-access/set",
            json!({
                "revision": 1,
                "everyone": {"agent-2": "view"},
                "roles": [{"id": "role-1", "name": "Ops 2", "agents": {}, "memberIds": []}],
            }),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "expected 200: {frame}");

        let frame = rpc_frame(&ctx, "POST", "/v1/admin/host/audit", json!({})).await;
        let entries = audit_entries(&frame);
        assert_eq!(entries.len(), 6, "{entries:?}");
        let kinds: Vec<&str> = entries
            .iter()
            .map(|entry| entry["change"]["kind"].as_str().unwrap())
            .collect();
        assert_eq!(
            kinds,
            [
                "agent-level",
                "agent-level",
                "role-renamed",
                "agent-level",
                "agent-level",
                "role-created",
            ],
            "{entries:?}"
        );
        assert_eq!(entries[2]["change"]["from"], "Ops");
        assert_eq!(entries[2]["change"]["to"], "Ops 2");
    }
}
