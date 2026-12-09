package remote

import (
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

// assertEmptySidebarLayout checks the empty layout snapshot the
// sidebar-folders REF answers without an extras service or with an
// empty store: revision 0, no custom sections, the two built-in
// sections in order, no assignments, no agent order.
func assertEmptySidebarLayout(t *testing.T, body map[string]any) {
	t.Helper()
	if body["revision"] != float64(0) {
		t.Fatalf("sidebar-folders revision %v, want 0", body["revision"])
	}
	sections, _ := body["sections"].([]any)
	if sections == nil || len(sections) != 0 {
		t.Fatalf("sidebar-folders sections %v, want empty", body["sections"])
	}
	order, _ := body["order"].([]any)
	if len(order) != 2 || order[0] != "people" || order[1] != "unassigned" {
		t.Fatalf("sidebar-folders order %v, want [people unassigned]", body["order"])
	}
	assignments, _ := body["agentAssignments"].(map[string]any)
	if assignments == nil || len(assignments) != 0 {
		t.Fatalf("sidebar-folders agentAssignments %v, want empty", body["agentAssignments"])
	}
	agentOrder, _ := body["agentOrder"].([]any)
	if agentOrder == nil || len(agentOrder) != 0 {
		t.Fatalf("sidebar-folders agentOrder %v, want empty", body["agentOrder"])
	}
}

func TestRPCSidebarFoldersEmptyLayout(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	g, br := testGlue(t, account)
	clientPriv, clientPubPEM := pairPeer(t, g, "peer-1", "session-1")
	account.clientPubPEM = clientPubPEM
	authPeer(t, g, br, account, "peer-1", clientPriv, clientPubPEM)

	resp := doRPC(t, g, br, "req-folders-empty", "POST", "/v1/sidebar-folders", map[string]any{})
	result, _ := resp["result"].(map[string]any)
	if result == nil || result["status"] != float64(200) {
		t.Fatalf("sidebar-folders result %v", resp)
	}
	body, _ := result["body"].(map[string]any)
	assertEmptySidebarLayout(t, body)
}

func TestRPCSidebarFoldersRealLayout(t *testing.T) {
	dir := t.TempDir()
	svc, warnings := extras.LoadService(dir)
	if len(warnings) != 0 {
		t.Fatalf("LoadService warnings: %v", warnings)
	}
	layout, err := svc.Layout.Mutate(extras.SidebarLayoutAction{Type: "create", Name: "Work"}, func(string) bool { return true }, nil)
	if err != nil {
		t.Fatalf("Mutate create: %v", err)
	}
	if layout.Revision != 1 || len(layout.Sections) != 1 || layout.Sections[0].Name != "Work" {
		t.Fatalf("mutated layout %+v, want revision 1 with one Work section", layout)
	}
	// The layout lives in the file: a fresh load reads the section back.
	reloaded, warnings := extras.LoadService(dir)
	if len(warnings) != 0 {
		t.Fatalf("LoadService reload warnings: %v", warnings)
	}
	if got := reloaded.Layout.Layout(); len(got.Sections) != 1 || got.Sections[0].Name != "Work" {
		t.Fatalf("reloaded layout %+v, want the Work section", got)
	}

	account := newFakeAccount("host-1", "session-1", "")
	g, br := testGlue(t, account)
	g.SetExtras(svc)
	clientPriv, clientPubPEM := pairPeer(t, g, "peer-1", "session-1")
	account.clientPubPEM = clientPubPEM
	authPeer(t, g, br, account, "peer-1", clientPriv, clientPubPEM)

	resp := doRPC(t, g, br, "req-folders-real", "POST", "/v1/sidebar-folders", map[string]any{})
	result, _ := resp["result"].(map[string]any)
	if result == nil || result["status"] != float64(200) {
		t.Fatalf("sidebar-folders result %v", resp)
	}
	body, _ := result["body"].(map[string]any)
	if body["revision"] != float64(1) {
		t.Fatalf("sidebar-folders revision %v, want 1", body["revision"])
	}
	sections, _ := body["sections"].([]any)
	if len(sections) != 1 {
		t.Fatalf("sidebar-folders sections %v, want one", body["sections"])
	}
	section, _ := sections[0].(map[string]any)
	if section["name"] != "Work" || section["id"] != layout.Sections[0].ID {
		t.Fatalf("sidebar-folders section %v, want the Work section", section)
	}
	order, _ := body["order"].([]any)
	if len(order) != 3 || order[2] != layout.Sections[0].ID {
		t.Fatalf("sidebar-folders order %v, want [people unassigned %s]", body["order"], layout.Sections[0].ID)
	}
}

func TestRPCSidebarFoldersNilLayoutStore(t *testing.T) {
	account := newFakeAccount("host-1", "session-1", "")
	g, br := testGlue(t, account)
	// An extras service without a layout store answers the empty
	// layout, never a panic.
	g.SetExtras(&extras.Service{})
	clientPriv, clientPubPEM := pairPeer(t, g, "peer-1", "session-1")
	account.clientPubPEM = clientPubPEM
	authPeer(t, g, br, account, "peer-1", clientPriv, clientPubPEM)

	resp := doRPC(t, g, br, "req-folders-nil", "POST", "/v1/sidebar-folders", map[string]any{})
	result, _ := resp["result"].(map[string]any)
	if result == nil || result["status"] != float64(200) {
		t.Fatalf("sidebar-folders result %v", resp)
	}
	body, _ := result["body"].(map[string]any)
	assertEmptySidebarLayout(t, body)

	// SetExtras on a nil glue is a no-op, never a panic.
	var nilGlue *Glue
	nilGlue.SetExtras(nil)
}

func TestRPCSidebarFoldersHiddenAgents(t *testing.T) {
	dir := t.TempDir()
	svc, warnings := extras.LoadService(dir)
	if len(warnings) != 0 {
		t.Fatalf("LoadService warnings: %v", warnings)
	}
	agentExists := func(string) bool { return true }
	known := []string{"agent-1", "agent-2"}
	layout, err := svc.Layout.Mutate(extras.SidebarLayoutAction{Type: "create", Name: "Work"}, agentExists, known)
	if err != nil {
		t.Fatalf("Mutate create: %v", err)
	}
	sectionID := layout.Sections[0].ID
	for _, agentID := range known {
		if _, err := svc.Layout.Mutate(extras.SidebarLayoutAction{Type: "assign", AgentID: agentID, SectionID: sectionID}, agentExists, known); err != nil {
			t.Fatalf("Mutate assign %s: %v", agentID, err)
		}
		if _, err := svc.Layout.Mutate(extras.SidebarLayoutAction{Type: "move-agent", AgentID: agentID, SectionID: sectionID}, agentExists, known); err != nil {
			t.Fatalf("Mutate move-agent %s: %v", agentID, err)
		}
	}
	// Hide agent-2 after the layout is built: the REF snapshot
	// drops it, the stored layout keeps it.
	svc.HiddenAgents = func(id string) bool { return id == "agent-2" }

	account := newFakeAccount("host-1", "session-1", "")
	g, br := testGlue(t, account)
	g.SetExtras(svc)
	clientPriv, clientPubPEM := pairPeer(t, g, "peer-1", "session-1")
	account.clientPubPEM = clientPubPEM
	authPeer(t, g, br, account, "peer-1", clientPriv, clientPubPEM)

	resp := doRPC(t, g, br, "req-folders-hidden", "POST", "/v1/sidebar-folders", map[string]any{})
	result, _ := resp["result"].(map[string]any)
	if result == nil || result["status"] != float64(200) {
		t.Fatalf("sidebar-folders result %v", resp)
	}
	body, _ := result["body"].(map[string]any)
	assignments, _ := body["agentAssignments"].(map[string]any)
	if len(assignments) != 1 || assignments["agent-1"] != sectionID {
		t.Fatalf("sidebar-folders assignments %v, want only agent-1", body["agentAssignments"])
	}
	agentOrder, _ := body["agentOrder"].([]any)
	if len(agentOrder) != 1 || agentOrder[0] != "agent-1" {
		t.Fatalf("sidebar-folders agentOrder %v, want [agent-1]", body["agentOrder"])
	}
	sections, _ := body["sections"].([]any)
	if len(sections) != 1 {
		t.Fatalf("sidebar-folders sections %v, want the Work section", body["sections"])
	}
	// The stored layout is untouched by the filter.
	if stored := svc.Layout.Layout(); len(stored.AgentAssignments) != 2 || len(stored.AgentOrder) != 2 {
		t.Fatalf("stored layout %+v, want both agents", stored)
	}
}
