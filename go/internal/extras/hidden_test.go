package extras

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
)

// hiddenAgents builds a hidden predicate from a set of ids.
func hiddenAgents(ids ...string) func(string) bool {
	hidden := make(map[string]bool, len(ids))
	for _, id := range ids {
		hidden[id] = true
	}
	return func(id string) bool { return hidden[id] }
}

func TestVisibleLayoutFiltersHiddenAgents(t *testing.T) {
	dir := t.TempDir()
	svc, warnings := LoadService(dir)
	if len(warnings) != 0 {
		t.Fatalf("LoadService warnings: %v", warnings)
	}
	agentExists := func(string) bool { return true }
	known := []string{"agent-1", "agent-2"}
	layout, err := svc.Layout.Mutate(SidebarLayoutAction{Type: "create", Name: "Work"}, agentExists, known)
	if err != nil {
		t.Fatalf("Mutate create: %v", err)
	}
	sectionID := layout.Sections[0].ID
	for _, agentID := range known {
		if _, err := svc.Layout.Mutate(SidebarLayoutAction{Type: "assign", AgentID: agentID, SectionID: sectionID}, agentExists, known); err != nil {
			t.Fatalf("Mutate assign %s: %v", agentID, err)
		}
		if _, err := svc.Layout.Mutate(SidebarLayoutAction{Type: "move-agent", AgentID: agentID, SectionID: sectionID}, agentExists, known); err != nil {
			t.Fatalf("Mutate move-agent %s: %v", agentID, err)
		}
	}
	stored := svc.Layout.Layout()
	if len(stored.AgentAssignments) != 2 || len(stored.AgentOrder) != 2 {
		t.Fatalf("stored layout %+v, want both agents assigned and ordered", stored)
	}

	// The visible snapshot drops the hidden agent from the
	// assignments and the order, but keeps the section.
	visible := VisibleLayout(stored, hiddenAgents("agent-2"))
	if len(visible.Sections) != 1 || visible.Sections[0].ID != sectionID {
		t.Fatalf("visible sections %+v, want the Work section", visible.Sections)
	}
	if len(visible.AgentAssignments) != 1 || visible.AgentAssignments["agent-1"] != sectionID {
		t.Fatalf("visible assignments %v, want only agent-1", visible.AgentAssignments)
	}
	if len(visible.AgentOrder) != 1 || visible.AgentOrder[0] != "agent-1" {
		t.Fatalf("visible agentOrder %v, want [agent-1]", visible.AgentOrder)
	}
	if visible.Revision != stored.Revision {
		t.Fatalf("visible revision %d, want %d", visible.Revision, stored.Revision)
	}

	// Unhiding restores the agent, and the stored layout was never
	// touched by the filter.
	if unhidden := VisibleLayout(stored, nil); len(unhidden.AgentAssignments) != 2 || len(unhidden.AgentOrder) != 2 {
		t.Fatalf("unhidden layout %+v, want both agents back", unhidden)
	}
	if after := svc.Layout.Layout(); len(after.AgentAssignments) != 2 || len(after.AgentOrder) != 2 {
		t.Fatalf("stored layout after filter %+v, want both agents", after)
	}
	// The visible snapshot still decodes: the section order is
	// untouched and the assignments point at known sections.
	if err := DecodeSidebarLayout(visible); err != nil {
		t.Fatalf("visible layout does not decode: %v", err)
	}
}

