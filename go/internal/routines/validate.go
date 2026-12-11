package routines

import (
	"encoding/json"
	"fmt"
	"time"
	"unicode/utf16"
)

// Error is a routine-layer error in the shape the Team API handlers map
// to an HTTP error frame: Code/Message/Status mirror teamapi's Error, so
// the dispatcher can translate it without knowing this package's types.
type Error struct {
	Code    string
	Message string
	Status  int
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// ErrInvalid builds a 400 `invalid_request` (the codec's validation
// failure). ErrNotFound builds a 404 `not_found`.
func ErrInvalid(format string, args ...any) *Error {
	return &Error{Code: "invalid_request", Message: fmt.Sprintf(format, args...), Status: 400}
}

func ErrNotFound(format string, args ...any) *Error {
	return &Error{Code: "not_found", Message: fmt.Sprintf(format, args...), Status: 404}
}

// IsInvalid reports whether err is a validation (400) error.
// IsNotFound reports whether err is a 404.
func IsInvalid(err error) bool {
	e, ok := err.(*Error)
	return ok && e.Status == 400
}

func IsNotFound(err error) bool {
	e, ok := err.(*Error)
	return ok && e.Status == 404
}

// Policy values, mirroring the Rust host's save validation and the
// table defaults (`wait`/`skip`/`chat`).
const (
	LimitPolicyWait = "wait"
	LimitPolicySkip = "skip"

	MissedPolicySkip    = "skip"
	MissedPolicyRunOnce = "run-once"

	RunInChat   = "chat"
	RunInThread = "thread"
)

// Field limits. The recurring save bounds name to 120 chars and
// instruction to 4000 chars (`bounded_text`); the once codec bounds name
// to 80, instruction to 100_000 and timezone to 128.
const (
	RecurringNameLimit        = 120
	RecurringInstructionLimit = 4000
	OnceNameLimit             = 80
	OnceInstructionLimit      = 100000
	TimezoneLimit             = 128
	TimestampLimit            = 80
	// OnceListLimit is the codec's ROUTINES_ONCE_LIST_LIMIT: a listing
	// is capped there and a create refuses an owner that already holds
	// that many one-shot rows.
	OnceListLimit = 10000
	// RunsListLimit bounds the run-history listing (the Rust handler
	// clamps the limit to 1..=200).
	RunsListLimit = 200
)

// ValidDate reports whether text is a `YYYY-MM-DD` naming a real
// calendar day (the codec's `date` decoder).
func ValidDate(text string) bool {
	if len(text) != 10 || text[4] != '-' || text[7] != '-' {
		return false
	}
	for i, c := range text {
		if i == 4 || i == 7 {
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	parsed, err := time.Parse("2006-01-02", text)
	if err != nil {
		return false
	}
	return parsed.Format("2006-01-02") == text
}

// ValidTime reports whether text is an `HH:MM` in `00:00..=23:59` (the
// codec's `time` decoder).
func ValidTime(text string) bool {
	if len(text) != 5 || text[2] != ':' {
		return false
	}
	for _, i := range []int{0, 1, 3, 4} {
		if text[i] < '0' || text[i] > '9' {
			return false
		}
	}
	hour := int(text[0]-'0')*10 + int(text[1]-'0')
	minute := int(text[3]-'0')*10 + int(text[4]-'0')
	return hour <= 23 && minute <= 59
}

// CanonicalOnceSchedule validates a `once` schedule and returns it
// canonicalised (unknown keys dropped), mirroring the Rust host's
// `once_schedule`.
func CanonicalOnceSchedule(schedule map[string]any) (map[string]any, error) {
	if ScheduleKind(schedule) != "once" {
		return nil, ErrInvalid("schedule.kind is invalid")
	}
	date, ok := scheduleString(schedule, "date")
	if !ok || !ValidDate(date) {
		return nil, ErrInvalid("schedule.date is invalid")
	}
	clock, ok := scheduleString(schedule, "time")
	if !ok || !ValidTime(clock) {
		return nil, ErrInvalid("schedule.time is invalid")
	}
	return map[string]any{"kind": "once", "date": date, "time": clock}, nil
}

// AnySchedule validates a schedule for an update: a `once` schedule is
// checked here; the released kinds are checked by NextOccurrence when
// the next run is computed. Mirrors the Rust host's `any_schedule`.
func AnySchedule(schedule map[string]any) (map[string]any, error) {
	kind := ScheduleKind(schedule)
	if kind == "" {
		return nil, ErrInvalid("schedule.kind is required")
	}
	if kind == "once" {
		return CanonicalOnceSchedule(schedule)
	}
	for _, allowed := range ScheduleKinds {
		if kind == allowed {
			return schedule, nil
		}
	}
	return nil, ErrInvalid("schedule.kind is invalid")
}

// ValidateSchedule strictly validates a decoded recurring schedule
// document against the contract codec (variant, exact keys,
// integral values in range, HH:MM times, bounded non-empty lists,
// custom expression ≤255 UTF-16 units) — the same rules the events
// save path enforces (teamapi validateEventsSchedule). The store
// persists the schedule map verbatim, so anything laxer here lets
// one malformed row poison every later list/canvas/recovery read
// (the client projector yields the raw kind and its validator
// throws on the whole list). `once` is rejected: it belongs to the
// once surface, never the recurring store.
func ValidateSchedule(schedule map[string]any) error {
	if len(schedule) == 0 {
		return ErrInvalid("schedule is invalid")
	}
	switch ScheduleKind(schedule) {
	case "hourly":
		if err := scheduleExactKeys(schedule, "kind", "minute"); err != nil {
			return err
		}
		return scheduleIntField(schedule, "minute", 0, 59)
	case "daily", "weekdays":
		if err := scheduleExactKeys(schedule, "kind", "time"); err != nil {
			return err
		}
		return scheduleTimeField(schedule, "time")
	case "weekly":
		if err := scheduleExactKeys(schedule, "kind", "weekday", "time"); err != nil {
			return err
		}
		if err := scheduleIntField(schedule, "weekday", 0, 6); err != nil {
			return err
		}
		return scheduleTimeField(schedule, "time")
	case "monthly":
		if err := scheduleExactKeys(schedule, "kind", "day", "time"); err != nil {
			return err
		}
		if err := scheduleIntField(schedule, "day", 1, 31); err != nil {
			return err
		}
		return scheduleTimeField(schedule, "time")
	case "interval":
		if err := scheduleExactKeys(schedule, "kind", "amount", "unit", "anchorAt"); err != nil {
			return err
		}
		if err := scheduleIntField(schedule, "amount", 1, 100000); err != nil {
			return err
		}
		if err := scheduleChoiceField(schedule, "unit", "minutes", "hours", "days"); err != nil {
			return err
		}
		return scheduleTimestampField(schedule, "anchorAt")
	case "advanced":
		return validateAdvancedSchedule(schedule)
	case "custom":
		if err := scheduleExactKeys(schedule, "kind", "expression"); err != nil {
			return err
		}
		return scheduleStringField(schedule, "expression", 255)
	default:
		return ErrInvalid("schedule.kind is invalid")
	}
}

func validateAdvancedSchedule(schedule map[string]any) error {
	if err := scheduleExactKeys(schedule, "kind", "months", "days", "time"); err != nil {
		return err
	}
	if err := scheduleIntListField(schedule, "months", 1, 12, 12); err != nil {
		return err
	}
	days, ok := schedule["days"].(map[string]any)
	if !ok {
		return ErrInvalid("schedule is invalid")
	}
	switch ScheduleKind(days) {
	case "every-day":
		if err := scheduleExactKeys(days, "kind"); err != nil {
			return err
		}
	case "days-of-week":
		if err := scheduleExactKeys(days, "kind", "days"); err != nil {
			return err
		}
		if err := scheduleIntListField(days, "days", 0, 6, 7); err != nil {
			return err
		}
	case "days-of-month":
		if err := scheduleExactKeys(days, "kind", "days"); err != nil {
			return err
		}
		if err := scheduleIntListField(days, "days", 1, 31, 31); err != nil {
			return err
		}
	default:
		return ErrInvalid("schedule is invalid")
	}
	times, ok := schedule["time"].(map[string]any)
	if !ok {
		return ErrInvalid("schedule is invalid")
	}
	switch ScheduleKind(times) {
	case "at-time":
		if err := scheduleExactKeys(times, "kind", "time"); err != nil {
			return err
		}
		return scheduleTimeField(times, "time")
	case "every":
		if err := scheduleExactKeys(times, "kind", "amount", "unit"); err != nil {
			return err
		}
		if err := scheduleIntField(times, "amount", 1, 100000); err != nil {
			return err
		}
		return scheduleChoiceField(times, "unit", "minutes", "hours")
	default:
		return ErrInvalid("schedule is invalid")
	}
}

func scheduleExactKeys(obj map[string]any, allowed ...string) error {
	set := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		set[key] = true
	}
	for key := range obj {
		if !set[key] {
			return ErrInvalid("schedule is invalid")
		}
	}
	return nil
}

// scheduleIntValue reads one integral field: float64/json.Number/int
// only, fractional or out-of-range values are invalid (the codec's
// integerInRange). scheduleNumber silently truncates 30.5 to 30 —
// the save path must not.
func scheduleIntValue(value any, min, max int64) bool {
	switch v := value.(type) {
	case float64:
		if v != float64(int64(v)) {
			return false
		}
		return int64(v) >= min && int64(v) <= max
	case int64:
		return v >= min && v <= max
	case int:
		return int64(v) >= min && int64(v) <= max
	case json.Number:
		n, err := v.Int64()
		return err == nil && n >= min && n <= max
	default:
		return false
	}
}

func scheduleIntField(obj map[string]any, key string, min, max int64) error {
	value, ok := obj[key]
	if !ok || !scheduleIntValue(value, min, max) {
		return ErrInvalid("schedule is invalid")
	}
	return nil
}

func scheduleIntListField(obj map[string]any, key string, min, max int64, maxLen int) error {
	value, ok := obj[key]
	if !ok {
		return ErrInvalid("schedule is invalid")
	}
	items, ok := value.([]any)
	if !ok || len(items) == 0 || len(items) > maxLen {
		return ErrInvalid("schedule is invalid")
	}
	for _, item := range items {
		if !scheduleIntValue(item, min, max) {
			return ErrInvalid("schedule is invalid")
		}
	}
	return nil
}

func scheduleTimeField(obj map[string]any, key string) error {
	value, ok := obj[key].(string)
	if !ok || !ValidTime(value) {
		return ErrInvalid("schedule is invalid")
	}
	return nil
}

func scheduleStringField(obj map[string]any, key string, maxUTF16 int) error {
	value, ok := obj[key].(string)
	if !ok || value == "" || !utf16LenOK(value, maxUTF16) {
		return ErrInvalid("schedule is invalid")
	}
	return nil
}

func scheduleChoiceField(obj map[string]any, key string, choices ...string) error {
	value, ok := obj[key].(string)
	if !ok {
		return ErrInvalid("schedule is invalid")
	}
	for _, choice := range choices {
		if value == choice {
			return nil
		}
	}
	return ErrInvalid("schedule is invalid")
}

func scheduleTimestampField(obj map[string]any, key string) error {
	value, ok := obj[key].(string)
	if !ok || value == "" || !utf16LenOK(value, 64) {
		return ErrInvalid("schedule is invalid")
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02"} {
		if _, err := time.Parse(layout, value); err == nil {
			return nil
		}
	}
	return ErrInvalid("schedule is invalid")
}

// ValidateLimitPolicy / ValidateMissedPolicy / ValidateRunIn check one
// policy value against the codec's enum.
func ValidateLimitPolicy(value string) error {
	if value != LimitPolicyWait && value != LimitPolicySkip {
		return ErrInvalid("limitPolicy is invalid")
	}
	return nil
}

func ValidateMissedPolicy(value string) error {
	if value != MissedPolicySkip && value != MissedPolicyRunOnce {
		return ErrInvalid("missedPolicy is invalid")
	}
	return nil
}

func ValidateRunIn(value string) error {
	if value != RunInChat && value != RunInThread {
		return ErrInvalid("runIn is invalid")
	}
	return nil
}

// truncateUTF16 cuts s to at most max UTF-16 code units. Wire string
// limits are in JS `.length` units (UTF-16), not bytes or runes — see
// `docs/device-bugs-2026-12-08.md`. A trailing lone surrogate is dropped
// so the result stays valid UTF-8. Same semantics as teamapi's
// truncateUTF16 (kept local: it is unexported there).
func truncateUTF16(s string, max int) string {
	if max < 0 {
		return ""
	}
	units := utf16.Encode([]rune(s))
	if len(units) <= max {
		return s
	}
	units = units[:max]
	if len(units) > 0 {
		last := units[len(units)-1]
		if last >= 0xD800 && last <= 0xDBFF {
			units = units[:len(units)-1]
		}
	}
	return string(utf16.Decode(units))
}

// truncateRunes cuts s to at most max runes. The once wire truncates by
// characters (the Rust host's `truncate_chars`), not by UTF-16 units.
func truncateRunes(s string, max int) string {
	if max < 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

// utf16LenOK reports whether s fits in max UTF-16 code units.
func utf16LenOK(s string, max int) bool {
	return len(utf16.Encode([]rune(s))) <= max
}
