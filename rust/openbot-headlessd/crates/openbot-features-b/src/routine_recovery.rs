//! Routine recovery surface — `routine-recovery-v1`
//! (`POST /v1/admin/routine-recovery/routines/list`,
//! `.../routines/save`, `.../runs`).
//!
//! Wire shapes follow `packages/contracts/src/team-protocol/
//! routine-recovery-v1.ts`. The client uses these routes in place of the
//! `events-v1` routine list/save when the host advertises the capability,
//! because they carry `missedPolicy` and the run list keeps the records of
//! missed occurrences (`docs/architecture/events.md`, "Management
//! surfaces").
//!
//! The source of truth is the routine store this host already has:
//! `projection_agent_routines` + `projection_routine_triggers` for list/save
//! and `projection_routine_runs` for runs — the same rows the scheduler in
//! `src/routines.rs` and the app's `/v1/agents/<id>/routines` routes use.
//! A save is an upsert: no `id` creates a routine, an `id` must already
//! exist for that owner (404 otherwise — this host keeps no archive of
//! deleted routines, so there is nothing honest to restore). A save never
//! touches `run_in`, which is not part of this codec: the host keeps its
//! saved place (`chat` for a new routine), exactly as
//! `docs/architecture/agents.md` ("Routine sessions") requires.
//!
//! Honest gaps — a field without a real source in this host is answered
//! with `null`/`[]`, never invented:
//! * `owner.kind == "channel"`: channel routines are not stored here;
//!   list and runs answer `[]`, save answers 404.
//! * `trigger.kind == "webhook"`: the host has no webhook routine store, so
//!   save answers 400 and every listed routine is a `schedule` trigger.
//! * `secret` in the save answer is always `null` (no routine secret store).
//! * `once` schedules exist in the host scheduler but have no variant in
//!   this codec's `routineSchedule`; such rows are left out of the list
//!   instead of being coerced into another kind.
//! * `missed` on a run is present when the stored row carries
//!   `missed_count`, written by the startup settlement
//!   ([`settle_missed_routines`], the Bun store's `skipMissed`).
//!   Statuses/kinds/sources the
//!   codec does not know are dropped the same way (not remapped).
//! * `name` and `instruction` must be non-empty, as the host's own routine
//!   save requires (the codec alone would accept an empty string).
//! * Run fields outside the codec (`agentId`, ...) are not emitted.
//!
//! Module of the `openbot-features-b` crate; it reuses the dispatch helpers
//! (`sqlite_json_rows`, `sqlite_exec`, `sql_lit`, ...) and the routine row
//! loader.

use chrono::Utc;
use openbot_core::threads::{existing_tables, has_table};
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};
use std::fmt::Write as _;

/// `list(routine, 10_000)` in the codec.
const LIST_LIMIT: usize = 10_000;
/// Default `runs` page when the body omits `limit` (same as the app's
/// `/v1/agents/<id>/routines/<id>/runs` route).
const RUNS_DEFAULT_LIMIT: i64 = 50;
/// `runLimit` in the codec: 1..=100.
const RUNS_MAX_LIMIT: i64 = 100;

/// `routineSchedule` variants in `events-v1.ts`; `once` is host-only.
const SCHEDULE_KINDS: [&str; 8] = [
    "hourly", "daily", "weekdays", "weekly", "monthly", "interval", "advanced", "custom",
];
const LIMIT_POLICIES: [&str; 2] = ["wait", "skip"];
const MISSED_POLICIES: [&str; 2] = ["skip", "run-once"];
const RUN_KINDS: [&str; 2] = ["scheduled", "manual"];
const RUN_STATUSES: [&str; 7] = [
    "queued",
    "running",
    "needs-attention",
    "succeeded",
    "failed",
    "interrupted",
    "cancelled",
];
const RUN_SOURCES: [&str; 3] = ["test", "script", "webhook"];

/// The routine columns both queries select (joined with the trigger row).
const ROUTINE_COLUMNS: &str = "r.routine_id, r.agent_id, r.name, r.instruction, r.active, \
     r.timezone, r.created_at, r.updated_at, r.limit_policy, r.missed_policy, \
     t.schedule_json";

/// The run columns the codec carries (the projection row also has
/// `agent_id`, which this codec does not).
const RUN_COLUMNS: &str = "run_id, routine_id, trigger_id, run_kind, scheduled_for, \
     routine_name, instruction, delivery_id, status, error, created_at, updated_at, \
     missed_count, missed_until, run_source";

enum Owner {
    Agent(String),
    /// Channel routines have no store in this host.
    Channel,
}

/// `owner: {kind: "agent"|"channel", id}` from the request body.
fn parse_owner(body: &Value) -> Result<Owner, RpcError> {
    let owner = body
        .get("owner")
        .ok_or_else(|| invalid_request("owner is required"))?;
    let kind = owner
        .get("kind")
        .and_then(Value::as_str)
        .ok_or_else(|| invalid_request("owner.kind is required"))?;
    let id = owner
        .get("id")
        .and_then(Value::as_str)
        .filter(|id| !id.is_empty() && utf16_len_ok(id, 128))
        .ok_or_else(|| invalid_request("owner.id is required"))?;
    match kind {
        "agent" => Ok(Owner::Agent(id.to_string())),
        "channel" => Ok(Owner::Channel),
        _ => Err(invalid_request("owner.kind is invalid")),
    }
}

/// Non-empty column value within the codec's string limit, as-is.
fn column_text(row: &Value, key: &str, max: usize) -> Option<String> {
    row.get(key)
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty() && utf16_len_ok(value, max))
        .map(str::to_string)
}

/// Required column value, cut to the codec's limit (an over-long stored
/// name/instruction is truncated rather than dropped).
fn column_bounded(row: &Value, key: &str, max: usize) -> Option<String> {
    row.get(key)
        .and_then(Value::as_str)
        .map(|value| truncate_utf16(value, max))
}

/// Required request-body string: non-empty, at most `max` chars.
fn required_text(body: &Value, key: &str, max: usize) -> Option<String> {
    body.get(key)
        .and_then(Value::as_str)
        .filter(|text| !text.trim().is_empty() && utf16_len_ok(text, max))
        .map(str::to_string)
}

