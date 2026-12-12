//! Agent memories (`agent-memories-v1`): the paged listing, the essential /
//! searchable selection state and the inclusion toggles.
//!
//! Wire shapes follow `packages/contracts/src/team-protocol/
//! agent-memories-v1.ts` (three POST routes, `AGENT_MEMORIES_PAGE_SIZE = 256`
//! and `AGENT_MEMORY_INCLUSION_BATCH_SIZE = 25`) and the semantics mirror the
//! Bun implementation (`src/main/team-api/route-agent-memories.ts`,
//! `src/backend/agent-memory-store.ts` and
//! `src/backend/agent-memory-selection.ts`):
//!
//! * `POST /v1/agent-memories/page` `{agentId, after?}` answers
//!   `{memories, nextCursor}`. The memories of the agent are ordered by
//!   `memory_id` ASC, filtered to `memory_id > after` and cut at 256 per
//!   page; `nextCursor` is the last id of the page only when something is
//!   left, otherwise `null`. Each item is exactly `id, agentId, text,
//!   origin, sourceTurnId, createdAt, updatedAt` — the codec has no `site`
//!   field and Bun strips it in `releasedMemory`, so the projection's `site`
//!   never crosses the wire here.
//! * `POST /v1/agent-memories/selection` `{agentId, after?}` answers
//!   `{agentId, selections, usedBytes, budgetBytes, nextCursor}` with at most
//!   256 selections ordered by `memoryId` ASC. The state lives in
//!   `agent_memory_selections`, the table the 0032 migration creates. This
//!   host writes the memory projection directly (no SQLite trigger inserts a
//!   selection row), so before reading the table is created when missing and
//!   every memory without a row is backfilled with the exact
//!   `initializeAgentMemorySelection` algorithm: manual memories first, then
//!   `updated_at` DESC and `memory_id` ASC; a memory becomes `essential`
//!   while the serialized block of the already selected memories plus this
//!   one stays within 8192 bytes, otherwise `searchable`; new rows keep
//!   `user_controlled = 0` and `revision = 0` (`ON CONFLICT` bumps the
//!   revision of rows the user has not pinned, like Bun). The backfill only
//!   runs while a row is missing, so its revision bumps never make the
//!   `expectedRevision` a client just read stale.
//! * `POST /v1/agent-memories/inclusion` `{agentId, changes[]}` is the
//!   optimistic-concurrency toggle: `essential` / `searchable` mark the row
//!   user controlled and bump its revision, `automatic` keeps the current
//!   inclusion and hands the row back to the automatic policy
//!   (`user_controlled = 0`). Every change must name a memory that has a
//!   selection row, its `expectedRevision` must be current, and the batch may
//!   not repeat a `memoryId`; any violation is a 400 `invalid_request` with
//!   nothing written, the status the Bun team API gives every
//!   `AgentMemorySelectionError`. After applying the batch the essential
//!   block is recomputed and a result over the 8192-byte budget is also a
//!   400, still with nothing written (all checks run before the single write
//!   transaction).
//! * `DELETE /v1/agents/{id}/memories` (the parent dispatch arm) clears every
//!   memory of the agent and removes the orphan selection rows left behind,
//!   then notifies `memories-changed`; 204.
//!
//! The budget serialization is `serializeEssentialMemories` from
//! `packages/contracts/src/agent-memory-context.ts`:
//! `<agent_memories count="N">\n` + a compact JSON array of
//! `{id, text, origin[, site]}` + `\n</agent_memories>`, measured in UTF-8
//! bytes (key order does not change the length).
//!
//! Module of the `openbot-features-a` crate; it reuses the dispatch helpers
//! and the shared `load_memories` wire projection.

use std::collections::HashSet;
use std::fmt::Write as _;

use openbot_core::threads::body_id;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// `AGENT_MEMORIES_PAGE_SIZE`.
const PAGE_SIZE: usize = 256;
/// `AGENT_MEMORY_INCLUSION_BATCH_SIZE`.
const INCLUSION_BATCH: usize = 25;
/// `AGENT_MEMORY_CONTEXT_BUDGET_BYTES`.
const BUDGET_BYTES: usize = 8192;

/// The 0032 migration's table, verbatim (the FTS table and triggers are Bun's
/// concern; this host only needs the selection rows).
const SELECTIONS_SCHEMA: &str = "CREATE TABLE IF NOT EXISTS agent_memory_selections (\n\
  memory_id TEXT PRIMARY KEY REFERENCES projection_agent_memories(memory_id) ON DELETE CASCADE,\n\
  inclusion TEXT NOT NULL DEFAULT 'searchable' CHECK(inclusion IN ('essential', 'searchable')),\n\
  user_controlled INTEGER NOT NULL DEFAULT 0 CHECK(user_controlled IN (0, 1)),\n\
  revision INTEGER NOT NULL DEFAULT 0 CHECK(revision >= 0));";

/// One `agent_memory_selections` row joined to the agent's memories.
struct Selection {
    memory_id: String,
    inclusion: String,
    user_controlled: bool,
    revision: i64,
}

/// One parsed `changes[]` entry of the inclusion route.
struct InclusionChange {
    memory_id: String,
    inclusion: String,
    expected_revision: i64,
}

/// Codec `nullable(identifier)` (`after`): absent/null -> `None`, a valid
/// identifier -> `Some`, anything else -> 400.
fn optional_after(body: &Value) -> Result<Option<String>, RpcError> {
    match body.get("after") {
        None | Some(Value::Null) => Ok(None),
        Some(Value::String(value)) if is_identifier(value) => Ok(Some(value.clone())),
        Some(_) => Err(invalid_request("after must be an identifier")),
    }
}

/// 404 `agent_not_found`, the answer every route of the codec gives for an
/// unknown agent (`listAgents().some(...)` in the Bun route).
async fn require_agent_exists(ctx: &Ctx, agent_id: &str) -> Result<(), RpcError> {
    if agent_exists(ctx, agent_id).await? {
        Ok(())
    } else {
        Err(RpcError::new("agent_not_found", "agent not found", 404))
    }
}

