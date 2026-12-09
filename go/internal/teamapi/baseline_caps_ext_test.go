package teamapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// Hermetic tests for the baseline-literals lane
// (baseline_caps_ext.go). Fixtures are local to this file plus the
// package's sqlStoreFixture / newFakeStore (same-package test
// helpers). No network, no real userData, no real keys: the SQLite
// store lives in t.TempDir() and the files store likewise.

func baselineCapAnnounced(router *Router, name string) bool {
	for _, cap := range router.Capabilities() {
		if cap == name {
			return true
		}
	}
	return false
}

func baselineDispatch(t *testing.T, router *Router, method, path, body string) Result {
	t.Helper()
	var raw json.RawMessage
	if body != "" {
		raw = json.RawMessage(body)
	}
	return router.Dispatch(context.Background(), method, path, raw)
}

func baselineDecodeBody[T any](t *testing.T, res Result) T {
	t.Helper()
	encoded, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal result body: %v (%+v)", err, res.Body)
	}
	var out T
	if err := json.Unmarshal(encoded, &out); err != nil {
		t.Fatalf("decode result body %s: %v", encoded, err)
	}
	return out
}

// baselineExpectedAnnounced is the exact announcement set with a
// complete producer (see the file header of baseline_caps_ext.go).
func baselineExpectedAnnounced() []string {
	return []string{
		ConversationPaginationCapability,
		ConversationUnreadCapability,
		MediaAttachmentsCapability,
		EmlAttachmentsCapability,
		ZipAttachmentsCapability,
		Mp4AttachmentsCapability,
		SvgAttachmentsCapability,
		AnyFileAttachmentsCapability,
	}
}

