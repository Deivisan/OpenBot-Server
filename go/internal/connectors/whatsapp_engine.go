package connectors

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// WhatsApp engine — the connector logic over the WhatsAppTransport
// seam (whatsapp_transport.go): the link state machine (Bun
// WhatsAppConnect, whatsapp-connect.ts), the linked accounts, and
// the wiring Load/Disconnect/Overview/Senders share with the
// ingress lane (whatsapp_ingress.go: message → turn → reply).
//
// Production wiring is the coordinator's, in one place: construct
// the engine with a WhatsAppTransport (the future whatsmeow adapter)
// plus the daemon's MessagingThreads/TurnRunner seams, call Load at
// boot, and point the whatsapp-connector-v1 routes (routes.go) at
// LinkStart/LinkState/LinkCancel/Disconnect/Reconnect/Overview/
// Groups/Send here instead of the honest-empty WhatsAppService
// methods. Until that wiring lands — and while Transport is nil —
// the routes keep answering honest shapes and whatsapp-connector-v1
// stays PARTIAL: nothing in this file announces anything new.
//
// Bun semantics mirrored here:
//   - One running link at a time (#link). A new start cancels the
//     previous attempt (stop + delete its store), then opens a fresh
//     pairing session under a `link-<random hex>` store id with a
//     fresh 32-byte store key. The link times out after 3 minutes.
//   - QR method: the latest QR rides link/state. Code method: on the
//     first QR the engine requests a pairing code for the typed
//     number once and rides the cleaned code (the QR itself is never
//     exposed in code mode, and neither secret is ever logged).
//   - Session open + linked identity finishes the link: the account
//     is ensured for the linked number, the previous store of that
//     number is deleted, credentials are sealed ({whatsappStoreKey
//     base64, storeId, ownNumber, workingMessage/statusReactions
//     preserved when previously "0"}) and a welcome text goes to the
//     own chat. logged_out/replaced fail "refused", unreachable
//     fails "unavailable", a stopped-while-linking session and the
//     3-minute timer fail "timeout", an open without identity fails
//     "refused". A credential-store failure stops the session,
//     deletes its store and fails "unavailable".
//   - Disconnect (messaging-service disconnectWhatsAppNumber):
//     logout, stop, delete the session store, clear the sealed
//     credentials, drop pending pairing requests. The Bun row stays
//     (enabled=false); the Go engine keeps no row, so the account
//     is gone entirely (Overview shows nothing).
//
// Go differences, all documented where they bite:
//   - The sealed credential record rides the existing
//     MessagingCredentialStore (openbot-messaging-credentials-v1.json)
//     under the Go key "whatsapp:<number>" (messagingConnectionID),
//     with the Bun field names plus workspaceId (the values carry
//     it, so a Bun-written runtime record reopens here — its storeId
//     differs in root layout, see Load).
//   - Allowed senders, pairing requests and the per-sender
//     readOnly/everyMessage flags live in memory (Bun persists the
//     senders in projection_messaging_*; the Go host has no such
//     store seam yet). A restart therefore restores the linked
//     sessions but starts with empty sender lists, losing the saved
//     workingMessage/statusReactions preferences except the sealed
//     "0" preservation at re-link. Pairing requests are memory-only
//     in Bun too.
//   - The per-connection enabled flag and the orchestrator agent id
//     are memory-only here (SetEnabled/SetOrchestrator); Bun keeps
//     them on the connections row. Load restores enabled=true.

