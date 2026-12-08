package routines

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

func mustSchedule(t *testing.T, text string) map[string]any {
	t.Helper()
	schedule, err := DecodeSchedule([]byte(text))
	if err != nil {
		t.Fatalf("DecodeSchedule(%s): %v", text, err)
	}
	return schedule
}

func mustTime(t *testing.T, text string) time.Time {
	t.Helper()
	instant, err := time.Parse(time.RFC3339, text)
	if err != nil {
		t.Fatalf("time.Parse(%s): %v", text, err)
	}
	return instant
}

func TestNextOccurrenceDailyTimezone(t *testing.T) {
	// Port of the Rust host's daily_time_respects_the_timezone: 10:00Z
	// is 07:00 in São Paulo (UTC-3), so today's 09:00 local is next.
	schedule := mustSchedule(t, `{"kind":"daily","time":"09:00"}`)
	next, err := NextOccurrence(schedule, "America/Sao_Paulo", mustTime(t, "2026-12-07T10:00:00Z"))
	if err != nil {
		t.Fatalf("NextOccurrence: %v", err)
	}
	if got := next.UTC().Format(time.RFC3339); got != "2026-12-07T12:00:00Z" {
		t.Fatalf("next = %s, want 2026-12-07T12:00:00Z", got)
	}
	next, err = NextOccurrence(schedule, "America/Sao_Paulo", mustTime(t, "2026-12-07T13:00:00Z"))
	if err != nil {
		t.Fatalf("NextOccurrence: %v", err)
	}
	if got := next.UTC().Format(time.RFC3339); got != "2026-12-08T12:00:00Z" {
		t.Fatalf("next = %s, want 2026-12-08T12:00:00Z", got)
	}
}

func TestNextOccurrenceHourlyMinute(t *testing.T) {
	schedule := mustSchedule(t, `{"kind":"hourly","minute":15}`)
	next, err := NextOccurrence(schedule, "UTC", mustTime(t, "2026-12-07T10:20:00Z"))
	if err != nil {
		t.Fatalf("NextOccurrence: %v", err)
	}
	if got := next.UTC().Format(time.RFC3339); got != "2026-12-07T11:15:00Z" {
		t.Fatalf("next = %s, want 2026-12-07T11:15:00Z", got)
	}
}

func TestNextOccurrenceWeekdaysSkipWeekend(t *testing.T) {
	// Friday 2026-12-11 after 08:30 -> Monday the 14th.
	schedule := mustSchedule(t, `{"kind":"weekdays","time":"08:30"}`)
	next, err := NextOccurrence(schedule, "UTC", mustTime(t, "2026-12-11T09:00:00Z"))
	if err != nil {
		t.Fatalf("NextOccurrence: %v", err)
	}
	if got := next.UTC().Format(time.RFC3339); got != "2026-12-14T08:30:00Z" {
		t.Fatalf("next = %s, want 2026-12-14T08:30:00Z", got)
	}
}

func TestNextOccurrenceWeeklyWeekday(t *testing.T) {
	// 2026-12-07 is a Monday; the next Wednesday is the 9th.
	schedule := mustSchedule(t, `{"kind":"weekly","weekday":3,"time":"07:00"}`)
	next, err := NextOccurrence(schedule, "UTC", mustTime(t, "2026-12-07T00:00:00Z"))
	if err != nil {
		t.Fatalf("NextOccurrence: %v", err)
	}
	if got := next.UTC().Format(time.RFC3339); got != "2026-12-09T07:00:00Z" {
		t.Fatalf("next = %s, want 2026-12-09T07:00:00Z", got)
	}
}

