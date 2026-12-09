// Live ACP session registry (lane context_session): long-lived ACP
// sessions keyed by (agentID, threadID), with exclusive acquire/release
// per thread, handoff rotation, reset, close and idle eviction.
//
// Why this exists (fork pin 5221b9a222):
//
//   - context-compact-v1 / context-reset-v1 (contracts) and the
//     chat-history-v1 channel context routes hang from a live provider
//     session: Bun agent-service.ts compactAgentContext/
//     compactTaskContext (5647+) refuse with
//     compactContextUnavailable when there is no active provider
//     session, and the opencode flavor compacts by HANDOFF —
//     ContextCompaction.request (context-compaction.ts:624-627) calls
//     #rotate, which calls rotateProviderSession
//     (agent/thread-lifecycle.ts:1632-1649): save work steps, release
//     and retire the active provider session, start a fresh provider
//     thread on the long-lived client. Reset (clearAgentContext) ends
//     the thread context so the next prompt starts fresh.
//   - The Go host today has no live session to hand off: the turns
//     driver builds one ephemeral *acp.Client per turn and Shutdowns
//     it when the turn ends (turns.go beginTurn/runTurn), and the
//     daemon's long-lived d.acp never runs turns. This registry is
//     the missing home for live sessions; the turns driver adopting
//     Acquire/Release per turn is coordinator wiring (see
//     docs/lanes/context_session.md).
//
// What rotation means here, honestly: *acp.Client has no compact
// method and no session/load or session/close. Rotate (the handoff)
// is ResetSession (drop the local session id, release held permission
// requests as cancelled) followed by EnsureSession (initialize +
// session/new on the SAME long-lived process). That is the Bun
// retire+startProviderThread shape minus the parts this host does not
// keep: work-step saving and token-budget bookkeeping belong to the
// compaction engine (context-usage-v1 has no producer here yet), and
// the retired provider session is abandoned client-side exactly like
// Bun's retireProviderSession deactivates it store-side. Rotate is
// synchronous: it returns once the fresh session exists (bounded by
// ctx and the client's own initialize/session-new timeouts).
//
// Concurrency model: one holder per (agent, thread) at a time — the
// ACP client itself is one-turn-at-a-time, so the registry slot is a
// capacity-1 semaphore per entry. Acquire waits on ctx (with the
// registry AcquireTimeout applied when the caller set no deadline);
// creation of a first session is single-flight per key (concurrent
// Acquires wait for the creator instead of spawning rival clients).
// The registry spawns no goroutines of its own.
//
// Announce policy: this file announces nothing. It is the producer
// half behind teamapi.ContextSessionPort -> PromptsExtSessionPort ->
// PromptsExtContextOps. capabilities announce only when the daemon
// wires the ops into WithConvExt/WithChatHistoryCapabilities in the
// same change that makes the turns driver run on registry sessions —
// passing ops earlier would announce context-compact-v1/
// context-reset-v1 while every compact answers "unavailable".
package acp

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"
)

// Context-session sentinels. ErrContextSessionUnavailable maps to the
// Bun compactContextUnavailable refusal at the teamapi seam
// (ErrPromptsExtSessionUnavailable, 409); the others are wrapped with
// context at the call site.
var (
	// ErrContextSessionUnavailable means no live session exists for
	// the (agent, thread) key, or no usable session could be built.
	ErrContextSessionUnavailable = errors.New("acp: no live session for agent/thread")

	// ErrContextSessionInvalidKey means an empty agent or thread id.
	ErrContextSessionInvalidKey = errors.New("acp: session key needs agent and thread ids")

	// ErrContextSessionClosed means the registry was shut down
	// (CloseAll) while the call was in flight or before it started.
	ErrContextSessionClosed = errors.New("acp: session registry closed")
)

// DefaultContextSessionAcquireTimeout bounds Acquire (slot wait plus
// first creation) when the caller passes a deadline-less context and
// the registry options name none.
const DefaultContextSessionAcquireTimeout = 30 * time.Second

// LiveSession is the slice of *acp.Client the registry owns.
// *Client satisfies it; tests substitute a fake.
type LiveSession interface {
	SessionID() string
	EnsureSession(ctx context.Context, cwd string) (string, error)
	ResetSession()
	Shutdown()
}

var _ LiveSession = (*Client)(nil)

// contextSessionIsNil reports whether v is nil or a typed nil pointer
// wrapped in an interface (the factory/registry trap: a (*Client)(nil)
// session would panic on its first lock).
func contextSessionIsNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func, reflect.Interface:
		return rv.IsNil()
	default:
		return false
	}
}

