package connectors

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

// discordCDNFixture is a fake Discord CDN: it serves fileBody bytes
// for any /attachments/ path (or a 500 when fileErr), records every
// request it sees, and never requires auth — the signed CDN URL
// carries no Authorization header.
type discordCDNFixture struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	requests []discordCDNRequest
}

type discordCDNRequest struct {
	method string
	path   string
	auth   string
}

func newDiscordCDNFixture(t *testing.T, fileBody []byte, fileErr bool) *discordCDNFixture {
	t.Helper()
	f := &discordCDNFixture{t: t}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, discordCDNRequest{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization")})
		f.mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/attachments/") {
			if fileErr {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", fmt.Sprint(len(fileBody)))
			_, _ = w.Write(fileBody)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *discordCDNFixture) url(path string) string {
	return f.srv.URL + path
}

func (f *discordCDNFixture) client() *http.Client {
	return &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (f *discordCDNFixture) recordedRequests() []discordCDNRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]discordCDNRequest, len(f.requests))
	copy(out, f.requests)
	return out
}

// newFileDiscordRegistry builds a Discord transport registry whose
// fake CDN serves fileBody bytes for any /attachments/ path (or a
// 500 when fileErr) and whose file store stages downloads as
// drafts. The registry's download client points at the fake CDN,
// like the daemon wires the real file store (the production client
// and CDN trust are the driver's defaults).
func newFileDiscordRegistry(t *testing.T, fileBody []byte, fileErr bool) (*Registry, *discordCDNFixture, *fakeThreadRunner) {
	t.Helper()
	r, _, _, threadRunner, _ := newDiscordTransportRegistry(t)
	f := newDiscordCDNFixture(t, fileBody, fileErr)
	r.Files = files.New(t.TempDir())
	r.DiscordDownloadClient = f.client()
	r.DiscordDownloadBaseURL = f.srv.URL
	return r, f, threadRunner
}

// discordFileMessage is a Discord message carrying one attached file.
func discordFileMessage(url, name, mime string, size float64, text string) map[string]any {
	return map[string]any{
		// A real Discord message id is a snowflake: the transport
		// feeds it to History, whose strict decode rejects "m1".
		"id": discordTestSnowflake(discordTestBaseMS), "channelId": testDiscordChannelID, "authorId": "u1",
		"authorName": "Deivi", "content": text, "sentAt": "2026-12-09T00:00:00Z",
		"attachments": []any{map[string]any{
			"id": "a1", "filename": name, "contentType": mime,
			"size": size, "url": url,
		}},
	}
}

// deliverDiscordFileMessage feeds one file-carrying message to the transport.
func deliverDiscordFileMessage(t *testing.T, r *Registry, message map[string]any) {
	t.Helper()
	r.HandleDiscordDelivery(context.Background(), discordMessageDelivery(testDiscordGuildID, message))
}

func TestDiscordDownloadOK(t *testing.T) {
	f := newDiscordCDNFixture(t, []byte("discord-bytes"), false)
	driver := &DiscordDriver{downloadClient: f.client(), downloadBaseURL: f.srv.URL}
	dest := t.TempDir() + "/report.pdf"
	if err := driver.Download(context.Background(), f.url("/attachments/1/report.pdf"), dest, 100); err != nil {
		t.Fatalf("Download: %v", err)
	}
	raw, err := os.ReadFile(dest)
	if err != nil || string(raw) != "discord-bytes" {
		t.Fatalf("dest = %q, %v, want discord-bytes", raw, err)
	}
	info, err := os.Stat(dest)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("dest mode = %v, %v, want 0600", info.Mode(), err)
	}
	// The signed CDN URL carries no Authorization header: the
	// download is a plain GET, unlike Slack's Bearer token.
	reqs := f.recordedRequests()
	if len(reqs) != 1 || reqs[0].auth != "" {
		t.Fatalf("requests = %+v, want one request with no auth", reqs)
	}
}

func TestDiscordDownloadUntrusted(t *testing.T) {
	f := newDiscordCDNFixture(t, nil, false)
	driver := &DiscordDriver{downloadClient: f.client(), downloadBaseURL: f.srv.URL}
	dest := t.TempDir() + "/x"
	for _, url := range []string{
		"http://127.0.0.1/attachments/1/x",
		"https://evil.example.com/attachments/1/x",
		"https://cdn.discordapp.com.evil.example.com/attachments/1/x",
		"not a url",
	} {
		err := driver.Download(context.Background(), url, dest, 100)
		var apiErr *ingress.DiscordAPIError
		if !errors.As(err, &apiErr) || apiErr.Code != "untrusted_file_url" {
			t.Fatalf("Download(%q) = %v, want untrusted_file_url", url, err)
		}
	}
	if len(f.recordedRequests()) != 0 {
		t.Fatalf("requests = %d, want 0", len(f.recordedRequests()))
	}
}

