package turns

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
)

// Hermetic tests for the provider-lifecycle source: fake sinks, a
// memory-only queue runtime, no ACP process, no store, no network.

type queueHoldProviderFakeSink struct {
	mu       sync.Mutex
	restarts []string
	signIns  []string
	recovers []string
}

func (f *queueHoldProviderFakeSink) Restart(_ context.Context, agentID, provider string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restarts = append(f.restarts, agentID+":"+provider)
	return true
}

func (f *queueHoldProviderFakeSink) SignInRequired(_ context.Context, agentID, provider string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.signIns = append(f.signIns, agentID+":"+provider)
	return true
}

func (f *queueHoldProviderFakeSink) Recover(_ context.Context, agentID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recovers = append(f.recovers, agentID)
	return true
}

func (f *queueHoldProviderFakeSink) counts() (restarts, signIns, recovers int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.restarts), len(f.signIns), len(f.recovers)
}

const queueHoldProviderTransportErr = "prompt failed after restart: prompt failed after 12.3s: agent closed the connection"

func queueHoldProviderFailedEvent(agentID, errText string) Event {
	return Event{Type: "turn-completed", AgentID: agentID, TurnID: "t1", Status: StatusFailed, Error: errText}
}

func TestClassifyQueueHoldProviderFailure(t *testing.T) {
	tests := []struct {
		name    string
		errText string
		needles []string
		want    QueueHoldProviderSignal
	}{
		{"double death after internal retry", queueHoldProviderTransportErr, nil, QueueHoldProviderRestart},
		{"broken pipe", "prompt failed after 3.0s: acp: write: write |1: broken pipe", nil, QueueHoldProviderRestart},
		{"agent not running", "agent not running", nil, QueueHoldProviderRestart},
		{"initialize failed", "initialize failed: acp error -32603: boom", nil, QueueHoldProviderRestart},
		{"session new failed", "session/new failed: agent closed the connection", nil, QueueHoldProviderRestart},
		{"spawn missing binary", "acp: spawn /usr/local/bin/opencode: exec: no such file or directory", nil, QueueHoldProviderRestart},
		{"generic rpc error is none", "prompt failed after 1.0s: acp error -32603: internal error", nil, QueueHoldProviderNone},
		{"method not found is none", "prompt failed after 1.0s: acp error -32601: method not found: session/prompt", nil, QueueHoldProviderNone},
		{"synthetic no reply is none", "turns: turn ended without a reply", nil, QueueHoldProviderNone},
		{"empty is none", "", nil, QueueHoldProviderNone},
		{"auth wording without needles is none", "acp error -32000: unauthorized: please sign in", nil, QueueHoldProviderNone},
		{"auth wording with configured needle", "acp error -32000: unauthorized: please sign in", []string{"unauthorized"}, QueueHoldProviderSignIn},
		{"auth needle case and space tolerant", "Provider says: NOT SIGNED IN", []string{"  not signed in "}, QueueHoldProviderSignIn},
		{"transport wins over sign-in needle", queueHoldProviderTransportErr, []string{"closed the connection"}, QueueHoldProviderRestart},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClassifyQueueHoldProviderFailure(tt.errText, tt.needles); got != tt.want {
				t.Fatalf("Classify(%q) = %v, want %v", tt.errText, got, tt.want)
			}
		})
	}
}

func TestClassifyQueueHoldProviderEvent(t *testing.T) {
	tests := []struct {
		name string
		ev   Event
		want QueueHoldProviderSignal
	}{
		{"failed transport", queueHoldProviderFailedEvent("a1", queueHoldProviderTransportErr), QueueHoldProviderRestart},
		{"failed generic", queueHoldProviderFailedEvent("a1", "acp error -32603: boom"), QueueHoldProviderNone},
		{"completed recovers", Event{Type: "turn-completed", AgentID: "a1", Status: StatusCompleted}, QueueHoldProviderRecovered},
		{"interrupted says nothing", Event{Type: "turn-completed", AgentID: "a1", Status: StatusInterrupted, Error: queueHoldProviderTransportErr}, QueueHoldProviderNone},
		{"chunk says nothing", Event{Type: "agent_message_chunk", AgentID: "a1", Text: "hi"}, QueueHoldProviderNone},
		{"turn started says nothing", Event{Type: "turn-started", AgentID: "a1"}, QueueHoldProviderNone},
		{"error frame says nothing", Event{Type: "error", AgentID: "a1", Code: "turn_failed"}, QueueHoldProviderNone},
		{"empty status says nothing", Event{Type: "turn-completed", AgentID: "a1"}, QueueHoldProviderNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClassifyQueueHoldProviderEvent(tt.ev, nil); got != tt.want {
				t.Fatalf("ClassifyEvent(%+v) = %v, want %v", tt.ev, got, tt.want)
			}
		})
	}
}

