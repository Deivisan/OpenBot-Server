package teamapi

import (
	"context"
	"encoding/json"
)

// Queue hold (queue-hold-v1.ts: capabilities queue-hold-v1 and
// queue-hold-sign-in-v1). The module owns NO HTTP routes: it is a
// capability-gated side projection of the queue snapshot. When the
// host must restart a provider CLI (or wait for a provider sign-in),
// the snapshot of the affected agent carries
//   hold: {reason: "provider-restart" | "sign-in", provider: <ref>}
// so the app can show "waiting for the provider to come back" instead
// of a queue that looks stuck. The Bun host projects it onto three
// surfaces (v8-adapter.ts encode path, withQueueHold in sending mode):
//
//   - GET /v1/agents/{id}/queue (the baseline snapshot route) and
//     POST /v1/agents/{id}/queue/edit responses;
//   - queue-changed events (withQueueEventHold over the snapshot);
//   - agent tasks: a task whose hold is "sign-in" is demoted to
//     "agent-busy" for a peer without queue-hold-sign-in-v1
//     (agentTaskWire in route-agent-tasks.ts).
//
// Gate semantics (Bun, sending mode): the hold leaves the host only
// when the peer claimed queue-hold-v1; a sign-in hold additionally
// needs queue-hold-sign-in-v1. A peer without them reads the same
// snapshot without the hold key, exactly as before the capability
// existed (protocol 9 peers never claim either V10 capability).
// Unknown reasons (the internal channel-task hold, or a reason from
// a newer host) and malformed holds never leave the host either.
//
// Producer state on this host: queue.Runtime already stores a
// provider-restart hold (SetRestart/ClearHold) and SnapshotWithHold
// projects it onto queue/edit answers and queue-changed events —
// but NO production caller ever sets one (only queue_test.go). There
// is no provider CLI replacement lifecycle here (single opencode
// provider, no isReplacingCli / awaitsEndpointReload /
// stoppedTurnBlocks equivalents of Bun #providerRestartHold) and no
// sign-in drain hold at all (the holds map only ever carries
// provider-restart; applyHoldLocked always projects with
// signIn=false). The thread-queue and active-queues lists never
// carry a hold (snapshotValue). So there is no producer: the
// capabilities stay UNANNOUNCED (manifest entries with no routes,
// like skill-problems-v1) until a producer lands — announcing them
// now would advertise a hold that can never appear. This file ships
// the peer gate the producer's surfaces must pass through:
//
//   - WithQueueHoldGate wraps the queue/edit handler so a future
//     hold can never leak to a peer that did not claim it (today
//     SnapshotWithHold would emit it ungated). Call it once at
//     startup AFTER WithTurnDriver (it wraps the handler that
//     attach installs; before that the route is nil and there is
//     nothing to wrap).
//   - ApplyQueueHoldForPeer / WireQueueChangedForPeer are the same
//     gate for the two surfaces this router does not own: the GET
//     /v1/agents/{id}/queue baseline route (not served by this host
//     yet; when it lands it must pass its snapshot through
//     ApplyQueueHoldForPeer) and the queue-changed broadcast in
//     daemon/events.go (events go to every peer through one EmitMap
//     call, so the per-peer transform belongs where the remote glue
//     fans out — WireQueueChangedForPeer is that transform).
//   - WireTaskHoldForPeer is the agentTaskWire demotion for the day
//     a task producer sets a "sign-in" hold (Task.Hold is null until
//     then).
//
// When the producer lands (a lifecycle that calls
// queue.Runtime.SetRestart/ClearHold — and a sign-in hold setter —
// at the provider boundary), the coordinator flips the two manifest
// entries to announced and applies the two helpers above; the gate
// itself needs no change. A nil peer capability list (local socket,
// tests) passes the gate, the pending-inputs precedent: there is no
// remote peer to protect a decoder mismatch from.

// Capability names (queue-hold-v1.ts) and the queue/edit route
// pattern whose snapshot answers carry the hold.
const (
	QueueHoldCapability       = "queue-hold-v1"
	QueueHoldSignInCapability = "queue-hold-sign-in-v1"

	queueHoldEditPattern = "/v1/agents/{id}/queue/edit"
)

// queueHoldPeerHas reports whether the peer claimed capability (a nil
// list — local socket, tests — passes, the pendingPeerGate rule).
func queueHoldPeerHas(peer PeerContext, capability string) bool {
	if peer.Capabilities == nil {
		return true
	}
	for _, claimed := range peer.Capabilities {
		if claimed == capability {
			return true
		}
	}
	return false
}