// ContextSessionRegistryOptions builds a ContextSessionRegistry.
//
// Factory builds one bare live session per key on first Acquire. Nil
// means a plain NewFromEnv client with NO host hooks: the daemon must
// pass a factory mirroring its per-turn client customization (Env,
// WithMCPServers, OnPending) or approvals/MCP identity silently
// detach from registry-backed turns (coordinator line, see the lane
// report). Cwd is the session/new cwd for creations and rotations.
// AcquireTimeout bounds Acquire when ctx has no deadline: zero means
// DefaultContextSessionAcquireTimeout, negative means wait on ctx
// only. Now is the clock for idle tracking (tests).
type ContextSessionRegistryOptions struct {
	Factory        func() LiveSession
	Cwd            string
	AcquireTimeout time.Duration
	Now            func() time.Time
}

// contextSessionKey is the registry key: one live session per
// (agent, thread).
type contextSessionKey struct {
	agentID  string
	threadID string
}

// contextSessionEntry is one registered (possibly still creating)
// session. slot is the capacity-1 holder semaphore: a present token
// means a Handle (or a Compact/Reset/Rotate critical section) owns
// the session. gen bumps on every rotation/reset so stale handles
// are recognizable. creating is non-nil exactly while the first
// EnsureSession is in flight; createErr is written before creating
// is closed, so waiters may read it after <-creating without the
// mutex (channel-close happens-before).
type contextSessionEntry struct {
	key       contextSessionKey
	sess      LiveSession
	gen       uint64
	slot      chan struct{}
	creating  chan struct{}
	createErr error
	idleSince time.Time
	retired   bool
}

// ContextSessionRegistry is the concurrent home of live ACP sessions.
// The zero value is usable for reads but builds no sessions (nil
// factory aside, use NewContextSessionRegistry); every method is
// nil-receiver safe so a typed-nil registry answers honestly instead
// of panicking.
type ContextSessionRegistry struct {
	factory        func() LiveSession
	cwd            string
	acquireTimeout time.Duration
	nowFn          func() time.Time

	mu      sync.Mutex
	entries map[contextSessionKey]*contextSessionEntry
	closed  bool
}

// NewContextSessionRegistry builds a registry from opts.
func NewContextSessionRegistry(opts ContextSessionRegistryOptions) *ContextSessionRegistry {
	factory := opts.Factory
	if factory == nil {
		factory = func() LiveSession { return NewFromEnv(DefaultVersion) }
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	timeout := opts.AcquireTimeout
	if timeout == 0 {
		timeout = DefaultContextSessionAcquireTimeout
	}
	return &ContextSessionRegistry{
		factory:        factory,
		cwd:            opts.Cwd,
		acquireTimeout: timeout,
		nowFn:          now,
		entries:        make(map[contextSessionKey]*contextSessionEntry),
	}
}

func (r *ContextSessionRegistry) now() time.Time {
	if r != nil && r.nowFn != nil {
		return r.nowFn()
	}
	return time.Now()
}

// withAcquireTimeout applies the registry bound when ctx carries no
// deadline of its own; the returned cancel must be called.
func (r *ContextSessionRegistry) withAcquireTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.TODO()
	}
	if r == nil || r.acquireTimeout < 0 {
		return ctx, func() {}
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, r.acquireTimeout)
}

func contextSessionKeyOf(agentID, threadID string) (contextSessionKey, error) {
	if agentID == "" || threadID == "" {
		return contextSessionKey{}, ErrContextSessionInvalidKey
	}
	return contextSessionKey{agentID: agentID, threadID: threadID}, nil
}

// createSession builds and establishes one fresh live session. On any
// failure the half-built session is shut down so no child leaks.
func (r *ContextSessionRegistry) createSession(ctx context.Context) (LiveSession, error) {
	if r == nil || r.factory == nil {
		return nil, ErrContextSessionUnavailable
	}
	sess := r.factory()
	if contextSessionIsNil(sess) {
		return nil, ErrContextSessionUnavailable
	}
	id, err := sess.EnsureSession(ctx, r.cwd)
	if err != nil {
		sess.Shutdown()
		return nil, fmt.Errorf("acp: create live session: %w", err)
	}
	if id == "" {
		sess.Shutdown()
		return nil, errors.New("acp: create live session: empty session id")
	}
	return sess, nil
}

