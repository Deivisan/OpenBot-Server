package webrtc

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
)

// udpSendtoAvailable probes whether this environment permits unconnected
// UDP (sendto). The build VM's sandbox blocks it (EPERM), which makes live
// WebRTC ICE impossible there; CI runners permit it. Live-transport tests
// skip when it is unavailable instead of failing on the environment.
func udpSendtoAvailable() bool {
	a, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		return false
	}
	defer a.Close()
	b, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		return false
	}
	defer b.Close()
	_, err = a.WriteTo([]byte("ping"), b.LocalAddr())
	return err == nil
}

func skipIfNoUDP(t *testing.T) {
	t.Helper()
	if !udpSendtoAvailable() {
		t.Skip("UDP sendto is blocked in this sandbox (operation not permitted); live WebRTC ICE cannot run here. Runs in CI.")
	}
}

// fakeSignal is a hermetic Signal server: it answers hello with ready and
// relays offer/answer/ice-candidate between the bridge (host) and the test's
// phone client. Scripted server messages go to the host via sendToHost.
type fakeSignal struct {
	t      *testing.T
	server *httptest.Server

	mu            sync.Mutex
	hostConn      *websocket.Conn
	clientConn    *websocket.Conn
	hostWriteMu   sync.Mutex
	clientWriteMu sync.Mutex
}

func newFakeSignal(t *testing.T) *fakeSignal {
	t.Helper()
	f := &fakeSignal{t: t}
	mux := http.NewServeMux()
	mux.HandleFunc("/signal", func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		go f.serveConn(conn)
	})
	f.server = httptest.NewServer(mux)
	return f
}

func (f *fakeSignal) wsURL() string {
	return "ws" + strings.TrimPrefix(f.server.URL, "http") + "/signal"
}

func (f *fakeSignal) close() { f.server.Close() }

func (f *fakeSignal) serveConn(conn *websocket.Conn) {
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
	ready := `{"version":1,"type":"ready","connectionId":null,"resumeToken":"resume-` + hello.Peer + `","iceServers":[]}`
	f.mu.Lock()
	if hello.Peer == "host" {
		f.hostConn = conn
	} else {
		f.clientConn = conn
	}
	f.mu.Unlock()
	if err := f.writeTo(conn, []byte(ready)); err != nil {
		_ = conn.Close()
		return
	}
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var msg struct {
			Type string `json:"type"`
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
		f.mu.Unlock()
		switch msg.Type {
		case "offer":
			if !isHost && other != nil {
				_ = f.writeTo(other, raw)
			}
		case "answer":
			if isHost && other != nil {
				_ = f.writeTo(other, raw)
			}
		case "ice-candidate":
			if other != nil {
				_ = f.writeTo(other, raw)
			}
		}
	}
}

// writeTo serializes websocket writes (gorilla forbids concurrent writes).
func (f *fakeSignal) writeTo(conn *websocket.Conn, raw []byte) error {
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

// sendToHost delivers one scripted server message to the current host.
func (f *fakeSignal) sendToHost(raw []byte) error {
	f.mu.Lock()
	conn := f.hostConn
	f.mu.Unlock()
	if conn == nil {
		return fmt.Errorf("fakeSignal: no host connected")
	}
	return f.writeTo(conn, raw)
}

// closeHost closes the current host connection from the server side, as a
// dropped Signal socket would.
func (f *fakeSignal) closeHost() {
	f.mu.Lock()
	conn := f.hostConn
	f.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

func peerReadyMessage(connectionID, sessionID string, resumed bool) []byte {
	return []byte(fmt.Sprintf(
		`{"version":1,"type":"peer-ready","connectionId":%q,"sessionId":%q,"userId":"u1","membershipId":"m1","role":"member","sessionExpiresAt":1790000000000,"resumed":%v}`,
		connectionID, sessionID, resumed))
}

// recordingHandler collects bridge events for assertions.
type recordingHandler struct {
	mu     sync.Mutex
	events []Event
	notify chan struct{}
}

func newRecordingHandler() *recordingHandler {
	return &recordingHandler{notify: make(chan struct{}, 1)}
}

func (h *recordingHandler) OnEvent(ev Event) {
	h.mu.Lock()
	h.events = append(h.events, ev)
	h.mu.Unlock()
	select {
	case h.notify <- struct{}{}:
	default:
	}
}

func (h *recordingHandler) snapshot() []Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Event, len(h.events))
	copy(out, h.events)
	return out
}

