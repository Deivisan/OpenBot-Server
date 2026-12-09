package acp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// Hermetic tests for the live-session registry
// (context_session_registry.go): a fake LiveSession stands in for
// *acp.Client, so no agent process, network or userData is involved.

// contextSessionFake is the in-memory LiveSession. EnsureSession
// mints a fresh id whenever the fake holds none (ResetSession drops
// it), mirroring the real client's session/new-after-reset shape.
type contextSessionFake struct {
	mu            sync.Mutex
	seq           int
	sessionID     string
	ensureErr     error
	ensureCalls   int
	resetCalls    int
	shutdownCalls int
	entered       chan struct{}
	block         chan struct{}
}

func (f *contextSessionFake) SessionID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessionID
}

func (f *contextSessionFake) EnsureSession(ctx context.Context, _ string) (string, error) {
	if f.entered != nil {
		select {
		case f.entered <- struct{}{}:
		default:
		}
	}
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureCalls++
	if f.ensureErr != nil {
		return "", f.ensureErr
	}
	if f.sessionID == "" {
		f.seq++
		f.sessionID = fmt.Sprintf("sess-%d", f.seq)
	}
	return f.sessionID, nil
}

func (f *contextSessionFake) ResetSession() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resetCalls++
	f.sessionID = ""
}

func (f *contextSessionFake) Shutdown() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shutdownCalls++
	f.sessionID = ""
}

func (f *contextSessionFake) counts() (ensure, reset, shutdown int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ensureCalls, f.resetCalls, f.shutdownCalls
}

func (f *contextSessionFake) setEnsureErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureErr = err
}

// contextSessionFakeFactory records every session it builds.
type contextSessionFakeFactory struct {
	mu        sync.Mutex
	created   []*contextSessionFake
	configure func(*contextSessionFake)
}

func (ff *contextSessionFakeFactory) make() LiveSession {
	f := &contextSessionFake{}
	if ff.configure != nil {
		ff.configure(f)
	}
	ff.mu.Lock()
	ff.created = append(ff.created, f)
	ff.mu.Unlock()
	return f
}

func (ff *contextSessionFakeFactory) all() []*contextSessionFake {
	ff.mu.Lock()
	defer ff.mu.Unlock()
	return append([]*contextSessionFake(nil), ff.created...)
}

func contextSessionTestRegistry(factory *contextSessionFakeFactory) *ContextSessionRegistry {
	return NewContextSessionRegistry(ContextSessionRegistryOptions{
		Factory:        factory.make,
		Cwd:            "/work",
		AcquireTimeout: 5 * time.Second,
	})
}

func TestContextSessionRegistryAcquireReleaseReuse(t *testing.T) {
	ff := &contextSessionFakeFactory{}
	reg := contextSessionTestRegistry(ff)
	ctx := context.Background()

	h1, err := reg.Acquire(ctx, "a1", "th1")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if got := h1.SessionID(); got != "sess-1" {
		t.Fatalf("session id %q, want sess-1", got)
	}
	if h1.AgentID() != "a1" || h1.ThreadID() != "th1" || h1.Generation() != 1 {
		t.Fatalf("handle meta agent=%q thread=%q gen=%d, want a1/th1/1", h1.AgentID(), h1.ThreadID(), h1.Generation())
	}
	h1.Release()
	h1.Release() // idempotent

	h2, err := reg.Acquire(ctx, "a1", "th1")
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	defer h2.Release()
	if h2.Session() != h1.Session() {
		t.Fatal("re-acquire built a new session; want the live one reused")
	}
	if made := ff.all(); len(made) != 1 {
		t.Fatalf("factory made %d sessions, want 1", len(made))
	}
	if ensure, _, _ := ff.all()[0].counts(); ensure != 1 {
		t.Fatalf("EnsureSession calls %d, want 1 (reuse short-circuits)", ensure)
	}
	if reg.Len() != 1 {
		t.Fatalf("Len %d, want 1", reg.Len())
	}
	if id, gen, live := reg.Lookup("a1", "th1"); !live || id != "sess-1" || gen != 1 {
		t.Fatalf("Lookup %q gen=%d live=%v, want sess-1/1/true", id, gen, live)
	}
}

