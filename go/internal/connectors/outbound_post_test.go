package connectors

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeOutboundFile stages one local file for an outbound post.
func writeOutboundFile(t *testing.T, name string, bytes []byte) messagingAnswerFile {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, bytes, 0o600); err != nil {
		t.Fatalf("write outbound file: %v", err)
	}
	return messagingAnswerFile{Path: path, Name: name, MIMEType: "text/plain"}
}

func newOutboundDiscordRegistry(t *testing.T) (*Registry, *fakeDiscordCall, *fakeDiscordFileCall) {
	t.Helper()
	r := NewRegistry()
	calls := &fakeDiscordCall{}
	fileCalls := &fakeDiscordFileCall{}
	r.DiscordCall = calls.call
	r.DiscordCallWithFile = fileCalls.call
	r.connections[PlatformDiscord] = map[string]*MessagingConnection{
		"g1": {
			WorkspaceID:   "g1",
			Platform:      PlatformDiscord,
			Enabled:       true,
			State:         "connected",
			WorkspaceName: "Guild",
		},
	}
	return r, calls, fileCalls
}

func TestOutboundPostDiscordTextOnly(t *testing.T) {
	r, calls, _ := newOutboundDiscordRegistry(t)
	result := r.OutboundPost(context.Background(), PlatformDiscord, "g1", OutboundTarget{ChannelID: "c1"}, "hello **world**", nil, nil)
	if !result.Posted || result.MessageID != "msg-1" {
		t.Fatalf("result = %+v, want posted msg-1", result)
	}
	if result.URL != "https://discord.com/channels/g1/c1/msg-1" {
		t.Fatalf("url = %q, want the discord message url", result.URL)
	}
	posts := calls.callsFor("createMessage")
	if len(posts) != 1 || posts[0]["content"] != "hello **world**" {
		t.Fatalf("createMessage calls = %v, want one hello post", posts)
	}
	if _, hasEmbeds := posts[0]["embeds"]; hasEmbeds {
		t.Fatalf("createMessage carries embeds = %v, want none", posts[0]["embeds"])
	}
}

func TestOutboundPostDiscordSingleFileWithCaption(t *testing.T) {
	r, calls, fileCalls := newOutboundDiscordRegistry(t)
	file := writeOutboundFile(t, "report.txt", []byte("hello"))
	result := r.OutboundPost(context.Background(), PlatformDiscord, "g1", OutboundTarget{ChannelID: "c1"}, "the report", []messagingAnswerFile{file}, nil)
	if !result.Posted || result.MessageID != "msg-1" {
		t.Fatalf("result = %+v, want posted msg-1", result)
	}
	if len(calls.callsFor("createMessage")) != 0 {
		t.Fatalf("createMessage calls = %d, want none (captioned upload)", len(calls.callsFor("createMessage")))
	}
	uploads := fileCalls.recorded()
	if len(uploads) != 1 {
		t.Fatalf("file calls = %d, want 1", len(uploads))
	}
	if uploads[0].request["op"] != "upload" || uploads[0].request["content"] != "the report" || uploads[0].request["filename"] != "report.txt" {
		t.Fatalf("upload request = %v, want op upload with the caption", uploads[0].request)
	}
}

func TestOutboundPostDiscordSingleFileBlankCaptionFallsThrough(t *testing.T) {
	r, calls, fileCalls := newOutboundDiscordRegistry(t)
	file := writeOutboundFile(t, "report.txt", []byte("hello"))
	// A blank caption makes PostFileWithText answer null, so the
	// call falls through to the general path — which posts no
	// (empty) text and uploads the file instead.
	result := r.OutboundPost(context.Background(), PlatformDiscord, "g1", OutboundTarget{ChannelID: "c1"}, "   ", []messagingAnswerFile{file}, nil)
	if !result.Posted || result.MessageID != "" {
		t.Fatalf("result = %+v, want posted with no message id", result)
	}
	if len(calls.callsFor("createMessage")) != 0 {
		t.Fatalf("createMessage calls = %d, want none (blank text is not posted)", len(calls.callsFor("createMessage")))
	}
	if len(fileCalls.recorded()) != 1 {
		t.Fatalf("file calls = %d, want 1 (the file still uploads)", len(fileCalls.recorded()))
	}
}

