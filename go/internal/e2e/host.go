package e2e

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// HostConfig is the identity and wiring of one Host under test.
type HostConfig struct {
	HostID    string // host id (matches the fake Signal + the ticket)
	HostName  string
	UserData  string // userData dir; store.Open creates openbot.db there
	ACPBin    string // stub ACP binary (os.Args[0] of the test binary)
	WorkDir   string // cwd for ACP turns
	SignalURL string // fake Signal websocket URL
	Token     string // host ticket (role "host")
	Version   string // app version for compatibility
	JWKSURL   string // fake Signal JWKS URL (ticket verification)
	Logf      func(format string, args ...any)
}

// Host is the host under test, assembled in-process from the merged Go
// packages (webrtc bridge + teamapi dispatcher + store + ACP client).
//
// It is TEST HARNESS code, not production: it wires the bridge to the
// dispatcher and fills the routes the Router does not serve yet with
// reference handlers (compatibility, messages, interrupt, attachments,
// sidebar-folders). Each reference handler is marked REF and is the
// contract the production route table / daemon wiring must adopt. The
// live test is the P2 gate; the production daemon replaces this glue.
//
// Wire rules from the repo (AGENTS.md, "Bugs do peer com o app"):
//   - an auth failure closes only the peer (DisconnectPeer), never the
//     Signal socket;
//   - event-reset{nextSequence} goes out before the first event of each peer;
//   - events are only flushed post-auth, and pending rpc is purged when the
//     connection drops.
type Host struct {
	cfg HostConfig

	bridge   *webrtc.Bridge
	router   *teamapi.Router
	db       *store.DB
	sqlStore *teamapi.SQLStore

	hostPriv   ed25519.PrivateKey
	hostPubPEM string

	mu       sync.Mutex
	peers    map[string]*peerState  // by peer connectionId
	files    map[string]*stagedFile // by transferId (upload) / attachment id (download)
	turns    map[string]*turnState  // by agentId
	acpMode  string                 // stub mode for new turns ("reply" | "hang")
	jwksPub  any                    // cached JWKS document (map[string]any)
	jwksOnce bool
}

// peerState is one authenticated (or authenticating) phone connection.
type peerState struct {
	peerID          string
	connectionID    string
	sessionID       string
	userID          string
	membershipID    string
	role            string
	authenticated   bool
	clientNonce     string
	hostNonce       string
	clientPubPEM    string
	clientFP        string // phone DTLS fingerprint (bridge remote)
	hostFP          string // host DTLS fingerprint (bridge local)
	nextSeq         int    // event sequence (1 after event-reset)
	pendingRequests map[string]bool
}

// stagedFile is one attachment in flight (upload) or served (download).
type stagedFile struct {
	id       string
	name     string
	mimeType string
	size     int64
	sha256   string
	chunks   map[uint64][]byte
	complete bool
	data     []byte
}

// turnState is one running ACP turn (for interrupt).
type turnState struct {
	cancel context.CancelFunc
	client *acp.Client
	done   chan struct{}
}

// NewHost builds the host glue: host Ed25519 identity, store, router,
// bridge. It does not connect yet (see Start).
func NewHost(cfg HostConfig) (*Host, error) {
	if cfg.HostID == "" {
		return nil, errors.New("e2e: HostConfig.HostID is required")
	}
	if cfg.UserData == "" {
		return nil, errors.New("e2e: HostConfig.UserData is required")
	}
	if cfg.ACPBin == "" {
		return nil, errors.New("e2e: HostConfig.ACPBin is required")
	}
	if cfg.Version == "" {
		cfg.Version = "0.0.0-e2e"
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("e2e: host identity: %w", err)
	}
	db, err := store.Open(cfg.UserData)
	if err != nil {
		return nil, fmt.Errorf("e2e: host store: %w", err)
	}
	sqlStore := teamapi.NewSQLStore(db)
	h := &Host{
		cfg:        cfg,
		db:         db,
		sqlStore:   sqlStore,
		router:     teamapi.NewRouter(sqlStore, cfg.Version),
		hostPriv:   priv,
		hostPubPEM: webrtc.SPKIPEM(priv.Public().(ed25519.PublicKey)),
		peers:      make(map[string]*peerState),
		files:      make(map[string]*stagedFile),
		turns:      make(map[string]*turnState),
		acpMode:    "reply",
	}
	h.bridge = webrtc.New(h, webrtc.Options{Logf: cfg.Logf})
	return h, nil
}

