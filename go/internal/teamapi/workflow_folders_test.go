package teamapi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// openWorkflowFoldersRouter builds a router with workflows +
// workflow-folders attached over a temp dir (SQLite + JSON file).
func openWorkflowFoldersRouter(t *testing.T, onChanged func()) (*Router, string, *WorkflowStore) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	folders, err := LoadWorkflowFolders(dir)
	if err != nil {
		t.Fatalf("LoadWorkflowFolders: %v", err)
	}
	workflows := NewWorkflowStore(db)
	router := NewRouter(newFakeStore(), "test")
	router.WithWorkflows(WorkflowsDeps{Store: workflows})
	router.WithWorkflowFolders(WorkflowFoldersDeps{
		Store: folders, Workflows: workflows, OnChanged: onChanged,
	})
	return router, dir, workflows
}

func foldersSnapshot(t *testing.T, result Result) map[string]any {
	t.Helper()
	if result.Status != 200 {
		t.Fatalf("folders action: status %d body %v, want 200", result.Status, result.Body)
	}
	return workflowBody(t, result)
}

func TestWorkflowFoldersRoundTrip(t *testing.T) {
	ctx := context.Background()
	changed := 0
	router, dir, _ := openWorkflowFoldersRouter(t, func() { changed++ })

	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	announced := false
	for _, name := range router.Capabilities() {
		if name == WorkflowFoldersCapability {
			announced = true
		}
	}
	if !announced {
		t.Fatalf("capabilities %v: %s not announced", router.Capabilities(), WorkflowFoldersCapability)
	}

	// Empty snapshot first.
	read := router.Dispatch(ctx, "POST", WorkflowFoldersReadRoute, json.RawMessage(`{}`))
	snapshot := foldersSnapshot(t, read)
	if snapshot["revision"] != float64(0) {
		t.Fatalf("empty snapshot: %v, want revision 0", snapshot)
	}
	if folders, ok := snapshot["folders"].([]any); !ok || len(folders) != 0 {
		t.Fatalf("empty snapshot folders: %v, want []", snapshot["folders"])
	}
	if placement, ok := snapshot["placement"].(map[string]any); !ok || len(placement) != 0 {
		t.Fatalf("empty snapshot placement: %v, want {}", snapshot["placement"])
	}

	id1, _ := mustCreateWorkflow(t, router, `{"title":"one"}`)
	id2, _ := mustCreateWorkflow(t, router, `{"title":"two"}`)

	created := router.Dispatch(ctx, "POST", WorkflowFoldersActionsRoute, json.RawMessage(
		`{"type":"create","id":"f1","name":"  Ops  ","workflowIds":["`+id1+`"]}`))
	snapshot = foldersSnapshot(t, created)
	if snapshot["revision"] != float64(1) {
		t.Fatalf("create folder: %v, want revision 1", snapshot)
	}
	folders := snapshot["folders"].([]any)
	if len(folders) != 1 || folders[0].(map[string]any)["name"] != "Ops" {
		t.Fatalf("create folder: %v, want one folder named trimmed Ops", folders)
	}
	placement := snapshot["placement"].(map[string]any)
	if placement[id1] != "f1" {
		t.Fatalf("create placement: %v, want %s in f1", placement, id1)
	}

	placed := router.Dispatch(ctx, "POST", WorkflowFoldersActionsRoute, json.RawMessage(
		`{"type":"place","workflowIds":["`+id2+`"],"folderId":"f1"}`))
	snapshot = foldersSnapshot(t, placed)
	if snapshot["revision"] != float64(2) || snapshot["placement"].(map[string]any)[id2] != "f1" {
		t.Fatalf("place: %v, want revision 2 with id2 placed", snapshot)
	}

	// Placing again is a no-op: same revision, no event.
	again := router.Dispatch(ctx, "POST", WorkflowFoldersActionsRoute, json.RawMessage(
		`{"type":"place","workflowIds":["`+id2+`"],"folderId":"f1"}`))
	if foldersSnapshot(t, again)["revision"] != float64(2) {
		t.Fatalf("place again: %v, want revision still 2", again.Body)
	}
	if changed != 2 {
		t.Fatalf("OnChanged fired %d times, want 2 (create+place)", changed)
	}

	renamed := router.Dispatch(ctx, "POST", WorkflowFoldersActionsRoute, json.RawMessage(
		`{"type":"rename","folderId":"f1","name":"Renamed"}`))
	snapshot = foldersSnapshot(t, renamed)
	if snapshot["folders"].([]any)[0].(map[string]any)["name"] != "Renamed" || snapshot["revision"] != float64(3) {
		t.Fatalf("rename: %v, want Renamed at revision 3", snapshot)
	}

	// Rename to the same (trimmed) name is a no-op.
	same := router.Dispatch(ctx, "POST", WorkflowFoldersActionsRoute, json.RawMessage(
		`{"type":"rename","folderId":"f1","name":"  Renamed "}`))
	if foldersSnapshot(t, same)["revision"] != float64(3) {
		t.Fatalf("rename same: %v, want revision still 3", same.Body)
	}

	unplaced := router.Dispatch(ctx, "POST", WorkflowFoldersActionsRoute, json.RawMessage(
		`{"type":"place","workflowIds":["`+id1+`"],"folderId":null}`))
	snapshot = foldersSnapshot(t, unplaced)
	if _, present := snapshot["placement"].(map[string]any)[id1]; present {
		t.Fatalf("unplace: %v, want %s unplaced", snapshot["placement"], id1)
	}

	// Deleting workflow id2 prunes its placement from reads.
	if result := router.Dispatch(ctx, "POST", WorkflowDeleteRoute, json.RawMessage(`{"workflowId":"`+id2+`"}`)); result.Status != 200 {
		t.Fatalf("delete workflow: status %d, want 200", result.Status)
	}
	read = router.Dispatch(ctx, "POST", WorkflowFoldersReadRoute, json.RawMessage(`{}`))
	snapshot = foldersSnapshot(t, read)
	if _, present := snapshot["placement"].(map[string]any)[id2]; present {
		t.Fatalf("snapshot after workflow delete: %v, want %s pruned", snapshot["placement"], id2)
	}

	deletedFolder := router.Dispatch(ctx, "POST", WorkflowFoldersActionsRoute, json.RawMessage(
		`{"type":"delete","folderId":"f1"}`))
	snapshot = foldersSnapshot(t, deletedFolder)
	if len(snapshot["folders"].([]any)) != 0 || len(snapshot["placement"].(map[string]any)) != 0 {
		t.Fatalf("delete folder: %v, want empty folders and placement", snapshot)
	}

	// The persisted file mirrors the Bun shape.
	raw, err := os.ReadFile(filepath.Join(dir, WorkflowFoldersFileName))
	if err != nil {
		t.Fatalf("read folders file: %v", err)
	}
	var file struct {
		Version   int64             `json:"version"`
		Revision  int64             `json:"revision"`
		Folders   []WorkflowFolder  `json:"folders"`
		Placement map[string]string `json:"placement"`
	}
	if err := json.Unmarshal(raw, &file); err != nil || file.Version != 1 {
		t.Fatalf("folders file: %s err %v, want version 1", raw, err)
	}
}

