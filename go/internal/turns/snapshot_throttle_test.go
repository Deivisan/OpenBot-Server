package turns

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Hermetic tests for SnapshotThrottler (lane snapshot_throttle):
// a fake clock is injected everywhere, so no test sleeps or reads
// wall time (except the nil-clock case, whose assertions hold for
// any real clock reading). Scenarios: change emits, repeat
// suppresses, the minimum interval holds, Flush forces a pending
// change, Reset clears state.

// snapshotThrottleFakeClock is a mutex-guarded manual clock: time
// only moves when a step advances it, so boundary cases (just
// inside / exactly at the interval) are deterministic.
type snapshotThrottleFakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newSnapshotThrottleFakeClock() *snapshotThrottleFakeClock {
	return &snapshotThrottleFakeClock{
		now: time.Date(2026, time.December, 9, 12, 0, 0, 0, time.UTC),
	}
}

func (c *snapshotThrottleFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *snapshotThrottleFakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// snapshotThrottleStep is one scripted action. advance moves the
// fake clock first; then exactly one action runs: Flush when
// flush is set, Reset when reset is set (want ignored), otherwise
// ShouldEmit(current,total) checked against want.
type snapshotThrottleStep struct {
	advance time.Duration
	current int
	total   int
	flush   bool
	reset   bool
	want    bool
}

func TestSnapshotThrottlerShouldEmit(t *testing.T) {
	tests := []struct {
		name        string
		minInterval time.Duration
		steps       []snapshotThrottleStep
	}{
		{
			name:        "first change always emits",
			minInterval: time.Hour,
			steps: []snapshotThrottleStep{
				{current: 1, total: 4, want: true},
			},
		},
		{
			name:        "repeated pair suppressed even after the interval",
			minInterval: time.Second,
			steps: []snapshotThrottleStep{
				{current: 2, total: 4, want: true},
				{advance: 2 * time.Second, current: 2, total: 4, want: false},
				{advance: time.Hour, current: 2, total: 4, want: false},
			},
		},
		{
			name:        "change held inside interval emits at the boundary",
			minInterval: time.Second,
			steps: []snapshotThrottleStep{
				{current: 1, total: 4, want: true},
				{current: 2, total: 4, want: false},
				{advance: 999 * time.Millisecond, current: 2, total: 4, want: false},
				{advance: time.Millisecond, current: 2, total: 4, want: true},
				{current: 2, total: 4, want: false},
			},
		},
		{
			name:        "zero interval emits every change and suppresses repeats",
			minInterval: 0,
			steps: []snapshotThrottleStep{
				{current: 1, total: 4, want: true},
				{current: 2, total: 4, want: true}, // current-only change
				{current: 2, total: 5, want: true}, // total-only change
				{current: 2, total: 5, want: false},
				{current: 0, total: 0, want: true}, // cleared plan (undefined step)
				{current: 0, total: 0, want: false},
			},
		},
		{
			name:        "negative interval behaves like zero",
			minInterval: -time.Second,
			steps: []snapshotThrottleStep{
				{current: 1, total: 4, want: true},
				{current: 5, total: 4, want: true},
				{current: 5, total: 4, want: false},
			},
		},
		{
			name:        "pending pair replaced by a newer change",
			minInterval: time.Second,
			steps: []snapshotThrottleStep{
				{current: 1, total: 4, want: true},
				{current: 2, total: 4, want: false},
				{current: 3, total: 4, want: false},
				{advance: time.Second, current: 3, total: 4, want: true},
				{current: 2, total: 4, want: false},
			},
		},
		{
			name:        "flush forces a pending change inside the interval",
			minInterval: time.Hour,
			steps: []snapshotThrottleStep{
				{current: 1, total: 4, want: true},
				{current: 2, total: 4, want: false},
				{flush: true, want: true},
				{current: 2, total: 4, want: false}, // flush marked it emitted
				{flush: true, want: false},          // nothing pending anymore
			},
		},
		{
			name:        "empty flush is false and does not move the interval",
			minInterval: time.Second,
			steps: []snapshotThrottleStep{
				{flush: true, want: false}, // nothing seen yet
				{current: 1, total: 4, want: true},
				{flush: true, want: false}, // seen == emitted
				{advance: 600 * time.Millisecond, flush: true, want: false},
				{current: 2, total: 4, want: false},
				// 1s since the emit at t0 (flushes above must not have
				// re-stamped): the pending pair now emits.
				{advance: 400 * time.Millisecond, current: 2, total: 4, want: true},
			},
		},
		{
			name:        "reset clears emitted and pending state",
			minInterval: time.Hour,
			steps: []snapshotThrottleStep{
				{current: 1, total: 4, want: true},
				{current: 2, total: 4, want: false}, // pending
				{reset: true},
				{flush: true, want: false},          // seen cleared too
				{current: 2, total: 4, want: true},  // first change again
				{current: 1, total: 4, want: false}, // throttled from the new emit
				{reset: true},
				{current: 1, total: 4, want: true},
			},
		},
		{
			name:        "backwards clock holds the change pending until flush",
			minInterval: time.Second,
			steps: []snapshotThrottleStep{
				{current: 1, total: 4, want: true},
				{advance: -time.Minute, current: 2, total: 4, want: false},
				{advance: time.Minute, current: 2, total: 4, want: false},
				{flush: true, want: true},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			clock := newSnapshotThrottleFakeClock()
			th := NewSnapshotThrottler(tt.minInterval, clock.Now)
			for i, step := range tt.steps {
				if step.advance != 0 {
					clock.Advance(step.advance)
				}
				switch {
				case step.reset:
					th.Reset()
				case step.flush:
					if got := th.Flush(); got != step.want {
						t.Errorf("step %d: Flush() = %v, want %v", i, got, step.want)
					}
				default:
					if got := th.ShouldEmit(step.current, step.total); got != step.want {
						t.Errorf("step %d: ShouldEmit(%d,%d) = %v, want %v",
							i, step.current, step.total, got, step.want)
					}
				}
			}
		})
	}
}

func TestSnapshotThrottlerNilClockZeroValueAndNilReceiver(t *testing.T) {
	t.Parallel()

	// Zero value: usable, change-only gate (no interval, real clock).
	var zero SnapshotThrottler
	if !zero.ShouldEmit(1, 3) {
		t.Error("zero value: first ShouldEmit(1,3) = false, want true")
	}
	if zero.ShouldEmit(1, 3) {
		t.Error("zero value: repeated ShouldEmit(1,3) = true, want false")
	}
	if !zero.ShouldEmit(2, 3) {
		t.Error("zero value: changed ShouldEmit(2,3) = false, want true")
	}

	// Nil clock: defaults to time.Now; with an hour interval the
	// immediate second change is suppressed on any real clock.
	th := NewSnapshotThrottler(time.Hour, nil)
	if !th.ShouldEmit(1, 3) {
		t.Error("nil clock: first ShouldEmit(1,3) = false, want true")
	}
	if th.ShouldEmit(2, 3) {
		t.Error("nil clock: immediate ShouldEmit(2,3) = true, want false")
	}

	// Nil receiver: fail-open pass-through, Reset must not panic.
	var nilTh *SnapshotThrottler
	if !nilTh.ShouldEmit(1, 3) {
		t.Error("nil receiver: ShouldEmit(1,3) = false, want true (fail-open)")
	}
	if !nilTh.Flush() {
		t.Error("nil receiver: Flush() = false, want true (fail-open)")
	}
	nilTh.Reset()
}

func TestSnapshotThrottlerConcurrentUse(t *testing.T) {
	t.Parallel()

	clock := newSnapshotThrottleFakeClock()
	th := NewSnapshotThrottler(time.Second, clock.Now)
	if !th.ShouldEmit(1, 4) {
		t.Fatal("setup: first ShouldEmit(1,4) = false, want true")
	}

	// The clock never advances, so (2,4) stays pending: every
	// concurrent ShouldEmit must report false.
	var suppressed atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				if !th.ShouldEmit(2, 4) {
					suppressed.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if got := suppressed.Load(); got != 400 {
		t.Fatalf("concurrent ShouldEmit(2,4): %d suppressed, want 400", got)
	}

	// Concurrent Flush on the one pending pair: exactly one wins.
	var flushed atomic.Int64
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if th.Flush() {
				flushed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := flushed.Load(); got != 1 {
		t.Fatalf("concurrent Flush: %d returned true, want exactly 1", got)
	}

	// Reset racing ShouldEmit/Flush must be race- and panic-free
	// (outcomes are scheduling-dependent; the race detector and
	// completion are the assertions here).
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				th.Reset()
				th.ShouldEmit(3, 4)
				th.Flush()
			}
		}()
	}
	wg.Wait()
}
