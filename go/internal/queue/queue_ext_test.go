package queue

import (
	"context"
	"sync"
	"testing"
)

// snapshotExtHoldMap reads the projected hold of SnapshotWithExtHold.
func snapshotExtHoldMap(t *testing.T, rt *Runtime, agentID string) (map[string]any, bool) {
	t.Helper()
	snap := rt.SnapshotWithExtHold(context.Background(), agentID)
	if snap.Hold == nil {
		return nil, false
	}
	hold, ok := snap.Hold.(map[string]any)
	if !ok {
		t.Fatalf("snapshot hold type = %T, want map[string]any", snap.Hold)
	}
	return hold, true
}

func TestSignInHoldProjectsWithQueuedGate(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()

	// No queued delivery: withHold attaches nothing (Bun parity).
	rt.SetSignInHold("a1", "opencode")
	if hold, ok := snapshotExtHoldMap(t, rt, "a1"); ok {
		t.Fatalf("sign-in hold projected without a queued delivery: %v", hold)
	}

	rt.Enqueue(ctx, "a1", testEntry("d1"))
	hold, ok := snapshotExtHoldMap(t, rt, "a1")
	if !ok || hold["reason"] != HoldSignIn || hold["provider"] != "opencode" {
		t.Fatalf("sign-in hold = %v, %v, want sign-in/opencode", hold, ok)
	}
	// The pre-existing SnapshotWithHold still drops sign-in
	// (applyHoldLocked hardcodes signIn=false; the coordinator flip
	// is listed in docs/lanes/queue2.md).
	if snap := rt.SnapshotWithHold(ctx, "a1"); snap.Hold != nil {
		t.Fatalf("SnapshotWithHold must still drop sign-in for now, got %v", snap.Hold)
	}

	rt.ClearSignInHold("a1")
	if hold, ok := snapshotExtHoldMap(t, rt, "a1"); ok {
		t.Fatalf("cleared sign-in hold still projects: %v", hold)
	}
}

func TestRestartHoldWinsOverSignIn(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))

	// Restart first: a later sign-in set is a no-op (Bun precedence).
	rt.SetRestart("a1", "opencode")
	rt.SetSignInHold("a1", "claude")
	hold, ok := snapshotExtHoldMap(t, rt, "a1")
	if !ok || hold["reason"] != HoldProviderRestart || hold["provider"] != "opencode" {
		t.Fatalf("hold = %v, %v, want provider-restart/opencode", hold, ok)
	}
	// ClearSignInHold never drops a restart hold.
	rt.ClearSignInHold("a1")
	if hold, ok := snapshotExtHoldMap(t, rt, "a1"); !ok || hold["reason"] != HoldProviderRestart {
		t.Fatalf("restart hold lost after ClearSignInHold: %v, %v", hold, ok)
	}

	// Sign-in first, then restart: the restart overwrites, and the
	// queued gate applies to it too.
	rt2 := NewRuntime(nil)
	rt2.Enqueue(ctx, "a1", testEntry("d1"))
	rt2.SetSignInHold("a1", "claude")
	rt2.SetRestart("a1", "opencode")
	hold, ok = snapshotExtHoldMap(t, rt2, "a1")
	if !ok || hold["reason"] != HoldProviderRestart || hold["provider"] != "opencode" {
		t.Fatalf("hold = %v, %v, want provider-restart/opencode", hold, ok)
	}
}

func TestSignInHoldInvalidProviderNeverProjects(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	rt.SetSignInHold("a1", "OpenCode")
	if hold, ok := snapshotExtHoldMap(t, rt, "a1"); ok {
		t.Fatalf("invalid-provider sign-in hold projected: %v", hold)
	}
	// The stored value is still readable (projection drops it, the
	// read never fails over a stale field).
	stored, ok := rt.CurrentHold("a1")
	if !ok || stored["reason"] != HoldSignIn {
		t.Fatalf("stored hold = %v, %v, want the raw sign-in record", stored, ok)
	}
}

func TestSignInHoldRunningOnlyLineShowsNoHold(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	entry := testEntry("d1")
	rt.Enqueue(ctx, "a1", entry)
	// Claim + mark running: a running-only line has no queued
	// delivery, so withHold attaches nothing.
	if _, ok := rt.ClaimWorker(ctx, "a1"); !ok {
		t.Fatal("claim worker failed")
	}
	if !rt.MarkRunning(ctx, "a1", "d1") {
		t.Fatal("mark running failed")
	}
	rt.SetSignInHold("a1", "opencode")
	if hold, ok := snapshotExtHoldMap(t, rt, "a1"); ok {
		t.Fatalf("sign-in hold projected on a running-only line: %v", hold)
	}
}

func TestHoldSettersConcurrentUse(t *testing.T) {
	rt := NewRuntime(nil)
	ctx := context.Background()
	rt.Enqueue(ctx, "a1", testEntry("d1"))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				switch n % 3 {
				case 0:
					rt.SetSignInHold("a1", "opencode")
				case 1:
					rt.SetRestart("a1", "opencode")
				default:
					rt.ClearSignInHold("a1")
				}
				_ = rt.SnapshotWithExtHold(ctx, "a1")
			}
		}(i)
	}
	wg.Wait()
	// Whatever the last schedule left, the stored hold (if any) is a
	// well-formed two-key record and projects cleanly.
	if stored, ok := rt.CurrentHold("a1"); ok {
		if len(stored) != 2 {
			t.Fatalf("stored hold = %v, want exactly {reason, provider}", stored)
		}
	}
}
