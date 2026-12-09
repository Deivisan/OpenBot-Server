package teamapi

import (
	"testing"
)

// Hermetic tests for the setting-link marker read side + attach
// (setting_link_marker.go): strict itemType parse, conversation
// projection over stored rows, and announcement only with a real
// producer source. Row fixtures use feedbackProjectionRow (the
// InsertMessage JSON shape).

func TestParseSettingLinkMarkerItemType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		itemType string
		wantID   string
		wantOK   bool
	}{
		{"setting-link:agent.model", "agent.model", true},
		{"setting-link:general.send-shortcut", "general.send-shortcut", true},
		{"setting-link:credits.explainer", "credits.explainer", true},
		{"setting-link:agent.nope", "", false},
		{"setting-link:", "", false},
		{"setting-link", "", false},
		{"routine-event:created:r-1", "", false},
		{"", "", false},
	}
	for _, tt := range tests {
		id, ok := ParseSettingLinkMarkerItemType(tt.itemType)
		if id != tt.wantID || ok != tt.wantOK {
			t.Errorf("ParseSettingLinkMarkerItemType(%q) = %q,%v, want %q,%v",
				tt.itemType, id, ok, tt.wantID, tt.wantOK)
		}
	}
}

func TestSettingLinkMarkerProjectRow(t *testing.T) {
	t.Parallel()
	valid := feedbackProjectionRow(t, "m1", "system", "completed",
		"setting-link:agent.model", "Showed a setting: Agent model.", "2026-12-09T00:00:00Z", "turn-1")
	projected := SettingLinkMarkerProjectRow(valid)
	if projected == nil {
		t.Fatal("SettingLinkMarkerProjectRow(valid card) = nil, want a projection")
	}
	if projected.ID != "m1" || projected.Text != "Showed a setting: Agent model." ||
		projected.ItemType != "setting-link:agent.model" || projected.Author != "system" ||
		projected.Status != "completed" || projected.CreatedAt != "2026-12-09T00:00:00Z" ||
		projected.TurnID == nil || *projected.TurnID != "turn-1" {
		t.Fatalf("projected = %+v, want the agent.model card on turn-1", projected)
	}

	tests := []struct {
		name string
		row  MessageRow
	}{
		{name: "unknown id", row: feedbackProjectionRow(t, "m2", "system", "completed", "setting-link:agent.nope", "Showed a setting: Nope.", "", "")},
		{name: "bare prefix", row: feedbackProjectionRow(t, "m3", "system", "completed", "setting-link:", "Showed a setting: X.", "", "")},
		{name: "assistant author", row: feedbackProjectionRow(t, "m4", "assistant", "completed", "setting-link:agent.model", "Showed a setting: Agent model.", "", "")},
		{name: "streaming", row: feedbackProjectionRow(t, "m5", "system", "streaming", "setting-link:agent.model", "Showed a setting: Agent model.", "", "")},
		{name: "thought row", row: feedbackProjectionRow(t, "m6:thought:1", "system", "completed", "setting-link:agent.model", "Showed a setting: Agent model.", "", "")},
		{name: "empty text", row: feedbackProjectionRow(t, "m7", "system", "completed", "setting-link:agent.model", "", "", "")},
		{name: "foreign itemType", row: feedbackProjectionRow(t, "m8", "system", "completed", "routine-event:created:r-1", "Nightly", "", "")},
		{name: "empty id", row: feedbackProjectionRow(t, "", "system", "completed", "setting-link:agent.model", "Showed a setting: Agent model.", "", "")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := SettingLinkMarkerProjectRow(tt.row); got != nil {
				t.Fatalf("SettingLinkMarkerProjectRow(%s) = %+v, want nil (hidden)", tt.name, got)
			}
		})
	}

	// Peer gate mirror (RoutinesMarkersMarkerSupported): claimed
	// peers see the card family, unclaimed peers do not.
	if !RoutinesMarkersMarkerSupported("setting-link:agent.model", []string{RoutExtSettingLinkMarkersCapability}) {
		t.Error("claimed peer must support setting-link markers")
	}
	if RoutinesMarkersMarkerSupported("setting-link:agent.model", nil) {
		t.Error("unclaimed peer must not support setting-link markers")
	}
}

