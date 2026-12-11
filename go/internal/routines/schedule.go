package routines

import (
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	// The IANA database, embedded: the static host binary cannot rely on
	// the OS zoneinfo (the Rust host uses chrono-tz, also compiled in).
	// LoadLocation falls back to this database when the system one is
	// missing, so a routine's timezone resolves on any machine.
	_ "time/tzdata"
)

// tzWarned tracks timezones already warned about (LoadLocation only
// fails for unknown names now that tzdata is embedded; warn once).
var tzWarned sync.Map

// nextOccurrenceTzWarnOnce logs an unknown-timezone fallback once per
// name: the routine keeps firing in UTC instead of being retired.
func nextOccurrenceTzWarnOnce(timezone string) {
	if _, loaded := tzWarned.LoadOrStore(timezone, true); !loaded {
		log.Printf("routines: unknown timezone %q, running in UTC", timezone)
	}
}

// HorizonDays is how far ahead NextOccurrence looks for the next firing
// (a leap-year `monthly` on the 29th still fits comfortably). Mirrors the
// Rust host's HORIZON_DAYS.
const HorizonDays = 800

// ScheduleKinds are the schedule kinds the contracts accept.
var ScheduleKinds = []string{
	"hourly", "daily", "weekdays", "weekly", "monthly",
	"interval", "once", "advanced", "custom",
}

// DecodeSchedule decodes a schedule JSON document (the `schedule_json`
// column) into a field map. It must be a JSON object.
func DecodeSchedule(data []byte) (map[string]any, error) {
	var schedule map[string]any
	if err := json.Unmarshal(data, &schedule); err != nil {
		return nil, fmt.Errorf("routines: schedule is not a JSON object: %w", err)
	}
	if schedule == nil {
		return nil, fmt.Errorf("routines: schedule is not a JSON object")
	}
	return schedule, nil
}

// ScheduleKind returns the schedule's kind ("" when absent or not a string).
func ScheduleKind(schedule map[string]any) string {
	kind, _ := schedule["kind"].(string)
	return kind
}

func scheduleString(schedule map[string]any, key string) (string, bool) {
	value, ok := schedule[key].(string)
	return value, ok
}

func scheduleNumber(schedule map[string]any, key string) (int64, bool) {
	switch value := schedule[key].(type) {
	case float64:
		return int64(value), true
	case json.Number:
		n, err := value.Int64()
		return n, err == nil
	case int64:
		return value, true
	default:
		return 0, false
	}
}

// NextOccurrence returns the first instant strictly after `after` at which
// the schedule fires, in the schedule's own timezone. It mirrors the Rust
// host's `next_occurrence` (`crates/openbot-core/src/routines.rs`):
//
//   - Cron kinds (`hourly`, `daily`, `weekdays`, `weekly`, `monthly`,
//     `advanced`, `custom`) become a five-field cron spec and step day by
//     day in the routine's timezone, so a `daily 09:00` in
//     `America/Sao_Paulo` keeps firing at 12:00Z across a DST change.
//   - `interval` steps from its anchor; `once` is a single local instant
//     and errors when that instant has already passed.
//   - An unknown timezone or an invalid schedule is an error.
//
// DST: a local time inside a spring-forward gap does not exist, so that
// occurrence is skipped (the next day is tried); an ambiguous local time
// (fall-back hour) resolves to its first occurrence.
func NextOccurrence(schedule map[string]any, timezone string, after time.Time) (time.Time, error) {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		// A minimal chroot may lack tzdata: degrade to UTC with a
		// logged warning instead of retiring the routine — a missing
		// zone file must not kill schedules (extras/templates avoids
		// LoadLocation for the same reason).
		loc = time.UTC
		if timezone != "" && timezone != "UTC" {
			nextOccurrenceTzWarnOnce(timezone)
		}
	}
	switch ScheduleKind(schedule) {
	case "once":
		return nextOnce(schedule, loc, after)
	case "interval":
		return nextInterval(schedule, after)
	case "hourly", "daily", "weekdays", "weekly", "monthly", "advanced", "custom":
		expression, err := scheduleCron(schedule)
		if err != nil {
			return time.Time{}, err
		}
		spec, err := parseCronSpec(expression)
		if err != nil {
			return time.Time{}, err
		}
		return spec.nextAfter(loc, after)
	default:
		return time.Time{}, fmt.Errorf("routines: unknown schedule kind: %s", ScheduleKind(schedule))
	}
}

