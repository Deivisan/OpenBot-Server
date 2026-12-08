package extrascheck

import (
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

// NOTE on the draft extras package (2026-12-08): two action fields are
// declared as plain strings but used as *string in their apply code, so
// the package does not compile as drafted:
//   - SidebarLayoutAction.SectionID (string) vs the "assign" and
//     "move-agent" cases (folders.go:568-577, 590-602, 629, 639-642)
//   - LibraryFolderAction.FolderID (string) vs the "place" case
//     (folders.go:1200, 1209)
// Both should be *string (nil = unassign / unplace). This check
// deliberately does not exercise those two action types; it covers
// them through the working paths (create with FileIDs for placement)
// and flags the fix for the coordinator in the report.

func TestCheckSidebarLayoutEmpty(t *testing.T) {
	// A fresh service: the built-in sections are always there, in
	// order, with no custom sections.
	svc := newTestService(t)
	layout := asBody[extras.SidebarLayout](t, dispatchJSON(t, svc, "GET", "/v1/sidebar-folders", nil))
	if layout.Revision != 0 {
		t.Errorf("revision = %d, want 0", layout.Revision)
	}
	if len(layout.Order) != 2 || layout.Order[0] != extras.SidebarPeopleSectionID || layout.Order[1] != extras.SidebarUnassignedSectionID {
		t.Errorf("order = %v, want [people unassigned]", layout.Order)
	}
	if len(layout.Sections) != 0 {
		t.Errorf("sections = %+v, want none", layout.Sections)
	}
	if layout.AgentAssignments == nil || layout.AgentOrder == nil {
		t.Errorf("assignments/order are nil, want empty maps/lists")
	}
}

func createSection(t *testing.T, svc *extras.Service, name string) extras.SidebarLayout {
	t.Helper()
	layout := asBody[extras.SidebarLayout](t, dispatchJSON(t, svc, "POST", "/v1/sidebar-folders/actions",
		extras.SidebarLayoutAction{Type: "create", Name: name}))
	return layout
}

func findSection(t *testing.T, layout extras.SidebarLayout, name string) extras.SidebarSection {
	t.Helper()
	for _, s := range layout.Sections {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("section %q not found in %+v", name, layout.Sections)
	return extras.SidebarSection{}
}

func TestCheckSidebarLayoutRoundTrip(t *testing.T) {
	svc := newTestService(t)

	// Create two folders.
	layout := createSection(t, svc, "Work")
	work := findSection(t, layout, "Work")
	if work.ID == "" {
		t.Fatalf("created section has no id: %+v", work)
	}
	if layout.Revision != 1 {
		t.Errorf("revision after create = %d, want 1", layout.Revision)
	}
	layout = createSection(t, svc, "Personal")
	personal := findSection(t, layout, "Personal")

	// Rename.
	layout = asBody[extras.SidebarLayout](t, dispatchJSON(t, svc, "POST", "/v1/sidebar-folders/actions",
		extras.SidebarLayoutAction{Type: "rename", SectionID: work.ID, Name: "Work 2"}))
	if findSection(t, layout, "Work 2").ID != work.ID {
		t.Errorf("rename did not keep the id: %+v", layout.Sections)
	}

	// Move Personal up one step: it lands before Work 2.
	layout = asBody[extras.SidebarLayout](t, dispatchJSON(t, svc, "POST", "/v1/sidebar-folders/actions",
		extras.SidebarLayoutAction{Type: "move", SectionID: personal.ID, Direction: "up"}))
	idx := func(id string) int {
		for i, x := range layout.Order {
			if x == id {
				return i
			}
		}
		return -1
	}
	if idx(personal.ID) < 0 || idx(work.ID) < 0 || idx(personal.ID) > idx(work.ID) {
		t.Errorf("after move order = %v, want Personal before Work 2", layout.Order)
	}

	// Nest Work 2 under Personal, then un-nest it.
	parent := personal.ID
	layout = asBody[extras.SidebarLayout](t, dispatchJSON(t, svc, "POST", "/v1/sidebar-folders/actions",
		extras.SidebarLayoutAction{Type: "nest", SectionID: work.ID, ParentID: &parent}))
	if findSection(t, layout, "Work 2").ParentID != personal.ID {
		t.Errorf("after nest = %+v, want Work 2 parented to Personal", layout.Sections)
	}
	layout = asBody[extras.SidebarLayout](t, dispatchJSON(t, svc, "POST", "/v1/sidebar-folders/actions",
		extras.SidebarLayoutAction{Type: "nest", SectionID: work.ID}))
	if findSection(t, layout, "Work 2").ParentID != "" {
		t.Errorf("after un-nest = %+v, want no parent", layout.Sections)
	}

	// Delete Work 2; Personal stays.
	layout = asBody[extras.SidebarLayout](t, dispatchJSON(t, svc, "POST", "/v1/sidebar-folders/actions",
		extras.SidebarLayoutAction{Type: "delete", SectionID: work.ID}))
	if len(layout.Sections) != 1 || layout.Sections[0].ID != personal.ID {
		t.Errorf("after delete = %+v, want only Personal", layout.Sections)
	}
	for _, id := range layout.Order {
		if id == work.ID {
			t.Errorf("order still contains the deleted section: %v", layout.Order)
		}
	}

	// Persistence across reloads.
	dir := t.TempDir()
	svc2, warnings := extras.LoadService(dir)
	if len(warnings) != 0 {
		t.Fatalf("LoadService warnings: %v", warnings)
	}
	after, err := svc2.Layout.Mutate(extras.SidebarLayoutAction{Type: "create", Name: "Kept"}, func(string) bool { return false }, nil)
	if err != nil {
		t.Fatalf("Layout.Mutate: %v", err)
	}
	svc3, warnings := extras.LoadService(dir)
	if len(warnings) != 0 {
		t.Fatalf("reload warnings: %v", warnings)
	}
	if got := svc3.Layout.Layout(); len(got.Sections) != 1 || got.Sections[0].Name != "Kept" {
		t.Errorf("reloaded layout = %+v, want the Kept section (have %+v)", got, after)
	}
}

func TestCheckSidebarLayoutRefusals(t *testing.T) {
	svc := newTestService(t)

	// An empty name is refused; a duplicate name is refused.
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/sidebar-folders/actions",
		extras.SidebarLayoutAction{Type: "create", Name: "   "}), "invalid_request", 400)
	createSection(t, svc, "Work")
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/sidebar-folders/actions",
		extras.SidebarLayoutAction{Type: "create", Name: "Work"}), "invalid_request", 400)
	// Renaming/deleting an unknown section is refused.
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/sidebar-folders/actions",
		extras.SidebarLayoutAction{Type: "rename", SectionID: "no-such-section", Name: "X"}), "invalid_request", 400)
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/sidebar-folders/actions",
		extras.SidebarLayoutAction{Type: "delete", SectionID: "no-such-section"}), "invalid_request", 400)
	// A built-in section cannot be renamed or deleted.
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/sidebar-folders/actions",
		extras.SidebarLayoutAction{Type: "rename", SectionID: extras.SidebarPeopleSectionID, Name: "X"}), "invalid_request", 400)
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/sidebar-folders/actions",
		extras.SidebarLayoutAction{Type: "delete", SectionID: extras.SidebarPeopleSectionID}), "invalid_request", 400)
	// An unknown action type is refused, never a 500.
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/sidebar-folders/actions",
		extras.SidebarLayoutAction{Type: "explode"}), "invalid_request", 400)
}