func TestPinsGetVisibleFiltersHiddenAgents(t *testing.T) {
	pins, err := LoadPins(t.TempDir())
	if err != nil {
		t.Fatalf("LoadPins: %v", err)
	}
	items := []SidebarPin{
		{Kind: SidebarPinAgent, ID: "a1"},
		{Kind: SidebarPinAgent, ID: "a2"},
		{Kind: SidebarPinChannel, ID: "c1"},
	}
	folderItems := []SidebarPin{{Kind: SidebarPinAgent, ID: "a2"}}
	if _, err := pins.Set("member-1", items, folderItems, testNow); err != nil {
		t.Fatalf("Set: %v", err)
	}

	visible := pins.GetVisible("member-1", hiddenAgents("a2"))
	if len(visible.Items) != 2 || visible.Items[0].ID != "a1" || visible.Items[1].ID != "c1" {
		t.Fatalf("visible items %+v, want [a1 c1]", visible.Items)
	}
	if len(visible.FolderItems) != 0 {
		t.Fatalf("visible folderItems %+v, want empty", visible.FolderItems)
	}
	if visible.UpdatedAt == nil || *visible.UpdatedAt != testNow {
		t.Fatalf("visible updatedAt %v, want %s", visible.UpdatedAt, testNow)
	}
	// The stored snapshot is untouched by the read.
	if stored := pins.Get("member-1"); len(stored.Items) != 3 || len(stored.FolderItems) != 1 {
		t.Fatalf("stored pins %+v, want all pins", stored)
	}
	// No predicate hides nothing.
	if all := pins.GetVisible("member-1", nil); len(all.Items) != 3 {
		t.Fatalf("unfiltered visible items %+v, want all 3", all.Items)
	}
}

func TestPinsSetVisiblePreservesHiddenPins(t *testing.T) {
	pins, err := LoadPins(t.TempDir())
	if err != nil {
		t.Fatalf("LoadPins: %v", err)
	}
	hidden := hiddenAgents("a2")
	// A fresh pin for a hidden agent never reaches the store.
	if _, err := pins.SetVisible("member-1",
		[]SidebarPin{{Kind: SidebarPinAgent, ID: "a1"}, {Kind: SidebarPinAgent, ID: "a2"}},
		nil, hidden, testNow); err != nil {
		t.Fatalf("SetVisible: %v", err)
	}
	if stored := pins.Get("member-1"); len(stored.Items) != 1 || stored.Items[0].ID != "a1" {
		t.Fatalf("stored items %+v, want only [a1]", stored.Items)
	}

	// Pin the agent while visible, then hide it: the stored pin
	// survives, the visible snapshot drops it.
	if _, err := pins.SetVisible("member-1",
		[]SidebarPin{{Kind: SidebarPinAgent, ID: "a1"}, {Kind: SidebarPinAgent, ID: "a2"}},
		[]SidebarPin{{Kind: SidebarPinAgent, ID: "a2"}},
		nil, testNow); err != nil {
		t.Fatalf("SetVisible visible: %v", err)
	}
	if _, err := pins.SetVisible("member-1",
		[]SidebarPin{{Kind: SidebarPinAgent, ID: "a1"}, {Kind: SidebarPinAgent, ID: "a3"}},
		nil, hidden, testNow); err != nil {
		t.Fatalf("SetVisible hidden: %v", err)
	}
	// folderItems nil keeps the stored folder items (Bun parity).
	if stored := pins.Get("member-1"); len(stored.Items) != 3 || stored.Items[2].ID != "a2" || len(stored.FolderItems) != 1 {
		t.Fatalf("stored pins %+v, want [a1 a3 a2] + folder [a2]", stored)
	}
	if visible := pins.GetVisible("member-1", hidden); len(visible.Items) != 2 || visible.Items[1].ID != "a3" || len(visible.FolderItems) != 0 {
		t.Fatalf("visible pins %+v, want [a1 a3] + no folders", visible)
	}
	// Unhiding restores the pin in the next snapshot.
	if visible := pins.GetVisible("member-1", nil); len(visible.Items) != 3 || len(visible.FolderItems) != 1 {
		t.Fatalf("unhidden pins %+v, want all pins back", visible)
	}
	// The stored pin survives a reload from disk. LoadPins takes the
	// userData dir, not the store file path.
	reloaded, err := LoadPins(filepath.Dir(pins.path))
	if err != nil {
		t.Fatalf("LoadPins reload: %v", err)
	}
	if stored := reloaded.Get("member-1"); len(stored.Items) != 3 {
		t.Fatalf("reloaded items %+v, want 3", stored.Items)
	}
}

