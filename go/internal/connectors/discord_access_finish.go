package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// discord-access-v1 enforcement finish (lane discord_access_finish):
// the admin routes and the AuthorAllowed seam landed in
// discord_access.go, but nothing consulted them on the ingress path,
// and the capability stayed unannounced. This file closes both holes
// without editing the transport:
//
//   - DiscordAccessGate is the ingress gate. Evaluate/Allows answer
//     Bun MessagingService.#authorAllowed (messaging-service.ts:1718,
//     fork pin 5221b9a): an empty allow-list allows everyone in the
//     guild, otherwise any shared role id allows. #receive drops a
//     denied message silently (messaging-service.ts:1462); the Go
//     gate mirrors that (Allows logs guild+reason only — never role
//     ids, author ids or message text).
//   - WrapDeliveryHandler decorates any ingress.DiscordDelivery
//     handler: messages are gated before the next handler runs,
//     interactions and removals pass through untouched (Bun gates
//     #receive only; approval/stop taps keep their own
//     only-the-requester checks in discord_transport.go). An
//     unparsable message also passes through: the downstream handler
//     drops it exactly as today, so no turn can start from it.
//   - AttachDiscordIngressWithAccess mirrors AttachDiscordIngress
//     (discord_ingress.go) with the gate wrapped around
//     DiscordIngressHandler, so the coordinator swaps one line.
//   - WithDiscordAccessCapability attaches the three admin routes
//     and reports the capability ready ONLY when a real service and
//     an enabled gate are both wired. It announces nothing by
//     itself: flipping Announced needs a method on *teamapi.Router
//     (Go forbids methods on non-local types), which is coordinator
//     wiring in internal/teamapi — see docs/lanes/discord_access_finish.md
//     for the exact lines.
//
// Fail-closed, deliberately unlike AuthorAllowed: the older seam
// answers true for a nil service/store (kept for compatibility), but
// a gate that cannot read the allow-list must not silently re-open
// a guild the operator restricted. Evaluate therefore denies on a
// nil/disabled gate, a cancelled context, a blank or unknown guild,
// and any checker error; the ONLY allow paths are "known guild with
// an empty allow-list" (Bun parity) and "shared role id". The
// checker is the existing DiscordAccessService.Access, which reads
// the in-memory store only: the gate never calls the Discord relay
// (ListRoles stays on the admin route), so it is safe to run on the
// socket read loop's goroutine spawn path and in hermetic tests.

// ErrDiscordAccessDenied is returned by Evaluate when the guild has
// a non-empty allow-list and the author shares no role with it
// (Bun #authorAllowed answering false).
var ErrDiscordAccessDenied = errors.New("discord access: author is not in the guild allow-list")

// ErrDiscordAccessNotWired is returned by Evaluate when the gate has
// no checker behind it (nil gate, nil checker, or a typed-nil
// *DiscordAccessService). WithDiscordAccessCapability refuses to
// attach routes in exactly this state.
var ErrDiscordAccessNotWired = errors.New("discord access: gate is not wired to a service")

// DiscordAccessAuthor is the inbound author snapshot the gate
// decides on (Bun InboundMessage authorId/authorRoleIds). ID rides
// along for the caller's logging and future seams, but the decision
// uses RoleIDs only — the contract has no per-user allow-list, and
// an author whose user id happens to equal an allowed role id is
// still denied without the role (see the finish tests).
type DiscordAccessAuthor struct {
	ID      string
	RoleIDs []string
}

// DiscordAccessChecker is the gate's read seam: the guild's stored
// allow-list, or an error when the guild is unknown / the store is
// unavailable. *DiscordAccessService satisfies it via Access, which
// enforces the connected-guild check (#requireConnection) before
// touching the store.
type DiscordAccessChecker interface {
	Access(workspaceID string) ([]DiscordAccessRole, error)
}

// DiscordAccessGate decides inbound Discord messages against one
// guild's allow-list. Build it with NewDiscordAccessGate over the
// daemon's DiscordAccessService; the zero value and a nil checker
// deny everything (fail-closed) and report Enabled() == false.
type DiscordAccessGate struct {
	checker DiscordAccessChecker
	logf    func(format string, args ...any)
}

// NewDiscordAccessGate builds a gate over checker (nil = disabled,
// deny-all). A typed-nil *DiscordAccessService is normalized to a
// nil checker so Enabled() never lies about a service that is not
// there. logf may be nil (denials then stay silent, like Bun).
func NewDiscordAccessGate(checker DiscordAccessChecker, logf func(format string, args ...any)) *DiscordAccessGate {
	if svc, ok := checker.(*DiscordAccessService); ok && svc == nil {
		checker = nil
	}
	return &DiscordAccessGate{checker: checker, logf: logf}
}

// Enabled reports whether the gate has a real checker behind it.
// Safe on a nil receiver: a nil gate is a disabled gate.
func (g *DiscordAccessGate) Enabled() bool {
	return g != nil && g.checker != nil
}