func nextOnce(schedule map[string]any, loc *time.Location, after time.Time) (time.Time, error) {
	date, ok := scheduleString(schedule, "date")
	if !ok || !ValidDate(date) {
		return time.Time{}, fmt.Errorf("routines: schedule.date must be YYYY-MM-DD")
	}
	clock, ok := scheduleString(schedule, "time")
	if !ok || !ValidTime(clock) {
		return time.Time{}, fmt.Errorf("routines: schedule time is invalid")
	}
	year, _ := strconv.Atoi(date[0:4])
	month, _ := strconv.Atoi(date[5:7])
	day, _ := strconv.Atoi(date[8:10])
	hour, _ := strconv.Atoi(clock[0:2])
	minute, _ := strconv.Atoi(clock[3:5])
	instant, exists := resolveLocal(loc, year, time.Month(month), day, hour, minute, 0)
	if !exists {
		return time.Time{}, fmt.Errorf("routines: that local time does not exist")
	}
	if !instant.After(after) {
		return time.Time{}, fmt.Errorf("routines: that one-off time has already passed")
	}
	return instant, nil
}

func nextInterval(schedule map[string]any, after time.Time) (time.Time, error) {
	amount, ok := scheduleNumber(schedule, "amount")
	if !ok || amount < 1 || amount > 100000 {
		return time.Time{}, fmt.Errorf("routines: schedule.amount is invalid")
	}
	unit, _ := scheduleString(schedule, "unit")
	var step time.Duration
	switch unit {
	case "minutes":
		step = time.Duration(amount) * time.Minute
	case "hours":
		step = time.Duration(amount) * time.Hour
	case "days":
		step = time.Duration(amount) * 24 * time.Hour
	default:
		return time.Time{}, fmt.Errorf("routines: schedule.unit is invalid")
	}
	anchorText, ok := scheduleString(schedule, "anchorAt")
	if !ok {
		return time.Time{}, fmt.Errorf("routines: schedule.anchorAt is invalid")
	}
	anchor, err := time.Parse(time.RFC3339, anchorText)
	if err != nil {
		return time.Time{}, fmt.Errorf("routines: schedule.anchorAt is invalid")
	}
	anchor = anchor.UTC()
	if after.Before(anchor) {
		return anchor, nil
	}
	elapsed := after.Sub(anchor)
	steps := elapsed/step + 1
	return anchor.Add(step * steps), nil
}

// resolveLocal converts a local wall-clock time to an instant. It returns
// false when the local time does not exist (inside a DST spring-forward
// gap: that occurrence is skipped, not shifted). An ambiguous local time
// (fall-back hour, occurring twice) resolves to its first occurrence —
// the Rust host's `LocalResult::Ambiguous(first, _)` rule.
//
// It does not rely on time.Date's gap/ambiguity behavior: it enumerates
// the zone offsets in effect around the wall time, converts the wall time
// under each offset, and keeps the candidates that round-trip to the same
// wall clock, taking the earliest.
func resolveLocal(loc *time.Location, year int, month time.Month, day, hour, minute, second int) (time.Time, bool) {
	wall := time.Date(year, month, day, hour, minute, second, 0, time.UTC)
	offsets := map[int]struct{}{}
	for _, delta := range []time.Duration{-48 * time.Hour, -12 * time.Hour, 0, 12 * time.Hour, 48 * time.Hour} {
		_, off := wall.Add(delta).In(loc).Zone()
		offsets[off] = struct{}{}
	}
	var best time.Time
	found := false
	for off := range offsets {
		utc := wall.Add(-time.Duration(off) * time.Second)
		back := utc.In(loc)
		if back.Year() == year && back.Month() == month && back.Day() == day &&
			back.Hour() == hour && back.Minute() == minute && back.Second() == second {
			if !found || utc.Before(best) {
				best, found = utc, true
			}
		}
	}
	return best, found
}

// parseTime parses an "HH:MM" wall-clock time.
func parseTime(text string) (hour, minute int, err error) {
	parts := strings.SplitN(text, ":", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("routines: time must be HH:MM")
	}
	hour, err = strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, fmt.Errorf("routines: invalid hour")
	}
	minute, err = strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, fmt.Errorf("routines: invalid minute")
	}
	if hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return 0, 0, fmt.Errorf("routines: time out of range")
	}
	return hour, minute, nil
}

// listOf decodes a schedule list field: every element must map, and the
// list must be non-empty.
func listOf(value map[string]any, key string, mapFn func(any) (int64, bool)) ([]int64, error) {
	raw, ok := value[key].([]any)
	if !ok {
		return nil, fmt.Errorf("routines: schedule.%s must be a list", key)
	}
	out := make([]int64, 0, len(raw))
	for _, item := range raw {
		n, ok := mapFn(item)
		if !ok {
			return nil, fmt.Errorf("routines: schedule.%s is invalid", key)
		}
		out = append(out, n)
	}
	if len(out) == 0 || len(out) != len(raw) {
		return nil, fmt.Errorf("routines: schedule.%s is invalid", key)
	}
	return out, nil
}

