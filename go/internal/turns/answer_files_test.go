package turns

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

func TestAnswerFilePaths(t *testing.T) {
	cases := []struct {
		name string
		text string
		want []string
	}{
		{"absolute", "see /tmp/x/report.pdf please", []string{"/tmp/x/report.pdf"}},
		{"file url", "see file:///tmp/x/a%20b.png here", []string{"/tmp/x/a b.png"}},
		{"code span", "check `/tmp/x/img.png` now", []string{"/tmp/x/img.png"}},
		{"home", "saved at ~/docs/note.md", []string{"~/docs/note.md"}},
		{"windows", `saved at C:\Users\x\file.pdf`, []string{`C:\Users\x\file.pdf`}},
		{"trailing punct", "see /tmp/x/a.pdf, and /tmp/x/b.pdf.", []string{"/tmp/x/a.pdf", "/tmp/x/b.pdf"}},
		{"bad extension", "run /tmp/x/run.exe now", nil},
		{"relative ignored", "open report.pdf", nil},
		{"dedup", "/tmp/a.png and /tmp/a.png", []string{"/tmp/a.png"}},
		// Bun order: file URLs first, then code spans, then bare
		// absolute paths, each in text order.
		{"order", "see /tmp/z.png and file:///tmp/a.png and `/tmp/m.png`", []string{"/tmp/a.png", "/tmp/m.png", "/tmp/z.png"}},
		{"text ext", "notes in /tmp/x/n.txt and /tmp/x/n.md", []string{"/tmp/x/n.txt", "/tmp/x/n.md"}},
		{"no dot", "see /tmp/x/README", nil},
	}
	for _, tc := range cases {
		got := answerFilePaths(tc.text)
		if len(got) != len(tc.want) {
			t.Fatalf("%s: answerFilePaths = %v, want %v", tc.name, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("%s: answerFilePaths[%d] = %q, want %q", tc.name, i, got[i], tc.want[i])
			}
		}
	}
}

// answerFilesDriver builds a driver whose work dir is dir and whose
// file store is rooted at storeDir, so answer files can be staged
// under a real agent workspace.
func answerFilesDriver(t *testing.T, s *teamapi.SQLStore, dir, storeDir string) *Driver {
	t.Helper()
	f := files.New(storeDir)
	d := New(Options{
		Version: "test",
		WorkDir: dir,
		Store:   s,
		Files:   f,
		Logf:    t.Logf,
		NewClient: func() *acp.Client {
			c := acp.New(os.Args[0], "test")
			c.Stderr = io.Discard
			c.Env = []string{"GO_TURNS_ACP_STUB=1", "GO_TURNS_STUB_MODE=reply"}
			return c
		},
	})
	t.Cleanup(d.Close)
	return d
}

func writeAnswerFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestAttachAnswerFiles(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	storeDir := t.TempDir()
	s := testStore(t)
	d := answerFilesDriver(t, s, workDir, storeDir)
	ws := filepath.Join(workDir, "Agents", "a1")
	report := filepath.Join(ws, "report.pdf")
	writeAnswerFile(t, report, "pdf-bytes")
	shared := filepath.Join(workDir, "notes.txt")
	writeAnswerFile(t, shared, "notes")
	rec := &turnRecord{agentID: "a1"}

	summaries := d.attachAnswerFiles(ctx, rec, "here is "+report+" and "+shared)
	if len(summaries) != 2 {
		t.Fatalf("summaries = %v, want 2", summaries)
	}
	if summaries[0]["name"] != "report.pdf" || summaries[1]["name"] != "notes.txt" {
		t.Fatalf("summaries = %v, want report.pdf + notes.txt", summaries)
	}
	// The workspace files survive (copied, not moved) and the staged
	// copies resolve through the file store.
	for _, path := range []string{report, shared} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("workspace file %s gone: %v", path, err)
		}
	}
	for _, summary := range summaries {
		id, _ := summary["id"].(string)
		if _, err := d.files.Resolve(id); err != nil {
			t.Fatalf("Resolve(%s): %v", id, err)
		}
	}
}