// Link timeout and pairing-request TTL (Bun LINK_TIMEOUT_MS = 3min
// in whatsapp-connect.ts, PAIRING_REQUEST_TTL_MS = 1h in
// whatsapp-senders.ts).
const (
	whatsappLinkTimeoutDefault = 3 * time.Minute
	whatsappPairingRequestTTL  = time.Hour
	// whatsappMaxSenders is MESSAGING_LIMITS.allowedSenders (200);
	// whatsappMaxPendingRequests is MESSAGING_LIMITS.pendingRequests (3).
	whatsappMaxSenders         = 200
	whatsappMaxPendingRequests = 3
	// whatsappLinkStoreKeyBytes is the session-store key size (Bun
	// newStoreKey: 32 random bytes).
	whatsappLinkStoreKeyBytes = 32
	// whatsappLinkCodeAlphabet is the pairing-request code alphabet
	// (Bun CODE_ALPHABET: no confusion-prone 0/O/1/I/L).
	whatsappLinkCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

// WhatsAppEngineOptions are the engine's seams (all optional except
// Transport; nil seams degrade to the honest behaviors documented on
// the engine).
type WhatsAppEngineOptions struct {
	// Transport is the WhatsApp runtime seam. Nil means no runtime
	// on this host: LinkStart answers the honest unsupported 400 and
	// Load restores nothing, exactly like WhatsAppService today.
	Transport WhatsAppTransport
	// Credentials persists the linked-session records across
	// restarts (Bun openbot-messaging-credentials-v1.json). Nil
	// means memory-only: a restart drops every linked number.
	Credentials MessagingCredentialStore
	// Threads resolves per-chat link threads (Bun
	// MessagingStore.ensureLink). Nil (or no TurnRunnerToThread)
	// runs turns on the agent's first task thread via TurnRunner.
	Threads MessagingThreads
	// TurnRunner runs one agent turn (the registry fallback runner).
	TurnRunner func(ctx context.Context, agentID, text string, draftIDs []string) (turnID, reply, status string, err error)
	// TurnRunnerToThread runs one agent turn on a specific thread.
	TurnRunnerToThread func(ctx context.Context, agentID, threadID, text string, draftIDs []string) (turnID, reply, status string, err error)
	// Files stages downloaded inbound media as attachment drafts.
	// Nil means inbound files stay file names in the turn text.
	Files *files.Store
	// Logf logs best-effort failures (never QR/code/secrets). Nil
	// means silent.
	Logf func(format string, args ...any)
	// Now returns the current time; nil uses time.Now.
	Now func() time.Time
	// LinkTimeout overrides the 3-minute link timeout (tests).
	LinkTimeout time.Duration
}

// whatsappAccountState is one linked number's engine state. Guarded
// by WhatsAppEngine.mu; never copy a pointer's fields out without it.
type whatsappAccountState struct {
	workspaceID     string // the linked number (digits)
	workspaceName   string
	ownNumber       bool
	enabled         bool
	connState       string // Bun mapped connection state; "" until known
	orchestratorID  string
	session         WhatsAppLinkSession
	storeID         string
	storeKey        []byte
	allowedSenders  []WhatsAppSender
	pendingRequests []WhatsAppPairingRequest
	// readOnly holds sender ids (contact number or group JID) that
	// never get answers (Bun rules.readOnly). everyMessage holds
	// group JIDs answered for every message (rules.everyMessage).
	readOnly     map[string]bool
	everyMessage map[string]bool
	seen         map[string]struct{}
	seenOrder    []string
}

// WhatsAppEngine owns the WhatsApp link machine and linked accounts.
type WhatsAppEngine struct {
	transport    WhatsAppTransport
	credentials  MessagingCredentialStore
	threads      MessagingThreads
	turnRunner   func(ctx context.Context, agentID, text string, draftIDs []string) (string, string, string, error)
	turnToThread func(ctx context.Context, agentID, threadID, text string, draftIDs []string) (string, string, string, error)
	files        *files.Store
	logf         func(format string, args ...any)
	nowFn        func() time.Time

	linkTimeout time.Duration

	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	closed   bool
	state    WhatsAppLinkState
	link     *whatsAppRunningLink
	accounts map[string]*whatsappAccountState
	wg       sync.WaitGroup
}

// whatsAppRunningLink is one in-flight link attempt (Bun RunningLink).
// All fields are guarded by WhatsAppEngine.mu.
type whatsAppRunningLink struct {
	storeID       string
	key           []byte
	ownNumber     bool
	session       WhatsAppLinkSession
	timer         *time.Timer
	finishing     bool
	codeRequested bool
	// boundWorkspaceID is set at finish: after promotion the same
	// session events route to the account instead of the link.
	boundWorkspaceID string
}

// NewWhatsAppEngine builds an engine over the seams in opts. parent
// is the engine lifetime context (daemon ctx); nil uses Background.
// Turns and link work run on a child of parent, cancelled by
// Shutdown.
func NewWhatsAppEngine(parent context.Context, opts WhatsAppEngineOptions) *WhatsAppEngine {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	timeout := opts.LinkTimeout
	if timeout <= 0 {
		timeout = whatsappLinkTimeoutDefault
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &WhatsAppEngine{
		transport:    opts.Transport,
		credentials:  opts.Credentials,
		threads:      opts.Threads,
		turnRunner:   opts.TurnRunner,
		turnToThread: opts.TurnRunnerToThread,
		files:        opts.Files,
		logf:         opts.Logf,
		nowFn:        nowFn,
		linkTimeout:  timeout,
		ctx:          ctx,
		cancel:       cancel,
		state:        WhatsAppLinkState{Status: "idle"},
		accounts:     map[string]*whatsappAccountState{},
	}
}

func (e *WhatsAppEngine) now() time.Time { return e.nowFn() }

func (e *WhatsAppEngine) logf2(format string, args ...any) {
	if e.logf != nil {
		e.logf(format, args...)
	}
}

// Shutdown stops the running link and every linked session, cancels
// the engine context and waits for in-flight turns. Idempotent.
func (e *WhatsAppEngine) Shutdown(ctx context.Context) error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	link := e.link
	e.link = nil
	var sessions []WhatsAppLinkSession
	for _, acc := range e.accounts {
		if acc.session != nil {
			sessions = append(sessions, acc.session)
		}
	}
	e.mu.Unlock()

	if link != nil {
		stopWhatsAppLinkTimer(link)
	}
	e.cancel()
	for _, session := range sessions {
		_ = session.Stop(ctx)
	}
	if link != nil && link.session != nil {
		_ = link.session.Stop(ctx)
	}
	done := make(chan struct{})
	go func() {
		e.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// LinkStart begins a link attempt (Bun WhatsAppConnect.startLink):
// cancels any running attempt, opens a fresh pairing session and
// returns the immediate state (waiting; the QR/code arrives through
// LinkState as the session emits it). Method is "qr" or "code"
// (code requires phoneNumber for the pairing-code request). With no
// transport wired it answers the honest unsupported error and the
// state stays idle, like WhatsAppService.LinkStart today.
func (e *WhatsAppEngine) LinkStart(ctx context.Context, method, phoneNumber string, ownNumber bool) (WhatsAppLinkState, error) {
	if method != "qr" && method != "code" {
		return WhatsAppLinkState{}, errInvalid("method must be qr or code")
	}
	if e.transport == nil {
		return WhatsAppLinkState{}, errUnsupported("whatsapp link is not available on this host (no whatsapp runtime)")
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return WhatsAppLinkState{}, errUnsupported("whatsapp engine is shut down")
	}
	e.mu.Unlock()

	// A start cancels the previous attempt (Bun cancelLink first).
	e.endRunningLink(true)

	storeID := "link-" + whatsappRandomHex(16)
	key := make([]byte, whatsappLinkStoreKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return WhatsAppLinkState{}, errHost("whatsapp link failed: " + err.Error())
	}
	link := &whatsAppRunningLink{storeID: storeID, key: key, ownNumber: ownNumber}
	events := WhatsAppSessionEvents{
		OnQR: func(qr string) {
			e.onLinkQR(link, method, phoneNumber, qr)
		},
		OnState: func(state WhatsAppConnState) {
			e.onLinkState(link, state)
		},
		OnMessage: func(msg WhatsAppInboundMessage) {
			// While linking, pairing sessions deliver nothing
			// (Bun drops upserts while pairing && !linked);
			// after promotion the same closure routes to the
			// account ingress.
			e.mu.Lock()
			bound := link.boundWorkspaceID
			e.mu.Unlock()
			if bound != "" {
				e.onSessionMessage(link, msg)
			}
		},
	}
	session, err := e.transport.Open(ctx, storeID, key, true, events)
	if err != nil {
		e.mu.Lock()
		e.state = WhatsAppLinkState{Status: "failed", Error: whatsappLinkErrPtr("unavailable")}
		e.mu.Unlock()
		return e.LinkState(), nil
	}
	link.session = session
	link.timer = time.AfterFunc(e.linkTimeout, func() {
		e.dispatchWhatsApp(func() { e.failLink(link, "timeout") })
	})

	e.mu.Lock()
	e.link = link
	e.state = WhatsAppLinkState{Status: "waiting"}
	e.mu.Unlock()

	if err := session.Start(ctx, method == "code"); err != nil {
		e.logf2("connectors: whatsapp link session start failed: %v", err)
		e.dispatchWhatsApp(func() { e.failLink(link, "unavailable") })
	}
	return e.LinkState(), nil
}

// LinkState returns the current link state shape (Bun linkState: the
// last state sticks — linked after a finish until the next start or
// cancel).
func (e *WhatsAppEngine) LinkState() WhatsAppLinkState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state
}

// LinkCancel cancels a running attempt (Bun cancelLink): stops and
// deletes the pairing session and returns the state to idle. A
// finishing or finished link is untouched (the linked state sticks).
func (e *WhatsAppEngine) LinkCancel() {
	e.endRunningLink(true)
	e.mu.Lock()
	if e.link == nil {
		e.state = WhatsAppLinkState{Status: "idle"}
	}
	e.mu.Unlock()
}

// endRunningLink ends the running attempt if any (Bun #end): clears
// the timer and, when discard is set, stops the session and deletes
// its store. A finishing link is left alone.
func (e *WhatsAppEngine) endRunningLink(discard bool) {
	e.mu.Lock()
	link := e.link
	if link == nil || link.finishing {
		e.mu.Unlock()
		return
	}
	e.link = nil
	e.mu.Unlock()
	stopWhatsAppLinkTimer(link)
	if !discard || link.session == nil {
		return
	}
	_ = link.session.Stop(e.ctx)
	if e.transport != nil {
		if err := e.transport.DeleteStore(link.storeID); err != nil {
			e.logf2("connectors: whatsapp link store delete for %s failed: %v", link.storeID, err)
		}
	}
}

func stopWhatsAppLinkTimer(link *whatsAppRunningLink) {
	if link != nil && link.timer != nil {
		link.timer.Stop()
	}
}

// onLinkQR records a QR (or, in code mode, requests the pairing code
// once). Generation-guarded like Bun: events of a replaced link are
// dropped.
func (e *WhatsAppEngine) onLinkQR(link *whatsAppRunningLink, method, phoneNumber, qr string) {
	e.mu.Lock()
	if e.closed || e.link != link || link.finishing {
		e.mu.Unlock()
		return
	}
	if method == "qr" {
		if utf16Len(qr) <= 1024 {
			e.state.QR = &qr
		}
		e.mu.Unlock()
		return
	}
	// Code mode: request the code once, on the first QR.
	if link.codeRequested || phoneNumber == "" {
		e.mu.Unlock()
		return
	}
	link.codeRequested = true
	session := link.session
	e.mu.Unlock()
	if session == nil {
		return
	}
	e.dispatchWhatsApp(func() {
		code, err := session.RequestPairingCode(e.ctx, phoneNumber)
		if err != nil {
			e.logf2("connectors: whatsapp pairing code request failed: %v", err)
			e.failLink(link, "refused")
			return
		}
		cleaned := whatsappLinkCodeClean(code)
		e.mu.Lock()
		if e.link == link && !link.finishing && utf16Len(cleaned) <= 16 {
			e.state.Code = &cleaned
		}
		e.mu.Unlock()
	})
}

// onLinkState routes session states during linking (Bun onState in
// startLink) and, after promotion, connection-state updates.
func (e *WhatsAppEngine) onLinkState(link *whatsAppRunningLink, state WhatsAppConnState) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	if link != nil && e.link == link {
		// Still linking.
		switch {
		case state == WhatsAppConnOpen && link.session != nil:
			e.mu.Unlock()
			identityNumber, lid, name, ok := link.session.Identity()
			_ = lid
			if !ok || identityNumber == "" {
				e.dispatchWhatsApp(func() { e.failLink(link, "refused") })
				return
			}
			e.dispatchWhatsApp(func() { e.finishLink(link, identityNumber, name) })
		case state == WhatsAppConnLoggedOut || state == WhatsAppConnReplaced:
			e.mu.Unlock()
			e.dispatchWhatsApp(func() { e.failLink(link, "refused") })
		case state == WhatsAppConnUnreachable:
			e.mu.Unlock()
			e.dispatchWhatsApp(func() { e.failLink(link, "unavailable") })
		case state == WhatsAppConnStopped && !link.finishing:
			e.mu.Unlock()
			e.dispatchWhatsApp(func() { e.failLink(link, "timeout") })
		default:
			e.mu.Unlock()
		}
		return
	}
	if link != nil && link.boundWorkspaceID != "" {
		// Promoted session: connection-state tracking.
		if mapped := whatsappMappedConnState(state); mapped != "" {
			if acc := e.accounts[link.boundWorkspaceID]; acc != nil {
				acc.connState = mapped
			}
		}
	}
	e.mu.Unlock()
}

// failLink fails a running link (Bun #fail): end with discard and
// the failed state.
func (e *WhatsAppEngine) failLink(link *whatsAppRunningLink, errKind string) {
	e.mu.Lock()
	if e.closed || e.link != link {
		e.mu.Unlock()
		return
	}
	e.link = nil
	e.mu.Unlock()
	stopWhatsAppLinkTimer(link)
	if link.session != nil {
		_ = link.session.Stop(e.ctx)
	}
	if e.transport != nil {
		if err := e.transport.DeleteStore(link.storeID); err != nil {
			e.logf2("connectors: whatsapp link store delete for %s failed: %v", link.storeID, err)
		}
	}
	e.mu.Lock()
	e.state = WhatsAppLinkState{Status: "failed", Error: whatsappLinkErrPtr(errKind)}
	e.mu.Unlock()
}

// finishLink completes a successful link (Bun #finish): seal the
// credentials, promote the session to the account, delete the
// previous store of the same number, flip the state to linked and
// send the welcome text to the own chat.
func (e *WhatsAppEngine) finishLink(link *whatsAppRunningLink, number, name string) {
	e.mu.Lock()
	if e.closed || e.link != link || link.finishing {
		e.mu.Unlock()
		return
	}
	link.finishing = true
	linkOwn := link.ownNumber
	prev := e.accounts[number]
	var prevStoreID string
	var prevSession WhatsAppLinkSession
	var earlier map[string]string
	if prev != nil {
		prevStoreID = prev.storeID
		prevSession = prev.session
	}
	e.mu.Unlock()
	if e.credentials != nil {
		if values, err := e.credentials.LoadCredentials(e.ctx); err == nil {
			earlier = values[messagingConnectionID(Platform("whatsapp"), number)]
		} else {
			e.logf2("connectors: whatsapp credentials load for finish failed: %v", err)
		}
	}

	workspaceName := whatsappWorkspaceName(number, name)
	values := map[string]string{
		"whatsappStoreKey": base64.StdEncoding.EncodeToString(link.key),
		"storeId":          link.storeID,
		"ownNumber":        whatsappBoolString(linkOwn),
		"workspaceId":      number,
	}
	if earlier["workingMessage"] == "0" {
		values["workingMessage"] = "0"
	}
	if earlier["statusReactions"] == "0" {
		values["statusReactions"] = "0"
	}
	if e.credentials != nil {
		if err := e.credentials.SaveCredentials(e.ctx, messagingConnectionID(Platform("whatsapp"), number), values); err != nil {
			// Bun onError: stop, delete store, fail unavailable.
			e.logf2("connectors: whatsapp credential seal for link failed: %v", err)
			if link.session != nil {
				_ = link.session.Stop(e.ctx)
			}
			if e.transport != nil {
				_ = e.transport.DeleteStore(link.storeID)
			}
			e.mu.Lock()
			if e.link == link {
				e.link = nil
			}
			e.state = WhatsAppLinkState{Status: "failed", Error: whatsappLinkErrPtr("unavailable")}
			e.mu.Unlock()
			return
		}
	}

	e.mu.Lock()
	acc := prev
	if acc == nil {
		acc = &whatsappAccountState{
			allowedSenders: []WhatsAppSender{},
			readOnly:       map[string]bool{},
			everyMessage:   map[string]bool{},
			seen:           map[string]struct{}{},
		}
		e.accounts[number] = acc
	}
	acc.workspaceID = number
	acc.workspaceName = workspaceName
	acc.ownNumber = linkOwn
	acc.enabled = true
	acc.connState = "connected"
	acc.session = link.session
	acc.storeID = link.storeID
	acc.storeKey = append([]byte(nil), link.key...)
	link.boundWorkspaceID = number
	if e.link == link {
		e.link = nil
		e.state = WhatsAppLinkState{Status: "linked", WorkspaceID: &number}
	}
	e.mu.Unlock()
	stopWhatsAppLinkTimer(link)

	// The previous store of the same number goes away (Bun:
	// runtime.delete(previous) after a successful finish).
	if prevStoreID != "" && prevStoreID != link.storeID {
		if prevSession != nil {
			_ = prevSession.Stop(e.ctx)
		}
		if e.transport != nil {
			if err := e.transport.DeleteStore(prevStoreID); err != nil {
				e.logf2("connectors: whatsapp previous store delete failed: %v", err)
			}
		}
	}

	// NOTE: the session Events closures still point at the link
	// record; onLinkState/onSessionMessage route through
	// boundWorkspaceID from here on.
	e.dispatchWhatsApp(func() {
		welcome := whatsappWelcomeDedicatedText
		if linkOwn {
			welcome = whatsappWelcomeOwnText
		}
		if link.session != nil {
			if _, err := link.session.SendText(e.ctx, whatsappUserJID(number), welcome, WhatsAppSendOptions{}); err != nil && e.logf != nil {
				e.logf("connectors: whatsapp welcome send failed: %v", err)
			}
		}
	})
}

func whatsappLinkErrPtr(kind string) *string { return &kind }

func whatsappBoolString(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// dispatchWhatsApp runs work on a tracked goroutine (Bun
// hooks.dispatch): the engine context cancels it at Shutdown and
// the WaitGroup lets Shutdown (and tests) drain it.
func (e *WhatsAppEngine) dispatchWhatsApp(work func()) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.wg.Add(1)
	e.mu.Unlock()
	go func() {
		defer e.wg.Done()
		work()
	}()
}

// Load restores linked accounts from the credential store (Bun
// #startConnection at boot): every record with a store key, store
// id and workspace id reopens its session (pairing=false) and
// starts it; the session replays its state through OnState. Records
// that do not decode are skipped and the first such failure is
// returned after the readable ones are applied, like Registry.Load.
// With no transport or no credential store this is a no-op.
func (e *WhatsAppEngine) Load(ctx context.Context) error {
	if e.transport == nil || e.credentials == nil {
		return nil
	}
	stored, err := e.credentials.LoadCredentials(ctx)
	if err != nil {
		return err
	}
	var firstErr error
	for _, values := range stored {
		keyB64, storeID, workspaceID := values["whatsappStoreKey"], values["storeId"], values["workspaceId"]
		if keyB64 == "" || storeID == "" || workspaceID == "" {
			continue
		}
		key, derr := base64.StdEncoding.DecodeString(keyB64)
		if derr != nil || len(key) == 0 {
			if firstErr == nil {
				firstErr = derr
			}
			continue
		}
		link := &whatsAppRunningLink{storeID: storeID, key: key, boundWorkspaceID: workspaceID}
		events := WhatsAppSessionEvents{
			OnState: func(state WhatsAppConnState) {
				e.onLinkState(link, state)
			},
			OnMessage: func(msg WhatsAppInboundMessage) {
				e.onSessionMessage(link, msg)
			},
		}
		session, oerr := e.transport.Open(ctx, storeID, key, false, events)
		if oerr != nil {
			e.logf2("connectors: whatsapp restore open for %s failed: %v", storeID, oerr)
			if firstErr == nil {
				firstErr = oerr
			}
			continue
		}
		link.session = session
		acc := &whatsappAccountState{
			workspaceID:     workspaceID,
			workspaceName:   values["workspaceName"],
			ownNumber:       values["ownNumber"] != "0",
			enabled:         true,
			connState:       "connecting",
			session:         session,
			storeID:         storeID,
			storeKey:        append([]byte(nil), key...),
			allowedSenders:  []WhatsAppSender{},
			pendingRequests: []WhatsAppPairingRequest{},
			readOnly:        map[string]bool{},
			everyMessage:    map[string]bool{},
			seen:            map[string]struct{}{},
		}
		e.mu.Lock()
		e.accounts[workspaceID] = acc
		e.mu.Unlock()
		if serr := session.Start(ctx, false); serr != nil && firstErr == nil {
			e.logf2("connectors: whatsapp restore start for %s failed: %v", storeID, serr)
			firstErr = serr
		}
	}
	return firstErr
}

// Overview returns the whatsapp-connector-v1 overview over the
// linked accounts (Bun whatsappOverview: connections + accounts).
func (e *WhatsAppEngine) Overview() WhatsAppOverview {
	e.mu.Lock()
	defer e.mu.Unlock()
	connections := []MessagingConnection{}
	accounts := []WhatsAppAccount{}
	ids := make([]string, 0, len(e.accounts))
	for id := range e.accounts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		acc := e.accounts[id]
		state := acc.connState
		if state == "" {
			state = "disconnected"
		}
		var orchestrator *string
		if acc.orchestratorID != "" {
			orchestrator = &acc.orchestratorID
		}
		botUserID := acc.workspaceID
		connections = append(connections, MessagingConnection{
			WorkspaceID:         acc.workspaceID,
			Platform:            Platform("whatsapp"),
			Enabled:             acc.enabled,
			State:               state,
			WorkspaceName:       acc.workspaceName,
			BotUserID:           &botUserID,
			MissingScopes:       []string{},
			Credentials:         "saved",
			OrchestratorAgentID: orchestrator,
		})
		senders := append([]WhatsAppSender{}, acc.allowedSenders...)
		pending := e.livePendingRequestsLocked(acc)
		accounts = append(accounts, WhatsAppAccount{
			WorkspaceID:     acc.workspaceID,
			OwnNumber:       acc.ownNumber,
			AllowedSenders:  senders,
			PendingRequests: pending,
		})
	}
	return WhatsAppOverview{Connections: connections, Accounts: accounts}
}

