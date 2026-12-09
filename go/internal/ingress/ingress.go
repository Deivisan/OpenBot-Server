package ingress

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Deivisan/OpenBot-Server/go/internal/account"
)

// Ingress states, mirroring SignalIngressState in signal-ingress.ts
// (plus "unavailable", the pre-connect state).
const (
	StateUnavailable = "unavailable"
	StateSignedOut   = "signed_out"
	StateNoHost      = "no_host"
	StateConnecting  = "connecting"
	StateOnline      = "online"
)

// Ingress failures (SignalIngressFailure): "refused" when the Signal
// server refuses the connection, "certificate" on a TLS certificate
// failure.
const (
	FailureNone        = ""
	FailureRefused     = "refused"
	FailureCertificate = "certificate"
)

// Defaults mirroring signal-ingress.ts.
const (
	defaultBackoffBase   = 2 * time.Second
	defaultBackoffMax    = 5 * time.Minute
	defaultReadyTimeout  = 15 * time.Second
	defaultCallTimeout   = 20 * time.Second
	defaultReadyWait     = 10 * time.Second
	defaultPingInterval  = 30 * time.Second
	defaultPongTimeout   = 10 * time.Second
	defaultDialTimeout   = 10 * time.Second
	defaultHandshakeMax  = 256 * 1024
	onlineCloseSpreadMax = 14 * time.Second
)

// Account is the minimal account-client surface the ingress needs:
// sign-in state, host id, and the CentralAuth route issuers.
type Account interface {
	State() string
	HostID() string
	IssueTicket(ctx context.Context, failedSignalURL string) (signalURL, ticket string, err error)
	IssueTelegramRoute(ctx context.Context) (account.LinkedRoute, error)
}

// Delivery is one telegram update received on the ingress socket.
// Body is the raw update JSON; it is never logged.
type Delivery struct {
	ChatID   string
	BotID    string
	Body     []byte
	Linked   bool
	LinkCode string // /start code when the update carries one, else ""
	Title    string // chat title, or the chat id when the update has none
}

// Config configures one Ingress. Timeouts have Bun defaults; tests
// set them short.
type Config struct {
	Account Account
	Logf    func(format string, args ...any)

	// Dial, when non-nil, replaces the default gorilla dialer.
	Dial func(ctx context.Context, url string) (*websocket.Conn, error)

	BackoffBase  time.Duration
	BackoffMax   time.Duration
	ReadyTimeout time.Duration
	CallTimeout  time.Duration
	ReadyWait    time.Duration
	PingInterval time.Duration

	// CloseSpread caps the extra random spread added to the
	// reconnect delay after an online socket ends (Bun spreads
	// the reconnect to avoid a thundering herd). Zero means
	// onlineCloseSpreadMax; tests set it small so reconnects
	// stay fast and deterministic.
	CloseSpread time.Duration
}

// CallError is a Telegram Bot API failure returned by Call: the
// numeric error code from the relay (400, 403, 429, 503, ...), the
// server description, and the retry-after in seconds when the
// server sent one (Telegram 429 parameters.retry_after, flattened
// to retryAfter by the relay). It mirrors Bun TelegramCallError
// (errorCode, description, retryAfter — messaging-types.ts), whose
// code is telegram_<errorCode>. The error string carries the code
// so logs stay greppable without unwrapping. Callers that only
// need the code use errors.As; anything that is not a Telegram API
// failure (unknown method, bad params, send failure, timeout,
// socket ended) stays a plain error.
type CallError struct {
	Code        int
	Description string
	RetryAfter  int // seconds; 0 means the server sent none
}

func (e *CallError) Error() string {
	return fmt.Sprintf("ingress: telegram call failed (telegram_%d): %s", e.Code, e.Description)
}

type callResult struct {
	result json.RawMessage
	err    error
}

type routeRequest struct {
	id  string
	ids []string
}