func TestQueueHoldProviderSourceDebounceAndRecovery(t *testing.T) {
	sink := &queueHoldProviderFakeSink{}
	src := NewQueueHoldProviderSource(QueueHoldProviderDeps{Sink: sink, Threshold: 2, Wired: true})
	ctx := context.Background()
	fail := queueHoldProviderFailedEvent("a1", queueHoldProviderTransportErr)

	// First failure is debounced away.
	src.ObserveEvent(ctx, fail)
	if r, _, _ := sink.counts(); r != 0 {
		t.Fatalf("restarts after 1 failure = %d, want 0 (debounce)", r)
	}
	// An interrupted turn neither resets the count nor raises.
	src.ObserveEvent(ctx, Event{Type: "turn-completed", AgentID: "a1", Status: StatusInterrupted})
	// Second consecutive failure raises exactly once.
	src.ObserveEvent(ctx, fail)
	src.ObserveEvent(ctx, fail)
	r, _, rec := sink.counts()
	if r != 1 || rec != 0 {
		t.Fatalf("sink restarts=%d recovers=%d, want 1/0", r, rec)
	}
	if sink.restarts[0] != "a1:opencode" {
		t.Fatalf("restart call = %q, want a1:opencode", sink.restarts[0])
	}
	// Pull state agrees.
	state, err := src.ProviderLifecycle(ctx, "a1")
	if err != nil || !state.ReplacingCLI || state.Provider != "opencode" || state.SignInRequired {
		t.Fatalf("pull state = %+v, %v", state, err)
	}
	// Completion recovers once; a second completion is silent.
	src.ObserveEvent(ctx, Event{Type: "turn-completed", AgentID: "a1", Status: StatusCompleted})
	src.ObserveEvent(ctx, Event{Type: "turn-completed", AgentID: "a1", Status: StatusCompleted})
	r, _, rec = sink.counts()
	if r != 1 || rec != 1 {
		t.Fatalf("sink restarts=%d recovers=%d, want 1/1", r, rec)
	}
	state, _ = src.ProviderLifecycle(ctx, "a1")
	if state.ReplacingCLI {
		t.Fatalf("pull state after recovery = %+v, want cleared", state)
	}
	// After recovery the debounce restarts from zero.
	src.ObserveEvent(ctx, fail)
	if r, _, _ := sink.counts(); r != 1 {
		t.Fatalf("restarts after post-recovery single failure = %d, want 1", r)
	}
}

func TestQueueHoldProviderSourceDefaultThresholdIsOneObservedFailure(t *testing.T) {
	sink := &queueHoldProviderFakeSink{}
	src := NewQueueHoldProviderSource(QueueHoldProviderDeps{Sink: sink})
	src.ObserveEvent(context.Background(), queueHoldProviderFailedEvent("a1", "acp: spawn /bin/opencode: exec: no such file or directory"))
	if r, _, _ := sink.counts(); r != 1 {
		t.Fatalf("restarts = %d, want 1 (default threshold, ACP already retried internally)", r)
	}
}