func TestNextOccurrenceMonthlyIntervalOnce(t *testing.T) {
	monthly := mustSchedule(t, `{"kind":"monthly","day":1,"time":"00:00"}`)
	next, err := NextOccurrence(monthly, "UTC", mustTime(t, "2026-12-07T00:00:00Z"))
	if err != nil {
		t.Fatalf("NextOccurrence monthly: %v", err)
	}
	if got := next.UTC().Format(time.RFC3339); got != "2027-01-01T00:00:00Z" {
		t.Fatalf("monthly next = %s, want 2027-01-01T00:00:00Z", got)
	}

	interval := mustSchedule(t, `{"kind":"interval","amount":2,"unit":"hours","anchorAt":"2026-12-07T00:00:00Z"}`)
	next, err = NextOccurrence(interval, "UTC", mustTime(t, "2026-12-07T03:10:00Z"))
	if err != nil {
		t.Fatalf("NextOccurrence interval: %v", err)
	}
	if got := next.UTC().Format(time.RFC3339); got != "2026-12-07T04:00:00Z" {
		t.Fatalf("interval next = %s, want 2026-12-07T04:00:00Z", got)
	}

	once := mustSchedule(t, `{"kind":"once","date":"2026-12-24","time":"18:00"}`)
	next, err = NextOccurrence(once, "UTC", mustTime(t, "2026-12-07T00:00:00Z"))
	if err != nil {
		t.Fatalf("NextOccurrence once: %v", err)
	}
	if got := next.UTC().Format(time.RFC3339); got != "2026-12-24T18:00:00Z" {
		t.Fatalf("once next = %s, want 2026-12-24T18:00:00Z", got)
	}
	if _, err := NextOccurrence(once, "UTC", mustTime(t, "2026-12-25T00:00:00Z")); err == nil {
		t.Fatalf("once after its instant should error")
	}
}

func TestAdvancedAndCustomExpandToCron(t *testing.T) {
	advanced := mustSchedule(t, `{"kind":"advanced","months":[1,7],"days":{"kind":"days-of-month","days":[10]},"time":{"kind":"at-time","time":"06:45"}}`)
	expression, err := scheduleCron(advanced)
	if err != nil {
		t.Fatalf("scheduleCron advanced: %v", err)
	}
	if expression != "45 6 10 1,7 *" {
		t.Fatalf("advanced cron = %q, want %q", expression, "45 6 10 1,7 *")
	}
	next, err := NextOccurrence(advanced, "UTC", mustTime(t, "2026-12-07T00:00:00Z"))
	if err != nil {
		t.Fatalf("NextOccurrence advanced: %v", err)
	}
	if got := next.UTC().Format(time.RFC3339); got != "2027-01-10T06:45:00Z" {
		t.Fatalf("advanced next = %s, want 2027-01-10T06:45:00Z", got)
	}

	custom := mustSchedule(t, `{"kind":"custom","expression":"*/20 9-17 * * 1-5"}`)
	next, err = NextOccurrence(custom, "UTC", mustTime(t, "2026-12-07T09:25:00Z"))
	if err != nil {
		t.Fatalf("NextOccurrence custom: %v", err)
	}
	if got := next.UTC().Format(time.RFC3339); got != "2026-12-07T09:40:00Z" {
		t.Fatalf("custom next = %s, want 2026-12-07T09:40:00Z", got)
	}
}

func TestNextOccurrenceBadSchedules(t *testing.T) {
	cases := []struct {
		schedule string
		timezone string
	}{
		{`{"kind":"daily","time":"25:00"}`, "UTC"},
		{`{"kind":"daily","time":"09:00"}`, "Mars/Olympus"},
		{`{"kind":"custom","expression":"* * *"}`, "UTC"},
		{`{"kind":"nope"}`, "UTC"},
	}
	for _, tc := range cases {
		schedule := mustSchedule(t, tc.schedule)
		if _, err := NextOccurrence(schedule, tc.timezone, time.Now().UTC()); err == nil {
			t.Fatalf("NextOccurrence(%s, %s) should error", tc.schedule, tc.timezone)
		}
	}
}

func TestNextOccurrenceDSTGapSkips(t *testing.T) {
	// Lisbon jumps 01:00 -> 02:00 local on 2026-03-29, so 01:30 does not
	// exist that day; the occurrence is skipped, not shifted, and the
	// next one is 01:30 WEST (UTC+1) on the 30th.
	schedule := mustSchedule(t, `{"kind":"daily","time":"01:30"}`)
	next, err := NextOccurrence(schedule, "Europe/Lisbon", mustTime(t, "2026-03-28T12:00:00Z"))
	if err != nil {
		t.Fatalf("NextOccurrence: %v", err)
	}
	if got := next.UTC().Format(time.RFC3339); got != "2026-03-30T00:30:00Z" {
		t.Fatalf("next = %s, want 2026-03-30T00:30:00Z", got)
	}
}

