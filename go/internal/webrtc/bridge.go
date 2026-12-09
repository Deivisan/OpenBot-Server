package webrtc

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	mathrand "math/rand"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
)

// EventType is one bridge event, mirroring the Bun bridge's EventEmitter
// names.
type EventType string

const (
	// EventError is a bridge error: Code, Message and Terminal describe it.
	EventError EventType = "error"
	// EventSignalClosed fires when the Signal socket closes.
	EventSignalClosed EventType = "signalClosed"
	// EventSignalReady fires when the Signal server answers ready.
	EventSignalReady EventType = "signalReady"
	// EventHostWaiting fires when the server says the host is waiting.
	EventHostWaiting EventType = "hostWaiting"
	// EventSignalGoAway fires when the server drains this Signal home.
	EventSignalGoAway EventType = "signalGoAway"
	// EventAccountProfileChanged fires on account-profile-changed.
	EventAccountProfileChanged EventType = "accountProfileChanged"
	// EventAccountServersChanged fires on account-servers-changed.
	EventAccountServersChanged EventType = "accountServersChanged"
	// EventIncoming fires when the server announces a peer (peer-ready).
	EventIncoming EventType = "incoming"
	// EventConnected fires when a peer is fully connected (fingerprints).
	EventConnected EventType = "connected"
	// EventDisconnected fires when a peer (or the host) is torn down.
	EventDisconnected EventType = "disconnected"
	// EventPathLost fires when a connected peer's connection fails.
	EventPathLost EventType = "pathLost"
	// EventPathRestored fires when a lost peer reconnects.
	EventPathRestored EventType = "pathRestored"
	// EventData fires when a complete payload arrives on a data channel.
	EventData EventType = "data"
)

// Event is one bridge event. Only the fields the type needs are set.
type Event struct {
	Type     EventType
	PeerID   string
	Code     string // error code / signalClosed code
	Message  string // error message
	Terminal bool   // error terminal / signalClosed terminal

	HasWatchCapability bool                // hostWaiting
	WithinMs           int64               // signalGoAway
	Incoming           *IncomingConnection // incoming
	Binding            *Binding            // connected
	Channel            ChannelKind         // data
	Data               any                 // data: string or []byte
}

// Handler receives bridge events. It is called without the bridge lock
// held, so it may call back into the Bridge.
type Handler interface {
	OnEvent(Event)
}

// Options tunes the Bridge. Zero values are the production defaults.
type Options struct {
	// ClientReconfirmMs is the online-time budget a session has to be
	// re-announced after a hello before it is dropped as a ghost.
	// Default ClientReconfirmInterval (11 minutes).
	ClientReconfirmMs time.Duration
	// Logf receives debug lines (Bun's DEBUG_SIGNAL lines). Nil silences.
	Logf func(format string, args ...any)
}

// Bridge is the host half of the team WebRTC bridge. It is host-only: the
// phone is always the offerer.
type Bridge struct {
	handler         Handler
	clientReconfirm time.Duration
	logf            func(format string, args ...any)

	mu     sync.Mutex
	hosts  map[string]*hostState
	closed bool

	dialer *websocket.Dialer
	newPC  func(webrtc.Configuration) (*webrtc.PeerConnection, error)
}

// New returns a Bridge that emits to handler.
func New(handler Handler, opts Options) *Bridge {
	reconfirm := opts.ClientReconfirmMs
	if reconfirm <= 0 {
		reconfirm = ClientReconfirmInterval
	}
	return &Bridge{
		handler:         handler,
		clientReconfirm: reconfirm,
		logf:            opts.Logf,
		hosts:           make(map[string]*hostState),
		dialer:          websocket.DefaultDialer,
		newPC:           defaultNewPeerConnection,
	}
}

// Start clears the disposed flag (Bun parity: there is no window to spin up).
func (b *Bridge) Start() {
	b.mu.Lock()
	b.closed = false
	b.mu.Unlock()
}

// Stop closes every host. It mirrors Bun stop/dispose.
func (b *Bridge) Stop() {
	b.mu.Lock()
	b.closed = true
	hosts := make([]*hostState, 0, len(b.hosts))
	for _, h := range b.hosts {
		hosts = append(hosts, h)
	}
	b.mu.Unlock()
	for _, h := range hosts {
		b.closeHost(h, "The bridge stopped.")
	}
}

