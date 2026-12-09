package usage

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Hermetic tests for the context_usage emitter: fake snapshot /
// context / base sources and a recording sink only. No network,
// no real userData, no real keys.

const contextUsageSentinel = "sk-test-SENTINEL-secret"

type contextUsageFakeSink struct {
	events []map[string]any
}

func (s *contextUsageFakeSink) EmitMap(payload map[string]any) {
	raw, _ := json.Marshal(payload)
	var copy map[string]any
	_ = json.Unmarshal(raw, &copy)
	s.events = append(s.events, copy)
}

func (s *contextUsageFakeSink) types() []string {
	out := make([]string, 0, len(s.events))
	for _, event := range s.events {
		kind, _ := event["type"].(string)
		out = append(out, kind)
	}
	return out
}

type contextUsageFakeSnapshot struct {
	results []struct {
		usage teamapi.AccountUsage
		err   error
	}
	calls int
}

func (f *contextUsageFakeSnapshot) snapshot(context.Context) (teamapi.AccountUsage, error) {
	idx := f.calls
	f.calls++
	if idx >= len(f.results) {
		idx = len(f.results) - 1
	}
	return f.results[idx].usage, f.results[idx].err
}

func contextUsageFloat(value float64) *float64 { return &value }
func contextUsageBool(value bool) *bool        { return &value }

func contextUsageWindow(percent float64) *teamapi.AccountUsageWindow {
	return &teamapi.AccountUsageWindow{
		UsedPercent:        percent,
		WindowDurationMins: contextUsageFloat(300),
	}
}

func contextUsageLimit(percent float64, credits *bool) teamapi.AccountUsageLimit {
	return teamapi.AccountUsageLimit{
		ID:               "opencode",
		Primary:          contextUsageWindow(percent),
		CreditsAvailable: credits,
	}
}

func contextUsageBase() map[string]any {
	return map[string]any{
		"type": "runtime-snapshot",
		"snapshot": map[string]any{
			"agents":                  []any{},
			"activeTurns":             []any{},
			"work":                    []any{},
			"latestMessages":          []any{},
			"attentionComplete":       true,
			"pendingPrompts":          []any{},
			"pendingApprovals":        []any{},
			"pendingBrowserTakeovers": []any{},
			"failedTurns":             []any{},
		},
	}
}

func contextUsageState(used float64) teamapi.ContextState {
	return teamapi.ContextState{
		BotID:    "agent-1",
		ThreadID: "thread-1",
		Usage: &teamapi.ContextUsage{
			UsedTokens:    used,
			WindowTokens:  200000,
			AutoCompactAt: contextUsageFloat(0.9),
			NativeManaged: true,
			Estimated:     contextUsageBool(false),
			Categories: []teamapi.ContextUsageCategory{
				{Category: "messages", Tokens: 40000},
				{Category: "tools", Tokens: 12000},
			},
		},
		Compaction: &teamapi.ContextCompaction{
			ID:           "compaction-1",
			StartedAt:    1793000000000,
			Status:       "completed",
			BeforeTokens: contextUsageFloat(180000),
			AfterTokens:  contextUsageFloat(52000),
		},
	}
}

func contextUsageJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestContextUsageUsageChangedEventShape(t *testing.T) {
	t.Parallel()
	event := UsageChangedEvent(teamapi.AccountUsage{
		Limits: []teamapi.AccountUsageLimit{contextUsageLimit(42, contextUsageBool(true))},
	})
	if len(event) != 2 || event["type"] != "usage-changed" {
		t.Fatalf("event keys/type = %v", event)
	}
	usage, ok := event["usage"].(map[string]any)
	if !ok {
		t.Fatalf("usage = %T", event["usage"])
	}
	limits, ok := usage["limits"].([]any)
	if !ok || len(limits) != 1 {
		t.Fatalf("limits = %v", usage["limits"])
	}
	limit, ok := limits[0].(map[string]any)
	if !ok {
		t.Fatalf("limit = %T", limits[0])
	}
	if limit["id"] != "opencode" || limit["creditsAvailable"] != true || limit["secondary"] != nil {
		t.Fatalf("limit = %v", limit)
	}
	primary, ok := limit["primary"].(map[string]any)
	if !ok || primary["usedPercent"] != float64(42) {
		t.Fatalf("primary = %v", limit["primary"])
	}

	// Nil limits render [], never null (the wire shape).
	empty := UsageChangedEvent(teamapi.AccountUsage{})
	if got := contextUsageJSON(t, empty); got != `{"type":"usage-changed","usage":{"limits":[]}}` {
		t.Fatalf("empty event = %s", got)
	}
}