// waitFor polls until pred matches an event or the timeout fires.
func (h *recordingHandler) waitFor(t *testing.T, timeout time.Duration, pred func(Event) bool) Event {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, ev := range h.snapshot() {
			if pred(ev) {
				return ev
			}
		}
		select {
		case <-h.notify:
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatalf("timed out after %v waiting for event; got: %+v", timeout, h.snapshot())
	return Event{}
}

func (h *recordingHandler) has(t *testing.T, pred func(Event) bool) bool {
	t.Helper()
	for _, ev := range h.snapshot() {
		if pred(ev) {
			return true
		}
	}
	return false
}

// phonePayload is one reassembled payload received on a phone channel.
type phonePayload struct {
	kind ChannelKind
	data any
}

// phonePeer is the test's "phone": a pion offerer with four data channels
// and a client websocket to the fake Signal server.
type phonePeer struct {
	t            *testing.T
	connectionID string
	pc           *webrtc.PeerConnection
	channels     map[ChannelKind]*webrtc.DataChannel
	decoders     map[ChannelKind]*PayloadDecoder
	received     chan phonePayload
	opened       chan ChannelKind
	mu           sync.Mutex
}

func newPhonePeer(t *testing.T, connectionID string) *phonePeer {
	t.Helper()
	pc, err := defaultNewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	p := &phonePeer{
		t:            t,
		connectionID: connectionID,
		pc:           pc,
		channels:     make(map[ChannelKind]*webrtc.DataChannel),
		decoders:     make(map[ChannelKind]*PayloadDecoder),
		received:     make(chan phonePayload, 16),
		opened:       make(chan ChannelKind, 4),
	}
	for _, kind := range ChannelKinds {
		label := channelLabels[kind]
		ch, err := pc.CreateDataChannel(label, nil)
		if err != nil {
			t.Fatal(err)
		}
		p.channels[kind] = ch
		p.decoders[kind] = NewPayloadDecoder()
		k := kind
		ch.OnOpen(func() { p.opened <- k })
		ch.OnMessage(func(msg webrtc.DataChannelMessage) {
			var data any
			if msg.IsString {
				data = string(msg.Data)
			} else {
				data = msg.Data
			}
			p.mu.Lock()
			dec := p.decoders[k]
			p.mu.Unlock()
			out, err := dec.Push(data)
			if err != nil {
				t.Errorf("phone %s channel %s decode: %v", connectionID, k, err)
				return
			}
			if out != nil {
				p.received <- phonePayload{kind: k, data: out}
			}
		})
	}
	return p
}

// offer creates the offer and returns its SDP.
func (p *phonePeer) offer() string {
	offer, err := p.pc.CreateOffer(nil)
	if err != nil {
		p.t.Fatal(err)
	}
	if err := p.pc.SetLocalDescription(offer); err != nil {
		p.t.Fatal(err)
	}
	return offer.SDP
}

// waitOpen waits until all four channels report open.
func (p *phonePeer) waitOpen(t *testing.T, timeout time.Duration) {
	t.Helper()
	seen := make(map[ChannelKind]bool)
	deadline := time.Now().Add(timeout)
	for len(seen) < len(ChannelKinds) {
		select {
		case kind := <-p.opened:
			seen[kind] = true
		case <-time.After(time.Until(deadline)):
			t.Fatalf("phone %s: only %d/4 channels opened", p.connectionID, len(seen))
		}
	}
}

// send frames data on one channel, like the bridge does.
func (p *phonePeer) send(kind ChannelKind, data any) {
	frames, err := EncodePayload(data, 64*1024)
	if err != nil {
		p.t.Fatal(err)
	}
	ch := p.channels[kind]
	for _, f := range frames {
		if f.IsText {
			if err := ch.SendText(f.Text); err != nil {
				p.t.Fatal(err)
			}
		} else if err := ch.Send(f.Binary); err != nil {
			p.t.Fatal(err)
		}
	}
}

// phoneClient is the test-side Signal client: one websocket, many peers,
// dispatching answers and candidates by connectionId.
type phoneClient struct {
	t       *testing.T
	conn    *websocket.Conn
	writeMu sync.Mutex
	mu      sync.Mutex
	peers   map[string]*phonePeer
	// candidatesReceived counts ice-candidate messages relayed from the host.
	candidatesReceived int
}

func (c *phoneClient) receivedCandidates() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.candidatesReceived
}

