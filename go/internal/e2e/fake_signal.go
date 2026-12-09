package e2e

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
	"github.com/gorilla/websocket"
)

// FakeSignal is the offline stand-in for the OpenBot account API + Signal
// gateway, mirroring examples/fake_account_signal.rs (branch `rust`).
//
// It serves exactly the endpoints the host needs for the remote path:
//
//	POST /v1/auth/access-token        -> { accessToken }
//	POST /v2/remote/hosts/register    -> { machineToken }
//	POST /v2/remote/hosts/{id}/ticket -> { ticket, signalUrl } (host JWT)
//	GET  /.well-known/jwks.json       -> JWKS of the ES256 ticket key
//	GET  /sim/ticket                  -> client ticket + identity for the Phone
//	GET  /health/ready                -> { ok: true }
//
// and a Signal websocket (`/signal`) in single-host/single-client mode: it
// accepts the host `hello`, sends `ready`, and on the first client message
// sends `peer-ready` and relays `offer`/`answer`/`ice-candidate`/
// `disconnect` between the two sockets, keyed by the offer's `connectionId`.
//
// Nothing here talks to the internet or to a real account. Tickets are
// ES256 JWTs signed with a P-256 key generated at startup (never committed).
const (
	fakeSignalKID      = "sim-key-1"
	fakeSignalAudience = "openbot-remote"
)

// FakeSignal is a fake account + Signal gateway for one host.
type FakeSignal struct {
	hostID       string
	hostName     string
	sessionID    string
	userID       string
	membershipID string
	role         string
	sessionExp   int64 // unix seconds

	clientSeed   []byte
	clientPubPEM string

	ticketKey *ecdsa.PrivateKey

	server *httptest.Server

	mu            sync.Mutex
	hostConn      *websocket.Conn
	clientConn    *websocket.Conn
	hostWriteMu   sync.Mutex
	clientWriteMu sync.Mutex
	peerReadySent bool
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		// crypto/rand failing is fatal for a test harness; fall back to a
		// deterministic pattern rather than returning short randomness.
		for i := range b {
			b[i] = byte(i * 31)
		}
	}
	return b
}

func randHex(n int) string {
	const hexdigits = "0123456789abcdef"
	b := randBytes(n)
	out := make([]byte, 2*n)
	for i, v := range b {
		out[2*i] = hexdigits[v>>4]
		out[2*i+1] = hexdigits[v&0x0f]
	}
	return string(out)
}

func nowSecs() int64 { return time.Now().Unix() }

// NewFakeSignal builds a fake account + Signal gateway for one host. The
// ES256 ticket key and the client Ed25519 identity are generated per run.
func NewFakeSignal(hostID string) (*FakeSignal, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("e2e: generate ticket key: %w", err)
	}
	seed := randBytes(32)
	signing := ed25519.NewKeyFromSeed(seed)
	f := &FakeSignal{
		hostID:       hostID,
		hostName:     "SimHost",
		sessionID:    "sess-" + randHex(8),
		userID:       "user-" + randHex(6),
		membershipID: "member-" + randHex(6),
		role:         "owner",
		sessionExp:   nowSecs() + 3600,
		clientSeed:   seed,
		clientPubPEM: webrtc.SPKIPEM(signing.Public().(ed25519.PublicKey)),
		ticketKey:    key,
	}
	return f, nil
}

// Start serves the fake account HTTP API and the Signal websocket on a
// loopback port. It must be called before HTTPURL/WSURL are used.
func (f *FakeSignal) Start() {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/auth/access-token", f.handleAccessToken)
	mux.HandleFunc("/v2/remote/hosts/register", f.handleRegister)
	mux.HandleFunc("/v2/remote/hosts/", f.handleTicket)
	mux.HandleFunc("/.well-known/jwks.json", f.handleJWKS)
	mux.HandleFunc("/sim/ticket", f.handleSimTicket)
	mux.HandleFunc("/health/ready", f.handleHealth)
	mux.HandleFunc("/signal", f.handleSignal)
	f.server = httptest.NewServer(mux)
}