// Ingress is the minimal Signal ingress socket for Telegram. It
// mirrors the Bun SignalIngress telegram paths: acquire/release
// holders, backoff reconnects, hello with the telegram route ticket,
// ready/capabilities, telegram-delivery, telegram-call and the
// late-route ingress-routes retry.
//
// The daemon holds one Acquire for the host lifetime; Acquire is the
// only entry that starts the run loop and Release/Stop are the only
// entries that end it.
type Ingress struct {
	cfg  Config
	logf func(format string, args ...any)

	mu           sync.Mutex
	state        string
	failure      string
	capabilities map[string]bool
	holders      int
	disposing    bool
	runDone      chan struct{}
	stopCh       chan struct{}
	runCtx       context.Context
	runCancel    context.CancelFunc
	stateCh      chan struct{}
	backoff      time.Duration
	wasOnline    bool

	conn            *websocket.Conn
	sendMu          sync.Mutex
	linkedChats     map[string]bool
	telegramMissing bool
	pendingCalls    map[string]chan callResult
	routeReq        *routeRequest
	routeRetry      bool
	failedSignal    string

	// signalURL is the Signal URL from the last successful ticket
	// issue; DownloadTelegramFile derives its HTTP origin from it.
	// Empty until the ingress first connects.
	signalURL string

	// OnDelivery receives every telegram-delivery update, in read
	// order, synchronously in the read loop. The handler must not
	// block: the socket stalls while it runs.
	OnDelivery func(Delivery)
}

func (in *Ingress) logfOrDefault(format string, args ...any) {
	if in.logf != nil {
		in.logf(format, args...)
	}
}

// New builds an Ingress. It does not connect; call Acquire.
func New(cfg Config) *Ingress {
	if cfg.BackoffBase == 0 {
		cfg.BackoffBase = defaultBackoffBase
	}
	if cfg.BackoffMax == 0 {
		cfg.BackoffMax = defaultBackoffMax
	}
	if cfg.ReadyTimeout == 0 {
		cfg.ReadyTimeout = defaultReadyTimeout
	}
	if cfg.CallTimeout == 0 {
		cfg.CallTimeout = defaultCallTimeout
	}
	if cfg.ReadyWait == 0 {
		cfg.ReadyWait = defaultReadyWait
	}
	if cfg.PingInterval == 0 {
		cfg.PingInterval = defaultPingInterval
	}
	return &Ingress{
		cfg:          cfg,
		logf:         cfg.Logf,
		state:        StateUnavailable,
		capabilities: map[string]bool{},
		pendingCalls: map[string]chan callResult{},
		stateCh:      make(chan struct{}),
		stopCh:       make(chan struct{}),
	}
}

// Available mirrors telegram.available(): state "online" and the
// "telegram" capability present in the last ready.
func (in *Ingress) Available() bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.state == StateOnline && in.capabilities[telegramCapability]
}

// State returns the current ingress state.
func (in *Ingress) State() string {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.state
}

// Failure returns the last failure ("refused" | "certificate" | "").
func (in *Ingress) Failure() string {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.failure
}

// LinkedChats returns the chat ids the server has linked to this
// ingress (the route's chat list, plus chats linked by deliveries).
func (in *Ingress) LinkedChats() []string {
	in.mu.Lock()
	defer in.mu.Unlock()
	out := make([]string, 0, len(in.linkedChats))
	for id := range in.linkedChats {
		out = append(out, id)
	}
	return out
}

// Acquire takes one hold on the ingress. The first hold starts the
// run loop; the last Release closes the socket. It returns the
// release function.
func (in *Ingress) Acquire() func() {
	in.mu.Lock()
	in.holders++
	first := in.holders == 1 && !in.disposing
	if first {
		in.runDone = make(chan struct{})
		in.runCtx, in.runCancel = context.WithCancel(context.Background())
		go in.run()
	}
	in.mu.Unlock()
	return func() { in.Release() }
}

// Release drops one hold; the last hold closes the socket and stops
// the run loop.
func (in *Ingress) Release() {
	in.mu.Lock()
	if in.holders > 0 {
		in.holders--
	}
	last := in.holders == 0
	in.mu.Unlock()
	if last {
		in.Stop()
	}
}

// Stop closes the socket and stops the run loop. It is safe to call
// more than once. The ingress cannot be restarted after Stop.
func (in *Ingress) Stop() {
	in.mu.Lock()
	if in.disposing {
		in.mu.Unlock()
		return
	}
	in.disposing = true
	close(in.stopCh)
	cancel := in.runCancel
	in.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	in.closeConn()
	if in.runDone != nil {
		<-in.runDone
	}
}

