//! Routine schedules: `projection_agent_routines` + `projection_routine_triggers`.
//!
//! The app speaks `RoutineSchedule` (contracts/ipc-routines.ts). The host has to
//! answer two questions for it: when does this routine fire next
//! (`trigger.nextRunAt`) and which routines are due right now. Both are answered
//! here, in the routine's own timezone (`chrono-tz`), so a `daily 09:00` in
//! `America/Sao_Paulo` fires at 12:00Z and keeps firing at 12:00Z across a DST
//! change instead of drifting.
//!
//! Schedules that are plain cron (`hourly`, `daily`, `weekdays`, `weekly`,
//! `monthly`, `advanced`, `custom`) all become a five-field cron spec and go
//! through [`CronSpec::next_after`]; `interval` uses its anchor and `once` is a
//! single local instant.

use chrono::{DateTime, Datelike, Duration, LocalResult, NaiveDate, NaiveDateTime, TimeZone, Utc};
use chrono_tz::Tz;
use serde_json::Value;

/// How far ahead we are willing to look for the next occurrence (a leap-year
/// `monthly` on the 29th still fits comfortably).
const HORIZON_DAYS: i64 = 800;

#[derive(Debug, Clone)]
struct CronSpec {
    minutes: Vec<u8>,
    hours: Vec<u8>,
    days: Vec<u8>,
    months: Vec<u8>,
    weekdays: Vec<u8>,
    /// `true` when the field was `*`, which changes how day/day-of-week combine.
    days_any: bool,
    weekdays_any: bool,
}

fn parse_field(field: &str, min: u8, max: u8) -> Result<(Vec<u8>, bool), String> {
    let mut values = Vec::new();
    let mut any = false;
    for part in field.split(',') {
        let part = part.trim();
        if part.is_empty() {
            return Err("empty cron field".to_string());
        }
        let (range, step) = match part.split_once('/') {
            Some((range, step)) => {
                let step: u8 = step.parse().map_err(|_| "invalid cron step".to_string())?;
                if step == 0 {
                    return Err("cron step cannot be zero".to_string());
                }
                (range, Some(step))
            }
            None => (part, None),
        };
        let (start, end) = if range == "*" {
            any = true;
            (min, max)
        } else if let Some((start, end)) = range.split_once('-') {
            let start: u8 = start
                .parse()
                .map_err(|_| "invalid cron range".to_string())?;
            let end: u8 = end.parse().map_err(|_| "invalid cron range".to_string())?;
            if start < min || end > max || start > end {
                return Err("cron range out of bounds".to_string());
            }
            (start, end)
        } else {
            let value: u8 = range
                .parse()
                .map_err(|_| "invalid cron value".to_string())?;
            if value < min || value > max {
                return Err("cron value out of bounds".to_string());
            }
            (value, value)
        };
        let step = step.unwrap_or(1);
        let mut value = start;
        loop {
            if !values.contains(&value) {
                values.push(value);
            }
            match value.checked_add(step) {
                Some(next) if next <= end => value = next,
                _ => break,
            }
        }
    }
    if values.is_empty() {
        return Err("empty cron field".to_string());
    }
    values.sort_unstable();
    Ok((values, any))
}

impl CronSpec {
    fn parse(expression: &str) -> Result<Self, String> {
        let fields: Vec<&str> = expression.split_whitespace().collect();
        if fields.len() != 5 {
            return Err("a schedule needs five cron fields".to_string());
        }
        let (minutes, _) = parse_field(fields[0], 0, 59)?;
        let (hours, _) = parse_field(fields[1], 0, 23)?;
        let (days, days_any) = parse_field(fields[2], 1, 31)?;
        let (months, _) = parse_field(fields[3], 1, 12)?;
        let (weekdays, weekdays_any) = parse_field(fields[4], 0, 6)?;
        Ok(Self {
            minutes,
            hours,
            days,
            months,
            weekdays,
            days_any,
            weekdays_any,
        })
    }

    fn day_matches(&self, date: NaiveDate) -> bool {
        if !self.months.contains(&(date.month() as u8)) {
            return false;
        }
        let dom = self.days.contains(&(date.day() as u8));
        let dow = self
            .weekdays
            .contains(&(date.weekday().num_days_from_sunday() as u8));
        if self.days_any {
            dow
        } else if self.weekdays_any {
            dom
        } else {
            // Standard cron: both restricted means either one may match.
            dom || dow
        }
    }

    /// First instant strictly after `after`, resolved in `tz`.
    fn next_after(&self, tz: Tz, after: DateTime<Utc>) -> Result<DateTime<Utc>, String> {
        let start = after.with_timezone(&tz);
        let start_date = start.date_naive();
        for offset in 0..=HORIZON_DAYS {
            let Some(date) = start_date.checked_add_signed(Duration::days(offset)) else {
                break;
            };
            if !self.day_matches(date) {
                continue;
            }
            for hour in &self.hours {
                for minute in &self.minutes {
                    let Some(naive) = date.and_hms_opt(u32::from(*hour), u32::from(*minute), 0)
                    else {
                        continue;
                    };
                    let Some(instant) = resolve_local(tz, naive) else {
                        // Local time inside a DST gap: this occurrence is skipped.
                        continue;
                    };
                    if instant > after {
                        return Ok(instant);
                    }
                }
            }
        }
        Err("no occurrence within the horizon".to_string())
    }
}

