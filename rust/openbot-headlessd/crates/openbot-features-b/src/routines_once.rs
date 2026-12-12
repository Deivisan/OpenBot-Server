//! One-shot routines surface — `routines-once-v1` (list, create, update).
//!
//! Wire shapes follow the codecs in
//! `packages/contracts/src/team-protocol/routines-once-v1.ts`: every route
//! takes an `owner` (`{kind: "agent" | "channel", id}`), create/update also
//! take the flat routine fields (`name`, `instruction`, `active`, `timezone`,
//! `schedule`, optional `limitPolicy`/`missedPolicy`/`runIn`), and both
//! answer `{routine}`. The list answers `{routines}` capped at
//! [`LIST_LIMIT`] (`ROUTINES_ONCE_LIST_LIMIT` in the codec).
//!
//! "Once" means a single execution: create only accepts the `once` schedule
//! (`{kind: "once", date, time}`), and the instant is resolved in the
//! routine's own timezone through [`openbot_core::routines::next_occurrence`], the
//! same validation the recurring agent routines use — so an instant in the
//! past (or a timezone that does not exist) is a 400, exactly like
//! `POST /v1/agents/:id/routines`.
//!
//! Update accepts the codec's `anySchedule`: the released kinds are
//! validated and turned into `nextRunAt` by the same helper. A row updated
//! to a recurring schedule stays in this table (load-by-id still finds it, so
//! a later update back to `once` restores it) but leaves the listing, because
//! the list response only decodes `once` schedules and one foreign row would
//! break the app's decode of the whole list. Bridging a routine into
//! `projection_agent_routines` is the recurring surface's job, not this one's.
//!
//! Persistence is lazy and private to this surface: the table
//! `projection_routine_once` is created with `IF NOT EXISTS` in the same
//! database the tasks/threads projections use (`db_path`), through the same
//! `sqlite3` helpers, with no migration framework.
//!
//! This host serves agents and no channel store (channels are out of scope),
//! so a `channel` owner is the honest 404 the other channel-scoped routes
//! return.
//!
//! Module of the `openbot-features-b` crate; it reuses the dispatch helpers
//! (`sqlite_json_rows`, `sqlite_exec`, `sql_lit`, ...).

use chrono::{NaiveDate, Utc};

use openbot_core::threads::{body_id, require_agent};
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// `ROUTINES_ONCE_LIST_LIMIT` in the codec: the listing is capped there and
/// a create refuses an owner that already holds that many one-shot rows.
const LIST_LIMIT: usize = 10_000;
/// `string(80)` on the routine name.
const NAME_LIMIT: usize = 80;
/// `string(100_000)` on the routine instruction.
const INSTRUCTION_LIMIT: usize = 100_000;
/// `string(128)` on the timezone.
const TIMEZONE_LIMIT: usize = 128;
/// `string(80)` on the wire timestamps.
const TIMESTAMP_LIMIT: usize = 80;

/// Rows the listing can decode: the codec's `onceRoutine` only accepts a
/// `once` schedule, so a row updated to a released kind is kept but hidden.
const ONCE_ROW_SQL: &str = "json_extract(schedule_json, '$.kind') = 'once'";

/// The table, created lazily. The columns mirror the wire fields; `owner_*`
/// keys the rows to the `owner` variant of the request.
const SCHEMA_SQL: &str = "\
    CREATE TABLE IF NOT EXISTS projection_routine_once (\
    routine_id TEXT PRIMARY KEY, \
    owner_kind TEXT NOT NULL, \
    owner_id TEXT NOT NULL, \
    name TEXT NOT NULL, \
    instruction TEXT NOT NULL, \
    active INTEGER NOT NULL, \
    timezone TEXT NOT NULL, \
    schedule_json TEXT NOT NULL, \
    trigger_id TEXT NOT NULL, \
    next_run_at TEXT NOT NULL, \
    limit_policy TEXT, \
    missed_policy TEXT, \
    run_in TEXT, \
    created_at TEXT NOT NULL, \
    updated_at TEXT NOT NULL\
    );";

