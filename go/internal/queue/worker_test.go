package queue

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestQueuedTurnTimeout(t *testing.T) {
	cases := []struct {
		body string
		want time.Duration
	}{
		{`{}`, 360 * time.Second},               // default 180 s, doubled
		{`{"timeout_s":60}`, 120 * time.Second}, // timeout_s wins
		{`{"timeout":60,"timeout_s":30}`, 60 * time.Second},
		{`{"timeoutSec":45}`, 90 * time.Second},
		{`{"timeout":900}`, 1200 * time.Second},   // capped at 600 s, doubled
		{`{"timeout_s":0}`, 360 * time.Second},    // zero is not a timeout
		{`{"timeout_s":-5}`, 360 * time.Second},   // negative is not a timeout
		{`{"timeout_s":30.5}`, 360 * time.Second}, // non-integer does not count
		{`{"timeout_s":"60"}`, 360 * time.Second}, // string does not count
		{`not json`, 360 * time.Second},
		{``, 360 * time.Second},
	}
	for _, tc := range cases {
		if got := QueuedTurnTimeout(json.RawMessage(tc.body)); got != tc.want {
			t.Errorf("body %s: want %v, got %v", tc.body, tc.want, got)
		}
	}
}

func TestFailureEventsShape(t *testing.T) {
	turnID := "turn-1"
	entry := testEntry("d1")
	entry.TurnID = &turnID
	errEvent, doneEvent := FailureEvents("a1", entry, "reported-1", "th1")
	if errEvent["type"] != "error" || errEvent["botId"] != "a1" || errEvent["code"] != "turn_failed" {
		t.Fatalf("wrong error event: %v", errEvent)
	}
	if errEvent["message"] != "O agente não conseguiu concluir este turno." {
		t.Fatalf("wrong error message: %v", errEvent["message"])
	}
	retry, ok := errEvent["retry"].(map[string]any)
	if !ok || retry["turnId"] != "turn-1" || retry["attempts"] != 1 {
		t.Fatalf("wrong retry target: %v", errEvent["retry"])
	}
	if _, ok := retry["models"].([]any); !ok {
		t.Fatalf("retry models must be an array: %v", retry["models"])
	}
	if doneEvent["type"] != "turn-completed" || doneEvent["botId"] != "a1" ||
		doneEvent["threadId"] != "th1" || doneEvent["turnId"] != "turn-1" ||
		doneEvent["status"] != "failed" {
		t.Fatalf("wrong completed event: %v", doneEvent)
	}

	// The entry's own turn id wins over the reported one; without
	// either, the message id is the turn uuid.
	entry.TurnID = nil
	_, doneEvent = FailureEvents("a1", entry, "reported-2", "th1")
	if doneEvent["turnId"] != "reported-2" {
		t.Fatalf("want reported turn id, got %v", doneEvent["turnId"])
	}
	_, doneEvent = FailureEvents("a1", entry, "", "th1")
	if doneEvent["turnId"] != "m-d1" {
		t.Fatalf("want message id fallback, got %v", doneEvent["turnId"])
	}
}

// fakeRunner is a controllable turn executor for the drain tests.
type fakeRunner struct {
	mu            sync.Mutex
	ran           []string
	cancelCalls   int
	shutdownCalls int
	runFn         func(ctx context.Context, agentID string, entry Entry) TurnResult
}

func (f *fakeRunner) RunTurn(ctx context.Context, agentID string, entry Entry) TurnResult {
	f.mu.Lock()
	f.ran = append(f.ran, entry.ID)
	f.mu.Unlock()
	if f.runFn != nil {
		return f.runFn(ctx, agentID, entry)
	}
	return TurnResult{TurnID: "turn-" + entry.ID}
}

func (f *fakeRunner) CancelTurn(ctx context.Context, agentID string) {
	f.mu.Lock()
	f.cancelCalls++
	f.mu.Unlock()
}

func (f *fakeRunner) ShutdownAgent(ctx context.Context, agentID string) {
	f.mu.Lock()
	f.shutdownCalls++
	f.mu.Unlock()
}

func (f *fakeRunner) ranIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.ran))
	copy(out, f.ran)
	return out
}

// waitFor polls cond until it is true or the deadline passes.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestDrainRunsEntriesInOrder(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	runner := &fakeRunner{}
	var changedMu sync.Mutex
	changed := 0
	hooks := Hooks{
		Runner: runner,
		OnQueueChanged: func(ctx context.Context, agentID string, snap Snapshot) {
			changedMu.Lock()
			changed++
			changedMu.Unlock()
		},
	}
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	rt.Enqueue(ctx, "a1", testEntry("d2"))
	rt.EnsureWorker(ctx, "a1", hooks)

	waitFor(t, 5*time.Second, "both turns to run", func() bool {
		return len(runner.ranIDs()) == 2
	})
	if got := runner.ranIDs(); got[0] != "d1" || got[1] != "d2" {
		t.Fatalf("want turns in order d1,d2, got %v", got)
	}
	waitFor(t, 5*time.Second, "queue to drain", func() bool {
		return len(rt.Snapshot(ctx, "a1").Deliveries) == 0
	})
	changedMu.Lock()
	n := changed
	changedMu.Unlock()
	if n != 2 {
		t.Fatalf("want one queue-changed per finished entry, got %d", n)
	}
}

