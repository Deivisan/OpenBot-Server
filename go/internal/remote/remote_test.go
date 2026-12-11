package remote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// fakeBridge records what the glue asks the bridge to do. It never
// dials anything: the test drives glue.OnEvent directly.
type fakeBridge struct {
	mu             sync.Mutex
	sent           []fakeSent
	connects       []fakeConnect
	disconnectPeer []string
	disconnects    []string
	started        bool
	stopped        bool
}

type fakeSent struct {
	peerID  string
	channel webrtc.ChannelKind
	data    any // string or []byte
}

type fakeConnect struct {
	peerID    string
	signalURL string
	token     string
}

func (f *fakeBridge) Start() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = true
}

func (f *fakeBridge) Stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
}

func (f *fakeBridge) Connect(peerID, signalURL, token string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connects = append(f.connects, fakeConnect{peerID, signalURL, token})
	return nil
}

func (f *fakeBridge) Disconnect(peerID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disconnects = append(f.disconnects, peerID)
}

func (f *fakeBridge) DisconnectPeer(peerID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disconnectPeer = append(f.disconnectPeer, peerID)
}

func (f *fakeBridge) Send(peerID string, channel webrtc.ChannelKind, data any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, fakeSent{peerID, channel, data})
	return nil
}

// sentFrames returns the JSON text frames sent on a channel as maps.
func (f *fakeBridge) sentFrames(channel webrtc.ChannelKind) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, s := range f.sent {
		if s.channel != channel {
			continue
		}
		text, ok := s.data.(string)
		if !ok {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(text), &m); err == nil {
			out = append(out, m)
		}
	}
	return out
}

func (f *fakeBridge) sentBytes(channel webrtc.ChannelKind) [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]byte
	for _, s := range f.sent {
		if s.channel != channel {
			continue
		}
		if b, ok := s.data.([]byte); ok {
			out = append(out, b)
		}
	}
	return out
}

// fakeAccount is an Account with a fixed host identity and a fixed
// client ticket. VerifyClientTicket attests the host id, the session
// id the test sets, the owner role and the client public key.
type fakeAccount struct {
	mu           sync.Mutex
	state        string
	hostID       string
	hostName     string
	ownerID      string
	priv         ed25519.PrivateKey
	clientPubPEM string
	sessionID    string
	signalURL    string
	tickets      int
	failedURLs   []string
	verifyCalls  int
	// role is the role VerifyClientTicket claims ("" = "owner").
	role string
}

func newFakeAccount(hostID, sessionID, clientPubPEM string) *fakeAccount {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	return &fakeAccount{
		state:        "signed_in",
		hostID:       hostID,
		hostName:     "TestHost",
		ownerID:      "owner-1",
		priv:         priv,
		clientPubPEM: clientPubPEM,
		sessionID:    sessionID,
		signalURL:    "wss://signal.test/signal",
	}
}

func (a *fakeAccount) State() string { return a.state }

func (a *fakeAccount) HostID() string { return a.hostID }

func (a *fakeAccount) HostName() string { return a.hostName }

func (a *fakeAccount) OwnerID() string { return a.ownerID }

func (a *fakeAccount) DevicePublicKey() string {
	return webrtc.SPKIPEM(a.priv.Public().(ed25519.PublicKey))
}

func (a *fakeAccount) Register(ctx context.Context) (string, error) {
	return "machine-token-test", nil
}

func (a *fakeAccount) MachineToken(ctx context.Context) (string, error) {
	return "machine-token-test", nil
}

func (a *fakeAccount) IssueTicket(ctx context.Context, failedSignalURL string) (string, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tickets++
	if failedSignalURL != "" {
		a.failedURLs = append(a.failedURLs, failedSignalURL)
	}
	return a.signalURL, "host-ticket-" + string(rune('0'+a.tickets)), nil
}

