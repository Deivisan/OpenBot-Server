package extras

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testNow = "2026-12-08T20:00:00Z"

func strptr(s string) *string { return &s }

func intptr(n int) *int { return &n }

// ---------------------------------------------------------------------------
// Dashboard
// ---------------------------------------------------------------------------

const validLineChart = "type: line\nMonth,Sales\nJan,10\nFeb,20\n"
const validPieChart = "type: pie\nLabel,Value\nA,10\nB,20\n"

func TestChartValidation(t *testing.T) {
	valid := []string{
		validLineChart,
		validPieChart,
		"type: bar\nA,B\nx,1\ny,2\n",
		"type: gauge\nValue\n50\n",
		"type: radar\nLabel,A,B\nx,1,2\ny,3,4\nz,5,6\n",
		"type: scatter\nX,Y\n1,2\n3,4\n",
		"type: heatmap\nDate,Value\n2026-01-01,5\n2026-01-02,7\n",
		"type: gantt\nTask,Start,End\nA,2026-01-01,2026-01-05\n",
		"```chart\ntype: line\nA,B\nx,1\n```\n",
	}
	for i, source := range valid {
		if !ValidChartSource(source) {
			t.Errorf("valid chart %d rejected: %q", i, source)
		}
	}
	invalid := []string{
		"",                                          // empty
		"Month,Sales\nJan,10\n",                     // no type
		"type: nope\nA,B\nx,1\n",                    // unknown type
		"type: bar\nA,B\nx,1,2\ny,3\n",              // inconsistent widths
		"type: gauge\nValue\n50\n60\n",              // gauge needs exactly 1 row
		"type: radar\nLabel,A,B\nx,1,2\n",           // radar needs 3 rows
		"type: pie\nLabel,Value\nA,xx\n",            // number cell is not a number
		"type: heatmap\nDate,Value\nnot-a-date,5\n", // date cell is not a date
		"type: line\nA,B\n",                         // no data rows
	}
	for i, source := range invalid {
		if ValidChartSource(source) {
			t.Errorf("invalid chart %d accepted: %q", i, source)
		}
	}
}

func TestChartType(t *testing.T) {
	typ, ok := ChartType("```chart-bar\nA,B\nx,1\n")
	if !ok || typ != "bar" {
		t.Errorf("fence type: got %q %v, want bar true", typ, ok)
	}
	typ, ok = ChartType("type: Pie\nLabel,Value\nA,1\n")
	if !ok || typ != "pie" {
		t.Errorf("option type: got %q %v, want pie true", typ, ok)
	}
	if _, ok := ChartType("type: nope\nA,B\nx,1\n"); ok {
		t.Error("unknown type accepted")
	}
}

func TestUTF16Length(t *testing.T) {
	if utf16Len("Formatação") != 10 {
		t.Errorf("utf16Len(Formatação) = %d, want 10", utf16Len("Formatação"))
	}
	if utf16Len("a\U0001F600b") != 4 { // a + emoji (2 units) + b
		t.Errorf("utf16Len emoji = %d, want 4", utf16Len("a\U0001F600b"))
	}
	if truncateUTF16("Formatação", 5) != "Forma" {
		t.Errorf("truncateUTF16 = %q, want Forma", truncateUTF16("Formatação", 5))
	}
	// A title with accents at exactly 80 UTF-16 units (160 bytes) is
	// accepted: the wire limit is in UTF-16 units, not bytes.
	title := strings.Repeat("ç", 80)
	snap, err := ApplyDashboardChange(EmptyDashboard, DashboardChange{
		Type: "add",
		Card: DashboardCardDraft{
			ID: "c1", AgentID: "a1", Title: title,
			Body: DashboardCardBody{Kind: "text", Text: "x"},
		},
	}, testNow)
	if err != nil {
		t.Fatalf("accented title rejected: %v", err)
	}
	if snap.Cards[0].Title != title {
		t.Error("accented title changed")
	}
	// 81 units is refused.
	if _, err := ApplyDashboardChange(EmptyDashboard, DashboardChange{
		Type: "add",
		Card: DashboardCardDraft{
			ID: "c1", AgentID: "a1", Title: strings.Repeat("ç", 81),
			Body: DashboardCardBody{Kind: "text", Text: "x"},
		},
	}, testNow); err == nil {
		t.Error("81-unit title accepted")
	}
}

