// Persistent stores for the webhooks_misc lane: the custom webhook
// domain bound to a userData directory, and the credit-asks muted
// preference (the muted half of the media-approval producer). Both
// are injectable file stores (TempDir in tests, userData in the
// daemon) speaking the Bun preference-file shapes.
//
//   - Domain: routines.NewFileWebhookDomainStore over
//     <userData>/openbot-webhook-domain-v1.json
//     ({"version":1,"domain":...}), the exact file the Bun host
//     reads/writes (webhook-domain.ts WEBHOOK_DOMAIN_PREFERENCE_FILE).
//     The checker is injected: nil refuses a NEW domain with
//     ErrWebhookDomainCheckUnavailable (never saved unchecked); the
//     coordinator passes routines.HTTPWebhookDomainChecker{} only
//     when a deployment can actually pass the probes.
//
//   - Credit-asks muted: <userData>/openbot-credit-asks-muted-v1.json
//     ({"version":1,"members":[...]}, CREDIT_ASKS_MUTED_PREFERENCE_FILE
//     in application-services.ts) composed with the existing
//     MediaApprovalCreditsStore (openbot-media-approval-credits-v1.json)
//     behind WebhookMiscMediaMuted, mirroring Bun's creditAsksControl
//     (media-approval-credits-preference-store.ts): an administering
//     member flips the global askWhenBlocked setting; any other
//     member is muted per-member by id. A missing/corrupt file reads
//     as the Bun default (empty member list / default setting), the
//     PreferenceStore behavior.
//
// The muted control implements the two preference methods of
// RoutExtMediaApprovalSource, so a future approval-registry
// producer composes it instead of reimplementing the preference.
// It does NOT by itself make media-approval-choice-v1 announceable:
// the pending-offer/hold producer is still absent (see
// webhooks_misc_caps.go).
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// WebhookMiscDomainInDir binds the webhook-domain service to a
// userData directory (coordinator: the daemon userData). checker
// may be nil (honest refusal when setting a new domain).
func WebhookMiscDomainInDir(userData string, checker routines.WebhookDomainChecker) *routines.WebhookDomain {
	return &routines.WebhookDomain{
		Store:   routines.NewFileWebhookDomainStore(filepath.Join(userData, routines.WebhookDomainPreferenceFile)),
		Checker: checker,
	}
}

// WebhookMiscCreditAsksMutedFile is the Bun preference file name
// (CREDIT_ASKS_MUTED_PREFERENCE_FILE, application-services.ts).
const WebhookMiscCreditAsksMutedFile = "openbot-credit-asks-muted-v1.json"

// WebhookMiscCreditAsksMutedStore is the per-member credit-asks
// muted list (openbot-credit-asks-muted-v1.json). The file is the
// state: Load reads it on demand (a missing, corrupt, wrong-version
// or malformed file reads as the empty default, the Bun
// PreferenceStore behavior; non-string members are dropped and
// duplicates collapsed, parseCreditAsksMuted). SetMember merges one
// member's flag and writes the file back atomically, serialized
// with mu (Bun: the store semaphore).
type WebhookMiscCreditAsksMutedStore struct {
	Path string
	mu   sync.Mutex
}

type webhookMiscCreditAsksMutedFile struct {
	Version int      `json:"version"`
	Members []string `json:"members"`
}

// Load returns the muted member ids (never nil).
func (s *WebhookMiscCreditAsksMutedStore) Load() []string {
	var raw map[string]json.RawMessage
	if err := store.ReadJSON(s.Path, &raw); err != nil {
		return []string{}
	}
	var version int
	if err := json.Unmarshal(raw["version"], &version); err != nil || version != 1 {
		return []string{}
	}
	var members []string
	if err := json.Unmarshal(raw["members"], &members); err != nil {
		return []string{}
	}
	out := make([]string, 0, len(members))
	seen := make(map[string]bool, len(members))
	for _, member := range members {
		if member == "" || seen[member] {
			continue
		}
		seen[member] = true
		out = append(out, member)
	}
	return out
}