// Disconnect unlinks a number (Bun disconnectWhatsAppNumber):
// logout, stop, delete the session store, clear the sealed
// credentials, drop pending requests. The credential delete is the
// abort point: a store failure answers 500 and keeps the account
// (with its session already stopped), like Registry.Disconnect.
func (e *WhatsAppEngine) Disconnect(ctx context.Context, workspaceID string) error {
	e.mu.Lock()
	acc, ok := e.accounts[workspaceID]
	var session WhatsAppLinkSession
	var storeID string
	if ok {
		session, storeID = acc.session, acc.storeID
	}
	e.mu.Unlock()
	if !ok {
		return errNotFound("whatsapp workspace not found")
	}
	if session != nil {
		if err := session.Logout(ctx); err != nil && e.logf != nil {
			e.logf("connectors: whatsapp logout for ws=%s failed: %v", workspaceID, err)
		}
		_ = session.Stop(ctx)
	}
	if storeID != "" && e.transport != nil {
		if err := e.transport.DeleteStore(storeID); err != nil && e.logf != nil {
			e.logf("connectors: whatsapp store delete for ws=%s failed: %v", workspaceID, err)
		}
	}
	if e.credentials != nil {
		if err := e.credentials.DeleteCredentials(ctx, messagingConnectionID(Platform("whatsapp"), workspaceID)); err != nil {
			return errHost("messaging credential store failed: " + err.Error())
		}
	}
	e.mu.Lock()
	delete(e.accounts, workspaceID)
	e.mu.Unlock()
	return nil
}