func TestServiceHiddenLayoutAndPins(t *testing.T) {
	userData := t.TempDir()
	svc, warnings := LoadService(userData)
	if len(warnings) != 0 {
		t.Fatalf("load warnings: %v", warnings)
	}
	svc.AgentExists = func(string) bool { return true }
	svc.KnownAgentIDs = []string{"agent-1", "agent-2"}
	ctx := context.Background()

	dispatch := func(method, path string, body string) Result {
		return svc.Dispatch(ctx, method, path, json.RawMessage(body))
	}
	// Build a layout with both agents in one section, while both
	// are visible: a layout action naming a hidden agent 404s.
	res := dispatch("POST", "/v1/sidebar-folders/actions", `{"type":"create","name":"Work"}`)
	if res.Status != 200 {
		t.Fatalf("create section: %d %+v", res.Status, res.Body)
	}
	created, _ := res.Body.(SidebarLayout)
	if len(created.Sections) != 1 {
		t.Fatalf("created layout %+v, want one section", res.Body)
	}
	sectionID := created.Sections[0].ID
	for _, agentID := range []string{"agent-1", "agent-2"} {
		res = dispatch("POST", "/v1/sidebar-folders/actions", `{"type":"assign","agentId":"`+agentID+`","sectionId":"`+sectionID+`"}`)
		if res.Status != 200 {
			t.Fatalf("assign %s: %d %+v", agentID, res.Status, res.Body)
		}
		res = dispatch("POST", "/v1/sidebar-folders/actions", `{"type":"move-agent","agentId":"`+agentID+`","sectionId":"`+sectionID+`"}`)
		if res.Status != 200 {
			t.Fatalf("move-agent %s: %d %+v", agentID, res.Status, res.Body)
		}
	}

	// Hide agent-2: from here on the snapshots filter it out.
	svc.HiddenAgents = hiddenAgents("agent-2")

	// The GET snapshot drops the hidden agent from assignments and
	// order, but keeps the section.
	res = dispatch("GET", "/v1/sidebar-folders", "")
	if res.Status != 200 {
		t.Fatalf("layout read: %d %+v", res.Status, res.Body)
	}
	layout, _ := res.Body.(SidebarLayout)
	if len(layout.AgentAssignments) != 1 || layout.AgentAssignments["agent-1"] != sectionID {
		t.Fatalf("layout assignments %v, want only agent-1", layout.AgentAssignments)
	}
	if len(layout.AgentOrder) != 1 || layout.AgentOrder[0] != "agent-1" {
		t.Fatalf("layout agentOrder %v, want [agent-1]", layout.AgentOrder)
	}
	if len(layout.Sections) != 1 {
		t.Fatalf("layout sections %+v, want the Work section", layout.Sections)
	}

	// A layout action naming a hidden agent answers 404
	// agent_not_found; the same action for a visible agent works.
	res = dispatch("POST", "/v1/sidebar-folders/actions", `{"type":"assign","agentId":"agent-2","sectionId":"`+sectionID+`"}`)
	if res.Status != 404 || errorCode(res) != "agent_not_found" {
		t.Fatalf("assign hidden: %d %+v, want 404 agent_not_found", res.Status, res.Body)
	}
	res = dispatch("POST", "/v1/sidebar-folders/actions", `{"type":"assign","agentId":"agent-1","sectionId":"`+sectionID+`"}`)
	if res.Status != 200 {
		t.Fatalf("assign visible: %d %+v", res.Status, res.Body)
	}

	// Pins: a fresh pin for the hidden agent is dropped on set, and
	// the read snapshot never shows it.
	res = svc.DispatchMember(ctx, "POST", "/v1/sidebar-pins/set", "member-1",
		json.RawMessage(`{"items":[{"kind":"agent","id":"agent-1"},{"kind":"agent","id":"agent-2"},{"kind":"channel","id":"c1"}]}`))
	if res.Status != 200 {
		t.Fatalf("pins set: %d %+v", res.Status, res.Body)
	}
	pinsBody, _ := res.Body.(SidebarPinsSnapshot)
	if len(pinsBody.Items) != 2 || pinsBody.Items[1].ID != "c1" {
		t.Fatalf("pins set body %+v, want [agent-1 c1]", pinsBody.Items)
	}
	res = svc.DispatchMember(ctx, "POST", "/v1/sidebar-pins", "member-1", nil)
	if res.Status != 200 {
		t.Fatalf("pins read: %d %+v", res.Status, res.Body)
	}
	readBody, _ := res.Body.(SidebarPinsSnapshot)
	if len(readBody.Items) != 2 {
		t.Fatalf("pins read %+v, want 2 items", readBody.Items)
	}
}