func newPhoneClient(t *testing.T, url string) *phoneClient {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &phoneClient{t: t, conn: conn, peers: make(map[string]*phonePeer)}
	hello := `{"type":"hello","version":1,"peer":"client","token":"tok","multiplex":true,"goAway":true}`
	if err := conn.WriteMessage(websocket.TextMessage, []byte(hello)); err != nil {
		t.Fatal(err)
	}
	go c.readLoop()
	return c
}

func (c *phoneClient) addPeer(p *phonePeer) {
	c.mu.Lock()
	c.peers[p.connectionID] = p
	c.mu.Unlock()
	p.pc.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate == nil {
			return
		}
		init := candidate.ToJSON()
		raw, err := json.Marshal(map[string]any{
			"version": 1, "type": "ice-candidate", "connectionId": p.connectionID,
			"channel": "team", "candidate": init.Candidate,
			"sdpMid": init.SDPMid, "sdpMLineIndex": init.SDPMLineIndex,
		})
		if err != nil {
			return
		}
		c.writeMu.Lock()
		_ = c.conn.WriteMessage(websocket.TextMessage, raw)
		c.writeMu.Unlock()
	})
}

func (c *phoneClient) sendOffer(p *phonePeer) {
	raw, err := json.Marshal(map[string]any{
		"version": 1, "type": "offer", "connectionId": p.connectionID,
		"channel": "team", "sdp": p.offer(),
	})
	if err != nil {
		c.t.Fatal(err)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.conn.WriteMessage(websocket.TextMessage, raw); err != nil {
		c.t.Fatal(err)
	}
}

func (c *phoneClient) readLoop() {
	for {
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		var msg struct {
			Type          string  `json:"type"`
			ConnectionID  string  `json:"connectionId"`
			SDP           string  `json:"sdp"`
			Candidate     string  `json:"candidate"`
			SDPMid        *string `json:"sdpMid"`
			SDPMLineIndex *uint16 `json:"sdpMLineIndex"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		c.mu.Lock()
		peer := c.peers[msg.ConnectionID]
		c.mu.Unlock()
		if peer == nil {
			continue
		}
		switch msg.Type {
		case "answer":
			_ = peer.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: msg.SDP})
		case "ice-candidate":
			c.mu.Lock()
			c.candidatesReceived++
			c.mu.Unlock()
			_ = peer.pc.AddICECandidate(webrtc.ICECandidateInit{
				Candidate: msg.Candidate, SDPMid: msg.SDPMid, SDPMLineIndex: msg.SDPMLineIndex,
			})
		}
	}
}

// waitPayload waits for one reassembled payload on a phone channel.
func waitPayload(t *testing.T, p *phonePeer, kind ChannelKind, timeout time.Duration) any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case got := <-p.received:
			if got.kind == kind {
				return got.data
			}
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatalf("timed out waiting for a %s payload on phone %s", kind, p.connectionID)
	return nil
}

func TestBridgeE2E_Basic(t *testing.T) {
	skipIfNoUDP(t)
	signal := newFakeSignal(t)
	defer signal.close()

	handler := newRecordingHandler()
	bridge := New(handler, Options{})
	bridge.Start()
	defer bridge.Stop()
	if err := bridge.Connect("host", signal.wsURL(), "tok"); err != nil {
		t.Fatal(err)
	}
	handler.waitFor(t, 10*time.Second, func(ev Event) bool { return ev.Type == EventSignalReady })

	// The server announces a peer; the bridge creates it and emits incoming.
	if err := signal.sendToHost(peerReadyMessage("c1", "s1", false)); err != nil {
		t.Fatal(err)
	}
	incoming := handler.waitFor(t, 10*time.Second, func(ev Event) bool { return ev.Type == EventIncoming })
	peerID := incoming.PeerID
	if incoming.Incoming == nil || incoming.Incoming.ConnectionID != "c1" {
		t.Fatalf("unexpected incoming: %+v", incoming)
	}

	// The phone offers; the bridge answers; ICE trickles both ways.
	client := newPhoneClient(t, signal.wsURL())
	phone := newPhonePeer(t, "c1")
	client.addPeer(phone)
	client.sendOffer(phone)

	connected := handler.waitFor(t, 15*time.Second, func(ev Event) bool {
		return ev.Type == EventConnected && ev.PeerID == peerID
	})
	if connected.Binding == nil || connected.Binding.LocalFingerprint == "" || connected.Binding.RemoteFingerprint == "" {
		t.Fatalf("connected without fingerprints: %+v", connected)
	}
	phone.waitOpen(t, 15*time.Second)

	// Phone -> bridge on rpc.
	phone.send(ChannelRPC, "hello-rpc")
	data := handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventData && ev.PeerID == peerID && ev.Channel == ChannelRPC
	})
	if s, ok := data.Data.(string); !ok || s != "hello-rpc" {
		t.Fatalf("bridge got %T %v, want hello-rpc", data.Data, data.Data)
	}

	// Bridge -> phone on rpc.
	if err := bridge.Send(peerID, ChannelRPC, "hello-back"); err != nil {
		t.Fatal(err)
	}
	if got := waitPayload(t, phone, ChannelRPC, 10*time.Second); got != "hello-back" {
		t.Fatalf("phone got %T %v, want hello-back", got, got)
	}

	// A 200,000-char payload on files: multi-frame, each frame <= 65,536,
	// reassembled intact by the bridge.
	big := strings.Repeat("x", 200_000)
	frames, err := EncodePayload(big, 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) < 4 {
		t.Fatalf("expected at least 4 frames for 200KB, got %d", len(frames))
	}
	for i, f := range frames {
		if len(f.Binary) > 65_536 {
			t.Fatalf("frame %d is %d bytes, over 65,536", i, len(f.Binary))
		}
	}
	phone.send(ChannelFiles, big)
	data = handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventData && ev.PeerID == peerID && ev.Channel == ChannelFiles
	})
	if s, ok := data.Data.(string); !ok || s != big {
		t.Fatalf("bridge got %T len %d, want 200,000 chars", data.Data, len(s))
	}

	// Binary payload round-trips as []byte.
	phone.send(ChannelEvents, []byte{0, 1, 2, 3, 255})
	data = handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventData && ev.PeerID == peerID && ev.Channel == ChannelEvents
	})
	if b, ok := data.Data.([]byte); !ok || string(b) != string([]byte{0, 1, 2, 3, 255}) {
		t.Fatalf("bridge got %T %v, want binary", data.Data, data.Data)
	}
}

func TestBridgeE2E_MoveAndReconfirm(t *testing.T) {
	skipIfNoUDP(t)
	signal := newFakeSignal(t)
	defer signal.close()

	handler := newRecordingHandler()
	bridge := New(handler, Options{ClientReconfirmMs: 600 * time.Millisecond})
	bridge.Start()
	defer bridge.Stop()
	if err := bridge.Connect("host", signal.wsURL(), "tok"); err != nil {
		t.Fatal(err)
	}
	handler.waitFor(t, 10*time.Second, func(ev Event) bool { return ev.Type == EventSignalReady })

	client := newPhoneClient(t, signal.wsURL())

	// Healthy peer S1: full WebRTC handshake.
	if err := signal.sendToHost(peerReadyMessage("c1", "s1", false)); err != nil {
		t.Fatal(err)
	}
	s1 := handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventIncoming && ev.Incoming.ConnectionID == "c1"
	})
	phone1 := newPhonePeer(t, "c1")
	client.addPeer(phone1)
	client.sendOffer(phone1)
	handler.waitFor(t, 15*time.Second, func(ev Event) bool {
		return ev.Type == EventConnected && ev.PeerID == s1.PeerID
	})
	phone1.waitOpen(t, 15*time.Second)

	// Ghost peer G: fully connected, but never re-announced after the move.
	if err := signal.sendToHost(peerReadyMessage("cG", "sG", false)); err != nil {
		t.Fatal(err)
	}
	g := handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventIncoming && ev.Incoming.ConnectionID == "cG"
	})
	phoneG := newPhonePeer(t, "cG")
	client.addPeer(phoneG)
	client.sendOffer(phoneG)
	handler.waitFor(t, 15*time.Second, func(ev Event) bool {
		return ev.Type == EventConnected && ev.PeerID == g.PeerID
	})
	phoneG.waitOpen(t, 15*time.Second)

	// Half-open peer H: announced but never offered; its rpc never opens.
	if err := signal.sendToHost(peerReadyMessage("cH", "sH", false)); err != nil {
		t.Fatal(err)
	}
	h := handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventIncoming && ev.Incoming.ConnectionID == "cH"
	})

	// Move to the same home (a fresh socket). The half-open peer drops
	// during the move; the healthy peer survives.
	moveErr := make(chan error, 1)
	go func() { moveErr <- bridge.MoveSignal("host", signal.wsURL(), "tok") }()
	handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventDisconnected && ev.PeerID == h.PeerID
	})
	select {
	case err := <-moveErr:
		if err != nil {
			t.Fatalf("MoveSignal: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("MoveSignal did not settle")
	}
	handler.waitFor(t, 10*time.Second, func(ev Event) bool { return ev.Type == EventSignalReady })

	// The server re-announces the healthy peer as resumed under a new
	// connectionId: the bridge re-keys it without recreating the peer.
	if err := signal.sendToHost(peerReadyMessage("c1-new", "s1", true)); err != nil {
		t.Fatal(err)
	}
	// No new incoming: a resumed re-key is silent.
	time.Sleep(200 * time.Millisecond)
	if handler.has(t, func(ev Event) bool {
		return ev.Type == EventIncoming && ev.Incoming != nil && ev.Incoming.ConnectionID == "c1-new"
	}) {
		t.Fatal("resumed peer-ready must not emit a second incoming")
	}

	// The ghost is dropped once its online budget runs out; the healthy
	// peer stays up and still sends.
	handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventDisconnected && ev.PeerID == g.PeerID
	})
	if handler.has(t, func(ev Event) bool {
		return ev.Type == EventDisconnected && ev.PeerID == s1.PeerID
	}) {
		t.Fatal("healthy peer was dropped after the move")
	}
	if err := bridge.Send(s1.PeerID, ChannelRPC, "still-alive"); err != nil {
		t.Fatalf("send to re-keyed peer: %v", err)
	}
	if got := waitPayload(t, phone1, ChannelRPC, 10*time.Second); got != "still-alive" {
		t.Fatalf("phone got %T %v, want still-alive", got, got)
	}
}

// connectionIDs returns the live connection ids for a host.
func connectionIDs(b *Bridge, hostID string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	h := b.hosts[hostID]
	if h == nil {
		return nil
	}
	out := make([]string, 0, len(h.connections))
	for id := range h.connections {
		out = append(out, id)
	}
	return out
}

// connectionPeerID returns the peer id behind a connection id.
func connectionPeerID(b *Bridge, hostID, connectionID string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	h := b.hosts[hostID]
	if h == nil {
		return ""
	}
	c := h.connections[connectionID]
	if c == nil {
		return ""
	}
	return c.peerID
}

// waitCondition polls until cond is true or the timeout fires.
func waitCondition(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, what)
}

// TestBridgeSignalHandshake covers the Signal half without live ICE: the
// hello/ready/peer-ready flow, the offer/answer exchange (a valid answer SDP
// with a DTLS fingerprint reaches the phone), and ICE candidates flowing from
// the bridge to the phone (gathering does not need connectivity). Channel
// binding needs the SCTP association, so it is covered by the live e2e
// (TestBridgeE2E_Basic) instead.
func TestBridgeSignalHandshake(t *testing.T) {
	signal := newFakeSignal(t)
	defer signal.close()

	handler := newRecordingHandler()
	bridge := New(handler, Options{})
	bridge.Start()
	defer bridge.Stop()
	if err := bridge.Connect("host", signal.wsURL(), "tok"); err != nil {
		t.Fatal(err)
	}
	handler.waitFor(t, 10*time.Second, func(ev Event) bool { return ev.Type == EventSignalReady })

	if err := signal.sendToHost(peerReadyMessage("c1", "s1", false)); err != nil {
		t.Fatal(err)
	}
	incoming := handler.waitFor(t, 10*time.Second, func(ev Event) bool { return ev.Type == EventIncoming })
	peerID := incoming.PeerID

	client := newPhoneClient(t, signal.wsURL())
	phone := newPhonePeer(t, "c1")
	client.addPeer(phone)
	client.sendOffer(phone)

	// The bridge answers: a valid SDP with a DTLS fingerprint reaches the phone.
	waitCondition(t, 10*time.Second, "the answer to reach the phone", func() bool {
		return phone.pc.RemoteDescription() != nil
	})
	sdp := phone.pc.RemoteDescription().SDP
	if _, ok := sdpFingerprint(sdp); !ok {
		t.Fatalf("answer SDP has no sha-256 fingerprint:\n%s", sdp)
	}

	// ICE candidates trickle from the bridge to the phone.
	waitCondition(t, 10*time.Second, "a bridge ICE candidate to reach the phone", func() bool {
		return client.receivedCandidates() >= 1
	})

	// No error and no teardown while the handshake runs.
	if handler.has(t, func(ev Event) bool {
		return (ev.Type == EventError || ev.Type == EventDisconnected) && ev.PeerID == peerID
	}) {
		t.Fatalf("unexpected error/disconnect for the peer: %+v", handler.snapshot())
	}
}

// TestBridgeSignalErrors covers the Signal error and lifecycle messages
// without live ICE: host-waiting, go-away, a non-terminal permission_denied,
// sessions-ended and disconnect dropping only their peer, and a terminal
// session_revoked closing the whole host.
func TestBridgeSignalErrors(t *testing.T) {
	signal := newFakeSignal(t)
	defer signal.close()

	handler := newRecordingHandler()
	bridge := New(handler, Options{})
	bridge.Start()
	defer bridge.Stop()
	if err := bridge.Connect("host", signal.wsURL(), "tok"); err != nil {
		t.Fatal(err)
	}
	handler.waitFor(t, 10*time.Second, func(ev Event) bool { return ev.Type == EventSignalReady })

	if err := signal.sendToHost(peerReadyMessage("c1", "s1", false)); err != nil {
		t.Fatal(err)
	}
	p1 := handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventIncoming && ev.Incoming.ConnectionID == "c1"
	})
	if err := signal.sendToHost(peerReadyMessage("c2", "s2", false)); err != nil {
		t.Fatal(err)
	}
	p2 := handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventIncoming && ev.Incoming.ConnectionID == "c2"
	})

	// host-waiting with the home-watch capability.
	if err := signal.sendToHost([]byte(`{"version":1,"type":"host-waiting","resumeToken":"r2","capabilities":["home-watch"]}`)); err != nil {
		t.Fatal(err)
	}
	ev := handler.waitFor(t, 10*time.Second, func(ev Event) bool { return ev.Type == EventHostWaiting })
	if !ev.HasWatchCapability {
		t.Fatalf("hostWaiting without the watch capability: %+v", ev)
	}

	// go-away drains the home.
	if err := signal.sendToHost([]byte(`{"version":1,"type":"go-away","withinMs":120000}`)); err != nil {
		t.Fatal(err)
	}
	ev = handler.waitFor(t, 10*time.Second, func(ev Event) bool { return ev.Type == EventSignalGoAway })
	if ev.WithinMs != 120000 {
		t.Fatalf("go-away withinMs %d, want 120000", ev.WithinMs)
	}

	// permission_denied is NOT terminal: the host stays up.
	if err := signal.sendToHost([]byte(`{"version":1,"type":"error","code":"permission_denied","message":"no"}`)); err != nil {
		t.Fatal(err)
	}
	ev = handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventError && ev.Code == "permission_denied"
	})
	if ev.Terminal {
		t.Fatalf("permission_denied must not be terminal: %+v", ev)
	}
	time.Sleep(200 * time.Millisecond)
	if handler.has(t, func(ev Event) bool {
		return ev.Type == EventDisconnected && ev.PeerID == "host"
	}) {
		t.Fatal("host closed after a non-terminal error")
	}

	// sessions-ended drops only its peer.
	if err := signal.sendToHost([]byte(`{"version":1,"type":"sessions-ended","sessionIds":["s1"]}`)); err != nil {
		t.Fatal(err)
	}
	handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventDisconnected && ev.PeerID == p1.PeerID
	})
	if handler.has(t, func(ev Event) bool {
		return ev.Type == EventDisconnected && ev.PeerID == p2.PeerID
	}) {
		t.Fatal("sessions-ended dropped the wrong peer")
	}

	// disconnect drops only its connection.
	if err := signal.sendToHost([]byte(`{"version":1,"type":"disconnect","connectionId":"c2"}`)); err != nil {
		t.Fatal(err)
	}
	handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventDisconnected && ev.PeerID == p2.PeerID
	})

	// session_revoked IS terminal: the host closes.
	if err := signal.sendToHost([]byte(`{"version":1,"type":"error","code":"session_revoked","message":"gone"}`)); err != nil {
		t.Fatal(err)
	}
	ev = handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventError && ev.Code == "session_revoked"
	})
	if !ev.Terminal {
		t.Fatalf("session_revoked must be terminal: %+v", ev)
	}
	handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventDisconnected && ev.PeerID == "host"
	})
}

// TestBridgeResumedRekey covers the resumed re-key without live ICE: a
// peer-ready with resumed=true under a new connectionId re-keys the same
// connection object (same peer id, no second incoming).
func TestBridgeResumedRekey(t *testing.T) {
	signal := newFakeSignal(t)
	defer signal.close()

	handler := newRecordingHandler()
	bridge := New(handler, Options{})
	bridge.Start()
	defer bridge.Stop()
	if err := bridge.Connect("host", signal.wsURL(), "tok"); err != nil {
		t.Fatal(err)
	}
	handler.waitFor(t, 10*time.Second, func(ev Event) bool { return ev.Type == EventSignalReady })

	if err := signal.sendToHost(peerReadyMessage("c1", "s1", false)); err != nil {
		t.Fatal(err)
	}
	incoming := handler.waitFor(t, 10*time.Second, func(ev Event) bool { return ev.Type == EventIncoming })
	peerID := incoming.PeerID

	if err := signal.sendToHost(peerReadyMessage("c1-new", "s1", true)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if handler.has(t, func(ev Event) bool {
		return ev.Type == EventIncoming && ev.Incoming != nil && ev.Incoming.ConnectionID == "c1-new"
	}) {
		t.Fatal("resumed peer-ready must not emit a second incoming")
	}
	ids := connectionIDs(bridge, "host")
	if len(ids) != 1 || ids[0] != "c1-new" {
		t.Fatalf("connection map after re-key: %v, want [c1-new]", ids)
	}
	if got := connectionPeerID(bridge, "host", "c1-new"); got != peerID {
		t.Fatalf("re-keyed connection has peer %q, want %q (same object)", got, peerID)
	}
	if handler.has(t, func(ev Event) bool {
		return ev.Type == EventDisconnected && ev.PeerID == peerID
	}) {
		t.Fatal("re-key dropped the peer")
	}
}

// TestBridgeGhostDropAfterReconnect covers the re-confirmation clock without
// live ICE: after the Signal socket drops and reconnects, a session that is
// never re-announced is dropped as a ghost once its online budget runs out,
// while a session re-announced as resumed survives.
func TestBridgeGhostDropAfterReconnect(t *testing.T) {
	signal := newFakeSignal(t)
	defer signal.close()

	handler := newRecordingHandler()
	bridge := New(handler, Options{ClientReconfirmMs: 600 * time.Millisecond})
	bridge.Start()
	defer bridge.Stop()
	if err := bridge.Connect("host", signal.wsURL(), "tok"); err != nil {
		t.Fatal(err)
	}
	handler.waitFor(t, 10*time.Second, func(ev Event) bool { return ev.Type == EventSignalReady })

	if err := signal.sendToHost(peerReadyMessage("c1", "s1", false)); err != nil {
		t.Fatal(err)
	}
	healthy := handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventIncoming && ev.Incoming.ConnectionID == "c1"
	})
	if err := signal.sendToHost(peerReadyMessage("cG", "sG", false)); err != nil {
		t.Fatal(err)
	}
	ghost := handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventIncoming && ev.Incoming.ConnectionID == "cG"
	})

	// Drop the socket from the server side; the bridge reconnects on its
	// own backoff and the fake server answers the new hello with ready.
	// waitFor would match the FIRST ready, so count readies instead.
	signal.closeHost()
	waitCondition(t, 10*time.Second, "the bridge to reconnect (second signalReady)", func() bool {
		n := 0
		for _, ev := range handler.snapshot() {
			if ev.Type == EventSignalReady {
				n++
			}
		}
		return n >= 2
	})

	// Re-announce only the healthy session, as resumed.
	if err := signal.sendToHost(peerReadyMessage("c1-new", "s1", true)); err != nil {
		t.Fatal(err)
	}

	// The ghost is dropped once its online budget runs out.
	handler.waitFor(t, 10*time.Second, func(ev Event) bool {
		return ev.Type == EventDisconnected && ev.PeerID == ghost.PeerID
	})
	if handler.has(t, func(ev Event) bool {
		return ev.Type == EventDisconnected && ev.PeerID == healthy.PeerID
	}) {
		t.Fatal("re-announced healthy peer was dropped as a ghost")
	}
}

// TestSDPFingerprintCRLF locks in the fingerprint parse for real pion SDPs,
// which use CRLF line endings (a $ anchor before \r never matches).
func TestSDPFingerprintCRLF(t *testing.T) {
	sdp := "v=0\r\n" +
		"o=- 1 2 IN IP4 0.0.0.0\r\n" +
		"a=fingerprint:sha-256 aa:bb:cc:dd:ee:ff:00:11:22:33:44:55:66:77:88:99:aa:bb:cc:dd:ee:ff:00:11:22:33:44:55:66:77:88:99\r\n" +
		"m=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n"
	fp, ok := sdpFingerprint(sdp)
	if !ok {
		t.Fatal("sdpFingerprint did not match a CRLF SDP")
	}
	if fp != "AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99" {
		t.Fatalf("unexpected fingerprint: %s", fp)
	}
	if _, ok := sdpFingerprint("v=0\r\nno fingerprint here\r\n"); ok {
		t.Fatal("sdpFingerprint matched an SDP without a fingerprint")
	}
}