/// 400 `invalid_request`, the status the Bun team API gives every
/// `AgentMemorySelectionError` (a stale row, a revision mismatch, a duplicate
/// id or an over-budget essential set are all rejected requests, not HTTP
/// conflicts). Messages mirror the i18n source strings.
fn selection_changed() -> RpcError {
    invalid_request("The memory changed. Reload it and try again.")
}

fn essential_budget_exceeded() -> RpcError {
    invalid_request(
        "The essential memories exceed the prompt limit. Set an entry to search when needed, then try again.",
    )
}

/// One `{id, text, origin[, site]}` entry of the context block. `site` is
/// included only when non-empty, like `serializeEssentialMemories`.
fn context_entry(memory: &Value) -> Value {
    let mut entry = json!({
        "id": memory.get("id").cloned().unwrap_or(Value::Null),
        "text": memory.get("text").cloned().unwrap_or(Value::Null),
        "origin": memory.get("origin").cloned().unwrap_or(Value::Null),
    });
    if let Some(site) = memory
        .get("site")
        .and_then(Value::as_str)
        .filter(|site| !site.is_empty())
    {
        if let Some(map) = entry.as_object_mut() {
            map.insert("site".to_string(), json!(site));
        }
    }
    entry
}

/// UTF-8 byte length of the serialized essential-memory block.
fn block_bytes(entries: &[Value]) -> usize {
    format!(
        "<agent_memories count=\"{}\">\n{}\n</agent_memories>",
        entries.len(),
        Value::Array(entries.to_vec())
    )
    .len()
}

/// Selection rows of this agent (`JOIN projection_agent_memories` drops
/// orphan rows whose memory is gone, exactly like `listSelections`).
async fn load_selections(ctx: &Ctx, agent_id: &str) -> Result<Vec<Selection>, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT s.memory_id, s.inclusion, s.user_controlled, s.revision \
             FROM agent_memory_selections s \
             JOIN projection_agent_memories m ON m.memory_id = s.memory_id \
             WHERE m.agent_id = {} ORDER BY s.memory_id ASC;",
            sql_lit(agent_id)
        ),
    )
    .await?;
    Ok(rows
        .iter()
        .filter_map(|row| {
            let memory_id = row.get("memory_id").and_then(Value::as_str)?.to_string();
            let inclusion = match row.get("inclusion").and_then(Value::as_str) {
                Some("essential") => "essential".to_string(),
                _ => "searchable".to_string(),
            };
            Some(Selection {
                memory_id,
                inclusion,
                user_controlled: row
                    .get("user_controlled")
                    .and_then(Value::as_i64)
                    .unwrap_or(0)
                    == 1,
                revision: row.get("revision").and_then(Value::as_i64).unwrap_or(0),
            })
        })
        .collect())
}

fn selection_wire(selection: &Selection) -> Value {
    json!({
        "memoryId": selection.memory_id,
        "inclusion": selection.inclusion,
        "userControlled": selection.user_controlled,
        "revision": selection.revision,
    })
}

/// `initializeAgentMemorySelection`: give every memory of the agent a
/// selection row, deriving `essential` against the 8192-byte budget. Runs
/// only while at least one memory has no row, so later reads are stable.
async fn backfill_selections(ctx: &Ctx, agent_id: &str) -> Result<(), RpcError> {
    let missing = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT COUNT(*) AS missing FROM projection_agent_memories m \
             LEFT JOIN agent_memory_selections s ON s.memory_id = m.memory_id \
             WHERE m.agent_id = {} AND s.memory_id IS NULL;",
            sql_lit(agent_id)
        ),
    )
    .await?
    .first()
    .and_then(|row| row.get("missing"))
    .and_then(Value::as_i64)
    .unwrap_or(0);
    if missing == 0 {
        return Ok(());
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT m.memory_id, m.text, m.origin, s.inclusion, s.user_controlled \
             FROM projection_agent_memories m \
             LEFT JOIN agent_memory_selections s ON s.memory_id = m.memory_id \
             WHERE m.agent_id = {} \
             ORDER BY CASE m.origin WHEN 'manual' THEN 0 ELSE 1 END, \
             m.updated_at DESC, m.memory_id;",
            sql_lit(agent_id)
        ),
    )
    .await?;
    let mut selected: Vec<Value> = Vec::new();
    let mut script = String::from("BEGIN IMMEDIATE;\n");
    for row in &rows {
        let Some(id) = row.get("memory_id").and_then(Value::as_str) else {
            continue;
        };
        let text = row.get("text").and_then(Value::as_str).unwrap_or("");
        let origin = match row.get("origin").and_then(Value::as_str) {
            Some("automatic") => "automatic",
            _ => "manual",
        };
        let user_controlled = row
            .get("user_controlled")
            .and_then(Value::as_i64)
            .unwrap_or(0)
            == 1;
        let already_essential = row.get("inclusion").and_then(Value::as_str) == Some("essential");
        let memory = json!({"id": id, "text": text, "origin": origin});
        if user_controlled {
            // A user decision is kept and still counts against the budget.
            if already_essential {
                selected.push(memory);
            }
            continue;
        }
        let mut candidate = selected.clone();
        candidate.push(memory);
        let essential = block_bytes(&candidate) <= BUDGET_BYTES;
        if essential {
            selected.push(candidate.pop().unwrap_or(Value::Null));
        }
        let _ = writeln!(
            script,
            "INSERT INTO agent_memory_selections(memory_id, inclusion) VALUES ({}, {}) \
             ON CONFLICT(memory_id) DO UPDATE SET inclusion = excluded.inclusion, \
             revision = revision + 1 WHERE user_controlled = 0;",
            sql_lit(id),
            sql_lit(if essential { "essential" } else { "searchable" }),
        );
    }
    script.push_str("COMMIT;\n");
    sqlite_exec(ctx, &script)
        .await
        .map_err(|_| RpcError::host_error("cannot update the memory selection"))?;
    Ok(())
}

