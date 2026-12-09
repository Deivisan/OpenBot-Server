package e2e

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"

	obwebrtc "github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Channel labels are part of the Team v2 wire protocol (webrtc package
// doc.go). The bridge exposes them only as unexported labels, so the
// simulator re-declares them here (byte-identical).
var phoneChannelLabels = map[obwebrtc.ChannelKind]string{
	obwebrtc.ChannelRPC:     "openbot-team-v2-rpc",
	obwebrtc.ChannelEvents:  "openbot-team-v2-events",
	obwebrtc.ChannelFiles:   "openbot-team-v2-files",
	obwebrtc.ChannelDesktop: "openbot.remote-desktop.signal.v1",
}

// phonePayload is one reassembled message from a data channel.
type phonePayload struct {
	kind obwebrtc.ChannelKind
	data any // string or []byte
}

// PhoneConfig is the identity the Phone plays. It comes from the fake
// Signal's /sim/ticket response (see FakeSignal.handleSimTicket).
type PhoneConfig struct {
	HostID     string
	HostName   string
	HostPubPEM string // host public key (SPKI PEM), for verifying auth-ready
	SessionID  string
	Ticket     string
	SignalURL  string
	Seed       []byte // 32-byte Ed25519 seed (the client identity)
}

// Phone is the app simulator: a pion offerer that plays the phone against
// the host under test, mirroring examples/app_sim.rs (branch `rust`).
//
// Flow: Signal hello -> ready -> offer -> answer -> ICE trickle ->
// channel open -> auth handshake (auth-init / auth-ready / auth-complete /
// auth-confirmed) -> RPC requests (http.request) -> chat with streaming
// chunks (events) -> attachment upload/download (files channel) -> interrupt.
//
// All waits run on the test goroutine. Payloads that arrive while a waiter
// is looking for something else are stashed in pending and replayed to the
// next waiter, so an event arriving during an RPC wait is never dropped.
type Phone struct {
	t *testing.T

	hostID     string
	hostName   string
	hostPubPEM string
	sessionID  string
	ticket     string
	signalURL  string

	privKey     ed25519.PrivateKey
	pubPEM      string
	clientNonce string

	pc        *webrtc.PeerConnection
	channels  map[obwebrtc.ChannelKind]*webrtc.DataChannel
	decoders  map[obwebrtc.ChannelKind]*obwebrtc.PayloadDecoder
	connected bool

	sigConn    *websocket.Conn
	sigWriteMu sync.Mutex
	readyCh    chan struct{}
	answerCh   chan string
	sigErr     chan error

	received chan phonePayload
	pending  []phonePayload
	opened   chan obwebrtc.ChannelKind

	localSDP  string
	answerSDP string
	clientFP  string
	hostFP    string

	connectionID  string
	authenticated bool
}

// NewPhone builds the phone: a pion offerer with loopback ICE and the four
// Team v2 data channels. It does not connect yet (see ConnectSignal).
func NewPhone(t *testing.T, cfg PhoneConfig) *Phone {
	t.Helper()
	if len(cfg.Seed) != ed25519.SeedSize {
		t.Fatalf("e2e: phone seed must be %d bytes, got %d", ed25519.SeedSize, len(cfg.Seed))
	}
	se := webrtc.SettingEngine{}
	se.SetIncludeLoopbackCandidate(true)
	api := webrtc.NewAPI(webrtc.WithSettingEngine(se))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("e2e: phone NewPeerConnection: %v", err)
	}
	p := &Phone{
		t:          t,
		hostID:     cfg.HostID,
		hostName:   cfg.HostName,
		hostPubPEM: cfg.HostPubPEM,
		sessionID:  cfg.SessionID,
		ticket:     cfg.Ticket,
		signalURL:  cfg.SignalURL,
		privKey:    ed25519.NewKeyFromSeed(cfg.Seed),
		pc:         pc,
		channels:   make(map[obwebrtc.ChannelKind]*webrtc.DataChannel),
		decoders:   make(map[obwebrtc.ChannelKind]*obwebrtc.PayloadDecoder),
		readyCh:    make(chan struct{}),
		answerCh:   make(chan string, 1),
		sigErr:     make(chan error, 1),
		received:   make(chan phonePayload, 64),
		opened:     make(chan obwebrtc.ChannelKind, len(obwebrtc.ChannelKinds)),
	}
	p.pubPEM = obwebrtc.SPKIPEM(p.privKey.Public().(ed25519.PublicKey))
	nonce := randBytes(16)
	p.clientNonce = base64.RawURLEncoding.EncodeToString(nonce)

	for _, kind := range obwebrtc.ChannelKinds {
		dec := obwebrtc.NewPayloadDecoder()
		p.decoders[kind] = dec
		dc, err := pc.CreateDataChannel(phoneChannelLabels[kind], nil)
		if err != nil {
			t.Fatalf("e2e: phone CreateDataChannel %q: %v", phoneChannelLabels[kind], err)
		}
		p.channels[kind] = dc
		dc.OnOpen(func() { p.opened <- kind })
		dc.OnMessage(func(msg webrtc.DataChannelMessage) { p.onChannelMessage(kind, msg) })
	}
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateConnected {
			p.connected = true
		}
	})
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return
		}
		init := c.ToJSON()
		p.sendSignal(map[string]any{
			"version":       1,
			"type":          "ice-candidate",
			"connectionId":  p.connectionID,
			"channel":       "team",
			"candidate":     init.Candidate,
			"sdpMid":        init.SDPMid,
			"sdpMLineIndex": init.SDPMLineIndex,
		})
	})
	return p
}