func (in *Ingress) setStateLocked(state, failure string) {
	if in.state == state && in.failure == failure {
		return
	}
	in.state, in.failure = state, failure
	close(in.stateCh)
	in.stateCh = make(chan struct{})
}

// setState changes the ingress state and broadcasts the change to
// waiters (Call, Acquire).
func (in *Ingress) setState(state, failure string) {
	in.mu.Lock()
	in.setStateLocked(state, failure)
	in.mu.Unlock()
}

func (in *Ingress) closeConn() {
	in.mu.Lock()
	conn := in.conn
	in.conn = nil
	in.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

func (in *Ingress) send(data []byte) error {
	in.mu.Lock()
	conn := in.conn
	in.mu.Unlock()
	if conn == nil {
		return errors.New("ingress: not connected")
	}
	in.sendMu.Lock()
	defer in.sendMu.Unlock()
	return conn.WriteMessage(websocket.TextMessage, data)
}

// settleCalls fails every pending telegram-call with err. Called
// when the socket ends, mirroring #endTelegram.
func (in *Ingress) settleCalls(err error) {
	in.mu.Lock()
	pending := in.pendingCalls
	in.pendingCalls = map[string]chan callResult{}
	in.mu.Unlock()
	for _, ch := range pending {
		select {
		case ch <- callResult{err: err}:
		default:
		}
	}
}

// nextBackoff returns the next reconnect delay: the current backoff
// doubled (capped), with jitter base*(0.5+rand/2), mirroring the
// Bun backoff. The first attempt uses the base.
func (in *Ingress) nextBackoff() time.Duration {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.backoff == 0 {
		in.backoff = in.cfg.BackoffBase
	} else {
		in.backoff *= 2
		if in.backoff > in.cfg.BackoffMax {
			in.backoff = in.cfg.BackoffMax
		}
	}
	delay := time.Duration(float64(in.backoff) * (0.5 + rand.Float64()/2))
	if in.wasOnline {
		spread := in.cfg.CloseSpread
		if spread == 0 {
			spread = onlineCloseSpreadMax
		}
		delay += time.Duration(rand.Int63n(int64(spread)))
	}
	return delay
}

func (in *Ingress) resetBackoffLocked() {
	in.backoff = 0
}

// run is the reconnect loop: it opens the socket, runs the read loop
// until it ends, then backs off and retries while held.
func (in *Ingress) run() {
	defer func() {
		in.mu.Lock()
		in.setStateLocked(StateUnavailable, FailureNone)
		in.mu.Unlock()
		in.settleCalls(errors.New("ingress: socket ended"))
		close(in.runDone)
	}()
	for {
		in.mu.Lock()
		held := in.holders > 0
		disposing := in.disposing
		in.mu.Unlock()
		if disposing || !held {
			return
		}
		if in.open() {
			// open() runs the read loop to completion; the socket
			// ended, so back off before the next attempt.
			delay := in.nextBackoff()
			in.logfOrDefault("ingress: socket ended, reconnecting in %s", delay)
			if !in.sleepOrStop(delay) {
				return
			}
			continue
		}
		// open() declined to connect (signed out, no host, or a
		// failed ticket issue): back off and re-check.
		delay := in.nextBackoff()
		if !in.sleepOrStop(delay) {
			return
		}
	}
}

func (in *Ingress) sleepOrStop(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-in.stopCh:
		return false
	}
}