/// Local wall-clock time to instant, tolerating a DST gap (`None`) and an
/// ambiguous hour (first occurrence wins).
fn resolve_local(tz: Tz, naive: NaiveDateTime) -> Option<DateTime<Utc>> {
    match tz.from_local_datetime(&naive) {
        LocalResult::Single(value) => Some(value.with_timezone(&Utc)),
        LocalResult::Ambiguous(first, _) => Some(first.with_timezone(&Utc)),
        LocalResult::None => None,
    }
}

fn parse_time(text: &str) -> Result<(u8, u8), String> {
    let (hour, minute) = text
        .split_once(':')
        .ok_or_else(|| "time must be HH:MM".to_string())?;
    let hour: u8 = hour.parse().map_err(|_| "invalid hour".to_string())?;
    let minute: u8 = minute.parse().map_err(|_| "invalid minute".to_string())?;
    if hour > 23 || minute > 59 {
        return Err("time out of range".to_string());
    }
    Ok((hour, minute))
}

fn list_of<T: Copy>(
    value: &Value,
    key: &str,
    map: impl Fn(&Value) -> Option<T>,
) -> Result<Vec<T>, String> {
    let array = value
        .get(key)
        .and_then(Value::as_array)
        .ok_or_else(|| format!("schedule.{key} must be a list"))?;
    let values: Vec<T> = array.iter().filter_map(map).collect();
    if values.len() != array.len() || values.is_empty() {
        return Err(format!("schedule.{key} is invalid"));
    }
    Ok(values)
}

fn join(values: &[u8]) -> String {
    values
        .iter()
        .map(u8::to_string)
        .collect::<Vec<_>>()
        .join(",")
}

/// One `advanced` list field, range-checked at the root: an
/// out-of-range entry is an error, never a truncated cast
/// (`months: [257]` used to become month 1, `days: [300]` day 44).
/// The feature crates validate the same ranges on their save paths;
/// this keeps every other caller (stored/legacy schedules reaching
/// `next_occurrence`) honest too.
fn list_of_u8_in(
    value: &Value,
    key: &str,
    range: std::ops::RangeInclusive<u64>,
) -> Result<Vec<u8>, String> {
    list_of(value, key, |item| {
        item.as_u64().filter(|n| range.contains(n)).map(|n| n as u8)
    })
}

/// `advanced` is months × days × time; it maps onto cron directly.
fn advanced_cron(value: &Value) -> Result<String, String> {
    let months = list_of_u8_in(value, "months", 1..=12)?;
    let time = value
        .get("time")
        .ok_or_else(|| "schedule.time is required".to_string())?;
    let (minute_field, hour_field) = match time.get("kind").and_then(Value::as_str) {
        Some("at-time") => {
            let (hour, minute) = parse_time(
                time.get("time")
                    .and_then(Value::as_str)
                    .ok_or_else(|| "schedule.time.time is required".to_string())?,
            )?;
            (minute.to_string(), hour.to_string())
        }
        Some("every") => {
            // No silent cap: `every 90 minutes` is not `*/59`.  A cron
            // step cannot express amounts past the field size, so they
            // are rejected instead of firing at a different cadence.
            let max = match time.get("unit").and_then(Value::as_str) {
                Some("minutes") => 59,
                Some("hours") => 23,
                _ => return Err("schedule.time.unit is invalid".to_string()),
            };
            let amount = time
                .get("amount")
                .and_then(Value::as_u64)
                .filter(|amount| (1..=max).contains(amount))
                .ok_or_else(|| "schedule.time.amount is invalid".to_string())?;
            match time.get("unit").and_then(Value::as_str) {
                Some("minutes") => (format!("*/{amount}"), "*".to_string()),
                _ => ("0".to_string(), format!("*/{amount}")),
            }
        }
        _ => return Err("schedule.time.kind is invalid".to_string()),
    };
    let days = value
        .get("days")
        .ok_or_else(|| "schedule.days is required".to_string())?;
    let (day_field, weekday_field) = match days.get("kind").and_then(Value::as_str) {
        Some("every-day") => ("*".to_string(), "*".to_string()),
        Some("days-of-week") => ("*".to_string(), join(&list_of_u8_in(days, "days", 0..=6)?)),
        Some("days-of-month") => (join(&list_of_u8_in(days, "days", 1..=31)?), "*".to_string()),
        _ => return Err("schedule.days.kind is invalid".to_string()),
    };
    Ok(format!(
        "{minute_field} {hour_field} {day_field} {month_field} {weekday_field}",
        month_field = join(&months)
    ))
}

