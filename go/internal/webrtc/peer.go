package webrtc

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/pion/webrtc/v4"
)

// sendDrainThreshold is the buffered-amount ceiling a channel must drain
// below before the next frame is sent (1 MiB, Bun parity).
const sendDrainThreshold = 1024 * 1024

// sendDrainTimeout bounds one drain wait (60 s, Bun parity).
const sendDrainTimeout = 60 * time.Second

// sendDrainPoll is the drain poll interval (50 ms, Bun parity).
const sendDrainPoll = 50 * time.Millisecond

// localCandidate is a local ICE candidate held until the answer is sent:
// the peer cannot take a candidate before it applied the answer.
type localCandidate struct {
	candidate     string
	sdpMid        *string
	sdpMLineIndex *int
}

// connection is one remote peer: its RTCPeerConnection, four data channels
// and the queues the Signal handshake needs. All fields are guarded by the
// bridge mutex (b.mu); pion callbacks never call pion while holding it.
type connection struct {
	peerID       string
	connectionID string
	sessionID    string
	host         *hostState

	pc            *webrtc.PeerConnection
	channels      map[ChannelKind]*webrtc.DataChannel
	decoders      map[ChannelKind]*PayloadDecoder
	pendingRemote []webrtc.ICECandidateInit
	pendingLocal  []localCandidate

	answerSent bool
	connected  bool
	pathLost   bool
	closed     bool
}

// loopbackAPI is the pion API used for peer connections. It includes
// loopback ICE candidates: the host and the app run on the same device, so
// 127.0.0.1 is the most reliable path (and the only one that works inside
// the build VM, whose external interface does not route UDP back to
// itself). ICE only adds a candidate; it still picks the best working pair.
var loopbackAPI = func() *webrtc.API {
	var se webrtc.SettingEngine
	se.SetIncludeLoopbackCandidate(true)
	return webrtc.NewAPI(webrtc.WithSettingEngine(se))
}()

// defaultNewPeerConnection creates a peer connection with loopback ICE.
func defaultNewPeerConnection(config webrtc.Configuration) (*webrtc.PeerConnection, error) {
	return loopbackAPI.NewPeerConnection(config)
}

// newConnection creates the pion peer connection for a peer-ready and wires
// its callbacks. It touches only the fresh connection, so the caller must
// NOT hold b.mu (the callbacks it wires acquire the lock when they fire).
func newConnection(host *hostState, peerID, connectionID, sessionID string) (*connection, error) {
	c := &connection{
		peerID:       peerID,
		connectionID: connectionID,
		sessionID:    sessionID,
		host:         host,
		channels:     make(map[ChannelKind]*webrtc.DataChannel),
		decoders:     make(map[ChannelKind]*PayloadDecoder),
	}
	pc, err := host.bridge.newPC(host.iceConfiguration())
	if err != nil {
		return nil, fmt.Errorf("webrtc: create peer connection: %w", err)
	}
	c.pc = pc
	pc.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		c.onICECandidate(candidate)
	})
	pc.OnDataChannel(func(channel *webrtc.DataChannel) {
		c.onDataChannel(channel)
	})
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		c.onConnectionStateChange(state)
	})
	return c, nil
}

// onICECandidate holds local candidates until the answer is sent, then
// forwards them as Signal ice-candidate messages.
func (c *connection) onICECandidate(candidate *webrtc.ICECandidate) {
	if candidate == nil {
		return
	}
	init := candidate.ToJSON()
	lc := localCandidate{candidate: init.Candidate, sdpMid: init.SDPMid}
	if init.SDPMLineIndex != nil {
		n := int(*init.SDPMLineIndex)
		lc.sdpMLineIndex = &n
	}
	b := c.host.bridge
	b.mu.Lock()
	closed := c.closed
	answerSent := c.answerSent
	if !closed && !answerSent {
		c.pendingLocal = append(c.pendingLocal, lc)
	}
	b.mu.Unlock()
	if closed || !answerSent {
		return
	}
	b.debugf("[ice->] %s %s", c.connectionID, lc.candidate)
	c.host.sendSignal(iceCandidateMessage(c.connectionID, lc.candidate, lc.sdpMid, lc.sdpMLineIndex))
}

// onDataChannel binds an incoming data channel, refusing the browser
// egress channel and any unknown label.
func (c *connection) onDataChannel(channel *webrtc.DataChannel) {
	label := channel.Label()
	if label == browserEgressChannelLabel {
		_ = channel.Close()
		return
	}
	kind, ok := channelKindForLabel(label)
	if !ok {
		_ = channel.Close()
		return
	}
	b := c.host.bridge
	b.mu.Lock()
	if c.closed {
		b.mu.Unlock()
		_ = channel.Close()
		return
	}
	channel.SetBufferedAmountLowThreshold(sendDrainThreshold)
	c.channels[kind] = channel
	c.decoders[kind] = NewPayloadDecoder()
	b.mu.Unlock()

	channel.OnOpen(func() { c.onChannelOpen(kind) })
	channel.OnMessage(func(msg webrtc.DataChannelMessage) { c.onChannelMessage(kind, msg) })
	channel.OnError(func(err error) { c.onChannelError(kind, err) })
	channel.OnClose(func() { c.onChannelClose(kind) })
}