func TestValidDateAndTime(t *testing.T) {
	if !ValidDate("2026-12-24") || ValidDate("2026-02-30") || ValidDate("2026-12-24T") || ValidDate("24/12/2026") {
		t.Fatalf("ValidDate mismatch")
	}
	if !ValidTime("09:00") || ValidTime("25:00") || ValidTime("9:00") || ValidTime("09:60") {
		t.Fatalf("ValidTime mismatch")
	}
}

func TestRoutineWireBotID(t *testing.T) {
	// Port of the Rust host's routine_wire_carries_bot_id test.
	row := map[string]any{
		"routine_id": "routine-1", "agent_id": "agent-1",
		"name": "Nightly", "instruction": "do it", "timezone": "UTC",
		"schedule_json": `{"kind":"daily","time":"07:00"}`,
		"active":        int64(1), "trigger_id": "trigger-1",
		"next_run_at":        "2026-12-08T10:00:00.000Z",
		"trigger_created_at": "2026-12-07T10:00:00.000Z",
		"trigger_updated_at": "2026-12-07T10:00:00.000Z",
		"created_at":         "2026-12-07T10:00:00.000Z",
		"updated_at":         "2026-12-07T10:00:00.000Z",
	}
	wire, ok := RoutineFromRow(row)
	if !ok {
		t.Fatalf("RoutineFromRow should succeed")
	}
	if wire.BotID == nil || *wire.BotID != "agent-1" {
		t.Fatalf("botId = %v, want agent-1", wire.BotID)
	}
	if wire.AgentID == nil || *wire.AgentID != "agent-1" {
		t.Fatalf("agentId = %v, want agent-1", wire.AgentID)
	}

	// A one-shot schedule must not leak into the recurring wire.
	onceRow := map[string]any{}
	for k, v := range row {
		onceRow[k] = v
	}
	onceRow["schedule_json"] = `{"kind":"once","date":"2026-12-24","time":"18:00"}`
	if _, ok := RoutineFromRow(onceRow); ok {
		t.Fatalf("once schedule must not produce a recurring wire value")
	}
	// A triggerless row must not produce a wire value either.
	triggerless := map[string]any{}
	for k, v := range row {
		triggerless[k] = v
	}
	triggerless["trigger_id"] = nil
	if _, ok := RoutineFromRow(triggerless); ok {
		t.Fatalf("triggerless row must not produce a wire value")
	}
}

func TestOnceWireAndRunWire(t *testing.T) {
	row := map[string]any{
		"routine_id": "once-1", "name": "Reminder", "instruction": "ping",
		"active": int64(1), "timezone": "UTC",
		"schedule_json": `{"kind":"once","date":"2026-12-24","time":"18:00"}`,
		"trigger_id":    "trigger-9", "next_run_at": "2026-12-24T18:00:00.000Z",
		"created_at": "2026-12-07T10:00:00.000Z", "updated_at": "2026-12-07T10:00:00.000Z",
		"limit_policy": "wait", "missed_policy": "skip", "run_in": "chat",
	}
	wire, ok := OnceFromRow(row)
	if !ok {
		t.Fatalf("OnceFromRow should succeed")
	}
	if wire.AgentID != nil || wire.BotID != nil {
		t.Fatalf("once wire must not carry agentId/botId")
	}
	if wire.LimitPolicy == nil || *wire.LimitPolicy != "wait" {
		t.Fatalf("limitPolicy = %v, want wait", wire.LimitPolicy)
	}

	runRow := map[string]any{
		"run_id": "run-1", "agent_id": "agent-1", "routine_id": "routine-1",
		"trigger_id": "trigger-1", "run_kind": "scheduled",
		"scheduled_for": "2026-12-08T10:00:00.000Z", "routine_name": "Nightly",
		"instruction": "do it", "status": "succeeded",
		"created_at": "2026-12-08T10:00:00.000Z", "updated_at": "2026-12-08T10:01:00.000Z",
	}
	run, ok := RunFromRow(runRow)
	if !ok {
		t.Fatalf("RunFromRow should succeed")
	}
	if run.BotID == nil || *run.BotID != "agent-1" {
		t.Fatalf("run botId = %v, want agent-1", run.BotID)
	}
	if run.Source != nil || run.Missed != nil {
		t.Fatalf("run source/missed must be absent, got %v/%v", run.Source, run.Missed)
	}
	runRow["missed_count"] = int64(2)
	runRow["missed_until"] = "2026-12-08T11:00:00.000Z"
	runRow["run_source"] = "test"
	run, ok = RunFromRow(runRow)
	if !ok {
		t.Fatalf("RunFromRow should succeed")
	}
	if run.Missed == nil || run.Missed.Count != 2 {
		t.Fatalf("run missed = %v, want count 2", run.Missed)
	}
	if run.Source == nil || *run.Source != "test" {
		t.Fatalf("run source = %v, want test", run.Source)
	}
}

