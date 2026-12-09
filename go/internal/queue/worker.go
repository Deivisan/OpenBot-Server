package queue

import (
	"context"
	"encoding/json"
	"math"
	"sync"
	"time"
)

// Turn timeouts (openbot-core `rpc_shared.rs`): the per-turn timeout
// comes from the entry body (`timeout_s`, `timeout` or `timeoutSec`),
// defaults to 180 s, caps at 600 s — and the queued turn waits twice
// that long before cancelling.
const (
	// DefaultTurnTimeoutS is the per-turn timeout when the entry body
	// names none.
	DefaultTurnTimeoutS = 180
	// MaxTurnTimeoutS caps the per-turn timeout.
	MaxTurnTimeoutS = 600
	// DefaultCancelGrace is the time a cancelled turn gets to unwind
	// before the worker kills the agent child
	// (QUEUED_TURN_CANCEL_GRACE_S in the Rust worker).
	DefaultCancelGrace = 10 * time.Second
)

// TurnOutcome is what one queued turn did.
type TurnOutcome int

const (
	// TurnFinished is a turn that ran to completion.
	TurnFinished TurnOutcome = iota
	// TurnFailed is a turn that ran and failed.
	TurnFailed
	// TurnTimedOut is a turn whose deadline expired: it was cancelled
	// and awaited, never dropped mid-prompt.
	TurnTimedOut
)

// TurnResult is what the turn runner reports for one entry.
type TurnResult struct {
	// TurnID is the id the turn reported ("" when unknown).
	TurnID string
	// ReportedError is true when the turn already emitted its own error
	// frame on the events channel; the worker must not emit a second
	// one or the app shows two retry cards for one failed turn.
	ReportedError bool
	// Err is non-nil when the turn failed.
	Err error
}

// Runner runs turns for the queue worker. It is the seam between the
// queue runtime and the turn executor (ACP): the worker owns the queue
// slot and the deadline, the runner owns the agent.
type Runner interface {
	// RunTurn runs one queued entry's turn.
	RunTurn(ctx context.Context, agentID string, entry Entry) TurnResult
	// CancelTurn cancels the agent's in-flight turn.
	CancelTurn(ctx context.Context, agentID string)
	// ShutdownAgent kills the agent child when a cancelled turn does
	// not unwind.
	ShutdownAgent(ctx context.Context, agentID string)
}

// Hooks wires a drain loop to the host: the turn executor, the turn
// lock, and the event emitters. Runner is required; every other field
// is optional.
type Hooks struct {
	Runner Runner
	// TurnLock, when set, is probed (Lock then Unlock) before an entry
	// is marked running, so the snapshot never claims `running` for a
	// turn still waiting behind another one. The brief release is safe
	// because new posts see the busy queue and enqueue behind this
	// worker (mirrors the Rust worker).
	TurnLock sync.Locker
	// CancelGrace overrides DefaultCancelGrace (0 means the default).
	// Tests shorten it; production leaves it at 0.
	CancelGrace time.Duration
	// OnQueueChanged fires after each finished entry with the fresh
	// snapshot (with hold applied), and after an edit hold expires
	// with the snapshot whose stale `editing` flags were cleared.
	OnQueueChanged func(ctx context.Context, agentID string, snap Snapshot)
	// OnTurnFailure fires when a turn failed or timed out without
	// reporting its own error, so the app still sees the failure.
	// threadID is the agent's current thread ("" when unknown).
	OnTurnFailure func(ctx context.Context, agentID string, entry Entry, turnID, threadID string)
	// ResolveThread returns the agent's current thread id for the
	// turn-completed frame ("" when unknown).
	ResolveThread func(ctx context.Context, agentID string) string
}

// QueuedTurnTimeout returns how long a queued turn may run: the
// per-turn timeout from the entry body (timeout_s, timeout or
// timeoutSec), default 180 s, capped at 600 s — doubled, as the Rust
// worker waits twice the per-turn timeout before cancelling.
func QueuedTurnTimeout(body json.RawMessage) time.Duration {
	seconds := DefaultTurnTimeoutS
	if len(body) > 0 {
		var decoded map[string]any
		if json.Unmarshal(body, &decoded) == nil {
			for _, key := range []string{"timeout_s", "timeout", "timeoutSec"} {
				if v, ok := decoded[key]; ok {
					if n, ok := wholeSeconds(v); ok && n > 0 {
						seconds = n
						break
					}
				}
			}
		}
	}
	if seconds > MaxTurnTimeoutS {
		seconds = MaxTurnTimeoutS
	}
	return time.Duration(seconds*2) * time.Second
}

// wholeSeconds reads a JSON number as whole seconds (matching Rust
// Value::as_u64: non-integer numbers do not count).
func wholeSeconds(v any) (int, bool) {
	f, ok := v.(float64)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	if f != math.Trunc(f) {
		return 0, false
	}
	return int(f), true
}