/// The cron expression behind a schedule, or `None` for `interval`/`once`.
fn schedule_cron(schedule: &Value) -> Result<Option<String>, String> {
    let kind = schedule
        .get("kind")
        .and_then(Value::as_str)
        .ok_or_else(|| "schedule.kind is required".to_string())?;
    let expression = match kind {
        "hourly" => {
            let minute = schedule.get("minute").and_then(Value::as_u64).unwrap_or(0);
            if minute > 59 {
                return Err("schedule.minute is invalid".to_string());
            }
            format!("{minute} * * * *")
        }
        "daily" => {
            let (hour, minute) = parse_time(
                schedule
                    .get("time")
                    .and_then(Value::as_str)
                    .ok_or_else(|| "schedule.time is required".to_string())?,
            )?;
            format!("{minute} {hour} * * *")
        }
        "weekdays" => {
            let (hour, minute) = parse_time(
                schedule
                    .get("time")
                    .and_then(Value::as_str)
                    .ok_or_else(|| "schedule.time is required".to_string())?,
            )?;
            format!("{minute} {hour} * * 1-5")
        }
        "weekly" => {
            let weekday = schedule
                .get("weekday")
                .and_then(Value::as_u64)
                .filter(|day| *day <= 6)
                .ok_or_else(|| "schedule.weekday is invalid".to_string())?;
            let (hour, minute) = parse_time(
                schedule
                    .get("time")
                    .and_then(Value::as_str)
                    .ok_or_else(|| "schedule.time is required".to_string())?,
            )?;
            format!("{minute} {hour} * * {weekday}")
        }
        "monthly" => {
            let day = schedule
                .get("day")
                .and_then(Value::as_u64)
                .filter(|day| (1..=31).contains(day))
                .ok_or_else(|| "schedule.day is invalid".to_string())?;
            let (hour, minute) = parse_time(
                schedule
                    .get("time")
                    .and_then(Value::as_str)
                    .ok_or_else(|| "schedule.time is required".to_string())?,
            )?;
            format!("{minute} {hour} {day} * *")
        }
        "advanced" => advanced_cron(schedule)?,
        "custom" => schedule
            .get("expression")
            .and_then(Value::as_str)
            .ok_or_else(|| "schedule.expression is required".to_string())?
            .trim()
            .to_string(),
        "interval" | "once" => return Ok(None),
        other => return Err(format!("unknown schedule kind: {other}")),
    };
    Ok(Some(expression))
}

/// First instant after `after` at which the schedule fires.
pub fn next_occurrence(
    schedule: &Value,
    timezone: &str,
    after: DateTime<Utc>,
) -> Result<DateTime<Utc>, String> {
    let tz: Tz = timezone
        .parse()
        .map_err(|_| format!("unknown timezone: {timezone}"))?;
    match schedule.get("kind").and_then(Value::as_str) {
        Some("once") => {
            let date = schedule
                .get("date")
                .and_then(Value::as_str)
                .ok_or_else(|| "schedule.date is required".to_string())?;
            let (hour, minute) = parse_time(
                schedule
                    .get("time")
                    .and_then(Value::as_str)
                    .ok_or_else(|| "schedule.time is required".to_string())?,
            )?;
            let date = NaiveDate::parse_from_str(date, "%Y-%m-%d")
                .map_err(|_| "schedule.date must be YYYY-MM-DD".to_string())?;
            let naive = date
                .and_hms_opt(u32::from(hour), u32::from(minute), 0)
                .ok_or_else(|| "schedule time is invalid".to_string())?;
            let instant = resolve_local(tz, naive)
                .ok_or_else(|| "that local time does not exist".to_string())?;
            if instant <= after {
                return Err("that one-off time has already passed".to_string());
            }
            Ok(instant)
        }
        Some("interval") => {
            let amount = schedule
                .get("amount")
                .and_then(Value::as_u64)
                .filter(|amount| (1..=100_000).contains(amount))
                .ok_or_else(|| "schedule.amount is invalid".to_string())?;
            let unit_ms: i64 = match schedule.get("unit").and_then(Value::as_str) {
                Some("minutes") => 60_000,
                Some("hours") => 3_600_000,
                Some("days") => 86_400_000,
                _ => return Err("schedule.unit is invalid".to_string()),
            };
            let step = Duration::milliseconds(unit_ms * amount as i64);
            let anchor = schedule
                .get("anchorAt")
                .and_then(Value::as_str)
                .and_then(|text| DateTime::parse_from_rfc3339(text).ok())
                .map(|value| value.with_timezone(&Utc))
                .ok_or_else(|| "schedule.anchorAt is invalid".to_string())?;
            if after < anchor {
                return Ok(anchor);
            }
            let elapsed = after - anchor;
            let steps = elapsed.num_milliseconds() / step.num_milliseconds() + 1;
            Ok(anchor + step * steps as i32)
        }
        _ => {
            let expression = schedule_cron(schedule)?.unwrap_or_default();
            let spec = CronSpec::parse(&expression)?;
            spec.next_after(tz, after)
        }
    }
}

