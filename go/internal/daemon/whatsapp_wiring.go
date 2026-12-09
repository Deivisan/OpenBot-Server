package daemon

import (
	"context"
	"path/filepath"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/connectors"
	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// WhatsApp engine wiring (daemon side) — builds the WhatsAppEngine
// from the daemon's existing seams, injects it into the adapter
// the connector routes and channel router already hold, restores
// linked sessions at boot and shuts the engine down on Close. All
// of this lives in a new file so the coordinator's daemon.go
// changes are single anchor lines (see the lane report):
//
//   - Daemon struct gains the whatsAppEngine field (one line).
//   - In New, right after the Messaging turn seams are assigned
//     (the "Telegram transport" block, where Messaging.Files /
//     TurnRunner / MessagingThreads / TurnRunnerToThread are set
//     from d.files / d.turns / d.sqlStore), one call:
//     d.wireWhatsAppEngine(d.connectors, d.connectors.WhatsApp)
//   - In Close, before the daemon context is cancelled:
//     d.shutdownWhatsAppEngine()
//   - newConnectors: the WhatsApp service value becomes
//     connectors.NewWhatsAppEngineAdapter(nil) (engine injected
//     later by wireWhatsAppEngine via SetEngine).
//
// Nothing here announces a capability: connectors.Routes and
// Router.WithConnectors keep their current behavior, and
// whatsapp-connector-v1 stays PARTIAL until the whatsmeow adapter
// (connectors.NewWhatsAppWhatsmeowTransport, used below) is in the
// compiled batch and a real link succeeds on the host. If the
// transport cannot be built, the adapter stays engine-less and
// the routes keep answering the legacy honest shapes.

// whatsappEngineShutdownTimeout bounds Close: stopping sessions
// seals their stores (whatsmeow Stop) and in-flight turns drain
// on the engine's tracked goroutines, so the wait is bounded and
// Close falls through to the turn/driver teardown on expiry.
const whatsappEngineShutdownTimeout = 15 * time.Second

// whatsappEngineDeps are the daemon seams the engine is built
// from. Every field mirrors where the messaging registry gets the
// same seam in New (Messaging.Files = d.files,
// Messaging.TurnRunner / TurnRunnerToThread = d.turns wrappers,
// Messaging.MessagingThreads = d.sqlStore,
// Messaging.CredentialStore from newConnectors,
// Messaging.Logf = d.logf), so WhatsApp ingress turns run on the
// same driver, threads store and file store as Telegram ingress.
type whatsappEngineDeps struct {
	Transport          connectors.WhatsAppTransport
	Credentials        connectors.MessagingCredentialStore
	Threads            connectors.MessagingThreads
	TurnRunner         func(ctx context.Context, agentID, text string, draftIDs []string) (turnID, reply, status string, err error)
	TurnRunnerToThread func(ctx context.Context, agentID, threadID, text string, draftIDs []string) (turnID, reply, status string, err error)
	Files              *files.Store
	Logf               func(format string, args ...any)
}

// buildWhatsAppEngine constructs the engine over parent (the
// daemon lifetime context, so Close's cancel stops engine work)
// with the given seams. Turn/link work runs on a child of parent
// inside the engine and is cancelled by Shutdown.
func buildWhatsAppEngine(parent context.Context, deps whatsappEngineDeps) *connectors.WhatsAppEngine {
	return connectors.NewWhatsAppEngine(parent, connectors.WhatsAppEngineOptions{
		Transport:          deps.Transport,
		Credentials:        deps.Credentials,
		Threads:            deps.Threads,
		TurnRunner:         deps.TurnRunner,
		TurnRunnerToThread: deps.TurnRunnerToThread,
		Files:              deps.Files,
		Logf:               deps.Logf,
	})
}

// wireWhatsAppEngine builds the engine and its whatsmeow
// transport, injects the engine into adapter (the instance the
// routes and channel router capture), restores linked sessions
// with Load and keeps the engine on the daemon for Shutdown.
//
// It must be called once, after the turn driver, file store and
// threads store exist and after the daemon lifetime context is
// created (in New that is the Messaging turn-seam block). A second
// call is refused with a log line instead of leaking the first
// engine's sessions and goroutines. Load failures are non-fatal,
// like the GitHub/Messaging loads beside it: the sessions that
// could reopen keep serving and the routes answer the restored
// overview. The transport root is <userData>/whatsapp (created
// 0700 by the transport constructor); a transport build failure
// leaves the adapter engine-less, which is the honest-empty state.
func (d *Daemon) wireWhatsAppEngine(svc *connectors.Service, adapter *connectors.WhatsAppEngineAdapter) {
	if d.whatsAppEngine != nil {
		d.logf("daemon: whatsapp engine already wired, refusing a second engine")
		return
	}
	if adapter == nil {
		d.logf("daemon: whatsapp adapter is nil, whatsapp engine not wired")
		return
	}
	if d.userData == "" {
		d.logf("daemon: whatsapp user data dir is empty, whatsapp engine not wired")
		return
	}
	transport, err := connectors.NewWhatsAppWhatsmeowTransport(filepath.Join(d.userData, "whatsapp"))
	if err != nil {
		d.logf("daemon: whatsapp transport unavailable: %v", err)
		return
	}
	var credentials connectors.MessagingCredentialStore
	if svc != nil && svc.Messaging != nil {
		credentials = svc.Messaging.CredentialStore
	}
	parent := d.ctx
	if parent == nil {
		// wireWhatsAppEngine is anchored after d.ctx exists in
		// New; the fallback only keeps a misordered call total.
		parent = context.Background()
	}
	engine := buildWhatsAppEngine(parent, whatsappEngineDeps{
		Transport:   transport,
		Credentials: credentials,
		Threads:     d.sqlStore,
		TurnRunner: func(ctx context.Context, agentID, text string, draftIDs []string) (string, string, string, error) {
			turnID, status, reply, err := d.turns.SendMessageWithFiles(ctx, agentID, text, draftIDs, 0)
			return turnID, reply, status, err
		},
		TurnRunnerToThread: func(ctx context.Context, agentID, threadID, text string, draftIDs []string) (string, string, string, error) {
			turnID, status, reply, err := d.turns.SendMessageToThreadWithFiles(ctx, agentID, threadID, text, draftIDs, 0)
			return turnID, reply, status, err
		},
		Files: d.files,
		Logf:  d.logf,
	})
	d.whatsAppEngine = engine
	adapter.SetEngine(engine)
	if err := engine.Load(parent); err != nil {
		d.logf("daemon: whatsapp sessions did not load: %v", err)
	}
}

// shutdownWhatsAppEngine stops the engine (sessions stopped, which
// seals their stores, engine context cancelled, in-flight turns
// drained up to the timeout). It runs from Close before the
// daemon context is cancelled and before the turn driver closes,
// so turn runners the engine waits on are still alive while it
// drains. Close carries no context, so the bounded wait derives
// one here at the top-level teardown entry point. A no-op when
// the engine was never wired.
func (d *Daemon) shutdownWhatsAppEngine() {
	engine := d.whatsAppEngine
	if engine == nil {
		return
	}
	d.whatsAppEngine = nil
	ctx, cancel := context.WithTimeout(context.Background(), whatsappEngineShutdownTimeout)
	defer cancel()
	if err := engine.Shutdown(ctx); err != nil {
		d.logf("daemon: whatsapp engine shutdown: %v", err)
	}
}