// Close stops the fake Signal gateway and its websocket peers.
func (f *FakeSignal) Close() {
	f.mu.Lock()
	host, client := f.hostConn, f.clientConn
	f.mu.Unlock()
	if host != nil {
		_ = host.Close()
	}
	if client != nil {
		_ = client.Close()
	}
	if f.server != nil {
		f.server.Close()
	}
}

// DropHost closes the host Signal socket server-side, simulating a
// dropped gateway connection. The host must reconnect with a fresh
// ticket; the phone re-pairs after that.
func (f *FakeSignal) DropHost() {
	f.mu.Lock()
	conn := f.hostConn
	f.hostConn = nil
	f.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

// HTTPURL is the fake account base URL (http://127.0.0.1:port).
func (f *FakeSignal) HTTPURL() string { return f.server.URL }

// WSURL is the fake Signal websocket URL (ws://127.0.0.1:port/signal).
func (f *FakeSignal) WSURL() string {
	return "ws" + strings.TrimPrefix(f.server.URL, "http") + "/signal"
}

// SessionID is the simulated remote session id.
func (f *FakeSignal) SessionID() string { return f.sessionID }

// HostID is the simulated host id.
func (f *FakeSignal) HostID() string { return f.hostID }

// ClientSeed is the 32-byte Ed25519 seed of the simulated phone identity.
func (f *FakeSignal) ClientSeed() []byte {
	out := make([]byte, len(f.clientSeed))
	copy(out, f.clientSeed)
	return out
}

// ClientPubPEM is the SPKI PEM public key of the simulated phone identity.
func (f *FakeSignal) ClientPubPEM() string { return f.clientPubPEM }

func (f *FakeSignal) writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (f *FakeSignal) handleAccessToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	f.writeJSON(w, map[string]any{"accessToken": "sim-bearer-token"})
}

func (f *FakeSignal) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	f.writeJSON(w, map[string]any{"machineToken": "sim-machine-token"})
}

// baseClaims is the shared ES256 ticket claim set (fake_account_signal.rs).
func (f *FakeSignal) baseClaims(role string) map[string]any {
	return map[string]any{
		"aud":              fakeSignalAudience,
		"jti":              "jti-" + randHex(8),
		"sessionId":        f.sessionID,
		"hostId":           f.hostID,
		"userId":           f.userID,
		"membershipId":     f.membershipID,
		"role":             role,
		"authEpoch":        0,
		"protocolMinimum":  1,
		"protocolMaximum":  1,
		"sessionExpiresAt": f.sessionExp,
		"iat":              nowSecs(),
		"exp":              f.sessionExp,
	}
}

// HostTicket signs a host ticket (role "host").
func (f *FakeSignal) HostTicket() (string, error) {
	return signES256(f.ticketKey, fakeSignalKID, f.baseClaims("host"))
}

// ClientTicket signs a client ticket (role + clientPublicKey).
func (f *FakeSignal) ClientTicket() (string, error) {
	claims := f.baseClaims(f.role)
	claims["clientPublicKey"] = f.clientPubPEM
	return signES256(f.ticketKey, fakeSignalKID, claims)
}

// JWKS returns the JWKS document of the ES256 ticket key.
func (f *FakeSignal) JWKS() map[string]any {
	return jwksDocument(fakeSignalKID, &f.ticketKey.PublicKey)
}

func (f *FakeSignal) handleTicket(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Path: /v2/remote/hosts/{id}/ticket (parsed by hand; no mux pattern).
	rest := strings.TrimPrefix(r.URL.Path, "/v2/remote/hosts/")
	if !strings.HasSuffix(rest, "/ticket") {
		http.NotFound(w, r)
		return
	}
	hostID := strings.TrimSuffix(rest, "/ticket")
	ticket, err := f.HostTicket()
	if err != nil {
		http.Error(w, "ticket signing failed", http.StatusInternalServerError)
		return
	}
	f.writeJSON(w, map[string]any{
		"ticket":    ticket,
		"signalUrl": f.WSURL(),
		"hostId":    hostID,
	})
}

