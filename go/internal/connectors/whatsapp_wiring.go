package connectors

import (
	"context"
	"encoding/json"
	"sort"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// WhatsApp wiring — the adapter between the WhatsAppEngine
// (whatsapp_engine.go / whatsapp_ingress.go) and the two existing
// surfaces that still speak the honest-empty WhatsAppService shape
// (whatsapp.go): the whatsapp-connector-v1 route handlers in
// routes.go and the channels pass-through in channels.go.
//
// This file is new-file only by design, so it compiles before the
// coordinator swaps the shared files; the exact swap lines are in
// the lane report. The swap:
//
//   - routes.go: Service.WhatsApp *WhatsAppService becomes
//     *WhatsAppEngineAdapter, and the 13 whatsapp* handlers are
//     pointed at the whatsappWiring* handlers below (plus the 4
//     read-only/every-message routes from whatsappWiringExtraRoutes).
//   - channels.go: the whatsapp field/parameter becomes the
//     WhatsAppMessageSender interface (Send only), which the legacy
//     service, the engine and this adapter all satisfy.
//   - daemon.go: newConnectors builds the adapter (engine nil), and
//     the daemon helper (internal/daemon/whatsapp_wiring.go) calls
//     SetEngine once the turn seams exist, then Load; Close calls
//     the engine Shutdown.
//
// Until the swap lands nothing here is reachable and every answer
// is the legacy honest shape. With an engine injected but no
// whatsmeow transport behind it (engine Transport nil), LinkStart
// still answers the honest unsupported 400 and Load restores
// nothing, exactly like WhatsAppService today.
//
// Announcement: nothing new is announced by this file. The
// whatsapp-read-only-v1 / whatsapp-every-message-v1 route
// Capability strings below are inert names for the route table;
// there is no manifest def for them in teamapi yet, so registering
// the routes serves them without announcing the capabilities. The
// coordinator announces them (and may mark whatsapp-connector-v1
// done instead of PARTIAL) only once the whatsmeow adapter
// (whatsapp_whatsmeow.go, in-flight lane) is compiled into the
// batch and a real link works on the host.
//
// Shapes note: the read-only/every-message request and response
// shapes below are inferred from the whatsapp-connector-v1
// conventions (workspaceId/senderId fields, {} mutation answers)
// because no whatsapp-read-only-v1.ts / whatsapp-every-message-v1.ts
// contract file is present on this host. The update handlers
// accept the plausible alias spellings for the id and boolean
// fields, and the list handlers return the id list under both the
// flag name and the id-list name. The coordinator must verify
// these against the pinned contracts before announcing.

const (
	// CapabilityWhatsAppReadOnly is the whatsapp-read-only-v1
	// capability name (route-table label only; not announced).
	CapabilityWhatsAppReadOnly = "whatsapp-read-only-v1"
	// CapabilityWhatsAppEveryMessage is the
	// whatsapp-every-message-v1 capability name (route-table label
	// only; not announced).
	CapabilityWhatsAppEveryMessage = "whatsapp-every-message-v1"
)

// WhatsAppMessageSender is the one-method surface channels.go
// needs from a WhatsApp producer (the WhatsAppService.Send shape).
// The legacy service, the engine and the adapter all satisfy it,
// so the channels swap does not disturb existing callers.
type WhatsAppMessageSender interface {
	Send(ctx context.Context, workspaceID string, msg OutgoingMessage) (string, error)
}

// WhatsAppEngineFace is the engine surface the route handlers
// need. *WhatsAppEngine satisfies it; tests substitute a fake.
// ReadOnlySenders/EveryMessageGroups are defined on the engine in
// this file (the engine had setters but no list getters).
type WhatsAppEngineFace interface {
	LinkStart(ctx context.Context, method, phoneNumber string, ownNumber bool) (WhatsAppLinkState, error)
	LinkState() WhatsAppLinkState
	LinkCancel()
	Disconnect(ctx context.Context, workspaceID string) error
	Reconnect(ctx context.Context, workspaceID string) error
	Overview() WhatsAppOverview
	Groups(ctx context.Context, workspaceID string) ([]WhatsAppGroup, error)
	AddSender(ctx context.Context, workspaceID string, sender WhatsAppSender) error
	RemoveSender(workspaceID, senderID string) error
	AnswerRequest(ctx context.Context, workspaceID, code string, approve bool) error
	SetOwnNumber(ctx context.Context, workspaceID string, ownNumber bool) error
	SetEnabled(workspaceID string, enabled bool) error
	SetSenderReadOnly(workspaceID, senderID string, readOnly bool) error
	SetGroupEveryMessage(workspaceID, groupID string, every bool) error
	ReadOnlySenders(workspaceID string) ([]string, error)
	EveryMessageGroups(workspaceID string) ([]string, error)
	Send(ctx context.Context, workspaceID string, msg OutgoingMessage) (string, error)
}

var (
	_ WhatsAppEngineFace    = (*WhatsAppEngine)(nil)
	_ WhatsAppMessageSender = (*WhatsAppEngine)(nil)
	_ WhatsAppMessageSender = (*WhatsAppService)(nil)
	_ WhatsAppMessageSender = (*WhatsAppEngineAdapter)(nil)
)

// Honest texts mirrored from WhatsAppService (whatsapp.go) so a
// nil-engine adapter answers byte-identical refusals to the legacy
// service the routes and checks were written against.
const (
	whatsappWiringNoRuntimeLinkText     = "whatsapp link is not available on this host (no whatsapp runtime)"
	whatsappWiringNoRuntimeReconnect    = "whatsapp reconnect is not available on this host (no whatsapp runtime)"
	whatsappWiringNoRuntimeSendText     = "whatsapp send is not available on this host (no whatsapp runtime)"
	whatsappWiringNoOrchestratorText    = "no whatsapp orchestrator is configured on this host"
	whatsappWiringWorkspaceNotFoundText = "whatsapp workspace not found"
)

// WhatsAppEngineAdapter presents a WhatsAppEngineFace through the
// WhatsAppService-shaped surface the routes and channels already
// speak. The engine is injected once at daemon wiring time
// (SetEngine) because the engine needs the turn seams, which only
// exist after the turn driver is built — long after newConnectors
// creates the adapter and the routes capture it. One adapter
// instance is shared by Service.WhatsApp and the channel router,
// so the later SetEngine reaches both.
//
// A nil adapter receiver or a nil engine answers the legacy
// honest shapes (empty overview, idle link, honest refusals)
// instead of panicking: the routes must never crash on a host
// where WhatsApp was never wired. Contexts are never stored on
// the adapter; request-scoped contexts ride the handler call into
// the engine methods that take one.
type WhatsAppEngineAdapter struct {
	mu     sync.RWMutex
	engine WhatsAppEngineFace
}

// NewWhatsAppEngineAdapter builds an adapter over engine (nil is
// the honest-empty state until SetEngine injects the real engine).
func NewWhatsAppEngineAdapter(engine WhatsAppEngineFace) *WhatsAppEngineAdapter {
	return &WhatsAppEngineAdapter{engine: engine}
}

// SetEngine injects (or, with nil, clears) the engine. It is the
// daemon's one wiring call after the turn seams exist; the lock is
// held only for the pointer swap, never across engine work.
func (a *WhatsAppEngineAdapter) SetEngine(engine WhatsAppEngineFace) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.engine = engine
	a.mu.Unlock()
}