func (a *fakeAccount) VerifyClientTicket(ctx context.Context, ticket string) (map[string]any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.verifyCalls++
	if ticket != "client-ticket-ok" {
		return nil, errFakeTicket
	}
	return map[string]any{
		"hostId":          a.hostID,
		"sessionId":       a.sessionID,
		"role":            a.ticketRole(),
		"clientPublicKey": a.clientPubPEM,
	}, nil
}

// ticketRole is the role the fake ticket claims (default "owner").
func (a *fakeAccount) ticketRole() string {
	if a.role == "" {
		return "owner"
	}
	return a.role
}

func (a *fakeAccount) HostPrivateKey() (ed25519.PrivateKey, error) {
	return a.priv, nil
}

// Messaging authorize is not exercised by the remote tests.
func (a *fakeAccount) AuthorizeSlack(ctx context.Context, hostNonce, hostPublicKey string) (string, error) {
	return "", errors.New("messaging authorize not supported by test account")
}
func (a *fakeAccount) AuthorizeDiscord(ctx context.Context, hostNonce, hostPublicKey string) (string, error) {
	return "", errors.New("messaging authorize not supported by test account")
}
func (a *fakeAccount) CreateTelegramLink(ctx context.Context) (string, string, error) {
	return "", "", errors.New("messaging authorize not supported by test account")
}

func (a *fakeAccount) HostPublicKeyPEM() string {
	return webrtc.SPKIPEM(a.priv.Public().(ed25519.PublicKey))
}

type fakeTicketError string

func (e fakeTicketError) Error() string { return string(e) }

const errFakeTicket = fakeTicketError("fake ticket invalid")

// testGlue builds a glue with a fake bridge/account, a bare Router and
// a real files.Store in a temp dir.
func testGlue(t *testing.T, account *fakeAccount) (*Glue, *fakeBridge) {
	t.Helper()
	br := &fakeBridge{}
	g := NewGlue(Config{
		Account:            account,
		Router:             teamapi.NewRouter(nil, "0.0.0-test"),
		Files:              files.New(t.TempDir()),
		Bridge:             br,
		ReconnectDelay:     50 * time.Millisecond,
		TerminalRetryDelay: 50 * time.Millisecond,
	})
	if g == nil {
		t.Fatal("NewGlue returned nil")
	}
	return g, br
}

// pairPeer simulates Signal peer-ready + connected with the given DTLS
// fingerprints, returning the client keypair for the auth handshake.
// The peer role is "owner".
func pairPeer(t *testing.T, g *Glue, peerID, sessionID string) (ed25519.PrivateKey, string) {
	return pairPeerWithRole(t, g, peerID, sessionID, "owner")
}

// pairPeerWithRole is pairPeer with an explicit Signal-attested role.
func pairPeerWithRole(t *testing.T, g *Glue, peerID, sessionID, role string) (ed25519.PrivateKey, string) {
	t.Helper()
	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("client key: %v", err)
	}
	clientPubPEM := webrtc.SPKIPEM(clientPriv.Public().(ed25519.PublicKey))
	g.OnEvent(webrtc.Event{
		Type:   webrtc.EventIncoming,
		PeerID: peerID,
		Incoming: &webrtc.IncomingConnection{
			ConnectionID: "conn-1",
			SessionID:    sessionID,
			UserID:       "user-1",
			MembershipID: "member-1",
			Role:         role,
		},
	})
	g.OnEvent(webrtc.Event{
		Type:   webrtc.EventConnected,
		PeerID: peerID,
		Binding: &webrtc.Binding{
			LocalFingerprint:  "AA:HOST:FP",
			RemoteFingerprint: "BB:CLIENT:FP",
		},
	})
	return clientPriv, clientPubPEM
}

