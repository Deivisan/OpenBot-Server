package usage

// Hermetic tests for the context_usage_producer lane: fake driver,
// TempDir SQLite roster fixture, fake sink/snapshot only. No
// network, no real userData, no keys, no fabricated windows.

import (
	"context"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

type contextUsageProducerFakeDriver struct {
	active []teamapi.AgentEventsFinalActiveTurnRow
}

func (d *contextUsageProducerFakeDriver) AgentEventsFinalActiveTurns() []teamapi.AgentEventsFinalActiveTurnRow {
	return d.active
}
func (d *contextUsageProducerFakeDriver) AgentEventsFinalFailedTurns() []teamapi.AgentEventsFinalFailedTurnRow {
	return nil
}
func (d *contextUsageProducerFakeDriver) AgentEventsFinalSubagentTurns([]string) []teamapi.AgentEventsFinalSubagentTurnRow {
	return nil
}
func (d *contextUsageProducerFakeDriver) AgentEventsFinalWorkItems(context.Context, []string) []teamapi.AgentEventsFinalWorkItemRow {
	return nil
}
func (d *contextUsageProducerFakeDriver) AgentEventsFinalBackgroundWork([]string) []teamapi.AgentEventsBackgroundEntry {
	return nil
}
func (d *contextUsageProducerFakeDriver) AgentEventsFinalPlanSteps([]string) []teamapi.AgentEventsPlanStepEntry {
	return nil
}

func contextUsageProducerInt64(value int64) *int64 { return &value }

func contextUsageProducerTokens(uncached, cached, creation, output int64) teamapi.AnalyticsExtUsageTokens {
	return teamapi.AnalyticsExtUsageTokens{
		UncachedInput: contextUsageProducerInt64(uncached),
		CachedInput:   contextUsageProducerInt64(cached),
		CacheCreation: contextUsageProducerInt64(creation),
		Output:        contextUsageProducerInt64(output),
	}
}

// contextUsageProducerStore builds a TempDir roster store: a1's
// main thread is th-main; a2 has no main thread recorded.
func contextUsageProducerStore(t *testing.T) *teamapi.SQLStore {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	statements := []string{
		`CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, agent_json TEXT, sort_order INTEGER)`,
		`INSERT INTO projection_agents (agent_id, agent_json, sort_order) VALUES ('a1', '{"id":"a1","name":"Ada","threadId":"th-main"}', 1)`,
		`INSERT INTO projection_agents (agent_id, agent_json, sort_order) VALUES ('a2', '{"id":"a2","name":"Bo"}', 2)`,
	}
	for _, stmt := range statements {
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("fixture %q: %v", stmt, err)
		}
	}
	return teamapi.NewSQLStore(db)
}

func TestContextUsageProducerStatesClassification(t *testing.T) {
	t.Parallel()
	producer := NewContextUsageProducer(ContextUsageProducerDeps{
		Store:  contextUsageProducerStore(t),
		Driver: &contextUsageProducerFakeDriver{},
	})
	if !producer.Ready() {
		t.Fatal("producer must be Ready with store+driver")
	}
	producer.ObservePromptUsage("a1", "th-main", "turn-1", "sess-1",
		contextUsageProducerTokens(1000, 200, 50, 300))
	producer.ObservePromptUsage("a1", "th-task", "turn-2", "sess-2",
		contextUsageProducerTokens(10, 0, 0, 5))
	// Empty ids never record.
	producer.ObservePromptUsage("", "th-main", "turn-x", "s", contextUsageProducerTokens(1, 1, 1, 1))
	producer.ObservePromptUsage("a1", "", "turn-x", "s", contextUsageProducerTokens(1, 1, 1, 1))

	states, err := producer.States(context.Background())
	if err != nil {
		t.Fatalf("States: %v", err)
	}
	if len(states.States) != 1 || len(states.ThreadStates) != 1 {
		t.Fatalf("states=%+v threadStates=%+v, want 1+1", states.States, states.ThreadStates)
	}
	main := states.States[0]
	if main.BotID != "a1" || main.ThreadID != "th-main" {
		t.Fatalf("main state = %+v, want a1/th-main", main)
	}
	// Bun handoff parity: the per-prompt source reports no window,
	// so usage stays null (UNKNOWN_CONTEXT) — never fabricated.
	if main.Usage != nil || main.Compaction != nil {
		t.Fatalf("main usage/compaction = %+v/%+v, want nil/nil", main.Usage, main.Compaction)
	}
	if !main.Valid() {
		t.Fatal("UNKNOWN-parity state must pass Valid()")
	}
	thread := states.ThreadStates[0]
	if thread.BotID != "a1" || thread.ThreadID != "th-task" || thread.Usage != nil {
		t.Fatalf("thread state = %+v, want a1/th-task with nil usage", thread)
	}
}