func joinInts(values []int64) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = strconv.FormatInt(v, 10)
	}
	return strings.Join(parts, ",")
}

// advancedCron maps an `advanced` schedule (months x days x time) onto a
// five-field cron expression, mirroring the Rust host.
func advancedCron(value map[string]any) (string, error) {
	months, err := listOf(value, "months", func(item any) (int64, bool) {
		n, ok := item.(float64)
		return int64(n), ok
	})
	if err != nil {
		return "", err
	}
	timeValue, ok := value["time"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("routines: schedule.time is required")
	}
	var minuteField, hourField string
	switch kind, _ := timeValue["kind"].(string); kind {
	case "at-time":
		clock, ok := timeValue["time"].(string)
		if !ok {
			return "", fmt.Errorf("routines: schedule.time.time is required")
		}
		hour, minute, err := parseTime(clock)
		if err != nil {
			return "", err
		}
		minuteField, hourField = strconv.Itoa(minute), strconv.Itoa(hour)
	case "every":
		amount, ok := timeValue["amount"].(float64)
		if !ok || amount < 1 || amount > 100000 {
			return "", fmt.Errorf("routines: schedule.time.amount is invalid")
		}
		switch unit, _ := timeValue["unit"].(string); unit {
		case "minutes":
			a := int64(amount)
			if a > 59 {
				a = 59
			}
			minuteField, hourField = "*/"+strconv.FormatInt(a, 10), "*"
		case "hours":
			a := int64(amount)
			if a > 23 {
				a = 23
			}
			minuteField, hourField = "0", "*/"+strconv.FormatInt(a, 10)
		default:
			return "", fmt.Errorf("routines: schedule.time.unit is invalid")
		}
	default:
		return "", fmt.Errorf("routines: schedule.time.kind is invalid")
	}
	days, ok := value["days"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("routines: schedule.days is required")
	}
	var dayField, weekdayField string
	switch kind, _ := days["kind"].(string); kind {
	case "every-day":
		dayField, weekdayField = "*", "*"
	case "days-of-week":
		list, err := listOf(days, "days", func(item any) (int64, bool) {
			n, ok := item.(float64)
			return int64(n), ok
		})
		if err != nil {
			return "", err
		}
		dayField, weekdayField = "*", joinInts(list)
	case "days-of-month":
		list, err := listOf(days, "days", func(item any) (int64, bool) {
			n, ok := item.(float64)
			return int64(n), ok
		})
		if err != nil {
			return "", err
		}
		dayField, weekdayField = joinInts(list), "*"
	default:
		return "", fmt.Errorf("routines: schedule.days.kind is invalid")
	}
	return minuteField + " " + hourField + " " + dayField + " " + joinInts(months) + " " + weekdayField, nil
}

// scheduleCron returns the cron expression behind a schedule, mirroring
// the Rust host's `schedule_cron`. `interval` and `once` have no cron
// expression (they never reach here).
func scheduleCron(schedule map[string]any) (string, error) {
	switch ScheduleKind(schedule) {
	case "hourly":
		minute, ok := scheduleNumber(schedule, "minute")
		if !ok || minute < 0 || minute > 59 {
			return "", fmt.Errorf("routines: schedule.minute is invalid")
		}
		return fmt.Sprintf("%d * * * *", minute), nil
	case "daily":
		clock, ok := scheduleString(schedule, "time")
		if !ok {
			return "", fmt.Errorf("routines: schedule.time is required")
		}
		hour, minute, err := parseTime(clock)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%d %d * * *", minute, hour), nil
	case "weekdays":
		clock, ok := scheduleString(schedule, "time")
		if !ok {
			return "", fmt.Errorf("routines: schedule.time is required")
		}
		hour, minute, err := parseTime(clock)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%d %d * * 1-5", minute, hour), nil
	case "weekly":
		weekday, ok := scheduleNumber(schedule, "weekday")
		if !ok || weekday < 0 || weekday > 6 {
			return "", fmt.Errorf("routines: schedule.weekday is invalid")
		}
		clock, ok := scheduleString(schedule, "time")
		if !ok {
			return "", fmt.Errorf("routines: schedule.time is required")
		}
		hour, minute, err := parseTime(clock)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%d %d * * %d", minute, hour, weekday), nil
	case "monthly":
		day, ok := scheduleNumber(schedule, "day")
		if !ok || day < 1 || day > 31 {
			return "", fmt.Errorf("routines: schedule.day is invalid")
		}
		clock, ok := scheduleString(schedule, "time")
		if !ok {
			return "", fmt.Errorf("routines: schedule.time is required")
		}
		hour, minute, err := parseTime(clock)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%d %d %d * *", minute, hour, day), nil
	case "advanced":
		return advancedCron(schedule)
	case "custom":
		expression, ok := scheduleString(schedule, "expression")
		if !ok {
			return "", fmt.Errorf("routines: schedule.expression is required")
		}
		return expression, nil
	default:
		return "", fmt.Errorf("routines: unknown schedule kind: %s", ScheduleKind(schedule))
	}
}

