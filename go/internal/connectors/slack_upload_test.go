package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// slackUploadBytesCall is one POST the fake Slack upload URL saw.
type slackUploadBytesCall struct {
	contentType string
	body        string
}

// slackUploadFixture is a fake Slack Web API that answers the
// external-upload flow: getUploadURLExternal hands out an upload
// URL on the same server, the upload URL records the bytes, and
// completeUploadExternal closes the upload. The knobs script the
// failure of one step at a time.
type slackUploadFixture struct {
	api *slackAPIFixture
	// getUploadURLBody answers files.getUploadURLExternal ("" =
	// a working URL + file id); uploadStatus is the status of
	// the byte upload (0 = 200); completeBody answers
	// files.completeUploadExternal ("" = ok).
	getUploadURLBody string
	uploadStatus     int
	completeBody     string
	uploads          []slackUploadBytesCall
}

func newSlackUploadFixture(t *testing.T) *slackUploadFixture {
	t.Helper()
	fx := &slackUploadFixture{}
	var f *slackAPIFixture
	f = newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		switch r.URL.Path {
		case "/api/files.getUploadURLExternal":
			if fx.getUploadURLBody != "" {
				writeSlackJSON(w, http.StatusOK, fx.getUploadURLBody)
				return
			}
			writeSlackJSON(w, http.StatusOK, fmt.Sprintf(`{"ok":true,"upload_url":%q,"file_id":"F1"}`, f.api.baseURL+"/upload"))
		case "/upload":
			body, _ := io.ReadAll(r.Body)
			_ = r.Body.Close()
			fx.uploads = append(fx.uploads, slackUploadBytesCall{contentType: r.Header.Get("Content-Type"), body: string(body)})
			status := fx.uploadStatus
			if status == 0 {
				status = http.StatusOK
			}
			writeSlackJSON(w, status, `{"ok":true}`)
		case "/api/files.completeUploadExternal":
			if fx.completeBody != "" {
				writeSlackJSON(w, http.StatusOK, fx.completeBody)
				return
			}
			writeSlackJSON(w, http.StatusOK, `{"ok":true}`)
		case "/api/conversations.open":
			writeSlackJSON(w, http.StatusOK, `{"ok":true,"channel":{"id":"D123"}}`)
		default:
			writeSlackJSON(w, http.StatusOK, `{"ok":true,"ts":"1700000000.000300"}`)
		}
	})
	fx.api = f
	return fx
}

// slackUploadDriver builds a Slack driver over the fixture's API,
// with the byte-upload seam wired.
func (fx *slackUploadFixture) driver(t *testing.T) *SlackDriver {
	t.Helper()
	call := func(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
		return fx.api.api.Call(ctx, "xoxb-test", method, params)
	}
	driver := NewSlackDriver(testSlackTeamID, "Workspace", testSlackBotUserID, "B1", testSlackAppID, call, t.Logf)
	driver.uploadBytes = fx.api.api.UploadBytes
	return driver
}

func slackUploadFile(t *testing.T, name string, bytes []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, bytes, 0o600); err != nil {
		t.Fatalf("write upload file: %v", err)
	}
	return path
}

// slackFormField decodes one form-encoded request body.
func slackFormField(t *testing.T, body, field string) string {
	t.Helper()
	values, err := url.ParseQuery(body)
	if err != nil {
		t.Fatalf("parse form body %q: %v", body, err)
	}
	return values.Get(field)
}