// authPeer runs the full auth handshake for a paired peer and returns
// the host nonce the host sent in auth-ready.
func authPeer(t *testing.T, g *Glue, br *fakeBridge, account *fakeAccount, peerID string, clientPriv ed25519.PrivateKey, clientPubPEM string) string {
	t.Helper()
	clientNonce := randNonce()
	transcript := webrtc.AuthTranscript(account.HostID(), account.sessionID, "client-ticket-ok", clientPubPEM, clientNonce, "", "BB:CLIENT:FP", "AA:HOST:FP")
	sig := webrtc.SignTranscript(clientPriv, transcript)
	g.handleAuthInit(peerID, map[string]any{
		"version":         2,
		"type":            "auth-init",
		"ticket":          "client-ticket-ok",
		"clientPublicKey": clientPubPEM,
		"clientNonce":     clientNonce,
		"signature":       sig,
	})
	frames := br.sentFrames(webrtc.ChannelRPC)
	if len(frames) == 0 || frames[len(frames)-1]["type"] != "auth-ready" {
		t.Fatalf("auth-ready not sent (frames %v)", frames)
	}
	ready := frames[len(frames)-1]
	// The v2 auth-frame decoder (webrtc-framing.ts) requires both nonces
	// on auth-ready; a missing clientNonce reads as "Invalid Team
	// protocol v2 auth frame" on the real phone and drops the peer.
	if ready["clientNonce"] != clientNonce {
		t.Fatalf("auth-ready clientNonce = %v, want the client's nonce", ready["clientNonce"])
	}
	hostNonce, _ := ready["hostNonce"].(string)
	hostSig, _ := ready["signature"].(string)
	hostTranscript := webrtc.AuthTranscript(account.HostID(), account.sessionID, "client-ticket-ok", clientPubPEM, clientNonce, hostNonce, "BB:CLIENT:FP", "AA:HOST:FP")
	if !webrtc.VerifyTranscript(account.HostPublicKeyPEM(), hostTranscript, hostSig) {
		t.Fatalf("host auth signature did not verify")
	}
	g.handleAuthComplete(peerID, map[string]any{
		"version":     2,
		"type":        "auth-complete",
		"clientNonce": clientNonce,
		"hostNonce":   hostNonce,
	})
	return hostNonce
}