func TestWorkflowFoldersValidationAndRefusals(t *testing.T) {
	ctx := context.Background()
	router, _, _ := openWorkflowFoldersRouter(t, nil)
	id1, _ := mustCreateWorkflow(t, router, `{"title":"one"}`)
	create := router.Dispatch(ctx, "POST", WorkflowFoldersActionsRoute, json.RawMessage(
		`{"type":"create","id":"f1","name":"Ops"}`))
	if create.Status != 200 {
		t.Fatalf("seed folder: status %d body %v, want 200", create.Status, create.Body)
	}

	for _, tc := range []struct {
		name   string
		body   string
		status int
		code   string
	}{
		{"unknown type", `{"type":"explode","folderId":"f1"}`, 400, "invalid_request"},
		{"extra key", `{"type":"delete","folderId":"f1","name":"x"}`, 400, "invalid_request"},
		{"missing folderId", `{"type":"delete"}`, 400, "invalid_request"},
		{"blank-after-trim name", `{"type":"create","id":"f2","name":"   "}`, 400, "invalid_request"},
		{"name too long", `{"type":"create","id":"f2","name":"` + strings.Repeat("😀", 41) + `"}`, 400, "invalid_request"},
		{"taken id", `{"type":"create","id":"f1","name":"Again"}`, 400, "invalid_request"},
		{"rename unknown folder", `{"type":"rename","folderId":"ghost","name":"x"}`, 404, "not_found"},
		{"delete unknown folder", `{"type":"delete","folderId":"ghost"}`, 404, "not_found"},
		{"place unknown folder", `{"type":"place","workflowIds":["` + id1 + `"],"folderId":"ghost"}`, 404, "not_found"},
		{"place unknown workflow", `{"type":"place","workflowIds":["ghost"],"folderId":"f1"}`, 404, "not_found"},
		{"create with unknown workflow", `{"type":"create","id":"f9","name":"N","workflowIds":["ghost"]}`, 404, "not_found"},
		{"too many workflow ids", `{"type":"place","workflowIds":[` + strings.Repeat(`"x",`, 1000) + `"x"],"folderId":"f1"}`, 400, "invalid_request"},
	} {
		result := router.Dispatch(ctx, "POST", WorkflowFoldersActionsRoute, json.RawMessage(tc.body))
		if result.Status != tc.status || errorCode(t, result) != tc.code {
			t.Errorf("%s: got status %d code %s body %v, want %d %s", tc.name, result.Status, errorCode(t, result), result.Body, tc.status, tc.code)
		}
	}

	// Exactly-at-limit astral name passes (40 emoji = 80 units) and
	// the trimmed value is stored.
	ok := router.Dispatch(ctx, "POST", WorkflowFoldersActionsRoute, json.RawMessage(
		`{"type":"create","id":"f2","name":"`+strings.Repeat("😀", 40)+`"}`))
	if ok.Status != 200 {
		t.Fatalf("at-limit name: status %d body %v, want 200", ok.Status, ok.Body)
	}
}

