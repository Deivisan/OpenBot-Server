package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// --- withdraw (store producer) ----------------------------------------------

// TestFeedbackFinalWithdrawAttachAndRoute: with a Store the attach
// announces feedback-withdraw-v1 (never phone/memory/media without
// producers) and the route resolves the stored card to the honest
// headless-parity status ("signedOut" — no GitHub service here).
func TestFeedbackFinalWithdrawAttachAndRoute(t *testing.T) {
	store := feedbackMemoriesStore(t, feedbackMemoriesCardRow("m1", "feedback-sent:42"))
	router := NewRouter(store, "test")
	announced := router.WithFeedbackFinalCapabilities(FeedbackFinalDeps{Store: store})
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !feedbackAnnounced(router, FeedbackWithdrawCapability) {
		t.Fatalf("feedback-withdraw-v1 not announced (attached %v)", announced)
	}
	for _, name := range []string{PhoneFeedbackCapability, MemoryChangesCapability, RoutExtMediaApprovalChoiceCapability} {
		if feedbackAnnounced(router, name) {
			t.Fatalf("%s announced without producer", name)
		}
	}
	owner := feedbackPeer(RoleOwner, FeedbackWithdrawCapability)
	res := router.DispatchPeer(context.Background(), "POST", FeedbackWithdrawRoute, owner,
		json.RawMessage(`{"agentId":"a1","messageId":"m1"}`))
	if res.Status != 200 {
		t.Fatalf("withdraw status = %d, want 200 (%v)", res.Status, res.Body)
	}
	body, ok := res.Body.(map[string]any)
	if !ok || body["status"] != "signedOut" {
		t.Fatalf("withdraw body = %v, want status signedOut", res.Body)
	}
}

// TestFeedbackFinalWithdrawRemoteHookViaConstructor: the constructor
// wires the remote/rewrite hooks through the shared producer — a
// "withdrawn" remote answer rewrites the cards once.
func TestFeedbackFinalWithdrawRemoteHookViaConstructor(t *testing.T) {
	store := feedbackMemoriesStore(t, feedbackMemoriesCardRow("m1", "feedback-sent:7"))
	rewrote := 0
	source := NewFeedbackFinalWithdrawSource(store,
		func(_ context.Context, issueNumber int64) (string, error) {
			if issueNumber != 7 {
				t.Fatalf("remote issue = %d, want 7", issueNumber)
			}
			return "withdrawn", nil
		},
		func(_ context.Context, threadID string, issueNumber int64) (int, error) {
			rewrote++
			if threadID != "th1" || issueNumber != 7 {
				t.Fatalf("rewrite args = (%q, %d), want (th1, 7)", threadID, issueNumber)
			}
			return 1, nil
		})
	status, err := source.WithdrawFeedback(context.Background(), "a1", "m1")
	if err != nil || status != "withdrawn" || rewrote != 1 {
		t.Fatalf("withdraw = %q err=%v rewrote=%d, want withdrawn/1", status, err, rewrote)
	}
}

// --- phone-feedback (gated: no sender) --------------------------------------

// TestFeedbackFinalPhoneGateDirect: nil and typed-nil senders gate
// off to a true nil interface; a real source passes through.
func TestFeedbackFinalPhoneGateDirect(t *testing.T) {
	if gated, present := FeedbackFinalPhoneGate(nil); gated != nil || present {
		t.Fatalf("gate(nil) = (%v, %v), want (nil, false)", gated, present)
	}
	var typedNil *fakePhoneSource
	if gated, present := FeedbackFinalPhoneGate(typedNil); gated != nil || present {
		t.Fatalf("gate(typed-nil) = (%v, %v), want (nil, false)", gated, present)
	}
	real := &fakePhoneSource{}
	if gated, present := FeedbackFinalPhoneGate(real); !present || gated == nil {
		t.Fatalf("gate(real) present = %v, want true", present)
	}
}

