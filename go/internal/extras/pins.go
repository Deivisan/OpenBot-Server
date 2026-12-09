package extras

import (
	"time"
)

// Sidebar pin limits, mirroring sidebar-pins-v1.ts.
const SidebarPinsMax = 1000

// SidebarPinKind is what a sidebar pin points at: an agent or a channel.
type SidebarPinKind string

const (
	SidebarPinAgent   SidebarPinKind = "agent"
	SidebarPinChannel SidebarPinKind = "channel"
)

// SidebarPin is one pinned chat.
type SidebarPin struct {
	Kind SidebarPinKind `json:"kind"` // "agent" | "channel"
	ID   string         `json:"id"`
}

// SidebarPinsSnapshot is the pinned-chats snapshot: the pinned agent and
// channel chats, the pinned folder chats, and when they were last
// updated (null when never set).
type SidebarPinsSnapshot struct {
	Items       []SidebarPin `json:"items"`
	FolderItems []SidebarPin `json:"folderItems,omitempty"`
	UpdatedAt   *string      `json:"updatedAt"`
}

// EmptySidebarPins is the empty snapshot.
var EmptySidebarPins = SidebarPinsSnapshot{Items: []SidebarPin{}, UpdatedAt: nil}

// DecodeSidebarPins validates a pins snapshot: at most 1000 pins, kinds
// agent|channel, ids non-empty, and updatedAt null or a parseable date
// ("" is invalid, mirroring the contract decoder).
func DecodeSidebarPins(snapshot SidebarPinsSnapshot) error {
	if len(snapshot.Items) > SidebarPinsMax || len(snapshot.FolderItems) > SidebarPinsMax {
		return errInvalid("invalid pinned chats")
	}
	for _, pin := range append(append([]SidebarPin{}, snapshot.Items...), snapshot.FolderItems...) {
		if pin.Kind != SidebarPinAgent && pin.Kind != SidebarPinChannel {
			return errInvalid("invalid pinned chat kind")
		}
		if pin.ID == "" {
			return errInvalid("invalid pinned chat id")
		}
	}
	if snapshot.UpdatedAt != nil {
		if *snapshot.UpdatedAt == "" {
			return errInvalid("invalid pinned chats time")
		}
		if _, err := time.Parse(time.RFC3339, *snapshot.UpdatedAt); err != nil {
			return errInvalid("invalid pinned chats time")
		}
	}
	return nil
}

// SetSidebarPins replaces a member's pin lists, mirroring the `set`
// route (and `seed`, which writes the same shape). now is the RFC3339
// timestamp stamped as updatedAt. Duplicate pins are kept in order:
// the Bun store stores the list as given.
func SetSidebarPins(current SidebarPinsSnapshot, items, folderItems []SidebarPin, now string) (SidebarPinsSnapshot, error) {
	next := SidebarPinsSnapshot{
		Items:       append([]SidebarPin{}, items...),
		FolderItems: append([]SidebarPin{}, folderItems...),
		UpdatedAt:   &now,
	}
	if err := DecodeSidebarPins(next); err != nil {
		return SidebarPinsSnapshot{}, err
	}
	return next, nil
}

// visibleSidebarPin reports whether a pin is visible to a viewer
// that hides the given agents: channel pins are always visible,
// agent pins are visible unless their agent is hidden. A nil hidden
// predicate hides nothing.
func visibleSidebarPin(pin SidebarPin, hidden func(string) bool) bool {
	return pin.Kind != SidebarPinAgent || hidden == nil || !hidden(pin.ID)
}

// filterVisiblePins drops hidden agent pins from a list, preserving
// order. The input list is never modified.
func filterVisiblePins(pins []SidebarPin, hidden func(string) bool) []SidebarPin {
	out := make([]SidebarPin, 0, len(pins))
	for _, pin := range pins {
		if visibleSidebarPin(pin, hidden) {
			out = append(out, pin)
		}
	}
	return out
}

// SetSidebarPinsHidden replaces a member's pin lists with
// hidden-agent filtering, mirroring the Bun pins store's set
// (src/main/sidebar-pin-store.ts: merged/mergedLists):
//
//   - fresh pins for hidden agents never reach the store (the route
//     already dropped them; the store is the second gate);
//   - pins of hidden agents already stored are kept — appended after
//     the new items, deduplicated — so unhiding restores them;
//   - folderItems nil keeps the current folder items (Bun: an absent
//     folderItems leaves them alone), while items nil replaces with
//     an empty list (the Go route's existing leniency).
//
// The returned snapshot is the visible one (hidden pins filtered
// out), matching what the Bun set route answers.
func SetSidebarPinsHidden(current SidebarPinsSnapshot, items, folderItems []SidebarPin, hidden func(string) bool, now string) (SidebarPinsSnapshot, error) {
	if err := DecodeSidebarPins(SidebarPinsSnapshot{Items: items, FolderItems: folderItems, UpdatedAt: &now}); err != nil {
		return SidebarPinsSnapshot{}, err
	}
	next := SidebarPinsSnapshot{
		Items:       mergePinsHidden(current.Items, items, hidden),
		FolderItems: append([]SidebarPin{}, current.FolderItems...),
		UpdatedAt:   &now,
	}
	if folderItems != nil {
		next.FolderItems = mergePinsHidden(current.FolderItems, folderItems, hidden)
	}
	return next, nil
}

// mergePinsHidden merges a new pin list over the stored one: the new
// (already visible-only) items first, then the stored pins of hidden
// agents, deduplicated by kind+id and capped at SidebarPinsMax —
// mirroring merged() in the Bun pins store.
func mergePinsHidden(current, items []SidebarPin, hidden func(string) bool) []SidebarPin {
	kept := make([]SidebarPin, 0, len(current))
	for _, pin := range current {
		if pin.Kind == SidebarPinAgent && hidden != nil && hidden(pin.ID) {
			kept = append(kept, pin)
		}
	}
	seen := make(map[string]bool, len(items)+len(kept))
	out := make([]SidebarPin, 0, len(items)+len(kept))
	for _, pin := range items {
		// Fresh pins for hidden agents never reach the store.
		if pin.Kind == SidebarPinAgent && hidden != nil && hidden(pin.ID) {
			continue
		}
		key := string(pin.Kind) + "\x00" + pin.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, pin)
	}
	// Stored pins of hidden agents are kept, so unhiding restores them.
	for _, pin := range kept {
		key := string(pin.Kind) + "\x00" + pin.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, pin)
	}
	if len(out) > SidebarPinsMax {
		out = out[:SidebarPinsMax]
	}
	return out
}

// SamePins reports whether two pin lists hold the same pins in order.
func SamePins(a, b []SidebarPin) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// VisiblePins drops pins whose id the keeper hides (removed agents or
// channels), mirroring the Bun store's visiblePins.
func VisiblePins(pins []SidebarPin, keep func(id string) bool) []SidebarPin {
	out := make([]SidebarPin, 0, len(pins))
	for _, pin := range pins {
		if keep(pin.ID) {
			out = append(out, pin)
		}
	}
	return out
}
