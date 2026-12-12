package remote

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/push"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// hostPeerID is the only peer id the bridge accepts for a Signal host
// connection (webrtc.Bridge.Connect documents it).
const hostPeerID = "host"

// reconnectDelay is the sleep between a lost socket and the next ticket
// (Rust remote.rs: 5s). Terminal errors wait longer (terminalRetryDelay)
// before the next attempt.
const (
	reconnectDelay     = 5 * time.Second
	terminalRetryDelay = 10 * time.Second
	signalProbeTimeout = 10 * time.Second
	signalProbeTries   = 3
)

// Phase mirrors the fork's HeadlessRemoteStatus phases
// (headless-remote-host.ts).
type Phase string

const (
	PhaseUnconfigured Phase = "unconfigured"
	PhaseSignedOut    Phase = "signed_out"
	PhaseIdle         Phase = "idle"
	PhaseConnecting   Phase = "connecting"
	PhaseOnline       Phase = "online"
	PhaseError        Phase = "error"
)

// Status is the remote status shape (fork HeadlessRemoteStatus).
type Status struct {
	Phase       Phase  `json:"phase"`
	HostID      string `json:"hostId"`
	HostName    string `json:"hostName"`
	SignalURL   string `json:"signalUrl"`
	SignalReady bool   `json:"signalReady"`
	Peers       int    `json:"peers"`
	Message     string `json:"message,omitempty"`
}

// bridge is the seam the glue drives: the *webrtc.Bridge satisfies it
// exactly, and tests inject a fake. MoveSignal is deliberately NOT part
// of the seam: the glue reconnects with Stop+Connect (a fresh ticket
// per reconnect, Rust parity) because the bridge's internal reconnect
// reuses the same token and its timer races MoveSignal.
type bridge interface {
	Start()
	Stop()
	Connect(peerID, signalURL, token string) error
	Disconnect(peerID string)
	DisconnectPeer(peerID string)
	Send(peerID string, channel webrtc.ChannelKind, data any) error
}

// peerState is one connected phone: its Signal identity, the DTLS
// fingerprints from the connected binding, the auth handshake state and
// the event sequence. Glue.mu guards peer state except for nextSeq,
// which is guarded by eventMu.
type peerState struct {
	peerID       string
	connectionID string
	sessionID    string
	userID       string
	membershipID string
	role         string

	authenticated bool
	caps          []string
	clientNonce   string
	hostNonce     string
	clientPubPEM  string
	clientFP      string
	hostFP        string

	// Serializes the event channel writes, including the auth reset.
	// Never acquire this while holding Glue.mu.
	eventMu sync.Mutex
	nextSeq int
}

// Config builds a Glue. Account, Router and Files are required; Logf is
// optional. Bridge is the test seam: nil creates the real webrtc.Bridge.
// Push is optional (nil = no held-event flush on peer disconnect);
// when set, the glue notifies it on auth (Reconnected) and on peer
// drop (Disconnected). ReconnectDelay and TerminalRetryDelay tune the
// lifecycle sleeps (zero = the Rust-parity defaults of 5s and 10s);
// tests set them short.
type Config struct {
	Account            Account
	Router             *teamapi.Router
	Files              *files.Store
	Push               *push.Service
	Logf               func(format string, args ...any)
	Bridge             bridge
	ReconnectDelay     time.Duration
	TerminalRetryDelay time.Duration
	// WorkDir is the host work directory (agent workspaces under
	// <WorkDir>/Agents/<id>, shared files under <WorkDir>/Shared) —
	// the workspace-files REF routes resolve against it.
	WorkDir string
}

// Glue is the production remote glue: a webrtc.Handler that owns one
// bridge host and one Signal socket, dispatches RPC to the Team API
// Router, broadcasts turn/system events to authenticated peers and
// moves files through the daemon's files.Store.
type Glue struct {
	account Account
	router  *teamapi.Router
	files   *files.Store
	push    *push.Service
	extras  *extras.Service
	workDir string
	logf    func(format string, args ...any)

	// onPeerCapabilities, when set, fires with the capability list a
	// peer claimed on a frame (peerContext). The daemon wires it to
	// the turn driver so per-turn ACP clients arm permission holds.
	onPeerCapabilities func(caps []string)

	// syncTransport, when set, consumes sync-v1 event-control frames
	// on the events channel (sync_transport.go).
	syncTransport *SyncTransport

	// instanceTransfer, when set, serves the instance-transfer binary
	// REF routes (instance_binary.go).
	instanceTransfer InstanceTransferBinaryService

	// debugProbe records sent events and the last peer's claims for
	// the Camada 1 debug gateway (debug_probe.go).
	debugProbe *DebugProbe

	b bridge

	reconnectDelay     time.Duration
	terminalRetryDelay time.Duration

	mu          sync.Mutex
	peers       map[string]*peerState
	phase       Phase
	message     string
	signalURL   string
	signalReady bool

	ctx      context.Context
	cancel   context.CancelFunc
	stopCh   chan struct{}
	stopOnce sync.Once
	running  bool

	// signalCh carries Signal-level bridge events to the run loop
	// (ready/closed/go-away/signal errors). Buffered so the bridge's
	// emit path never blocks on the glue.
	signalCh chan webrtc.Event
}