/// The columns every read of this surface selects.
const SELECT_COLUMNS: &str = "\
    routine_id, name, instruction, active, timezone, schedule_json, trigger_id, \
    next_run_at, limit_policy, missed_policy, run_in, created_at, updated_at";

/// Owner of the routine: the codec's `agent`/`channel` variant.
struct Owner {
    kind: &'static str,
    id: String,
}

/// Resolves the request `owner`. Agents must exist (`agent_not_found`, the
/// same 404 as the other agent surfaces). This host has no channel store, so
/// a `channel` owner is `not_found` instead of a fabricated success.
async fn owner_of(ctx: &Ctx, body: &Value) -> Result<Owner, RpcError> {
    let owner = body
        .get("owner")
        .and_then(Value::as_object)
        .ok_or_else(|| invalid_request("owner is required"))?;
    let kind = owner
        .get("kind")
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("owner.kind is required"))?;
    let id = owner
        .get("id")
        .and_then(Value::as_str)
        .filter(|id| valid_state_id(id))
        .ok_or_else(|| invalid_request("owner.id is invalid"))?;
    match kind {
        "agent" => {
            require_agent(ctx, id).await?;
            Ok(Owner {
                kind: "agent",
                id: id.to_string(),
            })
        }
        "channel" => Err(RpcError::new("not_found", "channel not found", 404)),
        _ => Err(invalid_request("owner.kind is invalid")),
    }
}

/// Creates `projection_routine_once` when missing (older DBs list against an
/// empty table instead of failing on a bad query).
async fn ensure_table(ctx: &Ctx) -> Result<(), RpcError> {
    if sqlite_exec(ctx, SCHEMA_SQL).await.is_err() {
        eprintln!("rpc: once routines table create failed");
        return Err(RpcError::host_error("cannot open the once routines table"));
    }
    Ok(())
}

/// A bounded string field: absent/null is `None`, anything else must be a
/// string within `max` (the codec's `string(max)`).
fn text_field(body: &Value, key: &str, max: usize) -> Result<Option<String>, RpcError> {
    match body.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::String(text)) if utf16_len_ok(text, max) => Ok(Some(text.clone())),
        Some(_) => Err(invalid_request(&format!("{key} is invalid"))),
    }
}

/// A field the create codec requires (`name`, `instruction`, `timezone`).
fn required_text(body: &Value, key: &str, max: usize) -> Result<String, RpcError> {
    text_field(body, key, max)?.ok_or_else(|| invalid_request(&format!("{key} is required")))
}

/// The codec's `boolean`: absent/null is `None`, anything else must be a
/// boolean.
fn bool_field(body: &Value, key: &str) -> Result<Option<bool>, RpcError> {
    match body.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::Bool(value)) => Ok(Some(*value)),
        Some(_) => Err(invalid_request(&format!("{key} is invalid"))),
    }
}

/// One of the codec's policy enums (`limitPolicy`, `missedPolicy`, `runIn`).
fn policy_field(body: &Value, key: &str, allowed: &[&str]) -> Result<Option<String>, RpcError> {
    match text_field(body, key, 24)? {
        None => Ok(None),
        Some(value) if allowed.contains(&value.as_str()) => Ok(Some(value)),
        Some(_) => Err(invalid_request(&format!("{key} is invalid"))),
    }
}

/// `YYYY-MM-DD` naming a real calendar day (the codec's `date` decoder).
fn valid_date(text: &str) -> bool {
    let bytes = text.as_bytes();
    if bytes.len() != 10 || bytes[4] != b'-' || bytes[7] != b'-' {
        return false;
    }
    if !bytes
        .iter()
        .enumerate()
        .all(|(index, byte)| index == 4 || index == 7 || byte.is_ascii_digit())
    {
        return false;
    }
    match NaiveDate::parse_from_str(text, "%Y-%m-%d") {
        Ok(date) => date.format("%Y-%m-%d").to_string() == text,
        Err(_) => false,
    }
}