// SetACPMode sets the stub mode for turns started after this call
// ("reply" or "hang"). The test sets "hang" before the interrupt turn.
func (h *Host) SetACPMode(mode string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.acpMode = mode
}

// Start connects the bridge to the Signal gateway.
func (h *Host) Start() error {
	h.bridge.Start()
	return h.bridge.Connect(h.cfg.HostID, h.cfg.SignalURL, h.cfg.Token)
}

// Stop closes the bridge and the store.
func (h *Host) Stop() {
	if h.bridge != nil {
		h.bridge.Stop()
	}
	if h.db != nil {
		_ = h.db.Close()
	}
}

// HostPubPEM is the host's SPKI PEM public key (for the phone to verify
// auth-ready).
func (h *Host) HostPubPEM() string { return h.hostPubPEM }

// OnEvent implements webrtc.Handler. It is called without the bridge lock
// held, so it may call back into the Bridge.
func (h *Host) OnEvent(ev webrtc.Event) {
	switch ev.Type {
	case webrtc.EventIncoming:
		h.onIncoming(ev)
	case webrtc.EventConnected:
		h.onConnected(ev)
	case webrtc.EventDisconnected:
		h.onDisconnected(ev)
	case webrtc.EventData:
		h.onData(ev)
	}
}

func (h *Host) onIncoming(ev webrtc.Event) {
	if ev.Incoming == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.peers[ev.PeerID] = &peerState{
		peerID:          ev.PeerID,
		connectionID:    ev.Incoming.ConnectionID,
		sessionID:       ev.Incoming.SessionID,
		userID:          ev.Incoming.UserID,
		membershipID:    ev.Incoming.MembershipID,
		role:            ev.Incoming.Role,
		pendingRequests: make(map[string]bool),
	}
}

func (h *Host) onConnected(ev webrtc.Event) {
	if ev.Binding == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if p, ok := h.peers[ev.PeerID]; ok {
		// LocalFingerprint is the host's DTLS fingerprint (hostFP);
		// RemoteFingerprint is the phone's (clientFP).
		p.hostFP = ev.Binding.LocalFingerprint
		p.clientFP = ev.Binding.RemoteFingerprint
	}
}

func (h *Host) onDisconnected(ev webrtc.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// Purge pending rpc and peer state when the connection drops.
	delete(h.peers, ev.PeerID)
}

// onData routes one data-channel message.
func (h *Host) onData(ev webrtc.Event) {
	switch ev.Channel {
	case webrtc.ChannelRPC:
		text, ok := ev.Data.(string)
		if !ok {
			return
		}
		h.onRPC(ev.PeerID, text)
	case webrtc.ChannelFiles:
		switch data := ev.Data.(type) {
		case string:
			h.onFileText(ev.PeerID, data)
		case []byte:
			h.onFileChunk(ev.PeerID, data)
		}
	}
}

// onRPC handles one rpc-channel frame.
func (h *Host) onRPC(peerID, text string) {
	var frame map[string]any
	if err := json.Unmarshal([]byte(text), &frame); err != nil {
		return
	}
	typ, _ := frame["type"].(string)
	switch typ {
	case "auth-init":
		h.handleAuthInit(peerID, frame)
	case "auth-complete":
		h.handleAuthComplete(peerID, frame)
	case "request":
		h.handleRequest(peerID, frame)
	}
}