func TestQueueHoldProviderSourceSignInGatedByDefault(t *testing.T) {
	sink := &queueHoldProviderFakeSink{}
	src := NewQueueHoldProviderSource(QueueHoldProviderDeps{Sink: sink, Wired: true})
	ctx := context.Background()
	authErr := "prompt failed after 1.0s: acp error -32000: unauthorized"

	src.ObserveEvent(ctx, queueHoldProviderFailedEvent("a1", authErr))
	_, s, _ := sink.counts()
	if s != 0 {
		t.Fatalf("sign-in raises = %d, want 0 without a configured seam", s)
	}
	if src.QueueHoldProviderSignInWired() {
		t.Fatal("sign-in wired without probe/needles, want false")
	}

	// With captured provider wording configured, the same text raises.
	src2 := NewQueueHoldProviderSource(QueueHoldProviderDeps{
		Sink: sink, Wired: true, SignInNeedles: []string{"unauthorized"},
	})
	if !src2.QueueHoldProviderSignInWired() {
		t.Fatal("sign-in wired with needles, want true")
	}
	src2.ObserveEvent(ctx, queueHoldProviderFailedEvent("a1", authErr))
	src2.ObserveEvent(ctx, queueHoldProviderFailedEvent("a1", authErr))
	if _, s, _ := sink.counts(); s != 1 {
		t.Fatalf("sign-in raises = %d, want 1 (transition once)", s)
	}
	state, err := src2.ProviderLifecycle(ctx, "a1")
	if err != nil || !state.SignInRequired || state.ReplacingCLI {
		t.Fatalf("pull state = %+v, %v", state, err)
	}
}

func TestQueueHoldProviderSourceSignInProbeAuthoritative(t *testing.T) {
	probe := func(_ context.Context, agentID string) bool { return agentID == "a-locked" }
	src := NewQueueHoldProviderSource(QueueHoldProviderDeps{SignInProbe: probe, Wired: true})
	ctx := context.Background()
	if !src.QueueHoldProviderSignInWired() {
		t.Fatal("sign-in wired with probe, want true")
	}
	// A completed turn does not clear probe-backed sign-in.
	src.ObserveEvent(ctx, Event{Type: "turn-completed", AgentID: "a-locked", Status: StatusCompleted})
	state, err := src.ProviderLifecycle(ctx, "a-locked")
	if err != nil || !state.SignInRequired {
		t.Fatalf("probe state = %+v, %v, want sign-in required", state, err)
	}
	state, _ = src.ProviderLifecycle(ctx, "a-open")
	if state.SignInRequired {
		t.Fatalf("probe state for other agent = %+v, want no sign-in", state)
	}
}

func TestQueueHoldProviderSourceObserveTurnResult(t *testing.T) {
	sink := &queueHoldProviderFakeSink{}
	src := NewQueueHoldProviderSource(QueueHoldProviderDeps{Sink: sink})
	ctx := context.Background()

	src.ObserveTurnResult(ctx, "a1", TurnResult{Status: StatusFailed, Err: fmt.Errorf("prompt failed after restart: %w", errors.New("agent closed the connection"))})
	src.ObserveTurnResult(ctx, "a1", TurnResult{Status: StatusFailed, Err: context.DeadlineExceeded})
	src.ObserveTurnResult(ctx, "a1", TurnResult{Status: StatusInterrupted, Err: context.Canceled})
	r, _, rec := sink.counts()
	if r != 1 || rec != 0 {
		t.Fatalf("restarts=%d recovers=%d, want 1/0 (ctx errors classify none)", r, rec)
	}
	src.ObserveTurnResult(ctx, "a1", TurnResult{Status: StatusCompleted})
	if _, _, rec := sink.counts(); rec != 1 {
		t.Fatalf("recovers = %d, want 1", rec)
	}
}