func TestDiscordDownloadRedirect(t *testing.T) {
	f := newDiscordCDNFixture(t, nil, false)
	// One server, relative redirect resolved against the current URL.
	relocated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/attachments/1/report.pdf":
			w.Header().Set("Location", "/attachments/2/report.pdf")
			w.WriteHeader(http.StatusFound)
		case "/attachments/2/report.pdf":
			_, _ = w.Write([]byte("discord-bytes"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(relocated.Close)
	driver := &DiscordDriver{downloadClient: f.client(), downloadBaseURL: relocated.URL}
	dest := t.TempDir() + "/report.pdf"
	if err := driver.Download(context.Background(), relocated.URL+"/attachments/1/report.pdf", dest, 100); err != nil {
		t.Fatalf("Download with redirect: %v", err)
	}
	raw, _ := os.ReadFile(dest)
	if string(raw) != "discord-bytes" {
		t.Fatalf("dest = %q, want discord-bytes", raw)
	}
}

func TestDiscordDownloadRedirectErrors(t *testing.T) {
	// Four redirects: Bun follows at most 3.
	loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/attachments/loop")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(loop.Close)
	driver := &DiscordDriver{downloadClient: &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}, downloadBaseURL: loop.URL}
	err := driver.Download(context.Background(), loop.URL+"/attachments/loop", t.TempDir()+"/x", 100)
	var apiErr *ingress.DiscordAPIError
	if !errors.As(err, &apiErr) || apiErr.Code != "redirect" {
		t.Fatalf("Download loop = %v, want redirect", err)
	}
	// A redirect to an untrusted host fails on the next hop.
	f := newDiscordCDNFixture(t, nil, false)
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://evil.example.com/attachments/1/x")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(evil.Close)
	driver = &DiscordDriver{downloadClient: f.client(), downloadBaseURL: evil.URL}
	err = driver.Download(context.Background(), evil.URL+"/attachments/1/x", t.TempDir()+"/x", 100)
	if !errors.As(err, &apiErr) || apiErr.Code != "untrusted_file_url" {
		t.Fatalf("Download to untrusted = %v, want untrusted_file_url", err)
	}
	// A redirect without a Location fails too.
	bare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(bare.Close)
	driver = &DiscordDriver{downloadClient: f.client(), downloadBaseURL: bare.URL}
	err = driver.Download(context.Background(), bare.URL+"/attachments/1/x", t.TempDir()+"/x", 100)
	if !errors.As(err, &apiErr) || apiErr.Code != "redirect" {
		t.Fatalf("Download without location = %v, want redirect", err)
	}
}

func TestDiscordDownloadHTTPError(t *testing.T) {
	f := newDiscordCDNFixture(t, nil, false)
	driver := &DiscordDriver{downloadClient: f.client(), downloadBaseURL: f.srv.URL}
	dest := t.TempDir() + "/x"
	err := driver.Download(context.Background(), f.url("/nope"), dest, 100)
	var apiErr *ingress.DiscordAPIError
	if !errors.As(err, &apiErr) || apiErr.Code != "http_404" {
		t.Fatalf("Download 404 = %v, want http_404", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("dest exists after a failed download")
	}
}

func TestDiscordDownloadTooLarge(t *testing.T) {
	// A content-length above the cap fails without creating the file.
	f := newDiscordCDNFixture(t, nil, false)
	oversized := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("small"))
	}))
	t.Cleanup(oversized.Close)
	driver := &DiscordDriver{downloadClient: f.client(), downloadBaseURL: oversized.URL}
	dest := t.TempDir() + "/x"
	err := driver.Download(context.Background(), oversized.URL+"/attachments/1/x", dest, 10)
	if !errors.Is(err, ErrDiscordFileTooLarge) {
		t.Fatalf("Download content-length = %v, want ErrDiscordFileTooLarge", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("dest exists after a too-large download")
	}
	// A chunked body (no content-length) that overflows the cap
	// fails and removes the partial file.
	chunked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("0123456789abcdef"))
	}))
	t.Cleanup(chunked.Close)
	driver = &DiscordDriver{downloadClient: f.client(), downloadBaseURL: chunked.URL}
	dest = t.TempDir() + "/y"
	if err := os.WriteFile(dest, []byte("previous"), 0o600); err != nil {
		t.Fatalf("seed dest: %v", err)
	}
	err = driver.Download(context.Background(), chunked.URL+"/attachments/1/x", dest, 10)
	if !errors.Is(err, ErrDiscordFileTooLarge) {
		t.Fatalf("Download streaming = %v, want ErrDiscordFileTooLarge", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("dest exists after a streaming overflow")
	}
}

func TestDiscordFilesDownloadsToDraft(t *testing.T) {
	r, f, threadRunner := newFileDiscordRegistry(t, []byte("discord-file-bytes"), false)
	deliverDiscordFileMessage(t, r, discordFileMessage(f.url("/attachments/1/report.pdf"), "report.pdf", "application/pdf", 18, ""))
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	// No text: the file name rides as the message text (the Go
	// fallback), and the downloaded file rides as a draft.
	if threadRunner.calls[0].text != "(Attached files: report.pdf)" {
		t.Fatalf("turn text = %q, want the attached-files line", threadRunner.calls[0].text)
	}
	if len(threadRunner.calls[0].draftIDs) != 1 {
		t.Fatalf("drafts = %v, want 1 draft", threadRunner.calls[0].draftIDs)
	}
	if got := draftBytes(t, r, threadRunner.calls[0].draftIDs[0]); string(got) != "discord-file-bytes" {
		t.Fatalf("draft bytes = %q, want the downloaded bytes", got)
	}
	// The download went to the CDN with no Authorization header.
	var downloads int
	for _, req := range f.recordedRequests() {
		if req.path == "/attachments/1/report.pdf" {
			downloads++
			if req.auth != "" {
				t.Fatalf("download auth = %q, want none", req.auth)
			}
		}
	}
	if downloads != 1 {
		t.Fatalf("downloads = %d, want 1", downloads)
	}
}