// FailureEvents builds the two frames the app must see when a queued
// turn fails without reporting its own error: the `error` frame (with
// the retry card target) and the `turn-completed` failure frame. The
// turn id prefers the entry's own turn id, then the id the turn
// reported, then the message id (the turn uuid mirrors the user message
// id in send_chat). The thread id is the agent's current thread (the
// sync path reports the real thread id in turn-completed; using the
// agent id there would make the app close the wrong conversation).
func FailureEvents(agentID string, entry Entry, reportedTurnID, threadID string) (errorEvent, completedEvent map[string]any) {
	turnID := reportedTurnID
	if entry.TurnID != nil && *entry.TurnID != "" {
		turnID = *entry.TurnID
	}
	if turnID == "" {
		turnID = entry.MessageID
	}
	errorEvent = map[string]any{
		"type":    "error",
		"botId":   agentID,
		"code":    "turn_failed",
		"message": "O agente não conseguiu concluir este turno.",
		"retry": map[string]any{
			"turnId":   turnID,
			"attempts": 1,
			"models":   []any{},
		},
	}
	completedEvent = map[string]any{
		"type":     "turn-completed",
		"botId":    agentID,
		"threadId": threadID,
		"turnId":   turnID,
		"status":   "failed",
	}
	return errorEvent, completedEvent
}

// EnsureWorker claims the worker slot for agentID and, when claimed,
// runs the drain loop in a new goroutine. It returns immediately; the
// loop exits on its own when the line drains or ctx is done. A worker
// that dies without releasing the slot leaves a stale note, and the
// next claim re-queues its running entry (never a `running` ghost).
// A nil Runner spawns nothing.
func (rt *Runtime) EnsureWorker(ctx context.Context, agentID string, hooks Hooks) {
	if hooks.Runner == nil {
		return
	}
	// Retain the hooks so an edit hold that expires with no other
	// queue event can still wake this agent's line (wakeAfterEditHold).
	rt.mu.Lock()
	rt.hooksByAgent[agentID] = hooks
	rt.mu.Unlock()
	epoch, ok := rt.ClaimWorker(ctx, agentID)
	if !ok {
		return
	}
	go rt.drain(ctx, agentID, epoch, hooks)
}

// drain is the per-agent drain loop: peek the head, wait for the turn
// lock, mark it running, run the turn with its deadline, finish the
// entry, and emit the changed snapshot. It owns the worker slot for
// its epoch; any exit that skips the normal release (context done,
// panic) defers a stale note so the next claim reclaims the slot.
func (rt *Runtime) drain(ctx context.Context, agentID string, epoch uint64, hooks Hooks) {
	var runningID string
	abnormal := true
	defer func() {
		if abnormal {
			rt.NoteStaleWorker(agentID, epoch, runningID)
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return
		}
		entry, ok := rt.PeekHead(ctx, agentID)
		if !ok {
			if rt.ReleaseWorker(ctx, agentID) {
				continue
			}
			// Normal exit: the slot is already released, so disarm
			// the guard instead of letting the defer replay the
			// cleanup.
			abnormal = false
			return
		}
		if hooks.TurnLock != nil {
			hooks.TurnLock.Lock()
			hooks.TurnLock.Unlock()
		}
		if !rt.MarkRunning(ctx, agentID, entry.ID) {
			continue
		}
		runningID = entry.ID
		turnID, reportedError, outcome := runTurn(ctx, agentID, entry, hooks)
		if ctx.Err() != nil {
			return
		}
		// The turn emits its own failure frame; only speak up when it
		// did not, or the app gets two retry cards. A timed-out turn
		// was cancelled before it could finish, so it never emitted
		// its own failure frame: report here.
		if outcome == TurnTimedOut || (outcome == TurnFailed && !reportedError) {
			threadID := ""
			if hooks.ResolveThread != nil {
				threadID = hooks.ResolveThread(ctx, agentID)
			}
			if hooks.OnTurnFailure != nil {
				hooks.OnTurnFailure(ctx, agentID, entry, turnID, threadID)
			}
		}
		rt.Finish(ctx, agentID, entry.ID)
		runningID = ""
		if hooks.OnQueueChanged != nil {
			snap := rt.SnapshotWithHold(ctx, agentID)
			hooks.OnQueueChanged(ctx, agentID, snap)
		}
	}
}

// runTurn runs one entry's turn with its deadline. On timeout it
// cancels the turn and waits the grace for it to unwind; a turn that
// finished while cancelling reports what it did, and one that did not
// unwind gets its agent child killed and reports TimedOut.
func runTurn(ctx context.Context, agentID string, entry Entry, hooks Hooks) (turnID string, reportedError bool, outcome TurnOutcome) {
	grace := hooks.CancelGrace
	if grace <= 0 {
		grace = DefaultCancelGrace
	}
	done := make(chan TurnResult, 1)
	go func() {
		done <- hooks.Runner.RunTurn(ctx, agentID, entry)
	}()
	deadline := QueuedTurnTimeout(entry.Body)
	select {
	case r := <-done:
		if r.Err != nil {
			return r.TurnID, r.ReportedError, TurnFailed
		}
		return r.TurnID, r.ReportedError, TurnFinished
	case <-time.After(deadline):
		hooks.Runner.CancelTurn(ctx, agentID)
		select {
		case r := <-done:
			if r.Err != nil {
				return r.TurnID, r.ReportedError, TurnFailed
			}
			return r.TurnID, r.ReportedError, TurnFinished
		case <-time.After(grace):
			hooks.Runner.ShutdownAgent(ctx, agentID)
			return "", false, TurnTimedOut
		case <-ctx.Done():
			hooks.Runner.CancelTurn(ctx, agentID)
			return "", false, TurnTimedOut
		}
	case <-ctx.Done():
		hooks.Runner.CancelTurn(ctx, agentID)
		return "", false, TurnTimedOut
	}
}