/// `usedBytes` of the current selection state: the serialized block of the
/// memories whose inclusion is `essential`. Like Bun's
/// `essentialMemoryBytes`, the wrapper counts even with no essential memory
/// (`<agent_memories count="0">\n[]\n</agent_memories>`, 47 bytes).
fn used_bytes(memories: &[Value], selections: &[Selection]) -> usize {
    let essential: HashSet<&str> = selections
        .iter()
        .filter(|selection| selection.inclusion == "essential")
        .map(|selection| selection.memory_id.as_str())
        .collect();
    let entries: Vec<Value> = memories
        .iter()
        .filter(|memory| {
            memory
                .get("id")
                .and_then(Value::as_str)
                .is_some_and(|id| essential.contains(id))
        })
        .map(context_entry)
        .collect();
    block_bytes(&entries)
}

/// `POST /v1/agent-memories/page` `{agentId, after?}` ->
/// `{memories, nextCursor}`.
pub async fn memory_page(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let after = optional_after(body)?;
    require_agent_exists(ctx, &agent_id).await?;
    if !threads::has_table(
        &threads::existing_tables(ctx, &["projection_agent_memories"]).await,
        "projection_agent_memories",
    ) {
        return Ok(json!({"memories": [], "nextCursor": Value::Null}));
    }
    let mut memories = load_memories(ctx, &agent_id).await;
    memories.retain(|memory| {
        memory
            .get("id")
            .and_then(Value::as_str)
            .is_some_and(|id| after.as_deref().is_none_or(|after| id > after))
    });
    memories.sort_by(|left, right| {
        left.get("id")
            .and_then(Value::as_str)
            .unwrap_or("")
            .cmp(right.get("id").and_then(Value::as_str).unwrap_or(""))
    });
    let remaining = memories.len();
    memories.truncate(PAGE_SIZE);
    for memory in &mut memories {
        if let Some(map) = memory.as_object_mut() {
            map.remove("site");
        }
    }
    let next_cursor = if remaining > memories.len() {
        memories
            .last()
            .and_then(|memory| memory.get("id").cloned())
            .unwrap_or(Value::Null)
    } else {
        Value::Null
    };
    Ok(json!({"memories": memories, "nextCursor": next_cursor}))
}

/// `POST /v1/agent-memories/selection` `{agentId, after?}` ->
/// `{agentId, selections, usedBytes, budgetBytes, nextCursor}`.
pub async fn memory_selection(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let after = optional_after(body)?;
    require_agent_exists(ctx, &agent_id).await?;
    let existing = threads::existing_tables(
        ctx,
        &["projection_agent_memories", "agent_memory_selections"],
    )
    .await;
    let mut selections = Vec::new();
    let mut memories = Vec::new();
    if threads::has_table(&existing, "projection_agent_memories") {
        sqlite_exec(ctx, SELECTIONS_SCHEMA)
            .await
            .map_err(|_| RpcError::host_error("cannot read the memory selection"))?;
        backfill_selections(ctx, &agent_id).await?;
        selections = load_selections(ctx, &agent_id).await?;
        memories = load_memories(ctx, &agent_id).await;
    }
    let used = used_bytes(&memories, &selections);
    let remaining: Vec<Selection> = selections
        .into_iter()
        .filter(|selection| {
            after
                .as_deref()
                .is_none_or(|after| selection.memory_id.as_str() > after)
        })
        .collect();
    let next_cursor = if remaining.len() > PAGE_SIZE {
        remaining
            .get(PAGE_SIZE - 1)
            .map(|selection| Value::String(selection.memory_id.clone()))
            .unwrap_or(Value::Null)
    } else {
        Value::Null
    };
    let page: Vec<Value> = remaining
        .iter()
        .take(PAGE_SIZE)
        .map(selection_wire)
        .collect();
    Ok(json!({
        "agentId": agent_id,
        "selections": page,
        "usedBytes": used,
        "budgetBytes": BUDGET_BYTES,
        "nextCursor": next_cursor,
    }))
}

/// `changes[]` of the inclusion route: 400 when the shape is not the codec's
/// (`1..=25` entries, identifiers, `essential|searchable|automatic`, a safe
/// non-negative revision). Duplicates are rejected by the caller with the
/// same status, mirroring the store's conflict error.
fn inclusion_changes(body: &Value) -> Result<Vec<InclusionChange>, RpcError> {
    let changes = body
        .get("changes")
        .and_then(Value::as_array)
        // The codec's `list(..., 25)` allows an empty batch; the Bun store
        // treats it as a no-op and answers with the current state.
        .filter(|changes| changes.len() <= INCLUSION_BATCH)
        .ok_or_else(|| invalid_request("changes is required"))?;
    changes
        .iter()
        .map(|change| {
            let memory_id = change
                .get("memoryId")
                .and_then(Value::as_str)
                .filter(|value| is_identifier(value))
                .ok_or_else(|| invalid_request("memoryId is required"))?;
            let inclusion = match change.get("inclusion").and_then(Value::as_str) {
                Some(inclusion @ ("essential" | "searchable" | "automatic")) => inclusion,
                _ => return Err(invalid_request("inclusion is invalid")),
            };
            let expected_revision = change
                .get("expectedRevision")
                .and_then(Value::as_i64)
                .filter(|revision| *revision >= 0)
                .ok_or_else(|| invalid_request("expectedRevision is invalid"))?;
            Ok(InclusionChange {
                memory_id: memory_id.to_string(),
                inclusion: inclusion.to_string(),
                expected_revision,
            })
        })
        .collect()
}

