package teamapi

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type storageBaselineBody struct {
	Scope     string `json:"scope"`
	ScannedAt string `json:"scannedAt"`
	FreeBytes *int64 `json:"freeBytes"`
	Breakdown []struct {
		Category  string `json:"category"`
		Bytes     int64  `json:"bytes"`
		Removable bool   `json:"removable"`
	} `json:"breakdown"`
	Agents []struct {
		AgentID           string `json:"agentId"`
		Bytes             int64  `json:"bytes"`
		FileCount         int    `json:"fileCount"`
		ConversationCount int    `json:"conversationCount"`
	} `json:"agents"`
	Conversations []struct {
		ID      string `json:"id"`
		AgentID string `json:"agentId"`
		Bytes   int64  `json:"bytes"`
	} `json:"conversations"`
	Files []struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		Size         int64  `json:"size"`
		Source       string `json:"source"`
		Status       string `json:"status"`
		Conversation *struct {
			ID string `json:"id"`
		} `json:"conversation"`
	} `json:"files"`
	Truncated bool `json:"truncated"`
}

func storageBaselineDispatch(t *testing.T, router *Router, path string, peer PeerContext, body string) Result {
	t.Helper()
	return router.DispatchPeer(context.Background(), "POST", path, peer, json.RawMessage(body))
}

