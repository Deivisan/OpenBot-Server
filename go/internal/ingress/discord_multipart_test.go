package ingress

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"
)

// discordSessionForCall drives a discord-session frame into the
// ingress and waits until DiscordCall can run.
func discordSessionForCall(t *testing.T, ing *Ingress) {
	t.Helper()
	frame, _ := json.Marshal(map[string]any{
		"type": "discord-session", "version": 1,
		"token": "sess-token-1", "guilds": []string{"G1"},
	})
	if err := ing.handleMessage(frame); err != nil {
		t.Fatalf("handleMessage: %v", err)
	}
	if !ing.DiscordAvailable() {
		t.Fatal("expected DiscordAvailable() true after discord-session")
	}
}

// multipartPart is the parsed view of one multipart part used by
// the multipart assertions below.
type multipartPart struct {
	filename    string
	contentType string
	body        []byte
}

func parseDiscordMultipart(t *testing.T, contentType string, body []byte) map[string]multipartPart {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		t.Fatalf("content-type = %q, want multipart/form-data with a boundary", contentType)
	}
	reader := multipart.NewReader(strings.NewReader(string(body)), params["boundary"])
	parts := map[string]multipartPart{}
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("multipart read: %v", err)
		}
		bytes, _ := io.ReadAll(part)
		parts[part.FormName()] = multipartPart{filename: part.FileName(), contentType: part.Header.Get("Content-Type"), body: bytes}
	}
	return parts
}

// TestDiscordCallWithFileParts proves the Bun multipart shape
// (SignalIngress.discord with its file argument): the request JSON
// rides the `request` part, the file rides the `file` part named
// "file" with its MIME type, and no application/json header is
// sent — the multipart writer sets its own boundary header.
func TestDiscordCallWithFileParts(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()
	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })
	discordSessionForCall(t, ing)

	request := json.RawMessage(`{"op":"upload","guildId":"G1","channelId":"C1","filename":"photo.png"}`)
	if _, err := ing.DiscordCallWithFile(context.Background(), request, DiscordUploadFile{Bytes: []byte{1, 2, 3}, MIMEType: "image/png"}); err != nil {
		t.Fatalf("DiscordCallWithFile: %v", err)
	}
	fake.mu.Lock()
	call := fake.discordCalls[0]
	fake.mu.Unlock()
	parts := parseDiscordMultipart(t, call.contentType, call.body)
	if len(parts) != 2 {
		t.Fatalf("parts = %v, want request + file", parts)
	}
	requestPart, ok := parts["request"]
	if !ok || string(requestPart.body) != string(request) {
		t.Fatalf("request part = %+v, want the request JSON", requestPart)
	}
	filePart, ok := parts["file"]
	if !ok {
		t.Fatal("no file part")
	}
	if filePart.filename != "file" {
		t.Errorf("file filename = %q, want \"file\" (Bun's Blob name)", filePart.filename)
	}
	if filePart.contentType != "image/png" {
		t.Errorf("file content-type = %q, want image/png", filePart.contentType)
	}
	if string(filePart.body) != "\x01\x02\x03" {
		t.Errorf("file body = %v, want the file bytes", filePart.body)
	}
}

// TestDiscordCallWithFileNoMimeDefaultsToOctetStream: a Bun Blob
// with no type uploads as application/octet-stream.
func TestDiscordCallWithFileNoMimeDefaultsToOctetStream(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()
	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })
	discordSessionForCall(t, ing)

	request := json.RawMessage(`{"op":"upload","guildId":"G1"}`)
	if _, err := ing.DiscordCallWithFile(context.Background(), request, DiscordUploadFile{Bytes: []byte("x")}); err != nil {
		t.Fatalf("DiscordCallWithFile: %v", err)
	}
	fake.mu.Lock()
	call := fake.discordCalls[0]
	fake.mu.Unlock()
	parts := parseDiscordMultipart(t, call.contentType, call.body)
	if parts["file"].contentType != "application/octet-stream" {
		t.Errorf("file content-type = %q, want application/octet-stream", parts["file"].contentType)
	}
}

// TestDiscordCallStillSendsPlainJSON: the file-less path is
// unchanged — raw JSON body with the application/json header.
func TestDiscordCallStillSendsPlainJSON(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()
	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })
	discordSessionForCall(t, ing)

	if _, err := ing.DiscordCall(context.Background(), json.RawMessage(`{"op":"list_messages","guildId":"G1"}`)); err != nil {
		t.Fatalf("DiscordCall: %v", err)
	}
	fake.mu.Lock()
	call := fake.discordCalls[0]
	fake.mu.Unlock()
	if call.contentType != "application/json" {
		t.Errorf("content-type = %q, want application/json", call.contentType)
	}
	if string(call.body) != `{"op":"list_messages","guildId":"G1"}` {
		t.Errorf("body = %s, want the request JSON", call.body)
	}
}

// TestDiscordCallWithFileRateLimitedDecodes: a 429 with the relay
// error body comes back as a typed DiscordAPIError, the same way
// the JSON path decodes it — the driver retries on it.
func TestDiscordCallWithFileRateLimitedDecodes(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	fake.discordStatus = http.StatusTooManyRequests
	fake.discordBody = `{"error":{"code":"rate_limited","retryAfterMs":2000}}`
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()
	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })
	discordSessionForCall(t, ing)

	_, err := ing.DiscordCallWithFile(context.Background(), json.RawMessage(`{"op":"upload","guildId":"G1"}`), DiscordUploadFile{Bytes: []byte("x"), MIMEType: "text/plain"})
	if err == nil {
		t.Fatal("DiscordCallWithFile: want the rate_limited error")
	}
	apiErr, ok := err.(*DiscordAPIError)
	if !ok || apiErr.Code != "rate_limited" || apiErr.RetryAfterMs != 2000 {
		t.Fatalf("err = %v (%T), want DiscordAPIError rate_limited retryAfterMs 2000", err, err)
	}
}