// rpcResponse finds the response frame for requestID on the rpc channel.
func rpcResponse(t *testing.T, br *fakeBridge, requestID string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, f := range br.sentFrames(webrtc.ChannelRPC) {
			if f["type"] == "response" && f["requestId"] == requestID {
				return f
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no rpc response for %s", requestID)
	return nil
}

// doRPC sends one http.request frame through the glue and waits for the
// response frame.
func doRPC(t *testing.T, g *Glue, br *fakeBridge, requestID, method, path string, body any) map[string]any {
	t.Helper()
	raw, err := webrtc.MarshalRPCRequest(requestID, method, path, body)
	if err != nil {
		t.Fatalf("marshal rpc: %v", err)
	}
	g.handleRPC("peer-1", string(raw))
	return rpcResponse(t, br, requestID)
}

func TestAuthHandshake(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	g, br := testGlue(t, account)
	clientPriv, clientPubPEM := pairPeer(t, g, "peer-1", "session-1")
	account.clientPubPEM = clientPubPEM
	hostNonce := authPeer(t, g, br, account, "peer-1", clientPriv, clientPubPEM)

	// auth-confirmed + event-reset went out; the reset carries sequence 1.
	// The v2 decoder requires both nonces on auth-confirmed as well.
	frames := br.sentFrames(webrtc.ChannelRPC)
	last := frames[len(frames)-1]
	if last["type"] != "auth-confirmed" {
		t.Fatalf("last rpc frame is %v, want auth-confirmed", last["type"])
	}
	if last["clientNonce"] == nil || last["clientNonce"] == "" {
		t.Fatalf("auth-confirmed missing clientNonce: %v", last)
	}
	if last["hostNonce"] != hostNonce {
		t.Fatalf("auth-confirmed hostNonce = %v, want %v", last["hostNonce"], hostNonce)
	}
	events := br.sentFrames(webrtc.ChannelEvents)
	if len(events) != 1 {
		t.Fatalf("want 1 event frame (event-reset), got %d", len(events))
	}
	// The reset is a standalone frame ({version:2,type:"event-reset",
	// nextSequence}), not an event payload; it consumes slot 1, so the
	// first real event carries sequence 2.
	if events[0]["type"] != "event-reset" || events[0]["nextSequence"] != float64(2) {
		t.Fatalf("event-reset frame %v, want standalone nextSequence=2", events[0])
	}
	if _, wrapped := events[0]["payload"]; wrapped {
		t.Fatalf("event-reset must not be wrapped in a payload: %v", events[0])
	}

	// The next event gets sequence 2 at the top level of its frame.
	g.EmitMap(map[string]any{"type": "turn-completed", "status": "completed"})
	events = br.sentFrames(webrtc.ChannelEvents)
	if len(events) != 2 {
		t.Fatalf("want 2 event frames, got %d", len(events))
	}
	if events[1]["sequence"] != float64(2) {
		t.Fatalf("second event sequence %v, want 2", events[1]["sequence"])
	}
}

// TestChangedEventsReachAuthenticatedPeers proves the skills/routines
// changed-event maps flow through the glue to an authenticated peer on
// the events channel, in sequence.
func TestChangedEventsReachAuthenticatedPeers(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	g, br := testGlue(t, account)
	clientPriv, clientPubPEM := pairPeer(t, g, "peer-1", "session-1")
	account.clientPubPEM = clientPubPEM
	authPeer(t, g, br, account, "peer-1", clientPriv, clientPubPEM)

	skillsEv, err := skills.NewChangedEvent("a1")
	if err != nil {
		t.Fatal(err)
	}
	g.EmitMap(skillsEv.Map())
	routinesEv, err := routines.NewChangedEvent("a1")
	if err != nil {
		t.Fatal(err)
	}
	g.EmitMap(routinesEv.Map())

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		// event-reset (sequence 1) already went out at auth; the two
		// changed events follow it.
		if len(br.sentFrames(webrtc.ChannelEvents)) >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	frames := br.sentFrames(webrtc.ChannelEvents)
	if len(frames) < 3 {
		t.Fatalf("event frames = %d, want 3 (event-reset + 2 changed)", len(frames))
	}
	skillsPayload, _ := frames[1]["payload"].(map[string]any)
	if skillsPayload["type"] != "skills-changed" || skillsPayload["agentId"] != "a1" {
		t.Fatalf("second event = %v, want skills-changed for a1", skillsPayload)
	}
	if frames[1]["sequence"] != float64(2) {
		t.Fatalf("second event sequence %v, want 2", frames[1]["sequence"])
	}
	routinesPayload, _ := frames[2]["payload"].(map[string]any)
	if routinesPayload["type"] != "routines-changed" || routinesPayload["agentId"] != "a1" || routinesPayload["botId"] != "a1" {
		t.Fatalf("third event = %v, want routines-changed for a1 (agentId and botId)", routinesPayload)
	}
	if frames[2]["sequence"] != float64(3) {
		t.Fatalf("third event sequence %v, want 3", frames[2]["sequence"])
	}
}

// TestHiddenAgentsChangedReachesAuthenticatedPeers proves a
// hidden-agents-changed map flows through the glue to an
// authenticated peer on the events channel, in sequence, carrying
// the full snapshot (not just a signal).
func TestHiddenAgentsChangedReachesAuthenticatedPeers(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	g, br := testGlue(t, account)
	clientPriv, clientPubPEM := pairPeer(t, g, "peer-1", "session-1")
	account.clientPubPEM = clientPubPEM
	authPeer(t, g, br, account, "peer-1", clientPriv, clientPubPEM)

	ev, err := hidden.NewChangedEvent([]hidden.Entry{
		{AgentID: "a1", HiddenAt: "2026-12-09T00:00:00Z"},
	})
	if err != nil {
		t.Fatal(err)
	}
	g.EmitMap(ev.Map())

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		// event-reset (sequence 1) already went out at auth; the
		// hidden-agents-changed event follows it.
		if len(br.sentFrames(webrtc.ChannelEvents)) >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	frames := br.sentFrames(webrtc.ChannelEvents)
	if len(frames) < 2 {
		t.Fatalf("event frames = %d, want 2 (event-reset + hidden-agents-changed)", len(frames))
	}
	payload, _ := frames[1]["payload"].(map[string]any)
	if payload["type"] != "hidden-agents-changed" {
		t.Fatalf("second event = %v, want hidden-agents-changed", payload)
	}
	if frames[1]["sequence"] != float64(2) {
		t.Fatalf("second event sequence %v, want 2", frames[1]["sequence"])
	}
	agents, ok := payload["agents"].([]any)
	if !ok || len(agents) != 1 {
		t.Fatalf("agents = %v, want 1 entry", payload["agents"])
	}
	entry, ok := agents[0].(map[string]any)
	if !ok || entry["agentId"] != "a1" || entry["hiddenAt"] != "2026-12-09T00:00:00Z" {
		t.Fatalf("agents[0] = %v, want a1 with its hiddenAt", agents[0])
	}
}

func TestAuthFailureClosesOnlyPeer(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	g, br := testGlue(t, account)
	clientPriv, clientPubPEM := pairPeer(t, g, "peer-1", "session-1")
	account.clientPubPEM = clientPubPEM

	// A bad signature must close ONLY the peer.
	g.handleAuthInit("peer-1", map[string]any{
		"version":         2,
		"type":            "auth-init",
		"ticket":          "client-ticket-ok",
		"clientPublicKey": clientPubPEM,
		"clientNonce":     randNonce(),
		"signature":       webrtc.SignTranscript(clientPriv, "tampered transcript"),
	})
	br.mu.Lock()
	disconnected := len(br.disconnectPeer) == 1 && br.disconnectPeer[0] == "peer-1"
	stopped := br.stopped
	disconnectedHost := len(br.disconnects) > 0
	br.mu.Unlock()
	if !disconnected {
		t.Fatalf("peer was not disconnected (disconnectPeer=%v)", br.disconnectPeer)
	}
	if stopped || disconnectedHost {
		t.Fatalf("auth failure touched the bridge (stopped=%v disconnects=%v)", stopped, br.disconnects)
	}
	if frames := br.sentFrames(webrtc.ChannelRPC); len(frames) != 0 {
		t.Fatalf("auth-ready sent after a failed auth: %v", frames)
	}
}

func TestRPCUnauthenticated(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	g, br := testGlue(t, account)
	_, _ = pairPeer(t, g, "peer-1", "session-1")

	resp := doRPC(t, g, br, "req-unauth", "GET", "/v1/compatibility", map[string]any{})
	errFrame, _ := resp["error"].(map[string]any)
	if errFrame == nil || errFrame["code"] != "unauthenticated" {
		t.Fatalf("want unauthenticated error frame, got %v", resp)
	}
}

func TestRPCCompatibilityAndSidebarFolders(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	g, br := testGlue(t, account)
	clientPriv, clientPubPEM := pairPeer(t, g, "peer-1", "session-1")
	account.clientPubPEM = clientPubPEM
	authPeer(t, g, br, account, "peer-1", clientPriv, clientPubPEM)

	compat := doRPC(t, g, br, "req-compat", "GET", "/v1/compatibility", map[string]any{})
	result, _ := compat["result"].(map[string]any)
	if result == nil || result["status"] != float64(200) {
		t.Fatalf("compatibility result %v", compat)
	}
	body, _ := result["body"].(map[string]any)
	if _, ok := body["protocol"]; !ok {
		t.Fatalf("compatibility body has no protocol: %v", body)
	}

	folders := doRPC(t, g, br, "req-folders", "POST", "/v1/sidebar-folders", map[string]any{})
	result, _ = folders["result"].(map[string]any)
	if result == nil || result["status"] != float64(200) {
		t.Fatalf("sidebar-folders result %v", folders)
	}
	body, _ = result["body"].(map[string]any)
	// No extras service wired: the REF answers the empty layout
	// snapshot (revision 0, built-in sections only).
	assertEmptySidebarLayout(t, body)
}

func TestAttachmentUploadIncompleteThenOK(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	g, br := testGlue(t, account)
	clientPriv, clientPubPEM := pairPeer(t, g, "peer-1", "session-1")
	account.clientPubPEM = clientPubPEM
	authPeer(t, g, br, account, "peer-1", clientPriv, clientPubPEM)

	// Unknown staged upload: HTTP errors ride as RPC error frames
	// (Bun parity), retryable below 500.
	resp := doRPC(t, g, br, "req-att-409", "POST", "/v1/attachments?name=note.txt", map[string]any{
		"bodyTransferId": "no-such-transfer",
	})
	errFrame, _ := resp["error"].(map[string]any)
	if errFrame == nil || errFrame["status"] != float64(409) || errFrame["retryable"] != false {
		t.Fatalf("upload incomplete: want error frame status 409 retryable=false, got %v", resp)
	}
	if _, hasResult := resp["result"]; hasResult {
		t.Fatalf("upload incomplete: error must not ride as a result frame: %v", resp)
	}

	// Drive a real upload through the files channel, then register it.
	data := []byte("hello from the hermetic phone")
	openFrame, _ := json.Marshal(map[string]any{
		"version": 2, "type": "file-open", "transferId": "up-1",
		"name": "note.txt", "size": len(data), "mimeType": "text/plain",
		"sha256": sha256Hex(data),
	})
	g.handleFileText("peer-1", string(openFrame))
	acks := br.sentFrames(webrtc.ChannelFiles)
	if len(acks) == 0 || acks[len(acks)-1]["type"] != "file-ack" {
		t.Fatalf("file-ack not sent: %v", acks)
	}
	chunk := webrtc.EncodeFileChunk("up-1", 0, data)
	g.handleFileChunk("peer-1", chunk)
	g.handleFileText("peer-1", `{"version":2,"type":"file-complete","transferId":"up-1"}`)

	resp = doRPC(t, g, br, "req-att-201", "POST", "/v1/attachments?name=note.txt", map[string]any{
		"bodyTransferId": "up-1",
	})
	result, _ := resp["result"].(map[string]any)
	if result == nil || result["status"] != float64(201) {
		t.Fatalf("upload: want 201, got %v", resp)
	}
	body, _ := result["body"].(map[string]any)
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatalf("upload: empty id in %v", body)
	}
	if body["previewKind"] != "text" {
		t.Fatalf("upload: previewKind %v, want text", body["previewKind"])
	}

	// Download it back: metadata on rpc, bytes on the files channel.
	before := len(br.sentBytes(webrtc.ChannelFiles))
	resp = doRPC(t, g, br, "req-att-dl", "GET", "/v1/attachments/"+id, map[string]any{})
	result, _ = resp["result"].(map[string]any)
	if result == nil || result["status"] != float64(200) {
		t.Fatalf("download: want 200, got %v", resp)
	}
	fileMeta, _ := result["file"].(map[string]any)
	if fileMeta["size"] != float64(len(data)) {
		t.Fatalf("download file size %v, want %d", fileMeta["size"], len(data))
	}
	// The stream runs after the response; wait for the bytes.
	deadline := time.Now().Add(5 * time.Second)
	var got []byte
	for time.Now().Before(deadline) {
		chunks := br.sentBytes(webrtc.ChannelFiles)
		if len(chunks) > before {
			for _, c := range chunks[before:] {
				_, _, payload, err := webrtc.DecodeFileChunk(c)
				if err == nil {
					got = append(got, payload...)
				}
			}
			if len(got) == len(data) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if string(got) != string(data) {
		t.Fatalf("download bytes %q, want %q", got, data)
	}
}

func TestEventsOnlyPostAuth(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	g, br := testGlue(t, account)
	_, _ = pairPeer(t, g, "peer-1", "session-1")

	g.EmitMap(map[string]any{"type": "turn-completed"})
	if frames := br.sentFrames(webrtc.ChannelEvents); len(frames) != 0 {
		t.Fatalf("event sent pre-auth: %v", frames)
	}

	// Quiet turn events never reach the app.
	g.EmitTurnEvent(turns.Event{AgentID: "agent-1", Type: "agent_message_chunk", Quiet: true, Text: "x"})
	if frames := br.sentFrames(webrtc.ChannelEvents); len(frames) != 0 {
		t.Fatalf("quiet event sent: %v", frames)
	}
}

// TestEmitTurnEventInternalSignalsAndQuiet pins the wire boundary:
// internal driver signals (agent_message_chunk per token,
// turn/subagents/updated) exist in no contract event set and must
// never be broadcast; a quiet completion reaches only peers that
// claimed quiet-turn-v1 (as quiet-turn-completed with the Bun
// optional-event origin form); the error retry offer is stripped
// for peers without agent-turn-retry-v1.
func TestEmitTurnEventInternalSignalsAndQuiet(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	g, br := testGlue(t, account)
	g.mu.Lock()
	g.peers["peer-1"] = &peerState{
		peerID: "peer-1", sessionID: "session-1", membershipID: "m1",
		role: "owner", authenticated: true, nextSeq: 1,
	}
	g.mu.Unlock()

	g.EmitTurnEvent(turns.Event{AgentID: "a1", Type: "agent_message_chunk", Text: "x"})
	g.EmitTurnEvent(turns.Event{AgentID: "a1", Type: "turn/subagents/updated"})
	if frames := br.sentFrames(webrtc.ChannelEvents); len(frames) != 0 {
		t.Fatalf("internal signals broadcast: %v", frames)
	}

	quiet := turns.Event{AgentID: "a1", ThreadID: "t1", TurnID: "turn1",
		Type: "turn-completed", Status: "completed", Quiet: true, Origin: "agent"}
	g.EmitTurnEvent(quiet)
	if frames := br.sentFrames(webrtc.ChannelEvents); len(frames) != 0 {
		t.Fatalf("quiet completion sent to incapable peer: %v", frames)
	}

	g.mu.Lock()
	g.peers["peer-1"].caps = []string{"quiet-turn-v1"}
	g.mu.Unlock()
	g.EmitTurnEvent(quiet)
	frames := br.sentFrames(webrtc.ChannelEvents)
	if len(frames) != 1 {
		t.Fatalf("quiet completion frames = %v, want 1 quiet-turn-completed", frames)
	}
	payload, _ := frames[0]["payload"].(map[string]any)
	if payload["type"] != "quiet-turn-completed" || payload["origin"] != "agent" {
		t.Fatalf("quiet payload = %v, want quiet-turn-completed origin agent", payload)
	}

	// Retry offer: stripped without the claim, kept with it.
	errEv := turns.Event{AgentID: "a1", Type: "error", Text: "boom", Code: "turn_failed",
		Retry: map[string]any{"turnId": "turn1", "attempts": float64(1)}}
	g.EmitTurnEvent(errEv)
	frames = br.sentFrames(webrtc.ChannelEvents)
	payload, _ = frames[len(frames)-1]["payload"].(map[string]any)
	if _, present := payload["retry"]; present {
		t.Fatalf("retry leaked to non-claiming peer: %v", payload)
	}
	g.mu.Lock()
	g.peers["peer-1"].caps = append(g.peers["peer-1"].caps, "agent-turn-retry-v1")
	g.mu.Unlock()
	g.EmitTurnEvent(errEv)
	frames = br.sentFrames(webrtc.ChannelEvents)
	payload, _ = frames[len(frames)-1]["payload"].(map[string]any)
	if _, present := payload["retry"]; !present {
		t.Fatalf("retry stripped for claiming peer: %v", payload)
	}
}

func TestSignalLifecycle(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	// The run loop probes /health/ready before connecting; point the
	// fake account at a local server that answers it, or the probe
	// burns a second ticket and the first connect is ticket-2.
	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health/ready" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer health.Close()
	account.signalURL = "ws://" + strings.TrimPrefix(health.URL, "http://") + "/signal"
	g, br := testGlue(t, account)
	g.Start()
	defer g.Stop()

	// The run loop takes a ticket and connects.
	deadline := time.Now().Add(5 * time.Second)
	for {
		br.mu.Lock()
		n := len(br.connects)
		br.mu.Unlock()
		if n >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no bridge Connect within 5s")
		}
		time.Sleep(10 * time.Millisecond)
	}
	br.mu.Lock()
	first := br.connects[0]
	br.mu.Unlock()
	if first.peerID != "host" || first.token != "host-ticket-1" {
		t.Fatalf("first connect %+v", first)
	}

	// Ready -> online (the run loop processes the event async).
	g.OnEvent(webrtc.Event{Type: webrtc.EventSignalReady, PeerID: "host"})
	deadline = time.Now().Add(5 * time.Second)
	for {
		st := g.Status()
		if st.Phase == PhaseOnline && st.SignalReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status after ready: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Non-terminal close -> reconnect with a fresh ticket.
	g.OnEvent(webrtc.Event{Type: webrtc.EventSignalClosed, PeerID: "host", Code: "1006", Terminal: false})
	deadline = time.Now().Add(5 * time.Second)
	for {
		br.mu.Lock()
		n := len(br.connects)
		br.mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no reconnect after signal close")
		}
		time.Sleep(10 * time.Millisecond)
	}
	br.mu.Lock()
	second := br.connects[1]
	br.mu.Unlock()
	if second.token != "host-ticket-2" {
		t.Fatalf("reconnect token %q, want a fresh ticket", second.token)
	}

	// Go-away -> immediate re-ticket naming the failing home.
	g.OnEvent(webrtc.Event{Type: webrtc.EventSignalGoAway, PeerID: "host", WithinMs: 5000})
	deadline = time.Now().Add(5 * time.Second)
	for {
		br.mu.Lock()
		n := len(br.connects)
		br.mu.Unlock()
		if n >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no reconnect after go-away")
		}
		time.Sleep(10 * time.Millisecond)
	}
	account.mu.Lock()
	failed := account.failedURLs
	account.mu.Unlock()
	if len(failed) == 0 || failed[len(failed)-1] != account.signalURL {
		t.Fatalf("go-away did not report the failing home (failedURLs=%v)", failed)
	}

	// Terminal close -> phase error (retry follows after the delay).
	g.OnEvent(webrtc.Event{Type: webrtc.EventSignalClosed, PeerID: "host", Code: "4000", Terminal: true})
	deadline = time.Now().Add(5 * time.Second)
	for {
		st := g.Status()
		if st.Phase == PhaseError {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status after terminal close: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSignalSignedOut(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	account.state = "signed_out"
	g, br := testGlue(t, account)
	g.Start()
	defer g.Stop()

	time.Sleep(200 * time.Millisecond)
	if st := g.Status(); st.Phase != PhaseSignedOut {
		t.Fatalf("status when signed out: %+v", st)
	}
	br.mu.Lock()
	n := len(br.connects)
	br.mu.Unlock()
	if n != 0 {
		t.Fatalf("connected while signed out (%d connects)", n)
	}
}

// sha256Hex is a small helper for the upload test (the store checks the
// declared hash on file-complete).
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestNewGlueNilAccount(t *testing.T) {
	if g := NewGlue(Config{Router: teamapi.NewRouter(nil, "0.0.0-test"), Files: files.New(t.TempDir())}); g != nil {
		t.Fatal("NewGlue without an account must return nil")
	}
}