// --- store tests ---------------------------------------------------------

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewStore(db, func(context.Context, string) (bool, error) { return true, nil })
}

func strptr(s string) *string { return &s }
func boolptr(b bool) *bool    { return &b }

func TestStoreSaveListLoadDelete(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	created, err := s.SaveRoutine(ctx, "agent-1", "", RoutineInput{
		Name:        strptr("Morning briefing"),
		Instruction: strptr("Summarise the news"),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"daily","time":"09:00"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine create: %v", err)
	}
	if created.ID == "" || created.Trigger.ID == "" {
		t.Fatalf("created routine has no ids: %+v", created)
	}
	if created.Trigger.NextRunAt == nil || *created.Trigger.NextRunAt == "" {
		t.Fatalf("created routine has no nextRunAt")
	}
	if next, err := time.Parse("2006-01-02T15:04:05.000Z", *created.Trigger.NextRunAt); err != nil || !next.After(time.Now().UTC().Add(-time.Minute)) {
		t.Fatalf("nextRunAt = %v, err %v (must be a future instant)", created.Trigger.NextRunAt, err)
	}
	if created.LimitPolicy == nil || *created.LimitPolicy != "wait" {
		t.Fatalf("limitPolicy = %v, want wait", created.LimitPolicy)
	}

	listed, err := s.ListRoutines(ctx, "agent-1")
	if err != nil {
		t.Fatalf("ListRoutines: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != created.ID {
		t.Fatalf("ListRoutines = %d routines, want 1 with id %s", len(listed), created.ID)
	}

	loaded, err := s.LoadRoutine(ctx, "agent-1", created.ID)
	if err != nil {
		t.Fatalf("LoadRoutine: %v", err)
	}
	if loaded.Name != "Morning briefing" {
		t.Fatalf("loaded name = %q", loaded.Name)
	}

	// Update keeps the trigger id and created_at, recomputes the next run.
	updated, err := s.SaveRoutine(ctx, "agent-1", created.ID, RoutineInput{
		Name: strptr("Evening briefing"),
	})
	if err != nil {
		t.Fatalf("SaveRoutine update: %v", err)
	}
	if updated.Trigger.ID != created.Trigger.ID {
		t.Fatalf("update changed the trigger id")
	}
	if updated.CreatedAt == nil || created.CreatedAt == nil || *updated.CreatedAt != *created.CreatedAt {
		t.Fatalf("update changed createdAt")
	}
	if updated.Name != "Evening briefing" {
		t.Fatalf("updated name = %q", updated.Name)
	}

	if _, err := s.LoadRoutine(ctx, "agent-1", "no-such-routine"); !IsNotFound(err) {
		t.Fatalf("LoadRoutine unknown should be not_found, got %v", err)
	}

	if err := s.DeleteRoutine(ctx, "agent-1", created.ID); err != nil {
		t.Fatalf("DeleteRoutine: %v", err)
	}
	listed, err = s.ListRoutines(ctx, "agent-1")
	if err != nil {
		t.Fatalf("ListRoutines after delete: %v", err)
	}
	if len(listed) != 0 {
		t.Fatalf("ListRoutines after delete = %d, want 0", len(listed))
	}
	// Deleting again is still fine (idempotent, like the Rust host).
	if err := s.DeleteRoutine(ctx, "agent-1", created.ID); err != nil {
		t.Fatalf("DeleteRoutine again: %v", err)
	}
}

func TestStoreSaveValidation(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	good := RoutineInput{
		Name:        strptr("Briefing"),
		Instruction: strptr("do it"),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"daily","time":"09:00"}`),
	}
	cases := []struct {
		name   string
		mutate func(*RoutineInput)
	}{
		{"missing name", func(in *RoutineInput) { in.Name = nil }},
		{"name too long", func(in *RoutineInput) {
			long := ""
			for i := 0; i < 121; i++ {
				long += "x"
			}
			in.Name = &long
		}},
		{"missing instruction", func(in *RoutineInput) { in.Instruction = nil }},
		{"missing timezone", func(in *RoutineInput) { in.Timezone = nil }},
		{"bad timezone", func(in *RoutineInput) { in.Timezone = strptr("Mars/Olympus") }},
		{"missing schedule", func(in *RoutineInput) { in.Schedule = nil }},
		{"bad schedule kind", func(in *RoutineInput) {
			in.Schedule = json.RawMessage(`{"kind":"nope"}`)
		}},
		{"once schedule in recurring save", func(in *RoutineInput) {
			in.Schedule = json.RawMessage(`{"kind":"once","date":"2099-12-24","time":"18:00"}`)
		}},
		{"bad limitPolicy", func(in *RoutineInput) { in.LimitPolicy = strptr("nope") }},
		{"bad missedPolicy", func(in *RoutineInput) { in.MissedPolicy = strptr("nope") }},
		{"bad runIn", func(in *RoutineInput) { in.RunIn = strptr("nope") }},
	}
	for _, tc := range cases {
		input := good
		tc.mutate(&input)
		if _, err := s.SaveRoutine(ctx, "agent-1", "", input); !IsInvalid(err) {
			t.Fatalf("%s: expected invalid_request, got %v", tc.name, err)
		}
	}
}

func TestStoreOnceCreateListUpdate(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	owner := Owner{Kind: "agent", ID: "agent-1"}

	// A channel owner has no store on this host.
	if _, err := s.ResolveOwner(ctx, "channel", "ch-1"); !IsNotFound(err) {
		t.Fatalf("channel owner should be not_found, got %v", err)
	}
	if _, err := s.ResolveOwner(ctx, "weird", "x"); !IsInvalid(err) {
		t.Fatalf("unknown owner kind should be invalid_request, got %v", err)
	}

	created, err := s.CreateOnce(ctx, owner, OnceInput{
		Name:        strptr("Reminder"),
		Instruction: strptr("ping me"),
		Active:      boolptr(true),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"once","date":"2099-12-24","time":"18:00"}`),
	})
	if err != nil {
		t.Fatalf("CreateOnce: %v", err)
	}
	if created.Trigger.NextRunAt == nil || *created.Trigger.NextRunAt != "2099-12-24T18:00:00.000Z" {
		t.Fatalf("once nextRunAt = %v, want 2099-12-24T18:00:00.000Z", created.Trigger.NextRunAt)
	}
	if created.AgentID != nil {
		t.Fatalf("once wire must not carry agentId")
	}

	// A past instant is a 400.
	if _, err := s.CreateOnce(ctx, owner, OnceInput{
		Name:        strptr("Past"),
		Instruction: strptr("too late"),
		Active:      boolptr(true),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"once","date":"2020-01-01","time":"00:00"}`),
	}); !IsInvalid(err) {
		t.Fatalf("past once should be invalid_request, got %v", err)
	}

	listed, err := s.ListOnce(ctx, owner)
	if err != nil {
		t.Fatalf("ListOnce: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != created.ID {
		t.Fatalf("ListOnce = %d, want 1 with id %s", len(listed), created.ID)
	}

	// Update keeps the stored schedule when none is supplied.
	updated, err := s.UpdateOnce(ctx, owner, created.ID, OnceInput{Name: strptr("Reminder 2")})
	if err != nil {
		t.Fatalf("UpdateOnce: %v", err)
	}
	if updated.Name != "Reminder 2" {
		t.Fatalf("updated name = %q", updated.Name)
	}
	if updated.Trigger.NextRunAt == nil || *updated.Trigger.NextRunAt != "2099-12-24T18:00:00.000Z" {
		t.Fatalf("update without schedule kept nextRunAt = %v", updated.Trigger.NextRunAt)
	}

	// Updating the schedule to a released kind hides the row from the
	// once surface: the update itself succeeds (the row is kept), but
	// the endpoint answers 404 because the once wire no longer applies
	// — the same behaviour as the Rust host's update_routine_once.
	if _, err := s.UpdateOnce(ctx, owner, created.ID, OnceInput{
		Schedule: json.RawMessage(`{"kind":"daily","time":"09:00"}`),
	}); !IsNotFound(err) {
		t.Fatalf("UpdateOnce to daily should be not_found, got %v", err)
	}
	listed, err = s.ListOnce(ctx, owner)
	if err != nil {
		t.Fatalf("ListOnce after kind change: %v", err)
	}
	if len(listed) != 0 {
		t.Fatalf("ListOnce after kind change = %d, want 0 (row kept but hidden)", len(listed))
	}

	// Another owner's rows are not visible (and not loadable).
	other := Owner{Kind: "agent", ID: "agent-2"}
	if _, err := s.LoadOnce(ctx, other, created.ID); !IsNotFound(err) {
		t.Fatalf("other owner's LoadOnce should be not_found, got %v", err)
	}
}

// --- scheduler tests -----------------------------------------------------

type fakeExecutor struct {
	calls []RunContext
	err   error
}

func (f *fakeExecutor) Execute(ctx context.Context, run RunContext) error {
	f.calls = append(f.calls, run)
	return f.err
}

func saveDueRoutine(t *testing.T, s *Store, agentID string, limitPolicy *string) Routine {
	t.Helper()
	ctx := context.Background()
	created, err := s.SaveRoutine(ctx, agentID, "", RoutineInput{
		Name:        strptr("Hourly"),
		Instruction: strptr("tick"),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"interval","amount":1,"unit":"hours","anchorAt":"2026-01-01T00:00:00Z"}`),
		LimitPolicy: limitPolicy,
	})
	if err != nil {
		t.Fatalf("SaveRoutine: %v", err)
	}
	// Force it due: move the trigger's next run into the past.
	db := s.db
	if _, err := db.Exec(ctx,
		"UPDATE projection_routine_triggers SET next_run_at = ? WHERE routine_id = ?",
		"2026-01-02T00:00:00.000Z", created.ID); err != nil {
		t.Fatalf("force due: %v", err)
	}
	return created
}