func TestDiscordFilesDocumentWithCaption(t *testing.T) {
	r, f, threadRunner := newFileDiscordRegistry(t, []byte("discord-file-bytes"), false)
	deliverDiscordFileMessage(t, r, discordFileMessage(f.url("/attachments/1/report.pdf"), "report.pdf", "application/pdf", 18, "look at this"))
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	if threadRunner.calls[0].text != "look at this" {
		t.Fatalf("turn text = %q, want the caption", threadRunner.calls[0].text)
	}
	if len(threadRunner.calls[0].draftIDs) != 1 {
		t.Fatalf("drafts = %v, want 1 draft", threadRunner.calls[0].draftIDs)
	}
	if got := draftBytes(t, r, threadRunner.calls[0].draftIDs[0]); string(got) != "discord-file-bytes" {
		t.Fatalf("draft bytes = %q, want the downloaded bytes", got)
	}
}

func TestDiscordFilesTooLargeStaysNameOnly(t *testing.T) {
	r, f, threadRunner := newFileDiscordRegistry(t, []byte("discord-file-bytes"), false)
	deliverDiscordFileMessage(t, r, discordFileMessage(f.url("/attachments/1/big.bin"), "big.bin", "application/octet-stream", 200*1024*1024, ""))
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	if len(threadRunner.calls[0].draftIDs) != 0 {
		t.Fatalf("drafts = %v, want none", threadRunner.calls[0].draftIDs)
	}
	// The turn still runs, with the name and the Bun note saying
	// the file did not arrive because it is too large.
	want := "(Attached files: big.bin)\n\n(Files that did not arrive: big.bin (too large))"
	if threadRunner.calls[0].text != want {
		t.Fatalf("turn text = %q, want %q", threadRunner.calls[0].text, want)
	}
	for _, req := range f.recordedRequests() {
		if strings.HasPrefix(req.path, "/attachments/") {
			t.Fatalf("download attempted for a too-large file: %+v", req)
		}
	}
}

func TestDiscordFilesDownloadFailureStaysNameOnly(t *testing.T) {
	r, f, threadRunner := newFileDiscordRegistry(t, nil, true)
	deliverDiscordFileMessage(t, r, discordFileMessage(f.url("/attachments/1/report.pdf"), "report.pdf", "application/pdf", 18, ""))
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	if len(threadRunner.calls[0].draftIDs) != 0 {
		t.Fatalf("drafts = %v, want none", threadRunner.calls[0].draftIDs)
	}
	if !strings.Contains(threadRunner.calls[0].text, "(the download failed; the sender can send it again)") {
		t.Fatalf("turn text = %q, want the download-failed note", threadRunner.calls[0].text)
	}
}

func TestDiscordFilesCapAtTen(t *testing.T) {
	r, f, _ := newFileDiscordRegistry(t, []byte("discord-file-bytes"), false)
	// One message carries few files in practice, so the 10-file cap
	// is exercised at the helper level with eleven files, like a
	// message batch.
	inbound := make([]discordInboundFile, 0, 11)
	for i := 1; i <= 11; i++ {
		inbound = append(inbound, discordInboundFile{
			id: fmt.Sprintf("a%02d", i), name: fmt.Sprintf("f%02d.bin", i),
			mimeType: "application/octet-stream", size: 11,
			url: f.url(fmt.Sprintf("/attachments/%02d/f%02d.bin", i, i)),
		})
	}
	draftIDs, skipped := r.discordDownloadFiles(context.Background(), &MessagingConnection{WorkspaceID: testDiscordGuildID}, inbound, nil)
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

func TestDiscordFilesWithoutFileStoreStaysNameOnly(t *testing.T) {
	// No file store wired (the registry as
	// newDiscordTransportRegistry builds it): the file stays a name
	// in the text and no download is attempted.
	r, _, _, threadRunner, _ := newDiscordTransportRegistry(t)
	deliverDiscordFileMessage(t, r, discordFileMessage("https://cdn.discordapp.com/attachments/1/report.pdf", "report.pdf", "application/pdf", 18, ""))
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	if threadRunner.calls[0].text != "(Attached files: report.pdf)" {
		t.Fatalf("turn text = %q, want the file-names fallback", threadRunner.calls[0].text)
	}
	if len(threadRunner.calls[0].draftIDs) != 0 {
		t.Fatalf("drafts = %v, want none", threadRunner.calls[0].draftIDs)
	}
}