// handleAuthInit verifies the ticket (ES256 via the fake Signal JWKS) and
// the Ed25519 signature over the auth transcript, then replies auth-ready
// (host signature over the transcript with hostNonce). On failure it
// closes only the peer, never the Signal socket.
func (h *Host) handleAuthInit(peerID string, frame map[string]any) {
	ticket, _ := frame["ticket"].(string)
	clientPubPEM, _ := frame["clientPublicKey"].(string)
	clientNonce, _ := frame["clientNonce"].(string)
	signature, _ := frame["signature"].(string)

	fail := func() {
		// Auth failure closes only the peer (AGENTS.md).
		h.bridge.DisconnectPeer(peerID)
	}

	h.mu.Lock()
	peer, ok := h.peers[peerID]
	h.mu.Unlock()
	if !ok {
		fail()
		return
	}
	// Verify the ticket.
	claims, err := h.verifyTicket(ticket)
	if err != nil {
		h.logf("e2e: auth ticket: %v", err)
		fail()
		return
	}
	if claims["hostId"] != h.cfg.HostID {
		h.logf("e2e: auth ticket hostId mismatch")
		fail()
		return
	}
	if claims["sessionId"] != peer.sessionID {
		h.logf("e2e: auth ticket sessionId mismatch")
		fail()
		return
	}
	// The ticket role is the member's team role (owner/admin/member —
	// the same domain the ticket verifier and the Signal peer-ready
	// decoder enforce) and must agree with the role Signal attested
	// for this peer.
	if role, _ := claims["role"].(string); role != "owner" && role != "admin" && role != "member" {
		h.logf("e2e: auth ticket role %q", role)
		fail()
		return
	} else if role != "" && peer.role != "" && role != peer.role {
		h.logf("e2e: auth ticket role %q != peer role %q", role, peer.role)
		fail()
		return
	}
	// The ticket's clientPublicKey (when present) must match auth-init.
	if claimPub, _ := claims["clientPublicKey"].(string); claimPub != "" && claimPub != clientPubPEM {
		h.logf("e2e: auth clientPublicKey mismatch")
		fail()
		return
	}
	// Verify the Ed25519 signature over the transcript (hostNonce slot "").
	transcript := webrtc.AuthTranscript(h.cfg.HostID, peer.sessionID, ticket, clientPubPEM, clientNonce, "", peer.clientFP, peer.hostFP)
	if !webrtc.VerifyTranscript(clientPubPEM, transcript, signature) {
		h.logf("e2e: auth signature did not verify")
		fail()
		return
	}
	// Issue the host nonce and sign the transcript with it.
	nonce := randBytes(16)
	hostNonce := base64.RawURLEncoding.EncodeToString(nonce)
	hostTranscript := webrtc.AuthTranscript(h.cfg.HostID, peer.sessionID, ticket, clientPubPEM, clientNonce, hostNonce, peer.clientFP, peer.hostFP)
	hostSig := webrtc.SignTranscript(h.hostPriv, hostTranscript)

	h.mu.Lock()
	peer.clientNonce = clientNonce
	peer.hostNonce = hostNonce
	peer.clientPubPEM = clientPubPEM
	h.mu.Unlock()

	_ = h.sendJSON(peerID, webrtc.ChannelRPC, map[string]any{
		"version":     2,
		"type":        "auth-ready",
		"clientNonce": clientNonce,
		"hostNonce":   hostNonce,
		"signature":   hostSig,
	})
}

// handleAuthComplete verifies the nonces and replies auth-confirmed, then
// sends event-reset{nextSequence} before the first event of this peer.
func (h *Host) handleAuthComplete(peerID string, frame map[string]any) {
	clientNonce, _ := frame["clientNonce"].(string)
	hostNonce, _ := frame["hostNonce"].(string)

	h.mu.Lock()
	peer, ok := h.peers[peerID]
	if !ok || peer.clientNonce != clientNonce || peer.hostNonce != hostNonce {
		h.mu.Unlock()
		h.bridge.DisconnectPeer(peerID)
		return
	}
	peer.authenticated = true
	peer.nextSeq = 1
	h.mu.Unlock()

	_ = h.sendJSON(peerID, webrtc.ChannelRPC, map[string]any{
		"version":     2,
		"type":        "auth-confirmed",
		"clientNonce": clientNonce,
		"hostNonce":   hostNonce,
	})
	// Standalone event-reset before the first event of this peer.
	h.sendEventReset(peerID)
}