/// One routine as the codec's `routine` object: the stored schedule becomes
/// a `schedule` trigger (`routineTrigger`), and the trigger's `kind`,
/// `nextRunAt`, `id` and timestamps are not part of this codec.
fn recovery_routine_json(row: &Value) -> Option<Value> {
    let id = column_text(row, "routine_id", 128)?;
    let agent_id = column_text(row, "agent_id", 128)?;
    let name = column_bounded(row, "name", 256)?;
    let instruction = column_bounded(row, "instruction", 100_000)?;
    let timezone = column_text(row, "timezone", 128)?;
    let created_at = column_text(row, "created_at", 64)?;
    let updated_at = column_text(row, "updated_at", 64)?;
    let schedule: Value = row
        .get("schedule_json")
        .and_then(Value::as_str)
        .and_then(|text| serde_json::from_str(text).ok())?;
    // `once` (and anything else outside the codec) has no wire variant.
    let kind = schedule.get("kind").and_then(Value::as_str)?;
    if !SCHEDULE_KINDS.contains(&kind) {
        return None;
    }
    // The host's own defaults (`save_routine`), so an older row without a
    // policy reads as the value the scheduler actually applies.
    let limit_policy = column_text(row, "limit_policy", 16)
        .filter(|value| LIMIT_POLICIES.contains(&value.as_str()))
        .unwrap_or_else(|| "wait".to_string());
    let missed_policy = column_text(row, "missed_policy", 16)
        .filter(|value| MISSED_POLICIES.contains(&value.as_str()))
        .unwrap_or_else(|| "skip".to_string());
    Some(json!({
        "id": id,
        "owner": {"kind": "agent", "id": agent_id},
        "name": name,
        "instruction": instruction,
        "active": row.get("active").and_then(Value::as_i64).unwrap_or(0) != 0,
        "timezone": timezone,
        "trigger": {"kind": "schedule", "schedule": schedule},
        "createdAt": created_at,
        "updatedAt": updated_at,
        "limitPolicy": limit_policy,
        "missedPolicy": missed_policy,
    }))
}

/// One run as the codec's `run` object. Rows whose `kind`/`status`/`source`
/// the codec cannot carry are skipped instead of being relabelled.
fn recovery_run_json(row: &Value) -> Option<Value> {
    let id = column_text(row, "run_id", 128)?;
    let routine_id = column_text(row, "routine_id", 128)?;
    let kind = column_text(row, "run_kind", 32)?;
    if !RUN_KINDS.contains(&kind.as_str()) {
        return None;
    }
    let status = column_text(row, "status", 32)?;
    if !RUN_STATUSES.contains(&status.as_str()) {
        return None;
    }
    let scheduled_for = column_text(row, "scheduled_for", 64)?;
    let routine_name = column_bounded(row, "routine_name", 256)?;
    let instruction = column_bounded(row, "instruction", 200_000)?;
    let created_at = column_text(row, "created_at", 64)?;
    let updated_at = column_text(row, "updated_at", 64)?;
    let error = row
        .get("error")
        .and_then(Value::as_str)
        .map(|text| truncate_utf16(text, 100_000))
        .map(Value::String)
        .unwrap_or(Value::Null);
    let trigger_id = column_text(row, "trigger_id", 128);
    let mut run = json!({
        "id": id,
        "routineId": routine_id,
        "triggerId": trigger_id,
        "kind": kind,
        "scheduledFor": scheduled_for,
        "routineName": routine_name,
        "instruction": instruction,
        "status": status,
        "error": error,
        "createdAt": created_at,
        "updatedAt": updated_at,
    });
    let map = run.as_object_mut()?;
    if let Some(source) =
        column_text(row, "run_source", 16).filter(|value| RUN_SOURCES.contains(&value.as_str()))
    {
        map.insert("source".to_string(), json!(source));
    }
    if let Some(count) = row
        .get("missed_count")
        .and_then(Value::as_i64)
        .filter(|count| *count >= 1)
    {
        map.insert(
            "missed".to_string(),
            json!({"count": count, "until": column_text(row, "missed_until", 64)}),
        );
    }
    if let Some(delivery_id) = column_text(row, "delivery_id", 128) {
        map.insert("deliveryId".to_string(), json!(delivery_id));
    }
    Some(run)
}

/// `POST /v1/admin/routine-recovery/routines/list` `{owner}` -> `routine[]`
/// for that owner, newest first, capped at the codec limit.
pub async fn list_routines(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = match parse_owner(body)? {
        Owner::Agent(id) => id,
        Owner::Channel => return Ok(Value::Array(Vec::new())),
    };
    let tables = existing_tables(
        ctx,
        &["projection_agent_routines", "projection_routine_triggers"],
    )
    .await;
    if !has_table(&tables, "projection_agent_routines")
        || !has_table(&tables, "projection_routine_triggers")
    {
        return Ok(Value::Array(Vec::new()));
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT {ROUTINE_COLUMNS} FROM projection_agent_routines r \
             LEFT JOIN projection_routine_triggers t ON t.routine_id = r.routine_id \
             WHERE r.agent_id = {} \
             ORDER BY r.created_at DESC, r.routine_id DESC LIMIT {LIST_LIMIT};",
            sql_lit(&agent_id),
        ),
    )
    .await?;
    Ok(Value::Array(
        rows.iter().filter_map(recovery_routine_json).collect(),
    ))
}

/// Reject an `advanced` schedule whose fields are out of range instead
/// of letting the core cron builder accept-and-truncate them
/// (`months: [257]` used to become month 1, `days: [300]` day 44,
/// `every 90 minutes` silently `*/59`): a wrong-month cron stored
/// without an error is worse than a 400. Other kinds are already
/// range-checked by the core; only `advanced` casts `as u8` / caps
/// with `min`. (Durable fix belongs in the core builder; this guard
/// keeps every save path in this crate honest.)
pub(crate) fn validate_advanced_schedule(schedule: &Value) -> Result<(), RpcError> {
    if schedule.get("kind").and_then(Value::as_str) != Some("advanced") {
        return Ok(());
    }
    let bad = |field: &str| invalid_request(&format!("schedule.{field} is invalid"));
    let list_in = |value: &Value, key: &str, range: std::ops::RangeInclusive<u64>| {
        value
            .get(key)
            .and_then(Value::as_array)
            .filter(|items| {
                !items.is_empty()
                    && items
                        .iter()
                        .all(|item| item.as_u64().is_some_and(|n| range.contains(&n)))
            })
            .map(|_| ())
            .ok_or_else(|| bad(key))
    };
    list_in(schedule, "months", 1..=12)?;
    let days = schedule.get("days").ok_or_else(|| bad("days"))?;
    match days.get("kind").and_then(Value::as_str) {
        Some("every-day") => {}
        Some("days-of-week") => list_in(days, "days", 0..=6)?,
        Some("days-of-month") => list_in(days, "days", 1..=31)?,
        _ => return Err(bad("days.kind")),
    }
    let time = schedule.get("time").ok_or_else(|| bad("time"))?;
    match time.get("kind").and_then(Value::as_str) {
        Some("at-time") => {}
        Some("every") => {
            let amount = time
                .get("amount")
                .and_then(Value::as_u64)
                .ok_or_else(|| bad("time.amount"))?;
            let max = match time.get("unit").and_then(Value::as_str) {
                Some("minutes") => 59,
                Some("hours") => 23,
                _ => return Err(bad("time.unit")),
            };
            if !(1..=max).contains(&amount) {
                return Err(bad("time.amount"));
            }
        }
        _ => return Err(bad("time.kind")),
    }
    Ok(())
}

