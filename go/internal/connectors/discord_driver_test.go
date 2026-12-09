package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

// fakeDiscordCall records Discord API calls and answers them from a
// script. It stands in for Registry.DiscordCall.
type fakeDiscordCall struct {
	mu     sync.Mutex
	calls  []map[string]any
	answer func(request map[string]any) (json.RawMessage, error)
}

func (f *fakeDiscordCall) call(_ context.Context, request json.RawMessage) (json.RawMessage, error) {
	var decoded map[string]any
	if err := json.Unmarshal(request, &decoded); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.calls = append(f.calls, decoded)
	f.mu.Unlock()
	if f.answer != nil {
		return f.answer(decoded)
	}
	return json.RawMessage(`{"message":{"id":"msg-1"}}`), nil
}

func (f *fakeDiscordCall) recorded() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]map[string]any, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *fakeDiscordCall) callsFor(op string) []map[string]any {
	var out []map[string]any
	for _, c := range f.recorded() {
		if c["op"] == op {
			out = append(out, c)
		}
	}
	return out
}

func newDiscordTestDriver(fake *fakeDiscordCall) *DiscordDriver {
	return NewDiscordDriver("g1", "Guild", "app-1", fake.call, nil)
}

func TestDiscordDriverPost(t *testing.T) {
	fake := &fakeDiscordCall{}
	driver := newDiscordTestDriver(fake)
	id, err := driver.Post(context.Background(), "c1", "", "hello **world**")
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	if id != "msg-1" {
		t.Fatalf("id = %q, want msg-1", id)
	}
	posts := fake.callsFor("createMessage")
	if len(posts) != 1 {
		t.Fatalf("createMessage calls = %d, want 1", len(posts))
	}
	post := posts[0]
	if post["guildId"] != "g1" || post["channelId"] != "c1" {
		t.Errorf("post = %v, want guild g1 channel c1", post)
	}
	// Markdown rides as-is: Discord renders it natively.
	if post["content"] != "hello **world**" {
		t.Errorf("content = %v, want the markdown unchanged", post["content"])
	}
	if post["replyTo"] != nil {
		t.Errorf("replyTo = %v, want null", post["replyTo"])
	}
	if buttons, ok := post["buttons"].([]any); !ok || len(buttons) != 0 {
		t.Errorf("buttons = %v, want empty", post["buttons"])
	}
}

func TestDiscordDriverPostReplyTo(t *testing.T) {
	fake := &fakeDiscordCall{}
	driver := newDiscordTestDriver(fake)
	if _, err := driver.Post(context.Background(), "c1", "root1", "reply"); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if got := fake.callsFor("createMessage")[0]["replyTo"]; got != "root1" {
		t.Errorf("replyTo = %v, want root1", got)
	}
}

func TestDiscordDriverPostButtons(t *testing.T) {
	fake := &fakeDiscordCall{}
	driver := newDiscordTestDriver(fake)
	buttons := []discordButton{
		{action: "accept", label: "Approve", token: "tok1", style: "primary"},
		{action: "decline", label: "Deny", token: "tok2", style: "danger"},
		{action: "stop", label: "Stop", token: "tok3"},
	}
	if _, err := driver.PostButtons(context.Background(), "c1", "m1", "card", buttons); err != nil {
		t.Fatalf("PostButtons: %v", err)
	}
	post := fake.callsFor("createMessage")[0]
	components, ok := post["buttons"].([]any)
	if !ok || len(components) != 1 {
		t.Fatalf("buttons = %v, want one action row", post["buttons"])
	}
	row, ok := components[0].(map[string]any)
	if !ok || row["type"] != float64(1) {
		t.Fatalf("row = %v, want type 1", components[0])
	}
	elements, ok := row["components"].([]any)
	if !ok || len(elements) != 3 {
		t.Fatalf("elements = %v, want 3 buttons", row["components"])
	}
	first, _ := elements[0].(map[string]any)
	if first["type"] != float64(2) || first["style"] != float64(1) || first["label"] != "Approve" || first["custom_id"] != "openbot:accept:tok1" {
		t.Errorf("first button = %v, want type 2 style 1 Approve openbot:accept:tok1", first)
	}
	second, _ := elements[1].(map[string]any)
	if second["style"] != float64(4) || second["custom_id"] != "openbot:decline:tok2" {
		t.Errorf("second button = %v, want style 4 decline", second)
	}
	third, _ := elements[2].(map[string]any)
	// A stop button carries no style in Bun and lands on secondary.
	if third["style"] != float64(2) || third["custom_id"] != "openbot:stop:tok3" {
		t.Errorf("third button = %v, want style 2 stop", third)
	}
}