// Reconnect re-dials a linked session (Bun transport.reconnect).
func (e *WhatsAppEngine) Reconnect(ctx context.Context, workspaceID string) error {
	e.mu.Lock()
	acc, ok := e.accounts[workspaceID]
	var session WhatsAppLinkSession
	if ok {
		session = acc.session
	}
	e.mu.Unlock()
	if !ok {
		return errNotFound("whatsapp workspace not found")
	}
	if session == nil {
		return errUnsupported(whatsappNotConnectedText)
	}
	return session.Reconnect(ctx)
}

// SetEnabled flips an account's enabled flag. Unknown workspaces
// answer 404. A disabled account drops ingress and refuses sends.
func (e *WhatsAppEngine) SetEnabled(workspaceID string, enabled bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	acc, ok := e.accounts[workspaceID]
	if !ok {
		return errNotFound("whatsapp workspace not found")
	}
	acc.enabled = enabled
	return nil
}

// SetOrchestrator assigns the agent answering a linked number (Bun
// connection orchestratorAgentId). Memory-only here (see the file
// header); the coordinator persists it with the connections row.
func (e *WhatsAppEngine) SetOrchestrator(workspaceID, agentID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	acc, ok := e.accounts[workspaceID]
	if !ok {
		return errNotFound("whatsapp workspace not found")
	}
	acc.orchestratorID = agentID
	return nil
}

