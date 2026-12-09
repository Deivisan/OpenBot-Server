package teamapi

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// channelTailErrorText extracts the wire error message of a Result.
func channelTailErrorText(t *testing.T, res Result) string {
	t.Helper()
	body, ok := res.Body.(map[string]any)
	if !ok {
		t.Fatalf("error body shape %T (%v)", res.Body, res.Body)
	}
	errObj, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("error body shape %v", body)
	}
	text, _ := errObj["message"].(string)
	return text
}

func channelTailAnnounced(router *Router, name string) bool {
	for _, cap := range router.Capabilities() {
		if cap == name {
			return true
		}
	}
	return false
}

func channelTailPeer(memberID string) PeerContext {
	return PeerContext{MemberID: memberID, Protocol: 10, Capabilities: []string{DirectMessagesCapability}}
}

// --- direct-messages --------------------------------------------------------

func TestChannelTailDirectRoundTrip(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	var events []map[string]any
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithChannelTailCapabilities(ChannelTailDeps{
		Direct: NewChannelTailDirectStore(db),
		OnDirectMessage: func(event map[string]any) {
			events = append(events, event)
		},
	})
	if !channelTailAnnounced(router, DirectMessagesCapability) {
		t.Fatalf("direct-messages not announced with its store (attach returned %v)", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	m1, m2 := channelTailPeer("m1"), channelTailPeer("m2")
	dispatch := func(peer PeerContext, method, path string, body string) Result {
		var raw json.RawMessage
		if body != "" {
			raw = json.RawMessage(body)
		}
		return router.DispatchPeer(ctx, method, path, peer, raw)
	}

	// Empty thread list, and the honest member gate.
	res := dispatch(m1, "GET", ChannelTailDirectThreadsRoute, "")
	if res.Status != 200 {
		t.Fatalf("threads status %d (%v)", res.Status, res.Body)
	}
	if threads := routExtDecode[[]ChannelTailDirectThreadSummary](t, res); len(threads) != 0 {
		t.Fatalf("threads = %v, want empty", threads)
	}
	res = router.Dispatch(ctx, "GET", ChannelTailDirectThreadsRoute, nil)
	if res.Status != 403 {
		t.Fatalf("memberless threads status %d, want 403", res.Status)
	}

	// Send validation: self, blank text, missing client id.
	res = dispatch(m1, "POST", ChannelTailDirectMessagesRoute, `{"memberId":"m1","text":"hi","clientMessageId":"c-0"}`)
	if res.Status != 400 || channelTailErrorText(t, res) != "You cannot open a direct message with yourself." {
		t.Fatalf("self send = %d %v", res.Status, res.Body)
	}
	res = dispatch(m1, "POST", ChannelTailDirectMessagesRoute, `{"memberId":"m2","text":"   ","clientMessageId":"c-0"}`)
	if res.Status != 400 || channelTailErrorText(t, res) != "text is required." {
		t.Fatalf("blank text = %d %v", res.Status, res.Body)
	}
	res = dispatch(m1, "POST", ChannelTailDirectMessagesRoute, `{"memberId":"m2","text":"hi"}`)
	if res.Status != 400 || channelTailErrorText(t, res) != "clientMessageId is required." {
		t.Fatalf("missing client id = %d %v", res.Status, res.Body)
	}

	// Send (trimmed), then an idempotent retry with the same client id.
	res = dispatch(m1, "POST", ChannelTailDirectMessagesRoute, `{"memberId":"m2","text":"  hello  ","clientMessageId":"c-1"}`)
	if res.Status != 201 {
		t.Fatalf("send status %d (%v)", res.Status, res.Body)
	}
	msg := routExtDecode[ChannelTailDirectMessage](t, res)
	threadID := ChannelTailDirectThreadID("m1", "m2")
	if msg.ID != "c-1" || msg.ThreadID != threadID || msg.Text != "hello" || msg.Sequence != 1 || msg.SenderMemberID != "m1" || msg.RecipientMemberID != "m2" {
		t.Fatalf("message = %+v", msg)
	}
	res = dispatch(m1, "POST", ChannelTailDirectMessagesRoute, `{"memberId":"m2","text":"hello again","clientMessageId":"c-1"}`)
	if res.Status != 201 {
		t.Fatalf("retry status %d (%v)", res.Status, res.Body)
	}
	if retry := routExtDecode[ChannelTailDirectMessage](t, res); retry.Sequence != 1 || retry.Text != "hello" {
		t.Fatalf("retry = %+v, want the stored first send", retry)
	}
	if len(events) != 2 || events[0]["type"] != "team-direct-message" {
		t.Fatalf("published events = %v", events)
	}

	// m2 reads: snapshot unread state, then mark read (forward only).
	res = router.DispatchPeer(ctx, "GET", "/v1/direct/conversations/m1", m2, nil)
	if res.Status != 200 {
		t.Fatalf("conversation status %d (%v)", res.Status, res.Body)
	}
	snapshot := routExtDecode[ChannelTailDirectSnapshot](t, res)
	if len(snapshot.Messages) != 1 || snapshot.Revision != 1 || snapshot.ReadState.UnreadCount != 1 ||
		snapshot.ReadState.FirstUnreadMessageID == nil || *snapshot.ReadState.FirstUnreadMessageID != "c-1" {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	res = router.DispatchPeer(ctx, "POST", "/v1/direct/conversations/m1/read", m2, json.RawMessage(`{"throughSequence":1}`))
	if res.Status != 200 {
		t.Fatalf("mark read status %d (%v)", res.Status, res.Body)
	}
	if state := routExtDecode[ChannelTailDirectReadState](t, res); state.UnreadCount != 0 || state.ThroughSequence != 1 || state.FirstUnreadMessageID != nil {
		t.Fatalf("read state = %+v", state)
	}
	// A backwards boundary never moves the cursor back.
	res = router.DispatchPeer(ctx, "POST", "/v1/direct/conversations/m1/read", m2, json.RawMessage(`{"throughSequence":-5}`))
	if state := routExtDecode[ChannelTailDirectReadState](t, res); state.ThroughSequence != 1 {
		t.Fatalf("backwards read state = %+v", state)
	}
	// Boundary validation (Bun 400 text).
	for _, body := range []string{`{}`, `{"throughSequence":1.5}`, `{"throughSequence":"1"}`} {
		res = router.DispatchPeer(ctx, "POST", "/v1/direct/conversations/m1/read", m2, json.RawMessage(body))
		if res.Status != 400 || channelTailErrorText(t, res) != "Invalid direct-message read boundary." {
			t.Fatalf("boundary %s = %d %v", body, res.Status, res.Body)
		}
	}

	// m2 replies; m1 now has one unread and the thread list shows it.
	res = dispatch(m2, "POST", ChannelTailDirectMessagesRoute, `{"memberId":"m1","text":"hi back","clientMessageId":"c-2"}`)
	if res.Status != 201 {
		t.Fatalf("reply status %d (%v)", res.Status, res.Body)
	}
	res = dispatch(m1, "GET", ChannelTailDirectThreadsRoute, "")
	threads := routExtDecode[[]ChannelTailDirectThreadSummary](t, res)
	if len(threads) != 1 || threads[0].OtherMemberID != "m2" || threads[0].UnreadCount != 1 || threads[0].LastMessage.ID != "c-2" {
		t.Fatalf("threads = %+v", threads)
	}

	// Paging: latest (limit 1) with older info, before-cursor, around.
	page := func(peer PeerContext, query url.Values) Result {
		return router.DispatchQuery(ctx, "GET", "/v1/direct/conversations/m2/page", peer, query, nil)
	}
	res = page(m1, url.Values{"limit": {"1"}})
	if res.Status != 200 {
		t.Fatalf("page latest status %d (%v)", res.Status, res.Body)
	}
	latest := routExtDecode[ChannelTailDirectPage](t, res)
	if len(latest.Messages) != 1 || latest.Messages[0].ID != "c-2" || !latest.PageInfo.HasOlder ||
		latest.PageInfo.OlderCount != 1 || latest.PageInfo.OlderCursor == nil || latest.PageInfo.OldestAt == nil {
		t.Fatalf("latest page = %+v info=%+v", latest.Messages, latest.PageInfo)
	}
	res = page(m1, url.Values{"before": {*latest.PageInfo.OlderCursor}})
	before := routExtDecode[ChannelTailDirectPage](t, res)
	if len(before.Messages) != 1 || before.Messages[0].ID != "c-1" || before.PageInfo.HasOlder || before.PageInfo.OlderCursor != nil {
		t.Fatalf("before page = %+v info=%+v", before.Messages, before.PageInfo)
	}
	res = page(m1, url.Values{"around": {"c-1"}, "limit": {"2"}})
	around := routExtDecode[ChannelTailDirectPage](t, res)
	if len(around.Messages) != 2 || around.Messages[0].ID != "c-1" || around.Messages[1].ID != "c-2" {
		t.Fatalf("around page = %+v", around.Messages)
	}
	for _, query := range []url.Values{
		{"before": {"x"}, "around": {"c-1"}},
		{"limit": {"0"}},
		{"limit": {"101"}},
		{"limit": {"abc"}},
	} {
		res = page(m1, query)
		if res.Status != 400 {
			t.Fatalf("page query %v = %d (%v), want 400", query, res.Status, res.Body)
		}
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	// Persistence: a fresh store over the same TempDir sees the thread.
	db2, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	reopened := NewChannelTailDirectStore(db2)
	snapshot2, err := reopened.ReadConversation(ctx, "m1", "m2")
	if err != nil {
		t.Fatalf("reopen read: %v", err)
	}
	if len(snapshot2.Messages) != 2 || snapshot2.ReadState.UnreadCount != 1 {
		t.Fatalf("reopened snapshot = %+v", snapshot2)
	}
}

func TestChannelTailDirectMemberGateSeam(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()
	router := NewRouter(newFakeStore(), "test")
	router.WithChannelTailCapabilities(ChannelTailDeps{
		Direct: NewChannelTailDirectStore(db),
		MemberAvailable: func(_ context.Context, memberID string) (bool, error) {
			return memberID != "ghost", nil
		},
	})
	send := func(peer PeerContext, body string) Result {
		return router.DispatchPeer(ctx, "POST", ChannelTailDirectMessagesRoute, peer, json.RawMessage(body))
	}
	res := send(channelTailPeer("m1"), `{"memberId":"ghost","text":"hi","clientMessageId":"c-1"}`)
	if res.Status != 404 || channelTailErrorText(t, res) != "This team member is unavailable." {
		t.Fatalf("ghost recipient = %d %v", res.Status, res.Body)
	}
	res = send(channelTailPeer("ghost"), `{"memberId":"m1","text":"hi","clientMessageId":"c-1"}`)
	if res.Status != 403 || channelTailErrorText(t, res) != "Your team access is unavailable." {
		t.Fatalf("ghost sender = %d %v", res.Status, res.Body)
	}
}

// --- channel-picture-v1 -----------------------------------------------------

func TestChannelTailPictureService(t *testing.T) {
	ctx := context.Background()
	router, channelStore, _ := openChannelRouter(t, ChannelsDeps{})
	saveChannel(t, router, "c1", channelDraftBasic)
	router.WithChanExt(newFakeStore(), ChanExtDeps{Channels: channelStore})

	var changed []string
	svc := &ChannelTailPictureService{
		Channels: channelStore,
		Images:   NewChanExtChannelImages(t.TempDir()),
		OnChanged: func(channelID string, revision int64) {
			changed = append(changed, channelID)
		},
	}
	announced := router.WithChannelTailCapabilities(ChannelTailDeps{Pictures: svc})
	if !channelTailAnnounced(router, ChannelPictureCapability) {
		t.Fatalf("channel-picture-v1 not announced with its producer (attach returned %v)", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	privileged := ChannelTailPictureViewer{Privileged: true}
	png := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, []byte("pixels")...)

	channel, err := svc.PutChannelImage(ctx, privileged, "c1", "image/png; charset=binary", png)
	if err != nil {
		t.Fatalf("put png: %v", err)
	}
	if channel.ImageURL == nil || !strings.HasPrefix(*channel.ImageURL, "openbot-avatar://channel/c1?v=") {
		t.Fatalf("imageUrl = %v", channel.ImageURL)
	}
	version := (*channel.ImageURL)[len("openbot-avatar://channel/c1?v="):]
	version = version[:strings.Index(version, "&")]
	resolved, err := svc.ResolveChannelImage(ctx, privileged, "c1", version)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if string(resolved.Bytes) != string(png) || resolved.MimeType != "image/png" || resolved.Version != version {
		t.Fatalf("resolved = %q %s %s", resolved.Bytes, resolved.MimeType, resolved.Version)
	}
	firstPath := resolved.Name

	// Wrong version and unknown channel are the Bun 404s.
	if _, err := svc.ResolveChannelImage(ctx, privileged, "c1", "nope"); err == nil {
		t.Fatal("wrong version must 404")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 404 || rpcErr.Message != "Agent avatar not found." {
		t.Fatalf("wrong version err = %v", err)
	}
	if _, err := svc.PutChannelImage(ctx, privileged, "nope", "image/png", png); err == nil {
		t.Fatal("unknown channel must 404")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 404 {
		t.Fatalf("unknown channel err = %v", err)
	}

	// Mime and signature gates (415 / 400 with the Bun texts).
	if _, err := svc.PutChannelImage(ctx, privileged, "c1", "image/gif", png); err == nil {
		t.Fatal("gif must 415")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 415 || rpcErr.Message != "Choose a PNG, JPEG, or WebP image." {
		t.Fatalf("gif err = %v", err)
	}
	jpegBytes := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00}
	if _, err := svc.PutChannelImage(ctx, privileged, "c1", "image/png", jpegBytes); err == nil {
		t.Fatal("jpeg bytes as png must 400")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 400 || rpcErr.Message != "Choose a valid PNG, JPEG, or WebP image up to 512 KB." {
		t.Fatalf("jpeg-as-png err = %v", err)
	}

	// A channel whose members are all hidden is invisible (404).
	hiddenViewer := ChannelTailPictureViewer{HiddenAgents: map[string]bool{"a1": true, "a2": true}}
	if _, err := svc.ResolveChannelImage(ctx, hiddenViewer, "c1", version); err == nil {
		t.Fatal("hidden channel must 404")
	}

	// Replace: the previous file is removed; delete clears both.
	if _, err := svc.PutChannelImage(ctx, privileged, "c1", "image/png", append(png, 'x')); err != nil {
		t.Fatalf("replace png: %v", err)
	}
	foundFirst := false
	entries, err := os.ReadDir(svc.Images.chanExtDirectory("c1"))
	if err != nil {
		t.Fatalf("list image dir: %v", err)
	}
	for _, entry := range entries {
		if entry.Name() == firstPath {
			foundFirst = true
		}
	}
	if foundFirst {
		t.Fatal("previous channel image file must be removed on replace")
	}
	channel, err = svc.DeleteChannelImage(ctx, privileged, "c1")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if channel.ImageURL != nil {
		t.Fatalf("imageUrl after delete = %v", channel.ImageURL)
	}
	entries, err = os.ReadDir(svc.Images.chanExtDirectory("c1"))
	if err != nil {
		t.Fatalf("list image dir after delete: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("image files after delete = %v", entries)
	}
	if len(changed) != 3 {
		t.Fatalf("OnChanged fires = %v, want put+replace+delete", changed)
	}
}

// --- file-request-id-v1 -----------------------------------------------------

func TestChannelTailFileRequestID(t *testing.T) {
	claimed := PeerContext{Protocol: 10, Capabilities: []string{FileRequestIDCapability}}
	if !ChannelTailPeerFileRequestID(claimed) {
		t.Fatal("protocol 10 + claim must pass the gate")
	}
	if ChannelTailPeerFileRequestID(PeerContext{Protocol: 9, Capabilities: []string{FileRequestIDCapability}}) {
		t.Fatal("protocol 9 must not pass the gate")
	}
	if ChannelTailPeerFileRequestID(PeerContext{Protocol: 10}) {
		t.Fatal("unclaimed must not pass the gate")
	}
	sha := strings.Repeat("a", 64)
	frame, err := ChannelTailFileOpenFrame("t-1", "a.png", "image/png", sha, 12, "req-7", claimed)
	if err != nil {
		t.Fatalf("frame: %v", err)
	}
	if frame["requestId"] != "req-7" || frame["transferId"] != "t-1" || frame["type"] != "file-open" {
		t.Fatalf("frame = %v", frame)
	}
	// Gate off: the requestId is dropped, the frame still builds.
	frame, err = ChannelTailFileOpenFrame("t-1", "a.png", "image/png", sha, 12, "req-7", PeerContext{Protocol: 10})
	if err != nil {
		t.Fatalf("gate-off frame: %v", err)
	}
	if _, present := frame["requestId"]; present {
		t.Fatalf("gate-off frame carries requestId: %v", frame)
	}
	// Malformed inputs are the Bun invalid-frame throw.
	for name, build := range map[string]func() (map[string]any, error){
		"bad transfer": func() (map[string]any, error) {
			return ChannelTailFileOpenFrame("bad id!", "a.png", "image/png", sha, 1, "", claimed)
		},
		"bad sha": func() (map[string]any, error) {
			return ChannelTailFileOpenFrame("t-1", "a.png", "image/png", "xyz", 1, "", claimed)
		},
		"oversize": func() (map[string]any, error) {
			return ChannelTailFileOpenFrame("t-1", "a.png", "image/png", sha, 101*1024*1024, "", claimed)
		},
		"bad requestId": func() (map[string]any, error) {
			return ChannelTailFileOpenFrame("t-1", "a.png", "image/png", sha, 1, "bad id!", claimed)
		},
	} {
		if _, err := build(); err == nil {
			t.Fatalf("%s must be rejected", name)
		}
	}
}

// --- media-approval-choice-v1 ----------------------------------------------

type channelTailFakePending struct {
	holds []*acp.PendingRequest
}

func (f *channelTailFakePending) PendingRequests() []*acp.PendingRequest { return f.holds }
func (f *channelTailFakePending) RespondToApproval(json.RawMessage, string) error {
	return nil
}
func (f *channelTailFakePending) RespondToPrompt(json.RawMessage, map[string][]string) error {
	return nil
}

func TestChannelTailMediaApprovalAdapter(t *testing.T) {
	ctx := context.Background()
	adapter := &ChannelTailPendingMediaApproval{
		Pending: &channelTailFakePending{holds: []*acp.PendingRequest{
			{ID: json.RawMessage("7"), AgentID: "a1"},
		}},
		Muted: WebhookMiscMediaMutedInDir(t.TempDir()),
	}
	// No media offer is ever fabricated from a generic ACP hold.
	offer, hold, err := adapter.PendingMediaApproval(ctx, "a1", json.RawMessage("7"))
	if err != nil || offer != nil || hold != nil {
		t.Fatalf("pending media = %v %v %v, want absence", offer, hold, err)
	}
	if err := adapter.RespondToMediaApproval(ctx, "a1", json.RawMessage("7"), RoutExtMediaChoice{}, false); err != ErrRoutExtMediaApprovalInactive {
		t.Fatalf("respond err = %v, want inactive", err)
	}
	if _, err := adapter.RespondToCreditsHold(ctx, "a1", json.RawMessage("7"), "skip", false, false); err != ErrRoutExtMediaApprovalInactive {
		t.Fatalf("hold respond err = %v, want inactive", err)
	}
	// The muted half is the real preference store.
	if err := adapter.SetMediaApprovalMuted(ctx, "m1", false, true); err != nil {
		t.Fatalf("set muted: %v", err)
	}
	muted, err := adapter.MediaApprovalMuted(ctx, "m1", false)
	if err != nil || !muted {
		t.Fatalf("muted = %v %v, want true", muted, err)
	}
	muted, err = adapter.MediaApprovalMuted(ctx, "m2", false)
	if err != nil || muted {
		t.Fatalf("other member muted = %v %v, want false", muted, err)
	}

	// Routed: read answers nulls, respond 409, muted/read the preference.
	router, _ := routExtRouter(t, RoutExtDeps{MediaApproval: adapter})
	if !channelTailAnnounced(router, RoutExtMediaApprovalChoiceCapability) {
		t.Fatal("media-approval-choice-v1 must announce with the rout_ext source wired")
	}
	peer := PeerContext{MemberID: "m1", Protocol: 10}
	res := routExtDispatchPeer(t, router, peer, "/v1/agent-approvals/media/read", `{"agentId":"a1","requestId":"req1"}`)
	if res.Status != 200 {
		t.Fatalf("media read status %d (%v)", res.Status, res.Body)
	}
	var read struct {
		Media *RoutExtMediaOffer  `json:"media"`
		Hold  *RoutExtCreditsHold `json:"hold"`
	}
	read = routExtDecode[struct {
		Media *RoutExtMediaOffer  `json:"media"`
		Hold  *RoutExtCreditsHold `json:"hold"`
	}](t, res)
	if read.Media != nil || read.Hold != nil {
		t.Fatalf("media read = %+v, want nulls", read)
	}
	res = routExtDispatchPeer(t, router, peer, "/v1/agent-approvals/media/respond",
		`{"agentId":"a1","requestId":"req1","choice":{"model":"img-1","aspect":null,"resolution":null,"duration":null,"audio":false}}`)
	if res.Status != 409 {
		t.Fatalf("media respond status %d (%v), want 409", res.Status, res.Body)
	}
	res = routExtDispatchPeer(t, router, peer, "/v1/agent-approvals/media/muted/read", `{}`)
	if res.Status != 200 {
		t.Fatalf("muted read status %d (%v)", res.Status, res.Body)
	}
	var mutedWire = routExtDecode[struct {
		Muted bool `json:"muted"`
	}](t, res)
	if !mutedWire.Muted {
		t.Fatalf("muted read = %+v, want true", mutedWire)
	}

	// The channel_tail attach alone (no rout_ext routes) must not
	// announce a capability whose handlers do not exist.
	bare := NewRouter(newFakeStore(), "test")
	bare.WithChannelTailCapabilities(ChannelTailDeps{MediaApproval: adapter})
	if channelTailAnnounced(bare, RoutExtMediaApprovalChoiceCapability) {
		t.Fatal("media-approval-choice-v1 announced without serving routes")
	}
	if err := bare.Validate(); err != nil {
		t.Fatalf("Validate bare: %v", err)
	}
}

// --- deferred tails ----------------------------------------------------------

func TestChannelTailDeferredUnannounced(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithChannelTailCapabilities(ChannelTailDeps{})
	if len(announced) != 0 {
		t.Fatalf("announced with no producers: %v", announced)
	}
	for _, name := range []string{
		DirectMessagesCapability, ChannelPictureCapability, FileRequestIDCapability,
		RoutExtMediaApprovalChoiceCapability, ConvExtConversationDeltaCapability,
		ConvExtMessageClientIDCapability,
	} {
		if channelTailAnnounced(router, name) {
			t.Fatalf("%s announced without a producer", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	res := router.DispatchPeer(context.Background(), "GET", ChannelTailDirectThreadsRoute, channelTailPeer("m1"), nil)
	if res.Status != 404 {
		t.Fatalf("direct route without store = %d, want 404", res.Status)
	}
	// The conv_ext pure producers exist (and are tested there) but
	// stay unannounced from this attach too: no application point.
	projected, err := ConvExtWithConversationDeltaItemType(
		map[string]any{"type": "conversation-delta"},
		map[string]any{"itemType": "tool-call"}, false)
	if err != nil {
		t.Fatalf("delta producer: %v", err)
	}
	if record, ok := projected.(map[string]any); !ok || record["itemType"] != "tool-call" {
		t.Fatalf("delta projection = %v", projected)
	}
	if _, _, err := ConvExtDecodeMessageClientID(map[string]any{"clientMessageId": ""}); err == nil {
		t.Fatal("strict client-id decode must reject an empty id")
	}
}