// debugf logs a debug line when a logger is configured.
func (b *Bridge) debugf(format string, args ...any) {
	if b.logf != nil {
		b.logf(format, args...)
	}
}

// emit delivers one event to the handler without holding the bridge lock.
func (b *Bridge) emit(ev Event) {
	if b.handler != nil {
		b.handler.OnEvent(ev)
	}
}

// Connect opens a host Signal connection. Only peer "host" is supported.
func (b *Bridge) Connect(peerID, signalURL, token string) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return errClosed
	}
	if old := b.hosts[peerID]; old != nil {
		b.mu.Unlock()
		b.closeHost(old, "The host was disconnected.")
		b.mu.Lock()
	}
	h := newHostState(b, peerID, signalURL, token)
	b.hosts[peerID] = h
	b.mu.Unlock()
	b.openSignal(h)
	return nil
}

// Disconnect closes a host Signal connection.
func (b *Bridge) Disconnect(peerID string) {
	b.mu.Lock()
	h := b.hosts[peerID]
	b.mu.Unlock()
	if h != nil {
		b.closeHost(h, "The host was disconnected.")
	}
}

// DisconnectPeer closes one connection by its peer id, across all hosts.
func (b *Bridge) DisconnectPeer(peerID string) {
	b.mu.Lock()
	var target *connection
	var host *hostState
	for _, h := range b.hosts {
		for _, c := range h.connections {
			if c.peerID == peerID {
				target, host = c, h
				break
			}
		}
		if target != nil {
			break
		}
	}
	b.mu.Unlock()
	if target != nil {
		b.closeConnection(host, target, true)
	}
}

// MoveSignal moves a host Signal socket to another home. Peers whose rpc
// channel is not open are dropped as half-open; healthy peers stay up.
// It blocks until the next ready (or 30 s).
func (b *Bridge) MoveSignal(peerID, signalURL, token string) error {
	b.mu.Lock()
	host := b.hosts[peerID]
	if host == nil || host.closed {
		b.mu.Unlock()
		return errors.New("webrtc: host connection is not open")
	}
	if host.move != nil {
		b.mu.Unlock()
		return errors.New("webrtc: host is already moving to another Signal home")
	}
	// Drop half-open peers now, mirroring the renderer: a client whose rpc
	// channel is not open cannot survive the move.
	var halfOpen []*connection
	for _, c := range host.connections {
		ch := c.channels[ChannelRPC]
		if ch == nil || ch.ReadyState() != webrtc.DataChannelStateOpen {
			halfOpen = append(halfOpen, c)
		}
	}
	mv := &moveState{done: make(chan struct{})}
	host.move = mv
	host.signalURL = signalURL
	host.token = token
	host.resumeToken = ""
	host.attempts = 0
	oldConn := host.conn
	host.conn = nil
	b.mu.Unlock()

	for _, c := range halfOpen {
		b.closeConnection(host, c, true)
	}
	if oldConn != nil {
		_ = oldConn.Close()
	}
	// Arm the move deadline before opening the new socket: a ready that
	// arrives first settles the move and the timer becomes a no-op.
	mv.timer = time.AfterFunc(SignalMoveTimeout, func() {
		b.settleMove(host, mv, errors.New("webrtc: host Signal did not answer after the move"))
	})
	b.openSignal(host)
	<-mv.done
	return mv.err
}

// RestartICE is a no-op in pion: the host is the answerer and cannot
// initiate an ICE restart (the phone re-offers on an ice-restart signal).
// It is kept for gateway parity.
func (b *Bridge) RestartICE(peerID string) error {
	return nil
}

// Send frames data on one peer channel, waiting for the channel to drain
// below 1 MiB before each frame.
func (b *Bridge) Send(peerID string, channel ChannelKind, data any) error {
	b.mu.Lock()
	var target *connection
	for _, h := range b.hosts {
		for _, c := range h.connections {
			if c.peerID == peerID {
				target = c
				break
			}
		}
		if target != nil {
			break
		}
	}
	b.mu.Unlock()
	if target == nil {
		return errors.New("webrtc: peer not found")
	}
	return target.send(channel, data)
}

// GetIceServers returns a copy of a host's current ICE servers.
func (b *Bridge) GetIceServers(peerID string) []IceServer {
	b.mu.Lock()
	defer b.mu.Unlock()
	host := b.hosts[peerID]
	if host == nil {
		return nil
	}
	out := make([]IceServer, len(host.iceServers))
	copy(out, host.iceServers)
	return out
}