func (a *WhatsAppEngineAdapter) engineOrNil() WhatsAppEngineFace {
	if a == nil {
		return nil
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.engine
}

// LinkStart delegates to the engine; with no engine it validates
// the method first (invalid_request wins over unsupported, like
// the legacy service and the engine) and then refuses honestly.
func (a *WhatsAppEngineAdapter) LinkStart(ctx context.Context, method, phoneNumber string, ownNumber bool) (WhatsAppLinkState, error) {
	if eng := a.engineOrNil(); eng != nil {
		return eng.LinkStart(ctx, method, phoneNumber, ownNumber)
	}
	if method != "qr" && method != "code" {
		return WhatsAppLinkState{}, errInvalid("method must be qr or code")
	}
	return WhatsAppLinkState{}, errUnsupported(whatsappWiringNoRuntimeLinkText)
}

// LinkState delegates; no engine means idle, like the legacy service.
func (a *WhatsAppEngineAdapter) LinkState() WhatsAppLinkState {
	if eng := a.engineOrNil(); eng != nil {
		return eng.LinkState()
	}
	return WhatsAppLinkState{Status: "idle"}
}

// LinkCancel delegates; no engine means no link could be running.
func (a *WhatsAppEngineAdapter) LinkCancel() {
	if eng := a.engineOrNil(); eng != nil {
		eng.LinkCancel()
	}
}

// Overview delegates; no engine means the empty non-nil overview.
func (a *WhatsAppEngineAdapter) Overview() WhatsAppOverview {
	if eng := a.engineOrNil(); eng != nil {
		return eng.Overview()
	}
	return WhatsAppOverview{Connections: []MessagingConnection{}, Accounts: []WhatsAppAccount{}}
}

// Disconnect delegates; no engine means the workspace cannot exist.
func (a *WhatsAppEngineAdapter) Disconnect(ctx context.Context, workspaceID string) error {
	if eng := a.engineOrNil(); eng != nil {
		return eng.Disconnect(ctx, workspaceID)
	}
	return errNotFound(whatsappWiringWorkspaceNotFoundText)
}

// Reconnect delegates; no engine keeps the legacy honest refusal.
func (a *WhatsAppEngineAdapter) Reconnect(ctx context.Context, workspaceID string) error {
	if eng := a.engineOrNil(); eng != nil {
		return eng.Reconnect(ctx, workspaceID)
	}
	return errUnsupported(whatsappWiringNoRuntimeReconnect)
}

// Groups delegates; no engine answers 404 for every workspace,
// like the legacy service with no linked account.
func (a *WhatsAppEngineAdapter) Groups(ctx context.Context, workspaceID string) ([]WhatsAppGroup, error) {
	if eng := a.engineOrNil(); eng != nil {
		return eng.Groups(ctx, workspaceID)
	}
	return nil, errNotFound(whatsappWiringWorkspaceNotFoundText)
}

// AddSender delegates; no engine means the workspace cannot exist.
func (a *WhatsAppEngineAdapter) AddSender(ctx context.Context, workspaceID string, sender WhatsAppSender) error {
	if eng := a.engineOrNil(); eng != nil {
		return eng.AddSender(ctx, workspaceID, sender)
	}
	return errNotFound(whatsappWiringWorkspaceNotFoundText)
}

// RemoveSender delegates; no engine means the workspace cannot exist.
func (a *WhatsAppEngineAdapter) RemoveSender(workspaceID, senderID string) error {
	if eng := a.engineOrNil(); eng != nil {
		return eng.RemoveSender(workspaceID, senderID)
	}
	return errNotFound(whatsappWiringWorkspaceNotFoundText)
}

// AnswerRequest delegates; no engine means the workspace cannot exist.
func (a *WhatsAppEngineAdapter) AnswerRequest(ctx context.Context, workspaceID, code string, approve bool) error {
	if eng := a.engineOrNil(); eng != nil {
		return eng.AnswerRequest(ctx, workspaceID, code, approve)
	}
	return errNotFound(whatsappWiringWorkspaceNotFoundText)
}

// SetOwnNumber delegates; no engine means the workspace cannot exist.
func (a *WhatsAppEngineAdapter) SetOwnNumber(ctx context.Context, workspaceID string, ownNumber bool) error {
	if eng := a.engineOrNil(); eng != nil {
		return eng.SetOwnNumber(ctx, workspaceID, ownNumber)
	}
	return errNotFound(whatsappWiringWorkspaceNotFoundText)
}

// SetEnabled delegates; no engine means the workspace cannot exist.
func (a *WhatsAppEngineAdapter) SetEnabled(workspaceID string, enabled bool) error {
	if eng := a.engineOrNil(); eng != nil {
		return eng.SetEnabled(workspaceID, enabled)
	}
	return errNotFound(whatsappWiringWorkspaceNotFoundText)
}

// SetSenderReadOnly delegates (whatsapp-read-only-v1's producer);
// no engine means the workspace cannot exist.
func (a *WhatsAppEngineAdapter) SetSenderReadOnly(workspaceID, senderID string, readOnly bool) error {
	if eng := a.engineOrNil(); eng != nil {
		return eng.SetSenderReadOnly(workspaceID, senderID, readOnly)
	}
	return errNotFound(whatsappWiringWorkspaceNotFoundText)
}

// SetGroupEveryMessage delegates (whatsapp-every-message-v1's
// producer); no engine means the workspace cannot exist.
func (a *WhatsAppEngineAdapter) SetGroupEveryMessage(workspaceID, groupID string, every bool) error {
	if eng := a.engineOrNil(); eng != nil {
		return eng.SetGroupEveryMessage(workspaceID, groupID, every)
	}
	return errNotFound(whatsappWiringWorkspaceNotFoundText)
}

// ReadOnlySenders delegates; no engine means the workspace cannot exist.
func (a *WhatsAppEngineAdapter) ReadOnlySenders(workspaceID string) ([]string, error) {
	if eng := a.engineOrNil(); eng != nil {
		return eng.ReadOnlySenders(workspaceID)
	}
	return nil, errNotFound(whatsappWiringWorkspaceNotFoundText)
}

// EveryMessageGroups delegates; no engine means the workspace cannot exist.
func (a *WhatsAppEngineAdapter) EveryMessageGroups(workspaceID string) ([]string, error) {
	if eng := a.engineOrNil(); eng != nil {
		return eng.EveryMessageGroups(workspaceID)
	}
	return nil, errNotFound(whatsappWiringWorkspaceNotFoundText)
}

// Send delegates (the signature channels.go already expects); no
// engine keeps the legacy honest refusal.
func (a *WhatsAppEngineAdapter) Send(ctx context.Context, workspaceID string, msg OutgoingMessage) (string, error) {
	if eng := a.engineOrNil(); eng != nil {
		return eng.Send(ctx, workspaceID, msg)
	}
	return "", errUnsupported(whatsappWiringNoRuntimeSendText)
}

// Orchestrator keeps the legacy honest refusal even with an engine
// wired: the route body carries no workspace or agent, the engine
// has no provisioning seam (SetOrchestrator only records an
// assignment the daemon would have to make), and this host has no
// agent spawner on this surface. The coordinator decides whether
// a future provisioning seam replaces this refusal; until then the
// whatsapp/orchestrator route answers exactly what it answered on
// WhatsAppService.
func (a *WhatsAppEngineAdapter) Orchestrator() (string, *string, error) {
	return "", nil, errUnsupported(whatsappWiringNoOrchestratorText)
}

// ReadOnlySenders returns the sorted ids flagged read-only on a
// linked number (the list the whatsapp-read-only-v1 read route
// serves). Unknown workspaces answer 404. Defined here, with the
// wiring, because the engine shipped setters without getters.
func (e *WhatsAppEngine) ReadOnlySenders(workspaceID string) ([]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	acc, ok := e.accounts[workspaceID]
	if !ok {
		return nil, errNotFound(whatsappWiringWorkspaceNotFoundText)
	}
	out := make([]string, 0, len(acc.readOnly))
	for id, on := range acc.readOnly {
		if on {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out, nil
}

// EveryMessageGroups returns the sorted group JIDs flagged to
// answer every message on a linked number (the list the
// whatsapp-every-message-v1 read route serves). Unknown
// workspaces answer 404.
func (e *WhatsAppEngine) EveryMessageGroups(workspaceID string) ([]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	acc, ok := e.accounts[workspaceID]
	if !ok {
		return nil, errNotFound(whatsappWiringWorkspaceNotFoundText)
	}
	out := make([]string, 0, len(acc.everyMessage))
	for id, on := range acc.everyMessage {
		if on {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out, nil
}

// --- Route handlers -------------------------------------------------
//
// The whatsappWiring* handlers are drop-in replacements for the
// whatsapp* handlers in routes.go: same bodies, same limits, same
// response shapes, but they call the adapter with the request
// context threaded into the engine methods that take one (the
// legacy WhatsAppService methods took none). They take the adapter
// directly, resolved by the coordinator's Routes() swap to
// svc.WhatsApp, so this file compiles before and after the swap.

func whatsappWiringWorkspaceID(raw map[string]json.RawMessage) (string, error) {
	return stringField(raw, "workspaceId", 128)
}

// whatsappWiringStringFieldAny reads the first present name among
// aliases (the read-only/every-message shapes are inferred, see
// the file header). Limits still apply to whichever spelling the
// caller used; an absent field is invalid_request like stringField.
func whatsappWiringStringFieldAny(raw map[string]json.RawMessage, maxUTF16 int, names ...string) (string, error) {
	for _, name := range names {
		if _, ok := raw[name]; ok {
			return stringField(raw, name, maxUTF16)
		}
	}
	return "", errInvalid("request body must carry " + names[0])
}

// whatsappWiringBoolFieldAny reads the first present boolean among
// aliases. A present non-boolean is invalid_request (boolField
// rejects it), never coerced.
func whatsappWiringBoolFieldAny(raw map[string]json.RawMessage, names ...string) (bool, error) {
	for _, name := range names {
		if _, ok := raw[name]; ok {
			return boolField(raw, name)
		}
	}
	return false, errInvalid("request body must carry " + names[0])
}

func whatsappWiringOverview(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		return ok(a.Overview())
	}
}

func whatsappWiringLinkStart(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		method, err := stringField(raw, "method", 64)
		if err != nil {
			return teamapi.Result{}, err
		}
		phoneNumber, err := optionalStringField(raw, "phoneNumber", 32)
		if err != nil {
			return teamapi.Result{}, err
		}
		ownNumber, err := boolField(raw, "ownNumber")
		if err != nil {
			return teamapi.Result{}, err
		}
		state, err := a.LinkStart(ctx, method, phoneNumber, ownNumber)
		if err != nil {
			return teamapi.Result{}, err
		}
		return ok(state)
	}
}

func whatsappWiringLinkState(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		return ok(a.LinkState())
	}
}

func whatsappWiringLinkCancel(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		a.LinkCancel()
		return ok(map[string]any{})
	}
}

func whatsappWiringDisconnect(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappWiringWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		if err := a.Disconnect(ctx, workspaceID); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}

func whatsappWiringReconnect(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappWiringWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		if err := a.Reconnect(ctx, workspaceID); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}

func whatsappWiringEnabled(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappWiringWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		enabled, err := boolField(raw, "enabled")
		if err != nil {
			return teamapi.Result{}, err
		}
		if err := a.SetEnabled(workspaceID, enabled); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}

func whatsappWiringOrchestrator(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		agentID, sectionID, err := a.Orchestrator()
		if err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{"agentId": agentID, "sectionId": sectionID})
	}
}