// NewGlue builds the glue. It returns nil when there is no signed-in
// account to serve (the daemon then stays control-socket-only).
func NewGlue(cfg Config) *Glue {
	if cfg.Account == nil || cfg.Router == nil || cfg.Files == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	g := &Glue{
		account:    cfg.Account,
		router:     cfg.Router,
		files:      cfg.Files,
		push:       cfg.Push,
		workDir:    cfg.WorkDir,
		logf:       cfg.Logf,
		peers:      make(map[string]*peerState),
		debugProbe: NewDebugProbe(0),
		phase:      PhaseUnconfigured,
		ctx:        ctx,
		cancel:     cancel,
		stopCh:     make(chan struct{}),
		signalCh:   make(chan webrtc.Event, 16),
	}
	g.reconnectDelay = cfg.ReconnectDelay
	if g.reconnectDelay <= 0 {
		g.reconnectDelay = reconnectDelay
	}
	g.terminalRetryDelay = cfg.TerminalRetryDelay
	if g.terminalRetryDelay <= 0 {
		g.terminalRetryDelay = terminalRetryDelay
	}
	if cfg.Bridge != nil {
		g.b = cfg.Bridge
	} else {
		g.b = webrtc.New(g, webrtc.Options{
			Logf: cfg.Logf,
		})
	}
	return g
}

// Start starts the bridge and the Signal run loop. It never blocks boot:
// the loop runs in its own goroutine and the first ticket/connect
// happens there.
func (g *Glue) Start() {
	g.mu.Lock()
	if g.running {
		g.mu.Unlock()
		return
	}
	g.running = true
	g.mu.Unlock()
	g.b.Start()
	go g.run()
}

// Stop stops the run loop and the bridge. It is safe to call twice.
func (g *Glue) Stop() {
	g.stopOnce.Do(func() {
		close(g.stopCh)
		g.cancel()
	})
	g.b.Stop()
	g.mu.Lock()
	g.running = false
	g.mu.Unlock()
}

// Status returns the current remote status (fork HeadlessRemoteStatus
// shape).
func (g *Glue) Status() Status {
	g.mu.Lock()
	defer g.mu.Unlock()
	return Status{
		Phase:       g.phase,
		HostID:      g.account.HostID(),
		HostName:    g.account.HostName(),
		SignalURL:   g.signalURL,
		SignalReady: g.signalReady,
		Peers:       len(g.peers),
		Message:     g.message,
	}
}

// DebugProbe returns the bridge debug probe (nil-receiver safe).
func (g *Glue) DebugProbe() *DebugProbe {
	if g == nil {
		return nil
	}
	return g.debugProbe
}

func (g *Glue) log(format string, args ...any) {
	if g.logf != nil {
		g.logf(format, args...)
	}
}

func (g *Glue) setPhase(phase Phase, message string) {
	g.mu.Lock()
	g.phase = phase
	g.message = message
	g.mu.Unlock()
}

func (g *Glue) setSignalReady(ready bool) {
	g.mu.Lock()
	g.signalReady = ready
	g.mu.Unlock()
}

func (g *Glue) setSignalURL(u string) {
	g.mu.Lock()
	g.signalURL = u
	g.mu.Unlock()
}

func (g *Glue) signalURLNow() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.signalURL
}

// sleepOrStop sleeps d unless the glue stops; it reports false on stop.
func (g *Glue) sleepOrStop(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-g.stopCh:
		return false
	case <-timer.C:
		return true
	}
}

