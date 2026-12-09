package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// --- fixtures ---------------------------------------------------------------

// feedbackMemoriesCardRow builds one stored feedback card row
// (system/completed, the InsertMessage JSON shape).
func feedbackMemoriesCardRow(id, itemType string) MessageRow {
	raw, _ := json.Marshal(map[string]string{
		"id":       id,
		"itemType": itemType,
		"text":     FeedbackSentCardText("Bug report"),
	})
	return MessageRow{
		MessageID:   id,
		Author:      "system",
		Status:      "completed",
		MessageJSON: string(raw),
	}
}

// feedbackMemoriesStore builds a fake store with agent a1 on main
// thread th1 carrying the given rows.
func feedbackMemoriesStore(t *testing.T, rows ...MessageRow) *fakeStore {
	t.Helper()
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	store.addThread("a1", "th1", "Main")
	for _, row := range rows {
		store.addMessage("th1", row)
	}
	return store
}

func feedbackMemoriesRouter(t *testing.T, deps FeedbackMemoriesDeps) *Router {
	t.Helper()
	router := NewRouter(deps.Store, "test")
	router.WithFeedbackMemoriesCapabilities(deps)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithFeedbackMemoriesCapabilities: %v", err)
	}
	return router
}

// --- withdraw producer ------------------------------------------------------