// Close closes the peer connection and the Signal socket.
func (p *Phone) Close() {
	if p.sigConn != nil {
		_ = p.sigConn.Close()
	}
	if p.pc != nil {
		_ = p.pc.Close()
	}
}

// sendSignal writes one JSON message to the Signal websocket.
func (p *Phone) sendSignal(msg map[string]any) {
	p.sigWriteMu.Lock()
	defer p.sigWriteMu.Unlock()
	if p.sigConn == nil {
		return
	}
	_ = p.sigConn.WriteJSON(msg)
}

// ConnectSignal dials the Signal gateway, says hello, and waits for ready.
// The ready must arrive within 60s (app_sim's deadline); offering earlier
// is rejected by the server as permission_denied, so this is a gate.
func (p *Phone) ConnectSignal() error {
	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	conn, resp, err := dialer.Dial(p.signalURL, http.Header{})
	if err != nil {
		return fmt.Errorf("e2e: phone signal dial: %w (status %v)", err, respStatus(resp))
	}
	p.sigConn = conn
	hello := map[string]any{
		"version":     1,
		"type":        "hello",
		"peer":        "client",
		"token":       p.ticket,
		"goAway":      true,
		"waitForHost": true,
		"resumeFrom":  p.sessionID,
	}
	p.sendSignal(hello)
	go p.signalReadLoop()
	select {
	case <-p.readyCh:
		return nil
	case err := <-p.sigErr:
		return fmt.Errorf("e2e: phone signal: %w", err)
	case <-time.After(60 * time.Second):
		return fmt.Errorf("e2e: phone: ready timeout")
	}
}

func respStatus(resp *http.Response) string {
	if resp == nil {
		return ""
	}
	return resp.Status
}