func whatsappWiringGroups(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappWiringWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		groups, err := a.Groups(ctx, workspaceID)
		if err != nil {
			return teamapi.Result{}, err
		}
		if groups == nil {
			groups = []WhatsAppGroup{}
		}
		return ok(map[string]any{"groups": groups})
	}
}

func whatsappWiringSenderAdd(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappWiringWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		var sender WhatsAppSender
		if encoded, ok := raw["sender"]; ok {
			if err := json.Unmarshal(encoded, &sender); err != nil {
				return teamapi.Result{}, errInvalid("sender must be an object")
			}
		} else {
			return teamapi.Result{}, errInvalid("request body must carry sender")
		}
		if utf16Len(sender.ID) > 128 || utf16Len(sender.Name) > 256 {
			return teamapi.Result{}, errInvalid("sender field is too long")
		}
		if err := a.AddSender(ctx, workspaceID, sender); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}

func whatsappWiringSenderRemove(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappWiringWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		senderID, err := stringField(raw, "senderId", 128)
		if err != nil {
			return teamapi.Result{}, err
		}
		if err := a.RemoveSender(workspaceID, senderID); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}

func whatsappWiringRequestAnswer(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappWiringWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		code, err := stringField(raw, "code", 16)
		if err != nil {
			return teamapi.Result{}, err
		}
		approve, err := boolField(raw, "approve")
		if err != nil {
			return teamapi.Result{}, err
		}
		if err := a.AnswerRequest(ctx, workspaceID, code, approve); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}