func TestContextUsageProducerUsageRequiresRealWindow(t *testing.T) {
	t.Parallel()
	window := float64(200000)
	facts := func(ctx context.Context) ([]TurnUsageFact, error) {
		return []TurnUsageFact{
			{ // real window + tokens: usage built, estimated handoff shape
				AgentID: "a1", ThreadID: "th1", HasTokens: true, WindowTokens: &window,
				Tokens: contextUsageProducerTokens(1000, 200, 50, 300),
			},
			{ // no window: usage stays nil
				AgentID: "a1", ThreadID: "th2", HasTokens: true,
				Tokens: contextUsageProducerTokens(1000, 200, 50, 300),
			},
			{ // window but uncached input missing: used unknown, nil
				AgentID: "a1", ThreadID: "th3", HasTokens: true, WindowTokens: &window,
				Tokens: teamapi.AnalyticsExtUsageTokens{CachedInput: contextUsageProducerInt64(5)},
			},
			{ // window zero: invalid window, nil
				AgentID: "a1", ThreadID: "th4", HasTokens: true, WindowTokens: contextUsageFloat(0),
				Tokens: contextUsageProducerTokens(10, 0, 0, 1),
			},
		}, nil
	}
	producer := NewContextUsageProducer(ContextUsageProducerDeps{
		Facts:        facts,
		SnapshotBase: func(ctx context.Context) (map[string]any, error) { return contextUsageBase(), nil },
	})
	if !producer.Ready() {
		t.Fatal("producer must be Ready with facts+base")
	}
	states, err := producer.States(context.Background())
	if err != nil {
		t.Fatalf("States: %v", err)
	}
	// No roster store: everything classifies as thread states.
	if len(states.States) != 0 || len(states.ThreadStates) != 4 {
		t.Fatalf("states=%d threadStates=%d, want 0+4", len(states.States), len(states.ThreadStates))
	}
	withWindow := states.ThreadStates[0]
	if withWindow.Usage == nil {
		t.Fatal("th1 usage must be built with a real window")
	}
	u := withWindow.Usage
	if u.UsedTokens != 1250 || u.WindowTokens != 200000 {
		t.Fatalf("usage used/window = %v/%v, want 1250/200000", u.UsedTokens, u.WindowTokens)
	}
	if u.NativeManaged || u.AutoCompactAt != nil || u.Estimated == nil || !*u.Estimated {
		t.Fatalf("usage = %+v, want handoff estimated shape", u)
	}
	for _, state := range states.ThreadStates[1:] {
		if state.Usage != nil {
			t.Fatalf("%s usage = %+v, want nil (no real window/uncached)", state.ThreadID, state.Usage)
		}
	}
}

func TestContextUsageProducerDropsInvalidFacts(t *testing.T) {
	t.Parallel()
	before := float64(100)
	facts := func(ctx context.Context) ([]TurnUsageFact, error) {
		return []TurnUsageFact{
			{
				AgentID: "a1", ThreadID: "th-good", HasTokens: true,
				Compaction: &teamapi.ContextCompaction{
					ID: "c1", StartedAt: 1700000000000, Status: "completed", BeforeTokens: &before,
				},
			},
			{
				AgentID: "a1", ThreadID: "th-bad", HasTokens: true,
				Compaction: &teamapi.ContextCompaction{
					ID: "c2", StartedAt: 1700000000000, Status: "exploded",
				},
			},
		}, nil
	}
	producer := NewContextUsageProducer(ContextUsageProducerDeps{Facts: facts})
	states, err := producer.States(context.Background())
	if err != nil {
		t.Fatalf("States: %v", err)
	}
	if len(states.ThreadStates) != 1 || states.ThreadStates[0].ThreadID != "th-good" {
		t.Fatalf("threadStates = %+v, want only th-good", states.ThreadStates)
	}
	if states.ThreadStates[0].Compaction == nil || states.ThreadStates[0].Compaction.Status != "completed" {
		t.Fatalf("compaction must pass through: %+v", states.ThreadStates[0].Compaction)
	}
}