// open performs one connect attempt. It returns true when a socket
// was opened and its read loop ran (even if it ended immediately),
// and false when no socket was opened at all.
func (in *Ingress) open() bool {
	// Signed out or no host: wait, like the Bun ingress.
	if in.cfg.Account == nil || in.cfg.Account.State() != "signed_in" {
		in.setState(StateSignedOut, FailureNone)
		return false
	}
	hostID := in.cfg.Account.HostID()
	if hostID == "" {
		in.setState(StateNoHost, FailureNone)
		return false
	}
	in.setState(StateConnecting, FailureNone)

	ctx, cancel := context.WithTimeout(in.runCtx, defaultDialTimeout+defaultReadyTimeout)
	defer cancel()

	signalURL, ticket, err := in.cfg.Account.IssueTicket(ctx, in.failedSignalURL())
	if err != nil {
		in.logfOrDefault("ingress: issue ticket failed: %v", err)
		in.setState(StateUnavailable, FailureNone)
		return false
	}
	in.mu.Lock()
	in.signalURL = signalURL
	in.mu.Unlock()

	// Issue the telegram route before opening the socket, like the
	// Bun #issueOpening: a missing route does not block the socket
	// — the socket opens without it and the route is retried in
	// the background (#retryRoutes).
	var route *string
	in.mu.Lock()
	in.telegramMissing = false
	in.mu.Unlock()
	linked, err := in.cfg.Account.IssueTelegramRoute(ctx)
	if err != nil {
		in.logfOrDefault("ingress: issue telegram route failed, opening without it: %v", err)
		in.mu.Lock()
		in.telegramMissing = true
		in.mu.Unlock()
	} else {
		t := linked.Ticket
		route = &t
		in.mu.Lock()
		if len(linked.IDs) > 0 {
			in.linkedChats = map[string]bool{}
			for _, id := range linked.IDs {
				in.linkedChats[id] = true
			}
		}
		in.mu.Unlock()
	}

	conn, err := in.dial(ctx, signalURL)
	if err != nil {
		failure := FailureNone
		var certErr *x509.CertificateInvalidError
		var verifyErr *tls.CertificateVerificationError
		var hostErr *x509.HostnameError
		if errors.As(err, &certErr) || errors.As(err, &verifyErr) || errors.As(err, &hostErr) {
			failure = FailureCertificate
		}
		in.logfOrDefault("ingress: dial failed: %v", err)
		in.setState(StateUnavailable, failure)
		return false
	}

	in.mu.Lock()
	in.conn = conn
	in.mu.Unlock()

	if err := in.send(helloMessage(ticket, route)); err != nil {
		in.logfOrDefault("ingress: hello failed: %v", err)
		in.closeConn()
		in.setState(StateUnavailable, FailureNone)
		return true
	}

	in.readLoop(conn)
	in.closeConn()
	in.settleCalls(errors.New("ingress: socket ended"))
	in.mu.Lock()
	wasOnline := in.state == StateOnline
	in.wasOnline = wasOnline
	in.mu.Unlock()
	in.setState(StateUnavailable, FailureNone)
	return true
}

func (in *Ingress) failedSignalURL() string {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.failedSignal
}

func (in *Ingress) dial(ctx context.Context, url string) (*websocket.Conn, error) {
	if in.cfg.Dial != nil {
		return in.cfg.Dial(ctx, url)
	}
	dialer := &websocket.Dialer{HandshakeTimeout: defaultDialTimeout}
	conn, _, err := dialer.DialContext(ctx, url, nil)
	return conn, err
}

// readLoop reads server messages until the socket ends, the ready
// deadline fires, or the ingress stops. It owns the socket's read
// side; the caller owns the write side (send + ping).
func (in *Ingress) readLoop(conn *websocket.Conn) {
	conn.SetReadLimit(defaultHandshakeMax)
	_ = conn.SetReadDeadline(time.Now().Add(defaultPongTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(defaultPongTimeout))
	})

	// Ready deadline: the socket dies if no ready arrives in time,
	// mirroring the Bun READY_TIMEOUT_MS.
	readyTimer := time.AfterFunc(in.cfg.ReadyTimeout, func() {
		in.mu.Lock()
		online := in.state == StateOnline
		in.mu.Unlock()
		if !online {
			_ = conn.Close()
		}
	})
	defer readyTimer.Stop()

	pingStop := make(chan struct{})
	defer close(pingStop)
	go func() {
		ticker := time.NewTicker(in.cfg.PingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-pingStop:
				return
			case <-ticker.C:
				in.sendMu.Lock()
				err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(defaultPongTimeout))
				in.sendMu.Unlock()
				if err != nil {
					return
				}
			}
		}
	}()

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if err := in.handleMessage(data); err != nil {
			// Malformed known message: close with 1002, like Bun.
			_ = conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.ClosePolicyViolation, ""), time.Now().Add(time.Second))
			return
		}
	}
}