// signalReadLoop routes Signal messages to the offer/answer/ICE waiters.
func (p *Phone) signalReadLoop() {
	for {
		_, raw, err := p.sigConn.ReadMessage()
		if err != nil {
			select {
			case p.sigErr <- err:
			default:
			}
			return
		}
		var msg struct {
			Type          string  `json:"type"`
			SDP           string  `json:"sdp"`
			Candidate     string  `json:"candidate"`
			SDPMid        *string `json:"sdpMid"`
			SDPMLineIndex *uint16 `json:"sdpMLineIndex"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "ready":
			close(p.readyCh)
		case "answer":
			// Flat answer (same protocol): sdp is top-level. The bridge
			// sends it flat (answerMessage in internal/webrtc/signal.go);
			// expecting a nested "answer" object dropped every answer,
			// so even a decoded offer would never complete.
			if msg.SDP != "" {
				select {
				case p.answerCh <- msg.SDP:
				default:
				}
			}
		case "ice-candidate":
			init := webrtc.ICECandidateInit{
				Candidate:     msg.Candidate,
				SDPMid:        msg.SDPMid,
				SDPMLineIndex: msg.SDPMLineIndex,
			}
			_ = p.pc.AddICECandidate(init)
		}
	}
}

// Offer creates the offer, sends it, and waits for the answer (60s
// deadline), then applies it.
func (p *Phone) Offer() error {
	p.connectionID = "sim-connection-" + randHex(6)
	offer, err := p.pc.CreateOffer(nil)
	if err != nil {
		return fmt.Errorf("e2e: phone create offer: %w", err)
	}
	if err := p.pc.SetLocalDescription(offer); err != nil {
		return fmt.Errorf("e2e: phone set local description: %w", err)
	}
	p.localSDP = offer.SDP
	// Flat Signal shape (packages/contracts/src/signal-protocol/decode.ts
	// and packages/team-client/src/remote-peer.ts): sdp rides top-level,
	// not nested under "offer". The nested shape was never valid: the
	// bridge's strict decoder rejects it with errInvalidSignal, the
	// offer was never answered, and Offer waited the full 60s in CI.
	p.sendSignal(map[string]any{
		"version":      1,
		"type":         "offer",
		"connectionId": p.connectionID,
		"channel":      "team",
		"sdp":          offer.SDP,
	})
	select {
	case sdp := <-p.answerCh:
		p.answerSDP = sdp
		return p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp})
	case <-time.After(60 * time.Second):
		return fmt.Errorf("e2e: phone: answer timeout")
	}
}

// WaitChannelsOpen waits for all four data channels to open (30s deadline).
func (p *Phone) WaitChannelsOpen() error {
	seen := map[obwebrtc.ChannelKind]bool{}
	deadline := time.After(30 * time.Second)
	for len(seen) < len(obwebrtc.ChannelKinds) {
		select {
		case kind := <-p.opened:
			seen[kind] = true
		case <-deadline:
			return fmt.Errorf("e2e: phone: channel open timeout (open %v)", seen)
		}
	}
	return nil
}

// onChannelMessage decodes one incoming wire unit and queues the
// completed payload for the waiters. A text message must reach the
// decoder as a string: passing msg.Data ([]byte) routes it through
// the binary OBW2 parser, which rejects the JSON (no magic) and the
// frame is silently dropped — the phone then never sees auth-ready,
// RPC responses or events, and Auth waits the full 60s. Mirrors
// connection.onChannelMessage in the bridge and the test peer in
// webrtc/bridge_test.go.
func (p *Phone) onChannelMessage(kind obwebrtc.ChannelKind, msg webrtc.DataChannelMessage) {
	dec := p.decoders[kind]
	if dec == nil {
		return
	}
	var data any
	if msg.IsString {
		data = string(msg.Data)
	} else {
		data = msg.Data
	}
	payload, err := dec.Push(data)
	if err != nil || payload == nil {
		return
	}
	p.received <- phonePayload{kind: kind, data: payload}
}

// recv returns the next payload (pending first, then the channel), or false
// on timeout.
func (p *Phone) recv(timeout time.Duration) (phonePayload, bool) {
	if len(p.pending) > 0 {
		out := p.pending[0]
		p.pending = p.pending[1:]
		return out, true
	}
	select {
	case out := <-p.received:
		return out, true
	case <-time.After(timeout):
		return phonePayload{}, false
	}
}

// stash puts a payload back for the next waiter.
func (p *Phone) stash(pay phonePayload) {
	p.pending = append([]phonePayload{pay}, p.pending...)
}

// waitRPCFrame waits for an rpc-channel frame matching pred, stashing other
// payloads for later waiters. Timeout is 60s (the RPC deadline in app_sim).
func (p *Phone) waitRPCFrame(pred func(map[string]any) bool, timeout time.Duration) (map[string]any, error) {
	stash := []phonePayload{}
	defer func() {
		for i := len(stash) - 1; i >= 0; i-- {
			p.stash(stash[i])
		}
	}()
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("e2e: phone: rpc frame timeout")
		}
		pay, ok := p.recv(remaining)
		if !ok {
			return nil, fmt.Errorf("e2e: phone: rpc frame timeout")
		}
		if pay.kind != obwebrtc.ChannelRPC {
			stash = append(stash, pay)
			continue
		}
		text, ok := pay.data.(string)
		if !ok {
			stash = append(stash, pay)
			continue
		}
		var frame map[string]any
		if err := json.Unmarshal([]byte(text), &frame); err != nil {
			stash = append(stash, pay)
			continue
		}
		if pred(frame) {
			return frame, nil
		}
		stash = append(stash, pay)
	}
}

// sendOn sends one JSON text frame on a data channel (framed via
// EncodePayload, like the bridge does).
func (p *Phone) sendOn(kind obwebrtc.ChannelKind, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("e2e: phone marshal: %w", err)
	}
	frames, err := obwebrtc.EncodePayload(string(raw), 64*1024)
	if err != nil {
		return fmt.Errorf("e2e: phone encode payload: %w", err)
	}
	dc := p.channels[kind]
	for _, fr := range frames {
		if fr.IsText {
			if err := dc.SendText(fr.Text); err != nil {
				return fmt.Errorf("e2e: phone send text: %w", err)
			}
		} else {
			if err := dc.Send(fr.Binary); err != nil {
				return fmt.Errorf("e2e: phone send binary: %w", err)
			}
		}
	}
	return nil
}

// Auth performs the Ed25519 auth handshake (auth-init -> auth-ready ->
// auth-complete -> auth-confirmed). The transcript is the JSON array
// ["openbot-team-v2-auth", hostId, sessionId, ticket, clientPublicKey,
// clientNonce, hostNonce, clientFp, hostFp]; the hostNonce slot is "" in
// auth-init and the host's nonce in auth-ready.
func (p *Phone) Auth() error {
	p.clientFP = obwebrtc.SDPFingerprint(p.localSDP)
	p.hostFP = obwebrtc.SDPFingerprint(p.answerSDP)
	if p.clientFP == "" || p.hostFP == "" {
		return fmt.Errorf("e2e: phone: missing DTLS fingerprint (client %q host %q)", p.clientFP, p.hostFP)
	}
	transcript := obwebrtc.AuthTranscript(p.hostID, p.sessionID, p.ticket, p.pubPEM, p.clientNonce, "", p.clientFP, p.hostFP)
	sig := obwebrtc.SignTranscript(p.privKey, transcript)
	if err := p.sendOn(obwebrtc.ChannelRPC, map[string]any{
		"version":         2,
		"type":            "auth-init",
		"ticket":          p.ticket,
		"clientPublicKey": p.pubPEM,
		"clientNonce":     p.clientNonce,
		"signature":       sig,
	}); err != nil {
		return fmt.Errorf("e2e: phone auth-init: %w", err)
	}
	ready, err := p.waitRPCFrame(func(f map[string]any) bool { return f["type"] == "auth-ready" }, 60*time.Second)
	if err != nil {
		return fmt.Errorf("e2e: phone auth-ready: %w", err)
	}
	hostNonce, _ := ready["hostNonce"].(string)
	hostSig, _ := ready["signature"].(string)
	hostTranscript := obwebrtc.AuthTranscript(p.hostID, p.sessionID, p.ticket, p.pubPEM, p.clientNonce, hostNonce, p.clientFP, p.hostFP)
	if p.hostPubPEM == "" || !obwebrtc.VerifyTranscript(p.hostPubPEM, hostTranscript, hostSig) {
		return fmt.Errorf("e2e: phone: host auth signature did not verify")
	}
	if err := p.sendOn(obwebrtc.ChannelRPC, map[string]any{
		"version":     2,
		"type":        "auth-complete",
		"clientNonce": p.clientNonce,
		"hostNonce":   hostNonce,
	}); err != nil {
		return fmt.Errorf("e2e: phone auth-complete: %w", err)
	}
	if _, err := p.waitRPCFrame(func(f map[string]any) bool { return f["type"] == "auth-confirmed" }, 60*time.Second); err != nil {
		return fmt.Errorf("e2e: phone auth-confirmed: %w", err)
	}
	p.authenticated = true
	return nil
}

// RPC sends one http.request frame and waits for the matching response
// (60s deadline, keyed by requestId).
func (p *Phone) RPC(requestID, method, path string, body any) (*obwebrtc.RPCResponse, error) {
	raw, err := obwebrtc.MarshalRPCRequest(requestID, method, path, body)
	if err != nil {
		return nil, err
	}
	if err := p.sendRawOn(obwebrtc.ChannelRPC, string(raw)); err != nil {
		return nil, err
	}
	frame, err := p.waitRPCFrame(func(f map[string]any) bool {
		return f["type"] == "response" && f["requestId"] == requestID
	}, 60*time.Second)
	if err != nil {
		return nil, fmt.Errorf("e2e: phone rpc %s %s: %w", method, path, err)
	}
	rawFrame, err := json.Marshal(frame)
	if err != nil {
		return nil, fmt.Errorf("e2e: phone rpc re-marshal: %w", err)
	}
	var resp obwebrtc.RPCResponse
	if err := json.Unmarshal(rawFrame, &resp); err != nil {
		return nil, fmt.Errorf("e2e: phone rpc response decode: %w", err)
	}
	return &resp, nil
}

// sendBinaryOn sends one already-encoded binary payload on a data channel
// (OBW2-framed via EncodePayload, like the bridge does — a raw dc.Send
// would bypass the framing and the bridge's decoder would drop it).
func (p *Phone) sendBinaryOn(kind obwebrtc.ChannelKind, data []byte) error {
	frames, err := obwebrtc.EncodePayload(data, 64*1024)
	if err != nil {
		return fmt.Errorf("e2e: phone encode payload: %w", err)
	}
	dc := p.channels[kind]
	for _, fr := range frames {
		if fr.IsText {
			if err := dc.SendText(fr.Text); err != nil {
				return fmt.Errorf("e2e: phone send text: %w", err)
			}
		} else {
			if err := dc.Send(fr.Binary); err != nil {
				return fmt.Errorf("e2e: phone send binary: %w", err)
			}
		}
	}
	return nil
}

// sendRawOn sends one already-marshaled text frame on a data channel.
func (p *Phone) sendRawOn(kind obwebrtc.ChannelKind, text string) error {
	frames, err := obwebrtc.EncodePayload(text, 64*1024)
	if err != nil {
		return fmt.Errorf("e2e: phone encode payload: %w", err)
	}
	dc := p.channels[kind]
	for _, fr := range frames {
		if fr.IsText {
			if err := dc.SendText(fr.Text); err != nil {
				return fmt.Errorf("e2e: phone send text: %w", err)
			}
		} else {
			if err := dc.Send(fr.Binary); err != nil {
				return fmt.Errorf("e2e: phone send binary: %w", err)
			}
		}
	}
	return nil
}

// RPCBody sends one http.request and returns the result body (decoded as
// JSON), or an error when the frame carries an error or a non-2xx status.
func (p *Phone) RPCBody(requestID, method, path string, body any) (json.RawMessage, error) {
	resp, err := p.RPC(requestID, method, path, body)
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("e2e: rpc %s %s error %s: %s", method, path, resp.Error.Code, resp.Error.Message)
	}
	if resp.Result == nil {
		return nil, fmt.Errorf("e2e: rpc %s %s: no result", method, path)
	}
	if resp.Result.Status < 200 || resp.Result.Status >= 300 {
		return nil, fmt.Errorf("e2e: rpc %s %s: status %d", method, path, resp.Result.Status)
	}
	return resp.Result.Body, nil
}

// SendMessageAsync sends one chat message (POST /v1/agents/{id}/messages)
// and returns the requestId without waiting for the reply. The caller
// waits for the reply / marker separately (used by the interrupt test,
// where the turn hangs and the reply only arrives after the interrupt).
func (p *Phone) SendMessageAsync(agentID, text string) (string, error) {
	requestID := "sim-msg-" + randHex(6)
	raw, err := obwebrtc.MarshalRPCRequest(requestID, "POST", "/v1/agents/"+agentID+"/messages", map[string]any{
		"text": text,
	})
	if err != nil {
		return "", err
	}
	if err := p.sendRawOn(obwebrtc.ChannelRPC, string(raw)); err != nil {
		return "", err
	}
	return requestID, nil
}

// SendMessage sends one chat message (POST /v1/agents/{id}/messages) and
// waits for the marker text (REPLY-OK in harness mode) to arrive either in
// the RPC response or in an events-channel chunk (app_sim semantics: the
// marker may arrive on either path; deadline 240s).
func (p *Phone) SendMessage(agentID, text, marker string) (string, error) {
	requestID := "sim-msg-" + randHex(6)
	raw, err := obwebrtc.MarshalRPCRequest(requestID, "POST", "/v1/agents/"+agentID+"/messages", map[string]any{
		"text": text,
	})
	if err != nil {
		return "", err
	}
	if err := p.sendRawOn(obwebrtc.ChannelRPC, string(raw)); err != nil {
		return "", err
	}
	deadline := time.Now().Add(240 * time.Second)
	stash := []phonePayload{}
	defer func() {
		for i := len(stash) - 1; i >= 0; i-- {
			p.stash(stash[i])
		}
	}()
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return "", fmt.Errorf("e2e: phone: chat marker %q not seen within 240s", marker)
		}
		pay, ok := p.recv(remaining)
		if !ok {
			return "", fmt.Errorf("e2e: phone: chat marker %q not seen within 240s", marker)
		}
		if text, ok := pay.data.(string); ok && strings.Contains(text, marker) {
			return "events", nil
		}
		if pay.kind == obwebrtc.ChannelRPC {
			var frame map[string]any
			if err := json.Unmarshal([]byte(pay.data.(string)), &frame); err == nil {
				if frame["type"] == "response" && frame["requestId"] == requestID {
					if res, ok := frame["result"].(map[string]any); ok {
						if b, err := json.Marshal(res["body"]); err == nil && strings.Contains(string(b), marker) {
							return "rpc", nil
						}
						// Contract receipt {messageId, deliveries}:
						// the reply text rides turn events/sync, not
						// the receipt (Bun 202 shape). Accept it;
						// callers verify the marker via the
						// conversation page.
						if b, err := json.Marshal(res["body"]); err == nil && strings.Contains(string(b), `"messageId"`) {
							return "rpc", nil
						}
					}
					// RPC answered but the marker was not in it; keep
					// watching events for a short grace window.
					grace := time.After(10 * time.Second)
					for {
						select {
						case pay2 := <-p.received:
							if t, ok := pay2.data.(string); ok && strings.Contains(t, marker) {
								return "events", nil
							}
							stash = append(stash, pay2)
						case <-grace:
							return "", fmt.Errorf("e2e: phone: chat rpc answered but marker %q never arrived", marker)
						}
					}
				}
			}
		}
		stash = append(stash, pay)
	}
}

// Interrupt sends POST /v1/agents/{id}/interrupt and returns the cancelled
// flag from the response body.
func (p *Phone) Interrupt(agentID string) (bool, error) {
	body, err := p.RPCBody("sim-interrupt-"+randHex(4), "POST", "/v1/agents/"+agentID+"/interrupt", map[string]any{})
	if err != nil {
		return false, err
	}
	var parsed struct {
		Cancelled bool `json:"cancelled"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return false, fmt.Errorf("e2e: phone interrupt body: %w", err)
	}
	return parsed.Cancelled, nil
}

// WaitTurnCompleted waits for an events-channel frame with
// payload.type == "turn-completed" and payload.status == status.
func (p *Phone) WaitTurnCompleted(status string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	stash := []phonePayload{}
	defer func() {
		for i := len(stash) - 1; i >= 0; i-- {
			p.stash(stash[i])
		}
	}()
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("e2e: phone: turn-completed %q not seen", status)
		}
		pay, ok := p.recv(remaining)
		if !ok {
			return fmt.Errorf("e2e: phone: turn-completed %q not seen", status)
		}
		if pay.kind == obwebrtc.ChannelEvents {
			if text, ok := pay.data.(string); ok {
				var frame map[string]any
				if err := json.Unmarshal([]byte(text), &frame); err == nil {
					if payload, ok := frame["payload"].(map[string]any); ok &&
						payload["type"] == "turn-completed" && payload["status"] == status {
						return nil
					}
				}
			}
		}
		stash = append(stash, pay)
	}
}