/// `POST /v1/agent-memories/inclusion` `{agentId, changes[]}` -> `{}`.
pub async fn memory_inclusion(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = body_id(body, "agentId")?;
    let changes = inclusion_changes(body)?;
    require_agent_exists(ctx, &agent_id).await?;
    let mut seen = HashSet::new();
    if !changes
        .iter()
        .all(|change| seen.insert(change.memory_id.as_str()))
    {
        return Err(selection_changed());
    }
    let existing = threads::existing_tables(
        ctx,
        &["projection_agent_memories", "agent_memory_selections"],
    )
    .await;
    if !threads::has_table(&existing, "projection_agent_memories") {
        return Err(selection_changed());
    }
    sqlite_exec(ctx, SELECTIONS_SCHEMA)
        .await
        .map_err(|_| RpcError::host_error("cannot update the memory selection"))?;
    let selections = load_selections(ctx, &agent_id).await?;
    let mut updated: Vec<Selection> = Vec::new();
    for change in &changes {
        let Some(current) = selections
            .iter()
            .find(|row| row.memory_id == change.memory_id)
        else {
            return Err(selection_changed());
        };
        if current.revision != change.expected_revision {
            return Err(selection_changed());
        }
        updated.push(Selection {
            memory_id: current.memory_id.clone(),
            inclusion: if change.inclusion == "automatic" {
                current.inclusion.clone()
            } else {
                change.inclusion.clone()
            },
            user_controlled: change.inclusion != "automatic",
            revision: current.revision + 1,
        });
    }
    // Recompute the essential block with the batch applied; over budget is a
    // 400 with nothing written.
    let mut next: Vec<Selection> = selections
        .iter()
        .filter(|row| !updated.iter().any(|entry| entry.memory_id == row.memory_id))
        .map(|row| Selection {
            memory_id: row.memory_id.clone(),
            inclusion: row.inclusion.clone(),
            user_controlled: row.user_controlled,
            revision: row.revision,
        })
        .collect();
    next.extend(updated.iter().map(|row| Selection {
        memory_id: row.memory_id.clone(),
        inclusion: row.inclusion.clone(),
        user_controlled: row.user_controlled,
        revision: row.revision,
    }));
    let memories = load_memories(ctx, &agent_id).await;
    if used_bytes(&memories, &next) > BUDGET_BYTES {
        return Err(essential_budget_exceeded());
    }
    let mut script = String::from("BEGIN IMMEDIATE;\n");
    for row in &updated {
        let _ = writeln!(
            script,
            "UPDATE agent_memory_selections SET inclusion = {}, user_controlled = {}, \
             revision = {} WHERE memory_id = {};",
            sql_lit(&row.inclusion),
            if row.user_controlled { 1 } else { 0 },
            row.revision,
            sql_lit(&row.memory_id),
        );
    }
    script.push_str("COMMIT;\n");
    sqlite_exec(ctx, &script)
        .await
        .map_err(|_| RpcError::host_error("cannot update the memory selection"))?;
    Ok(json!({}))
}

/// `DELETE /v1/agents/{id}/memories`: drop every memory of the agent and the
/// selection rows left without a memory (the trigger-less counterpart of the
/// 0032 `ON DELETE CASCADE`). 204 is answered even when nothing was there.
pub async fn clear_memories(ctx: &Ctx, agent_id: &str) -> Result<(), RpcError> {
    // Destructive path: a failed probe must be an error, not "no tables"
    // (`threads::existing_tables` is the best-effort read variant).
    let existing = threads::existing_tables_checked(
        ctx,
        &["projection_agent_memories", "agent_memory_selections"],
    )
    .await?;
    let memories = threads::has_table(&existing, "projection_agent_memories");
    let selections = threads::has_table(&existing, "agent_memory_selections");
    if !memories && !selections {
        return Ok(());
    }
    let mut script = String::from("BEGIN IMMEDIATE;\n");
    if memories {
        let _ = writeln!(
            script,
            "DELETE FROM projection_agent_memories WHERE agent_id = {};",
            sql_lit(agent_id)
        );
    }
    if selections {
        script.push_str(
            "DELETE FROM agent_memory_selections WHERE memory_id NOT IN \
             (SELECT memory_id FROM projection_agent_memories);\n",
        );
    }
    script.push_str("COMMIT;\n");
    sqlite_exec(ctx, &script)
        .await
        .map_err(|_| RpcError::host_error("cannot clear the memories"))?;
    Ok(())
}

// ---------------------------------------------------------------------------
// Turn context (lane B4): effective essential memories for one agent
// ---------------------------------------------------------------------------

/// `AGENT_MEMORY_CONTEXT_BUDGET_BYTES` (agent-memory-context.ts), public so
/// the turn lane budgets against the same number the store enforces.
pub const MEMORY_CONTEXT_BUDGET_BYTES: usize = BUDGET_BYTES;
/// `DEFAULT_AGENT_MEMORY_LIMIT` (ipc-agent-memories.ts): storage limit the
/// prompt count line reports.
pub const MEMORY_STORAGE_LIMIT: usize = 256;

/// Conservative secret redaction for memory text entering a prompt. The Bun
/// host runs `redactSecrets` (packages/logging) over every essential memory
/// in `memoryContext`; this host has no port of that redactor, so this is a
/// documented floor, not parity: it masks private-key blocks, bearer tokens,
/// `key=value`/`key: value` credential assignments and well-known token
/// shapes (`sk-...`, `ghp_...`, `github_pat_...`, `AKIA...`, `xox[bap]-...`).
/// Anything else passes through unchanged, so the turn lane must not treat
/// the result as a guarantee that no secret can appear.
pub fn redact_memory_text(text: &str) -> String {
    // A whole PEM block is masked as one span, not word by word.
    if let Some(start) = text.find("-----BEGIN") {
        if let Some(end) = text[start..].find("-----END") {
            if let Some(close) = text[start + end..].find("-----") {
                let stop = start + end + close + 5;
                return format!(
                    "{}[redacted]{}",
                    redact_memory_text(&text[..start]),
                    redact_memory_text(&text[stop..])
                );
            }
        }
    }
    let mut out = String::with_capacity(text.len());
    let mut after_bearer = false;
    for token in text.split_inclusive(|c: char| c.is_whitespace()) {
        let word = token.trim_end();
        let suffix = &token[word.len()..];
        if after_bearer && !word.is_empty() {
            out.push_str("[redacted]");
            after_bearer = false;
        } else {
            after_bearer = word.eq_ignore_ascii_case("bearer");
            out.push_str(&redact_memory_word(word));
        }
        out.push_str(suffix);
    }
    out
}