func TestContextSessionRegistryExclusiveSlotTimeout(t *testing.T) {
	ff := &contextSessionFakeFactory{}
	reg := contextSessionTestRegistry(ff)
	ctx := context.Background()

	h1, err := reg.Acquire(ctx, "a1", "th1")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
	defer cancel()
	if _, err := reg.Acquire(waitCtx, "a1", "th1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("contended acquire err %v, want DeadlineExceeded wrapped", err)
	}
	if made := ff.all(); len(made) != 1 {
		t.Fatalf("factory made %d sessions during contention, want 1", len(made))
	}

	// A different thread is a different slot and proceeds.
	h2, err := reg.Acquire(ctx, "a1", "th2")
	if err != nil {
		t.Fatalf("acquire other thread: %v", err)
	}
	h2.Release()

	h1.Release()
	h3, err := reg.Acquire(ctx, "a1", "th1")
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	h3.Release()
}

func TestContextSessionRegistryConcurrentCreationSingleFlight(t *testing.T) {
	entered := make(chan struct{}, 1)
	block := make(chan struct{})
	ff := &contextSessionFakeFactory{configure: func(f *contextSessionFake) {
		f.entered = entered
		f.block = block
	}}
	reg := NewContextSessionRegistry(ContextSessionRegistryOptions{
		Factory:        ff.make,
		Cwd:            "/work",
		AcquireTimeout: -1, // wait on ctx only; the block is released below
	})
	ctx := context.Background()

	type result struct {
		id  string
		err error
	}
	results := make(chan result, 3)
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, err := reg.Acquire(ctx, "a1", "th1")
			if err != nil {
				results <- result{err: err}
				return
			}
			id := h.SessionID()
			h.Release()
			results <- result{id: id}
		}()
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("creator never entered EnsureSession")
	}
	close(block)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent acquires never finished")
	}
	close(results)
	for r := range results {
		if r.err != nil {
			t.Fatalf("concurrent acquire: %v", r.err)
		}
		if r.id != "sess-1" {
			t.Fatalf("concurrent acquire session %q, want sess-1", r.id)
		}
	}
	if made := ff.all(); len(made) != 1 {
		t.Fatalf("factory made %d sessions, want single-flight 1", len(made))
	}
}

func TestContextSessionRegistryCompactRotate(t *testing.T) {
	ff := &contextSessionFakeFactory{}
	reg := contextSessionTestRegistry(ff)
	ctx := context.Background()

	// No live session: unavailable, creates nothing.
	if err := reg.Compact(ctx, "a1", "th1"); !errors.Is(err, ErrContextSessionUnavailable) {
		t.Fatalf("compact absent err %v, want ErrContextSessionUnavailable", err)
	}
	if made := ff.all(); len(made) != 0 {
		t.Fatalf("compact absent created %d sessions, want 0", len(made))
	}

	h, err := reg.Acquire(ctx, "a1", "th1")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	h.Release()
	fake := ff.all()[0]

	if err := reg.Compact(ctx, "a1", "th1"); err != nil {
		t.Fatalf("compact live: %v", err)
	}
	ensure, reset, _ := fake.counts()
	if reset != 1 || ensure != 2 {
		t.Fatalf("after compact reset=%d ensure=%d, want 1/2 (retire + fresh session/new)", reset, ensure)
	}
	if id, gen, live := reg.Lookup("a1", "th1"); !live || id != "sess-2" || gen != 2 {
		t.Fatalf("Lookup after compact %q gen=%d live=%v, want sess-2/2/true", id, gen, live)
	}
	if h.Generation() != 1 {
		t.Fatalf("stale handle gen %d, want 1 (snapshot at acquire)", h.Generation())
	}
}

func TestContextSessionRegistryRotateFailureRetires(t *testing.T) {
	ff := &contextSessionFakeFactory{}
	reg := contextSessionTestRegistry(ff)
	ctx := context.Background()

	h, err := reg.Acquire(ctx, "a1", "th1")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	h.Release()

	boom := errors.New("session/new exploded")
	ff.all()[0].setEnsureErr(boom)
	if err := reg.Compact(ctx, "a1", "th1"); !errors.Is(err, boom) {
		t.Fatalf("compact failing rotate err %v, want wrap of boom", err)
	}
	if _, _, shutdown := ff.all()[0].counts(); shutdown == 0 {
		t.Fatal("failed rotate did not shut the half-rotated session down")
	}
	if _, _, live := reg.Lookup("a1", "th1"); live || reg.Len() != 0 {
		t.Fatalf("after failed rotate live=%v len=%d, want retired/0", live, reg.Len())
	}

	// The next Acquire builds a clean client instead of trusting it.
	h2, err := reg.Acquire(ctx, "a1", "th1")
	if err != nil {
		t.Fatalf("acquire after retire: %v", err)
	}
	h2.Release()
	if made := ff.all(); len(made) != 2 {
		t.Fatalf("factory made %d sessions, want 2", len(made))
	}
}