// UploadAttachment uploads one file over the files channel and registers
// it via POST /v1/attachments. It returns the attachment id (201 + body.id).
func (p *Phone) UploadAttachment(name, mimeType string, data []byte) (string, error) {
	transferID := "sim-transfer-" + randHex(6)
	h := sha256.Sum256(data)
	if err := p.sendOn(obwebrtc.ChannelFiles, map[string]any{
		"version":    2,
		"type":       "file-open",
		"transferId": transferID,
		"name":       name,
		"size":       len(data),
		"mimeType":   mimeType,
		"sha256":     fmt.Sprintf("%x", h),
	}); err != nil {
		return "", fmt.Errorf("e2e: phone file-open: %w", err)
	}
	// Wait for file-ack on the files channel.
	if err := p.waitFilesFrame(func(f map[string]any) bool {
		return f["type"] == "file-ack" && f["transferId"] == transferID
	}, 60*time.Second); err != nil {
		return "", fmt.Errorf("e2e: phone file-ack: %w", err)
	}
	const chunkSize = 64 * 1024
	for off := 0; off < len(data); off += chunkSize {
		end := off + chunkSize
		if end > len(data) {
			end = len(data)
		}
		chunk := obwebrtc.EncodeFileChunk(transferID, uint64(off), data[off:end])
		if err := p.sendBinaryOn(obwebrtc.ChannelFiles, chunk); err != nil {
			return "", fmt.Errorf("e2e: phone file chunk: %w", err)
		}
	}
	// The host dispatches channel frames on separate tasks; chunk and
	// file-complete can race, so wait 700ms before completing (app_sim).
	time.Sleep(700 * time.Millisecond)
	if err := p.sendOn(obwebrtc.ChannelFiles, map[string]any{
		"version":    2,
		"type":       "file-complete",
		"transferId": transferID,
	}); err != nil {
		return "", fmt.Errorf("e2e: phone file-complete: %w", err)
	}
	// POST /v1/attachments with bodyTransferId; retry while the host says
	// the staged upload is incomplete.
	var body json.RawMessage
	var lastErr error
	for attempt := 0; attempt < 20; attempt++ {
		body, lastErr = p.RPCBody("sim-attach-"+randHex(4), "POST", "/v1/attachments?name="+name, map[string]any{
			"bodyTransferId": transferID,
		})
		if lastErr == nil {
			break
		}
		if !strings.Contains(lastErr.Error(), "staged") && !strings.Contains(lastErr.Error(), "409") {
			return "", lastErr
		}
		time.Sleep(200 * time.Millisecond)
	}
	if lastErr != nil {
		return "", fmt.Errorf("e2e: phone attach register: %w", lastErr)
	}
	var parsed struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("e2e: phone attach body: %w", err)
	}
	if parsed.ID == "" {
		return "", fmt.Errorf("e2e: phone attach: empty id in %s", body)
	}
	return parsed.ID, nil
}