func TestSchedulerTickFiresAndAdvances(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	created := saveDueRoutine(t, s, "agent-1", nil)
	exec := &fakeExecutor{}
	sch := NewScheduler(s, exec)
	sch.Align = 0
	sch.Interval = time.Hour // never reached in this test

	if err := sch.Tick(ctx, mustTime(t, "2026-01-02T00:30:00Z")); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if len(exec.calls) != 1 {
		t.Fatalf("executor calls = %d, want 1", len(exec.calls))
	}
	if !exec.calls[0].Quiet {
		t.Fatalf("scheduled run must be quiet")
	}
	if exec.calls[0].Kind != "scheduled" {
		t.Fatalf("run kind = %q, want scheduled", exec.calls[0].Kind)
	}
	runs, err := s.ListRuns(ctx, "agent-1", created.ID, 10)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].Status == nil || *runs[0].Status != "succeeded" {
		t.Fatalf("runs = %+v, want 1 succeeded run", runs)
	}
	// The trigger advanced past the tick instant.
	loaded, err := s.LoadRoutine(ctx, "agent-1", created.ID)
	if err != nil {
		t.Fatalf("LoadRoutine: %v", err)
	}
	if loaded.Trigger.NextRunAt == nil {
		t.Fatalf("trigger has no nextRunAt after tick")
	}
	next, err := time.Parse("2006-01-02T15:04:05.000Z", *loaded.Trigger.NextRunAt)
	if err != nil {
		t.Fatalf("nextRunAt parse: %v", err)
	}
	if !next.After(mustTime(t, "2026-01-02T00:30:00Z")) {
		t.Fatalf("trigger did not advance: nextRunAt = %s", *loaded.Trigger.NextRunAt)
	}
}