// --- host state ---------------------------------------------------------------

type moveState struct {
	done  chan struct{}
	err   error
	timer *time.Timer
}

type hostState struct {
	bridge    *Bridge
	peerID    string
	signalURL string
	token     string

	mu          sync.Mutex // guards conn writes
	conn        *websocket.Conn
	dialing     bool
	resumeToken string
	iceServers  []IceServer
	connections map[string]*connection
	closed      bool

	reconnectTimer   *time.Timer
	readyTimer       *time.Timer
	turnRefreshTimer *time.Timer
	reconfirmTimer   *time.Timer
	attempts         int
	retryAt          time.Time
	lastHandlerErr   string
	// unconfirmed tracks sessions owed a peer-ready after the last hello,
	// with the online milliseconds left.
	unconfirmed        map[string]time.Duration
	reconfirmStartedAt *time.Time
	move               *moveState
}

func newHostState(b *Bridge, peerID, signalURL, token string) *hostState {
	return &hostState{
		bridge:      b,
		peerID:      peerID,
		signalURL:   signalURL,
		token:       token,
		connections: make(map[string]*connection),
		unconfirmed: make(map[string]time.Duration),
	}
}

// iceConfiguration converts the host's ICE servers to a pion config.
// Called with b.mu held.
func (h *hostState) iceConfiguration() webrtc.Configuration {
	servers := make([]webrtc.ICEServer, 0, len(h.iceServers))
	for _, s := range h.iceServers {
		servers = append(servers, webrtc.ICEServer{
			URLs:       s.URLs,
			Username:   s.Username,
			Credential: s.Credential,
		})
	}
	return webrtc.Configuration{ICEServers: servers}
}

// sendSignal writes one JSON Signal message when the socket is open.
func (h *hostState) sendSignal(data []byte) {
	h.bridge.mu.Lock()
	conn := h.conn
	h.bridge.mu.Unlock()
	if conn == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_ = conn.WriteMessage(websocket.TextMessage, data)
}

// --- signal socket ------------------------------------------------------------

func (b *Bridge) openSignal(host *hostState) {
	b.mu.Lock()
	if host.closed || b.closed || host.dialing {
		b.mu.Unlock()
		return
	}
	host.dialing = true
	b.mu.Unlock()

	go func() {
		conn, _, err := b.dialer.Dial(host.signalURL, nil)
		b.mu.Lock()
		host.dialing = false
		if err != nil {
			b.mu.Unlock()
			b.emit(Event{Type: EventError, PeerID: host.peerID, Code: "signal_unavailable", Message: err.Error(), Terminal: true})
			b.scheduleReconnect(host)
			return
		}
		if host.closed || b.closed {
			b.mu.Unlock()
			_ = conn.Close()
			return
		}
		host.conn = conn
		b.mu.Unlock()

		_ = conn.WriteMessage(websocket.TextMessage, helloMessage(host.token, host.resumeToken))
		b.markClientsUnconfirmed(host)
		b.armReadyDeadline(host, conn)
		b.readLoop(host, conn)
	}()
}

// readLoop reads Signal messages sequentially until the socket closes. Each
// message is handled with a 30 s deadline, in order (the serialized chain).
func (b *Bridge) readLoop(host *hostState, conn *websocket.Conn) {
	conn.SetReadLimit(1024 * 1024)
	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			b.onSocketClosed(host, conn, closeCodeOf(err))
			return
		}
		if msgType != websocket.TextMessage {
			continue
		}
		// Ignore messages for a socket that is no longer current.
		b.mu.Lock()
		current := host.conn == conn && !host.closed
		b.mu.Unlock()
		if !current {
			continue
		}
		msg, err := decodeServerMessage(data)
		if err != nil {
			// Unreadable message: fail the whole signal (Bun parity).
			// Log the redacted shape (keys + type/version only, never
			// payload content) so a protocol-shape failure names the
			// culprit in the log. The socket close below drives the
			// reconnect via onSocketClosed, so the loop continues to
			// read it.
			b.debugf("signal: unreadable message shape=%s", signalMessageShape(data))
			b.failSignal(host, "protocol_error", "The Signal server sent an unreadable message.")
			continue
		}
		if msg == nil {
			continue
		}
		if err := b.handleWithTimeout(host, msg); err != nil {
			b.mu.Lock()
			host.lastHandlerErr = err.Error()
			var target *connection
			if msg.ConnectionID != nil {
				target = host.connections[*msg.ConnectionID]
			}
			b.mu.Unlock()
			if target != nil {
				b.failPeer(host, target, err.Error())
			} else {
				b.failSignal(host, "protocol_error", err.Error())
			}
		}
	}
}

