package routines

import (
	"strings"
	"testing"
)

// TestValidateScheduleStrict pins the save-door validation: one
// malformed schedule row poisons every later routines list read on
// the client (its projector echoes the stored kind/fields and the
// validator throws on the whole list), so the recurring store must
// reject exactly what the contract codec rejects.
func TestValidateScheduleStrict(t *testing.T) {
	valid := []map[string]any{
		{"kind": "hourly", "minute": float64(30)},
		{"kind": "daily", "time": "09:30"},
		{"kind": "weekdays", "time": "08:00"},
		{"kind": "weekly", "weekday": float64(1), "time": "10:15"},
		{"kind": "monthly", "day": float64(15), "time": "23:59"},
		{"kind": "interval", "amount": float64(2), "unit": "hours", "anchorAt": "2026-01-01T00:00:00Z"},
		{"kind": "advanced", "months": []any{float64(1), float64(12)},
			"days": map[string]any{"kind": "days-of-week", "days": []any{float64(1), float64(5)}},
			"time": map[string]any{"kind": "at-time", "time": "07:45"}},
		{"kind": "advanced", "months": []any{float64(6)},
			"days": map[string]any{"kind": "every-day"},
			"time": map[string]any{"kind": "every", "amount": float64(30), "unit": "minutes"}},
		{"kind": "custom", "expression": "0 9 * * 1"},
	}
	for _, schedule := range valid {
		if err := ValidateSchedule(schedule); err != nil {
			t.Fatalf("valid schedule rejected: %v -> %v", schedule, err)
		}
	}

	invalid := []map[string]any{
		{}, // no kind
		{"kind": "once", "date": "2026-01-01", "time": "09:00"}, // once is not recurring
		{"kind": "bogus"},                                                                     // unknown kind
		{"kind": "hourly"},                                                                    // missing minute (the poison case)
		{"kind": "hourly", "minute": float64(60)},                                             // out of range
		{"kind": "hourly", "minute": float64(30.5)},                                           // fractional must not truncate
		{"kind": "hourly", "minute": "30"},                                                    // string, not number
		{"kind": "hourly", "minute": float64(30), "extra": true},                              // unexpected key
		{"kind": "daily", "time": "9:00"},                                                     // not HH:MM
		{"kind": "daily", "time": "24:00"},                                                    // hour out of range
		{"kind": "weekly", "weekday": float64(7), "time": "08:00"},                            // weekday out of range
		{"kind": "monthly", "day": float64(0), "time": "08:00"},                               // day out of range
		{"kind": "interval", "amount": float64(0), "unit": "days", "anchorAt": "2026-01-01"},  // amount < 1
		{"kind": "interval", "amount": float64(1), "unit": "weeks", "anchorAt": "2026-01-01"}, // bad unit
		{"kind": "interval", "amount": float64(1), "unit": "days", "anchorAt": "not-a-date"},  // bad anchor
		{"kind": "custom", "expression": ""},                                                  // empty expression
		{"kind": "custom", "expression": strings.Repeat("x", 256)},                            // > 255 UTF-16 units
		{"kind": "advanced", "months": []any{},
			"days": map[string]any{"kind": "every-day"},
			"time": map[string]any{"kind": "at-time", "time": "08:00"}}, // empty months
		{"kind": "advanced", "months": []any{float64(13)},
			"days": map[string]any{"kind": "every-day"},
			"time": map[string]any{"kind": "at-time", "time": "08:00"}}, // month out of range
		{"kind": "advanced", "months": []any{float64(1)},
			"days": map[string]any{"kind": "days-of-week", "days": []any{float64(8)}},
			"time": map[string]any{"kind": "at-time", "time": "08:00"}}, // weekday out of range
		{"kind": "advanced", "months": []any{float64(1)},
			"days": map[string]any{"kind": "sometimes"},
			"time": map[string]any{"kind": "at-time", "time": "08:00"}}, // bad days kind
		{"kind": "advanced", "months": []any{float64(1)},
			"days": map[string]any{"kind": "every-day"},
			"time": map[string]any{"kind": "every", "amount": float64(1), "unit": "days"}}, // every unit days invalid
	}
	for _, schedule := range invalid {
		if err := ValidateSchedule(schedule); err == nil {
			t.Fatalf("invalid schedule accepted: %v", schedule)
		}
	}
}