/// `ROUTINE_MISSED_COUNT_LIMIT` in the contracts: a stored count above
/// this reads as "more than 999" in the app.
pub const ROUTINE_MISSED_COUNT_LIMIT: i64 = 999;
/// The Bun store walks at most this many missed occurrences before it
/// reports the count as truncated (`MISSED_WALK_LIMIT`).
const MISSED_WALK_LIMIT: i64 = ROUTINE_MISSED_COUNT_LIMIT + 1;

/// What happens to occurrences that fell due while the host was off
/// (`missedPolicy`): `skip` records them as missed and never fires them
/// late; `run-once` records all but the newest and leaves that one due
/// so the scheduler fires it exactly once when the host is back.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum MissedPolicy {
    Skip,
    RunOnce,
}

impl MissedPolicy {
    pub fn parse(value: &str) -> Option<Self> {
        match value {
            "skip" => Some(Self::Skip),
            "run-once" => Some(Self::RunOnce),
            _ => None,
        }
    }

    pub fn as_str(self) -> &'static str {
        match self {
            Self::Skip => "skip",
            Self::RunOnce => "run-once",
        }
    }

    /// The Bun store's default when a save omits the policy: a one-off
    /// runs once when the host returns, a recurring routine skips.
    pub fn default_for_schedule(schedule: &Value) -> Self {
        if schedule.get("kind").and_then(Value::as_str) == Some("once") {
            Self::RunOnce
        } else {
            Self::Skip
        }
    }
}

/// One cancelled run row recording missed occurrences: `scheduledFor` is
/// `first`, `missed_count` is `count`, and `missed_until` is `until`
/// (`None` when a single occurrence was missed, as the Bun store
/// writes it).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct MissedRecord {
    pub first: DateTime<Utc>,
    pub count: i64,
    pub until: Option<DateTime<Utc>>,
}

/// The startup settlement for one routine (the Bun store's `skipMissed`,
/// run once when the host starts, before the scheduler ticks): record
/// `record` if present, move the trigger to `advance_to` if present,
/// retire the routine when `complete` is set, and leave the occurrence
/// at `fire_at` due for the scheduler to fire exactly once.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct MissedSettlement {
    pub record: Option<MissedRecord>,
    pub advance_to: Option<DateTime<Utc>>,
    pub complete: bool,
    pub fire_at: Option<DateTime<Utc>>,
}

struct MissedOccurrences {
    count: i64,
    truncated: bool,
    last: DateTime<Utc>,
    previous: Option<DateTime<Utc>>,
    next: DateTime<Utc>,
}

/// Occurrences in `[first, now]`, walking at most `MISSED_WALK_LIMIT`
/// of them; past that the newest two are found by searching widening
/// windows backwards from `now` (the Bun store's `missedOccurrences`),
/// so `last`/`previous`/`next` stay exact while `count` saturates.
fn missed_occurrences(
    schedule: &Value,
    timezone: &str,
    first: DateTime<Utc>,
    now: DateTime<Utc>,
) -> Result<MissedOccurrences, String> {
    let step = |after: DateTime<Utc>| next_occurrence(schedule, timezone, after);
    let mut previous = None;
    let mut last = first;
    let mut count: i64 = 1;
    let mut next = step(last)?;
    while next <= now && count < MISSED_WALK_LIMIT {
        previous = Some(last);
        last = next;
        count += 1;
        next = step(last)?;
    }
    if next > now {
        return Ok(MissedOccurrences {
            count,
            truncated: false,
            last,
            previous,
            next,
        });
    }
    // Truncated: more than the walk limit fell due. Find the newest
    // occurrence at or before `now` (and the one before it) without
    // walking the whole backlog.
    const HOUR_MS: i64 = 3_600_000;
    for window_ms in [
        Some(HOUR_MS),
        Some(24 * HOUR_MS),
        Some(32 * 24 * HOUR_MS),
        Some(400 * 24 * HOUR_MS),
        None,
    ] {
        let start = match window_ms {
            Some(window) => {
                let floor = now - Duration::milliseconds(window);
                if floor > last {
                    floor
                } else {
                    last
                }
            }
            None => last,
        };
        let mut newest = if start == last { Some(last) } else { None };
        let mut before = if start == last { previous } else { None };
        let mut cursor = step(start)?;
        while cursor <= now {
            before = newest;
            newest = Some(cursor);
            cursor = step(cursor)?;
        }
        if let (Some(last), Some(previous)) = (newest, before) {
            return Ok(MissedOccurrences {
                count,
                truncated: true,
                last,
                previous: Some(previous),
                next: cursor,
            });
        }
    }
    Err("the missed routine occurrences could not be found".to_string())
}