func TestBaselineCapsExtAnnouncesOnlyVerified(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	announced := router.WithBaselineCapsExt(sqlStore)

	want := baselineExpectedAnnounced()
	if len(announced) != len(want) {
		t.Fatalf("announced = %v, want %v", announced, want)
	}
	for i, name := range want {
		if announced[i] != name {
			t.Fatalf("announced[%d] = %q, want %q (full: %v)", i, announced[i], name, announced)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithBaselineCapsExt: %v", err)
	}

	// (a) Every announced capability appears in Capabilities() and
	// every route ref in its def resolves to a served handler.
	// (Attachment defs are zero-route by design — REF-served, like
	// WithAttachmentBinaryREF — so they are vacuously served here
	// and proven by TestBaselineAttachmentExtensionsAccepted.)
	for _, name := range want {
		if !baselineCapAnnounced(router, name) {
			t.Fatalf("%s announced by the attach but missing from Capabilities()", name)
		}
	}
	sawDef := map[string]bool{}
	for _, def := range router.defs {
		sawDef[def.Name] = true
		if !def.Announced {
			continue
		}
		for _, ref := range def.Routes {
			route, _, _ := router.lookup(ref.Method, ref.Path)
			if route.Pattern == "" || route.Handler == nil {
				t.Fatalf("announced %s route %s %s has no handler", def.Name, ref.Method, ref.Path)
			}
		}
	}

	// (b) Every deferred literal stays unannounced but declared.
	for _, deferred := range deferredBaselineCapabilities() {
		if baselineCapAnnounced(router, deferred.Name) {
			t.Fatalf("deferred %s announced without a producer", deferred.Name)
		}
		if !sawDef[deferred.Name] {
			t.Fatalf("deferred %s has no manifest entry", deferred.Name)
		}
	}

	// The pagination producer serves: GET conversation-page 200.
	res := baselineDispatch(t, router, "GET", "/v1/agents/a1/conversation-page", "")
	if res.Status != 200 {
		t.Fatalf("conversation-page status = %d, want 200 (%v)", res.Status, res.Body)
	}
}

func TestBaselineCapsExtFakeStoreHonestUnread(t *testing.T) {
	fake := newFakeStore()
	fake.addAgent("a1", `{"id":"a1","name":"Rodin"}`)
	router := NewRouter(fake, "test")
	announced := router.WithBaselineCapsExt(fake)

	// Pagination announces (core route handler exists regardless of
	// the store implementation); unread does NOT (fakeStore has no
	// BaselineMarkConversationUnread seam); the attachment REF
	// literals announce (zero-route defs, REF producer documented).
	if !baselineCapAnnounced(router, ConversationPaginationCapability) {
		t.Fatal("conversation-pagination not announced with the core route served")
	}
	if baselineCapAnnounced(router, ConversationUnreadCapability) {
		t.Fatal("conversation-unread announced without the store seam")
	}
	found := false
	for _, name := range announced {
		if name == ConversationUnreadCapability {
			found = true
		}
	}
	if found {
		t.Fatalf("announced = %v, want no conversation-unread without the seam", announced)
	}
	for _, name := range baselineAttachmentCapabilities {
		if !baselineCapAnnounced(router, name) {
			t.Fatalf("%s not announced (REF-served zero-route def)", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// The unread route exists (honest 400, not 404) without the seam.
	res := baselineDispatch(t, router, "POST", "/v1/agents/a1/conversation/unread", `{}`)
	if res.Status != 400 {
		t.Fatalf("unread without seam status = %d, want 400 honest", res.Status)
	}
	// Unknown agent still 404s before the seam check (Bun order).
	res = baselineDispatch(t, router, "POST", "/v1/agents/nope/conversation/unread", `{}`)
	if res.Status != 404 {
		t.Fatalf("unread unknown agent status = %d, want 404", res.Status)
	}

	// A nil store attach answers honest 400 on the route too.
	router2 := NewRouter(newFakeStore(), "test")
	router2.WithBaselineCapsExt(nil)
	res = baselineDispatch(t, router2, "POST", "/v1/agents/a1/conversation/unread", `{}`)
	if res.Status != 400 {
		t.Fatalf("unread with nil store status = %d, want 400 honest", res.Status)
	}
}

func TestBaselineConversationUnreadMarksAllUnread(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	// Fixture: a1/th1 with m1 (user), m2/m3 (assistant, with text).
	// Move the cursor to the last message first: nothing unread.
	if _, err := sqlStore.MarkRead(ctx, "th1", "th1", "m3"); err != nil {
		t.Fatalf("MarkRead: %v", err)
	}
	before, err := sqlStore.ReadState(ctx, "th1", "th1")
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	if before.UnreadCount != 0 || before.ThroughMessageID == nil || *before.ThroughMessageID != "m3" {
		t.Fatalf("state before unread = %+v, want unread 0 through m3", before)
	}

	router := NewRouter(sqlStore, "test")
	router.WithBaselineCapsExt(sqlStore)

	type readStateWire struct {
		UnreadCount          int     `json:"unreadCount"`
		FirstUnreadMessageID *string `json:"firstUnreadMessageId"`
		ThroughMessageID     *string `json:"throughMessageId"`
	}
	res := baselineDispatch(t, router, "POST", "/v1/agents/a1/conversation/unread", `{}`)
	if res.Status != 200 {
		t.Fatalf("unread status = %d, want 200 (%v)", res.Status, res.Body)
	}
	state := baselineDecodeBody[readStateWire](t, res)
	if state.UnreadCount != 2 {
		t.Fatalf("unreadCount = %d, want 2 (m2, m3)", state.UnreadCount)
	}
	if state.ThroughMessageID != nil {
		t.Fatalf("throughMessageId = %v, want nil (null cursor)", *state.ThroughMessageID)
	}
	if state.FirstUnreadMessageID == nil || *state.FirstUnreadMessageID != "m2" {
		t.Fatalf("firstUnreadMessageId = %v, want m2", state.FirstUnreadMessageID)
	}

	// Idempotent: a second mark-unread answers the same state.
	res = baselineDispatch(t, router, "POST", "/v1/agents/a1/conversation/unread", `{}`)
	if res.Status != 200 {
		t.Fatalf("second unread status = %d, want 200", res.Status)
	}
	if again := baselineDecodeBody[readStateWire](t, res); again.UnreadCount != 2 || again.ThroughMessageID != nil {
		t.Fatalf("second unread state = %+v, want unread 2 through nil", again)
	}

	// Unknown agent: 404 agent_not_found.
	res = baselineDispatch(t, router, "POST", "/v1/agents/nope/conversation/unread", `{}`)
	if res.Status != 404 {
		t.Fatalf("unread unknown agent status = %d, want 404", res.Status)
	}

	// Non-object body: 400.
	res = baselineDispatch(t, router, "POST", "/v1/agents/a1/conversation/unread", `[1]`)
	if res.Status != 400 {
		t.Fatalf("unread array body status = %d, want 400", res.Status)
	}

	// Peer gates (Bun route-agent-conversation.ts:81-88): a peer
	// that claims capabilities without conversation-unread gets
	// 400; protocol < 3 gets 400 even with the claim; a peer with
	// the claim passes.
	noClaim := PeerContext{SessionID: "sess-1", MemberID: "m1", Protocol: 10, Capabilities: []string{"capability-baseline-v1"}}
	if res := router.DispatchPeer(ctx, "POST", "/v1/agents/a1/conversation/unread", noClaim, json.RawMessage(`{}`)); res.Status != 400 {
		t.Fatalf("unread without claim status = %d, want 400 gate", res.Status)
	}
	oldProtocol := PeerContext{SessionID: "sess-1", MemberID: "m1", Protocol: 2, Capabilities: []string{ConversationUnreadCapability}}
	if res := router.DispatchPeer(ctx, "POST", "/v1/agents/a1/conversation/unread", oldProtocol, json.RawMessage(`{}`)); res.Status != 400 {
		t.Fatalf("unread protocol 2 status = %d, want 400 gate", res.Status)
	}
	claimed := PeerContext{SessionID: "sess-1", MemberID: "m1", Protocol: 10, Capabilities: []string{ConversationUnreadCapability}}
	if res := router.DispatchPeer(ctx, "POST", "/v1/agents/a1/conversation/unread", claimed, json.RawMessage(`{}`)); res.Status != 200 {
		t.Fatalf("unread with claim status = %d, want 200", res.Status)
	}
}

func TestBaselineAttachmentExtensionsAccepted(t *testing.T) {
	// The producer behind the six attachment literals: the files
	// store accepts an upload of any extension (no gate in
	// files.Store.open), stages it, and saves it as an attachment.
	cases := []struct {
		name string
		mime string
	}{
		{"mail.eml", "message/rfc822"},
		{"song.mp3", "audio/mpeg"},
		{"clip.mov", "video/quicktime"},
		{"archive.zip", "application/zip"},
		{"video.mp4", "video/mp4"},
		{"icon.svg", "image/svg+xml"},
		{"data.bin", "application/octet-stream"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := files.New(t.TempDir())
			payload := []byte(fmt.Sprintf("baseline-bytes-%d", i))
			sum := sha256.Sum256(payload)
			transferID := fmt.Sprintf("up-baseline-%d", i)
			replies := s.Control(map[string]any{
				"version":    2,
				"type":       "file-open",
				"transferId": transferID,
				"name":       tc.name,
				"size":       uint64(len(payload)),
				"mimeType":   tc.mime,
				"sha256":     hex.EncodeToString(sum[:]),
			})
			if len(replies) != 1 || replies[0]["type"] != "file-ack" {
				t.Fatalf("file-open %s replies = %v, want one file-ack", tc.name, replies)
			}
			if replies := s.Chunk(files.EncodeChunk(transferID, 0, payload)); len(replies) != 0 {
				t.Fatalf("chunk %s replies = %v, want none", tc.name, replies)
			}
			if replies := s.Control(map[string]any{
				"version": 2, "type": "file-complete", "transferId": transferID,
			}); len(replies) != 0 {
				t.Fatalf("file-complete %s replies = %v, want none", tc.name, replies)
			}
			staged, ok := s.TakeStaged(transferID)
			if !ok {
				t.Fatalf("upload %s not staged for save", tc.name)
			}
			summary, ferr := s.SaveAttachment(staged, "", "")
			if ferr != nil {
				t.Fatalf("save %s: %v", tc.name, ferr)
			}
			id, _ := summary["id"].(string)
			if id == "" {
				t.Fatalf("summary for %s has no id: %v", tc.name, summary)
			}
			if summary["name"] != tc.name {
				t.Fatalf("summary name = %v, want %s", summary["name"], tc.name)
			}
		})
	}
}

func TestBaselineCapsExtIdempotentReattach(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	first := router.WithBaselineCapsExt(sqlStore)
	second := router.WithBaselineCapsExt(sqlStore)
	if len(first) != len(second) {
		t.Fatalf("reattach announced = %v, want same as first %v", second, first)
	}
	// No duplicated defs after the second attach.
	counts := map[string]int{}
	for _, def := range router.defs {
		counts[def.Name]++
	}
	for _, name := range baselineExpectedAnnounced() {
		if counts[name] != 1 {
			t.Fatalf("def %s count = %d, want exactly 1", name, counts[name])
		}
	}
	for _, deferred := range deferredBaselineCapabilities() {
		if counts[deferred.Name] != 1 {
			t.Fatalf("deferred def %s count = %d, want exactly 1", deferred.Name, counts[deferred.Name])
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after reattach: %v", err)
	}
}