func storageBaselineDecode(t *testing.T, res Result) storageBaselineBody {
	t.Helper()
	if res.Status != 200 {
		t.Fatalf("status = %d (%v)", res.Status, res.Body)
	}
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	var body storageBaselineBody
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func storageBaselineBreakdown(t *testing.T, body storageBaselineBody, category string) int64 {
	t.Helper()
	for _, row := range body.Breakdown {
		if row.Category == category {
			return row.Bytes
		}
	}
	t.Fatalf("breakdown missing %q: %+v", category, body.Breakdown)
	return 0
}

func TestStorageBaselineUsageAndDelete(t *testing.T) {
	s, db := sqlStoreFixture(t)
	ctx := context.Background()
	userData := t.TempDir()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "notes.txt"), bytes.Repeat([]byte("w"), 1024), 0o600); err != nil {
		t.Fatal(err)
	}
	agentJSON := `{"id":"a1","name":"Rodin","threadId":"th1","workspacePath":` + strconvQuote(workspace) + `}`
	if _, err := db.Exec(ctx, "UPDATE projection_agents SET agent_json = ? WHERE agent_id = 'a1'", agentJSON); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(t.TempDir(), "report.pdf")
	if err := os.WriteFile(filePath, bytes.Repeat([]byte("p"), 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE projection_attachments (
			attachment_id TEXT PRIMARY KEY, owner_kind TEXT NOT NULL, owner_id TEXT NOT NULL,
			name TEXT NOT NULL, path TEXT NOT NULL, metadata_json TEXT NOT NULL,
			created_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL)`,
	} {
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	meta := `{"id":"file-1","name":"report.pdf","size":2048,"kind":"file","mimeType":"application/pdf","previewKind":"pdf"}`
	if _, err := db.Exec(ctx, `INSERT INTO projection_attachments
		(attachment_id, owner_kind, owner_id, name, path, metadata_json, created_at, last_event_sequence)
		VALUES ('th1:agent-attachments:abc', 'thread-message', 'th1:agent-attachments:abc', 'report.pdf', ?, ?, '2026-12-08T00:00:00.000Z', 0)`, filePath, meta); err != nil {
		t.Fatal(err)
	}
	logsDir := filepath.Join(userData, "logs", "main")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logsDir, "main.log"), []byte("active-log"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logsDir, "main.log.1"), []byte("rotated-log"), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(userData, "host.log")
	if err := os.WriteFile(logPath, []byte("host-log"), 0o600); err != nil {
		t.Fatal(err)
	}

	router := NewRouter(s, "test")
	if announced := router.WithStorageBaseline(StorageBaselineDeps{Store: s, UserData: userData, LogPath: logPath}); len(announced) != 1 || announced[0] != StorageBaselineCapability {
		t.Fatalf("announced = %v", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	announced := false
	for _, name := range router.Capabilities() {
		announced = announced || name == StorageBaselineCapability
	}
	if !announced {
		t.Fatal("storage-v1 not announced")
	}

	owner := PeerContext{SessionID: "session-1", MemberID: "member-1", Role: "owner"}
	body := storageBaselineDecode(t, storageBaselineDispatch(t, router, StorageUsageRoute, owner, `{"scope":"host"}`))
	if body.Scope != "host" || body.ScannedAt == "" || body.FreeBytes == nil || *body.FreeBytes <= 0 {
		t.Fatalf("usage header = %+v", body)
	}
	if got := storageBaselineBreakdown(t, body, "workspaces"); got < 1024 {
		t.Fatalf("workspaces = %d", got)
	}
	if got := storageBaselineBreakdown(t, body, "attachments"); got < 2048 {
		t.Fatalf("attachments = %d", got)
	}
	if got := storageBaselineBreakdown(t, body, "chats"); got <= 0 {
		t.Fatalf("chats = %d", got)
	}
	if got := storageBaselineBreakdown(t, body, "logs"); got < 10 {
		t.Fatalf("logs = %d", got)
	}
	if len(body.Agents) != 1 || body.Agents[0].AgentID != "a1" || body.Agents[0].ConversationCount != 1 {
		t.Fatalf("agents = %+v", body.Agents)
	}
	if len(body.Conversations) == 0 || body.Conversations[0].ID != "th1" {
		t.Fatalf("conversations = %+v", body.Conversations)
	}
	if len(body.Files) != 1 || body.Files[0].ID != "file-1" || body.Files[0].Status != "available" ||
		body.Files[0].Size != 2048 || body.Files[0].Conversation == nil || body.Files[0].Conversation.ID != "th1" {
		t.Fatalf("files = %+v", body.Files)
	}

	// Agent scope narrows the arrays and keeps the agent row.
	agentBody := storageBaselineDecode(t, storageBaselineDispatch(t, router, StorageUsageRoute, owner, `{"scope":"agent","agentId":"a1"}`))
	if len(agentBody.Agents) != 1 || len(agentBody.Files) != 1 {
		t.Fatalf("agent scope = %+v", agentBody)
	}
	if res := storageBaselineDispatch(t, router, StorageUsageRoute, owner, `{"scope":"agent"}`); res.Status != 400 {
		t.Fatalf("missing agentId status = %d", res.Status)
	}
	if res := storageBaselineDispatch(t, router, StorageUsageRoute, owner, `{"scope":"nope"}`); res.Status != 400 {
		t.Fatalf("bad scope status = %d", res.Status)
	}

	// Members cannot delete or clear; owners can.
	member := PeerContext{SessionID: "session-2", MemberID: "member-2", Role: "member"}
	if res := storageBaselineDispatch(t, router, StorageDeleteFileRoute, member, `{"fileId":"file-1"}`); res.Status != 403 {
		t.Fatalf("member delete status = %d, want 403", res.Status)
	}
	if res := storageBaselineDispatch(t, router, StorageDeleteFileRoute, owner, `{"fileId":"file-1"}`); res.Status != 200 {
		t.Fatalf("delete status = %d (%v)", res.Status, res.Body)
	}
	if _, err := os.Lstat(filePath); !os.IsNotExist(err) {
		t.Fatalf("deleted file still present: %v", err)
	}
	var count int64
	rows, err := db.Query(ctx, "SELECT COUNT(*) AS n FROM projection_attachments")
	if err != nil || len(rows) == 0 {
		t.Fatalf("count query: %v", err)
	}
	count = rowInt(rows[0], "n")
	if count != 0 {
		t.Fatalf("attachment rows = %d, want 0", count)
	}
	if res := storageBaselineDispatch(t, router, StorageDeleteFileRoute, owner, `{"fileId":"file-1"}`); res.Status != 404 {
		t.Fatalf("second delete status = %d, want 404", res.Status)
	}

	// Clear logs: rotated files disappear, the active log is truncated.
	if res := storageBaselineDispatch(t, router, StorageClearRoute, owner, `{"category":"logs"}`); res.Status != 200 {
		t.Fatalf("clear status = %d (%v)", res.Status, res.Body)
	}
	if _, err := os.Lstat(filepath.Join(logsDir, "main.log.1")); !os.IsNotExist(err) {
		t.Fatalf("rotated log still present: %v", err)
	}
	if info, err := os.Stat(logPath); err != nil || info.Size() != 0 {
		t.Fatalf("active log not truncated: %v size=%d", err, infoSize(info))
	}
	if res := storageBaselineDispatch(t, router, StorageClearRoute, owner, `{"category":"chats"}`); res.Status != 400 {
		t.Fatalf("bad clear category status = %d", res.Status)
	}
}

func infoSize(info os.FileInfo) int64 {
	if info == nil {
		return -1
	}
	return info.Size()
}

func strconvQuote(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func TestStorageBaselineHiddenAgents(t *testing.T) {
	s, _ := sqlStoreFixture(t)
	router := NewRouter(s, "test")
	router.WithStorageBaseline(StorageBaselineDeps{Store: s, UserData: t.TempDir()})
	router.WithHiddenAgents(storageHiddenFake{set: map[string]bool{"a1": true}})
	owner := PeerContext{SessionID: "session-1", MemberID: "member-1", Role: "owner"}
	body := storageBaselineDecode(t, storageBaselineDispatch(t, router, StorageUsageRoute, owner, `{"scope":"host"}`))
	if len(body.Agents) != 0 || len(body.Conversations) != 0 {
		t.Fatalf("hidden agent leaked: agents=%+v conversations=%+v", body.Agents, body.Conversations)
	}
}

func TestStorageBaselineNotAttachedAnswers404(t *testing.T) {
	s, _ := sqlStoreFixture(t)
	router := NewRouter(s, "test")
	res := router.Dispatch(context.Background(), "POST", StorageUsageRoute, json.RawMessage(`{"scope":"host"}`))
	raw, _ := json.Marshal(res.Body)
	if res.Status != 404 || !strings.Contains(string(raw), "not_found") {
		t.Fatalf("unattached storage status = %d (%v)", res.Status, res.Body)
	}
}