/// The stored trigger kind for the save body: this codec only carries
/// schedule and webhook triggers, and the host has no webhook store.
fn save_schedule(body: &Value) -> Result<Value, RpcError> {
    let trigger = body
        .get("trigger")
        .ok_or_else(|| invalid_request("trigger is required"))?;
    match trigger.get("kind").and_then(Value::as_str) {
        Some("schedule") => {
            let schedule = trigger
                .get("schedule")
                .filter(|value| value.is_object())
                .cloned()
                .ok_or_else(|| invalid_request("trigger.schedule is required"))?;
            let kind = schedule
                .get("kind")
                .and_then(Value::as_str)
                .ok_or_else(|| invalid_request("trigger.schedule.kind is required"))?;
            validate_advanced_schedule(&schedule)?;
            if !SCHEDULE_KINDS.contains(&kind) {
                return Err(invalid_request(
                    "that schedule kind is not part of the routine-recovery contract",
                ));
            }
            Ok(schedule)
        }
        Some("webhook") => Err(invalid_request(
            "webhook routines are not stored on this host",
        )),
        _ => Err(invalid_request("trigger.kind is invalid")),
    }
}

/// Optional policy field with the host's own default when absent.
fn policy_field(
    body: &Value,
    key: &str,
    allowed: &[&str],
    default: &str,
) -> Result<String, RpcError> {
    match body.get(key) {
        None | Some(Value::Null) => Ok(default.to_string()),
        Some(Value::String(value)) if allowed.contains(&value.as_str()) => Ok(value.clone()),
        _ => Err(invalid_request(&format!("{key} is invalid"))),
    }
}

/// Optional `id` field (the codec's `identifier`).
fn optional_identifier(body: &Value, key: &str) -> Result<Option<String>, RpcError> {
    match body.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::String(value)) if !value.is_empty() && utf16_len_ok(value, 128) => {
            Ok(Some(value.clone()))
        }
        _ => Err(invalid_request(&format!("{key} is invalid"))),
    }
}

/// One saved routine, read back through the recovery wire.
async fn load_recovery_routine(
    ctx: &Ctx,
    agent_id: &str,
    routine_id: &str,
) -> Result<Value, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT {ROUTINE_COLUMNS} FROM projection_agent_routines r \
             LEFT JOIN projection_routine_triggers t ON t.routine_id = r.routine_id \
             WHERE r.routine_id = {} AND r.agent_id = {} LIMIT 1;",
            sql_lit(routine_id),
            sql_lit(agent_id),
        ),
    )
    .await
    .unwrap_or_default();
    rows.first()
        .and_then(recovery_routine_json)
        .ok_or_else(|| RpcError::host_error("cannot read the saved routine"))
}