// TestFeedbackMemoriesWithdrawSource: card resolution over the
// store mirrors FeedbackWithdrawal.withdrawCard with no feedback
// service wired (Bun headless parity): sent card → signedOut,
// withdrawn card → withdrawn, non-card/missing → notFound.
func TestFeedbackMemoriesWithdrawSource(t *testing.T) {
	sent := feedbackMemoriesCardRow("m-sent", "feedback-sent:42")
	withdrawn := feedbackMemoriesCardRow("m-withdrawn", "feedback-withdrawn:42")
	plainRaw, _ := json.Marshal(map[string]string{"id": "m-plain", "itemType": "final_answer", "text": "hi"})
	plain := MessageRow{MessageID: "m-plain", Author: "user", Status: "completed", MessageJSON: string(plainRaw)}

	store := feedbackMemoriesStore(t, sent, withdrawn, plain)
	// An agent with no thread at all.
	store.addAgent("a2", `{"id":"a2","name":"Two"}`)

	source := &FeedbackMemoriesWithdrawSource{Store: store}
	tests := []struct {
		name      string
		agentID   string
		messageID string
		want      string
	}{
		{name: "sent card signs out (no feedback service)", agentID: "a1", messageID: "m-sent", want: "signedOut"},
		{name: "already withdrawn card", agentID: "a1", messageID: "m-withdrawn", want: "withdrawn"},
		{name: "plain message is not a card", agentID: "a1", messageID: "m-plain", want: "notFound"},
		{name: "missing message", agentID: "a1", messageID: "m-ghost", want: "notFound"},
		{name: "agent without thread", agentID: "a2", messageID: "m-sent", want: "notFound"},
		{name: "unknown agent", agentID: "ghost", messageID: "m-sent", want: "notFound"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := source.WithdrawFeedback(context.Background(), tt.agentID, tt.messageID)
			if err != nil {
				t.Fatalf("WithdrawFeedback err = %v, want nil", err)
			}
			if got != tt.want {
				t.Fatalf("WithdrawFeedback = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestFeedbackMemoriesWithdrawRemoteHook: with a remote withdraw
// seam, a "withdrawn" answer fires the rewrite hook once with the
// main thread + issue; any other status (and any remote error)
// never rewrites.
func TestFeedbackMemoriesWithdrawRemoteHook(t *testing.T) {
	store := feedbackMemoriesStore(t, feedbackMemoriesCardRow("m-sent", "feedback-sent:7"))
	ctx := context.Background()

	tests := []struct {
		name        string
		remote      string
		remoteErr   error
		wantStatus  string
		wantErr     bool
		wantRewrote bool
	}{
		{name: "remote withdrawn rewrites", remote: "withdrawn", wantStatus: "withdrawn", wantRewrote: true},
		{name: "remote notYours passthrough", remote: "notYours", wantStatus: "notYours"},
		{name: "remote limited passthrough", remote: "limited", wantStatus: "limited"},
		{name: "remote error propagates", remoteErr: errors.New("github down"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rewrote := 0
			var gotThread string
			var gotNumber int64
			source := &FeedbackMemoriesWithdrawSource{
				Store: store,
				RemoteWithdraw: func(_ context.Context, issueNumber int64) (string, error) {
					if issueNumber != 7 {
						t.Fatalf("remote issue = %d, want 7", issueNumber)
					}
					return tt.remote, tt.remoteErr
				},
				RewriteWithdrawnCards: func(_ context.Context, threadID string, issueNumber int64) (int, error) {
					rewrote++
					gotThread, gotNumber = threadID, issueNumber
					return 1, nil
				},
			}
			got, err := source.WithdrawFeedback(ctx, "a1", "m-sent")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("err = nil, want remote error (status %q)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("WithdrawFeedback err = %v, want nil", err)
			}
			if got != tt.wantStatus {
				t.Fatalf("status = %q, want %q", got, tt.wantStatus)
			}
			wantRewrites := 0
			if tt.wantRewrote {
				wantRewrites = 1
			}
			if rewrote != wantRewrites {
				t.Fatalf("rewrites = %d, want %d", rewrote, wantRewrites)
			}
			if tt.wantRewrote && (gotThread != "th1" || gotNumber != 7) {
				t.Fatalf("rewrite args = (%q, %d), want (th1, 7)", gotThread, gotNumber)
			}
		})
	}
}

// --- attach announcements ---------------------------------------------------

// TestFeedbackMemoriesAttachAnnouncements: the announce matrix —
// each capability flips only with its producer wired; phone,
// memory-changes, quiet-turn and hermes are never announced here.
func TestFeedbackMemoriesAttachAnnouncements(t *testing.T) {
	store := feedbackMemoriesStore(t, feedbackMemoriesCardRow("m1", "feedback-sent:42"))
	lister := &fakeFeedbackMemoriesLister{list: []skills.InstalledSkill{{SkillID: "s1", Slug: "demo", Name: "Demo"}}}
	factory := func(context.Context) (FeedbackMemoriesSkillsLister, error) { return lister, nil }

	tests := []struct {
		name         string
		deps         FeedbackMemoriesDeps
		announced    []string
		notAnnounced []string
	}{
		{
			name: "nothing wired announces nothing",
			deps: FeedbackMemoriesDeps{},
			notAnnounced: []string{
				FeedbackWithdrawCapability, PhoneFeedbackCapability,
				MemoryChangesCapability, VaultMemberSaveCapability,
				InstalledSkillsCapability, QuietTurnCapability,
				"hermes-import-v1",
			},
		},
		{
			name:      "store only announces withdraw",
			deps:      FeedbackMemoriesDeps{Store: store},
			announced: []string{FeedbackWithdrawCapability},
			notAnnounced: []string{
				PhoneFeedbackCapability, MemoryChangesCapability,
				VaultMemberSaveCapability, InstalledSkillsCapability,
				QuietTurnCapability, "hermes-import-v1",
			},
		},
		{
			name: "full deps announce withdraw, vault-member-save and installed-skills",
			deps: FeedbackMemoriesDeps{
				Store:             store,
				Vault:             &vault.Vault{},
				SkillsMarketplace: factory,
			},
			announced: []string{
				FeedbackWithdrawCapability,
				VaultMemberSaveCapability,
				InstalledSkillsCapability,
			},
			notAnnounced: []string{
				PhoneFeedbackCapability, MemoryChangesCapability,
				QuietTurnCapability, "hermes-import-v1",
			},
		},
		{
			name: "quiet emitter wired announces quiet-turn",
			deps: FeedbackMemoriesDeps{
				Store:            store,
				QuietTurnEmitted: true,
			},
			announced: []string{FeedbackWithdrawCapability, QuietTurnCapability},
			notAnnounced: []string{
				PhoneFeedbackCapability, MemoryChangesCapability,
				VaultMemberSaveCapability, InstalledSkillsCapability,
				"hermes-import-v1",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := tt.deps
			routerStore := deps.Store
			if routerStore == nil {
				// The router needs a store for its base routes;
				// the attach still sees the original (empty) deps.
				routerStore = newFakeStore()
			}
			router := NewRouter(routerStore, "test")
			got := router.WithFeedbackMemoriesCapabilities(deps)
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			for _, name := range tt.announced {
				if !feedbackAnnounced(router, name) {
					t.Errorf("%s not announced (attached %v)", name, got)
				}
			}
			for _, name := range tt.notAnnounced {
				if feedbackAnnounced(router, name) {
					t.Errorf("%s announced without producer (attached %v)", name, got)
				}
			}
			for _, name := range got {
				found := false
				for _, want := range tt.announced {
					if name == want {
						found = true
					}
				}
				if !found {
					t.Errorf("attach returned unexpected announcement %q", name)
				}
			}
		})
	}
}

// TestFeedbackMemoriesWithdrawRouteThroughAttach: end to end over
// the attach — owner withdraw answers the store-resolved status;
// the phone route stays the honest 400.
func TestFeedbackMemoriesWithdrawRouteThroughAttach(t *testing.T) {
	store := feedbackMemoriesStore(t, feedbackMemoriesCardRow("m1", "feedback-sent:42"))
	router := feedbackMemoriesRouter(t, FeedbackMemoriesDeps{Store: store})
	ctx := context.Background()

	owner := feedbackPeer(RoleOwner, FeedbackWithdrawCapability, PhoneFeedbackCapability)
	res := router.DispatchPeer(ctx, "POST", FeedbackWithdrawRoute, owner,
		json.RawMessage(`{"agentId":"a1","messageId":"m1"}`))
	if res.Status != 200 {
		t.Fatalf("withdraw status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if body := pendingBodyMap(t, res); body["status"] != "signedOut" {
		t.Fatalf("withdraw body = %v, want {status:signedOut}", body)
	}

	phoneBody := `{"requestId":7,"phone":{"platform":"Android","appVersion":"1.0","system":"Android 15","network":"wifi","log":"line"}}`
	res = router.DispatchPeer(ctx, "POST", PhoneFeedbackRoute, owner, json.RawMessage(phoneBody))
	if res.Status != 400 || convErrCode(t, res) != "unsupported" {
		t.Fatalf("phone status/code = %d/%q, want 400/unsupported", res.Status, convErrCode(t, res))
	}
}

// --- installed-skills route ---------------------------------------------------

type fakeFeedbackMemoriesLister struct {
	list  []skills.InstalledSkill
	err   error
	calls []fakeFeedbackMemoriesListCall
}

type fakeFeedbackMemoriesListCall struct {
	agentID  string
	problems bool
}

func (f *fakeFeedbackMemoriesLister) ListInstalledForChatTags(agentID string, includeProblems bool) ([]skills.InstalledSkill, error) {
	f.calls = append(f.calls, fakeFeedbackMemoriesListCall{agentID: agentID, problems: includeProblems})
	return f.list, f.err
}

// TestFeedbackMemoriesInstalledSkillsRoute: problems rides only
// for peers claiming skill-problems-v1; hidden agents 404 without
// touching the lister; marketplace errors map through skillsErr.
func TestFeedbackMemoriesInstalledSkillsRoute(t *testing.T) {
	store := feedbackMemoriesStore(t)
	lister := &fakeFeedbackMemoriesLister{list: []skills.InstalledSkill{
		{SkillID: "s1", Slug: "demo", Name: "Demo", State: skills.StateInstalled},
	}}
	router := feedbackMemoriesRouter(t, FeedbackMemoriesDeps{
		Store: store,
		SkillsMarketplace: func(context.Context) (FeedbackMemoriesSkillsLister, error) {
			return lister, nil
		},
	})
	ctx := context.Background()

	// Peer claiming skill-problems-v1 gets problems included.
	peer := feedbackPeer(RoleOwner, skills.CapabilityProblems)
	res := router.DispatchPeer(ctx, "GET", "/v1/agents/a1/skills", peer, nil)
	if res.Status != 200 {
		t.Fatalf("skills status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if len(lister.calls) != 1 || lister.calls[0].agentID != "a1" || !lister.calls[0].problems {
		t.Fatalf("lister calls = %+v, want one a1 with problems=true", lister.calls)
	}
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil || len(decoded) != 1 || decoded[0]["skillId"] != "s1" {
		t.Fatalf("decoded body = %s (err %v), want one row skillId=s1", raw, err)
	}

	// Peer without the claim: problems excluded.
	lister.calls = nil
	plain := feedbackPeer(RoleOwner)
	res = router.DispatchPeer(ctx, "GET", "/v1/agents/a1/skills", plain, nil)
	if res.Status != 200 {
		t.Fatalf("skills (no problems cap) status = %d, want 200", res.Status)
	}
	if len(lister.calls) != 1 || lister.calls[0].problems {
		t.Fatalf("lister calls = %+v, want problems=false", lister.calls)
	}

	// Marketplace not-found maps to the dispatcher 404.
	lister.err = &skills.Error{Code: "not_found", Message: "agent not found", Status: 404}
	res = router.DispatchPeer(ctx, "GET", "/v1/agents/ghost/skills", peer, nil)
	if res.Status != 404 {
		t.Fatalf("ghost skills status = %d, want 404 (%v)", res.Status, res.Body)
	}
}

// TestFeedbackMemoriesInstalledSkillsUnwired: without a factory
// the route is absent (404) and the capability stays off.
func TestFeedbackMemoriesInstalledSkillsUnwired(t *testing.T) {
	store := feedbackMemoriesStore(t)
	router := feedbackMemoriesRouter(t, FeedbackMemoriesDeps{Store: store})
	res := router.DispatchPeer(context.Background(), "GET", "/v1/agents/a1/skills", feedbackPeer(RoleOwner), nil)
	if res.Status != 404 {
		t.Fatalf("unwired skills status = %d, want 404", res.Status)
	}
	if feedbackAnnounced(router, InstalledSkillsCapability) {
		t.Fatal("installed-skills announced without a marketplace factory")
	}
}

// --- quiet-turn projector -----------------------------------------------------

// TestFeedbackMemoriesQuietProjector: capable peers get the
// dedicated event; everyone else keeps today's drop; non-quiet
// payloads pass through untouched.
func TestFeedbackMemoriesQuietProjector(t *testing.T) {
	capable := feedbackPeer(RoleMember, QuietTurnCapability)
	plain := feedbackPeer(RoleMember)

	quiet := map[string]any{
		"type": "turn-completed", "agentId": "a1", "threadId": "th1",
		"turnId": "tu1", "status": "completed", "quiet": true, "origin": "routine",
	}
	out := FeedbackMemoriesProjectQuietTurnForPeer(quiet, capable)
	if out == nil {
		t.Fatal("capable peer got nil, want quiet-turn-completed")
	}
	if out["type"] != "quiet-turn-completed" || out["agentId"] != "a1" ||
		out["threadId"] != "th1" || out["turnId"] != "tu1" ||
		out["status"] != "completed" || out["origin"] != "routine" {
		t.Fatalf("projected = %v, want quiet-turn-completed a1/th1/tu1/completed/routine", out)
	}
	if _, present := out["quiet"]; present {
		t.Fatalf("projected carries quiet key: %v", out)
	}
	// Round-trip through the pinned decoder shape.
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal projected: %v", err)
	}
	decoded, err := DecodeQuietTurnEvent(raw)
	if err != nil || decoded == nil || decoded.AgentID != "a1" || decoded.Origin == nil || *decoded.Origin != "routine" {
		t.Fatalf("decoder = %+v err=%v, want a1/routine", decoded, err)
	}

	if got := FeedbackMemoriesProjectQuietTurnForPeer(quiet, plain); got != nil {
		t.Fatalf("incapable peer got %v, want nil (drop)", got)
	}

	loud := map[string]any{
		"type": "turn-completed", "agentId": "a1", "threadId": "th1",
		"turnId": "tu1", "status": "completed",
	}
	if got := FeedbackMemoriesProjectQuietTurnForPeer(loud, capable); len(got) != len(loud) || got["type"] != "turn-completed" {
		t.Fatalf("non-quiet passthrough = %v, want unchanged", got)
	}
	other := map[string]any{"type": "turn-started", "quiet": true}
	if got := FeedbackMemoriesProjectQuietTurnForPeer(other, capable); got["type"] != "turn-started" {
		t.Fatalf("other-type passthrough = %v, want unchanged", got)
	}

	// Invalid origin is omitted (constructor rule), not fatal.
	badOrigin := map[string]any{
		"type": "turn-completed", "agentId": "a1", "threadId": "th1",
		"turnId": "tu1", "status": "completed", "quiet": true, "origin": "bogus",
	}
	out = FeedbackMemoriesProjectQuietTurnForPeer(badOrigin, capable)
	if out == nil {
		t.Fatal("bad-origin quiet completion dropped, want event without origin")
	}
	if _, present := out["origin"]; present {
		t.Fatalf("bad origin projected: %v, want omitted", out)
	}

	// Missing required field drops instead of emitting an
	// undecodable event.
	incomplete := map[string]any{
		"type": "turn-completed", "agentId": "a1", "quiet": true,
	}
	if got := FeedbackMemoriesProjectQuietTurnForPeer(incomplete, capable); got != nil {
		t.Fatalf("incomplete quiet completion = %v, want nil (drop)", got)
	}
}