// errorCode extracts the error code from a dispatched error Result.
func errorCode(res Result) string {
	body, _ := res.Body.(map[string]any)
	errBody, _ := body["error"].(map[string]any)
	code, _ := errBody["code"].(string)
	return code
}

func TestVisibleLibraryFoldersFiltersHiddenAgents(t *testing.T) {
	stored := LibraryFoldersSnapshot{
		Revision: 3,
		Folders: []LibraryFolder{
			{ID: "f1", AgentID: "agent-1", Name: "Docs"},
			{ID: "f2", AgentID: "agent-2", Name: "Notes"},
			{ID: "f3", AgentID: "agent-2", Name: "Sub", ParentID: "f2"},
		},
		Placement: map[string]string{"file-1": "f1", "file-2": "f2", "file-3": "f3"},
	}

	// The visible snapshot drops the hidden agent's folders (and the
	// nested one) plus their placements, but keeps the revision.
	visible := VisibleLibraryFolders(stored, hiddenAgents("agent-2"))
	if visible.Revision != 3 {
		t.Fatalf("visible revision %d, want 3", visible.Revision)
	}
	if len(visible.Folders) != 1 || visible.Folders[0].ID != "f1" {
		t.Fatalf("visible folders %+v, want only [f1]", visible.Folders)
	}
	if len(visible.Placement) != 1 || visible.Placement["file-1"] != "f1" {
		t.Fatalf("visible placement %v, want only file-1 -> f1", visible.Placement)
	}
	// The filtered snapshot still decodes.
	if err := DecodeLibraryFoldersSnapshot(visible); err != nil {
		t.Fatalf("visible snapshot does not decode: %v", err)
	}

	// Unhiding restores the folders, and the stored snapshot was
	// never touched by the filter.
	if unhidden := VisibleLibraryFolders(stored, nil); len(unhidden.Folders) != 3 || len(unhidden.Placement) != 3 {
		t.Fatalf("unhidden snapshot %+v, want all folders back", unhidden)
	}
	if len(stored.Folders) != 3 || len(stored.Placement) != 3 {
		t.Fatalf("stored snapshot %+v, want all folders", stored)
	}
}