func TestWorkflowFoldersPersistenceReopen(t *testing.T) {
	ctx := context.Background()
	router, dir, workflows := openWorkflowFoldersRouter(t, nil)
	id1, _ := mustCreateWorkflow(t, router, `{"title":"one"}`)
	created := router.Dispatch(ctx, "POST", WorkflowFoldersActionsRoute, json.RawMessage(
		`{"type":"create","id":"f1","name":"Ops","workflowIds":["`+id1+`"]}`))
	if created.Status != 200 {
		t.Fatalf("create folder: status %d body %v, want 200", created.Status, created.Body)
	}

	reloaded, err := LoadWorkflowFolders(dir)
	if err != nil {
		t.Fatalf("LoadWorkflowFolders reopen: %v", err)
	}
	snapshot := reloaded.Snapshot(map[string]bool{id1: true})
	if snapshot.Revision != 1 || len(snapshot.Folders) != 1 || snapshot.Placement[id1] != "f1" {
		t.Fatalf("snapshot after reopen: %+v, want revision 1 with placement", snapshot)
	}

	// A corrupt file loads empty plus the error (extras pattern).
	if err := os.WriteFile(filepath.Join(dir, WorkflowFoldersFileName), []byte("{nope"), 0o644); err != nil {
		t.Fatalf("corrupt file: %v", err)
	}
	empty, err := LoadWorkflowFolders(dir)
	if err == nil {
		t.Fatalf("corrupt file: got nil error, want parse error")
	}
	_ = workflows
	_ = ctx
	if got := empty.Snapshot(map[string]bool{}); got.Revision != 0 || len(got.Folders) != 0 {
		t.Fatalf("corrupt reopen snapshot: %+v, want empty", got)
	}
}

func TestWorkflowFoldersUnattachedIs404(t *testing.T) {
	ctx := context.Background()
	router := NewRouter(newFakeStore(), "test")
	for _, path := range []string{WorkflowFoldersReadRoute, WorkflowFoldersActionsRoute} {
		result := router.Dispatch(ctx, "POST", path, json.RawMessage(`{}`))
		if result.Status != 404 {
			t.Errorf("%s unattached: got status %d, want 404 route not found", path, result.Status)
		}
	}
	for _, name := range router.Capabilities() {
		if name == WorkflowFoldersCapability {
			t.Errorf("capabilities %v: %s announced before attach", router.Capabilities(), name)
		}
	}
}