// handleWithTimeout runs one Signal handler with a 30 s deadline.
func (b *Bridge) handleWithTimeout(host *hostState, msg *serverMessage) error {
	done := make(chan error, 1)
	go func() {
		done <- b.handleSignal(host, msg)
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(SignalHandlerTimeout):
		return errors.New("webrtc: Signal message did not finish within 30 s")
	}
}

// closeCodeOf extracts a websocket close code, defaulting to 1006.
func closeCodeOf(err error) int {
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		return closeErr.Code
	}
	return 1006
}

// onSocketClosed handles a socket close: ready-expiry, rate-limit hold,
// terminal codes and the reconnect schedule. It runs exactly once per
// socket (the first claimant wins).
func (b *Bridge) onSocketClosed(host *hostState, conn *websocket.Conn, code int) {
	b.mu.Lock()
	if host.conn != conn {
		b.mu.Unlock()
		return
	}
	host.conn = nil
	b.clearReadyDeadlineLocked(host)
	b.clearTurnRefreshLocked(host)
	b.pauseClientReconfirmLocked(host)
	closed := host.closed
	lastErr := host.lastHandlerErr
	b.mu.Unlock()

	if closed {
		return
	}
	codeStr := fmt.Sprintf("%d", code)
	if code == 1008 && (lastErr == "" || lastErr == "rate_limited") {
		b.mu.Lock()
		host.retryAt = time.Now().Add(SignalRateLimitHold)
		b.mu.Unlock()
	}
	terminal := TerminalCloseCodes[code]
	b.emit(Event{Type: EventSignalClosed, PeerID: host.peerID, Code: codeStr, Terminal: terminal})
	if terminal {
		b.closeHost(host, "The Signal server closed the connection.")
		return
	}
	b.scheduleReconnect(host)
}

// scheduleReconnect arms the reconnect timer with backoff and jitter.
// Attempts reset only on ready.
func (b *Bridge) scheduleReconnect(host *hostState) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if host.closed || b.closed || host.reconnectTimer != nil {
		return
	}
	delay := reconnectDelay(host.attempts, host.retryAt, time.Now(), mathrand.Float64)
	host.attempts++
	host.reconnectTimer = time.AfterFunc(delay, func() {
		b.mu.Lock()
		host.reconnectTimer = nil
		b.mu.Unlock()
		b.openSignal(host)
	})
}

// --- ready deadline / turn refresh -------------------------------------------

func (b *Bridge) armReadyDeadline(host *hostState, conn *websocket.Conn) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.clearReadyDeadlineLocked(host)
	host.readyTimer = time.AfterFunc(SignalReadyDeadline, func() {
		b.mu.Lock()
		if host.closed || host.conn != conn {
			b.mu.Unlock()
			return
		}
		host.conn = nil
		b.clearReadyDeadlineLocked(host)
		b.clearTurnRefreshLocked(host)
		b.pauseClientReconfirmLocked(host)
		b.mu.Unlock()
		_ = conn.Close()
		b.emit(Event{Type: EventSignalClosed, PeerID: host.peerID, Code: SignalNoReadyCloseCode, Terminal: false})
		b.scheduleReconnect(host)
	})
}

func (b *Bridge) clearReadyDeadlineLocked(host *hostState) {
	if host.readyTimer != nil {
		host.readyTimer.Stop()
		host.readyTimer = nil
	}
}

func (b *Bridge) armTurnRefresh(host *hostState, delay time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.clearTurnRefreshLocked(host)
	host.turnRefreshTimer = time.AfterFunc(delay, func() {
		b.mu.Lock()
		if host.closed {
			b.mu.Unlock()
			return
		}
		conn := host.conn
		b.mu.Unlock()
		if conn == nil {
			b.armTurnRefresh(host, TurnRefreshInterval)
			return
		}
		host.sendSignal(turnRefreshMessage())
		b.armReadyDeadline(host, conn)
		b.armTurnRefresh(host, TurnRefreshInterval)
	})
}