func TestDashboardAddUpdateMoveResizeRemove(t *testing.T) {
	snap := EmptyDashboard
	// Add a stat card (default size 1x1).
	next, err := ApplyDashboardChange(snap, DashboardChange{
		Type: "add",
		Card: DashboardCardDraft{
			ID: "c1", AgentID: "a1", Title: "Uptime",
			Body: DashboardCardBody{Kind: "stat", Value: "99%"},
		},
	}, testNow)
	if err != nil {
		t.Fatalf("add stat: %v", err)
	}
	if next.Revision != 1 || len(next.Cards) != 1 || next.Cards[0].Cols != 1 || next.Cards[0].Rows != 1 {
		t.Fatalf("add stat: unexpected snapshot %+v", next)
	}
	// Add a chart card (default size 2x2).
	next, err = ApplyDashboardChange(next, DashboardChange{
		Type: "add",
		Card: DashboardCardDraft{
			ID: "c2", AgentID: "a1", Title: "Sales",
			Body: DashboardCardBody{Kind: "chart", Source: validLineChart},
		},
	}, testNow)
	if err != nil {
		t.Fatalf("add chart: %v", err)
	}
	if next.Cards[1].Cols != 2 || next.Cards[1].Rows != 2 {
		t.Fatalf("add chart: size %dx%d, want 2x2", next.Cards[1].Cols, next.Cards[1].Rows)
	}
	// Duplicate id is refused.
	if _, err := ApplyDashboardChange(next, DashboardChange{
		Type: "add",
		Card: DashboardCardDraft{
			ID: "c1", AgentID: "a1", Title: "Dup",
			Body: DashboardCardBody{Kind: "text", Text: "x"},
		},
	}, testNow); err == nil {
		t.Error("duplicate id accepted")
	} else if r, ok := err.(*DashboardRefusal); !ok || r.Reason != RefusalTakenID {
		t.Errorf("duplicate id: got %v, want taken-id", err)
	}
	// Bad chart source is refused.
	if _, err := ApplyDashboardChange(next, DashboardChange{
		Type: "add",
		Card: DashboardCardDraft{
			ID: "c3", AgentID: "a1", Title: "Bad",
			Body: DashboardCardBody{Kind: "chart", Source: "no type here"},
		},
	}, testNow); err == nil {
		t.Error("bad chart accepted")
	} else if r, ok := err.(*DashboardRefusal); !ok || r.Reason != RefusalChart {
		t.Errorf("bad chart: got %v, want chart", err)
	}
	// Move c2 before c1.
	next, err = ApplyDashboardChange(next, DashboardChange{
		Type:   "move",
		Action: DashboardAction{Type: "move", CardID: "c2", BeforeCardID: strptr("c1")},
	}, testNow)
	if err != nil {
		t.Fatalf("move: %v", err)
	}
	if next.Cards[0].ID != "c2" || next.Cards[1].ID != "c1" {
		t.Fatalf("move: order %v", next.Cards)
	}
	// Move to the same place is a no-op (same revision).
	same, err := ApplyDashboardChange(next, DashboardChange{
		Type:   "move",
		Action: DashboardAction{Type: "move", CardID: "c2", BeforeCardID: strptr("c1")},
	}, testNow)
	if err != nil {
		t.Fatalf("move no-op: %v", err)
	}
	if same.Revision != next.Revision {
		t.Errorf("move no-op bumped revision %d -> %d", next.Revision, same.Revision)
	}
	// Resize the chart card to 2x3.
	next, err = ApplyDashboardChange(next, DashboardChange{
		Type:   "resize",
		Action: DashboardAction{Type: "resize", CardID: "c2", Cols: 2, Rows: 3},
	}, testNow)
	if err != nil {
		t.Fatalf("resize: %v", err)
	}
	if next.Cards[0].Cols != 2 || next.Cards[0].Rows != 3 {
		t.Fatalf("resize: size %dx%d", next.Cards[0].Cols, next.Cards[0].Rows)
	}
	// Remove c1.
	next, err = ApplyDashboardChange(next, DashboardChange{
		Type:   "remove",
		Action: DashboardAction{Type: "remove", CardID: "c1"},
	}, testNow)
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if len(next.Cards) != 1 || next.Cards[0].ID != "c2" {
		t.Fatalf("remove: %+v", next)
	}
	// Unknown card is refused.
	if _, err := ApplyDashboardChange(next, DashboardChange{
		Type:   "remove",
		Action: DashboardAction{Type: "remove", CardID: "nope"},
	}, testNow); err == nil {
		t.Error("unknown card removal accepted")
	} else if r, ok := err.(*DashboardRefusal); !ok || r.Reason != RefusalUnknownCard {
		t.Errorf("unknown card: got %v, want unknown-card", err)
	}
}

func TestDashboardCardLimit(t *testing.T) {
	snap := EmptyDashboard
	var err error
	for i := 0; i < DashboardMaxCards; i++ {
		snap, err = ApplyDashboardChange(snap, DashboardChange{
			Type: "add",
			Card: DashboardCardDraft{
				ID: fmt.Sprintf("c%d", i), AgentID: "a1", Title: "T",
				Body: DashboardCardBody{Kind: "text", Text: "x"},
			},
		}, testNow)
		if err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
	}
	if _, err := ApplyDashboardChange(snap, DashboardChange{
		Type: "add",
		Card: DashboardCardDraft{
			ID: "overflow", AgentID: "a1", Title: "T",
			Body: DashboardCardBody{Kind: "text", Text: "x"},
		},
	}, testNow); err == nil {
		t.Error("card limit not enforced")
	} else if r, ok := err.(*DashboardRefusal); !ok || r.Reason != RefusalCardLimit {
		t.Errorf("card limit: got %v, want card-limit", err)
	}
}

func TestDashboardSizeRefusal(t *testing.T) {
	snap := EmptyDashboard
	snap, err := ApplyDashboardChange(snap, DashboardChange{
		Type: "add",
		Card: DashboardCardDraft{
			ID: "pie", AgentID: "a1", Title: "Pie",
			Body: DashboardCardBody{Kind: "chart", Source: validPieChart},
		},
	}, testNow)
	if err != nil {
		t.Fatalf("add pie: %v", err)
	}
	// A pie needs at least 2x2.
	if _, err := ApplyDashboardChange(snap, DashboardChange{
		Type:   "resize",
		Action: DashboardAction{Type: "resize", CardID: "pie", Cols: 1, Rows: 1},
	}, testNow); err == nil {
		t.Error("pie resized to 1x1")
	} else if r, ok := err.(*DashboardRefusal); !ok || r.Reason != RefusalSize {
		t.Errorf("pie resize: got %v, want size", err)
	}
}