// run is the Signal lifecycle loop (Rust remote.rs parity): register
// when signed in, take a ticket, connect; a closed socket reconnects
// with a fresh ticket; terminal errors become phase error and retry
// after 10s. The bridge's internal reconnect (same token) is always
// pre-empted or superseded by Connect, which closes the old host and
// cancels its reconnect timer.
func (g *Glue) run() {
	failedURL := ""
outer:
	for {
		select {
		case <-g.stopCh:
			return
		default:
		}
		if g.account.State() != "signed_in" {
			g.setPhase(PhaseSignedOut, "")
			g.setSignalReady(false)
			if !g.sleepOrStop(g.reconnectDelay) {
				return
			}
			continue
		}
		signalURL, ticket, err := g.account.IssueTicket(g.ctx, failedURL)
		if err != nil {
			// Never log the ticket (or the error, which may quote it).
			g.log("remote: issue ticket failed")
			g.setPhase(PhaseError, "could not take a Signal ticket")
			if !g.sleepOrStop(g.reconnectDelay) {
				return
			}
			continue
		}
		failedURL = ""
		// Health probe: a home that never answers /health/ready is
		// reported once with failedSignalURL so the service can hand
		// out a different home. One re-ticket at most; the bridge's
		// ready deadline is the backstop, so connect anyway.
		if g.probeHealth(signalURL) == probeFailed {
			if u2, t2, err := g.account.IssueTicket(g.ctx, signalURL); err == nil {
				signalURL, ticket = u2, t2
			}
		}
		g.setSignalURL(signalURL)
		g.setPhase(PhaseConnecting, "")
		if err := g.b.Connect(hostPeerID, signalURL, ticket); err != nil {
			g.log("remote: bridge connect failed: %v", err)
			g.setPhase(PhaseError, "could not connect to Signal")
			if !g.sleepOrStop(g.reconnectDelay) {
				return
			}
			continue
		}
		// Drain stale signal events queued before this Connect (an
		// old dial goroutine can still emit signal_unavailable after
		// its host was closed).
		for {
			select {
			case <-g.signalCh:
			default:
				goto drained
			}
		}
	drained:
		for {
			select {
			case <-g.stopCh:
				return
			case ev := <-g.signalCh:
				switch ev.Type {
				case webrtc.EventSignalReady:
					g.setPhase(PhaseOnline, "")
					g.setSignalReady(true)
					g.log("remote: online (Signal ready, host %s)", g.account.HostID())
				case webrtc.EventHostWaiting:
					// Connected to Signal but not announced yet; the
					// ready event is what marks us online.
					g.setPhase(PhaseConnecting, "")
				case webrtc.EventSignalGoAway:
					// The home drains: re-ticket at once, naming the
					// failing home so the service hands out another.
					failedURL = g.signalURLNow()
					continue outer
				case webrtc.EventSignalClosed:
					g.setSignalReady(false)
					if ev.Terminal {
						g.setPhase(PhaseError, "Signal closed the connection ("+ev.Code+")")
						if !g.sleepOrStop(g.terminalRetryDelay) {
							return
						}
					} else {
						g.setPhase(PhaseIdle, "Signal reconnecting")
						if !g.sleepOrStop(g.reconnectDelay) {
							return
						}
					}
					continue outer
				case webrtc.EventError:
					if !isSignalErrorCode(ev.Code) {
						// Peer-level error (e.g. a malformed data
						// frame): the peer is already closed by the
						// bridge; the socket stays up.
						g.log("remote: peer error %s: %s", ev.Code, ev.Message)
						continue
					}
					g.setSignalReady(false)
					if ev.Code == "signal_unavailable" {
						// Dial failed; the bridge will retry with
						// the same token — pre-empt it with a fresh
						// ticket.
						g.setPhase(PhaseIdle, "Signal reconnecting")
						if !g.sleepOrStop(g.reconnectDelay) {
							return
						}
						continue outer
					}
					if ev.Terminal {
						g.setPhase(PhaseError, "Signal error "+ev.Code+": "+ev.Message)
						if !g.sleepOrStop(g.terminalRetryDelay) {
							return
						}
						continue outer
					}
					// Non-terminal signal error (rate_limited,
					// permission_denied): the socket stays up.
					g.log("remote: signal error %s: %s", ev.Code, ev.Message)
				}
			}
		}
	}
}

// isSignalErrorCode reports whether an EventError code is Signal-level
// (a dial failure or a code from the Signal protocol's error set). A
// "protocol_error" from a malformed data-channel frame is peer-level
// and must never kill the socket.
func isSignalErrorCode(code string) bool {
	switch code {
	case "signal_unavailable",
		"authentication_required", "invalid_message", "host_unavailable",
		"host_busy", "permission_denied", "rate_limited", "session_revoked":
		return true
	}
	return false
}

// probeOutcome is the result of the Signal health probe.
type probeOutcome int

const (
	probeOK probeOutcome = iota
	probeFailed
)

