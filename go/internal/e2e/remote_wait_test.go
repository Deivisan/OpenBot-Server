package e2e

import (
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/remote"
)

// flippingPhase is a remotePhase stub whose phase a test flips on a
// schedule, without UDP: it drives the wait helpers exactly like the
// production glue's phase transitions (Online -> Idle -> Online).
type flippingPhase struct {
	mu    sync.Mutex
	phase remote.Phase
}

func (f *flippingPhase) Status() remote.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return remote.Status{Phase: f.phase}
}

func (f *flippingPhase) set(p remote.Phase) {
	f.mu.Lock()
	f.phase = p
	f.mu.Unlock()
}

// TestWaitRemoteNotOnlineWaitsForDrop locks in the reconnect-step
// synchronization: polling for Online while already Online returns at
// once (the stale phase), so the reconnect step must wait for the drop
// to be observed first.
//
// Regression for CI run 48211998447: TestRemoteProductionE2E failed
// with "reconnect took no fresh ticket (tickets 1, was 1)" because
// waitRemoteOnline returned on the stale Online phase ~0ms after the
// drop, before the glue's 5s reconnect cycle even started. The
// production reconnect itself was correct (TestSignalLifecycle covers
// close -> fresh ticket hermetically; TestBridgeGhostDropAfterReconnect
// covers the bridge delivering the close).
func TestWaitRemoteNotOnlineWaitsForDrop(t *testing.T) {
	stub := &flippingPhase{phase: remote.PhaseOnline}

	// The trap, documented: polling for Online while already Online
	// returns at once.
	start := time.Now()
	waitRemoteOnline(t, stub, 5*time.Second)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waitRemoteOnline on an already-online phase took %v, want ~0", elapsed)
	}

	// The drop, observed after a delay: waitRemoteNotOnline must wait
	// for it, then waitRemoteOnline must wait for the reconnect.
	go func() {
		time.Sleep(200 * time.Millisecond)
		stub.set(remote.PhaseIdle)
		time.Sleep(200 * time.Millisecond)
		stub.set(remote.PhaseOnline)
	}()
	start = time.Now()
	waitRemoteNotOnline(t, stub, 5*time.Second)
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("waitRemoteNotOnline returned after %v, before the drop was observed", elapsed)
	}
	waitRemoteOnline(t, stub, 5*time.Second)
}
