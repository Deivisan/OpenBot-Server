package connectors

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// newFileSlackRegistry builds a Slack transport registry whose fake
// Slack server serves fileBody bytes for any /files/ path and the
// ok envelope for /api/ calls (the daemon wires the real file store
// and SlackWebAPI). With fileErr every file download fails with a
// 500 instead.
func newFileSlackRegistry(t *testing.T, fileBody []byte, fileErr bool) (*Registry, *slackAPIFixture, *fakeTurnRunner) {
	t.Helper()
	r := NewRegistry()
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if strings.HasPrefix(r.URL.Path, "/files/") {
			if fileErr {
				writeSlackJSON(w, http.StatusInternalServerError, `{"ok":false,"error":"internal_error"}`)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", fmt.Sprint(len(fileBody)))
			_, _ = w.Write(fileBody)
			return
		}
		writeSlackJSON(w, http.StatusOK, `{"ok":true,"ts":"1700000000.000300"}`)
	})
	r.SlackAPI = f.api
	r.Files = files.New(t.TempDir())
	agentID := "agent-1"
	r.connections[PlatformSlack] = map[string]*MessagingConnection{
		testSlackTeamID: {
			WorkspaceID:         testSlackTeamID,
			Platform:            PlatformSlack,
			Enabled:             true,
			State:               "connected",
			WorkspaceName:       "Workspace",
			BotUserID:           strPtr(testSlackBotUserID),
			OrchestratorAgentID: &agentID,
		},
	}
	r.tokens[PlatformSlack] = map[string]string{testSlackTeamID: "xoxb-test"}
	r.slackAppIDs[testSlackTeamID] = testSlackAppID
	turns := &fakeTurnRunner{reply: "the answer", status: "completed"}
	r.TurnRunner = turns.run
	return r, f, turns
}

// slackFileEvent is a DM message event carrying one attached file.
func slackFileEvent(fileURL, name, mime string, size float64, text string) map[string]any {
	event := slackMessageEvent(testSlackChannelID, "U1", text)
	event["channel_type"] = "im"
	event["files"] = []any{map[string]any{
		"id": "F1", "name": name, "mimetype": mime, "size": size,
		"url_private_download": fileURL,
	}}
	return event
}

// deliverSlackFileEvent feeds one file-carrying DM to the transport.
func deliverSlackFileEvent(t *testing.T, r *Registry, event map[string]any) {
	t.Helper()
	ans := r.HandleSlackDelivery(context.Background(), ingressSlackDelivery(testSlackTeamID, "events", slackEventsDelivery(testSlackTeamID, event)))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200", ans.Status)
	}
}

func TestSlackDownloadOK(t *testing.T) {
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if r.URL.Path != "/files/F1" {
			t.Errorf("download path = %q, want /files/F1", r.URL.Path)
		}
		w.Header().Set("Content-Length", "11")
		_, _ = w.Write([]byte("slack-bytes"))
	})
	dest := t.TempDir() + "/report.pdf"
	if err := f.api.Download(context.Background(), "xoxb-test", f.api.baseURL+"/files/F1", dest, 100); err != nil {
		t.Fatalf("Download: %v", err)
	}
	raw, err := os.ReadFile(dest)
	if err != nil || string(raw) != "slack-bytes" {
		t.Fatalf("dest = %q, %v, want slack-bytes", raw, err)
	}
	info, err := os.Stat(dest)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("dest mode = %v, %v, want 0600", info.Mode(), err)
	}
	reqs := f.recordedRequests()
	if len(reqs) != 1 || reqs[0].auth != "Bearer xoxb-test" {
		t.Fatalf("requests = %+v, want one Bearer call", reqs)
	}
}