func TestCheckSidebarLayoutDecode(t *testing.T) {
	if err := extras.DecodeSidebarLayout(extras.EmptySidebarLayout); err != nil {
		t.Errorf("DecodeSidebarLayout(empty) = %v, want nil", err)
	}
	dup := extras.SidebarLayout{
		Revision:         1,
		Sections:         []extras.SidebarSection{{ID: "s1", Name: "A"}, {ID: "s1", Name: "B"}},
		Order:            []string{"people", "unassigned", "s1"},
		AgentAssignments: map[string]string{},
		AgentOrder:       []string{},
	}
	if err := extras.DecodeSidebarLayout(dup); err == nil {
		t.Errorf("DecodeSidebarLayout(duplicate id) = nil, want an error")
	}
	badName := extras.SidebarLayout{
		Revision:         1,
		Sections:         []extras.SidebarSection{{ID: "s1", Name: ""}},
		Order:            []string{"people", "unassigned", "s1"},
		AgentAssignments: map[string]string{},
		AgentOrder:       []string{},
	}
	if err := extras.DecodeSidebarLayout(badName); err == nil {
		t.Errorf("DecodeSidebarLayout(empty name) = nil, want an error")
	}
}

func libraryCtx() extras.LibraryFolderContext {
	return extras.LibraryFolderContext{
		AgentExists: func(agentID string) bool { return agentID == "agent-1" },
		FileAgent: func(fileID string) (string, bool) {
			if fileID == "file-1" {
				return "agent-1", true
			}
			return "", false
		},
	}
}

