package ingress

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/textproto"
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
	// defaultDiscordSessionWait caps the wait for a discord-session
	// before a DiscordCall gives up (DISCORD_SESSION_WAIT_MS).
	defaultDiscordSessionWait = 15 * time.Second
	// defaultDiscordCallTimeout caps one Discord API call through
	// the relay (DISCORD_CALL_TIMEOUT_MS).
	defaultDiscordCallTimeout = 60 * time.Second
)

// Account is the minimal account-client surface the ingress needs:
// sign-in state, host id, and the CentralAuth route issuers.
type Account interface {
	State() string
	HostID() string
	IssueTicket(ctx context.Context, failedSignalURL string) (signalURL, ticket string, err error)
	IssueTelegramRoute(ctx context.Context) (account.LinkedRoute, error)
	IssueSlackRoute(ctx context.Context) (account.LinkedRoute, error)
	IssueDiscordRoute(ctx context.Context) (string, error)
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
	// PongTimeout caps how long a ping may go unanswered before
	// the socket is dropped (Bun PONG_TIMEOUT_MS). The deadline
	// starts when a ping is sent, never at connect: the first
	// ping goes out one PingInterval after the socket opens.
	PongTimeout time.Duration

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

// Ingress is the Signal ingress socket for Telegram, Slack and
// Discord. It mirrors the Bun SignalIngress paths: acquire/release
// holders, backoff reconnects, hello with the route tickets, ready,
// telegram-delivery, telegram-call, slack-delivery,
// discord-session/discord-delivery and the late-route
// ingress-routes retry (telegram only).
//
// One socket serves all three platforms, like Bun: the hello
// carries the slack, discord and telegram route tickets, and the
// server delivers each platform's updates on it. Slack and
// Discord routes are required at opening (Bun #issueOpening
// fails the whole opening when a required route cannot be
// issued); only the telegram route is optional, with a background
// retry.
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
	linkedTeams     map[string]bool
	telegramMissing bool
	// slackIssued/discordIssued record that the hello carried the
	// route ticket: that ticket — not a server capability, which
	// does not exist for Slack/Discord — is what enables
	// deliveries for the platform.
	slackIssued   bool
	discordIssued bool
	// discordSession is the live Discord relay session (token +
	// API URL) from the last discord-session; nil until the first
	// session arrives, cleared when the socket ends (Bun clears
	// #discordSession on close). sessionCh broadcasts arrivals
	// to DiscordCall waiters.
	discordSession *discordSession
	discordGuilds  map[string]bool
	sessionCh      chan struct{}
	pendingCalls   map[string]chan callResult
	routeReq       *routeRequest
	routeRetry     bool
	failedSignal   string

	// signalURL is the Signal URL from the last successful ticket
	// issue; DownloadTelegramFile derives its HTTP origin from it.
	// Empty until the ingress first connects.
	signalURL string

	// OnDelivery receives every telegram-delivery update, in read
	// order, synchronously in the read loop. The handler must not
	// block: the socket stalls while it runs.
	OnDelivery func(Delivery)

	// OnSlackDelivery answers one slack-delivery, synchronously
	// in the read loop: the answer is sent back as a
	// slack-delivery-result right after the handler returns, so
	// the handler must be fast (registry lookup, not a turn).
	// Nil means no Slack transport: every delivery answers 503.
	OnSlackDelivery func(SlackDelivery) SlackAnswer

	// OnDiscordDelivery receives every discord-delivery, in read
	// order, synchronously in the read loop. There is no answer
	// to send back, so the handler must not block: the socket
	// stalls while it runs.
	OnDiscordDelivery func(DiscordDelivery)
}