// cronSpec is a parsed five-field cron expression (minute hour day month
// weekday). Mirrors the Rust host's CronSpec.
type cronSpec struct {
	minutes     []int
	hours       []int
	days        []int
	months      []int
	weekdays    []int
	daysAny     bool
	weekdaysAny bool
}

func parseCronField(field string, min, max int) ([]int, bool, error) {
	var values []int
	any := false
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, false, fmt.Errorf("routines: empty cron field")
		}
		rangePart, stepPart, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepPart)
			if err != nil {
				return nil, false, fmt.Errorf("routines: invalid cron step")
			}
			if n == 0 {
				return nil, false, fmt.Errorf("routines: cron step cannot be zero")
			}
			step = n
		}
		var start, end int
		if rangePart == "*" {
			any = true
			start, end = min, max
		} else if lo, hi, ok := strings.Cut(rangePart, "-"); ok {
			var err error
			start, err = strconv.Atoi(lo)
			if err != nil {
				return nil, false, fmt.Errorf("routines: invalid cron range")
			}
			end, err = strconv.Atoi(hi)
			if err != nil {
				return nil, false, fmt.Errorf("routines: invalid cron range")
			}
			if start < min || end > max || start > end {
				return nil, false, fmt.Errorf("routines: cron range out of bounds")
			}
		} else {
			value, err := strconv.Atoi(rangePart)
			if err != nil {
				return nil, false, fmt.Errorf("routines: invalid cron value")
			}
			if value < min || value > max {
				return nil, false, fmt.Errorf("routines: cron value out of bounds")
			}
			start, end = value, value
		}
		for value := start; value <= end; value += step {
			found := false
			for _, v := range values {
				if v == value {
					found = true
					break
				}
			}
			if !found {
				values = append(values, value)
			}
		}
	}
	if len(values) == 0 {
		return nil, false, fmt.Errorf("routines: empty cron field")
	}
	sort.Ints(values)
	return values, any, nil
}

func parseCronSpec(expression string) (*cronSpec, error) {
	fields := strings.Fields(expression)
	if len(fields) != 5 {
		return nil, fmt.Errorf("routines: a schedule needs five cron fields")
	}
	minutes, _, err := parseCronField(fields[0], 0, 59)
	if err != nil {
		return nil, err
	}
	hours, _, err := parseCronField(fields[1], 0, 23)
	if err != nil {
		return nil, err
	}
	days, daysAny, err := parseCronField(fields[2], 1, 31)
	if err != nil {
		return nil, err
	}
	months, _, err := parseCronField(fields[3], 1, 12)
	if err != nil {
		return nil, err
	}
	weekdays, weekdaysAny, err := parseCronField(fields[4], 0, 6)
	if err != nil {
		return nil, err
	}
	return &cronSpec{
		minutes: minutes, hours: hours, days: days, months: months,
		weekdays: weekdays, daysAny: daysAny, weekdaysAny: weekdaysAny,
	}, nil
}

func (spec *cronSpec) dayMatches(date time.Time) bool {
	month := int(date.Month())
	day := date.Day()
	weekday := int(date.Weekday()) // Sunday == 0, matching cron.
	contains := func(values []int, v int) bool {
		for _, x := range values {
			if x == v {
				return true
			}
		}
		return false
	}
	if !contains(spec.months, month) {
		return false
	}
	dom := contains(spec.days, day)
	dow := contains(spec.weekdays, weekday)
	if spec.daysAny {
		return dow
	}
	if spec.weekdaysAny {
		return dom
	}
	// Standard cron: both restricted means either one may match.
	return dom || dow
}

// nextAfter returns the first instant strictly after `after` at which the
// spec fires, resolved in `loc`. Local times inside a DST gap are
// skipped; ambiguous ones resolve to their first occurrence.
func (spec *cronSpec) nextAfter(loc *time.Location, after time.Time) (time.Time, error) {
	start := after.In(loc)
	for offset := 0; offset <= HorizonDays; offset++ {
		date := start.AddDate(0, 0, offset)
		if !spec.dayMatches(date) {
			continue
		}
		for _, hour := range spec.hours {
			for _, minute := range spec.minutes {
				instant, exists := resolveLocal(loc, date.Year(), date.Month(), date.Day(), hour, minute, 0)
				if !exists {
					continue
				}
				if instant.After(after) {
					return instant, nil
				}
			}
		}
	}
	return time.Time{}, fmt.Errorf("routines: no occurrence within the horizon")
}