fn redact_memory_word(word: &str) -> String {
    const MARK: &str = "[redacted]";
    let lower = word.to_ascii_lowercase();
    // Credential assignment: api_key=..., password:..., token=...
    for key in [
        "api_key",
        "apikey",
        "api-key",
        "password",
        "passwd",
        "secret",
        "token",
        "access_token",
        "auth_token",
        "private_key",
    ] {
        if let Some(rest) = lower.strip_prefix(key) {
            if rest.starts_with('=') || rest.starts_with(':') {
                let cut = key.len() + 1;
                if word.len() > cut {
                    return format!("{}{MARK}", &word[..cut]);
                }
            }
        }
    }
    let bare =
        word.trim_matches(|c: char| matches!(c, '"' | '\'' | ',' | ';' | '(' | ')' | '[' | ']'));
    let shaped = (bare.starts_with("sk-") && bare.len() >= 20)
        || (bare.starts_with("ghp_") && bare.len() >= 20)
        || (bare.starts_with("github_pat_") && bare.len() >= 20)
        || (bare.starts_with("AKIA") && bare.len() == 20)
        || ((bare.starts_with("xoxb-") || bare.starts_with("xoxp-")) && bare.len() >= 15)
        || lower == "bearer"
        || word.contains("-----BEGIN")
        || word.contains("PRIVATE") && word.contains("KEY-----");
    if shaped {
        // Keep surrounding punctuation readable: mask only the bare token.
        match word.find(bare) {
            Some(at) if !bare.is_empty() => {
                format!("{}{MARK}{}", &word[..at], &word[at + bare.len()..])
            }
            _ => MARK.to_string(),
        }
    } else {
        word.to_string()
    }
}

/// Pure essential-memory context, mirroring Bun `essentialFor` +
/// `memoryContext` (developer-instructions.ts): `memories` keep their input
/// order (the store order, `updated_at DESC`), only ids in `essential_ids`
/// are active, each text is redacted, and entries are admitted greedily
/// while the serialized block stays within the 8192-byte budget (an entry
/// that does not fit is skipped, later smaller ones may still fit).
/// `stored_count` is every stored memory (essential + searchable), so
/// `searchableCount = storedCount - included`. When memory is disabled the
/// block is `null` and nothing is included (Bun sends the memory-off
/// update instead); the counts still report what is stored.
pub fn essential_memory_context(
    memories: &[Value],
    essential_ids: &[String],
    stored_count: usize,
    memory_enabled: bool,
) -> Value {
    let essential: HashSet<&str> = essential_ids.iter().map(String::as_str).collect();
    let mut entries: Vec<Value> = Vec::new();
    if memory_enabled {
        for memory in memories {
            let Some(id) = memory.get("id").and_then(Value::as_str) else {
                continue;
            };
            if !essential.contains(id) {
                continue;
            }
            let mut entry = context_entry(memory);
            if let Some(text) = entry.get("text").and_then(Value::as_str) {
                let redacted = redact_memory_text(text);
                if let Some(map) = entry.as_object_mut() {
                    map.insert("text".to_string(), json!(redacted));
                }
            }
            let mut candidate = entries.clone();
            candidate.push(entry);
            if block_bytes(&candidate) <= BUDGET_BYTES {
                entries = candidate;
            }
        }
    }
    let included = entries.len();
    let block = if memory_enabled {
        json!(format!(
            "<agent_memories count=\"{}\">\n{}\n</agent_memories>",
            included,
            Value::Array(entries.clone())
        ))
    } else {
        Value::Null
    };
    let used_bytes = if memory_enabled {
        block_bytes(&entries)
    } else {
        0
    };
    json!({
        "supported": true,
        "memoryEnabled": memory_enabled,
        "memories": entries,
        "block": block,
        "usedBytes": used_bytes,
        "budgetBytes": BUDGET_BYTES,
        "storedCount": stored_count,
        "searchableCount": stored_count.saturating_sub(included),
        "storageLimit": MEMORY_STORAGE_LIMIT,
        "redaction": "floor-not-bun-parity",
    })
}

