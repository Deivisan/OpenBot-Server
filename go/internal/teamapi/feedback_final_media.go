package teamapi

import (
	"context"
	"encoding/json"
	"sync"
)

// Real media-approval registry (media-approval-choice-v1): the
// pending-offer/hold producer behind RoutExtMediaApprovalSource
// that rout_ext.go's routes and webhooks_misc's muted preference
// have been waiting for. Bun's producer is the attention registry
// (attention-registry.ts): a credit-media tool call intercepted
// mid-turn mints a pending approval carrying a MediaApprovalOffer
// and/or a PendingCreditsHold; the app reads it (read route), picks
// a model/aspect/resolution (respond), or answers the credits hold
// (continue/enable/skip/mute); answering resolves the held tool
// call, which then proceeds with the choice.
//
// This host has no credit-media gateway intercepting tool calls, so
// no Go code mints offers today — and this registry fabricates none.
// What it is: the real registry the gateway will mint into, with
// the full route-facing lifecycle implemented and tested:
//
//   - RegisterMediaOffer mints (or refuses a duplicate live mint);
//     the future gateway calls it when it intercepts a media tool
//     call, exactly where Bun's awaitMediaApproval registers.
//   - PendingMediaApproval answers the minted offer/hold, or the
//     truthful absence (nil, nil) for an unknown/resolved request —
//     the Bun read of a missing pending ({media:null, hold:null}).
//     When a PendingInputSource is wired, liveness additionally
//     requires the matching live ACP hold (agent + request id): an
//     offer never outlives its hold and is never fabricated from a
//     generic approval hold.
//   - RespondToMediaApproval validates the choice model against the
//     offer's models (Bun: unknown model -> inactive), enforces the
//     owner-only mint flag (403), consumes the offer and records the
//     choice for TakeMediaApprovalChoice — the answer the future
//     gateway resumes its held tool call with. A second respond is
//     the inactive 409.
//   - RespondToCreditsHold mirrors Bun's answers over the single
//     minted hold: skip/mute resolve it, enable requires an
//     administering responder (403) and resolves it, continue
//     returns the still-standing hold (this host has no credits
//     wallet to re-check balance against — Bun re-summarizes and
//     stays pending in exactly that case).
//   - The muted pair delegates to the real credit-asks preference
//     store (WebhookMiscMediaMuted), never a local invention.
//
// Simplification vs Bun: one entry carries offer+hold together and
// holds resolve singly (Bun groups holds per agent/thread/turn).
// The group semantics belong to the wallet/gateway producer; the
// wire answers here stay truthful for the single-entry case.

// feedbackFinalMediaEntry is one minted pending media approval.
type feedbackFinalMediaEntry struct {
	offer     *RoutExtMediaOffer
	hold      *RoutExtCreditsHold
	ownerOnly bool
	choice    *RoutExtMediaChoice
	resolved  bool
	paidOwn   bool // resolved via the owner-pays ("own") answer
}

// FeedbackFinalMediaRegistry is the in-memory pending media-approval
// registry implementing RoutExtMediaApprovalSource. The zero value
// is usable (no pending source, no muted store); prefer
// NewFeedbackFinalMediaRegistry at wiring sites.
type FeedbackFinalMediaRegistry struct {
	// Pending, when present (non-typed-nil), gates liveness: a
	// minted offer is visible only while its ACP hold is live.
	Pending PendingInputSource
	// Muted is the credit-asks muted preference store the muted
	// pair delegates to. Nil makes the muted pair answer the
	// honest unsupported error, like ChannelTailPendingMediaApproval.
	Muted *WebhookMiscMediaMuted

	mu      sync.Mutex
	entries map[string]*feedbackFinalMediaEntry
}

// NewFeedbackFinalMediaRegistry builds an empty registry over the
// pending-inputs source and the muted preference store (either may
// be nil; see the field docs).
func NewFeedbackFinalMediaRegistry(pending PendingInputSource, muted *WebhookMiscMediaMuted) *FeedbackFinalMediaRegistry {
	return &FeedbackFinalMediaRegistry{Pending: pending, Muted: muted}
}

var _ RoutExtMediaApprovalSource = (*FeedbackFinalMediaRegistry)(nil)