// verifyTicket verifies an ES256 ticket against the fake Signal JWKS and
// returns its claims.
func (h *Host) verifyTicket(ticket string) (map[string]any, error) {
	h.mu.Lock()
	if !h.jwksOnce {
		h.mu.Unlock()
		jwks, err := h.fetchJWKS()
		if err != nil {
			return nil, err
		}
		h.mu.Lock()
		h.jwksPub = jwks
		h.jwksOnce = true
	}
	jwks, _ := h.jwksPub.(map[string]any)
	h.mu.Unlock()
	if jwks == nil {
		return nil, errors.New("e2e: no JWKS")
	}
	// Extract the kid from the header.
	parts := strings.Split(ticket, ".")
	if len(parts) != 3 {
		return nil, errors.New("e2e: ticket not three parts")
	}
	hb, err := b64urlDecode(parts[0])
	if err != nil {
		return nil, fmt.Errorf("e2e: ticket header: %w", err)
	}
	var header map[string]any
	if err := json.Unmarshal(hb, &header); err != nil {
		return nil, fmt.Errorf("e2e: ticket header json: %w", err)
	}
	kid, _ := header["kid"].(string)
	pub, err := jwksPublicKey(jwks, kid)
	if err != nil {
		return nil, err
	}
	return verifyES256(ticket, pub)
}

func (h *Host) fetchJWKS() (map[string]any, error) {
	if h.cfg.JWKSURL == "" {
		return nil, errors.New("e2e: HostConfig.JWKSURL is required for ticket verification")
	}
	resp, err := http.Get(h.cfg.JWKSURL)
	if err != nil {
		return nil, fmt.Errorf("e2e: fetch JWKS: %w", err)
	}
	defer resp.Body.Close()
	var jwks map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil {
		return nil, fmt.Errorf("e2e: decode JWKS: %w", err)
	}
	return jwks, nil
}

// handleRequest dispatches one http.request frame. Unauthenticated peers
// get an error; authenticated peers get the Router first, then the
// reference handlers (REF) for the routes the Router does not serve yet.
func (h *Host) handleRequest(peerID string, frame map[string]any) {
	requestID, _ := frame["requestId"].(string)
	payload, _ := frame["payload"].(map[string]any)
	method, _ := payload["method"].(string)
	path, _ := payload["path"].(string)
	// Strip the query string before routing (the app posts attachments
	// as POST /v1/attachments?name=...); the production glue does the
	// same (Rust rpc.rs parity: raw_path.split('?')). The query is
	// passed on: handlers that page by query (conversation-page) read
	// it from Request.Query.
	rawPath := path
	var query url.Values
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
		if u, err := url.Parse(rawPath); err == nil {
			query = u.Query()
		}
	}
	bodyRaw, _ := json.Marshal(payload["body"])
	bodyTransferID, _ := payload["bodyTransferId"].(string)

	h.mu.Lock()
	peer, ok := h.peers[peerID]
	authed := ok && peer.authenticated
	h.mu.Unlock()
	if !authed {
		// Events and rpc are only delivered post-auth (AGENTS.md).
		raw, _ := webrtc.MarshalRPCError(requestID, "unauthenticated", "peer is not authenticated", 401)
		_ = h.bridge.Send(peerID, webrtc.ChannelRPC, string(raw))
		return
	}

	res := h.dispatch(peerID, method, path, query, bodyRaw, bodyTransferID, requestID)
	if res.async {
		// The turn goroutine sends the response later.
		return
	}
	// Build the response frame (result.file carries download metadata).
	resp := webrtc.RPCResponse{
		Version:   2,
		Type:      "response",
		RequestID: requestID,
		Result:    &webrtc.RPCResult{Status: res.status, File: res.file},
	}
	if res.body != nil {
		bodyRaw, err := json.Marshal(res.body)
		if err != nil {
			raw, _ := webrtc.MarshalRPCError(requestID, "internal", err.Error(), 500)
			_ = h.bridge.Send(peerID, webrtc.ChannelRPC, string(raw))
			return
		}
		resp.Result.Body = bodyRaw
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		raw, _ := webrtc.MarshalRPCError(requestID, "internal", err.Error(), 500)
		_ = h.bridge.Send(peerID, webrtc.ChannelRPC, string(raw))
		return
	}
	_ = h.bridge.Send(peerID, webrtc.ChannelRPC, string(raw))
	if res.after != nil {
		res.after()
	}
}