func TestContextSessionRegistryReset(t *testing.T) {
	ff := &contextSessionFakeFactory{}
	reg := contextSessionTestRegistry(ff)
	ctx := context.Background()

	// Absent session: already clear, creates nothing.
	if err := reg.Reset(ctx, "a1", "th1"); err != nil {
		t.Fatalf("reset absent: %v, want nil", err)
	}
	if made := ff.all(); len(made) != 0 {
		t.Fatalf("reset absent created %d sessions, want 0", len(made))
	}
	if err := reg.Reset(ctx, "", "th1"); !errors.Is(err, ErrContextSessionInvalidKey) {
		t.Fatalf("reset invalid key err %v, want ErrContextSessionInvalidKey", err)
	}

	h, err := reg.Acquire(ctx, "a1", "th1")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	h.Release()
	if err := reg.Reset(ctx, "a1", "th1"); err != nil {
		t.Fatalf("reset live: %v", err)
	}
	fake := ff.all()[0]
	if _, reset, _ := fake.counts(); reset != 1 {
		t.Fatalf("reset calls %d, want 1", reset)
	}
	// Lazy: no eager fresh session yet, but the entry stays live.
	if ensure, _, _ := fake.counts(); ensure != 1 {
		t.Fatalf("ensure calls %d after reset, want 1 (lazy drop)", ensure)
	}
	if id, gen, live := reg.Lookup("a1", "th1"); !live || id != "" || gen != 2 {
		t.Fatalf("Lookup after reset %q gen=%d live=%v, want \"\"/2/true", id, gen, live)
	}
	// Compact after reset establishes the fresh session eagerly.
	if err := reg.Compact(ctx, "a1", "th1"); err != nil {
		t.Fatalf("compact after reset: %v", err)
	}
	if id, _, live := reg.Lookup("a1", "th1"); !live || id == "" {
		t.Fatalf("Lookup after compact-after-reset %q live=%v, want established", id, live)
	}
}

func TestContextSessionRegistryCreateFailure(t *testing.T) {
	boom := errors.New("spawn failed")
	ff := &contextSessionFakeFactory{configure: func(f *contextSessionFake) { f.ensureErr = boom }}
	reg := contextSessionTestRegistry(ff)
	ctx := context.Background()

	if _, err := reg.Acquire(ctx, "a1", "th1"); !errors.Is(err, boom) {
		t.Fatalf("acquire failing create err %v, want wrap of boom", err)
	}
	if reg.Len() != 0 {
		t.Fatalf("Len %d after failed create, want 0 (no half entry)", reg.Len())
	}
	if _, _, shutdown := ff.all()[0].counts(); shutdown != 1 {
		t.Fatalf("half-built session shutdowns %d, want 1", shutdown)
	}

	ff.mu.Lock()
	ff.configure = nil
	ff.mu.Unlock()
	h, err := reg.Acquire(ctx, "a1", "th1")
	if err != nil {
		t.Fatalf("acquire after failure cleared: %v", err)
	}
	h.Release()
}

func TestContextSessionRegistryCloseEvictIdle(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	ff := &contextSessionFakeFactory{}
	reg := NewContextSessionRegistry(ContextSessionRegistryOptions{
		Factory:        ff.make,
		Cwd:            "/work",
		AcquireTimeout: 5 * time.Second,
		Now:            func() time.Time { return now },
	})
	ctx := context.Background()

	for _, key := range [][2]string{{"a1", "th1"}, {"a1", "th2"}} {
		h, err := reg.Acquire(ctx, key[0], key[1])
		if err != nil {
			t.Fatalf("acquire %v: %v", key, err)
		}
		h.Release()
	}
	held, err := reg.Acquire(ctx, "a1", "th3")
	if err != nil {
		t.Fatalf("acquire held: %v", err)
	}
	defer held.Release()

	now = now.Add(2 * time.Hour)
	if evicted := reg.EvictIdle(time.Hour); evicted != 2 {
		t.Fatalf("EvictIdle evicted %d, want 2 (held th3 excluded)", evicted)
	}
	if _, _, live := reg.Lookup("a1", "th3"); !live {
		t.Fatal("held session evicted")
	}
	if reg.Len() != 1 {
		t.Fatalf("Len %d after eviction, want 1", reg.Len())
	}

	if !reg.Close("a1", "th3") {
		t.Fatal("Close held entry = false, want true")
	}
	if reg.Close("a1", "th3") {
		t.Fatal("second Close = true, want false (idempotent)")
	}
	if reg.Len() != 0 {
		t.Fatalf("Len %d after close, want 0", reg.Len())
	}
}