func feedbackFinalMediaKey(agentID string, requestID json.RawMessage) string {
	return agentID + "\x00" + pendingInputKey(requestID)
}

func feedbackFinalCloneOffer(offer *RoutExtMediaOffer) *RoutExtMediaOffer {
	if offer == nil {
		return nil
	}
	out := *offer
	if offer.Models != nil {
		out.Models = make([]RoutExtMediaModel, len(offer.Models))
		copy(out.Models, offer.Models)
	}
	return &out
}

func feedbackFinalCloneHold(hold *RoutExtCreditsHold) *RoutExtCreditsHold {
	if hold == nil {
		return nil
	}
	out := *hold
	return &out
}

// RegisterMediaOffer mints one pending media approval for
// (agentID, requestID): at least one of offer/hold must be present.
// A duplicate live mint for the same agent+request is refused; a
// resolved entry may be replaced by a fresh mint. ownerOnly marks
// the Bun ownerOnly approval (only the owner may respond).
func (r *FeedbackFinalMediaRegistry) RegisterMediaOffer(agentID string, requestID json.RawMessage, offer *RoutExtMediaOffer, hold *RoutExtCreditsHold, ownerOnly bool) error {
	if r == nil {
		return errInvalid("media approval registry is unavailable")
	}
	if !validIdentifier(agentID) {
		return errInvalid("agent id is invalid")
	}
	if offer == nil && hold == nil {
		return errInvalid("media approval offer or hold is required")
	}
	canonical, err := decodePendingRequestID(requestID)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = make(map[string]*feedbackFinalMediaEntry)
	}
	key := feedbackFinalMediaKey(agentID, canonical)
	if existing, ok := r.entries[key]; ok && !existing.resolved {
		return errInvalid("media approval already pending")
	}
	r.entries[key] = &feedbackFinalMediaEntry{
		offer:     feedbackFinalCloneOffer(offer),
		hold:      feedbackFinalCloneHold(hold),
		ownerOnly: ownerOnly,
	}
	return nil
}

// pendingLiveLocked reports whether an entry may still be served:
// unresolved and, when a pending source is wired, backed by the
// matching live ACP hold. Caller holds r.mu.
func (r *FeedbackFinalMediaRegistry) pendingLiveLocked(agentID string, requestID json.RawMessage) bool {
	if !feedbackFinalPresent(r.Pending) {
		return true
	}
	key := pendingInputKey(requestID)
	for _, hold := range r.Pending.PendingRequests() {
		if hold == nil {
			continue
		}
		holdKey := hold.Key
		if holdKey == "" {
			holdKey = pendingInputKey(hold.ID)
		}
		if holdKey == key && hold.AgentID == agentID {
			return true
		}
	}
	return false
}

func (r *FeedbackFinalMediaRegistry) liveEntryLocked(agentID string, requestID json.RawMessage) (*feedbackFinalMediaEntry, bool) {
	if r == nil || len(r.entries) == 0 {
		return nil, false
	}
	entry, ok := r.entries[feedbackFinalMediaKey(agentID, requestID)]
	if !ok || entry.resolved {
		return nil, false
	}
	if !r.pendingLiveLocked(agentID, requestID) {
		return nil, false
	}
	return entry, true
}

// PendingMediaApproval answers the media read: the minted offer and
// credits hold, or (nil, nil) — the truthful absence Bun serves for
// an unknown, resolved, or hold-less request.
func (r *FeedbackFinalMediaRegistry) PendingMediaApproval(_ context.Context, agentID string, requestID json.RawMessage) (*RoutExtMediaOffer, *RoutExtCreditsHold, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, live := r.liveEntryLocked(agentID, requestID)
	if !live {
		return nil, nil, nil
	}
	return feedbackFinalCloneOffer(entry.offer), feedbackFinalCloneHold(entry.hold), nil
}