/// `POST /v1/admin/routine-recovery/routines/save` `{owner, name,
/// instruction, active, timezone, trigger, id?, limitPolicy?,
/// missedPolicy?}` -> `{routine, secret: null}`.
///
/// Creates without `id`; with `id` the routine must already exist for that
/// owner (404 — this host cannot restore a row it does not have). The
/// schedule is validated by the same cron engine the scheduler uses, so a
/// saved routine has a real next occurrence.
pub async fn save_routine(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = match parse_owner(body)? {
        Owner::Agent(id) => id,
        Owner::Channel => {
            return Err(RpcError::new(
                "not_found",
                "channel routines are not stored on this host",
                404,
            ))
        }
    };
    let name =
        required_text(body, "name", 256).ok_or_else(|| invalid_request("name is required"))?;
    let instruction = required_text(body, "instruction", 100_000)
        .ok_or_else(|| invalid_request("instruction is required"))?;
    let timezone = required_text(body, "timezone", 128)
        .ok_or_else(|| invalid_request("timezone is required"))?;
    let active = body
        .get("active")
        .and_then(Value::as_bool)
        .ok_or_else(|| invalid_request("active is required"))?;
    let schedule = save_schedule(body)?;
    let requested_id = optional_identifier(body, "id")?;
    let existing = match &requested_id {
        Some(id) => Some(load_routine_row(ctx, &agent_id, id).await?),
        None => None,
    };
    // An omitted policy keeps the stored one (the Bun store's
    // `input.missedPolicy ?? current.missedPolicy`); only a new routine
    // gets the schedule's default. Resetting to `skip`/`wait` here
    // would silently change what a restart does to this routine.
    let stored_policy = |key: &str, allowed: &[&str]| {
        existing
            .as_ref()
            .and_then(|routine| routine.get(key))
            .and_then(Value::as_str)
            .filter(|value| allowed.contains(value))
            .map(str::to_string)
    };
    let limit_default =
        stored_policy("limitPolicy", &LIMIT_POLICIES).unwrap_or_else(|| "wait".to_string());
    let missed_default = stored_policy("missedPolicy", &MISSED_POLICIES).unwrap_or_else(|| {
        openbot_core::routines::MissedPolicy::default_for_schedule(&schedule)
            .as_str()
            .to_string()
    });
    let limit_policy = policy_field(body, "limitPolicy", &LIMIT_POLICIES, &limit_default)?;
    let missed_policy = policy_field(body, "missedPolicy", &MISSED_POLICIES, &missed_default)?;

    let now = Utc::now();
    let next = openbot_core::routines::next_occurrence(&schedule, &timezone, now)
        .map_err(|reason| invalid_request(&reason))?;

    let routine_id = requested_id.unwrap_or_else(new_uuid);
    let trigger_id = existing
        .as_ref()
        .and_then(|routine| routine.get("trigger"))
        .and_then(|trigger| trigger.get("id"))
        .and_then(Value::as_str)
        .filter(|id| !id.is_empty())
        .map(str::to_string)
        .unwrap_or_else(new_uuid);
    let now_text = now_rfc3339();
    let next_text = rfc3339_millis(next);
    let created_at = existing
        .as_ref()
        .and_then(|routine| routine.get("createdAt"))
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty())
        .unwrap_or(&now_text)
        .to_string();
    let trigger_created_at = existing
        .as_ref()
        .and_then(|routine| routine.get("trigger"))
        .and_then(|trigger| trigger.get("createdAt"))
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty())
        .unwrap_or(&now_text)
        .to_string();
    // `run_in` is inserted for a new routine and deliberately left alone on
    // conflict: this codec does not carry the run place.
    let script = format!(
        "BEGIN IMMEDIATE;\n\
         INSERT INTO projection_agent_routines \
           (routine_id, agent_id, name, instruction, active, timezone, created_at, updated_at, \
            last_event_sequence, limit_policy, missed_policy, run_in) \
         VALUES ({routine}, {agent}, {name}, {instruction}, {active}, {timezone}, {created}, {now}, \
           COALESCE((SELECT MAX(last_event_sequence) FROM projection_agent_routines), 0) + 1, \
           {limit_policy}, {missed_policy}, 'chat') \
         ON CONFLICT(routine_id) DO UPDATE SET name = excluded.name, \
           instruction = excluded.instruction, active = excluded.active, \
           timezone = excluded.timezone, updated_at = excluded.updated_at, \
           limit_policy = excluded.limit_policy, missed_policy = excluded.missed_policy;\n\
         INSERT INTO projection_routine_triggers \
           (trigger_id, routine_id, schedule_json, next_run_at, created_at, updated_at, last_event_sequence) \
         VALUES ({trigger}, {routine}, {schedule}, {next}, {trigger_created}, {now}, \
           COALESCE((SELECT MAX(last_event_sequence) FROM projection_routine_triggers), 0) + 1) \
         ON CONFLICT(routine_id) DO UPDATE SET schedule_json = excluded.schedule_json, \
           next_run_at = excluded.next_run_at, updated_at = excluded.updated_at;\n\
         COMMIT;\n",
        routine = sql_lit(&routine_id),
        agent = sql_lit(&agent_id),
        name = sql_lit(&name),
        instruction = sql_lit(&instruction),
        active = i32::from(active),
        timezone = sql_lit(&timezone),
        created = sql_lit(&created_at),
        now = sql_lit(&now_text),
        limit_policy = sql_lit(&limit_policy),
        missed_policy = sql_lit(&missed_policy),
        trigger = sql_lit(&trigger_id),
        schedule = sql_lit(&schedule.to_string()),
        next = sql_lit(&next_text),
        trigger_created = sql_lit(&trigger_created_at),
    );
    if sqlite_exec(ctx, &script).await.is_err() {
        eprintln!("rpc: routine recovery save failed");
        return Err(RpcError::host_error("cannot save the routine"));
    }
    let routine = load_recovery_routine(ctx, &agent_id, &routine_id).await?;
    notify_agent(ctx, "routines-changed", &agent_id).await;
    Ok(json!({"routine": routine, "secret": Value::Null}))
}

/// `POST /v1/admin/routine-recovery/runs` `{owner, routineId, limit?}` ->
/// `run[]`, newest first, with the error of a failed run.
pub async fn list_runs(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    let agent_id = match parse_owner(body)? {
        Owner::Agent(id) => id,
        Owner::Channel => return Ok(Value::Array(Vec::new())),
    };
    let routine_id = body
        .get("routineId")
        .and_then(Value::as_str)
        .filter(|id| !id.is_empty() && utf16_len_ok(id, 128))
        .ok_or_else(|| invalid_request("routineId is required"))?;
    let limit = match body.get("limit") {
        None | Some(Value::Null) => RUNS_DEFAULT_LIMIT,
        Some(value) => value
            .as_i64()
            .filter(|limit| (1..=RUNS_MAX_LIMIT).contains(limit))
            .ok_or_else(|| invalid_request("limit is invalid"))?,
    };
    if !has_table(
        &existing_tables(ctx, &["projection_routine_runs"]).await,
        "projection_routine_runs",
    ) {
        return Ok(Value::Array(Vec::new()));
    }
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT {RUN_COLUMNS} FROM projection_routine_runs \
             WHERE routine_id = {} AND agent_id = {} \
             ORDER BY created_at DESC, run_id DESC LIMIT {limit};",
            sql_lit(routine_id),
            sql_lit(&agent_id),
        ),
    )
    .await?;
    Ok(Value::Array(
        rows.iter().filter_map(recovery_run_json).collect(),
    ))
}

/// Outcome of one startup missed-occurrence settlement pass.
#[derive(Debug, Default, Clone, Copy, PartialEq, Eq)]
pub struct MissedSettlementSummary {
    /// Cancelled run rows recording missed occurrences.
    pub recorded: usize,
    /// Triggers advanced past the missed occurrences.
    pub advanced: usize,
    /// One-off routines retired (missed with `skip`, or already ran).
    pub completed: usize,
    /// Occurrences left due for the scheduler to fire exactly once
    /// (`run-once`).
    pub left_due: usize,
    /// Routines whose stored schedule/policy could not be settled;
    /// they are left untouched rather than guessed at.
    pub failed: usize,
}

fn parse_instant(value: Option<&Value>) -> Option<chrono::DateTime<Utc>> {
    value
        .and_then(Value::as_str)
        .and_then(|text| chrono::DateTime::parse_from_rfc3339(text).ok())
        .map(|value| value.with_timezone(&Utc))
}