/// `HH:MM` in `00:00..=23:59` (the codec's `time` decoder).
fn valid_time(text: &str) -> bool {
    let bytes = text.as_bytes();
    if bytes.len() != 5 || bytes[2] != b':' {
        return false;
    }
    if ![0, 1, 3, 4]
        .iter()
        .all(|index| bytes[*index].is_ascii_digit())
    {
        return false;
    }
    let hour = (bytes[0] - b'0') * 10 + (bytes[1] - b'0');
    let minute = (bytes[3] - b'0') * 10 + (bytes[4] - b'0');
    hour <= 23 && minute <= 59
}

/// The create codec's `onceSchedule`, canonicalised (unknown keys dropped).
fn once_schedule(schedule: &Value) -> Result<Value, RpcError> {
    let object = schedule
        .as_object()
        .ok_or_else(|| invalid_request("schedule is invalid"))?;
    if object.get("kind").and_then(Value::as_str) != Some("once") {
        return Err(invalid_request("schedule.kind is invalid"));
    }
    let date = object
        .get("date")
        .and_then(Value::as_str)
        .filter(|date| valid_date(date))
        .ok_or_else(|| invalid_request("schedule.date is invalid"))?;
    let time = object
        .get("time")
        .and_then(Value::as_str)
        .filter(|time| valid_time(time))
        .ok_or_else(|| invalid_request("schedule.time is invalid"))?;
    Ok(json!({"kind": "once", "date": date, "time": time}))
}

/// The update codec's `anySchedule`: a `once` schedule is checked here, the
/// released kinds are checked by [`openbot_core::routines::next_occurrence`] when
/// the next run is computed.
fn any_schedule(schedule: &Value) -> Result<Value, RpcError> {
    let kind = schedule
        .get("kind")
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("schedule.kind is required"))?;
    if kind == "once" {
        return once_schedule(schedule);
    }
    if !matches!(
        kind,
        "hourly" | "daily" | "weekdays" | "weekly" | "monthly" | "interval" | "advanced" | "custom"
    ) {
        return Err(invalid_request("schedule.kind is invalid"));
    }
    crate::routine_recovery::validate_advanced_schedule(schedule)?;
    Ok(schedule.clone())
}

/// The next instant of `schedule` in `timezone`, as a wire timestamp. The
/// routine module owns the semantics (timezone, cron, DST, and the "that
/// one-off time has already passed" 400 of a `once` instant in the past).
fn next_instant(schedule: &Value, timezone: &str) -> Result<String, RpcError> {
    let next = openbot_core::routines::next_occurrence(schedule, timezone, Utc::now())
        .map_err(|reason| invalid_request(&reason))?;
    Ok(rfc3339_millis(next))
}