// TestFeedbackFinalPhoneGatedWithoutSender: without a sender the
// attach never announces phone-feedback-v1 and the route answers the
// honest 400 after its gates — for a nil source and for a typed-nil
// source alike (no announce, no panic).
func TestFeedbackFinalPhoneGatedWithoutSender(t *testing.T) {
	phoneBody := `{"requestId":7,"phone":{"platform":"Android","appVersion":"1.0","system":"Android 15","network":"wifi","log":"line"}}`
	tests := []struct {
		name  string
		phone PhoneFeedbackSource
	}{
		{name: "nil sender"},
		{name: "typed-nil sender", phone: (*fakePhoneSource)(nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := feedbackMemoriesStore(t)
			router := NewRouter(store, "test")
			router.WithFeedbackFinalCapabilities(FeedbackFinalDeps{Store: store, Phone: tt.phone})
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			if feedbackAnnounced(router, PhoneFeedbackCapability) {
				t.Fatal("phone-feedback-v1 announced without a sender")
			}
			owner := feedbackPeer(RoleOwner, PhoneFeedbackCapability)
			res := router.DispatchPeer(context.Background(), "POST", PhoneFeedbackRoute, owner, json.RawMessage(phoneBody))
			if res.Status != 400 || convErrCode(t, res) != "unsupported" {
				t.Fatalf("gated phone status/code = %d/%q, want 400/unsupported", res.Status, convErrCode(t, res))
			}
		})
	}
}

// TestFeedbackFinalPhoneAnnouncedWithSender: a real (non-nil) sender
// flips the announcement and the route serves 204 through it.
func TestFeedbackFinalPhoneAnnouncedWithSender(t *testing.T) {
	store := feedbackMemoriesStore(t)
	fake := &fakePhoneSource{}
	router := NewRouter(store, "test")
	router.WithFeedbackFinalCapabilities(FeedbackFinalDeps{Store: store, Phone: fake})
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !feedbackAnnounced(router, PhoneFeedbackCapability) {
		t.Fatal("phone-feedback-v1 not announced with a real sender")
	}
	phoneBody := `{"requestId":7,"phone":{"platform":"Android","appVersion":"1.0","system":"Android 15","network":"wifi","log":"line"}}`
	owner := feedbackPeer(RoleOwner, PhoneFeedbackCapability)
	res := router.DispatchPeer(context.Background(), "POST", PhoneFeedbackRoute, owner, json.RawMessage(phoneBody))
	if res.Status != 204 {
		t.Fatalf("phone status = %d, want 204 (%v)", res.Status, res.Body)
	}
	if len(fake.calls) != 1 || fake.calls[0].phone.Platform != "Android" {
		t.Fatalf("sender calls = %+v, want one Android call", fake.calls)
	}
}

// --- memory-changes (writer hook) -------------------------------------------

func feedbackFinalChange(action string) RoutExtConversationMemoryChange {
	return RoutExtConversationMemoryChange{MemoryID: "mem1", Action: action, Text: "likes tea"}
}