func whatsappWiringOwnNumber(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappWiringWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		ownNumber, err := boolField(raw, "ownNumber")
		if err != nil {
			return teamapi.Result{}, err
		}
		if err := a.SetOwnNumber(ctx, workspaceID, ownNumber); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}

// whatsappWiringReadOnly serves whatsapp-read-only-v1's read
// route: the sender ids flagged read-only on a linked number.
func whatsappWiringReadOnly(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappWiringWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		ids, err := a.ReadOnlySenders(workspaceID)
		if err != nil {
			return teamapi.Result{}, err
		}
		if ids == nil {
			ids = []string{}
		}
		return ok(map[string]any{"workspaceId": workspaceID, "readOnly": ids, "senderIds": ids})
	}
}

// whatsappWiringReadOnlyUpdate serves whatsapp-read-only-v1's
// update route: flag one sender read-only or clear the flag.
func whatsappWiringReadOnlyUpdate(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappWiringWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		senderID, err := whatsappWiringStringFieldAny(raw, 128, "senderId", "id")
		if err != nil {
			return teamapi.Result{}, err
		}
		readOnly, err := whatsappWiringBoolFieldAny(raw, "readOnly", "enabled", "value")
		if err != nil {
			return teamapi.Result{}, err
		}
		if err := a.SetSenderReadOnly(workspaceID, senderID, readOnly); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}