func TestSlackDownloadUntrusted(t *testing.T) {
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		t.Error("untrusted URL must never be fetched")
	})
	dest := t.TempDir() + "/x"
	for _, url := range []string{
		"http://127.0.0.1/files/F1",
		"https://evil.example.com/files/F1",
		"https://files.slack.com.evil.example.com/files/F1",
		"not a url",
	} {
		err := f.api.Download(context.Background(), "xoxb-test", url, dest, 100)
		var apiErr *SlackAPIError
		if !errors.As(err, &apiErr) || apiErr.Code != "untrusted_file_url" {
			t.Fatalf("Download(%q) = %v, want untrusted_file_url", url, err)
		}
	}
	if len(f.recordedRequests()) != 0 {
		t.Fatalf("requests = %d, want 0", len(f.recordedRequests()))
	}
}

func TestSlackDownloadRedirect(t *testing.T) {
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		switch r.URL.Path {
		case "/files/F1":
			// Relative redirect, resolved against the current URL.
			w.Header().Set("Location", "/files/F2")
			w.WriteHeader(http.StatusFound)
		case "/files/F2":
			_, _ = w.Write([]byte("slack-bytes"))
		}
	})
	dest := t.TempDir() + "/report.pdf"
	if err := f.api.Download(context.Background(), "xoxb-test", f.api.baseURL+"/files/F1", dest, 100); err != nil {
		t.Fatalf("Download with redirect: %v", err)
	}
	raw, _ := os.ReadFile(dest)
	if string(raw) != "slack-bytes" {
		t.Fatalf("dest = %q, want slack-bytes", raw)
	}
}

func TestSlackDownloadRedirectErrors(t *testing.T) {
	// Four redirects: Bun follows at most 3.
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		w.Header().Set("Location", "/files/loop")
		w.WriteHeader(http.StatusFound)
	})
	err := f.api.Download(context.Background(), "xoxb-test", f.api.baseURL+"/files/loop", t.TempDir()+"/x", 100)
	var apiErr *SlackAPIError
	if !errors.As(err, &apiErr) || apiErr.Code != "redirect" {
		t.Fatalf("Download loop = %v, want redirect", err)
	}
	// A redirect to an untrusted host fails on the next hop.
	g := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		w.Header().Set("Location", "https://evil.example.com/files/F1")
		w.WriteHeader(http.StatusFound)
	})
	err = g.api.Download(context.Background(), "xoxb-test", g.api.baseURL+"/files/F1", t.TempDir()+"/x", 100)
	if !errors.As(err, &apiErr) || apiErr.Code != "untrusted_file_url" {
		t.Fatalf("Download to untrusted = %v, want untrusted_file_url", err)
	}
	// A redirect without a Location fails too.
	h := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		w.WriteHeader(http.StatusFound)
	})
	err = h.api.Download(context.Background(), "xoxb-test", h.api.baseURL+"/files/F1", t.TempDir()+"/x", 100)
	if !errors.As(err, &apiErr) || apiErr.Code != "redirect" {
		t.Fatalf("Download without location = %v, want redirect", err)
	}
}

func TestSlackDownloadHTTPError(t *testing.T) {
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		w.WriteHeader(http.StatusNotFound)
	})
	dest := t.TempDir() + "/x"
	err := f.api.Download(context.Background(), "xoxb-test", f.api.baseURL+"/files/F1", dest, 100)
	var apiErr *SlackAPIError
	if !errors.As(err, &apiErr) || apiErr.Code != "http_404" {
		t.Fatalf("Download 404 = %v, want http_404", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("dest exists after a failed download")
	}
}

func TestSlackDownloadTooLarge(t *testing.T) {
	// A content-length above the cap fails without creating the file.
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("small"))
	})
	dest := t.TempDir() + "/x"
	err := f.api.Download(context.Background(), "xoxb-test", f.api.baseURL+"/files/F1", dest, 10)
	if !errors.Is(err, ErrSlackFileTooLarge) {
		t.Fatalf("Download content-length = %v, want ErrSlackFileTooLarge", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("dest exists after a too-large download")
	}
	// A chunked body (no content-length) that overflows the cap
	// fails and removes the partial file.
	g := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		_, _ = w.Write([]byte("0123456789abcdef"))
	})
	dest = t.TempDir() + "/y"
	if err := os.WriteFile(dest, []byte("previous"), 0o600); err != nil {
		t.Fatalf("seed dest: %v", err)
	}
	err = g.api.Download(context.Background(), "xoxb-test", g.api.baseURL+"/files/F1", dest, 10)
	if !errors.Is(err, ErrSlackFileTooLarge) {
		t.Fatalf("Download streaming = %v, want ErrSlackFileTooLarge", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("dest exists after a streaming overflow")
	}
}