func TestDiscordDriverEditClearsButtons(t *testing.T) {
	fake := &fakeDiscordCall{}
	driver := newDiscordTestDriver(fake)
	if err := driver.Edit(context.Background(), "c1", "m9", "edited"); err != nil {
		t.Fatalf("Edit: %v", err)
	}
	edits := fake.callsFor("editMessage")
	if len(edits) != 1 {
		t.Fatalf("editMessage calls = %d, want 1", len(edits))
	}
	if edits[0]["messageId"] != "m9" || edits[0]["content"] != "edited" {
		t.Errorf("edit = %v", edits[0])
	}
	if buttons, ok := edits[0]["buttons"].([]any); !ok || len(buttons) != 0 {
		t.Errorf("edit buttons = %v, want empty (cleared)", edits[0]["buttons"])
	}
}

func TestDiscordDriverRemoveReactPrivate(t *testing.T) {
	fake := &fakeDiscordCall{}
	driver := newDiscordTestDriver(fake)
	ctx := context.Background()
	if err := driver.Remove(ctx, "c1", "m9"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if got := fake.callsFor("deleteMessage"); len(got) != 1 || got[0]["messageId"] != "m9" {
		t.Fatalf("deleteMessage = %v, want message m9", fake.callsFor("deleteMessage"))
	}
	if err := driver.React(ctx, "c1", "m9", "received", true); err != nil {
		t.Fatalf("React: %v", err)
	}
	reacts := fake.callsFor("react")
	if len(reacts) != 1 || reacts[0]["emoji"] != "👀" || reacts[0]["on"] != true {
		t.Errorf("react = %v, want 👀 on", reacts)
	}
	if err := driver.React(ctx, "c1", "m9", "bogus", true); err == nil {
		t.Errorf("React bogus: want error")
	}
	if err := driver.PostPrivate(ctx, "i1", "only you"); err != nil {
		t.Fatalf("PostPrivate: %v", err)
	}
	privates := fake.callsFor("interactionReply")
	if len(privates) != 1 || privates[0]["interactionId"] != "i1" || privates[0]["content"] != "only you" {
		t.Errorf("interactionReply = %v", privates)
	}
	// No interaction id: nothing is sent.
	before := len(fake.recorded())
	if err := driver.PostPrivate(ctx, "", "only you"); err != nil {
		t.Fatalf("PostPrivate without handle: %v", err)
	}
	if len(fake.recorded()) != before {
		t.Errorf("PostPrivate without handle sent a call")
	}
}

func TestDiscordDriverPostAnswerEditsWorkingPost(t *testing.T) {
	fake := &fakeDiscordCall{}
	driver := newDiscordTestDriver(fake)
	// A reply longer than one chunk: the first chunk edits the
	// working post, the rest post fresh.
	reply := strings.Repeat("x", 3000)
	id, err := driver.PostAnswer(context.Background(), "c1", "root1", reply, "working-1")
	if err != nil {
		t.Fatalf("PostAnswer: %v", err)
	}
	if id != "working-1" {
		t.Fatalf("id = %q, want working-1 (edited)", id)
	}
	if edits := fake.callsFor("editMessage"); len(edits) != 1 || edits[0]["messageId"] != "working-1" {
		t.Fatalf("editMessage = %v, want the working post edited", fake.callsFor("editMessage"))
	}
	posts := fake.callsFor("createMessage")
	if len(posts) != 1 {
		t.Fatalf("createMessage calls = %d, want 1 (second chunk)", len(posts))
	}
	if posts[0]["replyTo"] != "root1" {
		t.Errorf("second chunk replyTo = %v, want root1", posts[0]["replyTo"])
	}
	// Every chunk stays within the 1_960-unit limit.
	for _, c := range append(fake.callsFor("editMessage"), posts...) {
		if content, _ := c["content"].(string); utf16Len(content) > discordChunkLimit {
			t.Errorf("chunk of %d units exceeds %d", utf16Len(content), discordChunkLimit)
		}
	}
}

func TestDiscordDriverPostAnswerEditFailsReposts(t *testing.T) {
	fake := &fakeDiscordCall{
		answer: func(request map[string]any) (json.RawMessage, error) {
			if request["op"] == "editMessage" {
				return nil, errors.New("gone")
			}
			return json.RawMessage(`{"message":{"id":"msg-2"}}`), nil
		},
	}
	driver := newDiscordTestDriver(fake)
	id, err := driver.PostAnswer(context.Background(), "c1", "root1", "answer", "working-1")
	if err != nil {
		t.Fatalf("PostAnswer: %v", err)
	}
	if id != "msg-2" {
		t.Fatalf("id = %q, want msg-2 (fresh post)", id)
	}
	if len(fake.callsFor("deleteMessage")) != 1 {
		t.Errorf("deleteMessage calls = %d, want 1 (status post dropped)", len(fake.callsFor("deleteMessage")))
	}
	if len(fake.callsFor("createMessage")) != 1 {
		t.Errorf("createMessage calls = %d, want 1", len(fake.callsFor("createMessage")))
	}
}

func TestDiscordDriverClip(t *testing.T) {
	fake := &fakeDiscordCall{}
	driver := newDiscordTestDriver(fake)
	if _, err := driver.Post(context.Background(), "c1", "", strings.Repeat("y", 2001)); err != nil {
		t.Fatalf("Post: %v", err)
	}
	content, _ := fake.callsFor("createMessage")[0]["content"].(string)
	if utf16Len(content) != discordMessageTextLimit || !strings.HasSuffix(content, "…") {
		t.Errorf("clipped content has %d units, suffix %q; want 2000 ending with …", utf16Len(content), content[len(content)-3:])
	}
}

func TestDiscordDriverRateLimitRetry(t *testing.T) {
	fake := &fakeDiscordCall{}
	attempts := 0
	fake.answer = func(request map[string]any) (json.RawMessage, error) {
		attempts++
		if attempts == 1 {
			return nil, &ingress.DiscordAPIError{Op: "createMessage", Code: "rate_limited", RetryAfterMs: 3000}
		}
		return json.RawMessage(`{"message":{"id":"msg-1"}}`), nil
	}
	driver := newDiscordTestDriver(fake)
	var sleeps []time.Duration
	driver.sleep = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	if _, err := driver.Post(context.Background(), "c1", "", "hello"); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	if len(sleeps) != 1 || sleeps[0] != 3000*time.Millisecond {
		t.Errorf("sleeps = %v, want [3s]", sleeps)
	}
}

func TestDiscordDriverRateLimitClampsWait(t *testing.T) {
	fake := &fakeDiscordCall{}
	attempts := 0
	fake.answer = func(request map[string]any) (json.RawMessage, error) {
		attempts++
		// A 100ms retry-after waits at least 1s (Bun max(1_000)).
		return nil, &ingress.DiscordAPIError{Op: "createMessage", Code: "rate_limited", RetryAfterMs: 100}
	}
	driver := newDiscordTestDriver(fake)
	var sleeps []time.Duration
	driver.sleep = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	_, err := driver.Post(context.Background(), "c1", "", "hello")
	if err == nil {
		t.Fatal("Post: want error after retries")
	}
	// 1 initial attempt + 3 retries.
	if attempts != 4 {
		t.Fatalf("attempts = %d, want 4", attempts)
	}
	if len(sleeps) != 3 {
		t.Fatalf("sleeps = %v, want 3", sleeps)
	}
	for _, s := range sleeps {
		if s != time.Second {
			t.Errorf("sleep = %v, want 1s (clamped)", s)
		}
	}
}

func TestDiscordDriverNoRetryOnOtherErrors(t *testing.T) {
	fake := &fakeDiscordCall{}
	attempts := 0
	fake.answer = func(request map[string]any) (json.RawMessage, error) {
		attempts++
		return nil, &ingress.DiscordAPIError{Op: "createMessage", Code: "forbidden"}
	}
	driver := newDiscordTestDriver(fake)
	if _, err := driver.Post(context.Background(), "c1", "", "hello"); err == nil {
		t.Fatal("Post: want error")
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (no retry)", attempts)
	}
}

func TestDiscordDriverNoCall(t *testing.T) {
	driver := NewDiscordDriver("g1", "Guild", "app-1", nil, nil)
	if _, err := driver.Post(context.Background(), "c1", "", "hello"); err == nil {
		t.Fatal("Post without a call: want error")
	}
}

func TestDiscordDriverSendImplementsRegistryDriver(t *testing.T) {
	fake := &fakeDiscordCall{}
	driver := newDiscordTestDriver(fake)
	if driver.Platform() != PlatformDiscord {
		t.Fatalf("platform = %v, want discord", driver.Platform())
	}
	id, err := driver.Send(context.Background(), OutgoingMessage{To: "c1", ReplyTo: "root1", Text: "hi"})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if id != "msg-1" {
		t.Fatalf("id = %q, want msg-1", id)
	}
	conn := driver.Connection()
	if conn.WorkspaceID != "g1" || conn.WorkspaceName != "Guild" || conn.BotUserID == nil || *conn.BotUserID != "app-1" {
		t.Errorf("connection = %+v, want guild g1 / Guild / bot app-1", conn)
	}
}
