// Chat-history ACP session port (lane chat_wire): a real
// PromptsExtSessionPort over live ACP clients, for the
// chat-history-v1 ContextOps seam (conv_ext.go) and the
// context-compact-v1 / context-reset-v1 routes behind it.
//
// What exists today, audited at this lane's pin:
//
//   - acp.Client (internal/acp/client.go) owns one opencode process:
//     SessionReady() reports a live session and ResetSession()
//     (line 750) drops it so the next prompt starts a fresh context
//     — the app's "new chat". There is no ACP compaction method:
//     opencode compaction in the Bun host is the "handoff" mode
//     (retire the provider session, start a fresh one on the
//     long-lived client; context-compaction.ts #rotate), which is
//     exactly ResetSession + lazy EnsureSession on next prompt.
//   - But no live per-(agent, thread) client is reachable today:
//     the turn driver creates one client per turn and shuts it down
//     when the turn ends (turns.go runTurn defer), and the daemon's
//     shared d.acp client only serves session-settings snapshots —
//     it never runs turns (daemon.go:214-224, 559-566). A port wired
//     over d.acp would reset the wrong session, and a port over the
//     per-turn clients would find nothing outside an active turn.
//
// So this file ships the port — small, real, and tested over fake
// clients — behind an explicit lookup seam, plus the activation
// condition that keeps it honest:
//
//	ACTIVATION: wire ChatWireContextOps only together with a live
//	per-(agent, thread) client registry (the turns lane keeping ACP
//	clients alive per thread instead of shutting them down per
//	turn, with the lookup returning the thread's client). Until
//	then the lookup cannot return a live client in production and
//	the daemon must NOT pass this port to WithConvExt /
//	WithChatHistoryCapabilities: a non-nil port makes the adapters
//	announce chat-history-v1 / context-compact-v1 /
//	context-reset-v1, which would be false while every compact
//	answers the unavailable refusal. With a real registry the same
//	one-line wiring is true: compact retires the thread's provider
//	session (handoff), clear drops it, and an absent session keeps
//	the Bun answers (compact 409 unavailable, clear no-op success).
package teamapi

import (
	"context"
)

// ChatWireACPClient is the narrow live-client surface the port
// needs. *acp.Client satisfies it exactly (SessionReady,
// ResetSession); the interface is declared here, at the consumer,
// so teamapi does not import the acp package.
type ChatWireACPClient interface {
	SessionReady() bool
	ResetSession()
}

// ChatWireSessionLookup resolves the live ACP client owning one
// (agent, thread) provider session. ok=false (or a nil client) means
// no live client owns that thread right now. Implementations must
// return an untyped nil client on a miss.
type ChatWireSessionLookup func(agentID, threadID string) (client ChatWireACPClient, ok bool)

// ChatWireACPSessionPort implements PromptsExtSessionPort over a
// ChatWireSessionLookup. The zero value is not usable; build it
// with NewChatWireACPSessionPort.
type ChatWireACPSessionPort struct {
	Lookup ChatWireSessionLookup
}

// Compile-time seam check: the port must satisfy prompts_ext's seam.
var _ PromptsExtSessionPort = (*ChatWireACPSessionPort)(nil)

// NewChatWireACPSessionPort builds the port over lookup, or returns
// nil when lookup is nil (no producer: compact/reset stay unwired
// and unannounced).
func NewChatWireACPSessionPort(lookup ChatWireSessionLookup) *ChatWireACPSessionPort {
	if lookup == nil {
		return nil
	}
	return &ChatWireACPSessionPort{Lookup: lookup}
}

// liveClient resolves one thread's client through the lookup,
// treating a nil lookup or a nil client as no live client.
func (p *ChatWireACPSessionPort) liveClient(agentID, threadID string) ChatWireACPClient {
	if p == nil || p.Lookup == nil {
		return nil
	}
	client, ok := p.Lookup(agentID, threadID)
	if !ok || client == nil {
		return nil
	}
	return client
}

// CompactSession implements PromptsExtSessionPort: the Bun handoff
// for opencode (retire the provider session; the next prompt starts
// a fresh provider thread). No live session answers
// ErrPromptsExtSessionUnavailable, which the adapter maps to the
// Bun compactContextUnavailable 409.
func (p *ChatWireACPSessionPort) CompactSession(ctx context.Context, agentID, threadID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	client := p.liveClient(agentID, threadID)
	if client == nil || !client.SessionReady() {
		return ErrPromptsExtSessionUnavailable
	}
	client.ResetSession()
	return nil
}

// ResetSession implements PromptsExtSessionPort: drop the thread's
// provider session so the next prompt starts a fresh context. An
// absent session is already clear (Bun endThreadContext no-op), so
// it answers nil.
func (p *ChatWireACPSessionPort) ResetSession(ctx context.Context, agentID, threadID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	client := p.liveClient(agentID, threadID)
	if client == nil {
		return nil
	}
	client.ResetSession()
	return nil
}

// ChatWireContextOps adapts a session lookup to the
// ConvExtContextOps seam (NewPromptsExtContextOps over the port
// above). Returns nil for a nil lookup — checked here, before the
// port is built, because NewChatWireACPSessionPort(nil) is a typed
// nil that a bare NewPromptsExtContextOps(port) call would wrap
// into a ready-looking adapter (the typed-nil trap chat_history's
// gate exists to catch). Always build the ops through this helper,
// never through NewPromptsExtContextOps(NewChatWireACPSessionPort(…))
// with a possibly-nil lookup. See the file header for the
// activation condition: pass the result into WithConvExt /
// WithChatHistoryCapabilities ONLY once lookup resolves live
// per-(agent, thread) clients.
func ChatWireContextOps(lookup ChatWireSessionLookup) *PromptsExtContextOps {
	if lookup == nil {
		return nil
	}
	return NewPromptsExtContextOps(NewChatWireACPSessionPort(lookup))
}