func (b *Bridge) clearTurnRefreshLocked(host *hostState) {
	if host.turnRefreshTimer != nil {
		host.turnRefreshTimer.Stop()
		host.turnRefreshTimer = nil
	}
}

// --- client re-confirmation (ghost drop) --------------------------------------

// markClientsUnconfirmed runs on hello: every live session is owed a
// peer-ready again, with a fresh online budget (unless already owed).
func (b *Bridge) markClientsUnconfirmed(host *hostState) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pauseClientReconfirmLocked(host)
	for _, c := range host.connections {
		if c.sessionID != "" {
			if _, ok := host.unconfirmed[c.sessionID]; !ok {
				host.unconfirmed[c.sessionID] = b.clientReconfirm
			}
		}
	}
}

func (b *Bridge) armClientReconfirm(host *hostState) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if host.reconfirmStartedAt == nil {
		now := time.Now()
		host.reconfirmStartedAt = &now
	}
	b.scheduleClientReconfirmLocked(host)
}

func (b *Bridge) pauseClientReconfirmLocked(host *hostState) {
	startedAt := host.reconfirmStartedAt
	if startedAt == nil {
		b.scheduleClientReconfirmLocked(host)
		return
	}
	host.reconfirmStartedAt = nil
	online := time.Since(*startedAt)
	for sessionID, remaining := range host.unconfirmed {
		left := remaining - online
		if left < 0 {
			left = 0
		}
		host.unconfirmed[sessionID] = left
	}
	b.scheduleClientReconfirmLocked(host)
}

func (b *Bridge) scheduleClientReconfirmLocked(host *hostState) {
	if host.reconfirmTimer != nil {
		host.reconfirmTimer.Stop()
		host.reconfirmTimer = nil
	}
	startedAt := host.reconfirmStartedAt
	if startedAt == nil || len(host.unconfirmed) == 0 {
		return
	}
	min := time.Duration(math.MaxInt64)
	for _, remaining := range host.unconfirmed {
		if remaining < min {
			min = remaining
		}
	}
	dueAt := startedAt.Add(min)
	delay := time.Until(dueAt)
	if delay < 0 {
		delay = 0
	}
	host.reconfirmTimer = time.AfterFunc(delay, func() {
		b.endUnconfirmedSessions(host)
	})
}

func (b *Bridge) endUnconfirmedSessions(host *hostState) {
	b.mu.Lock()
	if host.closed || host.reconfirmStartedAt == nil {
		b.mu.Unlock()
		return
	}
	online := time.Since(*host.reconfirmStartedAt)
	var expired []string
	for sessionID, remaining := range host.unconfirmed {
		if remaining <= online {
			expired = append(expired, sessionID)
		}
	}
	b.mu.Unlock()
	b.endSessions(host, expired)
	b.mu.Lock()
	b.scheduleClientReconfirmLocked(host)
	b.mu.Unlock()
}

func (b *Bridge) endSessions(host *hostState, sessionIDs []string) {
	for _, sessionID := range sessionIDs {
		b.mu.Lock()
		delete(host.unconfirmed, sessionID)
		var target *connection
		for _, c := range host.connections {
			if c.sessionID == sessionID {
				target = c
				break
			}
		}
		b.mu.Unlock()
		if target != nil {
			b.closeConnection(host, target, true)
		}
	}
}

// --- failure paths ------------------------------------------------------------

func (b *Bridge) failPeer(host *hostState, conn *connection, message string) {
	b.emit(Event{Type: EventError, PeerID: host.peerID, Code: "protocol_error", Message: message, Terminal: false})
	b.closeConnection(host, conn, true)
}