// discordSession is one live Discord relay session: the token from
// the last discord-session plus the API URL derived from the
// Signal URL (Bun discordApiUrl).
type discordSession struct {
	token string
	url   string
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
	if cfg.PongTimeout == 0 {
		cfg.PongTimeout = defaultPongTimeout
	}
	return &Ingress{
		cfg:          cfg,
		logf:         cfg.Logf,
		state:        StateUnavailable,
		capabilities: map[string]bool{},
		pendingCalls: map[string]chan callResult{},
		stateCh:      make(chan struct{}),
		sessionCh:    make(chan struct{}),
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

// SlackAvailable reports whether Slack deliveries can arrive:
// the socket is online and the hello carried a slack route
// ticket. Unlike telegram there is no server capability for
// Slack — the route ticket is what enables deliveries — so this
// is route-based, not capability-based.
func (in *Ingress) SlackAvailable() bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.state == StateOnline && in.slackIssued
}

// DiscordAvailable reports whether Discord calls can run: the
// socket is online, the hello carried a discord route ticket,
// and a discord-session arrived (the session token is what the
// relay API calls authenticate with — Bun discord() waits up to
// 15s for it).
func (in *Ingress) DiscordAvailable() bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.state == StateOnline && in.discordIssued && in.discordSession != nil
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

// LinkedTeams returns the Slack team ids the server has linked to
// this ingress (the slack route's team list, plus teams seen in
// slack-deliveries).
func (in *Ingress) LinkedTeams() []string {
	in.mu.Lock()
	defer in.mu.Unlock()
	out := make([]string, 0, len(in.linkedTeams))
	for id := range in.linkedTeams {
		out = append(out, id)
	}
	return out
}

// DiscordGuilds returns the Discord guild ids of the last
// discord-session.
func (in *Ingress) DiscordGuilds() []string {
	in.mu.Lock()
	defer in.mu.Unlock()
	out := make([]string, 0, len(in.discordGuilds))
	for id := range in.discordGuilds {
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
	// The Discord session belongs to the socket: a new socket
	// gets a fresh discord-session (Bun clears #discordSession
	// and #discordGuilds on close).
	in.discordSession = nil
	in.discordGuilds = nil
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

	// Issue the routes before opening the socket, like the Bun
	// #issueOpening. Slack and Discord routes are required: a
	// failure fails the whole opening (the run loop backs off
	// and retries, like a ticket failure). Only the telegram
	// route is optional — the socket opens without it and the
	// route is retried in the background (#retryRoutes).
	in.mu.Lock()
	in.slackIssued, in.discordIssued, in.telegramMissing = false, false, false
	in.mu.Unlock()
	slackRoute, err := in.cfg.Account.IssueSlackRoute(ctx)
	if err != nil {
		in.logfOrDefault("ingress: issue slack route failed: %v", err)
		in.setState(StateUnavailable, FailureNone)
		return false
	}
	discordTicket, err := in.cfg.Account.IssueDiscordRoute(ctx)
	if err != nil {
		in.logfOrDefault("ingress: issue discord route failed: %v", err)
		in.setState(StateUnavailable, FailureNone)
		return false
	}
	routes := helloRoutes{Slack: &slackRoute.Ticket, Discord: &discordTicket}
	in.mu.Lock()
	if len(slackRoute.IDs) > 0 {
		in.linkedTeams = map[string]bool{}
		for _, id := range slackRoute.IDs {
			in.linkedTeams[id] = true
		}
	}
	in.slackIssued, in.discordIssued = true, true
	in.mu.Unlock()

	var route *string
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
	routes.Telegram = route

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

	if err := in.send(helloMessage(ticket, routes)); err != nil {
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
	// Bun ping/pong parity (#startPing in signal-ingress.ts): the
	// heartbeat deadline is per-ping, not from connect. Before
	// the first ping (one PingInterval out) the read deadline
	// spans a full cycle plus the pong grace; each ping re-arms
	// it to PongTimeout, and each pong pushes it back out a full
	// cycle. Arming only PongTimeout at connect (the old port)
	// killed every idle socket at +10s, long before the first
	// ping at +30s: a reconnect loop with backoff reset on
	// every ready.
	pongDeadline := func() time.Time {
		return time.Now().Add(in.cfg.PingInterval + in.cfg.PongTimeout)
	}
	_ = conn.SetReadDeadline(pongDeadline())
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(pongDeadline())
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
				// Bun arms the pong check at ping time and
				// terminates the socket if no pong lands
				// within PongTimeout. The read deadline is
				// that check: a missing pong surfaces as a
				// read error and ends the loop below.
				_ = conn.SetReadDeadline(time.Now().Add(in.cfg.PongTimeout))
				in.sendMu.Lock()
				err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(in.cfg.PongTimeout))
				in.sendMu.Unlock()
				if err != nil {
					// Unblock the read loop instead of
					// waiting out the pong deadline.
					_ = conn.Close()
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
	case "slack-delivery":
		in.mu.Lock()
		if in.linkedTeams != nil {
			in.linkedTeams[msg.SlackTeamID] = true
		}
		handler := in.OnSlackDelivery
		in.mu.Unlock()
		// The relay expects a result for every delivery (it
		// retries otherwise): no handler means 503, like Bun
		// answering 503 when the messaging service has no
		// transport for the workspace.
		ans := SlackAnswer{Status: 503}
		if handler != nil {
			ans = handler(SlackDelivery{
				RequestID:   msg.SlackRequestID,
				TeamID:      msg.SlackTeamID,
				Kind:        msg.SlackKind,
				RetryNum:    msg.SlackRetryNum,
				RetryReason: msg.SlackRetryReason,
				Body:        msg.SlackBody,
			})
		}
		if ans.Status != 200 && ans.Status != 400 && ans.Status != 401 && ans.Status != 404 && ans.Status != 503 {
			ans.Status = 503
		}
		if err := in.send(slackDeliveryResultMessage(msg.SlackRequestID, ans)); err != nil {
			in.logfOrDefault("ingress: slack answer undeliverable (request %s, status %d): %v", msg.SlackRequestID, ans.Status, err)
		}
		return nil
	case "discord-session":
		in.mu.Lock()
		in.discordSession = &discordSession{token: msg.DiscordToken, url: discordAPIURL(in.signalURL)}
		guilds := map[string]bool{}
		for _, g := range msg.DiscordGuilds {
			guilds[g] = true
		}
		in.discordGuilds = guilds
		close(in.sessionCh)
		in.sessionCh = make(chan struct{})
		in.mu.Unlock()
		return nil
	case "discord-delivery":
		handler := func() func(DiscordDelivery) {
			in.mu.Lock()
			defer in.mu.Unlock()
			return in.OnDiscordDelivery
		}()
		if handler == nil {
			in.logfOrDefault("ingress: discord delivery guild=%s dropped: no handler", msg.DiscordGuildID)
			return nil
		}
		handler(DiscordDelivery{
			GuildID:  msg.DiscordGuildID,
			Kind:     msg.DiscordKind,
			Delivery: msg.DiscordDelivery,
		})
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

// waitDiscordSession waits for a discord-session, up to
// defaultDiscordSessionWait (Bun DISCORD_SESSION_WAIT_MS): the
// session token is what relay Discord API calls authenticate
// with. The session channel is closed on every arrival, so a
// waiter that read the channel before the arrival still wakes
// and re-checks.
func (in *Ingress) waitDiscordSession(ctx context.Context) (*discordSession, error) {
	deadline := time.NewTimer(defaultDiscordSessionWait)
	defer deadline.Stop()
	for {
		in.mu.Lock()
		sess := in.discordSession
		ch := in.sessionCh
		in.mu.Unlock()
		if sess != nil {
			return sess, nil
		}
		select {
		case <-ch:
		case <-deadline.C:
			return nil, errors.New("ingress: discord session not available")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// DiscordUploadFile is one file carried by a Discord API call
// (Bun DiscordUploadFile, messaging-types.ts): the raw bytes and
// their MIME type. The relay sends it as the `file` part of a
// multipart form; the real filename travels in the request JSON,
// not the part name.
type DiscordUploadFile struct {
	Bytes    []byte
	MIMEType string
}

// DiscordCall performs one Discord API call through the relay
// (Bun SignalIngress.discord): it waits for a discord-session,
// then POSTs the JSON request to the session URL with the session
// token as Bearer, up to defaultDiscordCallTimeout. The request
// is the DiscordApiRequest JSON ({op, ...}); the response is the
// decoded answer JSON. A non-2xx answer is an error carrying the
// HTTP status; the body is never logged. A call carrying a file
// goes through DiscordCallWithFile instead.
func (in *Ingress) DiscordCall(ctx context.Context, request json.RawMessage) (json.RawMessage, error) {
	return in.discordCall(ctx, request, nil)
}

// DiscordCallWithFile performs one Discord API call carrying a
// file (Bun SignalIngress.discord with its file argument): the
// request JSON rides the `request` part and the file rides the
// `file` part of a multipart form, named "file" like Bun's Blob
// upload, with the file MIME type as the part content type. The
// content-type: application/json header is only sent on the JSON
// path — the multipart writer sets its own boundary header.
func (in *Ingress) DiscordCallWithFile(ctx context.Context, request json.RawMessage, file DiscordUploadFile) (json.RawMessage, error) {
	return in.discordCall(ctx, request, &file)
}

func (in *Ingress) discordCall(ctx context.Context, request json.RawMessage, file *DiscordUploadFile) (json.RawMessage, error) {
	if !json.Valid(request) {
		return nil, errors.New("ingress: discord call request is not valid JSON")
	}
	sess, err := in.waitDiscordSession(ctx)
	if err != nil {
		return nil, err
	}
	if sess.url == "" {
		return nil, errors.New("ingress: discord session has no api url")
	}
	callCtx, cancel := context.WithTimeout(ctx, defaultDiscordCallTimeout)
	defer cancel()
	var reqBody io.Reader
	contentType := "application/json"
	if file != nil {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		requestPart, err := w.CreateFormField("request")
		if err != nil {
			return nil, err
		}
		if _, err := requestPart.Write(request); err != nil {
			return nil, err
		}
		mimeType := file.MIMEType
		if mimeType == "" {
			// A Bun Blob with no type uploads as
			// application/octet-stream.
			mimeType = "application/octet-stream"
		}
		header := make(textproto.MIMEHeader)
		header.Set("Content-Disposition", `form-data; name="file"; filename="file"`)
		header.Set("Content-Type", mimeType)
		filePart, err := w.CreatePart(header)
		if err != nil {
			return nil, err
		}
		if _, err := filePart.Write(file.Bytes); err != nil {
			return nil, err
		}
		if err := w.Close(); err != nil {
			return nil, err
		}
		reqBody = &buf
		contentType = w.FormDataContentType()
	} else {
		reqBody = bytes.NewReader(request)
	}
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, sess.url, reqBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+sess.token)
	req.Header.Set("Content-Type", contentType)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ingress: discord call unreachable: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("ingress: discord call read failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if apiErr := decodeDiscordAPIError(body, request); apiErr != nil {
			return nil, apiErr
		}
		return nil, fmt.Errorf("ingress: discord call http_%d", resp.StatusCode)
	}
	if !json.Valid(body) {
		return nil, errors.New("ingress: discord call invalid answer")
	}
	return json.RawMessage(body), nil
}

// DiscordAPIError is one Discord API refusal decoded from the relay
// error body (Bun decodeDiscordApiError,
// packages/contracts/src/signal-protocol/discord-api.ts): the op
// that failed, the Discord error code, and the retry-after in ms
// when the relay sent one. errors.As finds it; a body that does not
// decode stays the plain http_<status> error, so existing callers
// keep their behaviour.
type DiscordAPIError struct {
	Op           string
	Code         string
	RetryAfterMs int
}

func (e *DiscordAPIError) Error() string {
	if e.RetryAfterMs > 0 {
		return fmt.Sprintf("ingress: discord call %s: %s (retry after %dms)", e.Op, e.Code, e.RetryAfterMs)
	}
	return fmt.Sprintf("ingress: discord call %s: %s", e.Op, e.Code)
}

// discordAPIErrorCodes are the Discord error codes the relay can
// report (Bun DISCORD_API_ERROR_CODES).
var discordAPIErrorCodes = map[string]bool{
	"unauthorized":    true,
	"invalid_request": true,
	"unknown_guild":   true,
	"forbidden":       true,
	"not_found":       true,
	"rate_limited":    true,
	"discord_failed":  true,
	"unavailable":     true,
}

// decodeDiscordAPIError decodes a relay error body
// `{error: {code, retryAfterMs?}}` (Bun decodeDiscordApiError). A
// nil return means the body is not a Discord API error: the caller
// falls back to the plain http_<status> error. The op is read
// best-effort from the request, for the error text only.
func decodeDiscordAPIError(body, request json.RawMessage) *DiscordAPIError {
	var decoded map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		return nil
	}
	errBody, ok := decoded["error"].(map[string]any)
	if !ok {
		return nil
	}
	code, ok := errBody["code"].(string)
	if !ok || !discordAPIErrorCodes[code] {
		return nil
	}
	apiErr := &DiscordAPIError{Code: code}
	if retryAfter, ok := errBody["retryAfterMs"].(json.Number); ok {
		if ms, err := retryAfter.Int64(); err == nil && ms >= 0 {
			apiErr.RetryAfterMs = int(ms)
		}
	}
	var req map[string]any
	reqDec := json.NewDecoder(bytes.NewReader(request))
	reqDec.UseNumber()
	if err := reqDec.Decode(&req); err == nil {
		apiErr.Op, _ = req["op"].(string)
	}
	return apiErr
}

// Reconnect closes the current socket; the run loop re-issues the
// ticket and the route and reconnects.
func (in *Ingress) Reconnect() {
	in.closeConn()
}