func (in *Ingress) handleMessage(data []byte) error {
	msg, err := decodeServerMessage(data)
	if err != nil {
		in.logfOrDefault("ingress: invalid server message, closing socket")
		return err
	}
	if msg == nil {
		return nil // unknown type: ignored
	}
	switch msg.Type {
	case "ready":
		in.mu.Lock()
		caps := map[string]bool{}
		for _, c := range msg.Capabilities {
			caps[c] = true
		}
		in.capabilities = caps
		in.setStateLocked(StateOnline, FailureNone)
		in.resetBackoffLocked()
		telegramMissing := in.telegramMissing
		hasTelegram := caps[telegramCapability]
		if telegramMissing && !hasTelegram {
			// The server has no Telegram at all: stop retrying the
			// route (Bun clears telegramMissing here).
			in.telegramMissing = false
			telegramMissing = false
		}
		in.mu.Unlock()
		if telegramMissing {
			in.scheduleRetryRoutes()
		}
		return nil
	case "telegram-delivery":
		in.mu.Lock()
		if msg.Linked && in.linkedChats != nil {
			in.linkedChats[msg.ChatID] = true
		}
		handler := in.OnDelivery
		in.mu.Unlock()
		update, ok := ParseTelegramUpdate(msg.Body)
		if !ok {
			return nil
		}
		code, title, _ := telegramLink(update)
		if handler != nil {
			handler(Delivery{
				ChatID:   msg.ChatID,
				BotID:    msg.BotID,
				Body:     msg.Body,
				Linked:   msg.Linked,
				LinkCode: code,
				Title:    title,
			})
		}
		return nil
	case "telegram-call-result":
		in.mu.Lock()
		ch, ok := in.pendingCalls[msg.RequestID]
		if ok {
			delete(in.pendingCalls, msg.RequestID)
		}
		in.mu.Unlock()
		if !ok {
			return nil
		}
		if msg.OK {
			ch <- callResult{result: msg.Result}
		} else {
			ch <- callResult{err: &CallError{Code: msg.ErrorCode, Description: msg.Description, RetryAfter: msg.RetryAfter}}
		}
		return nil
	case "ingress-routes-result":
		in.mu.Lock()
		req := in.routeReq
		in.routeReq = nil
		in.mu.Unlock()
		if req == nil || req.id != msg.RequestID {
			return nil
		}
		if msg.Status == "accepted" {
			in.mu.Lock()
			in.telegramMissing = false
			if len(req.ids) > 0 {
				if in.linkedChats == nil {
					in.linkedChats = map[string]bool{}
				}
				for _, id := range req.ids {
					in.linkedChats[id] = true
				}
			}
			in.mu.Unlock()
			return nil
		}
		// Refused: retry in the background.
		in.scheduleRetryRoutes()
		return nil
	case "ingress-resume":
		// No resume support: ignored by design (see doc.go).
		return nil
	case "error":
		in.logfOrDefault("ingress: server error %s: %s", msg.Code, msg.Msg)
		in.mu.Lock()
		if in.state != StateOnline {
			in.setStateLocked(StateUnavailable, FailureRefused)
		}
		in.mu.Unlock()
		return nil
	case "go-away":
		// The server closes the socket after withinMs; the read
		// loop ends and the reconnect loop re-issues everything.
		return nil
	default:
		return nil
	}
}

// scheduleRetryRoutes re-issues the telegram route in the
// background with backoff, mirroring #retryRoutes. When the server
// announced INGRESS_ROUTES_CAPABILITY the route is added with an
// ingress-routes message; otherwise the socket reconnects (the
// hello carries the fresh route).
func (in *Ingress) scheduleRetryRoutes() {
	in.mu.Lock()
	if in.routeRetry {
		in.mu.Unlock()
		return
	}
	in.routeRetry = true
	in.mu.Unlock()
	// nextBackoff locks in.mu itself: it must be computed after the
	// unlock above, or this goroutine deadlocks on the mutex (the
	// read loop would hold it forever and Stop would never return).
	delay := in.nextBackoff()
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-in.stopCh:
			in.mu.Lock()
			in.routeRetry = false
			in.mu.Unlock()
			return
		}
		in.mu.Lock()
		in.routeRetry = false
		in.mu.Unlock()
		in.addRoutes()
	}()
}