func TestOutboundPostDiscordFilesOnly(t *testing.T) {
	r, calls, fileCalls := newOutboundDiscordRegistry(t)
	good := writeOutboundFile(t, "good.txt", []byte("hello"))
	bad := writeOutboundFile(t, "empty.txt", []byte{})
	result := r.OutboundPost(context.Background(), PlatformDiscord, "g1", OutboundTarget{ChannelID: "c1"}, "   ", []messagingAnswerFile{good, bad}, nil)
	if !result.Posted || result.MessageID != "" {
		t.Fatalf("result = %+v, want posted with no message id (Discord upload reports none)", result)
	}
	if len(result.SkippedFiles) != 1 || result.SkippedFiles[0] != "empty.txt" {
		t.Fatalf("skipped = %v, want [empty.txt]", result.SkippedFiles)
	}
	if len(calls.callsFor("createMessage")) != 0 {
		t.Fatalf("createMessage calls = %d, want none (files only)", len(calls.callsFor("createMessage")))
	}
	if len(fileCalls.recorded()) != 1 {
		t.Fatalf("file calls = %d, want 1 (the good file)", len(fileCalls.recorded()))
	}
}

func TestOutboundPostDiscordFilesOnlyNothingSent(t *testing.T) {
	r, _, _ := newOutboundDiscordRegistry(t)
	bad := writeOutboundFile(t, "empty.txt", []byte{})
	result := r.OutboundPost(context.Background(), PlatformDiscord, "g1", OutboundTarget{ChannelID: "c1"}, "", []messagingAnswerFile{bad}, nil)
	if result.Posted || result.Failure != "unknown" {
		t.Fatalf("result = %+v, want an unknown failure", result)
	}
	if !strings.HasPrefix(result.Error, "No file was sent:") {
		t.Fatalf("error = %q, want the verbatim No file was sent text", result.Error)
	}
}

func TestOutboundPostDiscordTextThenFiles(t *testing.T) {
	r, calls, fileCalls := newOutboundDiscordRegistry(t)
	good := writeOutboundFile(t, "good.txt", []byte("hello"))
	bad := writeOutboundFile(t, "empty.txt", []byte{})
	result := r.OutboundPost(context.Background(), PlatformDiscord, "g1", OutboundTarget{ChannelID: "c1"}, "here it is", []messagingAnswerFile{good, bad}, nil)
	if !result.Posted || result.MessageID != "msg-1" {
		t.Fatalf("result = %+v, want posted msg-1", result)
	}
	if len(result.SkippedFiles) != 1 || result.SkippedFiles[0] != "empty.txt" {
		t.Fatalf("skipped = %v, want [empty.txt]", result.SkippedFiles)
	}
	if len(calls.callsFor("createMessage")) != 1 {
		t.Fatalf("createMessage calls = %d, want 1 (text first)", len(calls.callsFor("createMessage")))
	}
	if len(fileCalls.recorded()) != 1 {
		t.Fatalf("file calls = %d, want 1 (the good file)", len(fileCalls.recorded()))
	}
}

func TestOutboundPostDiscordEmbeds(t *testing.T) {
	r, calls, _ := newOutboundDiscordRegistry(t)
	embeds := []DiscordEmbed{{Title: "Report", Description: "done"}}
	result := r.OutboundPost(context.Background(), PlatformDiscord, "g1", OutboundTarget{ChannelID: "c1"}, "caption", nil, embeds)
	if !result.Posted || result.MessageID != "msg-1" {
		t.Fatalf("result = %+v, want posted msg-1", result)
	}
	posts := calls.callsFor("createMessage")
	if len(posts) != 1 {
		t.Fatalf("createMessage calls = %d, want 1", len(posts))
	}
	embedded, ok := posts[0]["embeds"].([]any)
	if !ok || len(embedded) != 1 {
		t.Fatalf("embeds = %v, want one embed", posts[0]["embeds"])
	}
}

func TestOutboundPostEmbedsRefusedOffDiscord(t *testing.T) {
	// Embeds on Slack are refused with the verbatim Bun text,
	// before any call.
	slack := NewRegistry()
	slack.SlackAPI = newSlackAPIFixture(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeSlackJSON(w, http.StatusOK, `{"ok":true,"ts":"1700000000.000300"}`)
	}).api
	slack.connections[PlatformSlack] = map[string]*MessagingConnection{
		testSlackTeamID: {WorkspaceID: testSlackTeamID, Platform: PlatformSlack, Enabled: true, State: "connected"},
	}
	slack.tokens[PlatformSlack] = map[string]string{testSlackTeamID: "xoxb-test"}
	result := slack.OutboundPost(context.Background(), PlatformSlack, testSlackTeamID, OutboundTarget{ChannelID: "C1"}, "hi", nil, []DiscordEmbed{{Title: "x"}})
	if result.Posted || result.Failure != "refused" || result.Error != "Only a Discord post can have embeds. Post the text alone." {
		t.Fatalf("result = %+v, want the verbatim embeds refusal", result)
	}
}