// validQueueHoldProviderRef mirrors PROVIDER_ID_PATTERN
// (/^[a-z][a-z0-9-]{0,63}$/, agent-providers.ts) — the same bound
// queue.IsProviderID enforces for stored holds.
func validQueueHoldProviderRef(provider string) bool {
	if len(provider) == 0 || len(provider) > 64 {
		return false
	}
	for i := 0; i < len(provider); i++ {
		c := provider[i]
		if i == 0 {
			if c < 'a' || c > 'z' {
				return false
			}
		} else if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// QueueHoldForPeer projects one stored hold value for one peer: the
// Bun v1Hold in sending mode. It returns the wire hold
// ({reason, provider}) when the peer may see it, and false when the
// hold must be dropped — unknown reason (channel-task never leaves
// the host), invalid provider ref, or a capability the peer did not
// claim (provider-restart needs queue-hold-v1, sign-in needs both
// capabilities). Dropping never fails the read: a stale or malformed
// stored hold reads as no hold (the queue.projectHold precedent).
func QueueHoldForPeer(hold any, peer PeerContext) (map[string]any, bool) {
	record, ok := hold.(map[string]any)
	if !ok {
		return nil, false
	}
	reason, _ := record["reason"].(string)
	provider, _ := record["provider"].(string)
	if !validQueueHoldProviderRef(provider) {
		return nil, false
	}
	switch reason {
	case "provider-restart":
		if !queueHoldPeerHas(peer, QueueHoldCapability) {
			return nil, false
		}
	case "sign-in":
		if !queueHoldPeerHas(peer, QueueHoldCapability) || !queueHoldPeerHas(peer, QueueHoldSignInCapability) {
			return nil, false
		}
	default:
		return nil, false
	}
	return map[string]any{"reason": reason, "provider": provider}, true
}

// gateHoldInSnapshot applies QueueHoldForPeer to the "hold" key of a
// decoded snapshot object in place: kept (projected) or deleted.
func gateHoldInSnapshot(snapshot map[string]any, peer PeerContext) {
	hold, present := snapshot["hold"]
	if !present {
		return
	}
	if projected, ok := QueueHoldForPeer(hold, peer); ok {
		snapshot["hold"] = projected
	} else {
		delete(snapshot, "hold")
	}
}

// ApplyQueueHoldForPeer gates the hold of one queue snapshot body
// (queue.Snapshot or any marshalable snapshot shape) for one peer,
// mirroring Bun withQueueHold over the encoded response. A body
// without a "hold" key is returned untouched (the typed value passes
// through, so existing shapes never change type); a body with one
// answers as a decoded JSON object with the hold kept (projected to
// {reason, provider}) or removed.
func ApplyQueueHoldForPeer(body any, peer PeerContext) any {
	if body == nil {
		return body
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return body
	}
	var snapshot map[string]any
	if err := json.Unmarshal(encoded, &snapshot); err != nil || snapshot == nil {
		return body
	}
	if _, present := snapshot["hold"]; !present {
		return body
	}
	gateHoldInSnapshot(snapshot, peer)
	return snapshot
}

// WireQueueChangedForPeer gates the snapshot of one queue-changed
// event ({type: "queue-changed", snapshot: {...}}) for one peer —
// Bun withQueueEventHold. Any other shape (another event type, no
// snapshot, no hold) passes through untouched.
func WireQueueChangedForPeer(event any, peer PeerContext) any {
	if event == nil {
		return event
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		return event
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil || decoded == nil {
		return event
	}
	if decoded["type"] != "queue-changed" {
		return event
	}
	snapshot, ok := decoded["snapshot"].(map[string]any)
	if !ok {
		return event
	}
	if _, present := snapshot["hold"]; !present {
		return event
	}
	gateHoldInSnapshot(snapshot, peer)
	return decoded
}

// WireTaskHoldForPeer demotes a task hold for one peer (Bun
// agentTaskWire): a "sign-in" hold reads as "agent-busy" when the
// peer did not claim queue-hold-sign-in-v1. Every other value
// (including nil, the state until a producer exists) passes through.
func WireTaskHoldForPeer(hold any, peer PeerContext) any {
	if reason, ok := hold.(string); ok && reason == "sign-in" && !queueHoldPeerHas(peer, QueueHoldSignInCapability) {
		return "agent-busy"
	}
	return hold
}

// WithQueueHoldGate wraps the queue/edit handler with the peer gate
// and ensures the two (unannounced, route-less) manifest entries. It
// announces NOTHING: there is no producer on this host (see the file
// header), so queue-hold-v1 and queue-hold-sign-in-v1 stay
// unannounced until a provider-restart/sign-in lifecycle sets holds
// and the coordinator flips them. Call it once at startup after
// WithTurnDriver; called before, the queue/edit handler is still nil
// and nothing wraps (the gate then applies only where the helpers
// above are called directly).
func (r *Router) WithQueueHoldGate() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.routes {
		if r.routes[i].Pattern != queueHoldEditPattern || r.routes[i].Handler == nil {
			continue
		}
		inner := r.routes[i].Handler
		r.routes[i].Handler = func(ctx context.Context, req Request) (Result, error) {
			res, err := inner(ctx, req)
			if err != nil || res.Status >= 400 {
				return res, err
			}
			res.Body = ApplyQueueHoldForPeer(res.Body, req.Peer)
			return res, nil
		}
	}
	for _, name := range []string{QueueHoldCapability, QueueHoldSignInCapability} {
		found := false
		for _, def := range r.defs {
			if def.Name == name {
				found = true
				break
			}
		}
		if !found {
			r.defs = append(r.defs, CapabilityDef{Name: name, Routes: []RouteRef{}, Announced: false})
		}
	}
}