/// One `projection_routine_once` row as the codec's routine object (no
/// `agentId`/`channelId`: the client adds the owner it asked for).
fn routine_wire(row: &Value) -> Option<Value> {
    let id = row
        .get("routine_id")
        .and_then(Value::as_str)
        .filter(|id| !id.is_empty())?;
    let trigger_id = row
        .get("trigger_id")
        .and_then(Value::as_str)
        .filter(|id| !id.is_empty())
        .unwrap_or(id);
    let schedule: Value = row
        .get("schedule_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str(text).ok())?;
    let text = |key: &str, max: usize| {
        truncate_utf16(row.get(key).and_then(Value::as_str).unwrap_or(""), max)
    };
    let mut routine = json!({
        "id": id,
        "name": text("name", NAME_LIMIT),
        "instruction": text("instruction", INSTRUCTION_LIMIT),
        "active": row.get("active").and_then(Value::as_i64).unwrap_or(0) != 0,
        "timezone": text("timezone", TIMEZONE_LIMIT),
        "trigger": {
            "id": trigger_id,
            "routineId": id,
            "schedule": schedule,
            "nextRunAt": text("next_run_at", TIMESTAMP_LIMIT),
            "createdAt": text("created_at", TIMESTAMP_LIMIT),
            "updatedAt": text("updated_at", TIMESTAMP_LIMIT),
        },
        "createdAt": text("created_at", TIMESTAMP_LIMIT),
        "updatedAt": text("updated_at", TIMESTAMP_LIMIT),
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

/// One row of `owner`, by id. A row of another owner is `not_found`, like an
/// unknown one.
async fn load_row(ctx: &Ctx, owner: &Owner, routine_id: &str) -> Result<Value, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT {SELECT_COLUMNS} FROM projection_routine_once \
             WHERE routine_id = {routine} AND owner_kind = {kind} AND owner_id = {owner} \
             LIMIT 1;",
            routine = sql_lit(routine_id),
            kind = sql_lit(owner.kind),
            owner = sql_lit(&owner.id),
        ),
    )
    .await?;
    rows.first()
        .and_then(routine_wire)
        .ok_or_else(|| RpcError::new("not_found", "routine not found", 404))
}

/// How many one-shot rows the owner already holds (the create cap).
async fn owner_rows(ctx: &Ctx, owner: &Owner) -> Result<i64, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT COUNT(*) AS total FROM projection_routine_once \
             WHERE owner_kind = {kind} AND owner_id = {owner} AND {ONCE_ROW_SQL};",
            kind = sql_lit(owner.kind),
            owner = sql_lit(&owner.id),
        ),
    )
    .await?;
    Ok(rows
        .first()
        .and_then(|row| row.get("total"))
        .and_then(Value::as_i64)
        .unwrap_or(0))
}

/// The routine fields of a create body: the codec's required `name`,
/// `instruction`, `active`, `timezone` plus the optional policies.
struct Fields {
    name: String,
    instruction: String,
    active: bool,
    timezone: String,
    limit_policy: String,
    missed_policy: String,
    run_in: String,
}

fn create_fields(body: &Value) -> Result<Fields, RpcError> {
    let active =
        bool_field(body, "active")?.ok_or_else(|| invalid_request("active is required"))?;
    Ok(Fields {
        name: required_text(body, "name", NAME_LIMIT)?,
        instruction: required_text(body, "instruction", INSTRUCTION_LIMIT)?,
        active,
        timezone: required_text(body, "timezone", TIMEZONE_LIMIT)?,
        // Create only accepts a `once` schedule, and the Bun store
        // forces its policies: `limitPolicy` is always `wait` for a
        // one-off and an omitted `missedPolicy` defaults to
        // `run-once` (it fires once when the host returns, it is not
        // silently dropped). A supplied value is still validated.
        limit_policy: policy_field(body, "limitPolicy", &["wait", "skip"])?
            .map(|_| "wait".to_string())
            .unwrap_or_else(|| "wait".to_string()),
        missed_policy: policy_field(body, "missedPolicy", &["skip", "run-once"])?
            .unwrap_or_else(|| "run-once".to_string()),
        run_in: policy_field(body, "runIn", &["chat", "thread"])?
            .unwrap_or_else(|| "chat".to_string()),
    })
}

/// `POST /v1/routines-once/list` `{owner}` -> `{routines}` with the owner's
/// one-shot routines, newest first, capped at [`LIST_LIMIT`].
pub async fn list(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let owner = owner_of(ctx, body).await?;
    ensure_table(ctx).await?;
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT {SELECT_COLUMNS} FROM projection_routine_once \
             WHERE owner_kind = {kind} AND owner_id = {owner} AND {ONCE_ROW_SQL} \
             ORDER BY created_at DESC, routine_id DESC LIMIT {limit};",
            kind = sql_lit(owner.kind),
            owner = sql_lit(&owner.id),
            limit = LIST_LIMIT,
        ),
    )
    .await?;
    let routines: Vec<Value> = rows.iter().filter_map(routine_wire).collect();
    Ok(json!({"routines": routines}))
}