// dispatchResult is one dispatch outcome.
type dispatchResult struct {
	status int
	body   any
	file   *webrtc.FileMeta // download metadata (goes in result.file, not body)
	async  bool             // the response is sent later by a goroutine
	after  func()           // run after the RPC response is sent
}

// dispatch routes one http.request: reference handlers (REF) first for the
// routes the Router does not serve yet, then the Router.
func (h *Host) dispatch(peerID, method, path string, query url.Values, body json.RawMessage, bodyTransferID, requestID string) dispatchResult {
	// REF: compatibility (the Router has only the Compatibility() method,
	// no route).
	if method == "GET" && path == "/v1/compatibility" {
		return dispatchResult{status: 200, body: h.router.Compatibility()}
	}
	// REF: messages (needs the ACP turn driver; the Router has no
	// /v1/agents/{id}/messages route).
	if method == "POST" && strings.HasPrefix(path, "/v1/agents/") && strings.HasSuffix(path, "/messages") {
		agentID := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/agents/"), "/messages")
		return h.refMessages(peerID, agentID, body, requestID)
	}
	// REF: interrupt (no route in the Router yet).
	if method == "POST" && strings.HasPrefix(path, "/v1/agents/") && strings.HasSuffix(path, "/interrupt") {
		agentID := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/agents/"), "/interrupt")
		cancelled := h.interruptTurn(agentID)
		return dispatchResult{status: 200, body: map[string]any{"cancelled": cancelled}}
	}
	// REF: attachments (no routes in the Router yet).
	if method == "POST" && path == "/v1/attachments" {
		return h.refAttachmentUpload(body, bodyTransferID)
	}
	if method == "GET" && strings.HasPrefix(path, "/v1/attachments/") {
		id := strings.TrimPrefix(path, "/v1/attachments/")
		return h.refAttachmentDownload(peerID, id)
	}
	// REF: sidebar-folders (no route in the Router yet; the harness
	// has no extras service, so it answers the empty layout snapshot
	// — the same wire shape the production glue serves).
	if method == "POST" && path == "/v1/sidebar-folders" {
		return dispatchResult{status: 200, body: extras.EmptySidebarLayout}
	}

	// Everything else goes to the Router (served routes + honest 400s).
	// DispatchQuery carries the query string stripped before routing
	// (conversation-page pages by ?before=&around=&limit=).
	res := h.router.DispatchQuery(context.Background(), method, path, teamapi.PeerContext{}, query, body)
	return dispatchResult{status: res.Status, body: res.Body}
}

// refMessages starts one ACP turn for POST /v1/agents/{id}/messages.
// REF: the production route table must serve this route with a turn
// driver (ACP client + streaming events + turn-completed).
func (h *Host) refMessages(peerID, agentID string, body json.RawMessage, requestID string) dispatchResult {
	var parsed struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return dispatchResult{status: 400, body: map[string]any{"error": "bad body"}}
	}
	if strings.TrimSpace(parsed.Text) == "" {
		return dispatchResult{status: 400, body: map[string]any{"error": "empty text"}}
	}
	ctx := context.Background()
	tasks, err := h.sqlStore.ListTasks(ctx, agentID)
	if err != nil || len(tasks) == 0 {
		return dispatchResult{status: 404, body: map[string]any{"error": "agent_not_found"}}
	}
	threadID := tasks[0].ThreadID
	turnID := "turn-" + randHex(8)
	// Insert the user message so conversation-page shows it.
	if err := h.insertMessage(threadID, "msg-"+randHex(8), turnID, "user", "completed", "", parsed.Text); err != nil {
		return dispatchResult{status: 500, body: map[string]any{"error": err.Error()}}
	}
	h.startTurn(peerID, agentID, threadID, turnID, parsed.Text, requestID)
	return dispatchResult{async: true}
}