// onChannelOpen reports connected once all four channels are open.
func (c *connection) onChannelOpen(kind ChannelKind) {
	b := c.host.bridge
	b.mu.Lock()
	if c.closed {
		b.mu.Unlock()
		return
	}
	allOpen := true
	for _, name := range ChannelKinds {
		ch := c.channels[name]
		if ch == nil || ch.ReadyState() != webrtc.DataChannelStateOpen {
			allOpen = false
			break
		}
	}
	b.mu.Unlock()
	if allOpen {
		c.reportConnected()
	}
}

// onChannelMessage decodes one wire unit and emits the completed payload.
func (c *connection) onChannelMessage(kind ChannelKind, msg webrtc.DataChannelMessage) {
	b := c.host.bridge
	b.mu.Lock()
	if c.closed {
		b.mu.Unlock()
		return
	}
	decoder := c.decoders[kind]
	ch := c.channels[kind]
	if decoder == nil || ch == nil {
		b.mu.Unlock()
		return
	}
	var data any
	if msg.IsString {
		data = string(msg.Data)
	} else {
		data = msg.Data
	}
	payload, err := decoder.Push(data)
	if err != nil {
		b.mu.Unlock()
		b.emit(Event{
			Type:     EventError,
			PeerID:   c.peerID,
			Code:     "protocol_error",
			Message:  err.Error(),
			Terminal: true,
		})
		c.host.bridge.closeConnection(c.host, c, true)
		return
	}
	if payload == nil {
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	b.emit(Event{Type: EventData, PeerID: c.peerID, Channel: kind, Data: payload})
}

// onChannelError reports a data-channel failure without tearing the peer
// down (the channel close that follows does that).
func (c *connection) onChannelError(kind ChannelKind, err error) {
	b := c.host.bridge
	b.mu.Lock()
	closed := c.closed
	b.mu.Unlock()
	if closed {
		return
	}
	b.emit(Event{
		Type:    EventError,
		PeerID:  c.peerID,
		Code:    "data_channel_error",
		Message: fmt.Sprintf("The %s channel failed: %v", kind, err),
	})
}

// onChannelClose drops the whole peer when any channel closes (renderer
// parity: the desktop channel included).
func (c *connection) onChannelClose(kind ChannelKind) {
	b := c.host.bridge
	b.mu.Lock()
	if c.closed {
		b.mu.Unlock()
		return
	}
	// Only act when the closing channel is still the live one for its kind.
	if c.channels[kind] == nil {
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	c.host.bridge.closeConnection(c.host, c, true)
}

// onConnectionStateChange mirrors the Bun peer state machine: connected
// reports (and clears a lost path), failed reports the path lost, closed
// tears the peer down.
func (c *connection) onConnectionStateChange(state webrtc.PeerConnectionState) {
	b := c.host.bridge
	b.mu.Lock()
	if c.closed {
		b.mu.Unlock()
		return
	}
	var emit *Event
	switch state {
	case webrtc.PeerConnectionStateConnected:
		restored := c.pathLost
		c.pathLost = false
		b.mu.Unlock()
		c.reportConnected()
		if restored {
			emit = &Event{Type: EventPathRestored, PeerID: c.peerID}
		}
	case webrtc.PeerConnectionStateFailed:
		if c.connected && !c.pathLost {
			c.pathLost = true
			emit = &Event{Type: EventPathLost, PeerID: c.peerID}
		}
		b.mu.Unlock()
	case webrtc.PeerConnectionStateClosed:
		b.mu.Unlock()
		c.host.bridge.closeConnection(c.host, c, true)
		return
	default:
		b.mu.Unlock()
		return
	}
	if emit != nil {
		b.emit(*emit)
	}
}

// reportConnected emits "connected" once, when both SDP fingerprints are
// known. It is idempotent and safe to call from any callback.
func (c *connection) reportConnected() {
	b := c.host.bridge
	b.mu.Lock()
	if c.connected || c.closed || c.pc == nil {
		b.mu.Unlock()
		return
	}
	local := ""
	if desc := c.pc.LocalDescription(); desc != nil {
		local, _ = sdpFingerprint(desc.SDP)
	}
	remote := ""
	if desc := c.pc.RemoteDescription(); desc != nil {
		remote, _ = sdpFingerprint(desc.SDP)
	}
	if local == "" || remote == "" {
		b.mu.Unlock()
		return
	}
	c.connected = true
	b.mu.Unlock()
	b.emit(Event{
		Type:   EventConnected,
		PeerID: c.peerID,
		Binding: &Binding{
			LocalFingerprint:  local,
			RemoteFingerprint: remote,
		},
	})
}

var fingerprintRe = regexp.MustCompile(`(?im)^a=fingerprint:sha-256\s+([^\s]+)`)

// sdpFingerprint extracts the SHA-256 DTLS fingerprint from an SDP,
// upper-cased like the Bun helper.
func sdpFingerprint(sdp string) (string, bool) {
	m := fingerprintRe.FindStringSubmatch(sdp)
	if m == nil {
		return "", false
	}
	return strings.ToUpper(strings.TrimSpace(m[1])), true
}

// flushRemoteCandidates adds the candidates that arrived before the remote
// description was set. Late or duplicate candidates fail in pion and are
// ignored, matching the Bun behaviour.
func (c *connection) flushRemoteCandidates() {
	b := c.host.bridge
	b.mu.Lock()
	pending := c.pendingRemote
	c.pendingRemote = nil
	pc := c.pc
	closed := c.closed
	b.mu.Unlock()
	if closed || pc == nil {
		return
	}
	for _, candidate := range pending {
		_ = pc.AddICECandidate(candidate)
	}
}

// flushLocalCandidates sends the local candidates held until the answer
// went out, in order.
func (c *connection) flushLocalCandidates() {
	b := c.host.bridge
	b.mu.Lock()
	pending := c.pendingLocal
	c.pendingLocal = nil
	b.mu.Unlock()
	for _, candidate := range pending {
		c.host.sendSignal(iceCandidateMessage(c.connectionID, candidate.candidate, candidate.sdpMid, candidate.sdpMLineIndex))
	}
}

// maxFrameBytes returns the negotiated frame ceiling for this connection:
// the remote peer's advertised a=max-message-size, then the local one,
// then the 64 KiB fallback.
func (c *connection) maxFrameBytes() int {
	var remote, local string
	if c.pc != nil {
		if desc := c.pc.RemoteDescription(); desc != nil {
			remote = desc.SDP
		}
		if desc := c.pc.LocalDescription(); desc != nil {
			local = desc.SDP
		}
	}
	return NegotiatedMaximumFrameBytes(remote, local)
}

// send frames data on one channel, waiting for the channel to drain below
// 1 MiB before each frame and failing after 60 s without draining.
func (c *connection) send(kind ChannelKind, data any) error {
	b := c.host.bridge
	b.mu.Lock()
	if c.closed {
		b.mu.Unlock()
		return errors.New("webrtc: connection is closed")
	}
	channel := c.channels[kind]
	if channel == nil || c.pc == nil {
		b.mu.Unlock()
		return errors.New("webrtc: channel is not open")
	}
	if channel.ReadyState() != webrtc.DataChannelStateOpen {
		b.mu.Unlock()
		return errors.New("webrtc: channel is not open")
	}
	maxFrame := c.maxFrameBytes()
	b.mu.Unlock()

	frames, err := EncodePayload(data, maxFrame)
	if err != nil {
		return err
	}
	for _, frame := range frames {
		if err := c.waitForDrain(channel); err != nil {
			return err
		}
		if frame.IsText {
			if err := channel.SendText(frame.Text); err != nil {
				return fmt.Errorf("webrtc: send text: %w", err)
			}
		} else {
			if err := channel.Send(frame.Binary); err != nil {
				return fmt.Errorf("webrtc: send binary: %w", err)
			}
		}
	}
	return nil
}

// waitForDrain polls the channel's buffered amount until it drops to the
// 1 MiB threshold, the channel closes, or 60 s pass.
func (c *connection) waitForDrain(channel *webrtc.DataChannel) error {
	deadline := time.Now().Add(sendDrainTimeout)
	for {
		if channel.ReadyState() != webrtc.DataChannelStateOpen {
			return errors.New("webrtc: channel closed while waiting for it to drain")
		}
		if channel.BufferedAmount() <= sendDrainThreshold {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("webrtc: channel did not drain within 60 s")
		}
		time.Sleep(sendDrainPoll)
	}
}

// applyICEConfiguration applies the host's current ICE servers to this
// peer (TURN renewal) and flushes queued remote candidates.
func (c *connection) applyICEConfiguration() error {
	b := c.host.bridge
	b.mu.Lock()
	pc := c.pc
	closed := c.closed
	config := c.host.iceConfiguration()
	b.mu.Unlock()
	if closed || pc == nil {
		return nil
	}
	if err := pc.SetConfiguration(config); err != nil {
		return err
	}
	c.flushRemoteCandidates()
	return nil
}