func TestDrainFailureReportsOnce(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	runner := &fakeRunner{
		runFn: func(ctx context.Context, agentID string, entry Entry) TurnResult {
			return TurnResult{TurnID: "turn-" + entry.ID, ReportedError: true, Err: errors.New("boom")}
		},
	}
	var failMu sync.Mutex
	failures := 0
	hooks := Hooks{
		Runner: runner,
		OnTurnFailure: func(ctx context.Context, agentID string, entry Entry, turnID, threadID string) {
			failMu.Lock()
			failures++
			failMu.Unlock()
		},
	}
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	rt.EnsureWorker(ctx, "a1", hooks)
	waitFor(t, 5*time.Second, "queue to drain", func() bool {
		return len(rt.Snapshot(ctx, "a1").Deliveries) == 0
	})
	failMu.Lock()
	n := failures
	failMu.Unlock()
	if n != 0 {
		t.Fatalf("a turn that reported its own error must not get a second failure frame, got %d", n)
	}

	// The same failure without a reported error is visible to the app.
	runner2 := &fakeRunner{
		runFn: func(ctx context.Context, agentID string, entry Entry) TurnResult {
			return TurnResult{TurnID: "turn-" + entry.ID, Err: errors.New("boom")}
		},
	}
	failures = 0
	hooks.Runner = runner2
	rt.Enqueue(ctx, "a1", testEntry("d2"))
	rt.EnsureWorker(ctx, "a1", hooks)
	waitFor(t, 5*time.Second, "queue to drain", func() bool {
		return len(rt.Snapshot(ctx, "a1").Deliveries) == 0
	})
	failMu.Lock()
	n = failures
	failMu.Unlock()
	if n != 1 {
		t.Fatalf("an unreported failure must emit exactly one failure frame, got %d", n)
	}
}

func TestDrainTimeoutCancelsAndShutsDown(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	// The turn never returns, even after CancelTurn: the worker must
	// wait the grace, then kill the agent child and report the timeout.
	runner := &fakeRunner{
		runFn: func(ctx context.Context, agentID string, entry Entry) TurnResult {
			select {}
		},
	}
	var failMu sync.Mutex
	failures := 0
	hooks := Hooks{
		Runner:      runner,
		CancelGrace: 50 * time.Millisecond,
		OnTurnFailure: func(ctx context.Context, agentID string, entry Entry, turnID, threadID string) {
			failMu.Lock()
			failures++
			failMu.Unlock()
		},
	}
	entry := testEntry("d1")
	entry.Body = json.RawMessage(`{"text":"hi d1","timeout_s":1}`)
	rt.Enqueue(ctx, "a1", entry)
	rt.EnsureWorker(ctx, "a1", hooks)

	// Deadline is 2 s (timeout 1 s, doubled); the grace is 50 ms.
	waitFor(t, 10*time.Second, "shutdown after timeout", func() bool {
		runner.mu.Lock()
		defer runner.mu.Unlock()
		return runner.shutdownCalls == 1
	})
	runner.mu.Lock()
	cancels, shutdowns := runner.cancelCalls, runner.shutdownCalls
	runner.mu.Unlock()
	if cancels < 1 {
		t.Fatalf("want at least one cancel, got %d", cancels)
	}
	if shutdowns != 1 {
		t.Fatalf("want exactly one shutdown, got %d", shutdowns)
	}
	waitFor(t, 5*time.Second, "queue to drain", func() bool {
		return len(rt.Snapshot(ctx, "a1").Deliveries) == 0
	})
	failMu.Lock()
	n := failures
	failMu.Unlock()
	if n != 1 {
		t.Fatalf("a timed-out turn must emit exactly one failure frame, got %d", n)
	}
}

func TestDrainWorkerDiesMidTurnRequeues(t *testing.T) {
	rt := NewRuntime(nil)
	runner := &fakeRunner{
		runFn: func(ctx context.Context, agentID string, entry Entry) TurnResult {
			<-ctx.Done()
			return TurnResult{Err: errors.New("cancelled")}
		},
	}
	hooks := Hooks{Runner: runner, CancelGrace: 50 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	entry := testEntry("d1")
	entry.Body = json.RawMessage(`{"text":"hi d1","timeout_s":60}`)
	rt.Enqueue(ctx, "a1", entry)
	rt.EnsureWorker(ctx, "a1", hooks)

	// Wait until the entry is running, then kill the worker mid-turn.
	waitFor(t, 5*time.Second, "entry to run", func() bool {
		snap := rt.Snapshot(ctx, "a1")
		return len(snap.Deliveries) == 1 && snap.Deliveries[0].Status == StatusRunning
	})
	cancel()

	// The next claim reclaims the slot and the entry waits again.
	var epoch uint64
	waitFor(t, 5*time.Second, "slot to be reclaimed", func() bool {
		var ok bool
		epoch, ok = rt.ClaimWorker(context.Background(), "a1")
		return ok
	})
	if epoch == 0 {
		t.Fatal("reclaim must mint an epoch")
	}
	snap := rt.Snapshot(context.Background(), "a1")
	if len(snap.Deliveries) != 1 || snap.Deliveries[0].Status != StatusQueued {
		t.Fatalf("dead worker's entry must wait again: %+v", snap.Deliveries)
	}
	if snap.Deliveries[0].Position == nil || *snap.Deliveries[0].Position != 1 {
		t.Fatalf("re-queued entry must be first: %+v", snap.Deliveries[0])
	}
}