// waitFilesFrame waits for a files-channel frame matching pred.
func (p *Phone) waitFilesFrame(pred func(map[string]any) bool, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	stash := []phonePayload{}
	defer func() {
		for i := len(stash) - 1; i >= 0; i-- {
			p.stash(stash[i])
		}
	}()
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("e2e: phone: files frame timeout")
		}
		pay, ok := p.recv(remaining)
		if !ok {
			return fmt.Errorf("e2e: phone: files frame timeout")
		}
		if pay.kind != obwebrtc.ChannelFiles {
			stash = append(stash, pay)
			continue
		}
		text, ok := pay.data.(string)
		if !ok {
			stash = append(stash, pay)
			continue
		}
		var frame map[string]any
		if err := json.Unmarshal([]byte(text), &frame); err != nil {
			stash = append(stash, pay)
			continue
		}
		if pred(frame) {
			return nil
		}
		stash = append(stash, pay)
	}
}

// DownloadAttachment downloads one attachment (GET /v1/attachments/{id})
// and reassembles the file from the files channel, comparing nothing here
// (the caller compares bytes + SHA).
func (p *Phone) DownloadAttachment(id string) ([]byte, error) {
	resp, err := p.RPC("sim-dl-"+randHex(4), "GET", "/v1/attachments/"+id, map[string]any{})
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("e2e: rpc download error %s: %s", resp.Error.Code, resp.Error.Message)
	}
	if resp.Result == nil || resp.Result.Status != 200 || resp.Result.File == nil {
		return nil, fmt.Errorf("e2e: phone download: unexpected result %+v", resp.Result)
	}
	want := resp.Result.File.Size
	// The file streams back over the files channel (chunks + file-complete).
	buf := make([]byte, 0, want)
	deadline := time.Now().Add(60 * time.Second)
	stash := []phonePayload{}
	defer func() {
		for i := len(stash) - 1; i >= 0; i-- {
			p.stash(stash[i])
		}
	}()
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("e2e: phone download: timeout after %d/%d bytes", len(buf), want)
		}
		pay, ok := p.recv(remaining)
		if !ok {
			return nil, fmt.Errorf("e2e: phone download: timeout after %d/%d bytes", len(buf), want)
		}
		if pay.kind != obwebrtc.ChannelFiles {
			stash = append(stash, pay)
			continue
		}
		switch data := pay.data.(type) {
		case []byte:
			_, off, payload, err := obwebrtc.DecodeFileChunk(data)
			if err != nil {
				stash = append(stash, pay)
				continue
			}
			if int(off) == len(buf) {
				buf = append(buf, payload...)
			} else {
				stash = append(stash, pay)
			}
		case string:
			var frame map[string]any
			if err := json.Unmarshal([]byte(data), &frame); err != nil {
				stash = append(stash, pay)
				continue
			}
			if frame["type"] == "file-complete" {
				return buf, nil
			}
			stash = append(stash, pay)
		}
	}
}