func TestContextUsageProducerFactsErrorPropagates(t *testing.T) {
	t.Parallel()
	sentinel := contextUsageSentinel
	producer := NewContextUsageProducer(ContextUsageProducerDeps{
		Facts: func(ctx context.Context) ([]TurnUsageFact, error) {
			return nil, errContextUsageProducerTest(sentinel)
		},
	})
	_, err := producer.States(context.Background())
	if err == nil || !strings.Contains(err.Error(), sentinel) {
		// States returns the source error unwrapped; the Emitter's
		// Poll is the redaction boundary (ErrContextRead). The
		// producer itself must not swallow it.
		t.Fatalf("States err = %v, want the source error", err)
	}
	// Through Poll the sentinel must never surface.
	emitter := NewEmitter(producer.EmitterOptions(EmitterOptions{
		ContextStates: producer.ContextStatesFunc(),
		SnapshotBase:  func(ctx context.Context) (map[string]any, error) { return contextUsageBase(), nil },
	}))
	if _, err := emitter.Poll(context.Background()); err == nil || strings.Contains(err.Error(), sentinel) {
		t.Fatalf("Poll err = %v, want redacted sentinel", err)
	}
}

type contextUsageProducerTestError string

func errContextUsageProducerTest(text string) error   { return contextUsageProducerTestError(text) }
func (e contextUsageProducerTestError) Error() string { return string(e) }

func TestContextUsageProducerPollEmitsRuntimeSnapshot(t *testing.T) {
	activeContextUsageProducer.Store(nil)
	sink := &contextUsageFakeSink{}
	snapshot := &contextUsageFakeSnapshot{results: []struct {
		usage teamapi.AccountUsage
		err   error
	}{{usage: teamapi.AccountUsage{Limits: []teamapi.AccountUsageLimit{}}}}}
	producer := NewContextUsageProducer(ContextUsageProducerDeps{
		Store:  contextUsageProducerStore(t),
		Driver: &contextUsageProducerFakeDriver{},
	})
	router := teamapi.NewRouter(contextUsageProducerStore(t), "test")
	emitter, announced := producer.Attach(router, EmitterOptions{
		Snapshot: snapshot.snapshot,
		Sink:     sink,
	})
	if len(announced) != 1 || announced[0] != teamapi.ContextUsageCapability {
		t.Fatalf("announced = %v, want [context-usage-v1] only", announced)
	}
	if caps := router.Capabilities(); !contextUsageProducerContains(caps, teamapi.ContextUsageCapability) ||
		contextUsageProducerContains(caps, teamapi.OpenBotCreditsEventsCapability) {
		t.Fatalf("capabilities = %v, want context-usage only (no credits producer)", caps)
	}

	// Baseline poll: silent.
	if _, err := emitter.Poll(context.Background()); err != nil {
		t.Fatalf("baseline Poll: %v", err)
	}
	if len(sink.events) != 0 {
		t.Fatalf("baseline emitted %v, want silent", sink.types())
	}

	// One real prompt fact (via the package-level hook the turns
	// driver line calls) establishes the context baseline on the
	// next poll (the emitter's first-states rule: silent), and a
	// second fact on a task thread changes the states: the poll
	// after that emits.
	ObserveContextUsagePrompt("a1", "th-main", "turn-1", "sess-1",
		contextUsageProducerTokens(1000, 200, 50, 300))
	if _, err := emitter.Poll(context.Background()); err != nil {
		t.Fatalf("baseline-states Poll: %v", err)
	}
	if len(sink.events) != 0 {
		t.Fatalf("baseline-states poll emitted %v, want silent", sink.types())
	}
	ObserveContextUsagePrompt("a1", "th-task", "turn-2", "sess-2",
		contextUsageProducerTokens(10, 0, 0, 5))
	result, err := emitter.Poll(context.Background())
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if !result.ContextChanged {
		t.Fatalf("result = %+v, want ContextChanged", result)
	}
	if types := sink.types(); len(types) != 1 || types[0] != EventTypeRuntimeSnapshot {
		t.Fatalf("emitted = %v, want [runtime-snapshot]", types)
	}
	event := sink.events[0]
	snap, _ := event["snapshot"].(map[string]any)
	states, _ := snap["contextStates"].([]any)
	if len(states) != 1 {
		t.Fatalf("contextStates = %v, want 1 main state", snap["contextStates"])
	}
	row, _ := states[0].(map[string]any)
	if row["botId"] != "a1" || row["threadId"] != "th-main" || row["usage"] != nil {
		t.Fatalf("state row = %v, want a1/th-main with null usage (handoff)", row)
	}
	if _, leaked := row["agentId"]; leaked {
		t.Fatal("agentId leaked on the wire (botId is the v1 key)")
	}
	threadStates, _ := snap["threadContextStates"].([]any)
	if len(threadStates) != 1 {
		t.Fatalf("threadContextStates = %v, want 1 task state", snap["threadContextStates"])
	}
	if trow, _ := threadStates[0].(map[string]any); trow["threadId"] != "th-task" || trow["usage"] != nil {
		t.Fatalf("thread state row = %v, want th-task with null usage (handoff)", trow)
	}
	// Credits seam present but silent without an emitter-bound
	// producer call; Poll never fabricates openbot-credits-changed.
	if producer.EmitOpenBotCreditsChanged() != true {
		t.Fatal("producer EmitOpenBotCreditsChanged must forward to the attached emitter")
	}
	if types := sink.types(); len(types) != 2 || types[1] != EventTypeOpenBotCredits {
		t.Fatalf("emitted after credits seam = %v", types)
	}
}