/// Startup settlement of occurrences that fell due while the host was
/// off — the Bun store's `skipMissed`, which the host must run once at
/// startup, before the scheduler's first tick and under the same lock
/// that serialises ticks, so a `skip` routine never fires late and a
/// `run-once` routine fires exactly once. The decision itself is
/// [`openbot_core::routines::settle_missed`]; this applies it to the
/// stored rows.
///
/// Each routine is applied in one `BEGIN IMMEDIATE` transaction guarded
/// on the trigger still holding the `next_run_at` the decision was made
/// from (and on no missed record for the same first occurrence already
/// existing), so a concurrent settlement, a manual run racing startup,
/// or a second restart cannot record the same missed occurrences or
/// leave the same occurrence due twice. `held` is the restart-hold
/// window whose due occurrences are left alone.
pub async fn settle_missed_routines(
    ctx: &Ctx,
    now: chrono::DateTime<Utc>,
    held: Option<(chrono::DateTime<Utc>, chrono::DateTime<Utc>)>,
) -> MissedSettlementSummary {
    let mut summary = MissedSettlementSummary::default();
    let tables = existing_tables(
        ctx,
        &[
            "projection_agent_routines",
            "projection_routine_triggers",
            "projection_routine_runs",
        ],
    )
    .await;
    if !has_table(&tables, "projection_agent_routines")
        || !has_table(&tables, "projection_routine_triggers")
        || !has_table(&tables, "projection_routine_runs")
    {
        return summary;
    }
    let rows = sqlite_json_rows(
        ctx,
        "SELECT r.routine_id, r.agent_id, r.name, r.instruction, r.timezone, \
                r.missed_policy, t.trigger_id, t.schedule_json, t.next_run_at, \
                (SELECT MAX(scheduled_for) FROM projection_routine_runs \
                  WHERE trigger_id = t.trigger_id AND run_kind = 'scheduled') \
                  AS latest_scheduled \
         FROM projection_agent_routines r \
         JOIN projection_routine_triggers t ON t.routine_id = r.routine_id \
         WHERE r.active = 1 \
         ORDER BY t.next_run_at, t.trigger_id;",
    )
    .await
    .unwrap_or_default();
    let now_text = rfc3339_millis(now);
    for row in &rows {
        let text = |key: &str| row.get(key).and_then(Value::as_str).unwrap_or_default();
        let (routine_id, agent_id, trigger_id) =
            (text("routine_id"), text("agent_id"), text("trigger_id"));
        let schedule: Value = match serde_json::from_str(text("schedule_json")) {
            Ok(schedule) => schedule,
            Err(_) => {
                summary.failed += 1;
                continue;
            }
        };
        let Some(next_run_at) = parse_instant(row.get("next_run_at")) else {
            summary.failed += 1;
            continue;
        };
        let policy = openbot_core::routines::MissedPolicy::parse(text("missed_policy"))
            .unwrap_or_else(|| {
                openbot_core::routines::MissedPolicy::default_for_schedule(&schedule)
            });
        let latest = parse_instant(row.get("latest_scheduled")).filter(|ran| *ran >= next_run_at);
        let settlement = match openbot_core::routines::settle_missed(
            &schedule,
            text("timezone"),
            policy,
            next_run_at,
            latest,
            now,
            held,
        ) {
            Ok(Some(settlement)) => settlement,
            Ok(None) => continue,
            Err(reason) => {
                eprintln!("rpc: routine {routine_id} missed settlement failed: {reason}");
                summary.failed += 1;
                continue;
            }
        };
        if settlement.fire_at.is_some() {
            summary.left_due += 1;
        }
        if settlement.record.is_none() && settlement.advance_to.is_none() && !settlement.complete {
            // Left due as stored (`run-once`, single occurrence).
            continue;
        }
        let old_next = text("next_run_at").to_string();
        let guard = format!(
            "EXISTS (SELECT 1 FROM projection_routine_triggers t \
                      JOIN projection_agent_routines r \
                        ON r.routine_id = t.routine_id \
                      WHERE t.routine_id = {routine} \
                        AND t.trigger_id = {trigger} \
                        AND t.next_run_at = {old_next} AND r.active = 1)",
            routine = sql_lit(routine_id),
            trigger = sql_lit(trigger_id),
            old_next = sql_lit(&old_next),
        );
        let mut script = String::from("BEGIN IMMEDIATE;\n");
        if let Some(record) = &settlement.record {
            let _ = writeln!(
                script,
                "INSERT INTO projection_routine_runs \
                   (run_id, routine_id, agent_id, trigger_id, run_kind, scheduled_for, \
                    routine_name, instruction, delivery_id, status, error, created_at, \
                    updated_at, last_event_sequence, missed_count, missed_until, run_source) \
                 SELECT {run}, {routine}, {agent}, {trigger}, 'scheduled', {first}, \
                        {name}, {instruction}, NULL, 'cancelled', NULL, {now}, {now}, \
                        COALESCE((SELECT MAX(last_event_sequence) \
                                   FROM projection_routine_runs), 0) + 1, \
                        {count}, {until}, NULL \
                 WHERE {guard} \
                   AND NOT EXISTS (SELECT 1 FROM projection_routine_runs \
                                    WHERE trigger_id = {trigger} \
                                      AND scheduled_for = {first} \
                                      AND missed_count IS NOT NULL);",
                run = sql_lit(&new_uuid()),
                routine = sql_lit(routine_id),
                agent = sql_lit(agent_id),
                trigger = sql_lit(trigger_id),
                first = sql_lit(&rfc3339_millis(record.first)),
                name = sql_lit(text("name")),
                instruction = sql_lit(text("instruction")),
                now = sql_lit(&now_text),
                count = record.count,
                until = match record.until {
                    Some(until) => sql_lit(&rfc3339_millis(until)),
                    None => "NULL".to_string(),
                },
            );
        }
        if let Some(advance_to) = settlement.advance_to {
            let _ = writeln!(
                script,
                "UPDATE projection_routine_triggers \
                 SET next_run_at = {next}, updated_at = {now} \
                 WHERE routine_id = {routine} AND trigger_id = {trigger} \
                   AND next_run_at = {old_next};",
                next = sql_lit(&rfc3339_millis(advance_to)),
                now = sql_lit(&now_text),
                routine = sql_lit(routine_id),
                trigger = sql_lit(trigger_id),
                old_next = sql_lit(&old_next),
            );
        }
        if settlement.complete {
            let _ = writeln!(
                script,
                "UPDATE projection_agent_routines \
                 SET active = 0, updated_at = {now} \
                 WHERE routine_id = {routine} AND active = 1 AND {guard};",
                now = sql_lit(&now_text),
                routine = sql_lit(routine_id),
            );
        }
        script.push_str("COMMIT;\n");
        if sqlite_exec(ctx, &script).await.is_err() {
            eprintln!("rpc: routine {routine_id} missed settlement write failed");
            summary.failed += 1;
            continue;
        }
        if settlement.record.is_some() {
            summary.recorded += 1;
        }
        if settlement.advance_to.is_some() {
            summary.advanced += 1;
        }
        if settlement.complete {
            summary.completed += 1;
        }
        notify_agent(ctx, "routines-changed", agent_id).await;
    }
    summary
}