// TestFeedbackFinalMemoryWriterAndProjection: the SQLStore writer
// persists the Bun stamp row (system/completed, itemType
// memory-changes, count text, validated memoryChanges in the JSON),
// re-writing is idempotent, empty input writes nothing, invalid
// actions are refused, >50 changes cap at 50, and the projector
// reads the stamp back (including the notChanged text variant).
func TestFeedbackFinalMemoryWriterAndProjection(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	previous := "likes coffee"
	changes := []RoutExtConversationMemoryChange{
		{MemoryID: "mem1", Action: "saved", Text: "likes tea"},
		{MemoryID: "mem2", Action: "updated", Text: "likes tea", PreviousText: &previous},
	}
	if err := sqlStore.WriteMemoryChangesMessage(ctx, "th1", "turn-1", changes); err != nil {
		t.Fatalf("WriteMemoryChangesMessage: %v", err)
	}
	// Idempotent re-run (crash between stamp and caller bookkeeping).
	if err := sqlStore.WriteMemoryChangesMessage(ctx, "th1", "turn-1", changes); err != nil {
		t.Fatalf("idempotent rewrite: %v", err)
	}
	row, err := sqlStore.MessageRow(ctx, "th1", "turn-1:memory-changes")
	if err != nil || row == nil {
		t.Fatalf("stamp row = %v err=%v, want present", row, err)
	}
	message, got := projectFeedbackFinalMemoryChangesRow(*row)
	if message == nil {
		t.Fatal("stamp row did not project")
	}
	if message.Author != "system" || message.Status != "completed" || message.ItemType != FeedbackFinalMemoryChangesItemType {
		t.Fatalf("projected stamp = %+v", message)
	}
	if message.Text != "Memory: 1 saved, 1 updated, 0 forgotten." {
		t.Fatalf("stamp text = %q", message.Text)
	}
	if len(got) != 2 || got[0].Action != "saved" || got[1].PreviousText == nil || *got[1].PreviousText != "likes coffee" {
		t.Fatalf("projected changes = %+v", got)
	}
	if message.TurnID == nil || *message.TurnID != "turn-1" {
		t.Fatalf("stamp turnId = %v, want turn-1", message.TurnID)
	}

	// notChanged variant text (Bun withConflicts string).
	conflict := []RoutExtConversationMemoryChange{
		feedbackFinalChange("saved"),
		{MemoryID: "mem9", Action: "notChanged", Text: "stale"},
	}
	if err := sqlStore.WriteMemoryChangesMessage(ctx, "th1", "turn-2", conflict); err != nil {
		t.Fatalf("conflict stamp: %v", err)
	}
	row2, _ := sqlStore.MessageRow(ctx, "th1", "turn-2:memory-changes")
	message2, _ := projectFeedbackFinalMemoryChangesRow(*row2)
	if message2 == nil || message2.Text != "Memory: 1 saved, 0 updated, 0 forgotten, 1 not changed because another thread changed it first." {
		t.Fatalf("conflict stamp text = %q", message2.Text)
	}

	// Empty writes nothing; invalid action is refused and writes nothing.
	if err := sqlStore.WriteMemoryChangesMessage(ctx, "th1", "turn-3", nil); err != nil {
		t.Fatalf("empty stamp: %v", err)
	}
	if row3, _ := sqlStore.MessageRow(ctx, "th1", "turn-3:memory-changes"); row3 != nil {
		t.Fatal("empty stamp wrote a row")
	}
	if err := sqlStore.WriteMemoryChangesMessage(ctx, "th1", "turn-4",
		[]RoutExtConversationMemoryChange{{MemoryID: "mem1", Action: "bogus", Text: "x"}}); err == nil {
		t.Fatal("invalid action accepted")
	}
	if row4, _ := sqlStore.MessageRow(ctx, "th1", "turn-4:memory-changes"); row4 != nil {
		t.Fatal("invalid stamp wrote a row")
	}

	// The 50-change cap applies (Bun slice) before validation.
	many := make([]RoutExtConversationMemoryChange, 60)
	for i := range many {
		many[i] = RoutExtConversationMemoryChange{MemoryID: "mem1", Action: "saved", Text: "x"}
	}
	if err := sqlStore.WriteMemoryChangesMessage(ctx, "th1", "turn-5", many); err != nil {
		t.Fatalf("capped stamp: %v", err)
	}
	row5, _ := sqlStore.MessageRow(ctx, "th1", "turn-5:memory-changes")
	_, got5 := projectFeedbackFinalMemoryChangesRow(*row5)
	if len(got5) != 50 {
		t.Fatalf("capped changes = %d, want 50", len(got5))
	}

	// A non-stamp row never projects.
	plain := MessageRow{MessageID: "m1", Author: "system", Status: "completed",
		MessageJSON: `{"id":"m1","author":"system","status":"completed","itemType":"other","text":"hi"}`}
	if message, _ := projectFeedbackFinalMemoryChangesRow(plain); message != nil {
		t.Fatal("non-stamp row projected as a stamp")
	}
}

// TestFeedbackFinalMemoryCollectorFlush: the collector accumulates a
// pass and Flush writes it once through the writer hook; a nil
// writer refuses pending outcomes instead of dropping them.
func TestFeedbackFinalMemoryCollectorFlush(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	collector := &FeedbackFinalMemoryChangesCollector{}
	collector.Record(feedbackFinalChange("saved"))
	collector.RecordAll([]RoutExtConversationMemoryChange{{MemoryID: "mem2", Action: "forgotten", Text: "gone"}})
	if collector.Len() != 2 {
		t.Fatalf("collector len = %d, want 2", collector.Len())
	}
	if err := collector.Flush(ctx, nil, "th1", "turn-1"); err == nil {
		t.Fatal("flush with nil writer dropped pending outcomes silently")
	}
	if collector.Len() != 2 {
		t.Fatalf("failed flush cleared the collector (len=%d)", collector.Len())
	}
	if err := collector.Flush(ctx, sqlStore, "th1", "turn-1"); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if collector.Len() != 0 {
		t.Fatalf("flush left %d pending", collector.Len())
	}
	row, _ := sqlStore.MessageRow(ctx, "th1", "turn-1:memory-changes")
	if row == nil {
		t.Fatal("flush wrote no stamp row")
	}
	// Empty collector flushes clean even with no writer.
	if err := (&FeedbackFinalMemoryChangesCollector{}).Flush(ctx, nil, "th1", "turn-9"); err != nil {
		t.Fatalf("empty flush: %v", err)
	}
}