func TestAttachAnswerFilesSkips(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	storeDir := t.TempDir()
	s := testStore(t)
	d := answerFilesDriver(t, s, workDir, storeDir)
	ws := filepath.Join(workDir, "Agents", "a1")

	// Outside the workspace and the work dir.
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "outside.pdf")
	writeAnswerFile(t, outside, "outside")
	// A symlink inside the workspace pointing at a real file.
	target := filepath.Join(ws, "real.png")
	writeAnswerFile(t, target, "png-bytes")
	link := filepath.Join(ws, "link.png")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// Over the 25 MiB cap (sparse, fast).
	big := filepath.Join(ws, "big.pdf")
	f, err := os.Create(big)
	if err != nil {
		t.Fatalf("create big: %v", err)
	}
	if err := f.Truncate(26 * 1024 * 1024); err != nil {
		t.Fatalf("truncate big: %v", err)
	}
	_ = f.Close()
	// An unsupported extension.
	writeAnswerFile(t, filepath.Join(ws, "run.exe"), "exe")

	rec := &turnRecord{agentID: "a1"}
	reply := strings.Join([]string{outside, link, big, filepath.Join(ws, "run.exe")}, " ")
	if got := d.attachAnswerFiles(ctx, rec, reply); len(got) != 0 {
		t.Fatalf("summaries = %v, want none (outside/symlink/big/exe)", got)
	}

	// A basename the turn already attached never rides twice.
	inbound := filepath.Join(ws, "inbound.pdf")
	writeAnswerFile(t, inbound, "inbound-bytes")
	summary, _, fault := d.files.SaveGenerated(inbound)
	if fault != nil {
		t.Fatalf("SaveGenerated inbound: %v", fault)
	}
	inboundID, _ := summary["id"].(string)
	rec = &turnRecord{agentID: "a1", attachments: []Attachment{{ID: inboundID, Name: "inbound.pdf"}}}
	if got := d.attachAnswerFiles(ctx, rec, "again "+inbound); len(got) != 0 {
		t.Fatalf("summaries = %v, want none (basename already attached)", got)
	}

	// Same content under another name is dropped by digest, and the
	// staged copy is deleted again.
	copy := filepath.Join(ws, "copy.pdf")
	writeAnswerFile(t, copy, "inbound-bytes")
	if got := d.attachAnswerFiles(ctx, rec, "copy "+copy); len(got) != 0 {
		t.Fatalf("summaries = %v, want none (same digest as the inbound file)", got)
	}

	// The cap is 10 files. Each file needs distinct content, or
	// the sha256 dedupe collapses them into one.
	var many []string
	for i := 0; i < 11; i++ {
		p := filepath.Join(ws, "f"+string(rune('a'+i))+".txt")
		writeAnswerFile(t, p, "content-"+string(rune('a'+i)))
		many = append(many, p)
	}
	rec = &turnRecord{agentID: "a1"}
	if got := d.attachAnswerFiles(ctx, rec, strings.Join(many, " ")); len(got) != maxAnswerFiles {
		t.Fatalf("summaries = %d, want %d (cap)", len(got), maxAnswerFiles)
	}
}

func TestAttachAnswerFilesQuietAndNoStore(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	d := answerFilesDriver(t, s, t.TempDir(), t.TempDir())
	rec := &turnRecord{agentID: "a1", quiet: true}
	if got := d.attachAnswerFiles(ctx, rec, "see /tmp/x/a.pdf"); len(got) != 0 {
		t.Fatalf("quiet summaries = %v, want none", got)
	}
	nostore := New(Options{Version: "test", WorkDir: t.TempDir(), Store: s, Logf: t.Logf})
	t.Cleanup(nostore.Close)
	if got := nostore.attachAnswerFiles(ctx, &turnRecord{agentID: "a1"}, "see /tmp/x/a.pdf"); len(got) != 0 {
		t.Fatalf("no-store summaries = %v, want none", got)
	}
}

// TestTurnAnswerFilesPersisted is the end-to-end proof: the stub ACP
// echoes the prompt, so a user message naming a workspace file makes
// the reply mention it, and the driver persists the file on the
// assistant message — the same rows discordAnswerFiles reads.
func TestTurnAnswerFilesPersisted(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	storeDir := t.TempDir()
	s := testStore(t)
	d := answerFilesDriver(t, s, workDir, storeDir)
	report := filepath.Join(workDir, "Agents", "a1", "report.pdf")
	writeAnswerFile(t, report, "pdf-bytes")

	turnID, status, reply, err := d.SendMessage(ctx, "a1", "here is "+report, 0)
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if status != StatusCompleted {
		t.Fatalf("status = %q, want completed", status)
	}
	if !strings.Contains(reply, report) {
		t.Fatalf("reply = %q, want the path echoed", reply)
	}
	rows, err := s.TurnMessages(ctx, "th1", turnID)
	if err != nil {
		t.Fatalf("TurnMessages: %v", err)
	}
	var assistant map[string]any
	for _, row := range rows {
		if row.Author != "assistant" {
			continue
		}
		if err := json.Unmarshal([]byte(row.MessageJSON), &assistant); err != nil {
			t.Fatalf("assistant JSON: %v", err)
		}
	}
	if assistant == nil {
		t.Fatalf("rows = %+v, want an assistant message", rows)
	}
	atts, _ := assistant["attachments"].([]any)
	if len(atts) != 1 {
		t.Fatalf("assistant attachments = %v, want 1", assistant["attachments"])
	}
	att, _ := atts[0].(map[string]any)
	id, _ := att["id"].(string)
	if att["name"] != "report.pdf" || id == "" {
		t.Fatalf("attachment = %v, want report.pdf with an id", att)
	}
	if _, err := d.files.Resolve(id); err != nil {
		t.Fatalf("Resolve answer file %s: %v", id, err)
	}
	// The workspace original is still there.
	if _, err := os.Stat(report); err != nil {
		t.Fatalf("workspace file gone: %v", err)
	}
}

// TestTurnWithoutAnswerFilesPersistsPlainly proves the no-file path
// is byte-identical to before: a reply without paths persists the
// assistant message with no attachments key.
func TestTurnWithoutAnswerFilesPersistsPlainly(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	d := answerFilesDriver(t, s, t.TempDir(), t.TempDir())
	turnID, _, _, err := d.SendMessage(ctx, "a1", "hello", 0)
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	rows, err := s.TurnMessages(ctx, "th1", turnID)
	if err != nil {
		t.Fatalf("TurnMessages: %v", err)
	}
	for _, row := range rows {
		if row.Author != "assistant" {
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal([]byte(row.MessageJSON), &msg); err != nil {
			t.Fatalf("assistant JSON: %v", err)
		}
		if _, ok := msg["attachments"]; ok {
			t.Fatalf("assistant message = %v, want no attachments key", msg)
		}
	}
}
