package teamapi

import (
	"context"
	"encoding/json"
	"errors"
)

// UI-block facet announcement + respond-bridge responder info
// (lane uiblock_bridge, closing C1/C6b of docs/lanes/
// uiblock_transport.md).
//
// Announcement discipline stays where the mcp lane put it: the
// five facet capabilities (ui-block-vault-v1, ui-block-health-v1,
// ui-block-location-v1, ui-block-auto-answer-v1,
// ui-block-preview-edit-v1) flip only through
// mcp.WithUiBlockCapabilities, which announces a group solely
// when its transport hold is live and its answer consumer is
// attached. This file gives *Router the one-method seam that
// gate calls (mcp.UiBlockCapabilityAnnouncer) plus the
// responder-info derivation the respond route needs. Nothing
// here announces by itself: a daemon that never calls the gate
// (or calls it with no consumer wired) keeps the facets dark,
// exactly as ui-blocks-v1's header demands.
//
// The facets own no HTTP routes (inventory §ui-blocks: "no own
// HTTP routes"); their manifest refs ride on the agent-tasks
// read route, the same refs WithUiBlocksExt already ensured.
// Announcing therefore only flips Announced on defs whose read
// handler already exists — Router.Validate/Capabilities keep
// the served-or-hidden rule.

// uiBlockBridgeFacetCapabilities is the allowlist
// AnnounceUiBlockCapabilities accepts. Anything else is ignored
// (the mcp gate only ever passes these five names; a stray name
// must never flip an unrelated capability).
var uiBlockBridgeFacetCapabilities = map[string]bool{
	UiBlockVaultCapability:       true,
	UiBlockHealthCapability:      true,
	UiBlockLocationCapability:    true,
	UiBlockAutoAnswerCapability:  true,
	UiBlockPreviewEditCapability: true,
}

// AnnounceUiBlockCapabilities implements
// mcp.UiBlockCapabilityAnnouncer: it ensures manifest entries
// for the named ui-block facets (refs on the agent-tasks read
// route, idempotent with WithUiBlocksExt's entries) and marks
// them announced. Unknown names are dropped. Safe on a nil
// Router. The caller (the daemon, through
// mcp.WithUiBlockCapabilities) owns the honesty gate — transport
// live plus consumer attached — this method only records the
// decision.
func (r *Router) AnnounceUiBlockCapabilities(names []string) {
	if r == nil || len(names) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	refs := []RouteRef{{Method: "POST", Path: AgentTasksReadRoute}}
	for _, name := range names {
		if !uiBlockBridgeFacetCapabilities[name] {
			continue
		}
		r.ensureCapabilityDefLocked(name, refs)
		r.setAnnouncedLocked(name)
	}
}

// UiBlockBridgeResponderInfo is who is answering a ui-block
// card, in the shape both turns consumers take (A:
// UiBlockAResponderInfo{Privileged, Automatic, HasInfo}; B:
// UiBlockBAnswerRequest{PeerID, PeerName, Privileged}). It is
// defined here, in teamapi, because the respond route (which
// derives it) cannot import turns (turns imports teamapi) —
// turns consumes it structurally through
// Driver.RespondUiBlockBridgePromptWithInfo.
//
// HasInfo distinguishes "derived from an authenticated peer"
// (the route: always true, even for the local socket) from the
// legacy RespondToPrompt seam, which carries no responder at
// all (HasInfo false). The consumers read that distinction:
// A treats missing info as a local privileged responder (the
// pre-existing lane behavior), B fails closed (unprivileged).
type UiBlockBridgeResponderInfo struct {
	PeerID     string
	PeerName   string
	Privileged bool
	HasInfo    bool
}

// UiBlockBridgeResponderForRequest derives the responder info
// for one dispatched request, mirroring the Bun route
// (src/main/team-api/route-agents.ts respond.prompt):
// privileged = member.role !== "member", sender stamped from
// the member. The Go PeerContext carries the same facts:
// Role "owner"/"admin" are privileged, "member" is not, and
// "" (the local socket, which never fills a peer) is the local
// operator — privileged, matching both the Bun local member
// and consumer A's legacy reading. PeerID prefers the member
// id, then the request member stamp, then the session id;
// PeerName stays empty (PeerContext carries no display name —
// the B consumer stamps the id alone, honestly).
func UiBlockBridgeResponderForRequest(req Request) UiBlockBridgeResponderInfo {
	peerID := req.Peer.MemberID
	if peerID == "" {
		peerID = req.Member
	}
	if peerID == "" {
		peerID = req.Peer.SessionID
	}
	return UiBlockBridgeResponderInfo{
		PeerID:     peerID,
		Privileged: req.Peer.Role != "member",
		HasInfo:    true,
	}
}

// UiBlockPromptBridge is the optional respond seam the pending
// prompts route asserts on its source (the PendingInputSource
// today exposes only RespondToPrompt(id, answers), which cannot
// carry responder info — the structural blocker C6b). A source
// implementing it (the turns Driver, via
// RespondUiBlockBridgePromptWithInfo) resolves ui-block cards
// through consumers A/B with the derived responder; handled
// false means no ui-block consumer owns the id and the ACP hold
// path runs. The coordinator asserts this interface in
// pending_inputs.go; until then the route keeps today's
// behavior byte for byte.
type UiBlockPromptBridge interface {
	RespondUiBlockBridgePromptWithInfo(ctx context.Context, id json.RawMessage, answers map[string][]string, info UiBlockBridgeResponderInfo) (bool, error)
}

// UiBlockBridgeErrorStatus extracts the HTTP status a
// ui-block bridge error carries (turns.UiBlockBridgeError —
// the consumers' 409/400/403 mapping), or 0 when err carries
// none. It exists so the respond route can honor the mapping
// without importing turns. The coordinator's respondPrompt
// line becomes: try the bridge, map UiBlockBridgeErrorStatus,
// fall back to today's ErrUnknownHeld handling.
func UiBlockBridgeErrorStatus(err error) int {
	if err == nil {
		return 0
	}
	var carrier interface{ HTTPStatus() int }
	if errors.As(err, &carrier) {
		return carrier.HTTPStatus()
	}
	return 0
}