func TestSchedulerTickSkipWhenBusy(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	created := saveDueRoutine(t, s, "agent-1", strptr("skip"))
	// A run is still going: the occurrence must be dropped, not stacked.
	if _, err := s.InsertRun(ctx, created, "scheduled", nil, "2026-01-02T00:00:00.000Z"); err != nil {
		t.Fatalf("InsertRun: %v", err)
	}
	exec := &fakeExecutor{}
	sch := NewScheduler(s, exec)
	if err := sch.Tick(ctx, mustTime(t, "2026-01-02T00:30:00Z")); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if len(exec.calls) != 0 {
		t.Fatalf("executor calls = %d, want 0 (skip policy, run busy)", len(exec.calls))
	}
	runs, err := s.ListRuns(ctx, "agent-1", created.ID, 10)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want 2 (busy + cancelled)", len(runs))
	}
	// Newest first: the cancelled drop is on top.
	if runs[0].Status == nil || *runs[0].Status != "cancelled" {
		t.Fatalf("newest run status = %v, want cancelled", runs[0].Status)
	}
	if runs[0].Error == nil || *runs[0].Error != "the previous run was still going" {
		t.Fatalf("cancelled run error = %v", runs[0].Error)
	}
}

func TestSchedulerTickRetiresPassedSchedule(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	created := saveDueRoutine(t, s, "agent-1", nil)
	// Corrupt the timezone to one the scheduler cannot load: the tick
	// must retire the routine instead of firing it forever.
	if _, err := s.db.Exec(ctx,
		"UPDATE projection_agent_routines SET timezone = ? WHERE routine_id = ?",
		"Mars/Olympus", created.ID); err != nil {
		t.Fatalf("corrupt timezone: %v", err)
	}
	exec := &fakeExecutor{}
	sch := NewScheduler(s, exec)
	if err := sch.Tick(ctx, mustTime(t, "2026-01-02T00:30:00Z")); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if len(exec.calls) != 0 {
		t.Fatalf("executor calls = %d, want 0 (retired)", len(exec.calls))
	}
	loaded, err := s.LoadRoutine(ctx, "agent-1", created.ID)
	if err != nil {
		t.Fatalf("LoadRoutine: %v", err)
	}
	if loaded.Active {
		t.Fatalf("routine should be retired (active=false)")
	}
}

