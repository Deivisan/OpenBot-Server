package turns

import (
	"sync"
	"time"
)

// SnapshotThrottler is the pure, injectable throttle for the
// runtime-snapshot emitted on plan-step changes (lane
// snapshot_throttle; bugs B4/B1 in docs/bugs-current.md). It owns
// no goroutine, timer, network or hook: the caller asks ShouldEmit
// at each candidate emit and Flush at turn-completed, and decides
// what to fire. One instance gates the single global snapshot
// broadcast (the snapshot is rebuilt whole per emit, so the
// (current,total) pair is global state, not per-agent/per-turn).
//
// Bun parity rule (the change gate): the Bun host emits a runtime
// snapshot from #applyPlan only when the derived plan step changes
// (fork pin 5221b9a222, turn-lifecycle.ts:4671-4674):
//
//	previousStep?.current !== step?.current ||
//	previousStep?.total !== step?.total  →  emitRuntimeSnapshot()
//
// There is no time component in the Bun rule, and an unchanged
// pair never emits, even long after the last emit. This host
// already change-gates upstream (ObserveFinalPlanTool reports the
// derived-step change), so ShouldEmit keeps that gate — a repeated
// pair is always suppressed — and adds only the time gate on top:
// a changed pair emits at most once per minInterval. With
// minInterval <= 0 the time gate is off and behavior is exactly
// the Bun change-only rule. Flush exists so a change suppressed
// by the time gate is not lost: at turn-completed the caller
// flushes (and emits its final snapshot unconditionally, as the
// daemon already does), reconciling recipients with the last
// seen pair. Suppression is leading-edge only: with no goroutine
// or timer, a suppressed change surfaces on the next ShouldEmit
// after the interval elapses, on Flush, or never (if the same
// pair is re-presented forever it stays pending until flushed).
//
// State is deliberately the minimum: the last emitted pair, the
// last seen pair (the pending candidate Flush can force) and the
// last emit time. Not safe to copy after construction (contains a
// mutex); NewSnapshotThrottler returns the pointer to use.
//
// Nil-safety is fail-open, mirroring "no throttler attached" =
// today's unthrottled behavior: a nil receiver's ShouldEmit and
// Flush return true and Reset is a no-op, so a caller that forgot
// to construct/attach one still emits on change instead of
// silently dropping snapshots. A nil clock means time.Now, and
// the zero value is usable (change-only gate, first call emits).
type SnapshotThrottler struct {
	mu sync.Mutex

	// minInterval and clock are immutable after construction, so
	// they are read without the mutex; clock is invoked outside
	// the lock (never hold a mutex across a callback).
	minInterval time.Duration
	clock       func() time.Time // nil = time.Now

	hasEmitted     bool
	emittedCurrent int
	emittedTotal   int
	lastEmit       time.Time

	hasSeen     bool
	seenCurrent int
	seenTotal   int
}

// NewSnapshotThrottler builds a throttler that emits a changed
// (current,total) pair at most once per minInterval, stamped by
// clock (nil = time.Now; tests inject a fake). minInterval <= 0
// disables the time gate (pure Bun change-only parity).
func NewSnapshotThrottler(minInterval time.Duration, clock func() time.Time) *SnapshotThrottler {
	return &SnapshotThrottler{
		minInterval: minInterval,
		clock:       clock,
	}
}

// clockNow reads the injected clock (or time.Now for the nil-clock
// and zero-value cases). Caller must not hold t.mu.
func (t *SnapshotThrottler) clockNow() time.Time {
	if t.clock != nil {
		return t.clock()
	}
	return time.Now()
}

// ShouldEmit reports whether a runtime snapshot should be emitted
// for the candidate plan step (current,total): true only when the
// pair differs from the last emitted pair AND at least
// minInterval elapsed since that emit. The first change ever (or
// since Reset) always emits. A suppressed change is remembered as
// seen, so the same pair emits once the interval has elapsed (on
// a later ShouldEmit) or when Flush forces it; re-presenting the
// last emitted pair never emits. A clock that moves backwards
// counts as "interval not elapsed" (the change stays pending).
func (t *SnapshotThrottler) ShouldEmit(current, total int) bool {
	if t == nil {
		return true // fail-open: no throttler, today's behavior
	}
	now := t.clockNow()

	t.mu.Lock()
	defer t.mu.Unlock()

	t.hasSeen = true
	t.seenCurrent = current
	t.seenTotal = total

	if t.hasEmitted && current == t.emittedCurrent && total == t.emittedTotal {
		return false // unchanged pair: the Bun gate, interval-independent
	}
	if t.hasEmitted && t.minInterval > 0 && now.Sub(t.lastEmit) < t.minInterval {
		return false // changed, but inside the interval: stays pending
	}

	t.hasEmitted = true
	t.emittedCurrent = current
	t.emittedTotal = total
	t.lastEmit = now
	return true
}

// Flush forces a pending change: if the last pair presented to
// ShouldEmit differs from the last emitted pair (it was suppressed
// by the interval), that pair becomes the emitted pair (stamped
// at the current clock) and Flush returns true. With nothing
// pending — nothing seen yet, or the seen pair already emitted —
// Flush returns false and leaves lastEmit untouched, so an empty
// flush cannot starve the next turn's first change. The intended
// call site is turn-completed, next to the caller's unconditional
// final snapshot emit. On a nil receiver Flush returns true
// (fail-open, like ShouldEmit).
func (t *SnapshotThrottler) Flush() bool {
	if t == nil {
		return true // fail-open: no throttler, today's behavior
	}
	now := t.clockNow()

	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.hasSeen {
		return false
	}
	if t.hasEmitted && t.seenCurrent == t.emittedCurrent && t.seenTotal == t.emittedTotal {
		return false
	}

	t.hasEmitted = true
	t.emittedCurrent = t.seenCurrent
	t.emittedTotal = t.seenTotal
	t.lastEmit = now
	return true
}

// Reset clears the emitted/seen pairs and the emit stamp: the
// next ShouldEmit is a first change again and always emits (and a
// Flush with nothing seen since reports false). Reset on a nil
// receiver is a no-op.
func (t *SnapshotThrottler) Reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	t.hasEmitted = false
	t.emittedCurrent = 0
	t.emittedTotal = 0
	t.lastEmit = time.Time{}

	t.hasSeen = false
	t.seenCurrent = 0
	t.seenTotal = 0
}
