package teamapi

import (
	"reflect"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Workflow-finish wiring (lane finished_attach): the
// coordinator-facing builder between the daemon's concrete
// producers (the push service, the workflow store, the router's
// hidden-agent set) and the hook shipped by lane push_wire
// (NewPushWireWorkflowHook in push_wire_workflow.go). It exists
// so the daemon side is the derivation below instead of a
// hand-assembled PushWireWorkflowDeps literal that can drift:
//
//	// daemon.New, after workflowStore exists (line 532 today):
//	finishedWiring := teamapi.NewWorkflowFinishedWiring(teamapi.FinishedAttachDeps{
//		PushService:      d.push,
//		Store:            workflowStore,
//		Router:           d.router,
//		LiveActivityPath: filepath.Join(userData, push.LiveActivityFileName),
//		Logf:             d.logf,
//	})
//	// inside WithWorkflowRuns (after the coordinator adds the
//	// OnWorkflowFinished field — see the lane report):
//	OnWorkflowFinished: finishedWiring.OnWorkflowFinished(),
//	// right after WithWorkflowRuns, same success branch:
//	finishedWiring.Attach(d.router)
//
// Derivation (an explicit field always wins over the derived
// one; PushWireWorkflowDeps builds exactly this):
//
//   - Notifier: the explicit PushWireNotifier, else PushService
//     (*push.Service satisfies PushWireNotifier). A typed-nil
//     notifier (e.g. a (*push.Service)(nil) in the interface from
//     a half-built daemon) reads as absent, so it can neither
//     announce a producer that does not exist nor pass the
//     builder's nil check. Nil notifier = nil hook.
//   - Store: the explicit *WorkflowStore (the daemon passes the
//     same instance WithWorkflows received), else a fresh
//     NewWorkflowStore(DB) when DB is set — a stateless wrapper
//     over the same database, so the derivation is safe but the
//     explicit store is preferred. Nil store with no explicit
//     Producer = nil hook.
//   - HiddenSet: the explicit func, else Router.HiddenSetSnapshot
//     (read live per finished step, so a hide/unhide made after
//     startup still applies). A nil router simply contributes
//     no hidden set — never a panic on the method value.
//   - FallbackOutput / FallbackApproval: the explicit strings,
//     else the PT-BR defaults below (the Bun
//     notification.workflowOutput / workflowApproval bodies for
//     preview-off registrations; the push_wire lane's daemon
//     snippet used the same literals). Empty leaves the push
//     service's own text fallback in charge.
//   - Producer, Plain, Emitter, Logf: passed through untouched
//     (Emitter typed nils dropped the same way as the notifier).
//     An explicit Producer without both hooks stays incomplete
//     and the hook stays nil — the wiring never silently swaps
//     in the store-derived producer behind it.
//   - LiveActivityStore (Attach only): the explicit store, else
//     NewPushWireLiveActivityStore(LiveActivityPath) (build +
//     Load). A load error is logged and Attach is a no-op.
//
// Announcement rule (repo invariant: route + real producer +
// hermetic test, or no announcement): OnWorkflowFinished is nil
// exactly when NewPushWireWorkflowHook refuses the derivation,
// and Attach announces push-notification-workflows-v1 only
// through WithPushWire with that non-nil hook (live-activity
// capabilities stay unannounced there, by that helper's policy).
// Ordering is load-bearing: build the wiring after the push
// service and workflow store exist, pass OnWorkflowFinished()
// into WithWorkflowRuns, and call Attach inside the same
// success branch right after it — if the runner attach did not
// happen (e.g. no workflow cipher), the engine never calls the
// hook, so announcing would advertise notices that never
// arrive. See docs/lanes/finished_attach.md for the coordinator
// lines (WorkflowRunsDeps field + call sites + daemon).
//
// The zero value is safe: WorkflowFinishedWiring{} derives an
// empty PushWireWorkflowDeps, so OnWorkflowFinished() is nil
// and Attach(r) attaches nothing (PushWireAttachResult{}).
// A nil router attaches nothing and derives no hidden set.

// Default preview-off bodies for workflow notices when the
// daemon does not localize them itself (see the header).
const (
	FinishedAttachFallbackOutput   = "O workflow terminou."
	FinishedAttachFallbackApproval = "O workflow precisa da sua aprovação."
)

// FinishedAttachDeps is everything NewWorkflowFinishedWiring
// maps the daemon's producers onto. Every field is optional; an
// explicit field always wins over its derived counterpart (see
// the file header for the full derivation table).
type FinishedAttachDeps struct {
	// Notifier is the explicit workflow-push delivery surface
	// (daemon: d.push as PushWireNotifier). Wins over
	// PushService. A typed nil reads as absent.
	Notifier PushWireNotifier
	// PushService is the concrete push service (daemon:
	// d.push); used as the notifier when Notifier is nil.
	PushService *push.Service

	// Store is the workflow store (daemon: the workflowStore
	// local shared with WithWorkflows). Wins over DB.
	Store *WorkflowStore
	// DB builds the store when Store is nil (daemon: db).
	DB *store.DB

	// Producer is the explicit detail/allows seam; passed
	// through untouched (incomplete stays incomplete).
	Producer *push.WorkflowPushProducer

	// Router derives HiddenSet (Router.HiddenSetSnapshot) when
	// HiddenSet is nil (daemon: d.router).
	Router *Router
	// HiddenSet wins over the Router derivation.
	HiddenSet func() map[string]bool

	// FallbackOutput / FallbackApproval are the preview-off
	// bodies; empty derives the FinishedAttachFallback* defaults.
	FallbackOutput   string
	FallbackApproval string

	// Plain prepares the preview text; nil keeps the push_wire
	// default (whitespace collapse).
	Plain func(string) string
	// Emitter observes built notices after delivery; nil is
	// delivery-only. A typed nil reads as absent.
	Emitter WorkflowFinishedEmitter
	// Logf receives skipped-build and attach diagnostics
	// (daemon: d.logf; nil is accepted).
	Logf func(format string, args ...any)

	// LiveActivityStore is the loaded registration store
	// Attach announces through; wins over LiveActivityPath.
	LiveActivityStore *push.LiveActivityStore
	// LiveActivityPath builds and loads the store when
	// LiveActivityStore is nil (daemon:
	// filepath.Join(userData, push.LiveActivityFileName)).
	LiveActivityPath string
}

// WorkflowFinishedWiring is the built workflow-finish attach
// input: OnWorkflowFinished feeds WorkflowRunsDeps (after the
// coordinator adds that field), PushWireWorkflowDeps exposes
// the raw derivation, and Attach applies the announcement.
type WorkflowFinishedWiring struct {
	Deps FinishedAttachDeps
}

// NewWorkflowFinishedWiring captures the daemon-shaped deps.
// The zero value is safe: it derives a nil hook and announces
// nothing.
func NewWorkflowFinishedWiring(deps FinishedAttachDeps) WorkflowFinishedWiring {
	return WorkflowFinishedWiring{Deps: deps}
}

// finishedAttachIsNil reports whether v is nil, including a
// typed nil wrapped in an interface.
func finishedAttachIsNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// finishedNotifier resolves the delivery surface: explicit
// notifier wins, else the concrete push service, else nil.
func (w WorkflowFinishedWiring) finishedNotifier() PushWireNotifier {
	if !finishedAttachIsNil(w.Deps.Notifier) {
		return w.Deps.Notifier
	}
	if w.Deps.PushService != nil {
		return w.Deps.PushService
	}
	return nil
}

// finishedStore resolves the workflow store: explicit wins,
// else a fresh wrapper over DB, else nil.
func (w WorkflowFinishedWiring) finishedStore() *WorkflowStore {
	if w.Deps.Store != nil {
		return w.Deps.Store
	}
	if w.Deps.DB != nil {
		return NewWorkflowStore(w.Deps.DB)
	}
	return nil
}

// finishedHiddenSet resolves the hidden-agent reader: explicit
// func wins, else a live snapshot over the router, else nil.
func (w WorkflowFinishedWiring) finishedHiddenSet() func() map[string]bool {
	if w.Deps.HiddenSet != nil {
		return w.Deps.HiddenSet
	}
	if w.Deps.Router != nil {
		return w.Deps.Router.HiddenSetSnapshot
	}
	return nil
}

// finishedEmitter resolves the notice observer, dropping a
// typed nil so the hook's nil check sees a plain nil.
func (w WorkflowFinishedWiring) finishedEmitter() WorkflowFinishedEmitter {
	if finishedAttachIsNil(w.Deps.Emitter) {
		return nil
	}
	return w.Deps.Emitter
}

// finishedFallbackOutput resolves the output preview-off body:
// explicit wins, else the PT-BR default.
func (w WorkflowFinishedWiring) finishedFallbackOutput() string {
	if w.Deps.FallbackOutput != "" {
		return w.Deps.FallbackOutput
	}
	return FinishedAttachFallbackOutput
}

// finishedFallbackApproval resolves the approval preview-off
// body: explicit wins, else the PT-BR default.
func (w WorkflowFinishedWiring) finishedFallbackApproval() string {
	if w.Deps.FallbackApproval != "" {
		return w.Deps.FallbackApproval
	}
	return FinishedAttachFallbackApproval
}

// PushWireWorkflowDeps builds the PushWireWorkflowDeps this
// wiring owns, for a coordinator that prefers passing it to
// NewPushWireWorkflowHook directly. Prefer OnWorkflowFinished:
// it is the same derivation plus the builder's nil rules.
func (w WorkflowFinishedWiring) PushWireWorkflowDeps() PushWireWorkflowDeps {
	return PushWireWorkflowDeps{
		Notifier:         w.finishedNotifier(),
		Producer:         w.Deps.Producer,
		Store:            w.finishedStore(),
		HiddenSet:        w.finishedHiddenSet(),
		FallbackOutput:   w.finishedFallbackOutput(),
		FallbackApproval: w.finishedFallbackApproval(),
		Plain:            w.Deps.Plain,
		Emitter:          w.finishedEmitter(),
		Logf:             w.Deps.Logf,
	}
}

// OnWorkflowFinished builds the workflow-finish callback in
// exactly the shape the coordinator adds to WorkflowRunsDeps
// (`OnWorkflowFinished WorkflowFinishedHook`): passing this to
// WithWorkflowRuns is the whole engine side of the wiring. It
// is nil whenever the derivation is incomplete (no notifier, or
// neither a complete Producer nor a store) — the honest "no
// producer" state the announcement gate reads.
func (w WorkflowFinishedWiring) OnWorkflowFinished() WorkflowFinishedHook {
	return NewPushWireWorkflowHook(w.PushWireWorkflowDeps())
}

// Ready reports whether OnWorkflowFinished would be non-nil:
// the same gate Attach announces on.
func (w WorkflowFinishedWiring) Ready() bool {
	return w.OnWorkflowFinished() != nil
}

// finishedLiveActivityStore resolves the registration store
// Attach needs: explicit wins, else build+Load over
// LiveActivityPath. Neither configured is (nil, nil) — Attach
// is then a no-op, because WithPushWire's announcement seam is
// store-gated by design.
func (w WorkflowFinishedWiring) finishedLiveActivityStore() (*push.LiveActivityStore, error) {
	if w.Deps.LiveActivityStore != nil {
		return w.Deps.LiveActivityStore, nil
	}
	if w.Deps.LiveActivityPath != "" {
		return NewPushWireLiveActivityStore(w.Deps.LiveActivityPath)
	}
	return nil, nil
}

// Attach runs WithPushWire with the derived live-activity store
// and hook, and returns its result for the daemon log:
// push-notification-workflows-v1 is announced only when the
// hook is non-nil (and the def exists); live-activity stays
// unannounced. Call it once at startup, right after the
// WithWorkflowRuns call that received OnWorkflowFinished(), in
// the same success branch (see the header). A nil router, a
// missing live store, or a store load error (logged) attaches
// nothing and announces nothing.
func (w WorkflowFinishedWiring) Attach(r *Router) PushWireAttachResult {
	if r == nil {
		return PushWireAttachResult{}
	}
	liveStore, err := w.finishedLiveActivityStore()
	if err != nil {
		if w.Deps.Logf != nil {
			w.Deps.Logf("daemon: live activity registrations unavailable: %v", err)
		}
		return PushWireAttachResult{}
	}
	if liveStore == nil {
		return PushWireAttachResult{}
	}
	return r.WithPushWire(PushWireAttachDeps{
		Store:        liveStore,
		WorkflowHook: w.OnWorkflowFinished(),
	})
}
