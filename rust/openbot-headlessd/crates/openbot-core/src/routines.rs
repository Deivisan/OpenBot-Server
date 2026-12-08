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

/// `advanced` is months × days × time; it maps onto cron directly.
fn advanced_cron(value: &Value) -> Result<String, String> {
    let months = list_of(value, "months", |item| item.as_u64().map(|n| n as u8))?;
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
            let amount = time
                .get("amount")
                .and_then(Value::as_u64)
                .filter(|amount| (1..=100_000).contains(amount))
                .ok_or_else(|| "schedule.time.amount is invalid".to_string())?;
            match time.get("unit").and_then(Value::as_str) {
                Some("minutes") => (format!("*/{}", amount.min(59)), "*".to_string()),
                Some("hours") => ("0".to_string(), format!("*/{}", amount.min(23))),
                _ => return Err("schedule.time.unit is invalid".to_string()),
            }
        }
        _ => return Err("schedule.time.kind is invalid".to_string()),
    };
    let days = value
        .get("days")
        .ok_or_else(|| "schedule.days is required".to_string())?;
    let (day_field, weekday_field) = match days.get("kind").and_then(Value::as_str) {
        Some("every-day") => ("*".to_string(), "*".to_string()),
        Some("days-of-week") => (
            "*".to_string(),
            join(&list_of(days, "days", |item| {
                item.as_u64().map(|n| n as u8)
            })?),
        ),
        Some("days-of-month") => (
            join(&list_of(days, "days", |item| {
                item.as_u64().map(|n| n as u8)
            })?),
            "*".to_string(),
        ),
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
}