func TestSnapshotViewStripsCommand(t *testing.T) {
	snap := EmptyDashboard
	snap, err := ApplyDashboardChange(snap, DashboardChange{
		Type: "add",
		Card: DashboardCardDraft{
			ID: "c1", AgentID: "a1", Title: "T",
			Body:    DashboardCardBody{Kind: "text", Text: "x"},
			Refresh: &DashboardRefreshPlan{Command: "echo secret", EverySeconds: 60},
		},
	}, testNow)
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	view := SnapshotView(snap)
	if view.Cards[0].Refresh == nil || view.Cards[0].Refresh.Command != "" {
		t.Errorf("view leaks refresh command: %+v", view.Cards[0].Refresh)
	}
	if view.Cards[0].Refresh.EverySeconds != 60 {
		t.Errorf("view lost everySeconds: %+v", view.Cards[0].Refresh)
	}
}

func TestDashboardUpdateAndRefresh(t *testing.T) {
	snap := EmptyDashboard
	snap, err := ApplyDashboardChange(snap, DashboardChange{
		Type: "add",
		Card: DashboardCardDraft{
			ID: "c1", AgentID: "a1", Title: "T",
			Body:    DashboardCardBody{Kind: "stat", Value: "1"},
			Refresh: &DashboardRefreshPlan{Command: "echo 1", EverySeconds: 60},
		},
	}, testNow)
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	// Refresh with the same body is a no-op.
	same, err := ApplyDashboardChange(snap, DashboardChange{
		Type: "refreshed", CardID: "c1", Command: "echo 1",
		Body: DashboardCardBody{Kind: "stat", Value: "1"},
	}, testNow)
	if err != nil {
		t.Fatalf("refresh same: %v", err)
	}
	if same.Revision != snap.Revision {
		t.Error("refresh with identical body bumped revision")
	}
	// Refresh with a new body updates the card.
	next, err := ApplyDashboardChange(snap, DashboardChange{
		Type: "refreshed", CardID: "c1", Command: "echo 1",
		Body: DashboardCardBody{Kind: "stat", Value: "2"},
	}, testNow)
	if err != nil {
		t.Fatalf("refresh new: %v", err)
	}
	if next.Cards[0].Body.Value != "2" {
		t.Errorf("refresh did not update: %+v", next.Cards[0].Body)
	}
	// Refresh failure marks the card.
	next, err = ApplyDashboardChange(next, DashboardChange{
		Type: "refresh-failed", CardID: "c1", Command: "echo 1", Failure: RefreshFailureExit,
	}, testNow)
	if err != nil {
		t.Fatalf("refresh-failed: %v", err)
	}
	if next.Cards[0].Refresh == nil || next.Cards[0].Refresh.Failure != RefreshFailureExit {
		t.Errorf("refresh failure not recorded: %+v", next.Cards[0].Refresh)
	}
	// Update the title.
	title := "New title"
	next, err = ApplyDashboardChange(next, DashboardChange{
		Type:   "update",
		CardID: "c1",
		Patch:  DashboardCardPatch{Title: &title},
	}, testNow)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if next.Cards[0].Title != "New title" {
		t.Errorf("update title: %q", next.Cards[0].Title)
	}
}

// ---------------------------------------------------------------------------
// Sidebar pins
// ---------------------------------------------------------------------------

func TestPinsDecodeAndSet(t *testing.T) {
	now := testNow
	snap := EmptySidebarPins
	next, err := SetSidebarPins(snap, []SidebarPin{{Kind: SidebarPinAgent, ID: "a1"}}, nil, now)
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	if len(next.Items) != 1 || next.Items[0].ID != "a1" || next.UpdatedAt == nil || *next.UpdatedAt != now {
		t.Fatalf("set: %+v", next)
	}
	// Bad kind.
	if err := DecodeSidebarPins(SidebarPinsSnapshot{
		Items: []SidebarPin{{Kind: "bogus", ID: "a1"}},
	}); err == nil {
		t.Error("bad pin kind accepted")
	}
	// Empty updatedAt string is invalid.
	if err := DecodeSidebarPins(SidebarPinsSnapshot{
		Items:     []SidebarPin{{Kind: SidebarPinAgent, ID: "a1"}},
		UpdatedAt: strptr(""),
	}); err == nil {
		t.Error("empty updatedAt accepted")
	}
	// Null updatedAt is fine.
	if err := DecodeSidebarPins(SidebarPinsSnapshot{
		Items: []SidebarPin{{Kind: SidebarPinChannel, ID: "c1"}},
	}); err != nil {
		t.Errorf("null updatedAt rejected: %v", err)
	}
	// Too many pins.
	many := make([]SidebarPin, SidebarPinsMax+1)
	for i := range many {
		many[i] = SidebarPin{Kind: SidebarPinAgent, ID: fmt.Sprintf("a%d", i)}
	}
	if err := DecodeSidebarPins(SidebarPinsSnapshot{Items: many}); err == nil {
		t.Error("too many pins accepted")
	}
}

// ---------------------------------------------------------------------------
// Sidebar layout
// ---------------------------------------------------------------------------

func testAgentExists(id string) bool {
	return id == "agent-1" || id == "agent-2"
}