// startTurn runs one ACP turn in a goroutine: chunks stream as events,
// the assistant message is inserted when the turn completes, and the RPC
// response for the messages request is sent last (so the marker is visible
// in the events and in the rpc response).
func (h *Host) startTurn(peerID, agentID, threadID, turnID, text, requestID string) {
	h.mu.Lock()
	mode := h.acpMode
	h.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	client := acp.New(h.cfg.ACPBin, "e2e")
	client.Env = []string{"GO_E2E_ACP_STUB=1", "GO_E2E_STUB_MODE=" + mode}
	client.Stderr = io.Discard
	turn := &turnState{cancel: cancel, client: client, done: make(chan struct{})}
	h.mu.Lock()
	h.turns[agentID] = turn
	h.mu.Unlock()

	go func() {
		defer func() {
			client.Shutdown()
			close(turn.done)
			h.mu.Lock()
			if h.turns[agentID] == turn {
				delete(h.turns, agentID)
			}
			h.mu.Unlock()
		}()
		client.SetChunkSink(func(chunk string) {
			h.sendEvent(peerID, map[string]any{
				"type": "agent_message_chunk", "text": chunk,
				"agentId": agentID, "turnId": turnID,
			})
		})
		reply, stopReason, err := client.Prompt(ctx, text, h.cfg.WorkDir, 240*time.Second)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				h.sendEvent(peerID, map[string]any{
					"type": "turn-completed", "status": "interrupted",
					"agentId": agentID, "turnId": turnID,
				})
				raw, _ := webrtc.MarshalRPCResponse(requestID, 200, map[string]any{"cancelled": true, "status": "interrupted"})
				_ = h.bridge.Send(peerID, webrtc.ChannelRPC, string(raw))
				return
			}
			h.sendEvent(peerID, map[string]any{
				"type": "turn-completed", "status": "failed",
				"agentId": agentID, "turnId": turnID, "error": err.Error(),
			})
			raw, _ := webrtc.MarshalRPCResponse(requestID, 500, map[string]any{"error": err.Error()})
			_ = h.bridge.Send(peerID, webrtc.ChannelRPC, string(raw))
			return
		}
		if err := h.insertMessage(threadID, turnID+":assistant", turnID, "assistant", "completed", "final_answer", reply); err != nil {
			h.logf("e2e: insert assistant message: %v", err)
		}
		h.sendEvent(peerID, map[string]any{
			"type": "turn-completed", "status": "completed",
			"agentId": agentID, "turnId": turnID, "stopReason": stopReason,
		})
		raw, _ := webrtc.MarshalRPCResponse(requestID, 200, map[string]any{"id": turnID, "status": "completed", "text": reply})
		_ = h.bridge.Send(peerID, webrtc.ChannelRPC, string(raw))
	}()
}

// interruptTurn cancels the running turn for agentID (ACP session/cancel
// + context cancel) and waits for the turn goroutine to finish. It
// returns true when a turn was running.
func (h *Host) interruptTurn(agentID string) bool {
	h.mu.Lock()
	turn, ok := h.turns[agentID]
	h.mu.Unlock()
	if !ok {
		return false
	}
	turn.client.Cancel()
	turn.cancel()
	select {
	case <-turn.done:
	case <-time.After(10 * time.Second):
	}
	return true
}

// onFileText handles one files-channel JSON frame (file-open /
// file-complete).
func (h *Host) onFileText(peerID, text string) {
	var frame map[string]any
	if err := json.Unmarshal([]byte(text), &frame); err != nil {
		return
	}
	typ, _ := frame["type"].(string)
	transferID, _ := frame["transferId"].(string)
	switch typ {
	case "file-open":
		name, _ := frame["name"].(string)
		mimeType, _ := frame["mimeType"].(string)
		size, _ := frame["size"].(float64)
		sha, _ := frame["sha256"].(string)
		h.mu.Lock()
		h.files[transferID] = &stagedFile{
			id: transferID, name: name, mimeType: mimeType,
			size: int64(size), sha256: sha, chunks: make(map[uint64][]byte),
		}
		h.mu.Unlock()
		_ = h.sendJSON(peerID, webrtc.ChannelFiles, map[string]any{
			"version": 2, "type": "file-ack", "transferId": transferID,
		})
	case "file-complete":
		h.mu.Lock()
		staged, ok := h.files[transferID]
		if ok {
			staged.complete = true
			staged.data = reassembleChunks(staged.chunks)
		}
		h.mu.Unlock()
	}
}