// Acquire returns the live session for (agentID, threadID), creating
// it on first use, and takes the thread's exclusive slot: until the
// returned handle is Released, no other Acquire/Compact/Reset/Rotate
// for the same key proceeds. Waiting respects ctx (plus the registry
// AcquireTimeout when ctx has no deadline) and returns the ctx error
// wrapped so errors.Is finds context.Canceled/DeadlineExceeded.
//
// The busy half of the Bun refusals stays with the callers: the
// conv_ext routes refuse busy threads (active turn/queue) before
// calling the port, and this slot is the last line, not the policy.
func (r *ContextSessionRegistry) Acquire(ctx context.Context, agentID, threadID string) (*ContextSessionHandle, error) {
	if r == nil {
		return nil, ErrContextSessionClosed
	}
	key, err := contextSessionKeyOf(agentID, threadID)
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.TODO()
	}
	// waitCtx bounds WAITING (creating peers, the slot); the creator's
	// own EnsureSession runs on the caller's ctx so a slow first spawn
	// is bounded by the client's initialize/session-new timeouts, not
	// by AcquireTimeout.
	waitCtx, cancel := r.withAcquireTimeout(ctx)
	defer cancel()
	createdByMe := false

	for {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil, ErrContextSessionClosed
		}
		if r.entries == nil {
			r.entries = make(map[contextSessionKey]*contextSessionEntry)
		}
		e, ok := r.entries[key]
		if !ok {
			e = &contextSessionEntry{
				key:      key,
				slot:     make(chan struct{}, 1),
				creating: make(chan struct{}),
			}
			r.entries[key] = e
			r.mu.Unlock()

			sess, cerr := r.createSession(ctx)
			r.mu.Lock()
			registered := r.entries[key] == e && !r.closed && !e.retired
			if cerr != nil {
				e.createErr = cerr
				if r.entries[key] == e {
					delete(r.entries, key)
				}
			} else if !registered {
				// Closed/evicted while creating: the entry is
				// detached, so this session must not be adopted.
				e.createErr = ErrContextSessionClosed
			} else {
				e.sess = sess
				e.gen = 1
				e.idleSince = r.now()
			}
			close(e.creating)
			e.creating = nil
			r.mu.Unlock()
			if cerr != nil {
				return nil, cerr
			}
			if !registered {
				sess.Shutdown()
				return nil, ErrContextSessionClosed
			}
			createdByMe = true
			continue
		}
		if e.creating != nil {
			wait := e.creating
			r.mu.Unlock()
			select {
			case <-wait:
				if e.createErr != nil {
					return nil, e.createErr
				}
				continue
			case <-waitCtx.Done():
				return nil, fmt.Errorf("acp: acquire live session %s/%s: %w", agentID, threadID, waitCtx.Err())
			}
		}
		r.mu.Unlock()

		// The creator takes the slot on its own ctx (its creation may
		// legitimately outlast AcquireTimeout); everyone else waits
		// bounded by waitCtx.
		slotCtx := waitCtx
		if createdByMe {
			slotCtx = ctx
			createdByMe = false
		}
		select {
		case e.slot <- struct{}{}:
			r.mu.Lock()
			if r.closed || r.entries[key] != e || e.retired || e.sess == nil {
				r.mu.Unlock()
				select {
				case <-e.slot:
				default:
				}
				continue
			}
			handle := &ContextSessionHandle{
				reg:        r,
				entry:      e,
				sess:       e.sess,
				generation: e.gen,
			}
			r.mu.Unlock()
			if err := slotCtx.Err(); err != nil {
				handle.Release()
				return nil, fmt.Errorf("acp: acquire live session %s/%s: %w", agentID, threadID, err)
			}
			return handle, nil
		case <-slotCtx.Done():
			return nil, fmt.Errorf("acp: acquire live session %s/%s: %w", agentID, threadID, slotCtx.Err())
		}
	}
}

// acquireExisting takes the slot of an ALREADY live session without
// creating one (Compact/Reset semantics: no session, no operation).
// A creation already in flight is awaited, then judged live or not.
func (r *ContextSessionRegistry) acquireExisting(ctx context.Context, agentID, threadID string) (*ContextSessionHandle, error) {
	if r == nil {
		// A nil registry is closed, not merely session-less: Reset
		// must not report a no-op success for a registry that does
		// not exist.
		return nil, ErrContextSessionClosed
	}
	key, err := contextSessionKeyOf(agentID, threadID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := r.withAcquireTimeout(ctx)
	defer cancel()

	for {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil, ErrContextSessionClosed
		}
		e, ok := r.entries[key]
		if !ok {
			r.mu.Unlock()
			return nil, ErrContextSessionUnavailable
		}
		if e.creating != nil {
			wait := e.creating
			r.mu.Unlock()
			select {
			case <-wait:
				if e.createErr != nil {
					return nil, ErrContextSessionUnavailable
				}
				continue
			case <-ctx.Done():
				return nil, fmt.Errorf("acp: access live session %s/%s: %w", agentID, threadID, ctx.Err())
			}
		}
		r.mu.Unlock()

		select {
		case e.slot <- struct{}{}:
			r.mu.Lock()
			if r.closed || r.entries[key] != e || e.retired || e.sess == nil {
				r.mu.Unlock()
				select {
				case <-e.slot:
				default:
				}
				if r.closed {
					return nil, ErrContextSessionClosed
				}
				return nil, ErrContextSessionUnavailable
			}
			handle := &ContextSessionHandle{
				reg:        r,
				entry:      e,
				sess:       e.sess,
				generation: e.gen,
			}
			r.mu.Unlock()
			if err := ctx.Err(); err != nil {
				handle.Release()
				return nil, fmt.Errorf("acp: access live session %s/%s: %w", agentID, threadID, err)
			}
			return handle, nil
		case <-ctx.Done():
			return nil, fmt.Errorf("acp: access live session %s/%s: %w", agentID, threadID, ctx.Err())
		}
	}
}