func (b *Bridge) failSignal(host *hostState, code, message string) {
	b.emit(Event{Type: EventError, PeerID: host.peerID, Code: code, Message: message, Terminal: false})
	// Close the socket without niling host.conn: the read loop's next
	// ReadMessage fails and onSocketClosed drives the reconnect. Niling
	// here would make onSocketClosed ignore the close and drop the
	// reconnect.
	b.mu.Lock()
	conn := host.conn
	b.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

// --- signal handling ----------------------------------------------------------

func (b *Bridge) handleSignal(host *hostState, msg *serverMessage) error {
	b.mu.Lock()
	closed := host.closed
	b.mu.Unlock()
	if closed {
		return nil
	}
	switch msg.Type {
	case "ready":
		return b.handleReady(host, msg)
	case "host-waiting":
		b.mu.Lock()
		host.resumeToken = msg.ResumeToken
		b.clearReadyDeadlineLocked(host)
		hasWatch := false
		for _, cap := range msg.Capabilities {
			if cap == SignalHomeWatchCapability {
				hasWatch = true
			}
		}
		b.mu.Unlock()
		b.emit(Event{Type: EventHostWaiting, PeerID: host.peerID, HasWatchCapability: hasWatch})
		return nil
	case "go-away":
		b.emit(Event{Type: EventSignalGoAway, PeerID: host.peerID, WithinMs: msg.WithinMs})
		return nil
	case "sessions-ended":
		for _, sessionID := range msg.SessionIDs {
			b.mu.Lock()
			var target *connection
			for _, c := range host.connections {
				if c.sessionID == sessionID {
					target = c
					break
				}
			}
			b.mu.Unlock()
			if target != nil {
				b.closeConnection(host, target, true)
			}
		}
		return nil
	case "account-profile-changed":
		b.emit(Event{Type: EventAccountProfileChanged, PeerID: host.peerID})
		return nil
	case "account-servers-changed":
		b.emit(Event{Type: EventAccountServersChanged, PeerID: host.peerID})
		return nil
	case "peer-ready":
		return b.handlePeerReady(host, msg)
	case "offer":
		return b.handleOffer(host, msg)
	case "answer":
		return b.handleAnswer(host, msg)
	case "ice-candidate":
		return b.handleICECandidate(host, msg)
	case "ice-restart":
		// Pion has no answerer-side ICE restart; the client re-offers.
		return nil
	case "disconnect":
		if msg.ConnectionID != nil {
			b.mu.Lock()
			target := host.connections[*msg.ConnectionID]
			b.mu.Unlock()
			if target != nil {
				b.closeConnection(host, target, true)
			}
		}
		return nil
	case "error":
		return b.handleSignalError(host, msg)
	default:
		return nil
	}
}

func (b *Bridge) handleReady(host *hostState, msg *serverMessage) error {
	b.mu.Lock()
	host.resumeToken = msg.ResumeToken
	host.attempts = 0
	b.clearReadyDeadlineLocked(host)
	b.settleMoveLocked(host, nil)
	host.iceServers = msg.IceServers
	var targets []*connection
	if msg.ConnectionID == nil {
		for _, c := range host.connections {
			targets = append(targets, c)
		}
	} else if c := host.connections[*msg.ConnectionID]; c != nil {
		targets = append(targets, c)
	}
	b.mu.Unlock()

	for _, c := range targets {
		if err := c.applyICEConfiguration(); err != nil {
			b.debugf("[ready!] %s %v", c.connectionID, err)
			b.failPeer(host, c, err.Error())
		}
	}
	// Any ready on the live socket means the Signal clock is online again.
	b.armClientReconfirm(host)
	if msg.ConnectionID == nil {
		b.emit(Event{Type: EventSignalReady, PeerID: host.peerID})
		b.armTurnRefresh(host, TurnRefreshInterval)
	}
	return nil
}

func (b *Bridge) handlePeerReady(host *hostState, msg *serverMessage) error {
	// The server re-announcing the session is the re-confirmation.
	b.mu.Lock()
	if msg.SessionID != "" {
		delete(host.unconfirmed, msg.SessionID)
		b.scheduleClientReconfirmLocked(host)
	}
	var bySession *connection
	for _, c := range host.connections {
		if c.sessionID == msg.SessionID {
			bySession = c
			break
		}
	}
	b.mu.Unlock()

	if msg.ConnectionID == nil {
		return nil
	}
	connectionID := *msg.ConnectionID

	// Resumed: re-key by sessionId without recreating a healthy peer. A
	// closed by-session peer is not healthy, so it falls through to the
	// fresh path below.
	if msg.Resumed && bySession != nil && !bySession.closed {
		b.mu.Lock()
		if bySession.connectionID != connectionID {
			delete(host.connections, bySession.connectionID)
			bySession.connectionID = connectionID
			host.connections[connectionID] = bySession
		}
		b.mu.Unlock()
		return nil
	}

	// Fresh: drop any connection holding this id or this session, then
	// create a new peer and announce it.
	b.mu.Lock()
	existing := host.connections[connectionID]
	var stale *connection
	if bySession != nil && bySession != existing {
		stale = bySession
	}
	b.mu.Unlock()
	if existing != nil {
		b.closeConnection(host, existing, true)
	}
	if stale != nil {
		b.closeConnection(host, stale, true)
	}

	peerID := newUUID()
	conn, err := newConnection(host, peerID, connectionID, msg.SessionID)
	if err != nil {
		return err
	}
	b.mu.Lock()
	host.connections[connectionID] = conn
	b.mu.Unlock()
	b.emit(Event{
		Type:   EventIncoming,
		PeerID: peerID,
		Incoming: &IncomingConnection{
			HostID:           host.peerID,
			ConnectionID:     connectionID,
			SessionID:        msg.SessionID,
			UserID:           msg.UserID,
			MembershipID:     msg.MembershipID,
			Role:             msg.Role,
			SessionExpiresAt: msg.SessionExpiresAt,
		},
	})
	return nil
}

func (b *Bridge) handleOffer(host *hostState, msg *serverMessage) error {
	connectionID := *msg.ConnectionID
	b.mu.Lock()
	target := host.connections[connectionID]
	b.mu.Unlock()
	if target == nil {
		b.debugf("[signal?] offer for unknown connection %s; ignored", connectionID)
		return nil
	}
	if err := target.ensurePC(); err != nil {
		return err
	}
	b.mu.Lock()
	pc := target.pc
	b.mu.Unlock()
	if pc == nil {
		return errors.New("webrtc: peer connection is not ready")
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: msg.SDP}); err != nil {
		return fmt.Errorf("webrtc: set remote description: %w", err)
	}
	target.flushRemoteCandidates()
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return fmt.Errorf("webrtc: create answer: %w", err)
	}
	// Pion applies the description without waiting for gathering (unlike
	// werift): send the applied answer immediately (trickle) and let the
	// transports start; gathering keeps running in the background.
	if err := pc.SetLocalDescription(answer); err != nil {
		return fmt.Errorf("webrtc: set local description: %w", err)
	}
	sdp := answer.SDP
	if desc := pc.LocalDescription(); desc != nil && desc.SDP != "" {
		sdp = desc.SDP
	}
	host.sendSignal(answerMessage(connectionID, sdp))
	b.mu.Lock()
	target.answerSent = true
	b.mu.Unlock()
	target.flushLocalCandidates()
	return nil
}

