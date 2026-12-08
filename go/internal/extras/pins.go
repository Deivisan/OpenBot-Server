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