#[cfg(test)]
mod tests {
    use super::*;
    use openbot_core::acp::Acp;
    use std::{
        path::{Path, PathBuf},
        sync::Arc,
    };

    #[test]
    fn advanced_schedule_out_of_range_is_rejected_not_truncated() {
        let ok = json!({"kind": "advanced", "months": [1, 12],
            "days": {"kind": "days-of-month", "days": [1, 31]},
            "time": {"kind": "every", "amount": 59, "unit": "minutes"}});
        assert!(validate_advanced_schedule(&ok).is_ok());
        assert!(validate_advanced_schedule(&json!({"kind": "daily", "time": "09:00"})).is_ok());
        for bad in [
            json!({"kind": "advanced", "months": [257],
                "days": {"kind": "every-day"}, "time": {"kind": "at-time", "time": "09:00"}}),
            json!({"kind": "advanced", "months": [0],
                "days": {"kind": "every-day"}, "time": {"kind": "at-time", "time": "09:00"}}),
            json!({"kind": "advanced", "months": [6],
                "days": {"kind": "days-of-month", "days": [300]},
                "time": {"kind": "at-time", "time": "09:00"}}),
            json!({"kind": "advanced", "months": [6],
                "days": {"kind": "days-of-week", "days": [7]},
                "time": {"kind": "at-time", "time": "09:00"}}),
            json!({"kind": "advanced", "months": [6],
                "days": {"kind": "every-day"},
                "time": {"kind": "every", "amount": 90, "unit": "minutes"}}),
            json!({"kind": "advanced", "months": [],
                "days": {"kind": "every-day"}, "time": {"kind": "at-time", "time": "09:00"}}),
        ] {
            assert!(validate_advanced_schedule(&bad).is_err(), "{bad}");
        }
    }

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