func TestContextUsageProducerNotReadyLeavesBaseUntouched(t *testing.T) {
	t.Parallel()
	producer := NewContextUsageProducer(ContextUsageProducerDeps{})
	if producer.Ready() {
		t.Fatal("empty producer must not be Ready")
	}
	if producer.SnapshotBase() != nil {
		t.Fatal("empty producer must have no SnapshotBaseFunc")
	}
	base := EmitterOptions{ContextStates: nil, SnapshotBase: nil}
	if opts := producer.EmitterOptions(base); opts.ContextStates != nil || opts.SnapshotBase != nil {
		t.Fatal("unready producer must not inject seams")
	}
	var nilProducer *ContextUsageProducer
	if nilProducer.Ready() || nilProducer.SnapshotBase() != nil || nilProducer.ContextStatesFunc() != nil {
		t.Fatal("nil producer must answer inertly")
	}
	if nilProducer.EmitOpenBotCreditsChanged() {
		t.Fatal("nil producer must not emit credits")
	}
	nilProducer.ObservePromptUsage("a1", "th", "t", "s", contextUsageProducerTokens(1, 1, 1, 1))
}

func TestContextUsageProducerCreditsGate(t *testing.T) {
	activeContextUsageProducer.Store(nil)
	producer := NewContextUsageProducer(ContextUsageProducerDeps{
		Store:           contextUsageProducerStore(t),
		Driver:          &contextUsageProducerFakeDriver{},
		CreditsProducer: true,
	})
	router := teamapi.NewRouter(contextUsageProducerStore(t), "test")
	_, announced := producer.Attach(router, EmitterOptions{})
	want := []string{teamapi.ContextUsageCapability, teamapi.OpenBotCreditsEventsCapability}
	if len(announced) != len(want) {
		t.Fatalf("announced = %v, want %v", announced, want)
	}
	for i := range want {
		if announced[i] != want[i] {
			t.Fatalf("announced = %v, want %v", announced, want)
		}
	}
}

func contextUsageProducerContains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
