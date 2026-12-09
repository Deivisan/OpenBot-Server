package extrascheck

import (
	"strconv"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

func TestCheckPinsEmpty(t *testing.T) {
	// A fresh service: no pins for any member, never null.
	svc := newTestService(t)
	snap := asBody[extras.SidebarPinsSnapshot](t, svc.DispatchMember(ctx(), "POST", "/v1/sidebar-pins", "member-1", nil))
	if snap.Items == nil || len(snap.Items) != 0 {
		t.Errorf("pins items = %#v, want an empty list", snap.Items)
	}
	if snap.UpdatedAt != nil {
		t.Errorf("pins updatedAt = %v, want nil", snap.UpdatedAt)
	}
}

func TestCheckPinsSetReadRoundTrip(t *testing.T) {
	svc := newTestService(t)

	// Set pins for member-1; member-2 still sees nothing (per-member).
	setBody := map[string]any{
		"items": []extras.SidebarPin{
			{Kind: extras.SidebarPinAgent, ID: "agent-1"},
			{Kind: extras.SidebarPinChannel, ID: "channel-1"},
		},
		"folderItems": []extras.SidebarPin{
			{Kind: extras.SidebarPinAgent, ID: "agent-2"},
		},
	}
	set := asBody[extras.SidebarPinsSnapshot](t, svc.DispatchMember(ctx(), "POST", "/v1/sidebar-pins/set", "member-1", mustJSON(t, setBody)))
	if len(set.Items) != 2 || len(set.FolderItems) != 1 {
		t.Fatalf("set = %+v, want 2 items + 1 folder item", set)
	}
	if set.UpdatedAt == nil || *set.UpdatedAt == "" {
		t.Errorf("set updatedAt = %v, want a timestamp", set.UpdatedAt)
	}
	read := asBody[extras.SidebarPinsSnapshot](t, svc.DispatchMember(ctx(), "POST", "/v1/sidebar-pins", "member-1", nil))
	if !extras.SamePins(read.Items, set.Items) || !extras.SamePins(read.FolderItems, set.FolderItems) {
		t.Errorf("read = %+v, want the pins just set", read)
	}
	other := asBody[extras.SidebarPinsSnapshot](t, svc.DispatchMember(ctx(), "POST", "/v1/sidebar-pins", "member-2", nil))
	if len(other.Items) != 0 {
		t.Errorf("member-2 pins = %+v, want empty (per-member)", other)
	}

	// Clearing: an empty set replaces the list.
	cleared := asBody[extras.SidebarPinsSnapshot](t, svc.DispatchMember(ctx(), "POST", "/v1/sidebar-pins/set", "member-1", mustJSON(t, map[string]any{"items": []extras.SidebarPin{}})))
	if len(cleared.Items) != 0 {
		t.Errorf("cleared pins = %+v, want empty", cleared)
	}

	// Persistence across reloads.
	dir := t.TempDir()
	svc2, warnings := extras.LoadService(dir)
	if len(warnings) != 0 {
		t.Fatalf("LoadService warnings: %v", warnings)
	}
	if _, err := svc2.Pins.Set("member-1", []extras.SidebarPin{{Kind: extras.SidebarPinAgent, ID: "agent-9"}}, nil, "2026-12-08T10:00:00Z"); err != nil {
		t.Fatalf("Pins.Set: %v", err)
	}
	svc3, warnings := extras.LoadService(dir)
	if len(warnings) != 0 {
		t.Fatalf("reload warnings: %v", warnings)
	}
	if got := svc3.Pins.Get("member-1"); len(got.Items) != 1 || got.Items[0].ID != "agent-9" {
		t.Errorf("reloaded pins = %+v, want agent-9", got)
	}
}

func TestCheckPinsValidation(t *testing.T) {
	now := "2026-12-08T10:00:00Z"

	// Invalid kind.
	if _, err := extras.SetSidebarPins(extras.EmptySidebarPins, []extras.SidebarPin{{Kind: "carrier-pigeon", ID: "x"}}, nil, now); err == nil {
		t.Errorf("bad kind accepted, want invalid_request")
	} else {
		checkExtrasError(t, err, "invalid_request", 400)
	}
	// Empty id.
	if _, err := extras.SetSidebarPins(extras.EmptySidebarPins, []extras.SidebarPin{{Kind: extras.SidebarPinAgent, ID: ""}}, nil, now); err == nil {
		t.Errorf("empty id accepted, want invalid_request")
	}
	// 1001 pins is over the cap.
	many := make([]extras.SidebarPin, extras.SidebarPinsMax+1)
	for i := range many {
		many[i] = extras.SidebarPin{Kind: extras.SidebarPinAgent, ID: "agent-" + strconv.Itoa(i)}
	}
	if _, err := extras.SetSidebarPins(extras.EmptySidebarPins, many, nil, now); err == nil {
		t.Errorf("1001 pins accepted, want invalid_request")
	}
	// Bad time.
	badTime := "not-a-date"
	if err := extras.DecodeSidebarPins(extras.SidebarPinsSnapshot{Items: []extras.SidebarPin{}, UpdatedAt: &badTime}); err == nil {
		t.Errorf("bad updatedAt accepted, want invalid_request")
	}
	emptyTime := ""
	if err := extras.DecodeSidebarPins(extras.SidebarPinsSnapshot{Items: []extras.SidebarPin{}, UpdatedAt: &emptyTime}); err == nil {
		t.Errorf("empty updatedAt accepted, want invalid_request")
	}
	// A valid snapshot decodes fine.
	if err := extras.DecodeSidebarPins(extras.SidebarPinsSnapshot{
		Items:     []extras.SidebarPin{{Kind: extras.SidebarPinAgent, ID: "a"}},
		UpdatedAt: &now,
	}); err != nil {
		t.Errorf("DecodeSidebarPins(valid) = %v, want nil", err)
	}

	// The route refuses an invalid set the same way (400, never 500).
	svc := newTestService(t)
	res := svc.DispatchMember(ctx(), "POST", "/v1/sidebar-pins/set", "member-1",
		mustJSON(t, map[string]any{"items": []extras.SidebarPin{{Kind: "nope", ID: "x"}}}))
	checkError(t, res, "invalid_request", 400)
}

func TestCheckPinsVisible(t *testing.T) {
	pins := []extras.SidebarPin{
		{Kind: extras.SidebarPinAgent, ID: "keep"},
		{Kind: extras.SidebarPinChannel, ID: "drop"},
		{Kind: extras.SidebarPinAgent, ID: "keep-2"},
	}
	visible := extras.VisiblePins(pins, func(id string) bool { return id != "drop" })
	if len(visible) != 2 || visible[0].ID != "keep" || visible[1].ID != "keep-2" {
		t.Errorf("VisiblePins = %+v, want keep + keep-2", visible)
	}
	if got := extras.VisiblePins(pins, func(string) bool { return false }); len(got) != 0 {
		t.Errorf("VisiblePins(none) = %+v, want empty", got)
	}

	// SamePins is order-sensitive.
	a := []extras.SidebarPin{{Kind: extras.SidebarPinAgent, ID: "1"}, {Kind: extras.SidebarPinAgent, ID: "2"}}
	b := []extras.SidebarPin{{Kind: extras.SidebarPinAgent, ID: "2"}, {Kind: extras.SidebarPinAgent, ID: "1"}}
	if extras.SamePins(a, b) {
		t.Errorf("SamePins(reordered) = true, want false")
	}
	if !extras.SamePins(a, append([]extras.SidebarPin{}, a...)) {
		t.Errorf("SamePins(copy) = false, want true")
	}
}