    async fn rpc_frame(ctx: &Ctx, path: &str, body: Value) -> Value {
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("recovery-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": "POST",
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

    fn fixture_db(dir: &Path) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        conn.execute_batch(
            "CREATE TABLE projection_agent_routines (routine_id TEXT PRIMARY KEY, \
             agent_id TEXT NOT NULL, name TEXT NOT NULL, instruction TEXT NOT NULL, \
             active INTEGER NOT NULL, timezone TEXT NOT NULL, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL, \
             limit_policy TEXT NOT NULL DEFAULT 'wait', \
             missed_policy TEXT NOT NULL DEFAULT 'skip', \
             run_in TEXT NOT NULL DEFAULT 'chat');\
             CREATE TABLE projection_routine_triggers (trigger_id TEXT PRIMARY KEY, \
             routine_id TEXT NOT NULL, schedule_json TEXT NOT NULL, next_run_at TEXT NOT NULL, \
             created_at TEXT NOT NULL, updated_at TEXT NOT NULL, \
             last_event_sequence INTEGER NOT NULL, UNIQUE(routine_id));\
             CREATE TABLE projection_routine_runs (run_id TEXT PRIMARY KEY, \
             routine_id TEXT NOT NULL, agent_id TEXT NOT NULL, trigger_id TEXT, \
             run_kind TEXT NOT NULL, scheduled_for TEXT NOT NULL, routine_name TEXT NOT NULL, \
             instruction TEXT NOT NULL, delivery_id TEXT, status TEXT NOT NULL, error TEXT, \
             created_at TEXT NOT NULL, updated_at TEXT NOT NULL, \
             last_event_sequence INTEGER NOT NULL, missed_count INTEGER, missed_until TEXT, \
             run_source TEXT);\
             INSERT INTO projection_agent_routines VALUES \
             ('routine-1','agent-1','Digest','send the digest',0,'UTC',\
             '2026-01-01T00:00:00.000Z','2026-01-02T00:00:00.000Z',1,'skip','run-once','thread'),\
             ('routine-once','agent-1','Once','run once',1,'UTC',\
             '2026-01-01T00:00:00.000Z','2026-01-02T00:00:00.000Z',1,'wait','skip','chat');\
             INSERT INTO projection_routine_triggers VALUES \
             ('trigger-1','routine-1','{\"kind\":\"daily\",\"time\":\"09:00\"}',\
             '2026-01-03T12:00:00.000Z','2026-01-01T00:00:00.000Z','2026-01-02T00:00:00.000Z',1),\
             ('trigger-once','routine-once','{\"kind\":\"once\",\"date\":\"2026-01-05\",\"time\":\"09:00\"}',\
             '2026-01-05T09:00:00.000Z','2026-01-01T00:00:00.000Z','2026-01-02T00:00:00.000Z',1);\
             INSERT INTO projection_routine_runs VALUES \
             ('run-1','routine-1','agent-1','trigger-1','scheduled','2026-01-02T12:00:00.000Z',\
             'Digest','send the digest',NULL,'failed','boom',\
             '2026-01-02T12:00:01.000Z','2026-01-02T12:00:02.000Z',1,2,\
             '2026-01-02T13:00:00.000Z','test'),\
             ('run-2','routine-1','agent-1','trigger-1','scheduled','2026-01-01T12:00:00.000Z',\
             'Digest','send the digest',NULL,'succeeded',NULL,\
             '2026-01-01T12:00:01.000Z','2026-01-01T12:00:02.000Z',1,NULL,NULL,NULL);",
        )
        .expect("routine recovery fixture");
    }

    #[tokio::test]
    async fn list_returns_the_codec_shape_or_an_empty_array() {
        let empty = scratch("recovery-list-empty");
        let ctx = ctx_for(&empty);
        let frame = rpc_frame(
            &ctx,
            "/v1/admin/routine-recovery/routines/list",
            json!({"owner": {"kind": "agent", "id": "agent-1"}}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        assert_eq!(frame["result"]["body"], json!([]), "{frame}");
        let _ = std::fs::remove_dir_all(&empty);

        let dir = scratch("recovery-list");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);
        let frame = rpc_frame(
            &ctx,
            "/v1/admin/routine-recovery/routines/list",
            json!({"owner": {"kind": "agent", "id": "agent-1"}}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let routines = frame["result"]["body"]
            .as_array()
            .cloned()
            .unwrap_or_default();
        // The `once` routine has no variant in this codec and is left out.
        assert_eq!(routines.len(), 1, "{frame}");
        let routine = &routines[0];
        assert_eq!(routine["id"], "routine-1");
        assert_eq!(routine["owner"], json!({"kind": "agent", "id": "agent-1"}));
        assert_eq!(routine["name"], "Digest");
        assert_eq!(routine["instruction"], "send the digest");
        assert_eq!(routine["active"], false);
        assert_eq!(routine["timezone"], "UTC");
        assert_eq!(
            routine["trigger"],
            json!({"kind": "schedule", "schedule": {"kind": "daily", "time": "09:00"}})
        );
        assert_eq!(routine["createdAt"], "2026-01-01T00:00:00.000Z");
        assert_eq!(routine["updatedAt"], "2026-01-02T00:00:00.000Z");
        assert_eq!(routine["limitPolicy"], "skip");
        assert_eq!(routine["missedPolicy"], "run-once");

        // A channel owner has no routine store here: honest empty list.
        let channel = rpc_frame(
            &ctx,
            "/v1/admin/routine-recovery/routines/list",
            json!({"owner": {"kind": "channel", "id": "channel-1"}}),
        )
        .await;
        assert_eq!(channel["result"]["body"], json!([]), "{channel}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    fn save_body(id: Option<&str>, missed: &str) -> Value {
        let mut body = json!({
            "owner": {"kind": "agent", "id": "agent-1"},
            "name": "Morning",
            "instruction": "say good morning",
            "active": true,
            "timezone": "UTC",
            "trigger": {"kind": "schedule", "schedule": {"kind": "daily", "time": "08:00"}},
            "missedPolicy": missed,
        });
        if let Some(id) = id {
            body["id"] = json!(id);
        }
        body
    }

    #[tokio::test]
    async fn save_of_an_unknown_routine_is_a_404() {
        let dir = scratch("recovery-save-404");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);
        let frame = rpc_frame(
            &ctx,
            "/v1/admin/routine-recovery/routines/save",
            save_body(Some("routine-missing"), "skip"),
        )
        .await;
        assert_eq!(frame["error"]["status"], 404, "{frame}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn save_creates_then_updates_the_same_routine() {
        let dir = scratch("recovery-save");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let created = rpc_frame(
            &ctx,
            "/v1/admin/routine-recovery/routines/save",
            save_body(None, "run-once"),
        )
        .await;
        assert_eq!(created["result"]["status"], 200, "{created}");
        let body = &created["result"]["body"];
        assert_eq!(body["secret"], Value::Null, "{created}");
        let routine = &body["routine"];
        let id = routine["id"].as_str().expect("new routine id").to_string();
        assert_ne!(id, "routine-1");
        assert_eq!(routine["owner"], json!({"kind": "agent", "id": "agent-1"}));
        assert_eq!(routine["name"], "Morning");
        assert_eq!(routine["active"], true);
        assert_eq!(routine["limitPolicy"], "wait");
        assert_eq!(routine["missedPolicy"], "run-once");
        let created_at = routine["createdAt"]
            .as_str()
            .expect("createdAt")
            .to_string();

        let updated = rpc_frame(
            &ctx,
            "/v1/admin/routine-recovery/routines/save",
            save_body(Some(&id), "skip"),
        )
        .await;
        assert_eq!(updated["result"]["status"], 200, "{updated}");
        let routine = &updated["result"]["body"]["routine"];
        assert_eq!(routine["id"], id.as_str(), "{updated}");
        assert_eq!(routine["missedPolicy"], "skip", "{updated}");
        // A save keeps the routine's creation time.
        assert_eq!(routine["createdAt"], created_at, "{updated}");

        // The update is visible in the list, once.
        let listed = rpc_frame(
            &ctx,
            "/v1/admin/routine-recovery/routines/list",
            json!({"owner": {"kind": "agent", "id": "agent-1"}}),
        )
        .await;
        let routines = listed["result"]["body"]
            .as_array()
            .cloned()
            .unwrap_or_default();
        assert_eq!(routines.len(), 2, "{listed}");
        assert!(routines.iter().any(|entry| entry["id"] == id.as_str()));

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn save_rejects_invalid_bodies_and_channel_owners() {
        let dir = scratch("recovery-save-invalid");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);
        let path = "/v1/admin/routine-recovery/routines/save";

        for body in [
            json!({}),
            json!({"owner": {"kind": "nope", "id": "agent-1"}}),
            json!({"owner": {"kind": "agent", "id": "agent-1"}, "name": "x"}),
            {
                let mut body = save_body(None, "skip");
                body["active"] = json!("yes");
                body
            },
            {
                let mut body = save_body(None, "skip");
                body["missedPolicy"] = json!("never");
                body
            },
            {
                let mut body = save_body(None, "skip");
                body["trigger"] = json!({"kind": "webhook", "eventType": null, "filters": []});
                body
            },
            {
                let mut body = save_body(None, "skip");
                body["trigger"] = json!({"kind": "schedule", "schedule": {"kind": "once", "date": "2026-01-05", "time": "09:00"}});
                body
            },
        ] {
            let frame = rpc_frame(&ctx, path, body.clone()).await;
            assert_eq!(frame["error"]["status"], 400, "body {body}: {frame}");
        }

        let channel = rpc_frame(&ctx, path, {
            let mut body = save_body(None, "skip");
            body["owner"] = json!({"kind": "channel", "id": "channel-1"});
            body
        })
        .await;
        assert_eq!(channel["error"]["status"], 404, "{channel}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn runs_returns_the_run_array_with_the_error() {
        let dir = scratch("recovery-runs");
        fixture_db(&dir);
        let ctx = ctx_for(&dir);

        let frame = rpc_frame(
            &ctx,
            "/v1/admin/routine-recovery/runs",
            json!({"owner": {"kind": "agent", "id": "agent-1"}, "routineId": "routine-1"}),
        )
        .await;
        assert_eq!(frame["result"]["status"], 200, "{frame}");
        let runs = frame["result"]["body"]
            .as_array()
            .cloned()
            .unwrap_or_default();
        assert_eq!(runs.len(), 2, "{frame}");
        // Newest first; the failed run carries its error for diagnosis.
        assert_eq!(runs[0]["id"], "run-1");
        assert_eq!(runs[0]["routineId"], "routine-1");
        assert_eq!(runs[0]["triggerId"], "trigger-1");
        assert_eq!(runs[0]["kind"], "scheduled");
        assert_eq!(runs[0]["scheduledFor"], "2026-01-02T12:00:00.000Z");
        assert_eq!(runs[0]["routineName"], "Digest");
        assert_eq!(runs[0]["instruction"], "send the digest");
        assert_eq!(runs[0]["status"], "failed");
        assert_eq!(runs[0]["error"], "boom");
        assert_eq!(runs[0]["source"], "test");
        assert_eq!(
            runs[0]["missed"],
            json!({"count": 2, "until": "2026-01-02T13:00:00.000Z"})
        );
        assert_eq!(runs[0]["triggerId"], "trigger-1");
        assert_eq!(runs[1]["id"], "run-2");
        assert_eq!(runs[1]["status"], "succeeded");
        assert_eq!(runs[1]["error"], Value::Null);
        assert!(runs[1].get("source").is_none(), "no source stored");

        // Limit is honoured and validated; unknown routine reads as [].
        let limited = rpc_frame(
            &ctx,
            "/v1/admin/routine-recovery/runs",
            json!({"owner": {"kind": "agent", "id": "agent-1"}, "routineId": "routine-1", "limit": 1}),
        )
        .await;
        assert_eq!(
            limited["result"]["body"].as_array().map(Vec::len),
            Some(1),
            "{limited}"
        );
        let bad_limit = rpc_frame(
            &ctx,
            "/v1/admin/routine-recovery/runs",
            json!({"owner": {"kind": "agent", "id": "agent-1"}, "routineId": "routine-1", "limit": 101}),
        )
        .await;
        assert_eq!(bad_limit["error"]["status"], 400, "{bad_limit}");
        let unknown = rpc_frame(
            &ctx,
            "/v1/admin/routine-recovery/runs",
            json!({"owner": {"kind": "agent", "id": "agent-1"}, "routineId": "nope"}),
        )
        .await;
        assert_eq!(unknown["result"]["body"], json!([]), "{unknown}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn body_without_an_owner_is_a_400() {
        let dir = scratch("recovery-bad-body");
        let ctx = ctx_for(&dir);
        for path in [
            "/v1/admin/routine-recovery/routines/list",
            "/v1/admin/routine-recovery/runs",
        ] {
            let frame = rpc_frame(&ctx, path, json!({"owner": "agent-1"})).await;
            assert_eq!(frame["error"]["status"], 400, "{path}: {frame}");
        }
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn settle_missed_records_skip_and_leaves_run_once_due() {
        let dir = scratch("recovery-settle");
        fixture_db(&dir);
        // routine-1 is inactive in the fixture; make three active
        // routines that fell due while the host was off.
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        conn.execute_batch(
            "UPDATE projection_agent_routines SET active = 1, missed_policy = 'skip' \
              WHERE routine_id = 'routine-1';\
             UPDATE projection_routine_triggers \
                SET next_run_at = '2026-12-07T09:00:00.000Z' WHERE routine_id = 'routine-1';\
             DELETE FROM projection_routine_runs;\
             INSERT INTO projection_agent_routines VALUES \
             ('routine-2','agent-1','Once-ish','run it',1,'UTC',\
             '2026-01-01T00:00:00.000Z','2026-01-02T00:00:00.000Z',1,'wait','run-once','chat');\
             INSERT INTO projection_routine_triggers VALUES \
             ('trigger-2','routine-2','{\"kind\":\"daily\",\"time\":\"09:00\"}',\
             '2026-12-07T09:00:00.000Z','2026-01-01T00:00:00.000Z','2026-01-02T00:00:00.000Z',1);",
        )
        .expect("settle fixture");
        drop(conn);
        let ctx = ctx_for(&dir);
        let now = chrono::DateTime::parse_from_rfc3339("2026-12-10T10:00:00Z")
            .unwrap()
            .with_timezone(&Utc);
        let summary = settle_missed_routines(&ctx, now, None).await;
        // skip: 4 missed recorded, trigger advanced past now.
        // run-once: 3 recorded, newest left due. The fixture `once`
        // routine (skip, due 2026-01-05) records 1 and retires.
        assert_eq!(summary.recorded, 3, "{summary:?}");
        assert_eq!(summary.advanced, 2, "{summary:?}");
        assert_eq!(summary.completed, 1, "{summary:?}");
        assert_eq!(summary.left_due, 1, "{summary:?}");
        assert_eq!(summary.failed, 0, "{summary:?}");

        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("reopen fixture db");
        let missed: Vec<(String, i64, Option<String>, String)> = conn
            .prepare(
                "SELECT routine_id, missed_count, missed_until, scheduled_for \
                 FROM projection_routine_runs WHERE missed_count IS NOT NULL \
                 ORDER BY routine_id",
            )
            .unwrap()
            .query_map([], |row| {
                Ok((row.get(0)?, row.get(1)?, row.get(2)?, row.get(3)?))
            })
            .unwrap()
            .collect::<Result<_, _>>()
            .unwrap();
        assert_eq!(
            missed,
            vec![
                (
                    "routine-1".to_string(),
                    4,
                    Some("2026-12-10T09:00:00.000Z".to_string()),
                    "2026-12-07T09:00:00.000Z".to_string(),
                ),
                (
                    "routine-2".to_string(),
                    3,
                    Some("2026-12-09T09:00:00.000Z".to_string()),
                    "2026-12-07T09:00:00.000Z".to_string(),
                ),
                (
                    "routine-once".to_string(),
                    1,
                    None,
                    "2026-01-05T09:00:00.000Z".to_string(),
                ),
            ]
        );
        let next: Vec<(String, String, i64)> = conn
            .prepare(
                "SELECT t.routine_id, t.next_run_at, r.active \
                 FROM projection_routine_triggers t \
                 JOIN projection_agent_routines r ON r.routine_id = t.routine_id \
                 ORDER BY t.routine_id",
            )
            .unwrap()
            .query_map([], |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)))
            .unwrap()
            .collect::<Result<_, _>>()
            .unwrap();
        assert_eq!(
            next,
            vec![
                (
                    "routine-1".to_string(),
                    "2026-12-11T09:00:00.000Z".to_string(),
                    1
                ),
                (
                    "routine-2".to_string(),
                    "2026-12-10T09:00:00.000Z".to_string(),
                    1
                ),
                (
                    "routine-once".to_string(),
                    "2026-01-05T09:00:00.000Z".to_string(),
                    0
                ),
            ]
        );
        drop(conn);
        // A second startup before the tick records nothing again: the
        // run-once occurrence is still simply left due.
        let summary = settle_missed_routines(&ctx, now, None).await;
        assert_eq!(summary.recorded, 0, "{summary:?}");
        assert_eq!(summary.completed, 0, "{summary:?}");
        assert_eq!(summary.left_due, 1, "{summary:?}");
        let _ = std::fs::remove_dir_all(&dir);
    }
}