func TestOutboundPostNotRunning(t *testing.T) {
	r, _, _ := newOutboundDiscordRegistry(t)
	// Unknown connection.
	result := r.OutboundPost(context.Background(), PlatformDiscord, "nope", OutboundTarget{ChannelID: "c1"}, "hi", nil, nil)
	if result.Posted || result.Failure != "not-running" || result.Error != messagingNotRunning {
		t.Fatalf("unknown connection result = %+v, want not-running", result)
	}
	// Disabled connection.
	r.connections[PlatformDiscord]["g1"].Enabled = false
	result = r.OutboundPost(context.Background(), PlatformDiscord, "g1", OutboundTarget{ChannelID: "c1"}, "hi", nil, nil)
	if result.Posted || result.Failure != "not-running" {
		t.Fatalf("disabled connection result = %+v, want not-running", result)
	}
	r.connections[PlatformDiscord]["g1"].Enabled = true
	// No Discord call seam wired.
	r.DiscordCall = nil
	result = r.OutboundPost(context.Background(), PlatformDiscord, "g1", OutboundTarget{ChannelID: "c1"}, "hi", nil, nil)
	if result.Posted || result.Failure != "not-running" {
		t.Fatalf("unwired connection result = %+v, want not-running", result)
	}
}

func TestOutboundPostDiscordFilesNeedFileSeam(t *testing.T) {
	r, _, _ := newOutboundDiscordRegistry(t)
	r.DiscordCallWithFile = nil
	file := writeOutboundFile(t, "report.txt", []byte("hello"))
	result := r.OutboundPost(context.Background(), PlatformDiscord, "g1", OutboundTarget{ChannelID: "c1"}, "the report", []messagingAnswerFile{file}, nil)
	if result.Posted || result.Failure != "not-running" {
		t.Fatalf("result = %+v, want not-running without the file seam", result)
	}
}

func TestOutboundPostTelegram(t *testing.T) {
	r := NewRegistry()
	calls := &fakeTelegramCall{}
	r.TelegramCall = calls.call
	r.TelegramFileUpload = func(_ context.Context, token, path string) (int64, error) { return 42, nil }
	r.connections[PlatformTelegram] = map[string]*MessagingConnection{
		"123456": {WorkspaceID: "123456", Platform: PlatformTelegram, Enabled: true, State: "connected", WorkspaceName: "Chat"},
	}
	// Text only: one sendMessage in the chat.
	result := r.OutboundPost(context.Background(), PlatformTelegram, "123456", OutboundTarget{ChannelID: "123456"}, "hello", nil, nil)
	if !result.Posted || result.MessageID == "" {
		t.Fatalf("result = %+v, want posted with a message id", result)
	}
	if sends := calls.callsFor("sendMessage"); len(sends) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1", len(sends))
	}
	// A Telegram connection posts only in its own chat.
	result = r.OutboundPost(context.Background(), PlatformTelegram, "123456", OutboundTarget{ChannelID: "999"}, "hello", nil, nil)
	if result.Posted || result.Failure != "refused" || result.Error != "A Telegram connection posts only in its own chat. Use the connection of that chat." {
		t.Fatalf("wrong-chat result = %+v, want the verbatim refusal", result)
	}
	// Files only: sendDocument + relay upload, first id reported.
	file := writeOutboundFile(t, "report.txt", []byte("hello"))
	result = r.OutboundPost(context.Background(), PlatformTelegram, "123456", OutboundTarget{ChannelID: "123456"}, "", []messagingAnswerFile{file}, nil)
	if !result.Posted || result.MessageID != "42" {
		t.Fatalf("files-only result = %+v, want posted with message id 42", result)
	}
	if docs := calls.callsFor("sendDocument"); len(docs) != 1 {
		t.Fatalf("sendDocument calls = %d, want 1", len(docs))
	}
}