// whatsappWiringEveryMessage serves whatsapp-every-message-v1's
// read route: the group JIDs flagged to answer every message.
func whatsappWiringEveryMessage(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappWiringWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		ids, err := a.EveryMessageGroups(workspaceID)
		if err != nil {
			return teamapi.Result{}, err
		}
		if ids == nil {
			ids = []string{}
		}
		return ok(map[string]any{"workspaceId": workspaceID, "everyMessage": ids, "groupIds": ids})
	}
}

// whatsappWiringEveryMessageUpdate serves
// whatsapp-every-message-v1's update route: flag one group to
// answer every message or clear the flag.
func whatsappWiringEveryMessageUpdate(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappWiringWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		groupID, err := whatsappWiringStringFieldAny(raw, 128, "groupId", "senderId", "id")
		if err != nil {
			return teamapi.Result{}, err
		}
		every, err := whatsappWiringBoolFieldAny(raw, "everyMessage", "every", "enabled")
		if err != nil {
			return teamapi.Result{}, err
		}
		if err := a.SetGroupEveryMessage(workspaceID, groupID, every); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}

// whatsappWiringExtraRoutes is the 4 routes the coordinator adds
// to Routes() (whatsapp-read-only-v1 and whatsapp-every-message-v1,
// unannounced — see the file header). The coordinator appends
// these to the route table alongside swapping the 13 handlers.
func whatsappWiringExtraRoutes(a *WhatsAppEngineAdapter) []teamapi.Route {
	return []teamapi.Route{
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/read-only", Capability: CapabilityWhatsAppReadOnly, Handler: whatsappWiringReadOnly(a)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/read-only/update", Capability: CapabilityWhatsAppReadOnly, Handler: whatsappWiringReadOnlyUpdate(a)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/every-message", Capability: CapabilityWhatsAppEveryMessage, Handler: whatsappWiringEveryMessage(a)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/every-message/update", Capability: CapabilityWhatsAppEveryMessage, Handler: whatsappWiringEveryMessageUpdate(a)},
	}
}
