package teamapi

import (
	"context"
	"reflect"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Direct-messages wiring (lane direct_wire): the coordinator-facing
// builder between the daemon's concrete producers (the shared SQLite
// database, the team roster when one exists, the late-built remote
// glue) and the channel_tail attach (WithChannelTailCapabilities in
// channel_tail_caps.go, whose direct half this lane completes).
//
// What this file owns:
//
//   - The roster seam behind the Bun #requireDirectRecipient gate
//     (team-api-server.ts:3149): DirectWireMemberRoster with two
//     adapters — DirectWireRosterAdapter over an explicit member
//     set (present && !disabled), and DirectWireRosterFunc over a
//     probe func. ChannelTailDeps.MemberAvailable has exactly the
//     probe signature, and the routes map its false answers to the
//     Bun sender-403 / recipient-404 pair.
//   - ChannelTailDirectWiring: builds the store (explicit Store
//     wins, else NewChannelTailDirectStore over DB), resolves the
//     member probe (explicit MemberAvailable func wins, else the
//     roster, else nil) and the event hook (resolver emitter wins,
//     else the captured emitter, else nil), and Attach-es it all
//     idempotently.
//
// Announcement rule (repo invariant: route + real producer +
// hermetic test, or no announcement): Attach announces
// direct-messages only when a real store is present AND its schema
// ensures cleanly AND all five direct routes serve afterwards. A
// zero wiring (no store) ensures the manifest entry and announces
// nothing — the routes stay whatever an earlier attach left
// (honest-400 from WithChatHistoryCapabilities, or absent).
//
// Ordering (load-bearing): call Attach AFTER
// WithChannelTailCapabilities AND after WithChatHistoryCapabilities.
// Both earlier attaches upsert the same five patterns;
// WithChatHistoryCapabilities registers honest-400 handlers while
// its DirectMessages seam is nil (chat_history_caps.go), so an
// Attach before it would be overwritten. Attach itself only
// upserts the five direct routes and the direct-messages def: it
// never touches the picture/media/file-request entries a
// WithChannelTailCapabilities call may have announced, so a second
// call (or a call after the full channel_tail attach) cannot
// clobber them. See docs/lanes/direct_wire.md for the coordinator
// lines.

// DirectWireMember is the roster entry the direct gate reads: the
// Bun TeamMemberSummary subset #requireDirectRecipient uses (id,
// disabled). Production sources do not exist in this host yet (see
// the header); the coordinator passes real entries only.
type DirectWireMember struct {
	ID       string
	Disabled bool
}

// DirectWireMemberRoster is the team-roster probe behind
// ChannelTailDeps.MemberAvailable: true means the member exists and
// is not disabled (Bun getMember + !disabled).
type DirectWireMemberRoster interface {
	MemberAvailable(ctx context.Context, memberID string) (bool, error)
}

// DirectWireRosterAdapter is a DirectWireMemberRoster over an
// explicit member set: available iff the id is present and not
// disabled. A nil/empty adapter answers false for every id (the Bun
// getMember-undefined answer), so only wire a roster that actually
// contains the host's members — never an empty placeholder. Later
// entries overwrite earlier ones for the same id; empty ids are
// skipped.
type DirectWireRosterAdapter struct {
	available map[string]bool
}

// NewDirectWireRosterAdapter builds the set adapter from real
// roster entries.
func NewDirectWireRosterAdapter(members []DirectWireMember) *DirectWireRosterAdapter {
	adapter := &DirectWireRosterAdapter{available: make(map[string]bool, len(members))}
	for _, member := range members {
		if member.ID == "" {
			continue
		}
		adapter.available[member.ID] = !member.Disabled
	}
	return adapter
}

// MemberAvailable implements DirectWireMemberRoster. A nil receiver
// answers false (no member is available through a nil roster).
func (a *DirectWireRosterAdapter) MemberAvailable(_ context.Context, memberID string) (bool, error) {
	if a == nil {
		return false, nil
	}
	return a.available[memberID], nil
}

// DirectWireRosterFunc adapts a probe func to
// DirectWireMemberRoster (the ChannelTailDeps.MemberAvailable
// signature). A nil func answers false for every id.
type DirectWireRosterFunc func(ctx context.Context, memberID string) (bool, error)

// MemberAvailable implements DirectWireMemberRoster.
func (f DirectWireRosterFunc) MemberAvailable(ctx context.Context, memberID string) (bool, error) {
	if f == nil {
		return false, nil
	}
	return f(ctx, memberID)
}

var (
	_ DirectWireMemberRoster = (*DirectWireRosterAdapter)(nil)
	_ DirectWireMemberRoster = DirectWireRosterFunc(nil)
)

// DirectWireDeps is everything NewChannelTailDirectWiring maps the
// daemon's producers onto. Every field is optional; the zero value
// builds a wiring that announces nothing.
type DirectWireDeps struct {
	// DB builds the store when Store is nil (the daemon's shared
	// *store.DB). Either may be nil — then there is no direct
	// producer and Attach announces nothing.
	DB *store.DB
	// Store is the explicit direct store; wins over DB.
	Store *ChannelTailDirectStore

	// Roster is the team-roster probe behind the recipient gate.
	// Nil keeps the documented divergence (only the self-check and
	// the bridge-authenticated member run — see
	// channel_tail_direct_routes.go).
	Roster DirectWireMemberRoster
	// MemberAvailable is the direct probe seam; wins over Roster
	// when both are set.
	MemberAvailable func(ctx context.Context, memberID string) (bool, error)

	// Emitter is the remote fan-out captured now (*remote.Glue
	// satisfies DirectWirePeerEmitter). Prefer ResolveEmitter in
	// daemon.New, where the glue is built after the attaches.
	Emitter DirectWirePeerEmitter
	// ResolveEmitter resolves the emitter per event (late glue);
	// wins over Emitter when set. A nil resolver result logs only.
	ResolveEmitter func() DirectWirePeerEmitter

	// Logf receives dropped-event and attach-failure lines (the
	// daemon's logger; nil is accepted).
	Logf func(format string, args ...any)
}

// ChannelTailDirectWiring is the built direct-messages attach
// input: Attach registers the routes, or ChannelTailDeps() feeds
// WithChannelTailCapabilities directly.
type ChannelTailDirectWiring struct {
	Deps DirectWireDeps
}

// NewChannelTailDirectWiring captures the daemon-shaped deps. The
// zero value is safe: Attach ensures the manifest entry, registers
// nothing, and announces nothing.
func NewChannelTailDirectWiring(deps DirectWireDeps) ChannelTailDirectWiring {
	return ChannelTailDirectWiring{Deps: deps}
}

// directStore resolves the explicit store or builds one over DB.
func (w ChannelTailDirectWiring) directStore() *ChannelTailDirectStore {
	if w.Deps.Store != nil {
		return w.Deps.Store
	}
	if w.Deps.DB != nil {
		return NewChannelTailDirectStore(w.Deps.DB)
	}
	return nil
}

// directWireRosterIsNil reports whether roster is nil, including a
// typed nil wrapped in the interface.
func directWireRosterIsNil(roster DirectWireMemberRoster) bool {
	if roster == nil {
		return true
	}
	v := reflect.ValueOf(roster)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// memberAvailable resolves the probe: explicit func, else roster,
// else nil (no roster check — the documented divergence).
func (w ChannelTailDirectWiring) memberAvailable() func(ctx context.Context, memberID string) (bool, error) {
	if w.Deps.MemberAvailable != nil {
		return w.Deps.MemberAvailable
	}
	if directWireRosterIsNil(w.Deps.Roster) {
		return nil
	}
	roster := w.Deps.Roster
	return roster.MemberAvailable
}

// onDirectMessage resolves the event hook: resolver emitter, else
// captured emitter, else nil (routes still serve; the event simply
// has no broadcast until a bridge source is wired).
func (w ChannelTailDirectWiring) onDirectMessage() func(map[string]any) {
	if w.Deps.ResolveEmitter != nil {
		return DirectWireOnDirectMessageFromResolver(w.Deps.ResolveEmitter, w.Deps.Logf)
	}
	if directWireEmitterIsNil(w.Deps.Emitter) {
		return nil
	}
	return DirectWireOnDirectMessage(w.Deps.Emitter, w.Deps.Logf)
}

// ChannelTailDeps builds the ChannelTailDeps values this wiring
// owns, for a coordinator that prefers passing them into the main
// WithChannelTailCapabilities call. Prefer Attach: it additionally
// schema-checks the store before announcing. Direct is nil exactly
// when no store is configured, so the main attach keeps
// direct-messages unannounced in that case.
func (w ChannelTailDirectWiring) ChannelTailDeps() ChannelTailDeps {
	return ChannelTailDeps{
		Direct:          w.directStore(),
		MemberAvailable: w.memberAvailable(),
		OnDirectMessage: w.onDirectMessage(),
	}
}

// Attach upserts the five direct routes with this wiring's store,
// roster probe and event hook, ensures the direct-messages manifest
// entry, and announces it only when the store is real (schema
// ensures cleanly) and all five routes serve. It returns the
// capability names it announced — nil or [direct-messages] — for
// the daemon log.
//
// Idempotent: routes are replaced by method+pattern (never
// appended twice), the def refs merge without duplicates, and a
// second call re-evaluates to the same announced state. It touches
// no other capability's def or routes. A nil router attaches
// nothing; a store-less wiring registers nothing and announces
// nothing (but ensures the manifest entry, so the deferral stays
// explicit).
func (w ChannelTailDirectWiring) Attach(r *Router) []string {
	if r == nil {
		return nil
	}
	directStore := w.directStore()
	if directStore != nil {
		if err := directStore.EnsureSchema(context.Background()); err != nil {
			directWireLogDirectMessage(w.Deps.Logf, "daemon: direct messages unavailable: %v", err)
			r.mu.Lock()
			r.ensureCapabilityDefLocked(DirectMessagesCapability, channelTailDirectRefs)
			r.mu.Unlock()
			return nil
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.ensureCapabilityDefLocked(DirectMessagesCapability, channelTailDirectRefs)
	if directStore == nil {
		return nil
	}

	svc := &channelTailDirectService{
		store:           directStore,
		memberAvailable: w.memberAvailable(),
		onDirectMessage: w.onDirectMessage(),
	}
	for _, route := range svc.routes() {
		replaced := false
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				r.routes[i].Handler = route.Handler
				r.routes[i].Capability = route.Capability
				replaced = true
			}
		}
		if !replaced {
			r.routes = append(r.routes, route)
		}
	}

	for _, ref := range channelTailDirectRefs {
		route, _, ok := r.lookupLocked(ref.Method, ref.Path)
		if !ok || route.Handler == nil {
			return nil
		}
	}
	r.setAnnouncedLocked(DirectMessagesCapability)
	return []string{DirectMessagesCapability}
}