// onFileChunk stores one binary file chunk (decoded by the bridge's
// PayloadDecoder into the raw chunk bytes).
func (h *Host) onFileChunk(peerID string, data []byte) {
	transferID, offset, payload, err := webrtc.DecodeFileChunk(data)
	if err != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if staged, ok := h.files[transferID]; ok {
		cp := make([]byte, len(payload))
		copy(cp, payload)
		staged.chunks[offset] = cp
	}
}

// reassembleChunks concatenates chunks in offset order.
func reassembleChunks(chunks map[uint64][]byte) []byte {
	offsets := make([]uint64, 0, len(chunks))
	for off := range chunks {
		offsets = append(offsets, off)
	}
	sort.Slice(offsets, func(i, j int) bool { return offsets[i] < offsets[j] })
	var out []byte
	for _, off := range offsets {
		out = append(out, chunks[off]...)
	}
	return out
}

// refAttachmentUpload registers a staged upload (POST /v1/attachments).
// REF: the production route must persist to projection_attachments and
// serve the file; the harness keeps it in memory.
func (h *Host) refAttachmentUpload(body json.RawMessage, bodyTransferID string) dispatchResult {
	var parsed struct {
		BodyTransferID string `json:"bodyTransferId"`
	}
	_ = json.Unmarshal(body, &parsed)
	transferID := bodyTransferID
	if transferID == "" {
		transferID = parsed.BodyTransferID
	}
	h.mu.Lock()
	staged, ok := h.files[transferID]
	h.mu.Unlock()
	if !ok || !staged.complete {
		// Staged upload incomplete: the phone retries (app_sim semantics).
		return dispatchResult{status: 409, body: map[string]any{"error": "staged upload incomplete"}}
	}
	if int64(len(staged.data)) != staged.size {
		return dispatchResult{status: 409, body: map[string]any{"error": "staged upload incomplete"}}
	}
	// Verify the SHA-256.
	h256 := sha256Hex(staged.data)
	if staged.sha256 != "" && h256 != staged.sha256 {
		return dispatchResult{status: 400, body: map[string]any{"error": "sha256 mismatch"}}
	}
	id := "att-" + randHex(8)
	h.mu.Lock()
	staged.id = id
	h.files[id] = staged
	h.mu.Unlock()
	return dispatchResult{status: 201, body: map[string]any{"id": id, "name": staged.name, "size": len(staged.data)}}
}

// refAttachmentDownload returns the file metadata on rpc and streams the
// bytes over the files channel after the response (the `after` callback).
// REF: the production route must serve from projection_attachments.
func (h *Host) refAttachmentDownload(peerID, id string) dispatchResult {
	h.mu.Lock()
	staged, ok := h.files[id]
	h.mu.Unlock()
	if !ok || staged.data == nil {
		return dispatchResult{status: 404, body: map[string]any{"error": "attachment_not_found"}}
	}
	data := staged.data
	transferID := "dl-" + randHex(6)
	return dispatchResult{
		status: 200,
		file:   &webrtc.FileMeta{Size: int64(len(data)), Name: staged.name},
		after: func() {
			// Stream the file over the files channel (chunks + file-complete).
			const chunkSize = 64 * 1024
			for off := 0; off < len(data); off += chunkSize {
				end := off + chunkSize
				if end > len(data) {
					end = len(data)
				}
				chunk := webrtc.EncodeFileChunk(transferID, uint64(off), data[off:end])
				_ = h.bridge.Send(peerID, webrtc.ChannelFiles, chunk)
			}
			_ = h.sendJSON(peerID, webrtc.ChannelFiles, map[string]any{
				"version": 2, "type": "file-complete", "transferId": transferID,
			})
		},
	}
}