func TestSlackDriverUploadAfterText(t *testing.T) {
	ctx := context.Background()
	fx := newSlackUploadFixture(t)
	driver := fx.driver(t)
	path := slackUploadFile(t, "report.txt", []byte("hello"))
	skipped := driver.Upload(ctx, testSlackChannelID, "", []messagingAnswerFile{{Path: path, Name: "report.txt", MIMEType: "text/plain"}})
	if len(skipped) != 0 {
		t.Fatalf("skipped = %v, want none", skipped)
	}
	reqs := fx.api.recordedRequests()
	var getURL, complete *slackAPIRequest
	for i := range reqs {
		switch reqs[i].path {
		case "/api/files.getUploadURLExternal":
			getURL = &reqs[i]
		case "/api/files.completeUploadExternal":
			complete = &reqs[i]
		}
	}
	if getURL == nil {
		t.Fatal("no files.getUploadURLExternal call")
	}
	if got := slackFormField(t, getURL.body, "filename"); got != "report.txt" {
		t.Fatalf("getUploadURLExternal filename = %q, want report.txt", got)
	}
	if got := slackFormField(t, getURL.body, "length"); got != "5" {
		t.Fatalf("getUploadURLExternal length = %q, want 5", got)
	}
	if len(fx.uploads) != 1 {
		t.Fatalf("byte uploads = %d, want 1", len(fx.uploads))
	}
	if fx.uploads[0].body != "hello" || fx.uploads[0].contentType != "text/plain" {
		t.Fatalf("byte upload = %+v, want hello as text/plain", fx.uploads[0])
	}
	if complete == nil {
		t.Fatal("no files.completeUploadExternal call")
	}
	if got := slackFormField(t, complete.body, "channel_id"); got != testSlackChannelID {
		t.Fatalf("complete channel_id = %q, want %s", got, testSlackChannelID)
	}
	if got := slackFormField(t, complete.body, "thread_ts"); got != "" {
		t.Fatalf("complete thread_ts = %q, want empty (top-level post)", got)
	}
	var completed []map[string]any
	if err := json.Unmarshal([]byte(slackFormField(t, complete.body, "files")), &completed); err != nil {
		t.Fatalf("complete files: %v", err)
	}
	if len(completed) != 1 || completed[0]["id"] != "F1" || completed[0]["title"] != "report.txt" {
		t.Fatalf("complete files = %v, want [{id F1 title report.txt}]", completed)
	}
}

func TestSlackDriverUploadThreadAndDM(t *testing.T) {
	ctx := context.Background()
	fx := newSlackUploadFixture(t)
	driver := fx.driver(t)
	path := slackUploadFile(t, "report.txt", []byte("hello"))

	// A threaded answer completes the upload in the thread.
	skipped := driver.Upload(ctx, testSlackChannelID, "1700000000.000100", []messagingAnswerFile{{Path: path, Name: "report.txt", MIMEType: "text/plain"}})
	if len(skipped) != 0 {
		t.Fatalf("threaded skipped = %v, want none", skipped)
	}
	reqs := fx.api.recordedRequests()
	var complete *slackAPIRequest
	for i := range reqs {
		if reqs[i].path == "/api/files.completeUploadExternal" {
			complete = &reqs[i]
		}
	}
	if complete == nil {
		t.Fatal("no files.completeUploadExternal call for the threaded upload")
	}
	if got := slackFormField(t, complete.body, "thread_ts"); got != "1700000000.000100" {
		t.Fatalf("complete thread_ts = %q, want the answer thread", got)
	}

	// A user id target resolves to a DM channel first (Bun
	// #fileChannel via conversations.open).
	skipped = driver.Upload(ctx, "U123ABC", "", []messagingAnswerFile{{Path: path, Name: "report.txt", MIMEType: "text/plain"}})
	if len(skipped) != 0 {
		t.Fatalf("DM skipped = %v, want none", skipped)
	}
	reqs = fx.api.recordedRequests()
	var opened bool
	complete = nil
	for i := range reqs {
		if reqs[i].path == "/api/conversations.open" {
			opened = true
		}
		if reqs[i].path == "/api/files.completeUploadExternal" {
			complete = &reqs[i]
		}
	}
	if !opened {
		t.Fatal("no conversations.open call for the user id target")
	}
	if complete == nil || slackFormField(t, complete.body, "channel_id") != "D123" {
		t.Fatalf("DM complete = %+v, want channel_id D123", complete)
	}
}