/// `POST /v1/routines-once/create` `{owner, name, instruction, active,
/// timezone, schedule: once, ...}` -> `{routine}`. The instant must be in
/// the future (400 otherwise) and the owner must stay under [`LIST_LIMIT`].
pub async fn create(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let owner = owner_of(ctx, body).await?;
    ensure_table(ctx).await?;
    let fields = create_fields(body)?;
    let schedule = body
        .get("schedule")
        .ok_or_else(|| invalid_request("schedule is required"))?;
    let schedule = once_schedule(schedule)?;
    let next_run_at = next_instant(&schedule, &fields.timezone)?;
    if owner_rows(ctx, &owner).await? >= LIST_LIMIT as i64 {
        return Err(invalid_request("too many one-off routines"));
    }
    let now = now_rfc3339();
    let routine_id = new_uuid();
    let trigger_id = new_uuid();
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_routine_once \
           (routine_id, owner_kind, owner_id, name, instruction, active, timezone, schedule_json, \
            trigger_id, next_run_at, limit_policy, missed_policy, run_in, created_at, updated_at) \
         VALUES ({routine}, {kind}, {owner}, {name}, {instruction}, {active}, {timezone}, {schedule}, \
           {trigger}, {next}, {limit_policy}, {missed_policy}, {run_in}, {now}, {now});\n\
         COMMIT;\n",
        routine = sql_lit(&routine_id),
        kind = sql_lit(owner.kind),
        owner = sql_lit(&owner.id),
        name = sql_lit(&fields.name),
        instruction = sql_lit(&fields.instruction),
        active = i32::from(fields.active),
        timezone = sql_lit(&fields.timezone),
        schedule = sql_lit(&schedule.to_string()),
        trigger = sql_lit(&trigger_id),
        next = sql_lit(&next_run_at),
        limit_policy = sql_lit(&fields.limit_policy),
        missed_policy = sql_lit(&fields.missed_policy),
        run_in = sql_lit(&fields.run_in),
        now = sql_lit(&now),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: once routine create failed");
        return Err(RpcError::host_error("cannot save the routine"));
    }
    notify_agent(ctx, "routines-changed", &owner.id).await;
    Ok(json!({"routine": load_row(ctx, &owner, &routine_id).await?}))
}