// sendEvent sends one event frame on the events channel (post-auth only).
// The sequence rides at the top level of the wire frame, as the
// contract decoder requires.
func (h *Host) sendEvent(peerID string, payload map[string]any) {
	h.mu.Lock()
	peer, ok := h.peers[peerID]
	if !ok || !peer.authenticated {
		h.mu.Unlock()
		return
	}
	seq := peer.nextSeq
	peer.nextSeq++
	h.mu.Unlock()
	raw, err := webrtc.MarshalEvent(payload, seq)
	if err != nil {
		return
	}
	_ = h.bridge.Send(peerID, webrtc.ChannelEvents, string(raw))
}

// sendEventReset sends the standalone event-reset frame before the
// first event of a peer (see remote.Glue.sendEventReset).
func (h *Host) sendEventReset(peerID string) {
	h.mu.Lock()
	peer, ok := h.peers[peerID]
	if !ok || !peer.authenticated {
		h.mu.Unlock()
		return
	}
	peer.nextSeq++
	next := peer.nextSeq
	h.mu.Unlock()
	raw, err := webrtc.MarshalEventReset(next)
	if err != nil {
		return
	}
	_ = h.bridge.Send(peerID, webrtc.ChannelEvents, string(raw))
}

// insertMessage inserts one message row into projection_thread_messages
// (the Rust seed shape). ordinal is max(ordinal)+1 for the thread.
func (h *Host) insertMessage(threadID, messageID, turnID, author, status, itemType, text string) error {
	ctx := context.Background()
	rows, err := h.db.Query(ctx, "SELECT COALESCE(MAX(ordinal),0) AS m FROM projection_thread_messages WHERE thread_id = ?", threadID)
	if err != nil {
		return err
	}
	var ordinal int64 = 1
	if len(rows) > 0 {
		switch m := rows[0]["m"].(type) {
		case int64:
			ordinal = m + 1
		case float64:
			ordinal = int64(m) + 1
		}
	}
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	msgJSON, _ := json.Marshal(map[string]any{
		"id": messageID, "turnId": turnID, "author": author, "text": text,
		"createdAt": now, "status": status, "itemType": itemType,
		"reactions": []any{}, "reaction": nil,
	})
	var itemTypeVal any
	if itemType == "" {
		itemTypeVal = nil
	} else {
		itemTypeVal = itemType
	}
	var seq int64 = 1
	if srows, serr := h.db.Query(ctx, "SELECT COALESCE(last_event_sequence,0) AS s FROM projection_threads WHERE thread_id = ?", threadID); serr == nil && len(srows) > 0 {
		switch v := srows[0]["s"].(type) {
		case int64:
			seq = v + 1
		case float64:
			seq = int64(v) + 1
		}
	}
	_, err = h.db.Exec(ctx,
		`INSERT INTO projection_thread_messages
		 (thread_id, message_id, turn_id, author, status, item_type, created_at, ordinal, message_json, group_start, group_first, group_id, turn_rank, last_event_sequence)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		threadID, messageID, turnID, author, status, itemTypeVal, now, ordinal, string(msgJSON),
		now, 1, "turn:"+turnID, turnRank(author), seq)
	if err == nil {
		_, _ = h.db.Exec(ctx, "UPDATE projection_threads SET last_event_sequence = ? WHERE thread_id = ?", seq, threadID)
	}
	return err
}

// turnRank mirrors the Rust seed (user 0, assistant 3).
func turnRank(author string) int64 {
	if author == "assistant" {
		return 3
	}
	return 0
}

// sha256Hex returns the lowercase hex SHA-256 of data.
func sha256Hex(data []byte) string {
	h := sha256.Sum256(data)
	return fmt.Sprintf("%x", h)
}

// sendJSON marshals v to JSON and sends it as one text frame on a data
// channel. The bridge only accepts string or []byte payloads (EncodePayload
// rejects anything else), so maps must be marshaled first.
func (h *Host) sendJSON(peerID string, channel webrtc.ChannelKind, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return h.bridge.Send(peerID, channel, string(raw))
}

func (h *Host) logf(format string, args ...any) {
	if h.cfg.Logf != nil {
		h.cfg.Logf(format, args...)
	}
}