// Evaluate is the gate decision with its reason: (true, nil) allows,
// (false, ErrDiscordAccessDenied) is a clean Bun-style refusal, and
// (false, other error) is a fail-closed refusal the caller may log
// (context cancelled, checker error, gate not wired). It performs
// no network I/O: one context check and one in-memory store read.
func (g *DiscordAccessGate) Evaluate(ctx context.Context, guildID string, author DiscordAccessAuthor) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !g.Enabled() {
		return false, ErrDiscordAccessNotWired
	}
	if strings.TrimSpace(guildID) == "" {
		return false, ErrDiscordAccessDenied
	}
	allowed, err := g.checker.Access(guildID)
	if err != nil {
		return false, fmt.Errorf("discord access gate guild=%s: %w", guildID, err)
	}
	if len(allowed) == 0 {
		// Bun #authorAllowed: no restriction configured for this
		// guild — every member may use OpenBot there.
		return true, nil
	}
	have := make(map[string]bool, len(author.RoleIDs))
	for _, id := range author.RoleIDs {
		if id != "" {
			have[id] = true
		}
	}
	for _, role := range allowed {
		if have[role.ID] {
			return true, nil
		}
	}
	return false, ErrDiscordAccessDenied
}

// Allows is Evaluate for call sites that only need the verdict
// (the ingress wrapper). Denials and errors are logged with the
// guild and reason only — never author/role ids or message text —
// and every non-allow outcome is false (fail-closed).
func (g *DiscordAccessGate) Allows(ctx context.Context, guildID string, author DiscordAccessAuthor) bool {
	ok, err := g.Evaluate(ctx, guildID, author)
	if ok {
		return true
	}
	if g != nil && g.logf != nil {
		g.logf("connectors: discord access denied guild=%s: %v", guildID, err)
	}
	return false
}

// DiscordAccessAllows is the service-level gate: the same decision
// Evaluate makes, built on this service (nil service denies with
// ErrDiscordAccessNotWired via the typed-nil normalization in
// NewDiscordAccessGate). The coordinator's ingress line can call
// this directly when it wires the check inside the transport
// instead of using WrapDeliveryHandler.
func (s *DiscordAccessService) DiscordAccessAllows(ctx context.Context, guildID string, author DiscordAccessAuthor) (bool, error) {
	return NewDiscordAccessGate(s, nil).Evaluate(ctx, guildID, author)
}

// WrapDeliveryHandler decorates next with the access gate: message
// deliveries from a denied author are dropped before next runs
// (Bun #receive's silent return); every other kind — and messages
// the parser cannot read, which next drops as today — passes
// through unchanged. A nil next drops everything instead of
// panicking in the socket read loop. The wrapped handler keeps the
// caller's goroutine discipline: DiscordIngressHandler already
// runs the turn off the read loop, and the gate's store read is
// in-memory, so no extra goroutine is spawned here.
func (g *DiscordAccessGate) WrapDeliveryHandler(next func(ingress.DiscordDelivery)) func(ingress.DiscordDelivery) {
	if next == nil {
		return func(ingress.DiscordDelivery) {}
	}
	return func(d ingress.DiscordDelivery) {
		if d.Kind != "message" {
			next(d)
			return
		}
		var body map[string]any
		if err := json.Unmarshal(d.Delivery, &body); err != nil {
			next(d)
			return
		}
		msg := parseDiscordInboundMessage(body)
		if msg == nil {
			next(d)
			return
		}
		// No context rides the socket callback (see
		// DiscordIngressHandler): Background is the chain top,
		// and the in-memory check returns immediately anyway.
		if !g.Allows(context.Background(), d.GuildID, DiscordAccessAuthor{ID: msg.authorID, RoleIDs: msg.authorRoleIDs}) {
			return
		}
		next(d)
	}
}

// DiscordIngressHandlerWithAccess is DiscordIngressHandler with the
// access gate wrapped around it: denied messages never reach
// HandleDiscordDelivery, so no turn, reaction or working post can
// start for them. A disabled gate changes nothing (plain handler).
func (r *Registry) DiscordIngressHandlerWithAccess(gate *DiscordAccessGate) func(ingress.DiscordDelivery) {
	handler := r.DiscordIngressHandler()
	if gate.Enabled() {
		handler = gate.WrapDeliveryHandler(handler)
	}
	return handler
}

// AttachDiscordIngressWithAccess binds a relay ingress socket to
// this registry exactly like AttachDiscordIngress, except message
// deliveries first pass the access gate. A nil socket is a no-op;
// a nil/disabled gate falls back to the plain attach (legacy
// allow-all behavior), which the coordinator must pair with NOT
// announcing discord-access-v1 — WithDiscordAccessCapability
// enforces that pairing from the routes side.
func (r *Registry) AttachDiscordIngressWithAccess(ing *ingress.Ingress, gate *DiscordAccessGate) {
	if r == nil || ing == nil {
		return
	}
	r.DiscordReady = ing.DiscordAvailable
	r.DiscordCall = ing.DiscordCall
	r.DiscordCallWithFile = ing.DiscordCallWithFile
	ing.OnDiscordDelivery = r.DiscordIngressHandlerWithAccess(gate)
}

// WithDiscordAccessCapability attaches the three discord-access-v1
// admin routes to router and returns the capability name ready to
// announce — but ONLY when svc is a real service and gate is
// enabled (wired to that same service's checker). Any unwired
// combination attaches nothing and returns nil, so the daemon can
// never advertise the capability on top of routes whose allow-list
// nothing enforces. Flipping Announced in the manifest is the
// coordinator's Router method in internal/teamapi (see the lane
// report); this helper is the connectors-side half, like
// WithOnePassword/WithBitwarden beside their capability methods.
// Call it once at startup: AddRoutes appends, so a second call
// would double-register the routes.
func WithDiscordAccessCapability(router *teamapi.Router, svc *DiscordAccessService, gate *DiscordAccessGate) []string {
	if router == nil || svc == nil || !gate.Enabled() {
		return nil
	}
	router.AddRoutes(WithDiscordAccess(svc))
	return []string{CapabilityDiscordAccess}
}
