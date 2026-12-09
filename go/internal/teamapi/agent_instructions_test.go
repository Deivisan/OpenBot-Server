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

type wireInstructionFile struct {
	FileName string `json:"fileName"`
	Exists   bool   `json:"exists"`
	Text     string `json:"text"`
}

// instructionsFixture builds a router over the SQL fixture store
// (agent a1, agent_json id "a1", no workspacePath) with the
// instructions surface wired into a temp workdir: the fallback
// workspace is <workDir>/Agents/a1.
func instructionsFixture(t *testing.T) (*Router, *SQLStore, *store.DB, string) {
	t.Helper()
	sqlStore, db := sqlStoreFixture(t)
	workDir := t.TempDir()
	router := NewRouter(sqlStore, "test")
	announced := router.WithAgentInstructions(AgentInstructionsDeps{Store: sqlStore, WorkDir: workDir})
	if len(announced) != 1 || announced[0] != AgentInstructionsCapability {
		t.Fatalf("announced = %v, want [%s]", announced, AgentInstructionsCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithAgentInstructions: %v", err)
	}
	return router, sqlStore, db, workDir
}

func instructionWorkspace(workDir, id string) string {
	return filepath.Join(workDir, "Agents", id)
}

func TestAgentInstructionsRoundTrip(t *testing.T) {
	router, _, _, workDir := instructionsFixture(t)

	// Missing file: AGENTS.md, exists=false, empty text.
	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/instructions", `{"agentId":"a1"}`)
	if res.Status != 200 {
		t.Fatalf("read missing status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[wireInstructionFile](t, res); got.FileName != "AGENTS.md" || got.Exists || got.Text != "" {
		t.Fatalf("read missing = %+v, want AGENTS.md/false/empty", got)
	}

	// Create via save (expected ""), then read back.
	body, _ := json.Marshal(map[string]string{"agentId": "a1", "text": "# Rules\nBe kind.", "expected": ""})
	res = router.Dispatch(context.Background(), "POST", "/v1/admin/agents/instructions/save", body)
	if res.Status != 200 {
		t.Fatalf("save create status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[wireInstructionFile](t, res); got.FileName != "AGENTS.md" || !got.Exists || got.Text != "# Rules\nBe kind." {
		t.Fatalf("save create = %+v, want AGENTS.md/true/the text", got)
	}
	path := filepath.Join(instructionWorkspace(workDir, "a1"), "AGENTS.md")
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "# Rules\nBe kind." {
		t.Fatalf("on-disk AGENTS.md = %q (%v), want the saved text", raw, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat AGENTS.md: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("new file mode = %o, want 600 (temp 0600 + rename)", perm)
	}

	// Read back, then update with the read copy as expected.
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/instructions", `{"agentId":"a1"}`)
	if got := decodeMemoryBody[wireInstructionFile](t, res); !got.Exists || got.Text != "# Rules\nBe kind." {
		t.Fatalf("read back = %+v, want the saved text", got)
	}
	body, _ = json.Marshal(map[string]string{"agentId": "a1", "text": "# Rules\nBe kinder.", "expected": "# Rules\nBe kind."})
	res = router.Dispatch(context.Background(), "POST", "/v1/admin/agents/instructions/save", body)
	if res.Status != 200 {
		t.Fatalf("save update status = %d, want 200 (%v)", res.Status, res.Body)
	}

	// CLAUDE.md is used when it is the only file, and saves keep
	// writing that file (AGENTS.md stays absent).
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove AGENTS.md: %v", err)
	}
	claudePath := filepath.Join(instructionWorkspace(workDir, "a1"), "CLAUDE.md")
	if err := os.WriteFile(claudePath, []byte("claude text"), 0o644); err != nil {
		t.Fatalf("seed CLAUDE.md: %v", err)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/instructions", `{"agentId":"a1"}`)
	if got := decodeMemoryBody[wireInstructionFile](t, res); got.FileName != "CLAUDE.md" || !got.Exists || got.Text != "claude text" {
		t.Fatalf("read claude = %+v, want CLAUDE.md/true/claude text", got)
	}
	body, _ = json.Marshal(map[string]string{"agentId": "a1", "text": "claude v2", "expected": "claude text"})
	res = router.Dispatch(context.Background(), "POST", "/v1/admin/agents/instructions/save", body)
	if res.Status != 200 {
		t.Fatalf("save claude status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[wireInstructionFile](t, res); got.FileName != "CLAUDE.md" || got.Text != "claude v2" {
		t.Fatalf("save claude = %+v, want CLAUDE.md/claude v2", got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("AGENTS.md stat err = %v, want absent after CLAUDE.md save", err)
	}
}

func TestAgentInstructionsStaleExpectedConflict(t *testing.T) {
	router, _, _, workDir := instructionsFixture(t)
	workspace := instructionWorkspace(workDir, "a1")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	path := filepath.Join(workspace, "AGENTS.md")
	if err := os.WriteFile(path, []byte("current"), 0o644); err != nil {
		t.Fatalf("seed AGENTS.md: %v", err)
	}

	body, _ := json.Marshal(map[string]string{"agentId": "a1", "text": "overwrite", "expected": "stale copy"})
	res := router.Dispatch(context.Background(), "POST", "/v1/admin/agents/instructions/save", body)
	if res.Status != 409 {
		t.Fatalf("stale save status = %d, want 409 (%v)", res.Status, res.Body)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "current" {
		t.Fatalf("on-disk after stale save = %q (%v), want untouched current", raw, err)
	}

	// Creation with a non-empty expected conflicts too and creates
	// nothing.
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove AGENTS.md: %v", err)
	}
	body, _ = json.Marshal(map[string]string{"agentId": "a1", "text": "new", "expected": "ghost copy"})
	res = router.Dispatch(context.Background(), "POST", "/v1/admin/agents/instructions/save", body)
	if res.Status != 409 {
		t.Fatalf("create-with-expected status = %d, want 409", res.Status)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("AGENTS.md stat err = %v, want still absent", err)
	}
}

func TestAgentInstructionsAstralAndByteCaps(t *testing.T) {
	router, _, _, workDir := instructionsFixture(t)

	// 16001 astral runes = 32002 UTF-16 units: save is a 400 and
	// writes nothing.
	astralText := strings.Repeat("\U0001F600", 16001)
	body, _ := json.Marshal(map[string]string{"agentId": "a1", "text": astralText, "expected": ""})
	res := router.Dispatch(context.Background(), "POST", "/v1/admin/agents/instructions/save", body)
	if res.Status != 400 {
		t.Fatalf("astral oversized save status = %d, want 400", res.Status)
	}
	path := filepath.Join(instructionWorkspace(workDir, "a1"), "AGENTS.md")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("AGENTS.md stat err = %v, want absent after 400", err)
	}

	// expected over 256000 UTF-16 units is a 400 before any IO.
	body, _ = json.Marshal(map[string]string{"agentId": "a1", "text": "x", "expected": strings.Repeat("\U0001F600", 128001)})
	res = router.Dispatch(context.Background(), "POST", "/v1/admin/agents/instructions/save", body)
	if res.Status != 400 {
		t.Fatalf("astral expected status = %d, want 400", res.Status)
	}

	// An existing file over 256000 BYTES is a 409 on read and on
	// save, and stays untouched.
	workspace := instructionWorkspace(workDir, "a1")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	big := strings.Repeat("x", AgentInstructionReadMaxBytes+1)
	if err := os.WriteFile(path, []byte(big), 0o644); err != nil {
		t.Fatalf("seed big AGENTS.md: %v", err)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/instructions", `{"agentId":"a1"}`)
	if res.Status != 409 {
		t.Fatalf("read oversized status = %d, want 409", res.Status)
	}
	body, _ = json.Marshal(map[string]string{"agentId": "a1", "text": "y", "expected": ""})
	res = router.Dispatch(context.Background(), "POST", "/v1/admin/agents/instructions/save", body)
	if res.Status != 409 {
		t.Fatalf("save oversized status = %d, want 409", res.Status)
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() != AgentInstructionReadMaxBytes+1 {
		t.Fatalf("big file after conflicts: size err=%v info=%v, want untouched", err, info)
	}
}

func TestAgentInstructionsSymlinkEscapeAndModeRestore(t *testing.T) {
	router, _, _, workDir := instructionsFixture(t)
	workspace := instructionWorkspace(workDir, "a1")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	path := filepath.Join(workspace, "AGENTS.md")

	// Mode restore: a 0644 file keeps 0644 after the atomic save.
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatalf("seed AGENTS.md: %v", err)
	}
	// WriteFile keeps an existing mode and the process umask can
	// narrow a fresh one; pin the mode the test is about.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod AGENTS.md: %v", err)
	}
	body, _ := json.Marshal(map[string]string{"agentId": "a1", "text": "new", "expected": "old"})
	res := router.Dispatch(context.Background(), "POST", "/v1/admin/agents/instructions/save", body)
	if res.Status != 200 {
		t.Fatalf("mode-restore save status = %d, want 200 (%v)", res.Status, res.Body)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat AGENTS.md: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Fatalf("mode after save = %o, want 644 (original restored)", perm)
	}

	// Symlink escape: AGENTS.md -> outside the workspace is a 409
	// on read and save, and the outside file is untouched.
	outside := filepath.Join(t.TempDir(), "secret.md")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatalf("seed outside file: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove AGENTS.md: %v", err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Fatalf("symlink AGENTS.md: %v", err)
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/instructions", `{"agentId":"a1"}`)
	if res.Status != 409 {
		t.Fatalf("read symlink escape status = %d, want 409", res.Status)
	}
	body, _ = json.Marshal(map[string]string{"agentId": "a1", "text": "pwned", "expected": "secret"})
	res = router.Dispatch(context.Background(), "POST", "/v1/admin/agents/instructions/save", body)
	if res.Status != 409 {
		t.Fatalf("save symlink escape status = %d, want 409", res.Status)
	}
	raw, err := os.ReadFile(outside)
	if err != nil || string(raw) != "secret" {
		t.Fatalf("outside file = %q (%v), want untouched secret", raw, err)
	}
}

func TestAgentInstructionsWorkspaceResolutionAndGates(t *testing.T) {
	router, _, db, workDir := instructionsFixture(t)
	ctx := context.Background()

	// The fallback path is built from the ROW id, not the input:
	// agent_json id "row-a1" resolves Agents/row-a1 even though the
	// wire agentId is "a1".
	if _, err := db.Exec(ctx,
		`UPDATE projection_agents SET agent_json = '{"id":"row-a1","name":"Rodin"}' WHERE agent_id = 'a1'`); err != nil {
		t.Fatalf("rewrite agent_json: %v", err)
	}
	body, _ := json.Marshal(map[string]string{"agentId": "a1", "text": "row rules", "expected": ""})
	res := router.Dispatch(ctx, "POST", "/v1/admin/agents/instructions/save", body)
	if res.Status != 200 {
		t.Fatalf("row-id save status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if _, err := os.Stat(filepath.Join(instructionWorkspace(workDir, "row-a1"), "AGENTS.md")); err != nil {
		t.Fatalf("row-id workspace AGENTS.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(instructionWorkspace(workDir, "a1"), "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("input-id workspace AGENTS.md stat err = %v, want absent", err)
	}

	// Unknown agent: 404 on read and save.
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/instructions", `{"agentId":"ghost"}`); res.Status != 404 {
		t.Fatalf("ghost read status = %d, want 404", res.Status)
	}
	body, _ = json.Marshal(map[string]string{"agentId": "ghost", "text": "x", "expected": ""})
	if res := router.Dispatch(ctx, "POST", "/v1/admin/agents/instructions/save", body); res.Status != 404 {
		t.Fatalf("ghost save status = %d, want 404", res.Status)
	}

	// Admin-only: a remote member peer is refused 403, an admin
	// peer reads fine.
	member := memberPeer("member")
	if res := router.DispatchPeer(ctx, "POST", "/v1/admin/agents/instructions", member, json.RawMessage(`{"agentId":"a1"}`)); res.Status != 403 {
		t.Fatalf("member read status = %d, want 403", res.Status)
	}
	admin := memberPeer("admin")
	res = router.DispatchPeer(ctx, "POST", "/v1/admin/agents/instructions", admin, json.RawMessage(`{"agentId":"a1"}`))
	if res.Status != 200 {
		t.Fatalf("admin read status = %d, want 200", res.Status)
	}
	if got := decodeMemoryBody[wireInstructionFile](t, res); got.Text != "row rules" {
		t.Fatalf("admin read = %+v, want the row-id saved text", got)
	}
}