func TestSlackDriverUploadSkips(t *testing.T) {
	ctx := context.Background()
	fx := newSlackUploadFixture(t)
	driver := fx.driver(t)
	empty := slackUploadFile(t, "empty.txt", nil)
	big := filepath.Join(t.TempDir(), "big.bin")
	f, err := os.Create(big)
	if err != nil {
		t.Fatalf("create big file: %v", err)
	}
	if err := f.Truncate(101 * 1024 * 1024); err != nil {
		t.Fatalf("truncate big file: %v", err)
	}
	_ = f.Close()
	good := slackUploadFile(t, "good.txt", []byte("ok"))
	files := []messagingAnswerFile{
		{Path: empty, Name: "empty.txt", MIMEType: "text/plain"},
		{Path: big, Name: "big.bin", MIMEType: "application/octet-stream"},
		{Path: filepath.Join(t.TempDir(), "missing.txt"), Name: "missing.txt", MIMEType: "text/plain"},
		{Path: good, Name: "good.txt", MIMEType: "text/plain"},
	}
	skipped := driver.Upload(ctx, testSlackChannelID, "", files)
	if len(skipped) != 3 || skipped[0] != "empty.txt" || skipped[1] != "big.bin" || skipped[2] != "missing.txt" {
		t.Fatalf("skipped = %v, want [empty.txt big.bin missing.txt]", skipped)
	}
	if len(fx.uploads) != 1 || fx.uploads[0].body != "ok" {
		t.Fatalf("byte uploads = %+v, want 1 (only the good file)", fx.uploads)
	}
}

func TestSlackDriverUploadURLFailureSkips(t *testing.T) {
	ctx := context.Background()
	fx := newSlackUploadFixture(t)
	fx.getUploadURLBody = `{"ok":true}`
	driver := fx.driver(t)
	path := slackUploadFile(t, "report.txt", []byte("hello"))
	skipped := driver.Upload(ctx, testSlackChannelID, "", []messagingAnswerFile{{Path: path, Name: "report.txt", MIMEType: "text/plain"}})
	if len(skipped) != 1 || skipped[0] != "report.txt" {
		t.Fatalf("skipped = %v, want [report.txt] (no upload URL in the answer)", skipped)
	}
	if len(fx.uploads) != 0 {
		t.Fatalf("byte uploads = %d, want 0 (no URL, no upload)", len(fx.uploads))
	}
}

func TestSlackDriverUploadBytesFailureSkips(t *testing.T) {
	ctx := context.Background()
	fx := newSlackUploadFixture(t)
	fx.uploadStatus = http.StatusInternalServerError
	driver := fx.driver(t)
	path := slackUploadFile(t, "report.txt", []byte("hello"))
	skipped := driver.Upload(ctx, testSlackChannelID, "", []messagingAnswerFile{{Path: path, Name: "report.txt", MIMEType: "text/plain"}})
	if len(skipped) != 1 || skipped[0] != "report.txt" {
		t.Fatalf("skipped = %v, want [report.txt] (byte upload failed)", skipped)
	}
	// The failed byte upload means nothing reaches complete.
	for _, req := range fx.api.recordedRequests() {
		if req.path == "/api/files.completeUploadExternal" {
			t.Fatalf("completeUploadExternal called with no uploaded file")
		}
	}
}

func TestSlackDriverUploadCompleteFailureSkipsAll(t *testing.T) {
	ctx := context.Background()
	fx := newSlackUploadFixture(t)
	fx.completeBody = `{"ok":false,"error":"oops"}`
	driver := fx.driver(t)
	path := slackUploadFile(t, "report.txt", []byte("hello"))
	skipped := driver.Upload(ctx, testSlackChannelID, "", []messagingAnswerFile{{Path: path, Name: "report.txt", MIMEType: "text/plain"}})
	if len(skipped) != 1 || skipped[0] != "report.txt" {
		t.Fatalf("skipped = %v, want [report.txt] (completion failed, the file never reached the channel)", skipped)
	}
	if len(fx.uploads) != 1 {
		t.Fatalf("byte uploads = %d, want 1 (bytes went up, completion failed)", len(fx.uploads))
	}
}