/// Collapse every occurrence at or before `now` into the newest one
/// (the Bun scheduler's `collapseMissedOccurrences`): returns
/// `(scheduledFor, nextRunAt)` — the run fires once for `scheduledFor`
/// and the trigger advances to `nextRunAt`, strictly after `now`.
pub fn collapse_missed_occurrences(
    schedule: &Value,
    timezone: &str,
    from: DateTime<Utc>,
    now: DateTime<Utc>,
) -> Result<(DateTime<Utc>, DateTime<Utc>), String> {
    if from > now {
        return Ok((from, next_occurrence(schedule, timezone, from)?));
    }
    let missed = missed_occurrences(schedule, timezone, from, now)?;
    Ok((missed.last, missed.next))
}

/// Settle one active routine at host startup, exactly as the Bun
/// store's `skipMissed` does. `next_run_at` is the stored trigger,
/// `latest_scheduled_run` is the newest `scheduledFor` of a scheduled
/// run at or after `next_run_at` (so a restart after the run was
/// recorded does not record or fire it again), and `held` is a
/// restart-hold window inside which due occurrences are left alone.
/// `Ok(None)` means nothing changes.
pub fn settle_missed(
    schedule: &Value,
    timezone: &str,
    policy: MissedPolicy,
    next_run_at: DateTime<Utc>,
    latest_scheduled_run: Option<DateTime<Utc>>,
    now: DateTime<Utc>,
    held: Option<(DateTime<Utc>, DateTime<Utc>)>,
) -> Result<Option<MissedSettlement>, String> {
    if let Some((since, until)) = held {
        if next_run_at >= since && next_run_at <= until {
            return Ok(None);
        }
    }
    let leave = |fire_at| MissedSettlement {
        record: None,
        advance_to: None,
        complete: false,
        fire_at,
    };
    if schedule.get("kind").and_then(Value::as_str) == Some("once") {
        if next_run_at > now {
            return Ok(None);
        }
        if latest_scheduled_run.is_some() {
            // Already ran: retire instead of firing or recording again.
            return Ok(Some(MissedSettlement {
                record: None,
                advance_to: None,
                complete: true,
                fire_at: None,
            }));
        }
        return Ok(Some(match policy {
            // Left due: the scheduler fires it once when it ticks.
            MissedPolicy::RunOnce => leave(Some(next_run_at)),
            MissedPolicy::Skip => MissedSettlement {
                record: Some(MissedRecord {
                    first: next_run_at,
                    count: 1,
                    until: None,
                }),
                advance_to: None,
                complete: true,
                fire_at: None,
            },
        }));
    }
    if next_run_at > now {
        // Realign a stored trigger that is not the schedule's next
        // occurrence (timezone/schedule drift), as the Bun store does.
        let next = next_occurrence(schedule, timezone, now)?;
        return Ok((next != next_run_at).then_some(MissedSettlement {
            record: None,
            advance_to: Some(next),
            complete: false,
            fire_at: None,
        }));
    }
    let first = match latest_scheduled_run {
        Some(ran) => next_occurrence(schedule, timezone, ran)?,
        None => next_run_at,
    };
    if first > now {
        return Ok(Some(MissedSettlement {
            record: None,
            advance_to: Some(first),
            complete: false,
            fire_at: None,
        }));
    }
    let missed = missed_occurrences(schedule, timezone, first, now)?;
    Ok(Some(match policy {
        MissedPolicy::RunOnce => match missed.previous {
            // A single missed occurrence: leave it due, fire it once,
            // record nothing.
            None => leave(Some(missed.last)),
            Some(previous) => {
                let count = if missed.truncated {
                    missed.count
                } else {
                    missed.count - 1
                };
                MissedSettlement {
                    record: Some(MissedRecord {
                        first,
                        count,
                        until: (count > 1).then_some(previous),
                    }),
                    // The newest missed occurrence stays due and fires
                    // exactly once; the rest are only recorded.
                    advance_to: Some(missed.last),
                    complete: false,
                    fire_at: Some(missed.last),
                }
            }
        },
        MissedPolicy::Skip => MissedSettlement {
            record: Some(MissedRecord {
                first,
                count: missed.count,
                until: (missed.count > 1).then_some(missed.last),
            }),
            advance_to: Some(missed.next),
            complete: false,
            fire_at: None,
        },
    }))
}