func TestSidebarLayoutActions(t *testing.T) {
	layout := EmptySidebarLayout
	// Create a section.
	next, err := ApplySidebarLayoutAction(layout, SidebarLayoutAction{Type: "create", Name: "Work"}, testAgentExists, []string{"agent-1", "agent-2"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(next.Sections) != 1 || next.Sections[0].Name != "Work" || next.Sections[0].ID == "" {
		t.Fatalf("create: %+v", next)
	}
	if len(next.Order) != 3 || next.Order[2] != next.Sections[0].ID {
		t.Fatalf("create order: %v", next.Order)
	}
	sectionID := next.Sections[0].ID
	// Duplicate name (case-insensitive) is refused.
	if _, err := ApplySidebarLayoutAction(next, SidebarLayoutAction{Type: "create", Name: "work"}, testAgentExists, nil); err == nil {
		t.Error("duplicate section name accepted")
	}
	// Rename.
	next, err = ApplySidebarLayoutAction(next, SidebarLayoutAction{Type: "rename", SectionID: sectionID, Name: "Personal"}, testAgentExists, nil)
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	if next.Sections[0].Name != "Personal" {
		t.Errorf("rename: %q", next.Sections[0].Name)
	}
	// Rename to the same name is a no-op.
	same, err := ApplySidebarLayoutAction(next, SidebarLayoutAction{Type: "rename", SectionID: sectionID, Name: "Personal"}, testAgentExists, nil)
	if err != nil {
		t.Fatalf("rename no-op: %v", err)
	}
	if same.Revision != next.Revision {
		t.Error("rename to same name bumped revision")
	}
	// Assign an agent.
	next, err = ApplySidebarLayoutAction(next, SidebarLayoutAction{Type: "assign", AgentID: "agent-1", SectionID: &sectionID}, testAgentExists, nil)
	if err != nil {
		t.Fatalf("assign: %v", err)
	}
	if next.AgentAssignments["agent-1"] != sectionID {
		t.Errorf("assign: %v", next.AgentAssignments)
	}
	// Assign an unknown agent is refused.
	if _, err := ApplySidebarLayoutAction(next, SidebarLayoutAction{Type: "assign", AgentID: "ghost", SectionID: &sectionID}, testAgentExists, nil); err == nil {
		t.Error("unknown agent assignment accepted")
	}
	// Move the section up (from last to middle).
	next, err = ApplySidebarLayoutAction(next, SidebarLayoutAction{Type: "move", SectionID: sectionID, Direction: "up"}, testAgentExists, nil)
	if err != nil {
		t.Fatalf("move: %v", err)
	}
	if next.Order[1] != sectionID {
		t.Errorf("move up: order %v", next.Order)
	}
	// Delete the section: the agent becomes unassigned.
	next, err = ApplySidebarLayoutAction(next, SidebarLayoutAction{Type: "delete", SectionID: sectionID}, testAgentExists, nil)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if len(next.Sections) != 0 || len(next.AgentAssignments) != 0 {
		t.Errorf("delete: %+v", next)
	}
	// The built-in sections cannot be renamed (they are not custom).
	if _, err := ApplySidebarLayoutAction(next, SidebarLayoutAction{Type: "rename", SectionID: "people", Name: "P"}, testAgentExists, nil); err == nil {
		t.Error("built-in section rename accepted")
	}
}

func TestSidebarLayoutNestDepth(t *testing.T) {
	layout := EmptySidebarLayout
	var err error
	ids := []string{}
	for _, name := range []string{"A", "B", "C"} {
		parent := (*string)(nil)
		if len(ids) > 0 {
			parent = &ids[len(ids)-1]
		}
		layout, err = ApplySidebarLayoutAction(layout, SidebarLayoutAction{Type: "create", Name: name, ParentID: parent}, testAgentExists, nil)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		ids = append(ids, layout.Sections[len(layout.Sections)-1].ID)
	}
	// A is depth 0, B depth 1, C depth 2. A fourth level (depth 3) is
	// refused: folderDepth(parent)+1 >= 3.
	if _, err := ApplySidebarLayoutAction(layout, SidebarLayoutAction{Type: "create", Name: "D", ParentID: &ids[2]}, testAgentExists, nil); err == nil {
		t.Error("fourth nesting level accepted")
	}
	// Nesting A under C (a cycle) is refused.
	if _, err := ApplySidebarLayoutAction(layout, SidebarLayoutAction{Type: "nest", SectionID: ids[0], ParentID: &ids[2]}, testAgentExists, nil); err == nil {
		t.Error("cyclic nest accepted")
	}
}

// ---------------------------------------------------------------------------
// Library folders
// ---------------------------------------------------------------------------

func testLibraryCtx() LibraryFolderContext {
	return LibraryFolderContext{
		AgentExists: func(id string) bool { return id == "agent-1" || id == "agent-2" },
		FileAgent: func(id string) (string, bool) {
			switch id {
			case "file-1":
				return "agent-1", true
			case "file-2":
				return "agent-2", true
			default:
				return "", false
			}
		},
	}
}

func TestLibraryFoldersActions(t *testing.T) {
	ctx := testLibraryCtx()
	snap := EmptyLibraryFolders
	// Create a folder.
	next, err := ApplyLibraryFolderAction(snap, LibraryFolderAction{
		Type: "create", ID: "f1", AgentID: "agent-1", Name: "Docs",
	}, ctx)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(next.Folders) != 1 || next.Folders[0].Name != "Docs" {
		t.Fatalf("create: %+v", next)
	}
	// Duplicate id is refused.
	if _, err := ApplyLibraryFolderAction(next, LibraryFolderAction{
		Type: "create", ID: "f1", AgentID: "agent-1", Name: "Other",
	}, ctx); err == nil {
		t.Error("duplicate folder id accepted")
	} else if r, ok := err.(*LibraryFolderRefusal); !ok || r.Reason != LibraryRefusalTakenID {
		t.Errorf("duplicate id: got %v, want taken-id", err)
	}
	// Place a file of the same agent.
	next, err = ApplyLibraryFolderAction(next, LibraryFolderAction{
		Type: "place", FileIDs: []string{"file-1"}, FolderID: strptr("f1"),
	}, ctx)
	if err != nil {
		t.Fatalf("place: %v", err)
	}
	if next.Placement["file-1"] != "f1" {
		t.Errorf("place: %v", next.Placement)
	}
	// Place a file of another agent is refused.
	if _, err := ApplyLibraryFolderAction(next, LibraryFolderAction{
		Type: "place", FileIDs: []string{"file-2"}, FolderID: strptr("f1"),
	}, ctx); err == nil {
		t.Error("other-agent place accepted")
	} else if r, ok := err.(*LibraryFolderRefusal); !ok || r.Reason != LibraryRefusalOtherAgent {
		t.Errorf("other-agent place: got %v, want other-agent", err)
	}
	// Unknown file is refused.
	if _, err := ApplyLibraryFolderAction(next, LibraryFolderAction{
		Type: "place", FileIDs: []string{"ghost"}, FolderID: strptr("f1"),
	}, ctx); err == nil {
		t.Error("unknown file place accepted")
	} else if r, ok := err.(*LibraryFolderRefusal); !ok || r.Reason != LibraryRefusalUnknownFile {
		t.Errorf("unknown file: got %v, want unknown-file", err)
	}
	// Create a child, then delete the parent (branch goes with it).
	next, err = ApplyLibraryFolderAction(next, LibraryFolderAction{
		Type: "create", ID: "f2", AgentID: "agent-1", Name: "Sub", ParentID: strptr("f1"),
	}, ctx)
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	next, err = ApplyLibraryFolderAction(next, LibraryFolderAction{
		Type: "delete", FolderID: "f1",
	}, ctx)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if len(next.Folders) != 0 || len(next.Placement) != 0 {
		t.Errorf("delete branch: %+v", next)
	}
}

func TestLibraryFoldersTooDeep(t *testing.T) {
	ctx := testLibraryCtx()
	snap := EmptyLibraryFolders
	parent := ""
	for i := 0; i < LibraryMaxLevels; i++ {
		action := LibraryFolderAction{Type: "create", ID: fmt.Sprintf("f%d", i), AgentID: "agent-1", Name: fmt.Sprintf("L%d", i)}
		if parent != "" {
			action.ParentID = &parent
		}
		var err error
		snap, err = ApplyLibraryFolderAction(snap, action, ctx)
		if err != nil {
			t.Fatalf("create level %d: %v", i, err)
		}
		parent = fmt.Sprintf("f%d", i)
	}
	// One more level is refused.
	if _, err := ApplyLibraryFolderAction(snap, LibraryFolderAction{
		Type: "create", ID: "too-deep", AgentID: "agent-1", Name: "X", ParentID: &parent,
	}, ctx); err == nil {
		t.Error("too-deep folder accepted")
	} else if r, ok := err.(*LibraryFolderRefusal); !ok || r.Reason != LibraryRefusalTooDeep {
		t.Errorf("too-deep: got %v, want too-deep", err)
	}
}

func TestLibraryFoldersRestore(t *testing.T) {
	ctx := testLibraryCtx()
	snap := EmptyLibraryFolders
	snap, err := ApplyLibraryFolderAction(snap, LibraryFolderAction{
		Type: "create", ID: "f1", AgentID: "agent-1", Name: "Docs",
	}, ctx)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	removed := []RemovedLibraryFolder{{Index: 0, Folder: snap.Folders[0]}}
	// Delete, then restore.
	snap, err = ApplyLibraryFolderAction(snap, LibraryFolderAction{Type: "delete", FolderID: "f1"}, ctx)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	snap, err = ApplyLibraryFolderAction(snap, LibraryFolderAction{
		Type: "restore", Folders: removed, Placement: map[string]string{},
	}, ctx)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if len(snap.Folders) != 1 || snap.Folders[0].ID != "f1" {
		t.Errorf("restore: %+v", snap)
	}
}

// ---------------------------------------------------------------------------
// Templates
// ---------------------------------------------------------------------------

func TestTemplatePreview(t *testing.T) {
	preview, err := PreviewTemplate(TemplateAgent{
		ID: "a1", Name: "Helper", Title: "Helps", Description: "A helper agent",
		AvatarSeed: "seed-1",
		Skills:     []TemplateSkill{{Kind: "embedded", Slug: "s1", Name: "S1", Markdown: "# S1"}},
		Routines: []TemplateRoutine{{
			Name: "Daily", Instruction: "Do it", Active: true,
			Schedule: TemplateSchedule{Kind: "daily", Time: "09:00"},
		}},
	})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if preview.AgentID != "a1" || len(preview.Skills) != 1 || len(preview.Routines) != 1 {
		t.Fatalf("preview: %+v", preview)
	}
	// Bad schedule.
	if _, err := PreviewTemplate(TemplateAgent{
		ID: "a1", Name: "H",
		Routines: []TemplateRoutine{{
			Name: "Bad", Instruction: "x", Active: true,
			Schedule: TemplateSchedule{Kind: "daily", Time: "25:00"},
		}},
	}); err == nil {
		t.Error("bad schedule accepted")
	}
	// Bad skill kind.
	if _, err := PreviewTemplate(TemplateAgent{
		ID: "a1", Name: "H",
		Skills: []TemplateSkill{{Kind: "bogus", Slug: "s", Name: "S"}},
	}); err == nil {
		t.Error("bad skill kind accepted")
	}
}

func TestTemplateGate(t *testing.T) {
	closed := Gate{}
	if _, err := InstallFromTemplate(closed, nil, InstallTemplateInput{TemplateID: "t1", Timezone: "America/Bahia", ExpectedUpdatedAt: "2026-01-01T00:00:00Z"}); err == nil {
		t.Error("install with closed gate accepted")
	} else if e, ok := err.(*Error); !ok || e.Code != "unsupported" || e.Status != 400 {
		t.Errorf("closed gate: got %v, want 400 unsupported", err)
	}
	// Gate open but no installer: still unsupported.
	open := Gate{MarketplaceAgents: true, AgentTemplates: true}
	if _, err := InstallFromTemplate(open, nil, InstallTemplateInput{TemplateID: "t1", Timezone: "America/Bahia"}); err == nil {
		t.Error("install without installer accepted")
	} else if e, ok := err.(*Error); !ok || e.Code != "unsupported" {
		t.Errorf("no installer: got %v, want unsupported", err)
	}
	// Gate open with a fake installer: installs.
	fake := &fakeInstaller{}
	installed, err := InstallFromTemplate(open, fake, InstallTemplateInput{TemplateID: "t1", Timezone: "America/Bahia"})
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if installed.AgentID != "new-agent" || installed.Name != "From Template" {
		t.Errorf("install: %+v", installed)
	}
	// Publish without a publisher is unsupported.
	if _, err := PublishTemplate(nil, "a1", ""); err == nil {
		t.Error("publish without publisher accepted")
	} else if e, ok := err.(*Error); !ok || e.Code != "unsupported" {
		t.Errorf("publish: got %v, want unsupported", err)
	}
}

type fakeInstaller struct{}

func (f *fakeInstaller) InstallTemplate(input InstallTemplateInput) (InstalledAgent, error) {
	return InstalledAgent{AgentID: "new-agent", Name: "From Template"}, nil
}

func (f *fakeInstaller) InstallMarketplace(input InstallMarketplaceInput) (InstalledAgent, error) {
	return InstalledAgent{AgentID: "new-agent", Name: "From Marketplace"}, nil
}

// ---------------------------------------------------------------------------
// Agent import
// ---------------------------------------------------------------------------

func buildImportZip(t *testing.T) []byte {
	t.Helper()
	manifest := `{"format":"openbot-agent-import","version":1,"source":{"app":"openbot","exportedAt":"2026-01-01T00:00:00Z"},"agents":[{"key":"helper","name":"Helper","title":"Helps","description":"d","avatar":null,"skills":["s1"],"files":"agents/helper/files","routines":[],"memories":["m1"]}],"channels":[]}`
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, err := w.Create("openbot-import.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte(manifest)); err != nil {
		t.Fatal(err)
	}
	f, err = w.Create("agents/helper/files/note.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestStageArchive(t *testing.T) {
	preview, err := StageArchive(buildImportZip(t), nil)
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if preview.SourceApp != "openbot" || len(preview.Agents) != 1 {
		t.Fatalf("stage: %+v", preview)
	}
	agent := preview.Agents[0]
	if agent.Key != "helper" || agent.SkillCount != 1 || agent.MemoryCount != 1 || agent.FileCount != 1 || agent.FileBytes != 5 {
		t.Errorf("stage agent: %+v", agent)
	}
	if preview.Token == "" {
		t.Error("stage token is empty")
	}
	// Not a zip.
	if _, err := StageArchive([]byte("not a zip"), nil); err == nil {
		t.Error("non-zip accepted")
	}
	// Zip without a manifest.
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	if _, err := w.Create("other.txt"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := StageArchive(buf.Bytes(), nil); err == nil {
		t.Error("zip without manifest accepted")
	}
	// Wrong format.
	bad := `{"format":"other","version":1,"agents":[]}`
	var buf2 bytes.Buffer
	w2 := zip.NewWriter(&buf2)
	f, _ := w2.Create("openbot-import.json")
	_, _ = f.Write([]byte(bad))
	_ = w2.Close()
	if _, err := StageArchive(buf2.Bytes(), nil); err == nil {
		t.Error("wrong manifest format accepted")
	}
}

type fakeCreator struct {
	created []string
}

func (f *fakeCreator) CreateAgent(agent AgentImportPreviewAgent) (InstalledAgent, error) {
	f.created = append(f.created, agent.Key)
	return InstalledAgent{AgentID: "id-" + agent.Key, Name: agent.Name}, nil
}

func (f *fakeCreator) CreateChannel(channel AgentImportPreviewChannel) (InstalledAgent, error) {
	return InstalledAgent{AgentID: "id-" + channel.Key, Name: channel.Name}, nil
}

func TestApplyAgentImport(t *testing.T) {
	preview, err := StageArchive(buildImportZip(t), nil)
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	creator := &fakeCreator{}
	result, err := ApplyAgentImport(preview, preview.Token, []string{"helper"}, nil, "America/Bahia", creator)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(result.Agents) != 1 || result.Agents[0].AgentID != "id-helper" {
		t.Errorf("apply: %+v", result)
	}
	// Wrong token.
	if _, err := ApplyAgentImport(preview, "bad-token", []string{"helper"}, nil, "America/Bahia", creator); err == nil {
		t.Error("wrong token accepted")
	}
	// Nothing selected: the agent is skipped.
	result, err = ApplyAgentImport(preview, preview.Token, nil, nil, "America/Bahia", creator)
	if err != nil {
		t.Fatalf("apply none: %v", err)
	}
	if len(result.Agents) != 0 || len(result.Skipped) != 1 || result.Skipped[0].Reason != "not selected" {
		t.Errorf("apply none: %+v", result)
	}
}

// ---------------------------------------------------------------------------
// Hermes import
// ---------------------------------------------------------------------------

func TestHermesValidation(t *testing.T) {
	if !ValidHermesProfileKey("alice") || !ValidHermesProfileKey("a-b_c1") {
		t.Error("valid profile key rejected")
	}
	for _, bad := range []string{"", "Alice", "a b", "-a", "a--", strings.Repeat("a", 65)} {
		if ValidHermesProfileKey(bad) {
			t.Errorf("bad profile key accepted: %q", bad)
		}
	}
	preview := HermesImportPreview{
		Token: "tok", Home: "/home/u/.hermes",
		Profiles: []HermesImportProfile{{
			Key: "alice", Name: "Alice", Path: "/home/u/.hermes/profiles/alice",
			Items: []HermesImportItem{
				{ID: "instructions", Kind: "instructions", Status: "ready", Names: []string{"SOUL.md"}, Count: 1},
			},
		}},
	}
	if err := ValidateHermesPreview(preview); err != nil {
		t.Errorf("valid preview rejected: %v", err)
	}
	preview.Profiles[0].Items[0].Kind = "bogus"
	if err := ValidateHermesPreview(preview); err == nil {
		t.Error("bad item kind accepted")
	}
}

func TestReadHermesHome(t *testing.T) {
	home := t.TempDir()
	profileDir := filepath.Join(home, "profiles", "alice")
	if err := os.MkdirAll(filepath.Join(profileDir, "skills", "demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(profileDir, "cron"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(profileDir, "memories"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(path, content string) {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(profileDir, "config.yaml"), "model: openai/gpt-5\nterminal: tmux\n")
	write(filepath.Join(profileDir, "SOUL.md"), "# Soul\n")
	write(filepath.Join(profileDir, "skills", "demo", "SKILL.md"), "# Demo\n")
	write(filepath.Join(profileDir, "cron", "jobs.json"), `[{"name":"daily","schedule":"0 9 * * *"}]`)
	write(filepath.Join(profileDir, "memories", "MEMORY.md"), "## Note\n- one\n- two\n")
	write(filepath.Join(profileDir, ".env"), "FOO=bar\n")
	write(filepath.Join(profileDir, "state.db"), "x")
	preview, err := ReadHermesHome(home)
	if err != nil {
		t.Fatalf("read home: %v", err)
	}
	if len(preview.Profiles) != 1 {
		t.Fatalf("profiles: %+v", preview)
	}
	profile := preview.Profiles[0]
	if profile.Key != "alice" || profile.Model == nil || *profile.Model != "openai/gpt-5" {
		t.Errorf("profile: %+v", profile)
	}
	kinds := map[string]HermesImportItem{}
	for _, item := range profile.Items {
		kinds[item.Kind] = item
	}
	for _, want := range []string{"instructions", "memories", "skills", "routines", "terminal", "secrets", "history"} {
		if _, ok := kinds[want]; !ok {
			t.Errorf("missing item kind %q in %+v", want, profile.Items)
		}
	}
	if kinds["memories"].Count != 3 {
		t.Errorf("memory count: %d, want 3", kinds["memories"].Count)
	}
	if kinds["secrets"].Status != "approve" {
		t.Errorf("secrets status: %q, want approve", kinds["secrets"].Status)
	}
	if kinds["terminal"].Status != "approve" {
		t.Errorf("terminal status: %q, want approve", kinds["terminal"].Status)
	}
	// Empty home: no profiles, no error.
	empty := t.TempDir()
	preview, err = ReadHermesHome(empty)
	if err != nil {
		t.Fatalf("empty home: %v", err)
	}
	if len(preview.Profiles) != 0 {
		t.Errorf("empty home profiles: %+v", preview)
	}
}

type fakeHermesCreator struct{}

func (f *fakeHermesCreator) CreateHermesAgent(profile HermesImportProfile, allowed []string) (InstalledAgent, error) {
	return InstalledAgent{AgentID: "id-" + profile.Key, Name: profile.Name}, nil
}

func TestApplyHermesImport(t *testing.T) {
	preview := HermesImportPreview{
		Token: "tok", Home: "/home/u/.hermes",
		Profiles: []HermesImportProfile{{
			Key: "alice", Name: "Alice", Path: "/p/alice",
			Items: []HermesImportItem{
				{ID: "instructions", Kind: "instructions", Status: "ready", Names: []string{"SOUL.md"}, Count: 1},
				{ID: "secrets", Kind: "secrets", Status: "approve", Names: []string{".env"}, Count: 1},
			},
		}},
	}
	result, err := ApplyHermesImport(preview, HermesApplyInput{
		Token:    "tok",
		Profiles: []HermesProfileSelection{{Key: "alice", Allow: []string{"instructions"}}},
	}, &fakeHermesCreator{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(result.Agents) != 1 || result.Agents[0].AgentID != "id-alice" {
		t.Errorf("apply: %+v", result)
	}
	// Unknown item in the allow list.
	if _, err := ApplyHermesImport(preview, HermesApplyInput{
		Token:    "tok",
		Profiles: []HermesProfileSelection{{Key: "alice", Allow: []string{"ghost"}}},
	}, &fakeHermesCreator{}); err == nil {
		t.Error("unknown allow item accepted")
	}
	// Wrong token.
	if _, err := ApplyHermesImport(preview, HermesApplyInput{
		Token:    "bad",
		Profiles: []HermesProfileSelection{{Key: "alice", Allow: []string{"instructions"}}},
	}, &fakeHermesCreator{}); err == nil {
		t.Error("wrong token accepted")
	}
}

// ---------------------------------------------------------------------------
// Service, routes and the capability guard
// ---------------------------------------------------------------------------

func TestServiceDispatch(t *testing.T) {
	userData := t.TempDir()
	svc, warnings := LoadService(userData)
	if len(warnings) != 0 {
		t.Fatalf("load warnings: %v", warnings)
	}
	ctx := context.Background()
	// Unknown route: 404.
	if res := svc.Dispatch(ctx, "GET", "/v1/nope", nil); res.Status != 404 {
		t.Errorf("unknown route: %d", res.Status)
	}
	// Known path, wrong method: 405.
	if res := svc.Dispatch(ctx, "DELETE", "/v1/dashboard", nil); res.Status != 405 {
		t.Errorf("wrong method: %d", res.Status)
	}
	// Dashboard read: empty snapshot.
	res := svc.Dispatch(ctx, "GET", "/v1/dashboard", nil)
	if res.Status != 200 {
		t.Fatalf("dashboard read: %d", res.Status)
	}
	// Add a card through the dispatcher: the actions route only serves
	// move/resize/remove (an "add" has no card draft on the wire), so
	// removing an unknown card is an honest 400.
	res = svc.Dispatch(ctx, "POST", "/v1/dashboard/actions", json.RawMessage(`{"type":"remove","cardId":"nope"}`))
	if res.Status != 400 {
		t.Errorf("remove unknown card: %d, want 400", res.Status)
	}
	// Pins read for a member: empty.
	res = svc.DispatchMember(ctx, "GET", "/v1/sidebar-pins", "member-1", nil)
	if res.Status != 200 {
		t.Fatalf("pins read: %d", res.Status)
	}
	// Install with the gate closed: honest 400.
	res = svc.Dispatch(ctx, "POST", "/v1/admin/agents/install-template", json.RawMessage(`{"templateId":"t1","timezone":"America/Bahia","expectedUpdatedAt":"2026-01-01T00:00:00Z"}`))
	if res.Status != 400 {
		t.Errorf("install closed gate: %d, want 400", res.Status)
	}
	// Template publish without a publisher: honest 400.
	res = svc.Dispatch(ctx, "POST", "/v1/admin/agents/template-publish", json.RawMessage(`{"agentId":"a1"}`))
	if res.Status != 400 {
		t.Errorf("publish no publisher: %d, want 400", res.Status)
	}
}

func TestCapabilityGuard(t *testing.T) {
	userData := t.TempDir()
	svc, _ := LoadService(userData)
	if err := Validate(svc.Routes()); err != nil {
		t.Fatalf("guard: %v", err)
	}
	// Break it: drop a handler from an announced capability.
	routes := svc.Routes()
	for i := range routes {
		if routes[i].Path == "/v1/dashboard" {
			routes[i].Handler = nil
		}
	}
	if err := Validate(routes); err == nil {
		t.Error("guard passed with a missing handler")
	}
}

func TestStoresRoundTrip(t *testing.T) {
	userData := t.TempDir()
	// Dashboard: mutate then reload.
	dashboard, err := LoadDashboard(userData)
	if err != nil {
		t.Fatalf("load dashboard: %v", err)
	}
	_, err = dashboard.Mutate(DashboardChange{
		Type: "add",
		Card: DashboardCardDraft{
			ID: "c1", AgentID: "a1", Title: "T",
			Body: DashboardCardBody{Kind: "text", Text: "hello"},
		},
	}, testNow)
	if err != nil {
		t.Fatalf("mutate: %v", err)
	}
	reloaded, err := LoadDashboard(userData)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(reloaded.Snapshot().Cards) != 1 || reloaded.Snapshot().Cards[0].Title != "T" {
		t.Errorf("reload: %+v", reloaded.Snapshot())
	}
	// Pins: set then reload.
	pins, err := LoadPins(userData)
	if err != nil {
		t.Fatalf("load pins: %v", err)
	}
	if _, err := pins.Set("m1", []SidebarPin{{Kind: SidebarPinAgent, ID: "a1"}}, nil, testNow); err != nil {
		t.Fatalf("pins set: %v", err)
	}
	pins2, err := LoadPins(userData)
	if err != nil {
		t.Fatalf("reload pins: %v", err)
	}
	if len(pins2.Get("m1").Items) != 1 {
		t.Errorf("reload pins: %+v", pins2.Get("m1"))
	}
	// Layout: create then reload.
	layout, err := LoadLayout(userData)
	if err != nil {
		t.Fatalf("load layout: %v", err)
	}
	if _, err := layout.Mutate(SidebarLayoutAction{Type: "create", Name: "Work"}, testAgentExists, nil); err != nil {
		t.Fatalf("layout mutate: %v", err)
	}
	layout2, err := LoadLayout(userData)
	if err != nil {
		t.Fatalf("reload layout: %v", err)
	}
	if len(layout2.Layout().Sections) != 1 {
		t.Errorf("reload layout: %+v", layout2.Layout())
	}
	// Library folders: create then reload.
	library, err := LoadLibraryFolders(userData)
	if err != nil {
		t.Fatalf("load library: %v", err)
	}
	if _, err := library.Mutate(LibraryFolderAction{Type: "create", ID: "f1", AgentID: "agent-1", Name: "Docs"}, testLibraryCtx()); err != nil {
		t.Fatalf("library mutate: %v", err)
	}
	library2, err := LoadLibraryFolders(userData)
	if err != nil {
		t.Fatalf("reload library: %v", err)
	}
	if len(library2.Snapshot().Folders) != 1 {
		t.Errorf("reload library: %+v", library2.Snapshot())
	}
	// Corrupt file: loads empty with an error.
	if err := os.WriteFile(filepath.Join(userData, DashboardFileName), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	corrupt, err := LoadDashboard(userData)
	if err == nil {
		t.Error("corrupt dashboard loaded without error")
	}
	if len(corrupt.Snapshot().Cards) != 0 {
		t.Errorf("corrupt dashboard not empty: %+v", corrupt.Snapshot())
	}
}