// ContextSessionHandle is one exclusive hold on a live session.
// Release returns the slot; it is idempotent and nil-safe. The
// underlying session survives Release — that is the point of the
// registry — unless it was retired meanwhile (Close/failed Rotate),
// in which case the handle's Session is already shut down and the
// coordinator must re-Acquire.
type ContextSessionHandle struct {
	reg        *ContextSessionRegistry
	entry      *contextSessionEntry
	sess       LiveSession
	generation uint64
	release    sync.Once
}

// Session returns the held live session (nil on a nil handle).
func (h *ContextSessionHandle) Session() LiveSession {
	if h == nil {
		return nil
	}
	return h.sess
}

// SessionID returns the provider session id of the held session, or
// "" when none is established (e.g. right after Reset).
func (h *ContextSessionHandle) SessionID() string {
	sess := h.Session()
	if sess == nil {
		return ""
	}
	return sess.SessionID()
}

// Generation returns the entry generation at Acquire time; it bumps
// on every Rotate/Reset of the entry.
func (h *ContextSessionHandle) Generation() uint64 {
	if h == nil {
		return 0
	}
	return h.generation
}

// AgentID returns the handle's agent id.
func (h *ContextSessionHandle) AgentID() string {
	if h == nil || h.entry == nil {
		return ""
	}
	return h.entry.key.agentID
}

// ThreadID returns the handle's thread id.
func (h *ContextSessionHandle) ThreadID() string {
	if h == nil || h.entry == nil {
		return ""
	}
	return h.entry.key.threadID
}

// Release returns the thread slot and stamps the entry idle.
// Idempotent; safe on a nil handle.
func (h *ContextSessionHandle) Release() {
	if h == nil || h.reg == nil || h.entry == nil {
		return
	}
	h.release.Do(func() {
		select {
		case <-h.entry.slot:
		default:
		}
		h.reg.mu.Lock()
		h.entry.idleSince = h.reg.now()
		h.reg.mu.Unlock()
	})
}

// Compact is the context-compact operation: the Bun handoff rotate
// of the live session for (agentID, threadID). With no live session
// it answers ErrContextSessionUnavailable (the teamapi seam maps it
// to the 409 compactContextUnavailable refusal) and creates NOTHING —
// compacting a session nobody started is not a success to fabricate.
func (r *ContextSessionRegistry) Compact(ctx context.Context, agentID, threadID string) error {
	return r.Rotate(ctx, agentID, threadID)
}

// Rotate retires the live session's provider context and
// immediately establishes a fresh one on the same long-lived client
// (ResetSession + EnsureSession). If establishing the fresh session
// fails, the entry is retired (client shut down and deregistered) so
// the next Acquire builds a clean client instead of trusting a
// half-rotated one; the failure returns wrapped (errors.Is keeps a
// cancelled ctx recognizable).
func (r *ContextSessionRegistry) Rotate(ctx context.Context, agentID, threadID string) error {
	handle, err := r.acquireExisting(ctx, agentID, threadID)
	if err != nil {
		return err
	}
	defer handle.Release()
	if ctx == nil {
		ctx = context.TODO()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("acp: rotate live session %s/%s: %w", agentID, threadID, err)
	}
	sess := handle.sess
	sess.ResetSession()
	id, err := sess.EnsureSession(ctx, r.cwd)
	if err != nil || id == "" {
		r.retire(handle.entry, sess)
		if err == nil {
			err = errors.New("acp: rotate live session: empty session id")
		}
		return fmt.Errorf("acp: rotate live session %s/%s: %w", agentID, threadID, err)
	}
	r.mu.Lock()
	if handle.entry.sess == sess && !handle.entry.retired {
		handle.entry.gen++
		handle.entry.idleSince = r.now()
	}
	r.mu.Unlock()
	return nil
}