func (f *FakeSignal) handleJWKS(w http.ResponseWriter, r *http.Request) {
	f.writeJSON(w, f.JWKS())
}

func (f *FakeSignal) handleSimTicket(w http.ResponseWriter, r *http.Request) {
	ticket, err := f.ClientTicket()
	if err != nil {
		http.Error(w, "ticket signing failed", http.StatusInternalServerError)
		return
	}
	f.writeJSON(w, map[string]any{
		"ticket":           ticket,
		"signalUrl":        f.WSURL(),
		"hostId":           f.hostID,
		"hostName":         f.hostName,
		"hostPublicKey":    "",
		"sessionId":        f.sessionID,
		"userId":           f.userID,
		"membershipId":     f.membershipID,
		"role":             f.role,
		"sessionExpiresAt": f.sessionExp * 1000,
		"clientPublicKey":  f.clientPubPEM,
		"clientSeed":       b64url(f.clientSeed),
	})
}

func (f *FakeSignal) handleHealth(w http.ResponseWriter, r *http.Request) {
	f.writeJSON(w, map[string]any{"ok": true})
}

func (f *FakeSignal) readyFrame() []byte {
	return []byte(`{"version":1,"type":"ready","connectionId":null,"resumeToken":"sim-resume-token","iceServers":[],"reconnectGraceMs":30000}`)
}

func (f *FakeSignal) peerReadyFrame(connectionID string) []byte {
	body, _ := json.Marshal(map[string]any{
		"version":          1,
		"type":             "peer-ready",
		"connectionId":     connectionID,
		"sessionId":        f.sessionID,
		"userId":           f.userID,
		"membershipId":     f.membershipID,
		"role":             f.role,
		"sessionExpiresAt": f.sessionExp * 1000,
		"resumed":          false,
	})
	return body
}

func (f *FakeSignal) handleSignal(w http.ResponseWriter, r *http.Request) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	go f.serveConn(conn)
}

func (f *FakeSignal) writeTo(conn *websocket.Conn, raw []byte) error {
	f.mu.Lock()
	isHost := conn == f.hostConn
	f.mu.Unlock()
	if isHost {
		f.hostWriteMu.Lock()
		defer f.hostWriteMu.Unlock()
	} else {
		f.clientWriteMu.Lock()
		defer f.clientWriteMu.Unlock()
	}
	return conn.WriteMessage(websocket.TextMessage, raw)
}

func (f *FakeSignal) serveConn(conn *websocket.Conn) {
	// First message must be the hello; it identifies the peer.
	_, raw, err := conn.ReadMessage()
	if err != nil {
		_ = conn.Close()
		return
	}
	var hello struct {
		Peer string `json:"peer"`
	}
	if err := json.Unmarshal(raw, &hello); err != nil {
		_ = conn.Close()
		return
	}
	f.mu.Lock()
	if hello.Peer == "host" {
		f.hostConn = conn
		// A (re)connecting host gets the live sessions re-announced,
		// like the real gateway: the next client message triggers a
		// fresh peer-ready.
		f.peerReadySent = false
	} else {
		f.clientConn = conn
	}
	f.mu.Unlock()
	if err := f.writeTo(conn, f.readyFrame()); err != nil {
		_ = conn.Close()
		return
	}
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var msg struct {
			Type         string `json:"type"`
			ConnectionID string `json:"connectionId"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		f.mu.Lock()
		isHost := conn == f.hostConn
		other := f.clientConn
		if !isHost {
			other = f.hostConn
		}
		needPeerReady := false
		if !isHost && !f.peerReadySent {
			f.peerReadySent = true
			needPeerReady = true
		}
		f.mu.Unlock()
		if needPeerReady && other != nil {
			cid := msg.ConnectionID
			if cid == "" {
				cid = "sim-connection"
			}
			_ = f.writeTo(other, f.peerReadyFrame(cid))
		}
		if other != nil {
			_ = f.writeTo(other, raw)
		}
	}
}