/// `POST /v1/routines-once/update` `{owner, id, name?, instruction?,
/// active?, timezone?, schedule?, ...}` -> `{routine}`. Missing fields keep
/// the stored value; a supplied schedule (or timezone) recomputes
/// `nextRunAt`, and a `once` instant in the past is a 400.
pub async fn update(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let owner = owner_of(ctx, body).await?;
    ensure_table(ctx).await?;
    let routine_id = body_id(body, "id")?;
    let existing = load_row(ctx, &owner, &routine_id).await?;
    let stored = |key: &str| -> Option<String> {
        existing
            .get(key)
            .and_then(Value::as_str)
            .map(str::to_string)
    };
    let pick = |key: &str, max: usize| -> Result<String, RpcError> {
        match text_field(body, key, max)? {
            Some(value) => Ok(value),
            None => stored(key).ok_or_else(|| invalid_request(&format!("{key} is missing"))),
        }
    };
    let name = pick("name", NAME_LIMIT)?;
    let instruction = pick("instruction", INSTRUCTION_LIMIT)?;
    let timezone = pick("timezone", TIMEZONE_LIMIT)?;
    let active = bool_field(body, "active")?
        .or_else(|| existing.get("active").and_then(Value::as_bool))
        .unwrap_or(true);
    let mut limit_policy = policy_field(body, "limitPolicy", &["wait", "skip"])?
        .or_else(|| stored("limitPolicy"))
        .unwrap_or_else(|| "wait".to_string());
    let missed_policy = policy_field(body, "missedPolicy", &["skip", "run-once"])?
        .or_else(|| stored("missedPolicy"));
    let run_in = policy_field(body, "runIn", &["chat", "thread"])?
        .or_else(|| stored("runIn"))
        .unwrap_or_else(|| "chat".to_string());
    let schedule_given = body.get("schedule").filter(|value| !value.is_null());
    let timezone_given = body.get("timezone").is_some_and(|value| !value.is_null());
    let schedule = match schedule_given {
        Some(schedule) => any_schedule(schedule)?,
        None => existing
            .get("trigger")
            .and_then(|trigger| trigger.get("schedule"))
            .cloned()
            .ok_or_else(|| invalid_request("schedule is missing"))?,
    };
    // Same policy rules as create, against the resulting schedule:
    // a one-off always waits out a usage limit, and a row with no
    // stored missed policy takes the schedule's default.
    if schedule.get("kind").and_then(Value::as_str) == Some("once") {
        limit_policy = "wait".to_string();
    }
    let missed_policy = missed_policy.unwrap_or_else(|| {
        openbot_core::routines::MissedPolicy::default_for_schedule(&schedule)
            .as_str()
            .to_string()
    });
    let next_run_at = if schedule_given.is_some() || timezone_given {
        next_instant(&schedule, &timezone)?
    } else {
        existing
            .get("trigger")
            .and_then(|trigger| trigger.get("nextRunAt"))
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_string()
    };
    let trigger_id = existing
        .get("trigger")
        .and_then(|trigger| trigger.get("id"))
        .and_then(Value::as_str)
        .filter(|id| !id.is_empty())
        .map(str::to_string)
        .unwrap_or_else(new_uuid);
    let created_at = stored("createdAt").unwrap_or_else(now_rfc3339);
    let now = now_rfc3339();
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_routine_once \
           (routine_id, owner_kind, owner_id, name, instruction, active, timezone, schedule_json, \
            trigger_id, next_run_at, limit_policy, missed_policy, run_in, created_at, updated_at) \
         VALUES ({routine}, {kind}, {owner}, {name}, {instruction}, {active}, {timezone}, {schedule}, \
           {trigger}, {next}, {limit_policy}, {missed_policy}, {run_in}, {created}, {now}) \
         ON CONFLICT(routine_id) DO UPDATE SET name = excluded.name, \
           instruction = excluded.instruction, active = excluded.active, \
           timezone = excluded.timezone, schedule_json = excluded.schedule_json, \
           next_run_at = excluded.next_run_at, limit_policy = excluded.limit_policy, \
           missed_policy = excluded.missed_policy, run_in = excluded.run_in, \
           updated_at = excluded.updated_at;\n\
         COMMIT;\n",
        routine = sql_lit(&routine_id),
        kind = sql_lit(owner.kind),
        owner = sql_lit(&owner.id),
        name = sql_lit(&name),
        instruction = sql_lit(&instruction),
        active = i32::from(active),
        timezone = sql_lit(&timezone),
        schedule = sql_lit(&schedule.to_string()),
        trigger = sql_lit(&trigger_id),
        next = sql_lit(&next_run_at),
        limit_policy = sql_lit(&limit_policy),
        missed_policy = sql_lit(&missed_policy),
        run_in = sql_lit(&run_in),
        created = sql_lit(&created_at),
        now = sql_lit(&now),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: once routine update failed");
        return Err(RpcError::host_error("cannot save the routine"));
    }
    notify_agent(ctx, "routines-changed", &owner.id).await;
    Ok(json!({"routine": load_row(ctx, &owner, &routine_id).await?}))
}

#[cfg(test)]
mod tests {
    use super::*;
    use chrono::{Duration, Utc};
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