// TestFeedbackFinalMemoryAnnounceGate: memory-changes-v1 announces
// only with a real writer AND the projection certification — each
// half alone (and a typed-nil writer) stays off.
func TestFeedbackFinalMemoryAnnounceGate(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	var typedNil *SQLStore
	tests := []struct {
		name       string
		writer     FeedbackFinalMemoryChangesWriter
		certified  bool
		wantAnnoun bool
	}{
		{name: "nothing wired"},
		{name: "writer only", writer: sqlStore},
		{name: "certification only", certified: true},
		{name: "typed-nil writer with certification", writer: typedNil, certified: true},
		{name: "writer plus certification", writer: sqlStore, certified: true, wantAnnoun: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := NewRouter(newFakeStore(), "test")
			router.WithFeedbackFinalCapabilities(FeedbackFinalDeps{
				MemoryChangesWriter:          tt.writer,
				MemoryChangesProjectionWired: tt.certified,
			})
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			if got := feedbackAnnounced(router, MemoryChangesCapability); got != tt.wantAnnoun {
				t.Fatalf("memory-changes-v1 announced = %v, want %v", got, tt.wantAnnoun)
			}
		})
	}
}

// --- media-approval-choice (registry) ---------------------------------------

func feedbackFinalOffer() *RoutExtMediaOffer {
	return &RoutExtMediaOffer{
		Kind:       "image",
		Prompt:     "a cat",
		AgentModel: "img-model-1",
		Choice:     RoutExtMediaChoice{Model: "img-model-1"},
		Models: []RoutExtMediaModel{
			{ID: "img-model-1", Kind: "image", Name: "One"},
			{ID: "img-model-2", Kind: "image", Name: "Two"},
		},
	}
}

// TestFeedbackFinalMediaRegistryLifecycle: mint -> read -> respond
// (choice recorded once, then inactive), hold answers mirror Bun
// (continue stands, enable is admin-only and resolves, skip
// resolves), and the muted pair delegates to the real store.
func TestFeedbackFinalMediaRegistryLifecycle(t *testing.T) {
	ctx := context.Background()
	reg := NewFeedbackFinalMediaRegistry(nil, WebhookMiscMediaMutedInDir(t.TempDir()))
	hold := &RoutExtCreditsHold{Reason: "balance", Images: 1, Cost: 10}

	if err := reg.RegisterMediaOffer("a1", json.RawMessage("7"), feedbackFinalOffer(), hold, true); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := reg.RegisterMediaOffer("a1", json.RawMessage("7"), feedbackFinalOffer(), nil, false); err == nil {
		t.Fatal("duplicate live mint accepted")
	}
	offer, gotHold, err := reg.PendingMediaApproval(ctx, "a1", json.RawMessage("7"))
	if err != nil || offer == nil || gotHold == nil || offer.Prompt != "a cat" {
		t.Fatalf("pending = (%v, %v, %v)", offer, gotHold, err)
	}
	// Unknown model -> inactive; non-owner on owner-only mint -> forbidden.
	if err := reg.RespondToMediaApproval(ctx, "a1", json.RawMessage("7"), RoutExtMediaChoice{Model: "nope"}, true); !errors.Is(err, ErrRoutExtMediaApprovalInactive) {
		t.Fatalf("unknown model err = %v, want inactive", err)
	}
	if err := reg.RespondToMediaApproval(ctx, "a1", json.RawMessage("7"), RoutExtMediaChoice{Model: "img-model-2"}, false); !errors.Is(err, ErrRoutExtMediaApprovalForbidden) {
		t.Fatalf("non-owner err = %v, want forbidden", err)
	}
	// Hold: continue stands (still pending, hold returned).
	standing, err := reg.RespondToCreditsHold(ctx, "a1", json.RawMessage("7"), "continue", true, false)
	if err != nil || standing == nil || standing.Cost != 10 {
		t.Fatalf("continue = (%v, %v)", standing, err)
	}
	if _, err := reg.RespondToCreditsHold(ctx, "a1", json.RawMessage("7"), "enable", true, false); !errors.Is(err, ErrRoutExtMediaApprovalForbidden) {
		t.Fatalf("enable non-admin err = %v, want forbidden", err)
	}
	resolved, err := reg.RespondToCreditsHold(ctx, "a1", json.RawMessage("7"), "enable", true, true)
	if err != nil || resolved != nil {
		t.Fatalf("enable admin = (%v, %v), want (nil, nil)", resolved, err)
	}
	offer, gotHold, _ = reg.PendingMediaApproval(ctx, "a1", json.RawMessage("7"))
	if offer != nil || gotHold != nil {
		t.Fatal("resolved mint still pending")
	}

	// Fresh mint: respond records the choice exactly once.
	if err := reg.RegisterMediaOffer("a1", json.RawMessage("8"), feedbackFinalOffer(), nil, false); err != nil {
		t.Fatalf("register 8: %v", err)
	}
	if err := reg.RespondToMediaApproval(ctx, "a1", json.RawMessage("8"), RoutExtMediaChoice{Model: "img-model-2"}, false); err != nil {
		t.Fatalf("respond: %v", err)
	}
	choice, ok := reg.TakeMediaApprovalChoice("a1", json.RawMessage("8"))
	if !ok || choice.Model != "img-model-2" {
		t.Fatalf("taken choice = (%+v, %v)", choice, ok)
	}
	if _, ok := reg.TakeMediaApprovalChoice("a1", json.RawMessage("8")); ok {
		t.Fatal("choice taken twice")
	}
	if err := reg.RespondToMediaApproval(ctx, "a1", json.RawMessage("8"), RoutExtMediaChoice{Model: "img-model-1"}, false); !errors.Is(err, ErrRoutExtMediaApprovalInactive) {
		t.Fatalf("second respond err = %v, want inactive", err)
	}

	// Muted delegates to the real preference store (member flip).
	if err := reg.SetMediaApprovalMuted(ctx, "m1", false, true); err != nil {
		t.Fatalf("set muted: %v", err)
	}
	muted, err := reg.MediaApprovalMuted(ctx, "m1", false)
	if err != nil || !muted {
		t.Fatalf("muted = (%v, %v), want true", muted, err)
	}
	if reg.PendingCount() != 0 {
		t.Fatalf("pending count = %d, want 0 after resolves", reg.PendingCount())
	}
}