// OrchestratorAgent returns the agent answering a linked number, or
// "" when none is assigned / the account is unknown.
func (e *WhatsAppEngine) OrchestratorAgent(workspaceID string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if acc, ok := e.accounts[workspaceID]; ok {
		return acc.orchestratorID
	}
	return ""
}

// AddSender allows a sender on an account (Bun addSender →
// #allowSender with the typed-number canonicalization). The cap is
// the Bun 200 limit.
func (e *WhatsAppEngine) AddSender(ctx context.Context, workspaceID string, sender WhatsAppSender) error {
	if sender.Kind != "contact" && sender.Kind != "group" {
		return errInvalid("sender kind must be contact or group")
	}
	e.mu.Lock()
	acc, ok := e.accounts[workspaceID]
	e.mu.Unlock()
	if !ok {
		return errNotFound("whatsapp workspace not found")
	}
	id := sender.ID
	if sender.Kind == "contact" {
		canonical, err := e.canonicalContact(ctx, acc, id, true)
		if err != nil {
			return err
		}
		id = canonical
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	sender.ID = id
	for i, existing := range acc.allowedSenders {
		if existing.ID == id && existing.Kind == sender.Kind {
			acc.allowedSenders[i] = sender
			return nil
		}
	}
	if len(acc.allowedSenders) >= whatsappMaxSenders {
		return errInvalid(whatsappTooManySendersText)
	}
	acc.allowedSenders = append(acc.allowedSenders, sender)
	return nil
}

// RemoveSender drops an allowed sender (and its readOnly /
// everyMessage flags).
func (e *WhatsAppEngine) RemoveSender(workspaceID, senderID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	acc, ok := e.accounts[workspaceID]
	if !ok {
		return errNotFound("whatsapp workspace not found")
	}
	for i, sender := range acc.allowedSenders {
		if sender.ID == senderID {
			acc.allowedSenders = append(acc.allowedSenders[:i], acc.allowedSenders[i+1:]...)
			delete(acc.readOnly, senderID)
			delete(acc.everyMessage, senderID)
			return nil
		}
	}
	return errNotFound("whatsapp sender not found")
}

// AnswerRequest approves or denies a pending pairing request (Bun
// answerRequest): an approval allows the sender and tells them so.
func (e *WhatsAppEngine) AnswerRequest(ctx context.Context, workspaceID, code string, approve bool) error {
	e.mu.Lock()
	acc, ok := e.accounts[workspaceID]
	if !ok {
		e.mu.Unlock()
		return errNotFound("whatsapp workspace not found")
	}
	e.livePendingRequestsLocked(acc)
	// Copy the request out before removing it: the removal shifts
	// the backing array, so a pointer into it would alias the next
	// request.
	var found WhatsAppPairingRequest
	foundOK := false
	for i := range acc.pendingRequests {
		if acc.pendingRequests[i].Code == code {
			found = acc.pendingRequests[i]
			foundOK = true
			acc.pendingRequests = append(acc.pendingRequests[:i], acc.pendingRequests[i+1:]...)
			break
		}
	}
	e.mu.Unlock()
	if !foundOK {
		return errNotFound(whatsappRequestEndedText)
	}
	if !approve {
		return nil
	}
	sender := WhatsAppSender{ID: found.SenderID, Kind: "contact", Name: found.Name}
	if err := e.allowUntypedSender(ctx, acc, sender); err != nil {
		return err
	}
	if acc.session != nil {
		to := whatsappUserJID(found.SenderID)
		e.dispatchWhatsApp(func() {
			if _, err := acc.session.SendText(e.ctx, to, whatsappPairingApprovedText, WhatsAppSendOptions{}); err != nil && e.logf != nil {
				e.logf("connectors: whatsapp pairing-approved send failed: %v", err)
			}
		})
	}
	return nil
}

// SetOwnNumber marks an account as the user's own number (Bun
// setOwnNumber: sealed as "1"/"0"; turning it on clears pending
// pairing requests).
func (e *WhatsAppEngine) SetOwnNumber(ctx context.Context, workspaceID string, ownNumber bool) error {
	e.mu.Lock()
	acc, ok := e.accounts[workspaceID]
	if !ok {
		e.mu.Unlock()
		return errNotFound("whatsapp workspace not found")
	}
	acc.ownNumber = ownNumber
	if ownNumber {
		acc.pendingRequests = []WhatsAppPairingRequest{}
	}
	e.mu.Unlock()
	if e.credentials != nil {
		values := e.credentialValues(workspaceID)
		if values != nil {
			values["ownNumber"] = whatsappBoolString(ownNumber)
			if err := e.credentials.SaveCredentials(ctx, messagingConnectionID(Platform("whatsapp"), workspaceID), values); err != nil {
				return errHost("messaging credential store failed: " + err.Error())
			}
		}
	}
	return nil
}

// SetSenderReadOnly flags a sender read-only (Bun
// setSenderReadOnly, whatsapp-read-only-v1's producer).
func (e *WhatsAppEngine) SetSenderReadOnly(workspaceID, senderID string, readOnly bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	acc, ok := e.accounts[workspaceID]
	if !ok {
		return errNotFound("whatsapp workspace not found")
	}
	for _, sender := range acc.allowedSenders {
		if sender.ID == senderID {
			if readOnly {
				acc.readOnly[senderID] = true
			} else {
				delete(acc.readOnly, senderID)
			}
			return nil
		}
	}
	return errNotFound(whatsappSenderNotFoundText)
}

// SetGroupEveryMessage flags a group to answer every message (Bun
// setGroupEveryMessage, whatsapp-every-message-v1's producer).
func (e *WhatsAppEngine) SetGroupEveryMessage(workspaceID, groupID string, every bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	acc, ok := e.accounts[workspaceID]
	if !ok {
		return errNotFound("whatsapp workspace not found")
	}
	for _, sender := range acc.allowedSenders {
		if sender.ID == groupID && sender.Kind == "group" {
			if every {
				acc.everyMessage[groupID] = true
			} else {
				delete(acc.everyMessage, groupID)
			}
			return nil
		}
	}
	return errNotFound(whatsappSenderNotFoundText)
}

// allowUntypedSender adds a sender learned from an approved pairing
// request (Bun #allowSender with typed=false: canonicalize through
// the registered forms when the session can).
func (e *WhatsAppEngine) allowUntypedSender(ctx context.Context, acc *whatsappAccountState, sender WhatsAppSender) error {
	id := sender.ID
	if sender.Kind == "contact" {
		canonical, err := e.canonicalContact(ctx, acc, id, false)
		if err != nil {
			return err
		}
		id = canonical
	}
	sender.ID = id
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, existing := range acc.allowedSenders {
		if existing.ID == id && existing.Kind == sender.Kind {
			acc.allowedSenders[i] = sender
			return nil
		}
	}
	if len(acc.allowedSenders) >= whatsappMaxSenders {
		return errInvalid(whatsappTooManySendersText)
	}
	acc.allowedSenders = append(acc.allowedSenders, sender)
	return nil
}

// canonicalContact resolves the stored form of a contact number
// (Bun #registeredNumber): a typed number without a country code
// fails; with a session that can register-check, the matching form
// wins and a typed number that does not exist fails; anything else
// keeps the typed form (timeout/failure degrade, like Bun).
func (e *WhatsAppEngine) canonicalContact(ctx context.Context, acc *whatsappAccountState, number string, typed bool) (string, error) {
	if typed && whatsappLacksCountryCode(number) {
		return "", errInvalid(whatsappNumberNotFoundText)
	}
	forms := whatsappNumberForms(number)
	var session WhatsAppLinkSession
	e.mu.Lock()
	if current, ok := e.accounts[acc.workspaceID]; ok {
		session = current.session
	}
	e.mu.Unlock()
	registry, canRegister := session.(WhatsAppNumberRegistry)
	if !canRegister || (!typed && len(forms) == 1) {
		return number, nil
	}
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	found, err := registry.RegisteredNumbers(checkCtx, forms)
	cancel()
	if err != nil {
		return number, nil
	}
	for _, form := range forms {
		for _, jidUser := range found {
			if whatsappUserJID(form) == whatsappUserJID(jidUser) || form == jidUser {
				return form, nil
			}
		}
	}
	if typed && len(found) == 0 {
		return "", errInvalid(whatsappNumberNotFoundText)
	}
	return number, nil
}

// credentialValues returns the sealed record of an account rebuilt
// from its in-memory state plus any preserved "0" preference flags,
// or nil when no credential store is wired. Callers hold no lock.
func (e *WhatsAppEngine) credentialValues(workspaceID string) map[string]string {
	if e.credentials == nil {
		return nil
	}
	e.mu.Lock()
	acc, ok := e.accounts[workspaceID]
	e.mu.Unlock()
	if !ok {
		return nil
	}
	values := map[string]string{
		"whatsappStoreKey": base64.StdEncoding.EncodeToString(acc.storeKey),
		"storeId":          acc.storeID,
		"ownNumber":        whatsappBoolString(acc.ownNumber),
		"workspaceId":      workspaceID,
	}
	if loaded, err := e.credentials.LoadCredentials(e.ctx); err == nil {
		existing := loaded[messagingConnectionID(Platform("whatsapp"), workspaceID)]
		for _, k := range []string{"workingMessage", "statusReactions"} {
			if existing[k] == "0" {
				values[k] = "0"
			}
		}
	}
	return values
}

// livePendingRequestsLocked prunes expired pairing requests and
// returns the live ones (Bun WhatsAppPairingRequests.list). Call
// with e.mu held.
func (e *WhatsAppEngine) livePendingRequestsLocked(acc *whatsappAccountState) []WhatsAppPairingRequest {
	now := e.now()
	live := acc.pendingRequests[:0]
	for _, req := range acc.pendingRequests {
		if expires, err := time.Parse(time.RFC3339Nano, req.ExpiresAt); err == nil && expires.After(now) {
			live = append(live, req)
		}
	}
	acc.pendingRequests = live
	out := append([]WhatsAppPairingRequest{}, live...)
	return out
}

// requestPairing mints (or reuses) the pairing request of a sender
// (Bun WhatsAppPairingRequests.request): one live request per
// sender, at most 3 live per number. created reports a fresh mint
// (a reuse answers created=false and the transport stays silent).
// It returns a nil request when the cap is hit (Bun answers null
// and the transport sends nothing). Call with e.mu held; the
// returned request points into the account slice, so copy its
// fields before unlocking.
func (e *WhatsAppEngine) requestPairing(acc *whatsappAccountState, senderID, name string) (req *WhatsAppPairingRequest, created bool) {
	live := e.livePendingRequestsLocked(acc)
	for i := range live {
		if live[i].SenderID == senderID {
			return &live[i], false
		}
	}
	if len(live) >= whatsappMaxPendingRequests {
		return nil, false
	}
	code, err := whatsappNewPairingCode()
	if err != nil {
		e.logf2("connectors: whatsapp pairing code mint failed: %v", err)
		return nil, false
	}
	if name = truncateUTF16(strings.TrimSpace(name), 256); name == "" {
		name = senderID
	}
	minted := WhatsAppPairingRequest{
		Code:      code,
		SenderID:  senderID,
		Name:      name,
		ExpiresAt: e.now().Add(whatsappPairingRequestTTL).UTC().Format(time.RFC3339Nano),
	}
	acc.pendingRequests = append(live, minted)
	return &acc.pendingRequests[len(acc.pendingRequests)-1], true
}

// whatsappNewPairingCode mints a 6-char pairing code from the Bun
// alphabet (crypto/rand, no modulo bias worth a sort import: a byte
// per char, rejected at the largest multiple).
func whatsappNewPairingCode() (string, error) {
	limit := 256 - 256%len(whatsappLinkCodeAlphabet)
	out := make([]byte, 0, 6)
	buf := make([]byte, 12)
	for len(out) < 6 {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if int(b) >= limit {
				continue
			}
			out = append(out, whatsappLinkCodeAlphabet[int(b)%len(whatsappLinkCodeAlphabet)])
			if len(out) == 6 {
				break
			}
		}
	}
	return string(out), nil
}

