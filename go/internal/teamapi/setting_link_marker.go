package teamapi

import (
	"encoding/json"
	"reflect"
	"strings"
)

// Setting-link marker read side and capability attach (lane
// setting_link_marker; Bun pin 5221b9a222).
//
// The marker is a conversation itemType, never a bridge event:
// the agent's show_setting tool posts a system/completed message
// `setting-link:<id>` whose text is "Showed a setting: {title}."
// (Bun openbot-tool-router.ts:2954-2960 #postSystemCard; contract
// settingLinkEvent in contracts/setting-links.ts). The producer
// lives in internal/turns (setting_link_marker.go there: catalog,
// classifier, ACP observer) — Go tool calls only exist as ACP
// stream updates here, so this package holds only the strict
// parser, the conversation projection, and the announcement gate:
//
//   - ParseSettingLinkMarkerItemType is strict where
//     RoutExtIsSettingLinkMarker is prefix-only: prefix + a known
//     id (RoutExtIsSettingLinkID). Together with the
//     system/completed envelope it mirrors settingLinkEvent's
//     acceptance test for a stored row.
//   - SettingLinkMarkerProjectRow projects a stored row the way
//     markersFinalProjectRow projects routine markers (system
//     branch of projectMessageRow, conversation.go): valid
//     setting-link rows become visible wire messages carrying
//     their itemType; everything else stays hidden. The
//     coordinator wires it into that branch next to
//     projectFeedbackCardRow / MarkersWireProjectRow.
//   - WithSettingLinkMarkerCapabilities announces
//     setting-link-markers-v1 ONLY with a real source: a
//     SettingLinkMarkerSource whose SettingLinkMarkerSourceReady
//     reports a live store behind it (the turns producer the
//     coordinator attached to the Driver's tool-call sink).
//     The announcement is only true once the coordinator lands
//     the observer feed (uiBlockToolCallSink), the sink store,
//     this projection, and the show_setting MCP tool registration
//     together — see docs/lanes/setting_link_marker.md. Until
//     then the def is ensured and nothing announces, exactly like
//     WithRoutineMarkerCapabilities left it.
//
// Peer gating divergence (recorded, same as markers_final): Bun
// filters marker messages per peer with markerSupported (only a
// peer that claimed setting-link-markers-v1 receives the card;
// RoutinesMarkersMarkerSupported mirrors that purely).
// projectMessageRow has no peer context, so a projected
// setting-link row reaches any peer that pages the conversation;
// the client keys cards off itemType. Per-peer gating in the page
// loads stays coordinator work beyond this lane.

// ParseSettingLinkMarkerItemType strictly parses a setting-link
// marker itemType: the RoutExtSettingLinkItemTypePrefix plus one
// known setting id. Unknown ids, a bare prefix and foreign types
// are rejected (settingLinkEvent's isSettingLinkId tail).
func ParseSettingLinkMarkerItemType(itemType string) (string, bool) {
	if !strings.HasPrefix(itemType, RoutExtSettingLinkItemTypePrefix) {
		return "", false
	}
	id := itemType[len(RoutExtSettingLinkItemTypePrefix):]
	if !RoutExtIsSettingLinkID(id) {
		return "", false
	}
	return id, true
}

// SettingLinkMarkerProjectRow projects one stored system row to
// the wire ConversationMessage when — and only when — it is a
// valid setting-link marker: non-empty id, not a thought row,
// author "system", status "completed", strict itemType parse, and
// non-empty text. Visibility rules mirror markersFinalProjectRow:
// text truncated at 50_000 chars, createdAt falls back to the
// epoch and is truncated at 160 chars, turnId only when it is a
// valid identifier (the Bun card carries the calling turn's id).
func SettingLinkMarkerProjectRow(row MessageRow) *ConversationMessage {
	if row.MessageID == "" || strings.Contains(row.MessageID, ":thought") {
		return nil
	}
	if row.Author != "system" || row.Status != "completed" {
		return nil
	}
	var parsed struct {
		Text     string `json:"text"`
		ItemType string `json:"itemType"`
	}
	if row.MessageJSON != "" {
		_ = json.Unmarshal([]byte(row.MessageJSON), &parsed)
	}
	if _, ok := ParseSettingLinkMarkerItemType(parsed.ItemType); !ok {
		return nil
	}
	text := truncateChars(parsed.Text, 50000)
	if text == "" {
		return nil
	}
	createdAt := row.CreatedAt
	if createdAt == "" {
		createdAt = "1970-01-01T00:00:00Z"
	} else {
		createdAt = truncateChars(createdAt, 160)
	}
	message := &ConversationMessage{
		ID:        row.MessageID,
		Text:      text,
		CreatedAt: createdAt,
		Author:    "system",
		Status:    "completed",
		ItemType:  parsed.ItemType,
	}
	if validIdentifier(row.TurnID) {
		turnID := row.TurnID
		message.TurnID = &turnID
	}
	return message
}

// SettingLinkMarkerSource is the producer seam the capability
// attach keys on. *turns.SettingLinkMarkerProducer satisfies it
// (this package cannot import turns — turns imports teamapi — so
// the seam is the one-method readiness report, never a post API).
type SettingLinkMarkerSource interface {
	SettingLinkMarkerSourceReady() bool
}

// SettingLinkMarkerDeps carries the producer wiring for
// WithSettingLinkMarkerCapabilities. A nil Source (or a source
// reporting not-ready) means no producer is wired: the def is
// ensured and nothing announces.
type SettingLinkMarkerDeps struct {
	Source SettingLinkMarkerSource
}

// settingLinkMarkerSourceReady reports whether source carries a
// real producer behind the interface: non-nil, not a typed nil,
// and reporting ready. Mirrors the markers_wire typed-nil guard.
func settingLinkMarkerSourceReady(source SettingLinkMarkerSource) bool {
	if source == nil {
		return false
	}
	v := reflect.ValueOf(source)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map,
		reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		if v.IsNil() {
			return false
		}
	}
	return source.SettingLinkMarkerSourceReady()
}

// WithSettingLinkMarkerCapabilities ensures the
// setting-link-markers-v1 manifest entry and announces it only
// with a real source (see the file header). It returns the
// announced names, for the daemon to log. Idempotent for the def;
// call it once at startup, together with the observer/projection
// coordinator lines.
func (r *Router) WithSettingLinkMarkerCapabilities(deps SettingLinkMarkerDeps) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(RoutExtSettingLinkMarkersCapability, nil)
	if !settingLinkMarkerSourceReady(deps.Source) {
		return []string{}
	}
	r.setAnnouncedLocked(RoutExtSettingLinkMarkersCapability)
	return []string{RoutExtSettingLinkMarkersCapability}
}