// feedbackFinalPendingSource is a fake live-holds registry for the
// liveness gate.
type feedbackFinalPendingSource struct {
	holds []*acp.PendingRequest
}

func (f *feedbackFinalPendingSource) PendingRequests() []*acp.PendingRequest { return f.holds }
func (f *feedbackFinalPendingSource) RespondToApproval(_ json.RawMessage, _ string) error {
	return acp.ErrUnknownHeld
}
func (f *feedbackFinalPendingSource) RespondToPrompt(_ json.RawMessage, _ map[string][]string) error {
	return acp.ErrUnknownHeld
}

// TestFeedbackFinalMediaPendingLiveness: with a pending source wired
// the minted offer is visible only while its ACP hold lives — the
// registry never serves an offer for a request nothing holds.
func TestFeedbackFinalMediaPendingLiveness(t *testing.T) {
	ctx := context.Background()
	pending := &feedbackFinalPendingSource{holds: []*acp.PendingRequest{{Key: "7", AgentID: "a1"}}}
	reg := NewFeedbackFinalMediaRegistry(pending, nil)
	if err := reg.RegisterMediaOffer("a1", json.RawMessage("7"), feedbackFinalOffer(), nil, false); err != nil {
		t.Fatalf("register: %v", err)
	}
	offer, _, err := reg.PendingMediaApproval(ctx, "a1", json.RawMessage("7"))
	if err != nil || offer == nil {
		t.Fatalf("live pending = (%v, %v), want offer", offer, err)
	}
	pending.holds = nil
	offer, _, err = reg.PendingMediaApproval(ctx, "a1", json.RawMessage("7"))
	if err != nil || offer != nil {
		t.Fatalf("stale pending = (%v, %v), want (nil, nil)", offer, err)
	}
	if err := reg.RespondToMediaApproval(ctx, "a1", json.RawMessage("7"), RoutExtMediaChoice{Model: "img-model-1"}, false); !errors.Is(err, ErrRoutExtMediaApprovalInactive) {
		t.Fatalf("respond on stale mint err = %v, want inactive", err)
	}
}