func TestServiceHiddenLibraryFolders(t *testing.T) {
	userData := t.TempDir()
	svc, warnings := LoadService(userData)
	if len(warnings) != 0 {
		t.Fatalf("load warnings: %v", warnings)
	}
	svc.AgentExists = func(string) bool { return true }
	svc.FileAgent = func(id string) (string, bool) {
		switch id {
		case "file-1":
			return "agent-1", true
		case "file-2":
			return "agent-2", true
		}
		return "", false
	}
	ctx := context.Background()

	dispatch := func(method, path string, body string) Result {
		return svc.Dispatch(ctx, method, path, json.RawMessage(body))
	}
	// Build one folder per agent, each with one placed file, while
	// both agents are visible.
	for _, setup := range []struct{ id, agent, file string }{
		{"f1", "agent-1", "file-1"},
		{"f2", "agent-2", "file-2"},
	} {
		res := dispatch("POST", "/v1/library-folders/actions",
			`{"type":"create","id":"`+setup.id+`","agentId":"`+setup.agent+`","name":"Docs"}`)
		if res.Status != 200 {
			t.Fatalf("create %s: %d %+v", setup.id, res.Status, res.Body)
		}
		res = dispatch("POST", "/v1/library-folders/actions",
			`{"type":"place","folderId":"`+setup.id+`","fileIds":["`+setup.file+`"]}`)
		if res.Status != 200 {
			t.Fatalf("place %s: %d %+v", setup.file, res.Status, res.Body)
		}
	}

	// Hide agent-2: from here on the snapshots filter it out.
	svc.HiddenAgents = hiddenAgents("agent-2")

	// The GET snapshot drops the hidden agent's folder and its
	// placement, but keeps the revision and the visible folder.
	res := dispatch("GET", "/v1/library-folders", "")
	if res.Status != 200 {
		t.Fatalf("library read: %d %+v", res.Status, res.Body)
	}
	read, _ := res.Body.(LibraryFoldersSnapshot)
	if len(read.Folders) != 1 || read.Folders[0].ID != "f1" {
		t.Fatalf("read folders %+v, want only [f1]", read.Folders)
	}
	if len(read.Placement) != 1 || read.Placement["file-1"] != "f1" {
		t.Fatalf("read placement %v, want only file-1 -> f1", read.Placement)
	}
	if read.Revision != 4 {
		t.Fatalf("read revision %d, want 4", read.Revision)
	}

	// Every action naming the hidden agent answers 404
	// agent_not_found: create for it, rename/delete/move of its
	// folder, placing its file elsewhere, placing a file into its
	// folder, unfiling its file, and restoring one of its folders.
	hiddenActions := []string{
		`{"type":"create","id":"f9","agentId":"agent-2","name":"New"}`,
		`{"type":"rename","folderId":"f2","name":"Renamed"}`,
		`{"type":"delete","folderId":"f2"}`,
		`{"type":"move","folderId":"f2"}`,
		`{"type":"place","folderId":"f1","fileIds":["file-2"]}`,
		`{"type":"place","folderId":"f2","fileIds":["file-1"]}`,
		`{"type":"place","fileIds":["file-2"]}`,
		`{"type":"restore","folders":[{"index":0,"folder":{"id":"f9","agentId":"agent-2","name":"Back"}}]}`,
	}
	for i, body := range hiddenActions {
		res := dispatch("POST", "/v1/library-folders/actions", body)
		if res.Status != 404 || errorCode(res) != "agent_not_found" {
			t.Fatalf("hidden action %d: %d %+v, want 404 agent_not_found", i, res.Status, res.Body)
		}
	}

	// The same actions for the visible agent work, and the change
	// path answers the visible snapshot (the hidden folder stays
	// out of the response).
	res = dispatch("POST", "/v1/library-folders/actions", `{"type":"rename","folderId":"f1","name":"Docs 2"}`)
	if res.Status != 200 {
		t.Fatalf("rename visible: %d %+v", res.Status, res.Body)
	}
	after, _ := res.Body.(LibraryFoldersSnapshot)
	if len(after.Folders) != 1 || after.Folders[0].ID != "f1" || after.Folders[0].Name != "Docs 2" {
		t.Fatalf("rename response %+v, want only f1 renamed", after.Folders)
	}
	res = dispatch("POST", "/v1/library-folders/actions",
		`{"type":"restore","folders":[{"index":1,"folder":{"id":"f3","agentId":"agent-1","name":"Back"}}]}`)
	if res.Status != 200 {
		t.Fatalf("restore visible: %d %+v", res.Status, res.Body)
	}

	// The stored snapshot was never touched by the filter or by the
	// refused actions: the hidden folder and its placement are
	// still there.
	stored := svc.Library.Snapshot()
	if len(stored.Folders) != 3 {
		t.Fatalf("stored folders %+v, want [f1 f2 f3]", stored.Folders)
	}
	if stored.Placement["file-2"] != "f2" {
		t.Fatalf("stored placement %v, want file-2 -> f2", stored.Placement)
	}

	// Unhiding restores the folder in the next snapshot.
	svc.HiddenAgents = nil
	res = dispatch("GET", "/v1/library-folders", "")
	if res.Status != 200 {
		t.Fatalf("library read after unhide: %d %+v", res.Status, res.Body)
	}
	read, _ = res.Body.(LibraryFoldersSnapshot)
	if len(read.Folders) != 3 || len(read.Placement) != 2 {
		t.Fatalf("read after unhide %+v, want all folders back", read)
	}
}