func TestSlackFilesDownloadsToDraft(t *testing.T) {
	r, f, turns := newFileSlackRegistry(t, []byte("slack-file-bytes"), false)
	deliverSlackFileEvent(t, r, slackFileEvent(f.api.baseURL+"/files/F1", "report.pdf", "application/pdf", 16, ""))
	waitFor(t, func() bool { return len(turns.calls) == 1 })
	// No text: the file name rides as the message text (the Go
	// fallback), and the downloaded file rides as a draft.
	if turns.calls[0].text != "(Attached files: report.pdf)" {
		t.Fatalf("turn text = %q, want the attached-files line", turns.calls[0].text)
	}
	if len(turns.calls[0].draftIDs) != 1 {
		t.Fatalf("drafts = %v, want 1 draft", turns.calls[0].draftIDs)
	}
	if got := draftBytes(t, r, turns.calls[0].draftIDs[0]); string(got) != "slack-file-bytes" {
		t.Fatalf("draft bytes = %q, want the downloaded bytes", got)
	}
	// The download went to the file host with the bot token.
	var downloads int
	for _, req := range f.recordedRequests() {
		if req.path == "/files/F1" {
			downloads++
			if req.auth != "Bearer xoxb-test" {
				t.Fatalf("download auth = %q, want the bot token", req.auth)
			}
		}
	}
	if downloads != 1 {
		t.Fatalf("downloads = %d, want 1", downloads)
	}
}

func TestSlackFilesDocumentWithCaption(t *testing.T) {
	r, _, turns := newFileSlackRegistry(t, []byte("slack-file-bytes"), false)
	// The fixture URL is needed for the event; rebuild it from the
	// registry's own client.
	url := r.SlackAPI.baseURL + "/files/F1"
	deliverSlackFileEvent(t, r, slackFileEvent(url, "report.pdf", "application/pdf", 16, "look at this"))
	waitFor(t, func() bool { return len(turns.calls) == 1 })
	if turns.calls[0].text != "look at this" {
		t.Fatalf("turn text = %q, want the caption", turns.calls[0].text)
	}
	if len(turns.calls[0].draftIDs) != 1 {
		t.Fatalf("drafts = %v, want 1 draft", turns.calls[0].draftIDs)
	}
	if got := draftBytes(t, r, turns.calls[0].draftIDs[0]); string(got) != "slack-file-bytes" {
		t.Fatalf("draft bytes = %q, want the downloaded bytes", got)
	}
}

func TestSlackFilesTooLargeStaysNameOnly(t *testing.T) {
	r, f, turns := newFileSlackRegistry(t, []byte("slack-file-bytes"), false)
	deliverSlackFileEvent(t, r, slackFileEvent(f.api.baseURL+"/files/F1", "big.bin", "application/octet-stream", 200*1024*1024, ""))
	waitFor(t, func() bool { return len(turns.calls) == 1 })
	if len(turns.calls[0].draftIDs) != 0 {
		t.Fatalf("drafts = %v, want none", turns.calls[0].draftIDs)
	}
	// The turn still runs, with the name and the Bun note saying
	// the file did not arrive because it is too large.
	want := "(Attached files: big.bin)\n\n(Files that did not arrive: big.bin (too large))"
	if turns.calls[0].text != want {
		t.Fatalf("turn text = %q, want %q", turns.calls[0].text, want)
	}
	for _, req := range f.recordedRequests() {
		if strings.HasPrefix(req.path, "/files/") {
			t.Fatalf("download attempted for a too-large file: %+v", req)
		}
	}
}