func TestContextUsageRuntimeSnapshotShape(t *testing.T) {
	t.Parallel()
	invalid := contextUsageState(1000)
	invalid.Usage.WindowTokens = 0 // fails sending-mode validity
	unknownCategory := contextUsageState(2000)
	unknownCategory.ThreadID = "thread-2"
	unknownCategory.Usage.Categories = append(
		unknownCategory.Usage.Categories,
		teamapi.ContextUsageCategory{Category: "bogus", Tokens: 1},
	)
	reason := "somethingElse"
	withReason := contextUsageState(3000)
	withReason.ThreadID = "thread-3"
	withReason.Compaction.Reason = &reason

	event, err := RuntimeSnapshotContextEvent(contextUsageBase(), ContextStates{
		States:       []teamapi.ContextState{contextUsageState(52000), invalid},
		ThreadStates: []teamapi.ContextState{unknownCategory, withReason},
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, ok := event["snapshot"].(map[string]any)
	if !ok {
		t.Fatalf("snapshot = %T", event["snapshot"])
	}
	states, ok := snapshot["contextStates"].([]any)
	if !ok || len(states) != 1 {
		t.Fatalf("contextStates = %v", snapshot["contextStates"])
	}
	first, _ := states[0].(map[string]any)
	if first["botId"] != "agent-1" || first["threadId"] != "thread-1" {
		t.Fatalf("state ids = %v", first)
	}
	if _, present := first["agentId"]; present {
		t.Fatalf("wire state must use botId, got agentId: %v", first)
	}
	usage, _ := first["usage"].(map[string]any)
	if usage["usedTokens"] != float64(52000) || usage["windowTokens"] != float64(200000) {
		t.Fatalf("usage = %v", usage)
	}
	categories, _ := usage["categories"].([]any)
	if len(categories) != 2 {
		t.Fatalf("categories = %v", usage["categories"])
	}
	// Thread states: unknown category dropped by the projection,
	// non-cacheExpiry compaction reason dropped.
	threadStates, _ := snapshot["threadContextStates"].([]any)
	if len(threadStates) != 2 {
		t.Fatalf("threadContextStates = %v", snapshot["threadContextStates"])
	}
	second, _ := threadStates[0].(map[string]any)
	secondUsage, _ := second["usage"].(map[string]any)
	if cats, _ := secondUsage["categories"].([]any); len(cats) != 2 {
		t.Fatalf("bogus category not dropped: %v", secondUsage["categories"])
	}
	third, _ := threadStates[1].(map[string]any)
	compaction, _ := third["compaction"].(map[string]any)
	if _, present := compaction["reason"]; present {
		t.Fatalf("non-cacheExpiry reason not dropped: %v", compaction)
	}
	// Base snapshot fields survive untouched.
	if snapshot["attentionComplete"] != true {
		t.Fatalf("base fields lost: %v", snapshot)
	}
}

func TestContextUsageRuntimeSnapshotBaseErrors(t *testing.T) {
	t.Parallel()
	if _, err := RuntimeSnapshotContextEvent(nil, ContextStates{}); !errors.Is(err, ErrNoSnapshotBase) {
		t.Fatalf("nil base err = %v, want ErrNoSnapshotBase", err)
	}
	notSnapshot := map[string]any{"type": "usage-changed", "usage": map[string]any{}}
	if _, err := RuntimeSnapshotContextEvent(notSnapshot, ContextStates{}); !errors.Is(err, ErrInvalidSnapshot) {
		t.Fatalf("wrong type err = %v, want ErrInvalidSnapshot", err)
	}
	noSnapshot := map[string]any{"type": "runtime-snapshot"}
	if _, err := RuntimeSnapshotContextEvent(noSnapshot, ContextStates{}); !errors.Is(err, ErrInvalidSnapshot) {
		t.Fatalf("no snapshot err = %v, want ErrInvalidSnapshot", err)
	}
}

func TestContextUsagePollEmitsOnChange(t *testing.T) {
	t.Parallel()
	sink := &contextUsageFakeSink{}
	usage42 := teamapi.AccountUsage{Limits: []teamapi.AccountUsageLimit{contextUsageLimit(42, nil)}}
	usage43 := teamapi.AccountUsage{Limits: []teamapi.AccountUsageLimit{contextUsageLimit(43, nil)}}
	fake := &contextUsageFakeSnapshot{results: []struct {
		usage teamapi.AccountUsage
		err   error
	}{{usage: usage42}, {usage: usage42}, {usage: usage43}}}
	emitter := NewEmitter(EmitterOptions{Snapshot: fake.snapshot, Sink: sink})
	ctx := context.Background()

	result, err := emitter.Poll(ctx)
	if err != nil || result != (PollResult{}) || len(sink.events) != 0 {
		t.Fatalf("baseline poll = %+v, %v, events=%d", result, err, len(sink.events))
	}
	result, err = emitter.Poll(ctx)
	if err != nil || result != (PollResult{}) || len(sink.events) != 0 {
		t.Fatalf("unchanged poll = %+v, %v, events=%d", result, err, len(sink.events))
	}
	result, err = emitter.Poll(ctx)
	if err != nil || !result.UsageChanged || result.CreditsChanged {
		t.Fatalf("changed poll = %+v, %v", result, err)
	}
	if got := sink.types(); len(got) != 1 || got[0] != "usage-changed" {
		t.Fatalf("events = %v", got)
	}
	usage, _ := sink.events[0]["usage"].(map[string]any)
	limits, _ := usage["limits"].([]any)
	limit, _ := limits[0].(map[string]any)
	primary, _ := limit["primary"].(map[string]any)
	if primary["usedPercent"] != float64(43) {
		t.Fatalf("emitted percent = %v", primary["usedPercent"])
	}
}

func TestContextUsagePollCreditsFlip(t *testing.T) {
	t.Parallel()
	sink := &contextUsageFakeSink{}
	withCredits := func(available *bool) teamapi.AccountUsage {
		return teamapi.AccountUsage{Limits: []teamapi.AccountUsageLimit{contextUsageLimit(42, available)}}
	}
	fake := &contextUsageFakeSnapshot{results: []struct {
		usage teamapi.AccountUsage
		err   error
	}{
		{usage: withCredits(nil)},                     // undefined: never emits
		{usage: withCredits(contextUsageBool(true))},  // first defined: emits (Bun #noteCredits)
		{usage: withCredits(contextUsageBool(true))},  // unchanged: silent
		{usage: withCredits(contextUsageBool(false))}, // flip: emits
	}}
	emitter := NewEmitter(EmitterOptions{Snapshot: fake.snapshot, Sink: sink})
	ctx := context.Background()

	if result, err := emitter.Poll(ctx); err != nil || result.CreditsChanged {
		t.Fatalf("undefined poll = %+v, %v", result, err)
	}
	result, err := emitter.Poll(ctx)
	if err != nil || !result.CreditsChanged || !result.UsageChanged {
		t.Fatalf("first-defined poll = %+v, %v", result, err)
	}
	if got := sink.types(); len(got) != 2 || got[0] != "usage-credits-changed" || got[1] != "usage-changed" {
		t.Fatalf("events = %v (credits must precede usage, Bun order)", got)
	}
	if result, err := emitter.Poll(ctx); err != nil || result != (PollResult{}) {
		t.Fatalf("unchanged poll = %+v, %v", result, err)
	}
	result, err = emitter.Poll(ctx)
	if err != nil || !result.CreditsChanged {
		t.Fatalf("flip poll = %+v, %v", result, err)
	}
	// The reader flip must never fabricate openbot-credits-changed:
	// its Bun producers are media spend / account socket, not usage.
	for _, kind := range sink.types() {
		if kind == "openbot-credits-changed" {
			t.Fatalf("Poll fabricated openbot-credits-changed: %v", sink.types())
		}
	}
	if got := contextUsageJSON(t, sink.events[0]); got != `{"type":"usage-credits-changed"}` {
		t.Fatalf("credits event = %s", got)
	}
}

func TestContextUsagePollReaderFailureRedaction(t *testing.T) {
	t.Parallel()
	sink := &contextUsageFakeSink{}
	good := teamapi.AccountUsage{Limits: []teamapi.AccountUsageLimit{contextUsageLimit(42, nil)}}
	fake := &contextUsageFakeSnapshot{results: []struct {
		usage teamapi.AccountUsage
		err   error
	}{
		{err: errors.New("dial failed with token " + contextUsageSentinel)},
		{usage: good},
	}}
	emitter := NewEmitter(EmitterOptions{Snapshot: fake.snapshot, Sink: sink})
	ctx := context.Background()

	_, err := emitter.Poll(ctx)
	if !errors.Is(err, ErrSnapshotRead) {
		t.Fatalf("err = %v, want ErrSnapshotRead", err)
	}
	if strings.Contains(err.Error(), contextUsageSentinel) {
		t.Fatalf("error leaked source secret: %v", err)
	}
	if len(sink.events) != 0 {
		t.Fatalf("failed poll emitted: %v", sink.types())
	}
	// State untouched: the next good poll is still the baseline.
	result, err := emitter.Poll(ctx)
	if err != nil || result != (PollResult{}) || len(sink.events) != 0 {
		t.Fatalf("recovery poll = %+v, %v, events=%d", result, err, len(sink.events))
	}
}

func TestContextUsagePollContextFailureIsAllOrNothing(t *testing.T) {
	t.Parallel()
	sink := &contextUsageFakeSink{}
	fake := &contextUsageFakeSnapshot{results: []struct {
		usage teamapi.AccountUsage
		err   error
	}{{usage: teamapi.AccountUsage{Limits: []teamapi.AccountUsageLimit{contextUsageLimit(42, nil)}}}}}
	failing := true
	emitter := NewEmitter(EmitterOptions{
		Snapshot: fake.snapshot,
		ContextStates: func(context.Context) (ContextStates, error) {
			if failing {
				return ContextStates{}, errors.New("boom " + contextUsageSentinel)
			}
			return ContextStates{States: []teamapi.ContextState{contextUsageState(1000)}}, nil
		},
		SnapshotBase: func(context.Context) (map[string]any, error) { return contextUsageBase(), nil },
		Sink:         sink,
	})
	ctx := context.Background()

	_, err := emitter.Poll(ctx)
	if !errors.Is(err, ErrContextRead) {
		t.Fatalf("err = %v, want ErrContextRead", err)
	}
	if strings.Contains(err.Error(), contextUsageSentinel) {
		t.Fatalf("error leaked source secret: %v", err)
	}
	if len(sink.events) != 0 {
		t.Fatalf("failed poll emitted (usage side must wait): %v", sink.types())
	}
	failing = false
	result, err := emitter.Poll(ctx)
	if err != nil || result != (PollResult{}) {
		t.Fatalf("recovery poll = %+v, %v (both halves baseline)", result, err)
	}
}

func TestContextUsagePollEmitsRuntimeSnapshotOnContextChange(t *testing.T) {
	t.Parallel()
	sink := &contextUsageFakeSink{}
	current := []teamapi.ContextState{contextUsageState(1000)}
	emitter := NewEmitter(EmitterOptions{
		ContextStates: func(context.Context) (ContextStates, error) {
			return ContextStates{States: current}, nil
		},
		SnapshotBase: func(context.Context) (map[string]any, error) { return contextUsageBase(), nil },
		Sink:         sink,
	})
	ctx := context.Background()

	if result, err := emitter.Poll(ctx); err != nil || result.ContextChanged {
		t.Fatalf("baseline poll = %+v, %v", result, err)
	}
	if result, err := emitter.Poll(ctx); err != nil || result.ContextChanged {
		t.Fatalf("unchanged poll = %+v, %v", result, err)
	}
	current = []teamapi.ContextState{contextUsageState(52000)}
	result, err := emitter.Poll(ctx)
	if err != nil || !result.ContextChanged || result.UsageChanged {
		t.Fatalf("changed poll = %+v, %v", result, err)
	}
	if got := sink.types(); len(got) != 1 || got[0] != "runtime-snapshot" {
		t.Fatalf("events = %v", got)
	}
	snapshot, _ := sink.events[0]["snapshot"].(map[string]any)
	states, _ := snapshot["contextStates"].([]any)
	if len(states) != 1 {
		t.Fatalf("contextStates = %v", snapshot["contextStates"])
	}
	first, _ := states[0].(map[string]any)
	usage, _ := first["usage"].(map[string]any)
	if usage["usedTokens"] != float64(52000) {
		t.Fatalf("emitted usedTokens = %v", usage["usedTokens"])
	}
	if got := contextUsageJSON(t, sink.events[0]); strings.Contains(got, contextUsageSentinel) {
		t.Fatalf("event leaked secret material: %s", got)
	}
}

func TestContextUsagePollSkipsContextWithoutProducer(t *testing.T) {
	t.Parallel()
	sink := &contextUsageFakeSink{}
	ctx := context.Background()

	// Context source wired but reporting nothing: no fabrication.
	empty := NewEmitter(EmitterOptions{
		ContextStates: func(context.Context) (ContextStates, error) {
			return ContextStates{}, nil
		},
		SnapshotBase: func(context.Context) (map[string]any, error) { return contextUsageBase(), nil },
		Sink:         sink,
	})
	if result, err := empty.Poll(ctx); err != nil || result != (PollResult{}) {
		t.Fatalf("empty-context poll = %+v, %v", result, err)
	}
	// Context source wired but no snapshot base producer.
	noBase := NewEmitter(EmitterOptions{
		ContextStates: func(context.Context) (ContextStates, error) {
			return ContextStates{States: []teamapi.ContextState{contextUsageState(1000)}}, nil
		},
		Sink: sink,
	})
	if result, err := noBase.Poll(ctx); err != nil || result != (PollResult{}) {
		t.Fatalf("no-base poll = %+v, %v", result, err)
	}
	if len(sink.events) != 0 {
		t.Fatalf("events fabricated without producer: %v", sink.types())
	}
}

func TestContextUsageOpenBotCreditsEvent(t *testing.T) {
	t.Parallel()
	if got := contextUsageJSON(t, OpenBotCreditsChangedEvent()); got != `{"type":"openbot-credits-changed"}` {
		t.Fatalf("builder event = %s", got)
	}
	// Parses back through the teamapi codec port.
	parsed, err := teamapi.ParseOpenBotCreditsChangedEvent([]byte(`{"type":"openbot-credits-changed","extra":1}`))
	if err != nil || parsed.Type != teamapi.EventOpenBotCreditsChanged {
		t.Fatalf("parsed = %+v, %v", parsed, err)
	}
	sink := &contextUsageFakeSink{}
	emitter := NewEmitter(EmitterOptions{Sink: sink})
	if !emitter.EmitOpenBotCreditsChanged() {
		t.Fatal("EmitOpenBotCreditsChanged = false with sink wired")
	}
	if got := sink.types(); len(got) != 1 || got[0] != "openbot-credits-changed" {
		t.Fatalf("events = %v", got)
	}
	if NewEmitter(EmitterOptions{}).EmitOpenBotCreditsChanged() {
		t.Fatal("EmitOpenBotCreditsChanged = true with nil sink")
	}
}

func TestContextUsagePollNilSeamsAndCancelledContext(t *testing.T) {
	t.Parallel()
	var zero Emitter
	if result, err := zero.Poll(context.Background()); err != nil || result != (PollResult{}) {
		t.Fatalf("zero emitter poll = %+v, %v", result, err)
	}
	if result, err := NewEmitter(EmitterOptions{}).Poll(context.Background()); err != nil || result != (PollResult{}) {
		t.Fatalf("empty emitter poll = %+v, %v", result, err)
	}

	calls := 0
	emitter := NewEmitter(EmitterOptions{
		Snapshot: func(context.Context) (teamapi.AccountUsage, error) {
			calls++
			return teamapi.AccountUsage{}, nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := emitter.Poll(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if calls != 0 {
		t.Fatalf("snapshot read %d times on cancelled poll", calls)
	}
}
