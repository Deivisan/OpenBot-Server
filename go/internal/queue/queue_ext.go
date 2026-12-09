package queue

import (
	"context"
)

// Queue-hold sign-in state + the ext snapshot projection
// (queue-hold-v1, queue-hold-sign-in-v1; fork pin 5221b9a222).
//
// Bun producer semantics (backend/agent-service.ts:1577-1580, 7379-7412):
// the snapshot hold is the FIRST non-null of
//
//	channel queueHold (oneTurnAtATime tasks)
//	#providerRestartHold — #providers.isReplacingCli(provider) ||
//	                       drain.awaitsEndpointReload(agentId) ||
//	                       #stoppedTurnBlocks(agentId)
//	#signInHold — drain.ownChatHold(agentId) === "sign-in"
//
// and MailboxSync.withHold (backend/agent/mailbox-sync.ts:247-251) only
// attaches a hold when some delivery of the snapshot is `queued`.
//
// This host has no provider CLI replacement lifecycle and no sign-in
// drain (single opencode provider, one fresh ACP client per turn), so
// no production code calls SetRestart/SetSignInHold yet — the setters
// below are the producer API the lifecycle lane calls, exactly like
// SetRestart was before them. The peer gate that keeps a hold from
// leaving the host without the claimed capabilities lives in
// teamapi/queue_hold.go (WithQueueHoldGate et al.).
//
// Storage stays the existing single holds map (runtime.go): a stored
// provider-restart hold wins over a sign-in hold (Bun precedence), so
// SetSignInHold is a no-op while a restart hold is stored, and
// SetRestart (unchanged) overwrites a sign-in hold. ClearSignInHold
// only removes a sign-in hold; ClearHold removes whatever is stored.

// Hold reasons stored on the runtime (queue-hold-v1.ts).
const (
	HoldProviderRestart = "provider-restart"
	HoldSignIn          = "sign-in"
)

// SetSignInHold records a sign-in hold for the agent (the provider
// needs the user to sign in before the line can drain). A stored
// provider-restart hold wins (Bun precedence in agent-service.ts:
// providerRestartHold is consulted before signInHold), so this is a
// no-op then. Pair with ClearSignInHold when sign-in completes.
func (rt *Runtime) SetSignInHold(agentID, provider string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if current, ok := rt.holds[agentID]; ok {
		if reason, _ := current["reason"].(string); reason == HoldProviderRestart {
			return
		}
	}
	rt.holds[agentID] = map[string]any{"reason": HoldSignIn, "provider": provider}
}

// ClearSignInHold drops the agent's hold only when it is a sign-in
// hold; a provider-restart hold (or no hold) is left untouched.
func (rt *Runtime) ClearSignInHold(agentID string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if current, ok := rt.holds[agentID]; ok {
		if reason, _ := current["reason"].(string); reason == HoldSignIn {
			delete(rt.holds, agentID)
		}
	}
}

// SnapshotWithExtHold returns the snapshot with the agent's stored
// hold applied under BOTH known reasons, gated on a queued delivery
// (backend/agent/mailbox-sync.ts withHold: no queued delivery, no
// hold). Unlike SnapshotWithHold — whose applyHoldLocked hardcodes
// signIn=false, so a stored sign-in hold never projects there — this
// projection accepts sign-in. It exists for surfaces built in this
// lane (the GET /v1/agents/{id}/queue route); the coordinator flips
// applyHoldLocked's signIn argument (runtime.go) to give the edit
// answers and queue-changed events the same projection.
func (rt *Runtime) SnapshotWithExtHold(ctx context.Context, agentID string) Snapshot {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	q := rt.hydrateLocked(ctx, agentID)
	snap := snapshotValue(agentID, q.entries)
	source, ok := rt.holds[agentID]
	if !ok {
		return snap
	}
	queued := false
	for _, entry := range q.entries {
		if entry.Status == StatusQueued {
			queued = true
			break
		}
	}
	if !queued {
		return snap
	}
	if projected, ok := projectHold(source, false, true); ok {
		snap.Hold = projected
	}
	return snap
}