// probeHealth GETs {httpOrigin(signalURL)}/health/ready with a 10s
// timeout, up to 3 attempts. Any 2xx is OK; anything else is failed.
func (g *Glue) probeHealth(signalURL string) probeOutcome {
	u, err := url.Parse(signalURL)
	if err != nil {
		return probeFailed
	}
	scheme := "https"
	if u.Scheme == "ws" {
		scheme = "http"
	}
	origin := (&url.URL{Scheme: scheme, Host: u.Host}).String()
	client := &http.Client{Timeout: signalProbeTimeout}
	for i := 0; i < signalProbeTries; i++ {
		req, err := http.NewRequestWithContext(g.ctx, http.MethodGet, origin+"/health/ready", nil)
		if err != nil {
			return probeFailed
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return probeOK
			}
		}
		select {
		case <-g.stopCh:
			return probeFailed
		case <-time.After(time.Second):
		}
	}
	return probeFailed
}

// OnEvent implements webrtc.Handler. It is called without the bridge
// lock held, so it may call back into the Bridge. Data-channel frames
// are never handled inline here: RPC frames run in their own goroutine
// per frame (a chat turn blocks its RPC up to 240s in the Router, and
// an interrupt on the same channel must still get through), while file
// frames are fast store operations handled in order.
func (g *Glue) OnEvent(ev webrtc.Event) {
	switch ev.Type {
	case webrtc.EventIncoming:
		g.onIncoming(ev)
	case webrtc.EventConnected:
		g.onConnected(ev)
	case webrtc.EventDisconnected:
		g.onDisconnected(ev)
	case webrtc.EventSignalReady, webrtc.EventSignalClosed,
		webrtc.EventSignalGoAway, webrtc.EventHostWaiting,
		webrtc.EventError:
		select {
		case g.signalCh <- ev:
		default:
			g.log("remote: signal event dropped (queue full): %s", ev.Type)
		}
	case webrtc.EventData:
		if debugFramesLog {
			kind, size := traceInboundFrame(ev.Data)
			g.log("wire in channel=%s type=%s bytes=%d", ev.Channel, kind, size)
		}
		switch ev.Channel {
		case webrtc.ChannelRPC:
			text, ok := ev.Data.(string)
			if !ok {
				return
			}
			go g.handleRPC(ev.PeerID, text)
		case webrtc.ChannelFiles:
			switch data := ev.Data.(type) {
			case string:
				g.handleFileText(ev.PeerID, data)
			case []byte:
				g.handleFileChunk(ev.PeerID, data)
			}
		case webrtc.ChannelEvents:
			g.handleSyncEventsFrame(ev.PeerID, ev.Data)
		}
	case webrtc.EventAccountProfileChanged, webrtc.EventAccountServersChanged:
		// The account client owns re-registration; the glue only logs.
		// (PERGUNTA: should servers-changed force a re-ticket?)
		g.log("remote: account event %s", ev.Type)
	}
}

func (g *Glue) onIncoming(ev webrtc.Event) {
	if ev.Incoming == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.peers[ev.PeerID] = &peerState{
		peerID:       ev.PeerID,
		connectionID: ev.Incoming.ConnectionID,
		sessionID:    ev.Incoming.SessionID,
		userID:       ev.Incoming.UserID,
		membershipID: ev.Incoming.MembershipID,
		role:         ev.Incoming.Role,
	}
}

func (g *Glue) onConnected(ev webrtc.Event) {
	if ev.Binding == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if p, ok := g.peers[ev.PeerID]; ok {
		// LocalFingerprint is the host's DTLS fingerprint (hostFP);
		// RemoteFingerprint is the phone's (clientFP).
		p.hostFP = ev.Binding.LocalFingerprint
		p.clientFP = ev.Binding.RemoteFingerprint
	}
}

func (g *Glue) onDisconnected(ev webrtc.Event) {
	g.mu.Lock()
	p, ok := g.peers[ev.PeerID]
	// Purge the peer state when the connection drops; pending RPC
	// responses to a dead peer are dropped by Send failing silently.
	delete(g.peers, ev.PeerID)
	g.mu.Unlock()
	g.syncPeerDisconnected(ev.PeerID)

	// The session's path is lost: held events flush to a push.
	// Nil push or unauthenticated peer (no session) = no-op.
	if ok && g.push != nil && p.sessionID != "" {
		g.push.Disconnected(p.sessionID)
	}
}

// peer returns the peer state or nil (caller must not hold Glue.mu
// across blocking calls with the result).
func (g *Glue) peer(peerID string) *peerState {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.peers[peerID]
}

// sendJSON sends one JSON text frame on a peer channel.
func (g *Glue) sendJSON(peerID string, channel webrtc.ChannelKind, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	_ = g.b.Send(peerID, channel, string(raw))
}

// randNonce returns 32 random bytes as base64url (auth nonces; the
// Bun host uses randomBytes(32), and the v2 auth-frame decoder accepts
// 16..128 decoded bytes for each nonce).
func randNonce() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}
