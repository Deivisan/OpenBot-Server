package remote

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// workspaceFakeStore is a minimal teamapi.Store fake (embedded nil
// interface): only Agent is overridden, for AgentWorkspacePath.
type workspaceFakeStore struct {
	teamapi.Store
	agents map[string]string // agentID -> workspacePath
}

func (f *workspaceFakeStore) Agent(_ context.Context, id string) (json.RawMessage, bool, error) {
	ws, ok := f.agents[id]
	if !ok {
		return nil, false, nil
	}
	raw, err := json.Marshal(map[string]any{"id": id, "workspacePath": ws})
	return raw, err == nil, err
}

func workspaceTestGlue(t *testing.T) (*Glue, *fakeBridge, string) {
	t.Helper()
	work := t.TempDir()
	wsDir := filepath.Join(work, "Agents", "a1")
	for path, content := range map[string]string{
		filepath.Join(wsDir, "hello.txt"):              "hello workspace",
		filepath.Join(work, "Shared", "s.txt"):         "shared bytes",
		filepath.Join(work, "outside.txt"):             "secret",
		filepath.Join(work, "Agents", "a1", "big.bin"): string(make([]byte, 200*1024)),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	store := &workspaceFakeStore{agents: map[string]string{"a1": wsDir}}
	br := &fakeBridge{}
	g := NewGlue(Config{
		Account:            newFakeAccount("host-1", "session-1", ""),
		Router:             teamapi.NewRouter(store, "test"),
		Files:              files.New(t.TempDir()),
		Bridge:             br,
		ReconnectDelay:     50 * time.Millisecond,
		TerminalRetryDelay: 50 * time.Millisecond,
		WorkDir:            work,
	})
	if g == nil {
		t.Fatal("NewGlue returned nil")
	}
	g.mu.Lock()
	g.peers["peer-1"] = &peerState{
		peerID: "peer-1", sessionID: "session-1",
		membershipID: "member-1", role: "member", authenticated: true,
	}
	g.mu.Unlock()
	return g, br, work
}

func workspaceQuery(pairs ...string) url.Values {
	q := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		q.Set(pairs[i], pairs[i+1])
	}
	return q
}

func TestRefSharedFileInlineAndStreamed(t *testing.T) {
	g, br, _ := workspaceTestGlue(t)
	peer := teamapi.PeerContext{Role: "owner", Protocol: 10, Capabilities: []string{"inline-file-bodies-v1"}}

	status, _, meta, after := g.refSharedFile("peer-1", peer, workspaceQuery("path", "s.txt"))
	if status != 200 || meta == nil || !meta.IsInline() || after != nil {
		t.Fatalf("inline shared: status=%d meta=%+v after=%v", status, meta, after != nil)
	}

	// No inline claim: streamed meta carries transferId+sha256 and
	// after() emits file-open → chunks (≤60KiB payload) → complete.
	peer2 := teamapi.PeerContext{Role: "owner", Protocol: 10}
	status, _, meta, after = g.refSharedFile("peer-1", peer2, workspaceQuery("path", "s.txt"))
	if status != 200 || meta == nil || meta.TransferID == "" || meta.SHA256 == "" || after == nil {
		t.Fatalf("streamed shared: status=%d meta=%+v", status, meta)
	}
	after()
	frames := br.sentFrames(webrtc.ChannelFiles)
	if len(frames) < 2 || frames[0]["type"] != "file-open" || frames[len(frames)-1]["type"] != "file-complete" {
		t.Fatalf("frames = %v, want file-open … file-complete", frames)
	}
	if frames[0]["transferId"] != meta.TransferID || frames[0]["sha256"] != meta.SHA256 {
		t.Fatalf("file-open = %v, want transferId/sha256 matching meta %+v", frames[0], meta)
	}
	for _, chunk := range br.sentBytes(webrtc.ChannelFiles) {
		if len(chunk) > 60*1024+32 {
			t.Fatalf("chunk frame %d bytes exceeds 60KiB payload budget", len(chunk))
		}
	}
}

func TestRefWorkspaceFileGates(t *testing.T) {
	g, _, _ := workspaceTestGlue(t)
	member := teamapi.PeerContext{Role: "member", Protocol: 10}
	owner := teamapi.PeerContext{Role: "owner", Protocol: 10}

	// Missing params → 400.
	if st, body, _, _ := g.refWorkspaceFile("peer-1", member, workspaceQuery("path", "hello.txt")); st != 400 {
		t.Fatalf("missing botId status=%d body=%v", st, body)
	}
	if st, body, _, _ := g.refWorkspaceFile("peer-1", member, workspaceQuery("botId", "a1")); st != 400 {
		t.Fatalf("missing path status=%d body=%v", st, body)
	}
	// Unknown agent → 404 agent_not_found.
	st, body, _, _ := g.refWorkspaceFile("peer-1", member, workspaceQuery("botId", "ghost", "path", "hello.txt"))
	if st != 404 || !strings.Contains(strings.TrimSpace(strings.Repeat("", 0))+jsonString(body), "agent_not_found") {
		t.Fatalf("unknown agent status=%d body=%v", st, body)
	}
	// Missing file → 404 carrying the member-missing EN text (app fallback).
	st, body, _, _ = g.refWorkspaceFile("peer-1", member, workspaceQuery("botId", "a1", "path", "nope.txt"))
	if st != 404 || !strings.Contains(jsonString(body), "Nothing exists at nope.txt in the agent workspace.") {
		t.Fatalf("missing file status=%d body=%v", st, body)
	}
	// Outside workspace: member sandboxed 404, owner (admin) served.
	absOutside := filepath.Join(g.workDir, "outside.txt")
	st, _, _, _ = g.refWorkspaceFile("peer-1", member, workspaceQuery("botId", "a1", "path", absOutside))
	if st != 404 {
		t.Fatalf("member outside status=%d, want 404", st)
	}
	st, _, meta, after := g.refWorkspaceFile("peer-1", owner, workspaceQuery("botId", "a1", "path", absOutside))
	if st != 200 || meta == nil || after == nil {
		t.Fatalf("owner outside status=%d meta=%+v, want streamed 200", st, meta)
	}
	// Unauthenticated peer refuses (authed gate).
	st, _, _, _ = g.refSharedFile("nobody", owner, workspaceQuery("path", "s.txt"))
	if st < 400 {
		t.Fatalf("unauthenticated shared status=%d, want error", st)
	}
}

func jsonString(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}