// TestFeedbackFinalMediaAttachAnnouncement: the attach announces
// media-approval-choice-v1 only with a real registry + the rout_ext
// routes serving, and the read route then serves the minted offer.
// No registry (or a typed-nil one, or no rout_ext routes) keeps it
// off and the routes answer the honest 400 / stay absent.
func TestFeedbackFinalMediaAttachAnnouncement(t *testing.T) {
	ctx := context.Background()
	owner := feedbackPeer(RoleOwner, RoutExtMediaApprovalChoiceCapability)
	readBody := json.RawMessage(`{"agentId":"a1","requestId":7}`)

	// With registry + rout_ext routes: announced, read serves mint.
	router, store := routExtRouter(t, RoutExtDeps{})
	reg := NewFeedbackFinalMediaRegistry(nil, WebhookMiscMediaMutedInDir(t.TempDir()))
	if err := reg.RegisterMediaOffer("a1", json.RawMessage("7"), feedbackFinalOffer(), nil, false); err != nil {
		t.Fatalf("register: %v", err)
	}
	announced := router.WithFeedbackFinalCapabilities(FeedbackFinalDeps{Store: store, MediaApproval: reg})
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !feedbackAnnounced(router, RoutExtMediaApprovalChoiceCapability) {
		t.Fatalf("media-approval-choice-v1 not announced (attached %v)", announced)
	}
	res := router.DispatchPeer(ctx, "POST", "/v1/agent-approvals/media/read", owner, readBody)
	if res.Status != 200 {
		t.Fatalf("media read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	body, ok := res.Body.(map[string]any)
	if !ok || body["media"] == nil {
		t.Fatalf("media read body = %v, want minted offer", res.Body)
	}

	// No registry: unannounced, read answers the honest 400.
	router2, store2 := routExtRouter(t, RoutExtDeps{})
	router2.WithFeedbackFinalCapabilities(FeedbackFinalDeps{Store: store2})
	if err := router2.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if feedbackAnnounced(router2, RoutExtMediaApprovalChoiceCapability) {
		t.Fatal("media-approval-choice-v1 announced without a registry")
	}
	res = router2.DispatchPeer(ctx, "POST", "/v1/agent-approvals/media/read", owner, readBody)
	if res.Status != 400 {
		t.Fatalf("unwired media read status = %d, want 400", res.Status)
	}

	// Typed-nil registry: gated like nil.
	var typedNil *FeedbackFinalMediaRegistry
	router3, store3 := routExtRouter(t, RoutExtDeps{})
	router3.WithFeedbackFinalCapabilities(FeedbackFinalDeps{Store: store3, MediaApproval: typedNil})
	if feedbackAnnounced(router3, RoutExtMediaApprovalChoiceCapability) {
		t.Fatal("media-approval-choice-v1 announced with a typed-nil registry")
	}

	// Registry without rout_ext routes: nothing to serve on, unannounced.
	router4 := NewRouter(newFakeStore(), "test")
	router4.WithFeedbackFinalCapabilities(FeedbackFinalDeps{Store: newFakeStore(), MediaApproval: reg})
	if feedbackAnnounced(router4, RoutExtMediaApprovalChoiceCapability) {
		t.Fatal("media-approval-choice-v1 announced without serving routes")
	}
}

// --- attach hygiene ---------------------------------------------------------

// TestFeedbackFinalAttachIdempotentAndNilDeps: a second attach
// replaces handlers instead of duplicating routes, and empty deps
// announce nothing while keeping the manifest entries ensured.
func TestFeedbackFinalAttachIdempotentAndNilDeps(t *testing.T) {
	store := feedbackMemoriesStore(t)
	router := NewRouter(store, "test")
	router.WithFeedbackFinalCapabilities(FeedbackFinalDeps{Store: store})
	router.WithFeedbackFinalCapabilities(FeedbackFinalDeps{Store: store})
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	count := 0
	for _, route := range router.routes {
		if route.Pattern == FeedbackWithdrawRoute {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("withdraw routes = %d, want 1 after double attach", count)
	}

	bare := NewRouter(newFakeStore(), "test")
	announced := bare.WithFeedbackFinalCapabilities(FeedbackFinalDeps{})
	if err := bare.Validate(); err != nil {
		t.Fatalf("Validate bare: %v", err)
	}
	if len(announced) != 0 {
		t.Fatalf("empty deps announced %v", announced)
	}
	for _, name := range []string{
		FeedbackWithdrawCapability, PhoneFeedbackCapability,
		MemoryChangesCapability, RoutExtMediaApprovalChoiceCapability,
	} {
		if feedbackAnnounced(bare, name) {
			t.Fatalf("%s announced with empty deps", name)
		}
	}
}