func TestOutboundPostSlackTextAndPing(t *testing.T) {
	r, _, _ := newSlackTransportRegistry(t)
	result := r.OutboundPost(context.Background(), PlatformSlack, testSlackTeamID, OutboundTarget{ChannelID: "C1"}, "hi <@U123>", nil, nil)
	if !result.Posted || result.MessageID == "" {
		t.Fatalf("result = %+v, want posted with a message id", result)
	}
	if result.Ping == nil || len(result.Ping.UserIDs) != 1 || result.Ping.UserIDs[0] != "U123" {
		t.Fatalf("ping = %+v, want the mentioned user U123", result.Ping)
	}
}

func TestOutboundPostSlackFilesOnly(t *testing.T) {
	f := newSlackUploadFixture(t)
	r := NewRegistry()
	r.SlackAPI = f.api.api
	r.connections[PlatformSlack] = map[string]*MessagingConnection{
		testSlackTeamID: {WorkspaceID: testSlackTeamID, Platform: PlatformSlack, Enabled: true, State: "connected", WorkspaceName: "Workspace"},
	}
	r.tokens[PlatformSlack] = map[string]string{testSlackTeamID: "xoxb-test"}
	file := writeOutboundFile(t, "report.txt", []byte("hello"))
	result := r.OutboundPost(context.Background(), PlatformSlack, testSlackTeamID, OutboundTarget{ChannelID: "C1"}, "", []messagingAnswerFile{file}, nil)
	if !result.Posted {
		t.Fatalf("result = %+v, want posted", result)
	}
	if len(f.uploads) != 1 || f.uploads[0].body != "hello" {
		t.Fatalf("byte uploads = %v, want the hello bytes", f.uploads)
	}
}

func TestParseMessagingPost(t *testing.T) {
	call, err := ParseMessagingPost(map[string]any{
		"connection": "messaging-1",
		"place":      "C1",
		"replyTo":    "1700000000.000100",
		"text":       "  hello  ",
		"files":      []any{"./report.txt"},
		"embeds":     []any{map[string]any{"title": "Report"}},
	})
	if err != nil {
		t.Fatalf("ParseMessagingPost: %v", err)
	}
	if call.Connection != "messaging-1" || call.Place != "C1" || call.ReplyTo != "1700000000.000100" || call.Text != "hello" {
		t.Fatalf("call = %+v, want the trimmed arguments", call)
	}
	if len(call.Files) != 1 || len(call.Embeds) != 1 || call.Embeds[0].Title != "Report" {
		t.Fatalf("call = %+v, want one file and one embed", call)
	}
	// Text only is fine; embeds alone are fine too.
	if _, err := ParseMessagingPost(map[string]any{"connection": "c", "place": "p", "text": "hi"}); err != nil {
		t.Fatalf("text-only parse: %v", err)
	}
	if _, err := ParseMessagingPost(map[string]any{"connection": "c", "place": "p", "embeds": []any{map[string]any{"title": "t"}}}); err != nil {
		t.Fatalf("embeds-only parse: %v", err)
	}
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"unknown key", map[string]any{"connection": "c", "place": "p", "text": "hi", "bogus": 1}, "Remove bogus: unknown argument"},
		{"missing connection", map[string]any{"place": "p", "text": "hi"}, "connection: required"},
		{"missing place", map[string]any{"connection": "c", "text": "hi"}, "place: required"},
		{"blank text", map[string]any{"connection": "c", "place": "p", "text": "   "}, "text: must not be empty"},
		{"nothing to send", map[string]any{"connection": "c", "place": "p"}, "Give text, files, embeds"},
		{"too many files", map[string]any{"connection": "c", "place": "p", "files": []any{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"}}, "files: at most 10 files"},
		{"bad embed", map[string]any{"connection": "c", "place": "p", "embeds": []any{map[string]any{}}}, "an embed needs"},
	}
	for _, tc := range cases {
		if _, err := ParseMessagingPost(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v, want containing %q", tc.name, err, tc.want)
		} else if !strings.Contains(err.Error(), "Correct the arguments and retry.") {
			t.Fatalf("%s: err = %v, want the Bun retry suffix", tc.name, err)
		}
	}
	// A text over the 8_000 UTF-16 cap is refused.
	long := strings.Repeat("x", 8001)
	if _, err := ParseMessagingPost(map[string]any{"connection": "c", "place": "p", "text": long}); err == nil {
		t.Fatalf("over-long text parsed without an error")
	}
}