func TestCheckLibraryFoldersEmpty(t *testing.T) {
	svc := newTestService(t)
	snap := asBody[extras.LibraryFoldersSnapshot](t, dispatchJSON(t, svc, "GET", "/v1/library-folders", nil))
	if snap.Revision != 0 || len(snap.Folders) != 0 {
		t.Errorf("snapshot = %+v, want revision 0 with no folders", snap)
	}
	if snap.Placement == nil {
		t.Errorf("placement is nil, want an empty map")
	}
}

func TestCheckLibraryFoldersRoundTrip(t *testing.T) {
	svc := newTestService(t)
	svc.AgentExists = func(agentID string) bool { return agentID == "agent-1" }
	svc.FileAgent = func(fileID string) (string, bool) {
		if fileID == "file-1" {
			return "agent-1", true
		}
		return "", false
	}

	// Create a folder, placing a known file in it at creation time.
	snap := asBody[extras.LibraryFoldersSnapshot](t, dispatchJSON(t, svc, "POST", "/v1/library-folders/actions",
		extras.LibraryFolderAction{Type: "create", ID: "folder-1", AgentID: "agent-1", Name: "Docs", FileIDs: []string{"file-1"}}))
	if len(snap.Folders) != 1 || snap.Folders[0].Name != "Docs" {
		t.Fatalf("after create = %+v, want the Docs folder", snap)
	}
	if snap.Placement["file-1"] != "folder-1" {
		t.Errorf("placement = %v, want file-1 in folder-1", snap.Placement)
	}

	// Rename it.
	snap = asBody[extras.LibraryFoldersSnapshot](t, dispatchJSON(t, svc, "POST", "/v1/library-folders/actions",
		extras.LibraryFolderAction{Type: "rename", FolderID: "folder-1", Name: "Manuals"}))
	if snap.Folders[0].Name != "Manuals" {
		t.Errorf("after rename = %+v, want Manuals", snap)
	}

	// A second folder, then move it before the first.
	snap = asBody[extras.LibraryFoldersSnapshot](t, dispatchJSON(t, svc, "POST", "/v1/library-folders/actions",
		extras.LibraryFolderAction{Type: "create", ID: "folder-2", AgentID: "agent-1", Name: "Other"}))
	if len(snap.Folders) != 2 {
		t.Fatalf("after second create = %+v, want 2 folders", snap)
	}
	snap = asBody[extras.LibraryFoldersSnapshot](t, dispatchJSON(t, svc, "POST", "/v1/library-folders/actions",
		extras.LibraryFolderAction{Type: "move", FolderID: "folder-2", BeforeFolderID: strPtr("folder-1")}))
	if snap.Folders[0].ID != "folder-2" || snap.Folders[1].ID != "folder-1" {
		t.Errorf("after move = %+v, want folder-2 first", snap.Folders)
	}

	// Delete the first folder: its placement goes with it.
	snap = asBody[extras.LibraryFoldersSnapshot](t, dispatchJSON(t, svc, "POST", "/v1/library-folders/actions",
		extras.LibraryFolderAction{Type: "delete", FolderID: "folder-1"}))
	if len(snap.Folders) != 1 || snap.Folders[0].ID != "folder-2" {
		t.Errorf("after delete = %+v, want only folder-2", snap)
	}
	if _, placed := snap.Placement["file-1"]; placed {
		t.Errorf("placement = %v, want file-1 gone with its folder", snap.Placement)
	}
}