// Contains reports whether memberID is on the muted list.
func (s *WebhookMiscCreditAsksMutedStore) Contains(memberID string) bool {
	return slices.Contains(s.Load(), memberID)
}

// SetMember sets one member's muted flag, persists the list and
// returns the stored list. An empty member id is invalid (the Bun
// update would store it, but no routed caller can produce a
// meaningful empty identity; refuse instead of persisting junk).
func (s *WebhookMiscCreditAsksMutedStore) SetMember(memberID string, muted bool) ([]string, error) {
	if memberID == "" {
		return nil, errInvalid("member id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	members := s.Load()
	filtered := members[:0]
	for _, member := range members {
		if member != memberID {
			filtered = append(filtered, member)
		}
	}
	if muted {
		filtered = append(filtered, memberID)
	}
	file := webhookMiscCreditAsksMutedFile{Version: 1, Members: filtered}
	if file.Members == nil {
		file.Members = []string{}
	}
	if err := store.WriteJSONAtomic(s.Path, file, 0o644); err != nil {
		return nil, fmt.Errorf("webhooks_misc: save credit-asks muted: %w", err)
	}
	return filtered, nil
}

// WebhookMiscMediaMuted is the credit-asks muted preference
// (Bun creditAsksControl): the routed muted/read + muted pair of
// RoutExtMediaApprovalSource over the two real stores.
type WebhookMiscMediaMuted struct {
	// Settings is the media-approval-credits preference (admin
	// flip). Nil reads as the default (askWhenBlocked true) and
	// refuses an admin set.
	Settings *MediaApprovalCreditsStore
	// Muted is the per-member list. Nil reads as empty and refuses
	// a member set.
	Muted *WebhookMiscCreditAsksMutedStore
}

// WebhookMiscMediaMutedInDir binds both preference stores to a
// userData directory (coordinator: the daemon userData; the same
// directory WithUsageCredits binds its media settings store to, so
// the admin flip lands in the file the credits routes serve).
func WebhookMiscMediaMutedInDir(userData string) *WebhookMiscMediaMuted {
	return &WebhookMiscMediaMuted{
		Settings: &MediaApprovalCreditsStore{Path: filepath.Join(userData, mediaApprovalCreditsPreferenceFile)},
		Muted:    &WebhookMiscCreditAsksMutedStore{Path: filepath.Join(userData, WebhookMiscCreditAsksMutedFile)},
	}
}

// MediaApprovalMuted answers the routed muted/read: an
// administering member reads the global askWhenBlocked flip
// (muted = !askWhenBlocked); any other member reads their own
// entry on the per-member list (creditAsksControl.mutedFor).
func (m *WebhookMiscMediaMuted) MediaApprovalMuted(_ context.Context, memberID string, canAdminister bool) (bool, error) {
	if m == nil {
		return false, errors.New("webhooks_misc: media muted store is not wired")
	}
	if canAdminister {
		if m.Settings == nil {
			return false, nil
		}
		return !m.Settings.Load().AskWhenBlocked, nil
	}
	if m.Muted == nil || memberID == "" {
		return false, nil
	}
	return m.Muted.Contains(memberID), nil
}

// SetMediaApprovalMuted serves the routed muted set: an
// administering member flips the global askWhenBlocked setting;
// any other member sets their own per-member entry
// (creditAsksControl.setMuted).
func (m *WebhookMiscMediaMuted) SetMediaApprovalMuted(_ context.Context, memberID string, canAdminister bool, muted bool) error {
	if m == nil {
		return errors.New("webhooks_misc: media muted store is not wired")
	}
	if canAdminister {
		if m.Settings == nil {
			return errors.New("webhooks_misc: media approval credits store is not wired")
		}
		ask := !muted
		_, err := m.Settings.Apply(MediaApprovalCreditsUpdate{AskWhenBlocked: &ask})
		return err
	}
	if m.Muted == nil {
		return errors.New("webhooks_misc: credit-asks muted store is not wired")
	}
	_, err := m.Muted.SetMember(memberID, muted)
	return err
}