func TestSlackDriverUploadNoSeamSkips(t *testing.T) {
	ctx := context.Background()
	driver := NewSlackDriver(testSlackTeamID, "Workspace", testSlackBotUserID, "B1", testSlackAppID, nil, t.Logf)
	path := slackUploadFile(t, "report.txt", []byte("hello"))
	skipped := driver.Upload(ctx, testSlackChannelID, "", []messagingAnswerFile{{Path: path, Name: "report.txt", MIMEType: "text/plain"}})
	if len(skipped) != 1 || skipped[0] != "report.txt" {
		t.Fatalf("skipped = %v, want [report.txt] (no Slack Web API wired)", skipped)
	}
}

func TestSlackWebAPIUploadBytes(t *testing.T) {
	ctx := context.Background()
	fx := newSlackUploadFixture(t)
	// The default origin is the fixture server itself, so the
	// upload URL is trusted; a foreign URL is not.
	if err := fx.api.api.UploadBytes(ctx, fx.api.api.baseURL+"/upload", []byte("hello"), "text/plain"); err != nil {
		t.Fatalf("UploadBytes: %v", err)
	}
	if len(fx.uploads) != 1 || fx.uploads[0].body != "hello" || fx.uploads[0].contentType != "text/plain" {
		t.Fatalf("byte upload = %+v, want hello as text/plain", fx.uploads)
	}
	if err := fx.api.api.UploadBytes(ctx, "https://example.com/upload", []byte("hello"), "text/plain"); err == nil {
		t.Fatal("UploadBytes to an untrusted URL succeeded, want an error")
	}
	fx.uploadStatus = http.StatusInternalServerError
	err := fx.api.api.UploadBytes(ctx, fx.api.api.baseURL+"/upload", []byte("hello"), "text/plain")
	var apiErr *SlackAPIError
	if !errors.As(err, &apiErr) || apiErr.Code != "http_500" {
		t.Fatalf("UploadBytes 500: err = %v, want SlackAPIError http_500", err)
	}
}

// slackAnswerFilesRegistry wires a Slack transport registry whose
// thread turn (turn-1, thread openbot-thread-1) carries one answer
// file, over a fixture that answers the external-upload flow.
func slackAnswerFilesRegistry(t *testing.T) (*Registry, *slackUploadFixture, *fakeThreadRunner) {
	t.Helper()
	fx := newSlackUploadFixture(t)
	r := NewRegistry()
	r.SlackAPI = fx.api.api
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
	threads := &fakeMessagingThreads{}
	threadRunner := &fakeThreadRunner{reply: "the answer", status: "completed", turnID: "turn-1"}
	r.MessagingThreads = threads
	r.TurnRunnerToThread = threadRunner.run
	store := files.New(t.TempDir())
	report := seedDiscordAnswerDraft(t, store, "report.txt", []byte("hello"))
	threads.turnMessages = map[string][]teamapi.MessageRow{
		"openbot-thread-1|turn-1": {
			{MessageID: "turn-1:assistant", TurnID: "turn-1", Author: "assistant", MessageJSON: discordAnswerMessageJSON(t, report)},
		},
	}
	r.Files = store
	return r, fx, threadRunner
}

func slackAnswerDelivery(t *testing.T) []byte {
	t.Helper()
	event := slackMessageEvent(testSlackChannelID, "U1", "hi")
	event["channel_type"] = "im"
	return slackEventsDelivery(testSlackTeamID, event)
}

