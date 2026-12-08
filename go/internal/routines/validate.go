package routines

import (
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