func (in *Ingress) addRoutes() {
	in.mu.Lock()
	online := in.state == StateOnline
	missing := in.telegramMissing
	hasRoutesCap := in.capabilities[ingressRoutesCapability]
	in.mu.Unlock()
	if !online || !missing {
		return
	}
	if !hasRoutesCap {
		// The server cannot add routes on a live socket: reconnect
		// so the hello carries the fresh route.
		in.closeConn()
		return
	}
	ctx, cancel := context.WithTimeout(in.runCtx, defaultDialTimeout)
	defer cancel()
	linked, err := in.cfg.Account.IssueTelegramRoute(ctx)
	if err != nil {
		in.logfOrDefault("ingress: retry telegram route failed: %v", err)
		in.scheduleRetryRoutes()
		return
	}
	reqID := newRequestID()
	in.mu.Lock()
	in.routeReq = &routeRequest{id: reqID, ids: linked.IDs}
	in.mu.Unlock()
	if err := in.send(ingressRoutesMessage(reqID, linked.Ticket)); err != nil {
		in.mu.Lock()
		in.routeReq = nil
		in.mu.Unlock()
		return
	}
}

// Call performs one Telegram Bot API call through the relay
// (ingress.telegram.call in Bun): it waits for the telegram
// capability (up to ReadyWait), sends a telegram-call and awaits
// the result (up to CallTimeout). The params are the Bot API
// parameters as a JSON object; an empty params means {}.
func (in *Ingress) Call(ctx context.Context, botID, method string, params json.RawMessage) (json.RawMessage, error) {
	if !validTelegramCallMethod(method) {
		return nil, errors.New("ingress: unknown telegram call method " + method)
	}
	if len(params) == 0 {
		params = json.RawMessage("{}")
	}
	if !json.Valid(params) {
		return nil, errors.New("ingress: telegram call params are not valid JSON")
	}
	if err := in.waitAvailable(ctx); err != nil {
		return nil, err
	}
	reqID := newRequestID()
	ch := make(chan callResult, 1)
	in.mu.Lock()
	in.pendingCalls[reqID] = ch
	in.mu.Unlock()
	if err := in.send(telegramCallMessage(reqID, botID, method, params)); err != nil {
		in.mu.Lock()
		delete(in.pendingCalls, reqID)
		in.mu.Unlock()
		return nil, errors.New("ingress: telegram call failed to send: " + err.Error())
	}
	timeout := time.NewTimer(in.cfg.CallTimeout)
	defer timeout.Stop()
	select {
	case res := <-ch:
		return res.result, res.err
	case <-timeout.C:
		in.mu.Lock()
		delete(in.pendingCalls, reqID)
		in.mu.Unlock()
		return nil, errors.New("ingress: telegram call timed out")
	case <-ctx.Done():
		in.mu.Lock()
		delete(in.pendingCalls, reqID)
		in.mu.Unlock()
		return nil, ctx.Err()
	}
}

// waitAvailable waits until the ingress is online with the telegram
// capability, mirroring #telegramReady: available returns at once,
// state online without the capability fails at once, otherwise it
// waits for a state change up to ReadyWait.
func (in *Ingress) waitAvailable(ctx context.Context) error {
	deadline := time.NewTimer(in.cfg.ReadyWait)
	defer deadline.Stop()
	for {
		in.mu.Lock()
		available := in.state == StateOnline && in.capabilities[telegramCapability]
		online := in.state == StateOnline
		ch := in.stateCh
		in.mu.Unlock()
		if available {
			return nil
		}
		if online {
			return errors.New("ingress: telegram not available")
		}
		select {
		case <-ch:
		case <-deadline.C:
			return errors.New("ingress: telegram not available")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Reconnect closes the current socket; the run loop re-issues the
// ticket and the route and reconnects.
func (in *Ingress) Reconnect() {
	in.closeConn()
}