/// The schedule's canonical cron expression (for docs/tests), if it has one.
#[cfg(test)]
pub fn cron_expression(schedule: &Value) -> Result<Option<String>, String> {
    schedule_cron(schedule)
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn at(text: &str) -> DateTime<Utc> {
        DateTime::parse_from_rfc3339(text)
            .unwrap()
            .with_timezone(&Utc)
    }

    #[test]
    fn daily_time_respects_the_timezone() {
        let schedule = json!({"kind": "daily", "time": "09:00"});
        let next =
            next_occurrence(&schedule, "America/Sao_Paulo", at("2026-12-07T10:00:00Z")).unwrap();
        // 10:00Z is 07:00 in São Paulo (UTC-3), so today's 09:00 local is next.
        assert_eq!(next.to_rfc3339(), "2026-12-07T12:00:00+00:00");
        let tomorrow =
            next_occurrence(&schedule, "America/Sao_Paulo", at("2026-12-07T13:00:00Z")).unwrap();
        assert_eq!(tomorrow.to_rfc3339(), "2026-12-08T12:00:00+00:00");
    }

    #[test]
    fn hourly_uses_the_minute_field() {
        let schedule = json!({"kind": "hourly", "minute": 15});
        let next = next_occurrence(&schedule, "UTC", at("2026-12-07T10:20:00Z")).unwrap();
        assert_eq!(next.to_rfc3339(), "2026-12-07T11:15:00+00:00");
    }

    #[test]
    fn weekdays_skip_the_weekend() {
        let schedule = json!({"kind": "weekdays", "time": "08:30"});
        // Friday 2026-12-11 after 08:30 -> Monday the 14th.
        let next = next_occurrence(&schedule, "UTC", at("2026-12-11T09:00:00Z")).unwrap();
        assert_eq!(next.to_rfc3339(), "2026-12-14T08:30:00+00:00");
    }

    #[test]
    fn weekly_picks_the_weekday() {
        let schedule = json!({"kind": "weekly", "weekday": 3, "time": "07:00"});
        let next = next_occurrence(&schedule, "UTC", at("2026-12-07T00:00:00Z")).unwrap();
        // 2026-12-07 is a Monday; the next Wednesday is the 9th.
        assert_eq!(next.to_rfc3339(), "2026-12-09T07:00:00+00:00");
    }

    #[test]
    fn monthly_and_interval_and_once() {
        let monthly = json!({"kind": "monthly", "day": 1, "time": "00:00"});
        let next = next_occurrence(&monthly, "UTC", at("2026-12-07T00:00:00Z")).unwrap();
        assert_eq!(next.to_rfc3339(), "2027-01-01T00:00:00+00:00");

        let interval = json!({
            "kind": "interval",
            "amount": 2,
            "unit": "hours",
            "anchorAt": "2026-12-07T00:00:00Z"
        });
        let next = next_occurrence(&interval, "UTC", at("2026-12-07T03:10:00Z")).unwrap();
        assert_eq!(next.to_rfc3339(), "2026-12-07T04:00:00+00:00");

        let once = json!({"kind": "once", "date": "2026-12-24", "time": "18:00"});
        let next = next_occurrence(&once, "UTC", at("2026-12-07T00:00:00Z")).unwrap();
        assert_eq!(next.to_rfc3339(), "2026-12-24T18:00:00+00:00");
        assert!(next_occurrence(&once, "UTC", at("2026-12-25T00:00:00Z")).is_err());
    }

    #[test]
    fn advanced_and_custom_expand_to_cron() {
        let advanced = json!({
            "kind": "advanced",
            "months": [1, 7],
            "days": {"kind": "days-of-month", "days": [10]},
            "time": {"kind": "at-time", "time": "06:45"}
        });
        assert_eq!(
            cron_expression(&advanced).unwrap().as_deref(),
            Some("45 6 10 1,7 *")
        );
        let next = next_occurrence(&advanced, "UTC", at("2026-12-07T00:00:00Z")).unwrap();
        assert_eq!(next.to_rfc3339(), "2027-01-10T06:45:00+00:00");

        let custom = json!({"kind": "custom", "expression": "*/20 9-17 * * 1-5"});
        let next = next_occurrence(&custom, "UTC", at("2026-12-07T09:25:00Z")).unwrap();
        assert_eq!(next.to_rfc3339(), "2026-12-07T09:40:00+00:00");
    }

    #[test]
    fn advanced_out_of_range_is_rejected_not_truncated() {
        // Boundary values still expand.
        let ok = json!({"kind": "advanced", "months": [1, 12],
            "days": {"kind": "days-of-month", "days": [1, 31]},
            "time": {"kind": "every", "amount": 59, "unit": "minutes"}});
        assert_eq!(
            cron_expression(&ok).unwrap().as_deref(),
            Some("*/59 * 1,31 1,12 *")
        );
        let ok_hours = json!({"kind": "advanced", "months": [6],
            "days": {"kind": "days-of-week", "days": [0, 6]},
            "time": {"kind": "every", "amount": 23, "unit": "hours"}});
        assert_eq!(
            cron_expression(&ok_hours).unwrap().as_deref(),
            Some("0 */23 * 6 0,6")
        );
        // Out of range is an error at the root, not a truncated cast
        // (257 -> month 1, 300 -> day 44) or a capped step (90 -> */59).
        for bad in [
            json!({"kind": "advanced", "months": [257],
                "days": {"kind": "every-day"}, "time": {"kind": "at-time", "time": "09:00"}}),
            json!({"kind": "advanced", "months": [0],
                "days": {"kind": "every-day"}, "time": {"kind": "at-time", "time": "09:00"}}),
            json!({"kind": "advanced", "months": [13],
                "days": {"kind": "every-day"}, "time": {"kind": "at-time", "time": "09:00"}}),
            json!({"kind": "advanced", "months": [6],
                "days": {"kind": "days-of-month", "days": [300]},
                "time": {"kind": "at-time", "time": "09:00"}}),
            json!({"kind": "advanced", "months": [6],
                "days": {"kind": "days-of-month", "days": [0]},
                "time": {"kind": "at-time", "time": "09:00"}}),
            json!({"kind": "advanced", "months": [6],
                "days": {"kind": "days-of-week", "days": [7]},
                "time": {"kind": "at-time", "time": "09:00"}}),
            json!({"kind": "advanced", "months": [6],
                "days": {"kind": "every-day"},
                "time": {"kind": "every", "amount": 90, "unit": "minutes"}}),
            json!({"kind": "advanced", "months": [6],
                "days": {"kind": "every-day"},
                "time": {"kind": "every", "amount": 24, "unit": "hours"}}),
            json!({"kind": "advanced", "months": [6],
                "days": {"kind": "every-day"},
                "time": {"kind": "every", "amount": 0, "unit": "minutes"}}),
        ] {
            assert!(cron_expression(&bad).is_err(), "{bad}");
            assert!(
                next_occurrence(&bad, "UTC", at("2026-12-07T00:00:00Z")).is_err(),
                "{bad}"
            );
        }
    }

    #[test]
    fn bad_schedules_are_rejected() {
        assert!(next_occurrence(
            &json!({"kind": "daily", "time": "25:00"}),
            "UTC",
            Utc::now()
        )
        .is_err());
        assert!(next_occurrence(
            &json!({"kind": "daily", "time": "09:00"}),
            "Mars/Olympus",
            Utc::now()
        )
        .is_err());
        assert!(next_occurrence(
            &json!({"kind": "custom", "expression": "* * *"}),
            "UTC",
            Utc::now()
        )
        .is_err());
        assert!(next_occurrence(&json!({"kind": "nope"}), "UTC", Utc::now()).is_err());
    }

    #[test]
    fn dst_change_keeps_the_wall_clock() {
        // Lisbon jumps 01:00 -> 02:00 local on 2026-03-29, so 01:30 does not
        // exist that day; the occurrence is skipped, not shifted, and the next
        // one is 01:30 WEST (UTC+1) on the 30th.
        let schedule = json!({"kind": "daily", "time": "01:30"});
        let next = next_occurrence(&schedule, "Europe/Lisbon", at("2026-03-28T12:00:00Z")).unwrap();
        assert_eq!(next.to_rfc3339(), "2026-03-30T00:30:00+00:00");
    }

    #[test]
    fn missed_policy_skip_records_and_never_fires_late() {
        let schedule = json!({"kind": "daily", "time": "09:00"});
        // Due Mon 09:00, host back Thu 10:00: Mon/Tue/Wed/Thu missed.
        let settled = settle_missed(
            &schedule,
            "UTC",
            MissedPolicy::Skip,
            at("2026-12-07T09:00:00Z"),
            None,
            at("2026-12-10T10:00:00Z"),
            None,
        )
        .unwrap()
        .unwrap();
        let record = settled.record.unwrap();
        assert_eq!(record.first, at("2026-12-07T09:00:00Z"));
        assert_eq!(record.count, 4);
        assert_eq!(record.until, Some(at("2026-12-10T09:00:00Z")));
        assert_eq!(settled.advance_to, Some(at("2026-12-11T09:00:00Z")));
        assert_eq!(settled.fire_at, None);
        assert!(!settled.complete);
    }

    #[test]
    fn missed_policy_run_once_fires_only_the_newest() {
        let schedule = json!({"kind": "daily", "time": "09:00"});
        let settled = settle_missed(
            &schedule,
            "UTC",
            MissedPolicy::RunOnce,
            at("2026-12-07T09:00:00Z"),
            None,
            at("2026-12-10T10:00:00Z"),
            None,
        )
        .unwrap()
        .unwrap();
        let record = settled.record.unwrap();
        assert_eq!(record.count, 3);
        assert_eq!(record.until, Some(at("2026-12-09T09:00:00Z")));
        assert_eq!(settled.advance_to, Some(at("2026-12-10T09:00:00Z")));
        assert_eq!(settled.fire_at, Some(at("2026-12-10T09:00:00Z")));
        // Exactly two missed: one recorded (until stays null), one fires.
        let settled = settle_missed(
            &schedule,
            "UTC",
            MissedPolicy::RunOnce,
            at("2026-12-09T09:00:00Z"),
            None,
            at("2026-12-10T10:00:00Z"),
            None,
        )
        .unwrap()
        .unwrap();
        let record = settled.record.unwrap();
        assert_eq!(record.count, 1);
        assert_eq!(record.until, None);
        assert_eq!(settled.fire_at, Some(at("2026-12-10T09:00:00Z")));
        // A single missed occurrence fires with no record at all.
        let settled = settle_missed(
            &schedule,
            "UTC",
            MissedPolicy::RunOnce,
            at("2026-12-10T09:00:00Z"),
            None,
            at("2026-12-10T10:00:00Z"),
            None,
        )
        .unwrap()
        .unwrap();
        assert_eq!(settled.record, None);
        assert_eq!(settled.advance_to, None);
        assert_eq!(settled.fire_at, Some(at("2026-12-10T09:00:00Z")));
    }

    #[test]
    fn missed_policy_once_and_restart_dedup() {
        let schedule = json!({"kind": "once", "date": "2026-12-07", "time": "09:00"});
        let due = at("2026-12-07T09:00:00Z");
        let now = at("2026-12-10T10:00:00Z");
        // Default for a one-off is run-once: left due, fires once.
        assert_eq!(
            MissedPolicy::default_for_schedule(&schedule),
            MissedPolicy::RunOnce
        );
        assert_eq!(
            MissedPolicy::default_for_schedule(&json!({"kind": "daily", "time": "09:00"})),
            MissedPolicy::Skip
        );
        let settled = settle_missed(
            &schedule,
            "UTC",
            MissedPolicy::RunOnce,
            due,
            None,
            now,
            None,
        )
        .unwrap()
        .unwrap();
        assert_eq!(settled.fire_at, Some(due));
        assert!(!settled.complete);
        // Skip records one missed occurrence and retires the routine.
        let settled = settle_missed(&schedule, "UTC", MissedPolicy::Skip, due, None, now, None)
            .unwrap()
            .unwrap();
        assert!(settled.complete);
        assert_eq!(settled.fire_at, None);
        assert_eq!(settled.record.unwrap().count, 1);
        // Already ran before the restart: retire, never fire/record again.
        let settled = settle_missed(
            &schedule,
            "UTC",
            MissedPolicy::RunOnce,
            due,
            Some(due),
            now,
            None,
        )
        .unwrap()
        .unwrap();
        assert!(settled.complete);
        assert_eq!(settled.record, None);
        assert_eq!(settled.fire_at, None);
        // A recurring routine whose newest occurrence already ran only
        // advances past it.
        let daily = json!({"kind": "daily", "time": "09:00"});
        let settled = settle_missed(
            &daily,
            "UTC",
            MissedPolicy::Skip,
            at("2026-12-07T09:00:00Z"),
            Some(at("2026-12-10T09:00:00Z")),
            now,
            None,
        )
        .unwrap()
        .unwrap();
        assert_eq!(settled.record, None);
        assert_eq!(settled.advance_to, Some(at("2026-12-11T09:00:00Z")));
        // A restart hold leaves a due occurrence untouched.
        assert_eq!(
            settle_missed(
                &daily,
                "UTC",
                MissedPolicy::Skip,
                at("2026-12-10T09:00:00Z"),
                None,
                now,
                Some((at("2026-12-10T00:00:00Z"), at("2026-12-11T00:00:00Z"))),
            )
            .unwrap(),
            None
        );
    }

    #[test]
    fn missed_policy_truncated_count_and_collapse() {
        // Hourly for ~50 days: far past the 999 display limit.
        let schedule = json!({"kind": "hourly", "minute": 0});
        let now = at("2026-12-10T10:30:00Z");
        let settled = settle_missed(
            &schedule,
            "UTC",
            MissedPolicy::Skip,
            at("2026-10-20T09:00:00Z"),
            None,
            now,
            None,
        )
        .unwrap()
        .unwrap();
        let record = settled.record.unwrap();
        assert_eq!(record.count, MISSED_WALK_LIMIT);
        assert_eq!(record.until, Some(at("2026-12-10T10:00:00Z")));
        assert_eq!(settled.advance_to, Some(at("2026-12-10T11:00:00Z")));
        let settled = settle_missed(
            &schedule,
            "UTC",
            MissedPolicy::RunOnce,
            at("2026-10-20T09:00:00Z"),
            None,
            now,
            None,
        )
        .unwrap()
        .unwrap();
        let record = settled.record.unwrap();
        assert_eq!(record.count, MISSED_WALK_LIMIT);
        assert_eq!(record.until, Some(at("2026-12-10T09:00:00Z")));
        assert_eq!(settled.fire_at, Some(at("2026-12-10T10:00:00Z")));
        // Collapse fires once for the newest occurrence at or before now.
        let (scheduled_for, next) = collapse_missed_occurrences(
            &schedule,
            "UTC",
            at("2026-12-07T09:00:00Z"),
            at("2026-12-07T12:30:00Z"),
        )
        .unwrap();
        assert_eq!(scheduled_for, at("2026-12-07T12:00:00Z"));
        assert_eq!(next, at("2026-12-07T13:00:00Z"));
    }
}