    /// One RPC round-trip with a fresh requestId (the idempotency cache
    /// is process-wide, so reused ids would replay cached frames).
    async fn rpc_frame(ctx: &Ctx, method: &str, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("once-routines-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": method,
                "path": path,
                "body": body,
                "capabilities": ["capability-baseline-v1"],
            },
        });
        let frames = handle_text(ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON")
    }

    fn db_exec(dir: &Path, sql: &str) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        if let Err(err) = conn.execute_batch(sql) {
            panic!("fixture seed failed for {sql}: {err}");
        }
    }

    fn db_query(dir: &Path, sql: &str) -> String {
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

    /// One agent row (the same projection `require_agent` reads). The once
    /// table is intentionally absent: the first call must create it lazily.
    fn agent_fixture_db(dir: &Path) {
        db_exec(
            dir,
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',\
             '2026-01-03T00:00:00.000Z',0,'{\"id\":\"agent-1\",\"threadId\":\"t-1\"}',0);",
        );
    }

    fn owner() -> Value {
        json!({"kind": "agent", "id": "agent-1"})
    }

    /// A date `days` away from today (the host's clock), so tests stay
    /// stable instead of hard-coding a calendar day.
    fn shifted_date(days: i64) -> String {
        (Utc::now() + Duration::days(days))
            .format("%Y-%m-%d")
            .to_string()
    }

    fn create_body(date: &str, time: &str) -> Value {
        json!({
            "owner": owner(),
            "name": "Lembrar do build",
            "instruction": "rodar o build",
            "active": true,
            "timezone": "UTC",
            "schedule": {"kind": "once", "date": date, "time": time},
        })
    }

    #[tokio::test]
    async fn create_is_listed_with_the_once_schedule() {
        let dir = scratch("once-routines-create");
        agent_fixture_db(&dir);
        let ctx = ctx_for(&dir);
        let date = shifted_date(2);

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routines-once/create",
            create_body(&date, "09:30"),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let routine = &frame["result"]["body"]["routine"];
        let id = routine["id"].as_str().expect("routine id").to_string();
        assert_eq!(routine["name"], "Lembrar do build", "{frame}");
        assert_eq!(routine["instruction"], "rodar o build", "{frame}");
        assert_eq!(routine["active"], true, "{frame}");
        assert_eq!(routine["timezone"], "UTC", "{frame}");
        assert_eq!(routine["trigger"]["routineId"], id, "{frame}");
        assert_eq!(routine["trigger"]["schedule"]["kind"], "once", "{frame}");
        assert_eq!(routine["trigger"]["schedule"]["date"], date, "{frame}");
        assert_eq!(routine["trigger"]["schedule"]["time"], "09:30", "{frame}");
        assert!(
            routine["trigger"]["nextRunAt"]
                .as_str()
                .is_some_and(|v| !v.is_empty()),
            "{frame}"
        );
        // A one-off defaults to firing once when the host returns and
        // always waits out a usage limit (the Bun store's defaults).
        assert_eq!(routine["missedPolicy"], "run-once", "{frame}");
        assert_eq!(routine["limitPolicy"], "wait", "{frame}");
        // The table is created lazily and holds exactly the new row.
        assert_eq!(
            db_query(&dir, "SELECT COUNT(*) FROM projection_routine_once;"),
            "1"
        );

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routines-once/list",
            json!({"owner": owner()}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let routines = frame["result"]["body"]["routines"]
            .as_array()
            .expect("routines array");
        assert_eq!(routines.len(), 1, "{frame}");
        assert_eq!(routines[0]["id"], id, "{frame}");
        assert_eq!(routines[0]["trigger"]["schedule"]["date"], date, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn update_changes_the_field_and_the_list_reflects_it() {
        let dir = scratch("once-routines-update");
        agent_fixture_db(&dir);
        let ctx = ctx_for(&dir);
        let date = shifted_date(3);

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routines-once/create",
            create_body(&date, "08:00"),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let id = frame["result"]["body"]["routine"]["id"]
            .as_str()
            .expect("routine id")
            .to_string();

        // Partial update: only the name and the instant change; the rest of
        // the row (instruction, timezone, policies) is kept.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routines-once/update",
            json!({
                "owner": owner(),
                "id": id,
                "name": "Nome novo",
                "schedule": {"kind": "once", "date": date, "time": "18:45"},
            }),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let routine = &frame["result"]["body"]["routine"];
        assert_eq!(routine["id"], id, "{frame}");
        assert_eq!(routine["name"], "Nome novo", "{frame}");
        assert_eq!(routine["instruction"], "rodar o build", "{frame}");
        assert_eq!(routine["timezone"], "UTC", "{frame}");
        assert_eq!(routine["trigger"]["schedule"]["time"], "18:45", "{frame}");

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routines-once/list",
            json!({"owner": owner()}),
        )
        .await;
        let routines = frame["result"]["body"]["routines"]
            .as_array()
            .expect("routines array");
        assert_eq!(routines.len(), 1, "{frame}");
        assert_eq!(routines[0]["name"], "Nome novo", "{frame}");
        assert_eq!(
            routines[0]["trigger"]["schedule"]["time"], "18:45",
            "{frame}"
        );
        // One row, not a second one from the upsert.
        assert_eq!(
            db_query(&dir, "SELECT COUNT(*) FROM projection_routine_once;"),
            "1"
        );

        // A body without `id` is a 400 before any read.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routines-once/update",
            json!({"owner": owner(), "name": "x"}),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn create_in_the_past_is_a_400() {
        let dir = scratch("once-routines-past");
        agent_fixture_db(&dir);
        let ctx = ctx_for(&dir);
        let yesterday = shifted_date(-1);

        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routines-once/create",
            create_body(&yesterday, "09:30"),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");

        // A malformed instant is refused the same way, and nothing is stored.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routines-once/create",
            create_body(&shifted_date(2), "25:00"),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routines-once/list",
            json!({"owner": owner()}),
        )
        .await;
        assert_eq!(frame["result"]["body"]["routines"], json!([]), "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn list_stops_at_the_codec_limit() {
        let dir = scratch("once-routines-limit");
        agent_fixture_db(&dir);
        let ctx = ctx_for(&dir);

        // Creates the table lazily, then bulk-fills one row past the cap.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routines-once/list",
            json!({"owner": owner()}),
        )
        .await;
        assert_eq!(frame["result"]["body"]["routines"], json!([]), "{frame}");
        db_exec(
            &dir,
            &format!(
                "INSERT INTO projection_routine_once \
                   (routine_id, owner_kind, owner_id, name, instruction, active, timezone, \
                    schedule_json, trigger_id, next_run_at, limit_policy, missed_policy, run_in, \
                    created_at, updated_at) \
                 WITH RECURSIVE seq(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM seq \
                   WHERE value < {}) \
                 SELECT 'r' || value, 'agent', 'agent-1', 'n', 'i', 1, 'UTC', \
                   '{{\"kind\":\"once\",\"date\":\"2099-01-01\",\"time\":\"00:00\"}}', \
                   't' || value, '2099-01-01T00:00:00.000Z', 'wait', 'skip', 'chat', \
                   '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z' FROM seq;",
                LIST_LIMIT + 1
            ),
        );
        assert_eq!(
            db_query(&dir, "SELECT COUNT(*) FROM projection_routine_once;"),
            (LIST_LIMIT + 1).to_string()
        );

        // Called directly: 10k routines exceed the transport's 2 MiB frame,
        // which would mask the codec cap behind a 413.
        let body = json!({"owner": owner()});
        let listed = list(&ctx, &body).await.expect("list");
        let routines = listed["routines"].as_array().expect("routines array");
        assert_eq!(
            routines.len(),
            LIST_LIMIT,
            "the list is capped at the codec limit"
        );

        // Create past the cap is refused instead of growing the listing.
        let frame = rpc_frame(
            &ctx,
            "POST",
            "/v1/routines-once/create",
            create_body(&shifted_date(2), "09:30"),
        )
        .await;
        assert_eq!(frame["error"]["status"], 400, "{frame}");
        assert_eq!(frame["error"]["code"], "invalid_request", "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }
}