func TestQueueHoldProviderSourceGuards(t *testing.T) {
	ctx := context.Background()
	var nilSource *QueueHoldProviderSource
	nilSource.ObserveEvent(ctx, queueHoldProviderFailedEvent("a1", queueHoldProviderTransportErr)) // must not panic
	nilSource.ObserveTurnResult(ctx, "a1", TurnResult{Status: StatusCompleted})                    // must not panic
	nilSource.BindSink(nil)                                                                        // must not panic
	if nilSource.QueueHoldProviderWired() || nilSource.QueueHoldProviderSignInWired() {
		t.Fatal("nil source reports wired")
	}
	state, err := nilSource.ProviderLifecycle(ctx, "a1")
	if err != nil || state.Provider != "opencode" || state.ReplacingCLI || state.SignInRequired {
		t.Fatalf("nil source pull = %+v, %v", state, err)
	}

	src := NewQueueHoldProviderSource(QueueHoldProviderDeps{})
	if _, err := src.ProviderLifecycle(ctx, ""); !errors.Is(err, queue.ErrLifecycleInvalid) {
		t.Fatalf("empty agent err = %v, want ErrLifecycleInvalid", err)
	}
	if src.QueueHoldProviderWired() {
		t.Fatal("unwired deps report wired")
	}
	// Unknown agent: provider known, no holds invented.
	state, err = src.ProviderLifecycle(ctx, "ghost")
	if err != nil || state.Provider != "opencode" || state.ReplacingCLI || state.SignInRequired {
		t.Fatalf("ghost pull = %+v, %v", state, err)
	}
	// Invalid provider ref from the seam raises nothing.
	bad := NewQueueHoldProviderSource(QueueHoldProviderDeps{
		ProviderForAgent: func(string) (string, error) { return "NOT A REF", nil },
	})
	sink := &queueHoldProviderFakeSink{}
	bad.BindSink(sink)
	bad.ObserveEvent(ctx, queueHoldProviderFailedEvent("a1", queueHoldProviderTransportErr))
	if r, _, _ := sink.counts(); r != 0 {
		t.Fatalf("restarts with invalid provider = %d, want 0", r)
	}
}

// End-to-end over the queue mount: events observed by the source push
// transitions into a real LifecycleFinal, which stores the hold, and
// a pull Refresh through the same source agrees. Hermetic: memory
// runtime only.
func TestQueueHoldProviderSourceWithLifecycleFinal(t *testing.T) {
	ctx := context.Background()
	rt := queue.NewRuntime(nil)
	rt.Enqueue(ctx, "a1", queue.NewEntry("d1", "m-d1", "hi", nil))
	var emits []queue.Snapshot
	final := queue.NewLifecycleFinal(queue.LifecycleFinalDeps{
		Runtime: rt,
		Emit: func(agentID string, snap queue.Snapshot) {
			emits = append(emits, snap)
		},
	})
	src := NewQueueHoldProviderSource(QueueHoldProviderDeps{Sink: final, Wired: true})
	src.ObserveEvent(ctx, queueHoldProviderFailedEvent("a1", queueHoldProviderTransportErr))

	hold, ok := rt.CurrentHold("a1")
	if !ok || hold["reason"] != queue.HoldProviderRestart || hold["provider"] != "opencode" {
		t.Fatalf("stored hold = %v, %v", hold, ok)
	}
	snap := final.Snapshot(ctx, "a1")
	projected, isMap := snap.Hold.(map[string]any)
	if !isMap || projected["reason"] != queue.HoldProviderRestart {
		t.Fatalf("snapshot hold = %+v, want provider-restart (queued gate)", snap.Hold)
	}
	if len(emits) != 1 {
		t.Fatalf("emits = %d, want 1", len(emits))
	}

	// Recovery via a completed turn clears the stored hold.
	src.ObserveEvent(ctx, Event{Type: "turn-completed", AgentID: "a1", Status: StatusCompleted})
	if _, ok := rt.CurrentHold("a1"); ok {
		t.Fatal("hold still stored after recovery")
	}
	if len(emits) != 2 {
		t.Fatalf("emits after recovery = %d, want 2", len(emits))
	}
}

func TestQueueHoldProviderSourceConcurrentObserve(t *testing.T) {
	sink := &queueHoldProviderFakeSink{}
	src := NewQueueHoldProviderSource(QueueHoldProviderDeps{Sink: sink, Wired: true})
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				src.ObserveEvent(ctx, queueHoldProviderFailedEvent("a1", queueHoldProviderTransportErr))
				_, _ = src.ProviderLifecycle(ctx, "a1")
			}
		}()
	}
	wg.Wait()
	if r, _, _ := sink.counts(); r != 1 {
		t.Fatalf("restarts = %d, want exactly 1 transition", r)
	}
}