/// Effective memory context from the real store: backfills selection rows
/// exactly like the selection route (so a migrated agent gets its essential
/// set instead of an empty prompt), then applies
/// [`essential_memory_context`]. Unknown agent is the routes' 404; a missing
/// projection table is an empty context, not an error.
pub async fn effective_memory_context(
    ctx: &Ctx,
    agent_id: &str,
    memory_enabled: bool,
) -> Result<Value, RpcError> {
    require_agent_exists(ctx, agent_id).await?;
    let existing = threads::existing_tables(
        ctx,
        &["projection_agent_memories", "agent_memory_selections"],
    )
    .await;
    if !threads::has_table(&existing, "projection_agent_memories") {
        return Ok(essential_memory_context(&[], &[], 0, memory_enabled));
    }
    sqlite_exec(ctx, SELECTIONS_SCHEMA)
        .await
        .map_err(|_| RpcError::host_error("cannot read the memory selection"))?;
    backfill_selections(ctx, agent_id).await?;
    let memories = load_memories(ctx, agent_id).await;
    let essential_ids: Vec<String> = load_selections(ctx, agent_id)
        .await?
        .into_iter()
        .filter(|selection| selection.inclusion == "essential")
        .map(|selection| selection.memory_id)
        .collect();
    let stored = memories.len();
    Ok(essential_memory_context(
        &memories,
        &essential_ids,
        stored,
        memory_enabled,
    ))
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::{
        path::{Path, PathBuf},
        sync::Arc,
    };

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

    async fn rpc_frame(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("agent-memories-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": method,
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1", "agent-memories-v1"],
            },
        });
        let frames = handle_text(ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(key, _)| key == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    fn sqlite_scalar(dir: &Path, sql: &str) -> String {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        let value: rusqlite::types::Value = conn
            .query_row(sql, [], |row| row.get(0))
            .expect("fixture query");
        match value {
            rusqlite::types::Value::Integer(i) => i.to_string(),
            rusqlite::types::Value::Real(f) => f.to_string(),
            rusqlite::types::Value::Text(s) => s,
            rusqlite::types::Value::Blob(b) => String::from_utf8_lossy(&b).into_owned(),
            rusqlite::types::Value::Null => String::new(),
        }
    }

    const SCHEMA: &str = "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, \
        thread_id TEXT, model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
        agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
        CREATE TABLE projection_agent_memories (memory_id TEXT PRIMARY KEY, \
        agent_id TEXT NOT NULL, text TEXT NOT NULL, normalized_text TEXT NOT NULL, \
        origin TEXT NOT NULL, source_turn_id TEXT, created_at TEXT NOT NULL, \
        updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL, site TEXT, \
        UNIQUE(agent_id, normalized_text));\
        INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x', \
        '2026-01-03T00:00:00.000Z',0,'{\"id\":\"agent-1\"}',0);\
        INSERT INTO projection_agents VALUES ('agent-2','t-2','opencode/x', \
        '2026-01-03T00:00:00.000Z',1,'{\"id\":\"agent-2\"}',0);";

    fn fixture(dir: &Path, extra: &str) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        conn.execute_batch(&format!("{SCHEMA}{extra}"))
            .expect("memories fixture");
    }

    fn memory_row(
        id: &str,
        agent: &str,
        text: &str,
        origin: &str,
        updated: &str,
        site: &str,
    ) -> String {
        // `normalized_text` is UNIQUE per agent and nothing reads it here, so
        // the id keeps the fixture rows distinct.
        format!(
            "INSERT INTO projection_agent_memories VALUES ('{id}','{agent}','{text}','norm-{id}',\
             '{origin}',NULL,'2026-01-01T00:00:00.000Z','{updated}',0,{site});",
            site = if site.is_empty() {
                "NULL".to_string()
            } else {
                sql_lit(site)
            }
        )
    }

    fn selection_row(id: &str, inclusion: &str, user_controlled: i64, revision: i64) -> String {
        format!(
            "INSERT INTO agent_memory_selections VALUES ('{id}','{inclusion}',{user_controlled},{revision});"
        )
    }

    fn selections_schema() -> String {
        format!("{SELECTIONS_SCHEMA}\n")
    }

    #[tokio::test]
    async fn page_finds_paginates_and_drops_site() {
        let dir = scratch("agent-memories-page");
        let mut extra = String::new();
        extra.push_str(&memory_row(
            "a-1",
            "agent-1",
            "gosta de cafe",
            "manual",
            "2026-01-01T00:00:00.000Z",
            "example.com",
        ));
        extra.push_str(&memory_row(
            "a-2",
            "agent-1",
            "mora em Recife",
            "automatic",
            "2026-01-02T00:00:00.000Z",
            "",
        ));
        extra.push_str(&memory_row(
            "a-3",
            "agent-1",
            "usa Arch",
            "manual",
            "2026-01-03T00:00:00.000Z",
            "",
        ));
        // 260 more memories so the page cut and the cursor are real.
        for index in 1..=260 {
            extra.push_str(&memory_row(
                &format!("m-{index:03}"),
                "agent-1",
                "filler",
                "automatic",
                "2026-01-04T00:00:00.000Z",
                "",
            ));
        }
        extra.push_str(&memory_row(
            "z-1",
            "agent-2",
            "outra",
            "manual",
            "2026-01-01T00:00:00.000Z",
            "",
        ));
        fixture(&dir, &extra);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-memories/page",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let page = &frame["result"]["body"];
        let memories = page["memories"].as_array().expect("memories array");
        assert_eq!(memories.len(), 256);
        assert_eq!(memories[0]["id"], "a-1");
        assert_eq!(memories[255]["id"], "m-253");
        assert!(
            memories[0].get("site").is_none(),
            "site must not travel: {frame}"
        );
        assert_eq!(page["nextCursor"], "m-253");
        assert_eq!(memories[0]["origin"], "manual");
        assert_eq!(memories[1]["origin"], "automatic");

        // The small agent fits in one page and pages by `after`.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-memories/page",
            json!({"agentId": "agent-2"}),
        )
        .await;
        assert_eq!(
            frame["result"]["body"]["nextCursor"],
            Value::Null,
            "{frame}"
        );
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-memories/page",
            json!({"agentId": "agent-1", "after": "m-259"}),
        )
        .await;
        let body = &frame["result"]["body"];
        let memories = body["memories"].as_array().expect("memories array");
        assert_eq!(memories.len(), 1);
        assert_eq!(memories[0]["id"], "m-260");
        assert_eq!(body["nextCursor"], Value::Null);

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-memories/page",
            json!({"agentId": "agent-ghost"}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");
        assert_eq!(frame["error"]["status"], 404);

        for body in [
            json!({}),
            json!({"agentId": ""}),
            json!({"agentId": "agent-1", "after": 42}),
        ] {
            let frame = rpc_frame(&ctx, "POST", "/v1/agent-memories/page", body).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
            assert_eq!(frame["error"]["status"], 400);
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn selection_backfills_essential_and_counts_bytes() {
        let dir = scratch("agent-memories-selection");
        let mut extra = String::new();
        extra.push_str(&memory_row(
            "m-1",
            "agent-1",
            "gosta de cafe",
            "manual",
            "2026-01-01T00:00:00.000Z",
            "",
        ));
        extra.push_str(&memory_row(
            "m-2",
            "agent-1",
            "mora em Recife",
            "automatic",
            "2026-01-02T00:00:00.000Z",
            "",
        ));
        // 9000 chars cannot fit the 8192-byte block and stays searchable.
        let huge = "x".repeat(9000);
        extra.push_str(&memory_row(
            "m-3",
            "agent-1",
            &huge,
            "automatic",
            "2026-01-03T00:00:00.000Z",
            "",
        ));
        fixture(&dir, &extra);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-memories/selection",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let state = &frame["result"]["body"];
        assert_eq!(state["agentId"], "agent-1");
        assert_eq!(state["budgetBytes"], 8192);
        assert_eq!(state["nextCursor"], Value::Null);
        let selections = state["selections"].as_array().expect("selections array");
        assert_eq!(selections.len(), 3);
        assert_eq!(selections[0]["memoryId"], "m-1");
        assert_eq!(selections[1]["memoryId"], "m-2");
        assert_eq!(selections[2]["memoryId"], "m-3");
        assert_eq!(selections[0]["inclusion"], "essential");
        assert_eq!(selections[1]["inclusion"], "essential");
        assert_eq!(selections[2]["inclusion"], "searchable");
        assert_eq!(selections[0]["userControlled"], false);
        assert_eq!(selections[0]["revision"], 0);

        // usedBytes is the serialized block of the essential memories only.
        let expected = "<agent_memories count=\"2\">\n[{\"id\":\"m-1\",\"text\":\"gosta de cafe\",\
                        \"origin\":\"manual\"},{\"id\":\"m-2\",\"text\":\"mora em Recife\",\
                        \"origin\":\"automatic\"}]\n</agent_memories>";
        assert_eq!(state["usedBytes"], expected.len(), "{state}");

        // Rows were materialized with the automatic policy defaults.
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT COUNT(*) FROM agent_memory_selections WHERE user_controlled = 0 AND revision = 0;"
            ),
            "3"
        );
        // A second read does not bump the revisions again.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-memories/selection",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(
            frame["result"]["body"]["selections"][0]["revision"], 0,
            "{frame}"
        );

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-memories/selection",
            json!({"agentId": "agent-ghost"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn selection_without_the_memory_table_is_empty() {
        let dir = scratch("agent-memories-no-table");
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        conn.execute_batch(
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',NULL,0,'{}',0);",
        )
        .expect("empty fixture");
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-memories/selection",
            json!({"agentId": "agent-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        // No essential memory: only the empty block wrapper counts, exactly
        // like `essentialMemoryBytes([])` in the Bun store.
        assert_eq!(
            frame["result"]["body"],
            json!({
                "agentId": "agent-1",
                "selections": [],
                "usedBytes": 47,
                "budgetBytes": 8192,
                "nextCursor": Value::Null,
            })
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn inclusion_round_trips_and_rejections_write_nothing() {
        let dir = scratch("agent-memories-inclusion");
        let mut extra = String::new();
        extra.push_str(&memory_row(
            "m-1",
            "agent-1",
            "gosta de cafe",
            "manual",
            "2026-01-01T00:00:00.000Z",
            "",
        ));
        extra.push_str(&memory_row(
            "m-2",
            "agent-1",
            "mora em Recife",
            "automatic",
            "2026-01-02T00:00:00.000Z",
            "",
        ));
        let huge = "x".repeat(9000);
        extra.push_str(&memory_row(
            "m-3",
            "agent-1",
            &huge,
            "automatic",
            "2026-01-03T00:00:00.000Z",
            "",
        ));
        // m-2 has no row: the route must reject it when named.
        extra.push_str(&selections_schema());
        extra.push_str(&selection_row("m-1", "searchable", 0, 0));
        extra.push_str(&selection_row("m-3", "searchable", 0, 0));
        fixture(&dir, &extra);
        let ctx = ctx_for(&dir);

        // essential: user controlled, revision + 1.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-memories/inclusion",
            json!({"agentId": "agent-1", "changes": [{"memoryId": "m-1", "inclusion": "essential", "expectedRevision": 0}]}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(frame["result"]["body"], json!({}));
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT inclusion || '|' || user_controlled || '|' || revision \
                 FROM agent_memory_selections WHERE memory_id = 'm-1';"
            ),
            "essential|1|1"
        );

        // automatic: keeps the inclusion, gives the row back to the policy.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-memories/inclusion",
            json!({"agentId": "agent-1", "changes": [{"memoryId": "m-1", "inclusion": "automatic", "expectedRevision": 1}]}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT inclusion || '|' || user_controlled || '|' || revision \
                 FROM agent_memory_selections WHERE memory_id = 'm-1';"
            ),
            "essential|0|2"
        );

        // A stale expectedRevision is a 400 and changes nothing.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-memories/inclusion",
            json!({"agentId": "agent-1", "changes": [{"memoryId": "m-1", "inclusion": "searchable", "expectedRevision": 0}]}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400);
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT inclusion || '|' || user_controlled || '|' || revision \
                 FROM agent_memory_selections WHERE memory_id = 'm-1';"
            ),
            "essential|0|2"
        );

        // A memory without a row and a repeated id are rejected too.
        for changes in [
            json!([{"memoryId": "m-2", "inclusion": "essential", "expectedRevision": 0}]),
            json!([
                {"memoryId": "m-1", "inclusion": "searchable", "expectedRevision": 2},
                {"memoryId": "m-1", "inclusion": "essential", "expectedRevision": 2}
            ]),
        ] {
            let frame = rpc_frame(
                &ctx,
                "POST",
                "/v1/agent-memories/inclusion",
                json!({"agentId": "agent-1", "changes": changes}),
            )
            .await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
            assert_eq!(frame["error"]["status"], 400);
        }
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT COUNT(*) FROM agent_memory_selections WHERE revision <> 0;"
            ),
            "1"
        );

        // The 9000-char memory cannot become essential: 400, nothing written.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-memories/inclusion",
            json!({"agentId": "agent-1", "changes": [{"memoryId": "m-3", "inclusion": "essential", "expectedRevision": 0}]}),
        )
        .await;
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
        assert_eq!(frame["error"]["status"], 400);
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT inclusion FROM agent_memory_selections WHERE memory_id = 'm-3';"
            ),
            "searchable"
        );

        // An empty batch is a no-op the codec allows (Bun returns the state).
        let empty_batch = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-memories/inclusion",
            json!({"agentId": "agent-1", "changes": []}),
        )
        .await;
        assert_eq!(empty_batch["result"]["status"], 200, "{empty_batch}");
        assert_eq!(empty_batch["result"]["body"], json!({}), "{empty_batch}");

        // Shape errors are 400, an unknown agent is 404.
        for body in [
            json!({"agentId": "agent-1"}),
            json!({"agentId": "agent-1", "changes": [{"memoryId": "m-1", "inclusion": "essential"}]}),
            json!({"agentId": "agent-1", "changes": [{"memoryId": "m-1", "inclusion": "loud", "expectedRevision": 0}]}),
        ] {
            let frame = rpc_frame(&ctx, "POST", "/v1/agent-memories/inclusion", body).await;
            assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");
            assert_eq!(frame["error"]["status"], 400);
        }
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/agent-memories/inclusion",
            json!({"agentId": "agent-ghost", "changes": [{"memoryId": "m-1", "inclusion": "essential", "expectedRevision": 2}]}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn clear_all_deletes_memories_and_orphan_selections() {
        let dir = scratch("agent-memories-clear");
        let mut extra = String::new();
        extra.push_str(&memory_row(
            "m-1",
            "agent-1",
            "um",
            "manual",
            "2026-01-01T00:00:00.000Z",
            "",
        ));
        extra.push_str(&memory_row(
            "m-2",
            "agent-1",
            "dois",
            "automatic",
            "2026-01-02T00:00:00.000Z",
            "",
        ));
        extra.push_str(&memory_row(
            "m-9",
            "agent-2",
            "outra",
            "manual",
            "2026-01-01T00:00:00.000Z",
            "",
        ));
        extra.push_str(&selections_schema());
        extra.push_str(&selection_row("m-1", "essential", 1, 3));
        extra.push_str(&selection_row("m-2", "searchable", 0, 0));
        extra.push_str(&selection_row("m-9", "essential", 1, 1));
        // Simulate an orphan left by a legacy connection with FKs off.
        extra.push_str("PRAGMA foreign_keys=OFF;");
        extra.push_str(&selection_row("m-gone", "searchable", 0, 0));
        fixture(&dir, &extra);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(&ctx, "DELETE", "/v1/agents/agent-1/memories", Value::Null).await;
        assert_eq!(frame["result"]["status"], 204, "{frame}");
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT COALESCE(group_concat(memory_id), '') FROM projection_agent_memories;"
            ),
            "m-9"
        );
        assert_eq!(
            sqlite_scalar(
                &dir,
                "SELECT COALESCE(group_concat(memory_id), '') FROM agent_memory_selections;"
            ),
            "m-9"
        );

        // Without the tables the clear is still a 204.
        let dir2 = scratch("agent-memories-clear-empty");
        fixture(&dir2, "");
        let ctx2 = ctx_for(&dir2);
        let frame = rpc_frame(&ctx2, "DELETE", "/v1/agents/agent-1/memories", Value::Null).await;
        assert_eq!(frame["result"]["status"], 204, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
        let _ = std::fs::remove_dir_all(&dir2);
    }

    #[test]
    fn essential_context_orders_filters_and_budgets() {
        let memories = vec![
            json!({"id": "m2", "text": "newer", "origin": "manual"}),
            json!({"id": "m1", "text": "older", "origin": "automatic", "site": "example.test"}),
            json!({"id": "m3", "text": "searchable only", "origin": "manual"}),
        ];
        let ctx =
            essential_memory_context(&memories, &["m1".to_string(), "m2".to_string()], 3, true);
        // Input (store) order is kept, searchable m3 is excluded.
        assert_eq!(ctx["memories"][0]["id"], "m2");
        assert_eq!(ctx["memories"][1]["id"], "m1");
        assert_eq!(ctx["memories"][1]["site"], "example.test");
        assert_eq!(ctx["storedCount"], 3);
        assert_eq!(ctx["searchableCount"], 1);
        assert_eq!(ctx["budgetBytes"], 8192);
        assert_eq!(ctx["storageLimit"], 256);
        assert!(ctx["block"]
            .as_str()
            .unwrap()
            .starts_with("<agent_memories count=\"2\">"));
        assert_eq!(
            ctx["usedBytes"].as_u64().unwrap() as usize,
            ctx["block"].as_str().unwrap().len()
        );
        // Disabled memory includes nothing and has no block.
        let off = essential_memory_context(&memories, &["m1".to_string()], 3, false);
        assert_eq!(off["memories"], json!([]));
        assert!(off["block"].is_null());
        assert_eq!(off["searchableCount"], 3);
    }

    #[test]
    fn essential_context_skips_entries_over_budget() {
        let big = "x".repeat(9000);
        let memories = vec![
            json!({"id": "big", "text": big, "origin": "manual"}),
            json!({"id": "small", "text": "fits", "origin": "manual"}),
        ];
        let ctx = essential_memory_context(
            &memories,
            &["big".to_string(), "small".to_string()],
            2,
            true,
        );
        assert_eq!(ctx["memories"].as_array().unwrap().len(), 1);
        assert_eq!(ctx["memories"][0]["id"], "small");
        assert!(ctx["usedBytes"].as_u64().unwrap() <= 8192);
    }

    #[test]
    fn memory_redaction_masks_obvious_secrets() {
        assert_eq!(redact_memory_text("likes tea"), "likes tea");
        assert!(!redact_memory_text("key is sk-1234567890abcdefghij").contains("sk-1234"));
        assert_eq!(
            redact_memory_text("api_key=abc123 done"),
            "api_key=[redacted] done"
        );
        assert_eq!(
            redact_memory_text("Authorization Bearer abc123"),
            "Authorization [redacted] [redacted]"
        );
    }
}