func (b *Bridge) handleAnswer(host *hostState, msg *serverMessage) error {
	connectionID := *msg.ConnectionID
	b.mu.Lock()
	target := host.connections[connectionID]
	var pc *webrtc.PeerConnection
	if target != nil {
		pc = target.pc
	}
	b.mu.Unlock()
	if target == nil || pc == nil {
		return nil
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: msg.SDP}); err != nil {
		return fmt.Errorf("webrtc: set remote description: %w", err)
	}
	target.flushRemoteCandidates()
	return nil
}

func (b *Bridge) handleICECandidate(host *hostState, msg *serverMessage) error {
	connectionID := *msg.ConnectionID
	b.mu.Lock()
	target := host.connections[connectionID]
	b.mu.Unlock()
	if target == nil {
		return nil
	}
	candidate := webrtc.ICECandidateInit{
		Candidate:     msg.Candidate,
		SDPMid:        msg.SDPMid,
		SDPMLineIndex: sdpMLineIndexToUint16(msg.SDPMLineIndex),
	}
	b.mu.Lock()
	pc := target.pc
	var remoteDesc *webrtc.SessionDescription
	if pc != nil {
		remoteDesc = pc.RemoteDescription()
	}
	b.mu.Unlock()
	if pc == nil || remoteDesc == nil {
		b.mu.Lock()
		target.pendingRemote = append(target.pendingRemote, candidate)
		b.mu.Unlock()
		return nil
	}
	// Late or duplicate candidates fail in pion and are ignored.
	_ = pc.AddICECandidate(candidate)
	return nil
}

func sdpMLineIndexToUint16(n *int) *uint16 {
	if n == nil {
		return nil
	}
	v := uint16(*n)
	return &v
}

func (b *Bridge) handleSignalError(host *hostState, msg *serverMessage) error {
	if msg.Code == "rate_limited" {
		b.mu.Lock()
		host.retryAt = time.Now().Add(SignalRateLimitHold)
		b.mu.Unlock()
	}
	terminal := isTerminalSignalCode(msg.Code)
	b.emit(Event{Type: EventError, PeerID: host.peerID, Code: msg.Code, Message: msg.Message, Terminal: terminal})
	if terminal {
		b.mu.Lock()
		b.settleMoveLocked(host, errors.New(msg.Message))
		b.mu.Unlock()
		b.closeHost(host, msg.Message)
	}
	return nil
}