func slackUploadRequest(t *testing.T, fx *slackUploadFixture, path string) *slackAPIRequest {
	t.Helper()
	reqs := fx.api.recordedRequests()
	for i := range reqs {
		if reqs[i].path == path {
			return &reqs[i]
		}
	}
	return nil
}

func TestSlackTransportAnswerFilesUploadAfterText(t *testing.T) {
	r, fx, threadRunner := slackAnswerFilesRegistry(t)
	ctx := context.Background()
	ans := r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "events", slackAnswerDelivery(t)))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	// The text settles first (the working post is edited into the
	// answer), then the file rides through the external upload.
	waitFor(t, func() bool { return len(fx.uploads) == 1 })
	if fx.uploads[0].body != "hello" {
		t.Fatalf("byte upload = %q, want hello", fx.uploads[0].body)
	}
	waitFor(t, func() bool { return slackUploadRequest(t, fx, "/api/files.completeUploadExternal") != nil })
	// Nothing skipped: no postMessage besides the working post.
	posts := 0
	for _, req := range fx.api.recordedRequests() {
		if req.path == "/api/chat.postMessage" {
			posts++
			if strings.Contains(slackFormField(t, req.body, "text"), "Some files were not sent") {
				t.Fatalf("skipped note posted with no skipped file: %q", req.body)
			}
		}
	}
	if posts != 1 {
		t.Fatalf("chat.postMessage calls = %d, want 1 (working post only, no skipped note)", posts)
	}
}

func TestSlackTransportAnswerFilesSkippedNote(t *testing.T) {
	r, fx, threadRunner := slackAnswerFilesRegistry(t)
	fx.uploadStatus = http.StatusInternalServerError
	ctx := context.Background()
	ans := r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "events", slackAnswerDelivery(t)))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	// The byte upload failed, so the file is skipped and the Bun
	// filesSkipped note posts as its own message.
	waitFor(t, func() bool {
		for _, req := range fx.api.recordedRequests() {
			if req.path == "/api/chat.postMessage" && strings.Contains(slackFormField(t, req.body, "text"), "Some files were not sent: report.txt.") {
				return true
			}
		}
		return false
	})
}

func TestSlackTransportAnswerFilesEmptyReply(t *testing.T) {
	r, fx, threadRunner := slackAnswerFilesRegistry(t)
	threadRunner.reply = ""
	ctx := context.Background()
	ans := r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "events", slackAnswerDelivery(t)))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
	// An empty reply deletes the working post and posts no text —
	// but the turn's files still ride.
	waitFor(t, func() bool { return len(fx.uploads) == 1 })
	if fx.uploads[0].body != "hello" {
		t.Fatalf("byte upload = %q, want hello", fx.uploads[0].body)
	}
	waitFor(t, func() bool { return slackUploadRequest(t, fx, "/api/files.completeUploadExternal") != nil })
}

func TestSlackTransportNoAnswerFilesNoUpload(t *testing.T) {
	r, f, turns := newSlackTransportRegistry(t)
	ctx := context.Background()
	event := slackMessageEvent(testSlackChannelID, "U1", "hi")
	event["channel_type"] = "im"
	ans := r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "events", slackEventsDelivery(testSlackTeamID, event)))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(turns.calls) == 1 })
	// The done reaction is the last step of the receive, after
	// any answer-file upload would have run: only then is the
	// absence of an upload call proof, not a race.
	waitFor(t, func() bool {
		reactions := 0
		for _, req := range f.recordedRequests() {
			if req.path == "/api/reactions.add" {
				reactions++
			}
		}
		return reactions == 2
	})
	// No file store, no answer files: the text-only path is
	// unchanged and no upload URL is requested.
	for _, req := range f.recordedRequests() {
		if req.path == "/api/files.getUploadURLExternal" || req.path == "/api/files.completeUploadExternal" {
			t.Fatalf("upload call %s with no answer files", req.path)
		}
	}
}