// RespondToMediaApproval consumes the minted offer with the chosen
// media settings and records the choice for the minting producer.
// Unknown/resolved requests and choices naming a model the offer
// does not carry answer ErrRoutExtMediaApprovalInactive (409);
// an owner-only offer answered by a non-owner answers
// ErrRoutExtMediaApprovalForbidden (403).
func (r *FeedbackFinalMediaRegistry) RespondToMediaApproval(_ context.Context, agentID string, requestID json.RawMessage, choice RoutExtMediaChoice, owner bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, live := r.liveEntryLocked(agentID, requestID)
	if !live || entry.offer == nil {
		return ErrRoutExtMediaApprovalInactive
	}
	if entry.ownerOnly && !owner {
		return ErrRoutExtMediaApprovalForbidden
	}
	modelOK := false
	for _, model := range entry.offer.Models {
		if model.ID == choice.Model {
			modelOK = true
			break
		}
	}
	if !modelOK {
		return ErrRoutExtMediaApprovalInactive
	}
	recorded := choice
	entry.choice = &recorded
	entry.resolved = true
	entry.offer = nil
	entry.hold = nil
	return nil
}

// TakeMediaApprovalChoice returns (once) the choice recorded for a
// responded mint — the answer the future credit-media gateway
// resumes its held tool call with. The entry is dropped on take.
func (r *FeedbackFinalMediaRegistry) TakeMediaApprovalChoice(agentID string, requestID json.RawMessage) (RoutExtMediaChoice, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := feedbackFinalMediaKey(agentID, requestID)
	entry, ok := r.entries[key]
	if !ok || entry.choice == nil {
		return RoutExtMediaChoice{}, false
	}
	choice := *entry.choice
	delete(r.entries, key)
	return choice, true
}

// RespondToCreditsHold answers the credits hold (see the file
// header for the per-action semantics). skip/mute/enable resolve
// the entry and return a nil hold; continue returns the
// still-standing hold. enable requires canAdminister.
func (r *FeedbackFinalMediaRegistry) RespondToCreditsHold(_ context.Context, agentID string, requestID json.RawMessage, action string, owner bool, canAdminister bool) (*RoutExtCreditsHold, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, live := r.liveEntryLocked(agentID, requestID)
	if !live || entry.hold == nil {
		return nil, ErrRoutExtMediaApprovalInactive
	}
	switch action {
	case "skip", "mute":
		// Mute resolves the hold here; the muted preference itself
		// is the caller's via the muted routes (Bun's creditAsks
		// control), never a side effect of the hold answer.
		entry.resolved = true
		entry.hold = nil
		entry.offer = nil
		return nil, nil
	case "enable":
		if !canAdminister {
			return nil, ErrRoutExtMediaApprovalForbidden
		}
		entry.resolved = true
		entry.hold = nil
		entry.offer = nil
		return nil, nil
	case "own":
		// credits-hold-own-v1 (v0.88): only the owner may pay
		// from their own credits. Bun re-summarizes instead of
		// resolving when the owner's own balance is
		// null/insufficient — this host has no wallet, so (like
		// enable) a permitted own answer resolves the hold.
		if !owner {
			return nil, ErrRoutExtMediaApprovalForbidden
		}
		entry.resolved = true
		entry.paidOwn = true
		entry.hold = nil
		entry.offer = nil
		return nil, nil
	case "continue":
		return feedbackFinalCloneHold(entry.hold), nil
	default:
		return nil, errInvalid("credits hold action is invalid")
	}
}

// MediaApprovalMuted delegates to the credit-asks preference store.
func (r *FeedbackFinalMediaRegistry) MediaApprovalMuted(ctx context.Context, memberID string, canAdminister bool) (bool, error) {
	if r == nil || r.Muted == nil {
		return false, errUnsupported("media approval muted preference is not served by this host")
	}
	return r.Muted.MediaApprovalMuted(ctx, memberID, canAdminister)
}

// SetMediaApprovalMuted delegates to the credit-asks preference store.
func (r *FeedbackFinalMediaRegistry) SetMediaApprovalMuted(ctx context.Context, memberID string, canAdminister bool, muted bool) error {
	if r == nil || r.Muted == nil {
		return errUnsupported("media approval muted preference is not served by this host")
	}
	return r.Muted.SetMediaApprovalMuted(ctx, memberID, canAdminister, muted)
}

// PendingCount reports the number of unresolved mints (diagnostics
// and the daemon startup log; liveness against a pending source is
// decided per answer, not counted here).
func (r *FeedbackFinalMediaRegistry) PendingCount() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, entry := range r.entries {
		if !entry.resolved {
			count++
		}
	}
	return count
}