func TestCheckLibraryFoldersRefusals(t *testing.T) {
	svc := newTestService(t)
	svc.AgentExists = func(agentID string) bool { return agentID == "agent-1" }
	svc.FileAgent = func(fileID string) (string, bool) {
		if fileID == "file-1" {
			return "agent-1", true
		}
		return "", false
	}
	ctx := libraryCtx()

	// Unknown agent.
	if _, err := extras.ApplyLibraryFolderAction(extras.EmptyLibraryFolders,
		extras.LibraryFolderAction{Type: "create", ID: "f1", AgentID: "ghost", Name: "X"}, ctx); err == nil {
		t.Errorf("create for an unknown agent succeeded, want unknown-agent")
	} else if refusalReason(t, err) != "unknown-agent" {
		t.Errorf("refusal = %q, want unknown-agent", refusalReason(t, err))
	}
	// Taken id.
	snap, err := extras.ApplyLibraryFolderAction(extras.EmptyLibraryFolders,
		extras.LibraryFolderAction{Type: "create", ID: "f1", AgentID: "agent-1", Name: "X"}, ctx)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := extras.ApplyLibraryFolderAction(snap,
		extras.LibraryFolderAction{Type: "create", ID: "f1", AgentID: "agent-1", Name: "Y"}, ctx); err == nil {
		t.Errorf("create with a taken id succeeded, want taken-id")
	} else if refusalReason(t, err) != "taken-id" {
		t.Errorf("refusal = %q, want taken-id", refusalReason(t, err))
	}
	// Placing an unknown file is an honest refusal, never a 500.
	if _, err := extras.ApplyLibraryFolderAction(extras.EmptyLibraryFolders,
		extras.LibraryFolderAction{Type: "create", ID: "f1", AgentID: "agent-1", Name: "X", FileIDs: []string{"ghost-file"}}, ctx); err == nil {
		t.Errorf("placing an unknown file succeeded, want unknown-file")
	} else if refusalReason(t, err) != "unknown-file" {
		t.Errorf("refusal = %q, want unknown-file", refusalReason(t, err))
	}
	// The same refusal through the route renders as library_folder_refused/400.
	res := dispatchJSON(t, svc, "POST", "/v1/library-folders/actions",
		extras.LibraryFolderAction{Type: "create", ID: "f1", AgentID: "agent-1", Name: "X", FileIDs: []string{"ghost-file"}})
	checkError(t, res, "library_folder_refused", 400)
	// Unknown folder on rename/delete.
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/library-folders/actions",
		extras.LibraryFolderAction{Type: "rename", FolderID: "nope", Name: "X"}), "library_folder_refused", 400)
	// A bad name is refused.
	if _, err := extras.ApplyLibraryFolderAction(extras.EmptyLibraryFolders,
		extras.LibraryFolderAction{Type: "create", ID: "f1", AgentID: "agent-1", Name: "   "}, ctx); err == nil {
		t.Errorf("empty folder name succeeded, want a refusal")
	}
}

func TestCheckLibraryFoldersRestore(t *testing.T) {
	ctx := libraryCtx()
	snap, err := extras.ApplyLibraryFolderAction(extras.EmptyLibraryFolders,
		extras.LibraryFolderAction{Type: "create", ID: "f1", AgentID: "agent-1", Name: "Docs"}, ctx)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	snap, err = extras.ApplyLibraryFolderAction(snap,
		extras.LibraryFolderAction{Type: "delete", FolderID: "f1"}, ctx)
	if err != nil || len(snap.Folders) != 0 {
		t.Fatalf("delete = (%+v, %v), want no folders", snap, err)
	}
	// Restore the removed folder at its old index.
	restored, err := extras.ApplyLibraryFolderAction(snap, extras.LibraryFolderAction{
		Type:    "restore",
		Folders: []extras.RemovedLibraryFolder{{Index: 0, Folder: extras.LibraryFolder{ID: "f1", AgentID: "agent-1", Name: "Docs"}}},
	}, ctx)
	if err != nil || len(restored.Folders) != 1 || restored.Folders[0].ID != "f1" {
		t.Errorf("restore = (%+v, %v), want folder f1 back", restored, err)
	}
	// RemoveAgentFolders drops an agent's folders.
	if got := extras.RemoveAgentFolders(restored, "agent-1"); len(got.Folders) != 0 {
		t.Errorf("RemoveAgentFolders = %+v, want none", got)
	}
}