func TestSchedulerRunNowAndFailure(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	created, err := s.SaveRoutine(ctx, "agent-1", "", RoutineInput{
		Name:        strptr("Manual"),
		Instruction: strptr("run now"),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"daily","time":"09:00"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine: %v", err)
	}
	exec := &fakeExecutor{}
	sch := NewScheduler(s, exec)
	run, err := sch.RunNow(ctx, "agent-1", created.ID)
	if err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	if run.Status == nil || *run.Status != "succeeded" {
		t.Fatalf("run status = %v, want succeeded", run.Status)
	}
	if len(exec.calls) != 1 || exec.calls[0].Quiet {
		t.Fatalf("manual test run must not be quiet (calls=%d)", len(exec.calls))
	}

	// A failing turn records the failure on the run and the run is
	// returned (the failure lives in the run, not in an API error).
	exec.err = errors.New("agent exploded")
	run, err = sch.RunNow(ctx, "agent-1", created.ID)
	if err != nil {
		t.Fatalf("RunNow with a failing executor should return the failed run, got %v", err)
	}
	if run.Status == nil || *run.Status != "failed" {
		t.Fatalf("run status = %v, want failed", run.Status)
	}
	runs, err := s.ListRuns(ctx, "agent-1", created.ID, 10)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(runs))
	}
	if runs[0].Status == nil || *runs[0].Status != "failed" {
		t.Fatalf("newest run status = %v, want failed", runs[0].Status)
	}
	if runs[0].Error == nil || *runs[0].Error != "agent exploded" {
		t.Fatalf("failed run error = %v", runs[0].Error)
	}
}

func TestSchedulerLoopStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := openTestStore(t)
	sch := NewScheduler(s, &fakeExecutor{})
	sch.Align = 5 * time.Millisecond
	sch.Interval = 5 * time.Millisecond
	done := make(chan struct{})
	go func() {
		sch.Loop(ctx)
		close(done)
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("Loop did not stop after context cancel")
	}
}

func TestFinishRunTruncatesError(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	created, err := s.SaveRoutine(ctx, "agent-1", "", RoutineInput{
		Name:        strptr("R"),
		Instruction: strptr("i"),
		Timezone:    strptr("UTC"),
		Schedule:    json.RawMessage(`{"kind":"daily","time":"09:00"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine: %v", err)
	}
	runID, err := s.InsertRun(ctx, created, "manual", nil, nowRFC3339Millis())
	if err != nil {
		t.Fatalf("InsertRun: %v", err)
	}
	long := ""
	for i := 0; i < 600; i++ {
		long += "e"
	}
	if err := s.FinishRun(ctx, runID, "failed", &long); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	run, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if run.Error == nil || len([]rune(*run.Error)) != 500 {
		t.Fatalf("error length = %v, want 500 runes", run.Error)
	}
}