// Reset drops the live session's context lazily: ResetSession only,
// so the next prompt (or EnsureSession) starts a fresh provider
// session. An absent session is already reset and answers nil (Bun
// endThreadContext parity). Invalid keys and registry closure are
// errors, not no-ops.
func (r *ContextSessionRegistry) Reset(ctx context.Context, agentID, threadID string) error {
	handle, err := r.acquireExisting(ctx, agentID, threadID)
	if errors.Is(err, ErrContextSessionUnavailable) {
		return nil
	}
	if err != nil {
		return err
	}
	defer handle.Release()
	handle.sess.ResetSession()
	r.mu.Lock()
	if handle.entry.sess == handle.sess && !handle.entry.retired {
		handle.entry.gen++
		handle.entry.idleSince = r.now()
	}
	r.mu.Unlock()
	return nil
}

// retire deregisters e (when it is still the registered entry for
// its key and still wrapping sess) and shuts the session down.
func (r *ContextSessionRegistry) retire(e *contextSessionEntry, sess LiveSession) {
	if r == nil || e == nil {
		return
	}
	r.mu.Lock()
	if r.entries[e.key] == e && e.sess == sess {
		delete(r.entries, e.key)
		e.retired = true
	}
	r.mu.Unlock()
	if sess != nil {
		sess.Shutdown()
	}
}

// Close deregisters (agentID, threadID) and shuts its session down,
// reporting whether an entry was removed. Closing a held session
// kills it under its holder: Close is for teardown and idle paths —
// a holder that must finish cleanly uses Release. Safe on a nil
// registry and on absent/invalid keys (false).
func (r *ContextSessionRegistry) Close(agentID, threadID string) bool {
	if r == nil {
		return false
	}
	key, err := contextSessionKeyOf(agentID, threadID)
	if err != nil {
		return false
	}
	r.mu.Lock()
	e, ok := r.entries[key]
	if !ok {
		r.mu.Unlock()
		return false
	}
	delete(r.entries, key)
	e.retired = true
	sess := e.sess
	r.mu.Unlock()
	if sess != nil {
		sess.Shutdown()
	}
	return true
}

// CloseAll retires every entry, shuts every built session down and
// closes the registry: later Acquire/Rotate/Reset answer
// ErrContextSessionClosed (Reset excepted only when it would have
// been a no-op — it is not: a closed registry is an error). Returns
// the number of entries removed. Idempotent.
func (r *ContextSessionRegistry) CloseAll() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	r.closed = true
	removed := len(r.entries)
	sessions := make([]LiveSession, 0, removed)
	for key, e := range r.entries {
		e.retired = true
		if e.sess != nil {
			sessions = append(sessions, e.sess)
		}
		delete(r.entries, key)
	}
	r.mu.Unlock()
	for _, sess := range sessions {
		sess.Shutdown()
	}
	return removed
}

// EvictIdle removes entries that are neither held nor creating and
// have been idle at least maxIdle, shutting their sessions down, and
// returns how many were evicted. Creations in flight and held
// sessions are never touched.
func (r *ContextSessionRegistry) EvictIdle(maxIdle time.Duration) int {
	if r == nil {
		return 0
	}
	now := r.now()
	r.mu.Lock()
	var evicted []LiveSession
	for key, e := range r.entries {
		if e.creating != nil || e.sess == nil || e.retired {
			continue
		}
		if len(e.slot) > 0 {
			continue // held
		}
		if now.Sub(e.idleSince) < maxIdle {
			continue
		}
		delete(r.entries, key)
		e.retired = true
		evicted = append(evicted, e.sess)
	}
	r.mu.Unlock()
	for _, sess := range evicted {
		sess.Shutdown()
	}
	return len(evicted)
}

// Lookup reports the live session id and generation for a key
// without creating or holding anything (coordinator diagnostics and
// tests). live is false when no entry exists or its session is not
// built yet; sessionID may still be "" for a live-but-just-reset
// entry.
func (r *ContextSessionRegistry) Lookup(agentID, threadID string) (sessionID string, generation uint64, live bool) {
	if r == nil {
		return "", 0, false
	}
	key, err := contextSessionKeyOf(agentID, threadID)
	if err != nil {
		return "", 0, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[key]
	if !ok || e.sess == nil || e.retired {
		return "", 0, false
	}
	return e.sess.SessionID(), e.gen, true
}

// Len returns the number of registered entries, including one whose
// first session is still being created.
func (r *ContextSessionRegistry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}