// whatsappRandomHex returns n random bytes as hex (store ids).
func whatsappRandomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failure is not recoverable here; a zero store
		// id still namespaces under "link-". Logged by callers via
		// the Open failure that follows on a broken host.
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(b)
}

// Bun user-facing texts (packages/i18n/src/messages/en, verbatim).
const (
	whatsappNotConnectedText     = "This WhatsApp number is not connected."
	whatsappTooManySendersText   = "A WhatsApp number can allow up to 200 contacts and groups."
	whatsappNumberNotFoundText   = "This number has no WhatsApp account. Type it with its country code, such as +44 7700 900123."
	whatsappSenderNotFoundText   = "This contact or group is not on the list now."
	whatsappRequestEndedText     = "This request ended. Ask the person to write again for a new code."
	whatsappPairingApprovedText  = "You can now send requests to this number."
	whatsappNoAgentText          = "No agent can answer here yet. Add the WhatsApp Orchestrator in OpenBot."
	whatsappWelcomeOwnText       = "👋 *OpenBot is connected*\n\nWrite here to ask your agents. The WhatsApp Orchestrator answers, or gives the work to the right agent.\n\nSend *stop* to stop a request."
	whatsappWelcomeDedicatedText = "👋 *OpenBot is connected*\n\nThe people you allow in OpenBot can now write to this number. A new person gets a code: approve it in OpenBot under Requests.\n\nSend *stop* to stop a request."
	whatsappPairingCodeTextFmt   = "This number answers only people that its owner allowed. Give the owner this code: %s"
)

// whatsappMappedConnState maps a session state to the Bun
// connection state (whatsapp-transport.ts STATES). "" means no
// dispatch (stopped), like Bun's null.
func whatsappMappedConnState(state WhatsAppConnState) string {
	switch state {
	case WhatsAppConnConnecting:
		return "connecting"
	case WhatsAppConnOpen:
		return "connected"
	case WhatsAppConnReconnecting, WhatsAppConnUnreachable:
		return "reconnecting"
	case WhatsAppConnFailing, WhatsAppConnReplaced:
		return "error"
	case WhatsAppConnLoggedOut:
		return "invalid_token"
	default:
		return ""
	}
}