// settingLinkMarkerFakeSource is a ready/unready producer stand-in
// for the attach gate (the real source is the turns producer,
// which this package cannot import).
type settingLinkMarkerFakeSource struct{ ready bool }

func (f settingLinkMarkerFakeSource) SettingLinkMarkerSourceReady() bool { return f.ready }

// settingLinkMarkerTypedNilSource reports ready even on a nil
// receiver — the typed-nil guard must refuse it before any call.
type settingLinkMarkerTypedNilSource struct{}

func (*settingLinkMarkerTypedNilSource) SettingLinkMarkerSourceReady() bool { return true }

func settingLinkMarkerServed(router *Router, name string) bool {
	for _, capability := range router.Capabilities() {
		if capability == name {
			return true
		}
	}
	return false
}

func TestSettingLinkMarkerAttachAnnouncesOnlyWithReadySource(t *testing.T) {
	t.Parallel()

	t.Run("no source declares only", func(t *testing.T) {
		router := NewRouter(newFakeStore(), "test")
		announced := router.WithSettingLinkMarkerCapabilities(SettingLinkMarkerDeps{})
		if len(announced) != 0 {
			t.Fatalf("announced = %v, want none without a source", announced)
		}
		if got := routinesMarkersDefCount(router, RoutExtSettingLinkMarkersCapability); got != 1 {
			t.Errorf("def count = %d, want 1 (declared)", got)
		}
		if settingLinkMarkerServed(router, RoutExtSettingLinkMarkersCapability) {
			t.Error("setting-link-markers-v1 announced without a source, want gated")
		}
	})

	t.Run("unready source declares only", func(t *testing.T) {
		router := NewRouter(newFakeStore(), "test")
		announced := router.WithSettingLinkMarkerCapabilities(SettingLinkMarkerDeps{
			Source: settingLinkMarkerFakeSource{ready: false},
		})
		if len(announced) != 0 || settingLinkMarkerServed(router, RoutExtSettingLinkMarkersCapability) {
			t.Fatalf("announced = %v served=%v, want gated for an unready source",
				announced, settingLinkMarkerServed(router, RoutExtSettingLinkMarkersCapability))
		}
	})

	t.Run("typed-nil source declares only", func(t *testing.T) {
		router := NewRouter(newFakeStore(), "test")
		announced := router.WithSettingLinkMarkerCapabilities(SettingLinkMarkerDeps{
			Source: (*settingLinkMarkerTypedNilSource)(nil),
		})
		if len(announced) != 0 || settingLinkMarkerServed(router, RoutExtSettingLinkMarkersCapability) {
			t.Fatalf("announced = %v served=%v, want gated for a typed-nil source",
				announced, settingLinkMarkerServed(router, RoutExtSettingLinkMarkersCapability))
		}
	})

	t.Run("ready source announces exactly the setting-link marker", func(t *testing.T) {
		router := NewRouter(newFakeStore(), "test")
		announced := router.WithSettingLinkMarkerCapabilities(SettingLinkMarkerDeps{
			Source: settingLinkMarkerFakeSource{ready: true},
		})
		if len(announced) != 1 || announced[0] != RoutExtSettingLinkMarkersCapability {
			t.Fatalf("announced = %v, want [%s]", announced, RoutExtSettingLinkMarkersCapability)
		}
		if !settingLinkMarkerServed(router, RoutExtSettingLinkMarkersCapability) {
			t.Error("capability not served after attach with a ready source")
		}
		// Idempotent defs on re-attach.
		router.WithSettingLinkMarkerCapabilities(SettingLinkMarkerDeps{Source: settingLinkMarkerFakeSource{ready: true}})
		if got := routinesMarkersDefCount(router, RoutExtSettingLinkMarkersCapability); got != 1 {
			t.Errorf("after re-attach def count = %d, want 1", got)
		}
	})
}