func TestContextSessionRegistryCloseAll(t *testing.T) {
	ff := &contextSessionFakeFactory{}
	reg := contextSessionTestRegistry(ff)
	ctx := context.Background()

	for _, thread := range []string{"th1", "th2"} {
		h, err := reg.Acquire(ctx, "a1", thread)
		if err != nil {
			t.Fatalf("acquire %s: %v", thread, err)
		}
		h.Release()
	}
	if removed := reg.CloseAll(); removed != 2 {
		t.Fatalf("CloseAll removed %d, want 2", removed)
	}
	if removed := reg.CloseAll(); removed != 0 {
		t.Fatalf("second CloseAll removed %d, want 0", removed)
	}
	if _, err := reg.Acquire(ctx, "a1", "th9"); !errors.Is(err, ErrContextSessionClosed) {
		t.Fatalf("acquire after CloseAll err %v, want ErrContextSessionClosed", err)
	}
	if err := reg.Compact(ctx, "a1", "th1"); !errors.Is(err, ErrContextSessionClosed) {
		t.Fatalf("compact after CloseAll err %v, want ErrContextSessionClosed", err)
	}
	if err := reg.Reset(ctx, "a1", "th1"); !errors.Is(err, ErrContextSessionClosed) {
		t.Fatalf("reset after CloseAll err %v, want ErrContextSessionClosed (not a no-op)", err)
	}
}

func TestContextSessionRegistryNilSafety(t *testing.T) {
	ctx := context.Background()
	var reg *ContextSessionRegistry
	if _, err := reg.Acquire(ctx, "a1", "th1"); !errors.Is(err, ErrContextSessionClosed) {
		t.Fatalf("nil registry Acquire err %v, want ErrContextSessionClosed", err)
	}
	if err := reg.Compact(ctx, "a1", "th1"); !errors.Is(err, ErrContextSessionClosed) {
		t.Fatalf("nil registry Compact err %v, want ErrContextSessionClosed", err)
	}
	if err := reg.Reset(ctx, "a1", "th1"); !errors.Is(err, ErrContextSessionClosed) {
		t.Fatalf("nil registry Reset err %v, want ErrContextSessionClosed (no fake no-op)", err)
	}
	if reg.Close("a1", "th1") || reg.CloseAll() != 0 || reg.EvictIdle(time.Hour) != 0 || reg.Len() != 0 {
		t.Fatal("nil registry Close/CloseAll/EvictIdle/Len must be inert")
	}
	if _, _, live := reg.Lookup("a1", "th1"); live {
		t.Fatal("nil registry Lookup must not report live")
	}
	var h *ContextSessionHandle
	h.Release() // must not panic
	if h.Session() != nil || h.SessionID() != "" || h.Generation() != 0 {
		t.Fatal("nil handle accessors must be inert")
	}

	// Typed-nil and nil sessions from the factory are unavailable,
	// never a panic on first lock.
	for name, factory := range map[string]func() LiveSession{
		"typed nil": func() LiveSession { return (*contextSessionFake)(nil) },
		"nil":       func() LiveSession { return nil },
	} {
		r := NewContextSessionRegistry(ContextSessionRegistryOptions{Factory: factory})
		if _, err := r.Acquire(ctx, "a1", "th1"); !errors.Is(err, ErrContextSessionUnavailable) {
			t.Fatalf("%s factory Acquire err %v, want ErrContextSessionUnavailable", name, err)
		}
	}
}

func TestContextSessionRegistryInvalidKeys(t *testing.T) {
	reg := contextSessionTestRegistry(&contextSessionFakeFactory{})
	ctx := context.Background()
	for _, tc := range [][2]string{{"", "th1"}, {"a1", ""}, {"", ""}} {
		if _, err := reg.Acquire(ctx, tc[0], tc[1]); !errors.Is(err, ErrContextSessionInvalidKey) {
			t.Fatalf("Acquire %v err %v, want ErrContextSessionInvalidKey", tc, err)
		}
		if err := reg.Compact(ctx, tc[0], tc[1]); !errors.Is(err, ErrContextSessionInvalidKey) {
			t.Fatalf("Compact %v err %v, want ErrContextSessionInvalidKey", tc, err)
		}
	}
}