// --- move -----------------------------------------------------------------------

// settleMoveLocked resolves or rejects a pending move. Called with b.mu held.
func (b *Bridge) settleMoveLocked(host *hostState, err error) {
	mv := host.move
	if mv == nil {
		return
	}
	host.move = nil
	if mv.timer != nil {
		mv.timer.Stop()
		mv.timer = nil
	}
	mv.err = err
	close(mv.done)
}

// settleMove resolves or rejects a pending move from any goroutine.
func (b *Bridge) settleMove(host *hostState, mv *moveState, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if host.move != mv {
		return
	}
	b.settleMoveLocked(host, err)
}

// --- teardown --------------------------------------------------------------------

// closeConnection tears one peer down. Idempotent; safe from any goroutine.
func (b *Bridge) closeConnection(host *hostState, conn *connection, notify bool) {
	b.mu.Lock()
	if conn.closed {
		b.mu.Unlock()
		return
	}
	conn.closed = true
	var channels []*webrtc.DataChannel
	for _, ch := range conn.channels {
		channels = append(channels, ch)
	}
	conn.channels = make(map[ChannelKind]*webrtc.DataChannel)
	conn.decoders = make(map[ChannelKind]*PayloadDecoder)
	pc := conn.pc
	conn.pc = nil
	delete(host.connections, conn.connectionID)
	if conn.sessionID != "" {
		if _, ok := host.unconfirmed[conn.sessionID]; ok {
			delete(host.unconfirmed, conn.sessionID)
			b.scheduleClientReconfirmLocked(host)
		}
	}
	b.mu.Unlock()

	for _, ch := range channels {
		_ = ch.Close()
	}
	if pc != nil {
		_ = pc.Close()
	}
	if notify {
		b.emit(Event{Type: EventDisconnected, PeerID: conn.peerID})
	}
}

// closeHost tears a whole host down: timers, peers, socket, registry.
func (b *Bridge) closeHost(host *hostState, reason string) {
	b.mu.Lock()
	if host.closed {
		b.mu.Unlock()
		return
	}
	host.closed = true
	b.settleMoveLocked(host, errors.New(reason))
	if host.reconnectTimer != nil {
		host.reconnectTimer.Stop()
		host.reconnectTimer = nil
	}
	b.clearReadyDeadlineLocked(host)
	b.clearTurnRefreshLocked(host)
	if host.reconfirmTimer != nil {
		host.reconfirmTimer.Stop()
		host.reconfirmTimer = nil
	}
	host.reconfirmStartedAt = nil
	host.unconfirmed = make(map[string]time.Duration)
	conns := make([]*connection, 0, len(host.connections))
	for _, c := range host.connections {
		conns = append(conns, c)
	}
	conn := host.conn
	host.conn = nil
	delete(b.hosts, host.peerID)
	b.mu.Unlock()

	for _, c := range conns {
		b.closeConnection(host, c, true)
	}
	b.emit(Event{Type: EventDisconnected, PeerID: host.peerID})
	if conn != nil {
		_ = conn.Close()
	}
}

// ensurePC creates the pion peer connection when a record has none
// (defensive: peer-ready normally creates it).
func (c *connection) ensurePC() error {
	b := c.host.bridge
	b.mu.Lock()
	if c.pc != nil || c.closed {
		b.mu.Unlock()
		return nil
	}
	config := c.host.iceConfiguration()
	b.mu.Unlock()
	pc, err := b.newPC(config)
	if err != nil {
		return fmt.Errorf("webrtc: create peer connection: %w", err)
	}
	pc.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		c.onICECandidate(candidate)
	})
	pc.OnDataChannel(func(channel *webrtc.DataChannel) {
		c.onDataChannel(channel)
	})
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		c.onConnectionStateChange(state)
	})
	b.mu.Lock()
	if c.closed {
		b.mu.Unlock()
		_ = pc.Close()
		return errors.New("webrtc: connection closed while creating peer connection")
	}
	c.pc = pc
	b.mu.Unlock()
	return nil
}

// newUUID returns a random UUID (v4) for peer ids.
func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