func TestSlackFilesDownloadFailureStaysNameOnly(t *testing.T) {
	r, f, turns := newFileSlackRegistry(t, nil, true)
	deliverSlackFileEvent(t, r, slackFileEvent(f.api.baseURL+"/files/F1", "report.pdf", "application/pdf", 16, ""))
	waitFor(t, func() bool { return len(turns.calls) == 1 })
	if len(turns.calls[0].draftIDs) != 0 {
		t.Fatalf("drafts = %v, want none", turns.calls[0].draftIDs)
	}
	if !strings.Contains(turns.calls[0].text, "(the download failed; the sender can send it again)") {
		t.Fatalf("turn text = %q, want the download-failed note", turns.calls[0].text)
	}
}

func TestSlackFilesCapAtTen(t *testing.T) {
	r, _, _ := newFileSlackRegistry(t, []byte("slack-file-bytes"), false)
	// One event carries few files in practice, so the 10-file cap
	// is exercised at the helper level with eleven files, like a
	// message batch.
	inbound := make([]slackInboundFile, 0, 11)
	for i := 1; i <= 11; i++ {
		inbound = append(inbound, slackInboundFile{
			id: fmt.Sprintf("F%02d", i), name: fmt.Sprintf("f%02d.bin", i),
			mimeType: "application/octet-stream", size: 11,
			url: r.SlackAPI.baseURL + fmt.Sprintf("/files/F%02d", i),
		})
	}
	draftIDs, skipped := r.slackDownloadFiles(context.Background(), &MessagingConnection{WorkspaceID: testSlackTeamID}, inbound)
	if len(draftIDs) != 10 {
		t.Fatalf("drafts = %d, want 10", len(draftIDs))
	}
	if len(skipped) != 1 || skipped[0].name != "f11.bin" || skipped[0].reason != "more than 10 files" {
		t.Fatalf("skipped = %+v, want f11.bin / %q", skipped, "more than 10 files")
	}
	if note := missingFilesNote(skipped); note != "(Files that did not arrive: f11.bin (more than 10 files))" {
		t.Fatalf("note = %q, want the Bun missing-files shape", note)
	}
}

func TestSlackFilesWithoutSeamsStaysNameOnly(t *testing.T) {
	// No file store wired (the registry as newSlackTransportRegistry
	// builds it): the file stays a name in the text and no download
	// is attempted.
	r, f, turns := newSlackTransportRegistry(t)
	deliverSlackFileEvent(t, r, slackFileEvent(f.api.baseURL+"/files/F1", "report.pdf", "application/pdf", 16, ""))
	waitFor(t, func() bool { return len(turns.calls) == 1 })
	if turns.calls[0].text != "(Attached files: report.pdf)" {
		t.Fatalf("turn text = %q, want the attached-files line", turns.calls[0].text)
	}
	if len(turns.calls[0].draftIDs) != 0 {
		t.Fatalf("drafts = %v, want none", turns.calls[0].draftIDs)
	}
	for _, req := range f.recordedRequests() {
		if strings.HasPrefix(req.path, "/files/") {
			t.Fatalf("download attempted without a file store: %+v", req)
		}
	}
}

func TestSlackFilesThreadRunnerGetsDrafts(t *testing.T) {
	r, f, turns := newFileSlackRegistry(t, []byte("slack-file-bytes"), false)
	threads := &fakeMessagingThreads{}
	threadRunner := &fakeThreadRunner{reply: "ok", status: "completed"}
	r.MessagingThreads = threads
	r.TurnRunnerToThread = threadRunner.run
	deliverSlackFileEvent(t, r, slackFileEvent(f.api.baseURL+"/files/F1", "report.pdf", "application/pdf", 16, ""))
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	if len(threadRunner.calls[0].draftIDs) != 1 {
		t.Fatalf("thread drafts = %v, want 1 draft", threadRunner.calls[0].draftIDs)
	}
	if got := draftBytes(t, r, threadRunner.calls[0].draftIDs[0]); string(got) != "slack-file-bytes" {
		t.Fatalf("draft bytes = %q, want the downloaded bytes", got)
	}
	if len(turns.calls) != 0 {
		t.Fatalf("legacy turns = %d, want 0 (thread runner served it)", len(turns.calls))
	}
}
