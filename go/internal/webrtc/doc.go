// Package webrtc is the Go half of the OpenBot team WebRTC bridge.
//
// The phone is always the offerer. This package owns the host side directly
// with pion: it answers offers, binds the four data channels (rpc, events,
// files, desktop), decodes the v2 framing and emits events the future Team
// API dispatcher consumes. It mirrors the Bun headless bridge
// (packages/server-headless/src/headless-webrtc-bridge.ts in the fork, pin
// e65d5921e7), including the P0/P1 behaviours proven there: backpressure
// with drain, resumed re-key by sessionId, serialized Signal handling that
// fails only the peer, hello with goAway, reconnect backoff with jitter,
// permission_denied as non-terminal, TURN renewal, the ready deadline, the
// turn-refresh cycle, client re-confirmation (ghost drop) and the half-open
// drop on moveSignal.
//
// The bridge is host-only: it never offers, never touches the Electron
// browser channel (refused), and never deploys anything. Wiring into the
// daemon/dispatcher happens at merge time, not in this package.
package webrtc

import "time"

// Signal protocol constants (packages/contracts/src/signal-protocol/messages.ts).
const (
	// SignalProtocolVersion is the only Signal version the bridge speaks.
	SignalProtocolVersion = 1
	// SignalMessageBytesLimit is the protocol cap on one Signal message.
	SignalMessageBytesLimit = 64 * 1024
	// SignalTurnCredentialTTLSeconds is the TURN credential lifetime; the
	// refresh interval is 75% of it (45 minutes).
	SignalTurnCredentialTTLSeconds = 60 * 60
	// TurnRefreshInterval is how often the host sends turn-refresh and
	// re-arms the ready deadline for fresh ICE servers.
	TurnRefreshInterval = 45 * time.Minute
	// SignalClientReconnectGrace is the grace the server gives a client to
	// re-announce after a reconnect.
	SignalClientReconnectGrace = 10 * time.Minute
	// ClientReconfirmInterval is the online-time budget a session has to be
	// re-announced after a hello before the host drops it as a ghost
	// (reconnect grace plus one minute, renderer parity).
	ClientReconfirmInterval = SignalClientReconnectGrace + time.Minute
	// SignalNoReadyCloseCode is the code emitted when no ready arrives
	// before the deadline.
	SignalNoReadyCloseCode = "no-ready"
	// SignalHomeWatchCapability is the capability that marks a host-waiting
	// home as watched.
	SignalHomeWatchCapability = "home-watch"
)

// Signal timing constants (headless-webrtc-bridge.ts).
const (
	// SignalReconnectMin/Max bound the exponential reconnect backoff.
	SignalReconnectMin = time.Second
	SignalReconnectMax = 30 * time.Second
	// SignalHandlerTimeout bounds one Signal message handler.
	SignalHandlerTimeout = 30 * time.Second
	// SignalRateLimitHold is the hold after a rate_limited error or a
	// 1008 close.
	SignalRateLimitHold = 60 * time.Second
	// SignalHoldSpread is the extra jitter on a rate-limit hold.
	SignalHoldSpread = 5 * time.Second
	// SignalReadyDeadline is how long the host waits for ready after hello.
	SignalReadyDeadline = 30 * time.Second
	// SignalMoveTimeout bounds a moveSignal waiting for the next ready.
	SignalMoveTimeout = 30 * time.Second
)

// TerminalSignalCodes are the Signal error codes that kill the whole host
// (P0.6: permission_denied is NOT terminal; host_busy is).
var TerminalSignalCodes = map[string]bool{
	"session_revoked":         true,
	"authentication_required": true,
	"host_busy":               true,
}

// TerminalCloseCodes are the websocket close codes that kill the host.
var TerminalCloseCodes = map[int]bool{4000: true}

// SignalErrorCodes is the protocol's error code set (for reference).
var SignalErrorCodes = []string{
	"authentication_required",
	"invalid_message",
	"host_unavailable",
	"host_busy",
	"permission_denied",
	"rate_limited",
	"session_revoked",
	"protocol_error",
}

// ChannelKind is one of the four data channels the bridge binds.
type ChannelKind string

const (
	// ChannelRPC carries Team API RPC frames.
	ChannelRPC ChannelKind = "rpc"
	// ChannelEvents carries Team API event frames.
	ChannelEvents ChannelKind = "events"
	// ChannelFiles carries file transfer frames.
	ChannelFiles ChannelKind = "files"
	// ChannelDesktop carries the remote-desktop signal frames.
	ChannelDesktop ChannelKind = "desktop"
)

// ChannelKinds is the full channel set, in bind order.
var ChannelKinds = []ChannelKind{ChannelRPC, ChannelEvents, ChannelFiles, ChannelDesktop}

// channelLabels maps a channel kind to its data-channel label on the wire.
var channelLabels = map[ChannelKind]string{
	ChannelRPC:     "openbot-team-v2-rpc",
	ChannelEvents:  "openbot-team-v2-events",
	ChannelFiles:   "openbot-team-v2-files",
	ChannelDesktop: "openbot.remote-desktop.signal.v1",
}

// browserEgressChannelLabel is refused: the headless host has no browser.
const browserEgressChannelLabel = "openbot.browser-egress.v1"

// channelKindForLabel maps a wire label back to a kind.
func channelKindForLabel(label string) (ChannelKind, bool) {
	for kind, want := range channelLabels {
		if label == want {
			return kind, true
		}
	}
	return "", false
}

// IceServer is one TURN/STUN server from a Signal ready message.
type IceServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// IncomingConnection is the peer the server announced via peer-ready.
type IncomingConnection struct {
	HostID           string `json:"hostId"`
	ConnectionID     string `json:"connectionId"`
	SessionID        string `json:"sessionId"`
	UserID           string `json:"userId"`
	MembershipID     string `json:"membershipId"`
	Role             string `json:"role"`
	SessionExpiresAt int64  `json:"sessionExpiresAt"`
}

// Binding is the DTLS fingerprint pair reported on connected.
type Binding struct {
	LocalFingerprint  string `json:"localFingerprint"`
	RemoteFingerprint string `json:"remoteFingerprint"`
}
