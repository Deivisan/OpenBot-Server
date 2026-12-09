package teamapi

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// syncFakeHidden is a HiddenAgentStore with a fixed snapshot.
type syncFakeHidden struct{ entries []hidden.Entry }

func (s syncFakeHidden) HiddenSet() map[string]bool {
	out := map[string]bool{}
	for _, e := range s.entries {
		out[e.AgentID] = true
	}
	return out
}
func (s syncFakeHidden) Snapshot() []hidden.Entry { return s.entries }
func (s syncFakeHidden) Set(agentID string, hide bool) ([]hidden.Entry, error) {
	return s.entries, nil
}

// syncFakeRoutines is a RoutinesRecurringStore with a fixed list.
type syncFakeRoutines struct{ list []routines.Routine }

func (s syncFakeRoutines) ListRoutines(context.Context, string) ([]routines.Routine, error) {
	return s.list, nil
}
func (s syncFakeRoutines) SaveRoutine(context.Context, string, string, routines.RoutineInput) (routines.Routine, error) {
	return routines.Routine{}, nil
}
func (s syncFakeRoutines) DeleteRoutine(context.Context, string, string) error { return nil }
func (s syncFakeRoutines) ListRuns(context.Context, string, string, int) ([]routines.RoutineRun, error) {
	return nil, nil
}

// syncProducerHub builds a hub over deps and opens one client.
func syncProducerHub(t *testing.T, deps SyncHubDeps, viewer SyncViewer) (*SyncHub, string) {
	t.Helper()
	hub := NewSyncHubFromDeps(deps)
	hub.OpenClient("c1", viewer)
	return hub, "c1"
}

func syncSubscribeChanges(t *testing.T, hub *SyncHub, client, collection string) []*SyncChangesMessage {
	t.Helper()
	msgs := syncSubscribe(t, hub, client, SyncClientMessage{Type: "sync-subscribe", Collection: collection})
	changes := syncChangesOf(t, msgs)
	if len(changes) == 0 {
		t.Fatalf("subscribe %s = %v, want changes", collection, msgs)
	}
	return changes
}

func syncUpsertKeys(changes []*SyncChangesMessage) []string {
	keys := []string{}
	for _, chunk := range changes {
		for _, upsert := range chunk.Upserts {
			keys = append(keys, upsert.Key)
		}
	}
	return keys
}

func TestSyncProducersAgentsFiltersHidden(t *testing.T) {
	fake := newFakeStore()
	fake.addAgent("a1", `{"id":"a1","name":"One"}`)
	fake.addAgent("a2", `{"id":"a2","name":"Two"}`)

	hub, client := syncProducerHub(t, SyncHubDeps{Store: fake}, SyncViewer{MemberID: "m1"})
	changes := syncSubscribeChanges(t, hub, client, "agents.v1")
	if got := syncUpsertKeys(changes); len(got) != 2 || got[0] != "a1" || got[1] != "a2" {
		t.Fatalf("agents keys = %v, want [a1 a2]", got)
	}

	// A viewer who hides a2 never sees it.
	hub2, client2 := syncProducerHub(t, SyncHubDeps{Store: fake}, SyncViewer{
		MemberID: "m1", HiddenAgents: map[string]bool{"a2": true},
	})
	changes = syncSubscribeChanges(t, hub2, client2, "agents.v1")
	if got := syncUpsertKeys(changes); len(got) != 1 || got[0] != "a1" {
		t.Fatalf("hidden-filtered keys = %v, want [a1]", got)
	}
}

func syncAddTextMessage(fake *fakeStore, threadID, id, createdAt string, ordinal int64, text string) {
	fake.addMessage(threadID, MessageRow{
		MessageID:   id,
		Author:      "assistant",
		Status:      "completed",
		CreatedAt:   createdAt,
		Ordinal:     ordinal,
		MessageJSON: `{"text":"` + text + `"}`,
	})
}

func TestSyncProducersConversationReadsAndMeta(t *testing.T) {
	fake := newFakeStore()
	fake.addAgent("a1", `{"id":"a1"}`)
	fake.addThread("a1", "t1", "Thread")
	syncAddTextMessage(fake, "t1", "m1", "2026-01-01T00:00:00Z", 1, "hello")
	syncAddTextMessage(fake, "t1", "m2", "2026-01-01T00:01:00Z", 2, "world")

	hub, client := syncProducerHub(t, SyncHubDeps{Store: fake}, SyncViewer{MemberID: "m1"})

	changes := syncSubscribeChanges(t, hub, client, "conversation-reads.v1")
	if got := syncUpsertKeys(changes); len(got) != 1 || got[0] != "a1" {
		t.Fatalf("reads keys = %v, want [a1]", got)
	}
	entry, ok := changes[0].Upserts[0].Value.(map[string]any)
	if !ok || entry["agentId"] != "a1" || entry["taskId"] != "t1" {
		t.Fatalf("read entry = %+v, want agentId a1 taskId t1", entry)
	}

	changes = syncSubscribeChanges(t, hub, client, "conversation-meta.v1:a1")
	if len(changes[0].Upserts) != 1 {
		t.Fatalf("meta upserts = %+v, want 1", changes[0].Upserts)
	}
	meta, ok := changes[0].Upserts[0].Value.(map[string]any)
	if !ok {
		t.Fatalf("meta value = %T, want map", changes[0].Upserts[0].Value)
	}
	if meta["agentId"] != "a1" || meta["threadId"] != "t1" || meta["messageCount"] != float64(2) {
		t.Fatalf("meta = %+v, want a1/t1/2", meta)
	}
	if meta["oldestAt"] != "2026-01-01T00:00:00Z" {
		t.Fatalf("meta oldestAt = %v, want first message time", meta["oldestAt"])
	}
	if meta["historyExtent"] != false {
		t.Fatalf("meta historyExtent = %v, want false without the cap", meta["historyExtent"])
	}

	// Unknown agent: sync-unavailable, not an empty snapshot.
	msgs := syncSubscribe(t, hub, client, SyncClientMessage{Type: "sync-subscribe", Collection: "conversation-meta.v1:ghost"})
	if len(msgs) != 1 {
		t.Fatalf("ghost meta msgs = %v, want unavailable", msgs)
	}
	if _, ok := msgs[0].(*SyncUnavailableMessage); !ok {
		t.Fatalf("ghost meta = %T, want unavailable", msgs[0])
	}
}

func TestSyncAgentMessagesLogRoundTrip(t *testing.T) {
	fake := newFakeStore()
	fake.addAgent("a1", `{"id":"a1"}`)
	fake.addThread("a1", "t1", "Thread")
	syncAddTextMessage(fake, "t1", "m1", "2026-01-01T00:00:00Z", 1, "hello")
	syncAddTextMessage(fake, "t1", "m2", "2026-01-01T00:01:00Z", 2, "world")

	hub, client := syncProducerHub(t, SyncHubDeps{Store: fake}, SyncViewer{MemberID: "m1", Capabilities: []string{SyncCapability}})

	msgs := syncSubscribe(t, hub, client, SyncClientMessage{Type: "sync-log-subscribe", Log: "agent-messages.v1:a1", Limit: 1})
	if len(msgs) != 1 {
		t.Fatalf("latest msgs = %v, want 1", msgs)
	}
	changes, ok := msgs[0].(*SyncLogChangesMessage)
	if !ok || !changes.Reset {
		t.Fatalf("latest = %+v, want reset changes", msgs[0])
	}
	if len(changes.Rows) != 1 || changes.Rows[0].Key != "m2" {
		t.Fatalf("latest rows = %+v, want [m2]", changes.Rows)
	}
	if changes.OlderCursor == nil || *changes.OlderCursor != "m2" {
		t.Fatalf("olderCursor = %v, want m2 (oldest shown)", changes.OlderCursor)
	}
	if len([]rune(changes.Rows[0].Order)) != 121 {
		t.Fatalf("row order runes = %d, want 121", len([]rune(changes.Rows[0].Order)))
	}

	msgs = syncSubscribe(t, hub, client, SyncClientMessage{Type: "sync-log-older", Log: "agent-messages.v1:a1", ID: "p1", Before: *changes.OlderCursor, Limit: 10})
	if len(msgs) != 1 {
		t.Fatalf("older msgs = %v, want 1", msgs)
	}
	page, ok := msgs[0].(*SyncLogPageMessage)
	if !ok || !page.Done || len(page.Rows) != 1 || page.Rows[0].Key != "m1" {
		t.Fatalf("older page = %+v, want done [m1]", msgs[0])
	}
}

func TestSyncProducersHiddenAndLevelsGates(t *testing.T) {
	hiddenStore := syncFakeHidden{entries: []hidden.Entry{{AgentID: "a9", HiddenAt: "2026-01-01T00:00:00Z"}}}
	levels := &AgentNotificationLevelsStore{Path: filepath.Join(t.TempDir(), "levels.json")}
	deps := SyncHubDeps{Hidden: hiddenStore, NotificationLevels: levels}

	// Without the caps both collections answer unavailable.
	hub, client := syncProducerHub(t, deps, SyncViewer{MemberID: "m1"})
	for _, collection := range []string{"hidden-agents.v1", "notification-levels.v1"} {
		msgs := syncSubscribe(t, hub, client, SyncClientMessage{Type: "sync-subscribe", Collection: collection})
		if len(msgs) != 1 {
			t.Fatalf("%s msgs = %v, want unavailable without cap", collection, msgs)
		}
		if _, ok := msgs[0].(*SyncUnavailableMessage); !ok {
			t.Fatalf("%s = %T, want unavailable", collection, msgs[0])
		}
	}

	// With the caps: snapshot entries under the snapshot key.
	hub2, client2 := syncProducerHub(t, deps, SyncViewer{
		MemberID:     "m1",
		Capabilities: []string{HiddenCapability, AgentNotificationLevelsCapability},
	})
	changes := syncSubscribeChanges(t, hub2, client2, "hidden-agents.v1")
	if len(changes[0].Upserts) != 1 || changes[0].Upserts[0].Key != SyncSnapshotKey {
		t.Fatalf("hidden snapshot = %+v, want one snapshot upsert", changes[0].Upserts)
	}
	changes = syncSubscribeChanges(t, hub2, client2, "notification-levels.v1")
	if len(changes[0].Upserts) != 1 || changes[0].Upserts[0].Key != SyncSnapshotKey {
		t.Fatalf("levels snapshot = %+v, want one snapshot upsert", changes[0].Upserts)
	}
}

func TestSyncProducersRoutinesScoped(t *testing.T) {
	fake := newFakeStore()
	fake.addAgent("a1", `{"id":"a1"}`)
	deps := SyncHubDeps{
		Store: fake,
		Routines: syncFakeRoutines{list: []routines.Routine{
			{ID: "r-once", Trigger: routines.Trigger{Schedule: map[string]any{"kind": "once"}}},
			{ID: "r-daily", Trigger: routines.Trigger{Schedule: map[string]any{"kind": "daily"}}},
		}},
	}
	hub, client := syncProducerHub(t, deps, SyncViewer{MemberID: "m1"})
	changes := syncSubscribeChanges(t, hub, client, "routines.v1:a1")
	if got := syncUpsertKeys(changes); len(got) != 1 || got[0] != "r-daily" {
		t.Fatalf("routines keys = %v, want [r-daily] (once filtered)", got)
	}
}

func TestSyncProducersWorkflows(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	workflows := NewWorkflowStore(db)
	detail, err := workflows.Create(ctx, "Flow", nil, false)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	hub, client := syncProducerHub(t, SyncHubDeps{Workflows: workflows}, SyncViewer{MemberID: "m1"})
	msgs := syncSubscribe(t, hub, client, SyncClientMessage{Type: "sync-subscribe", Collection: "workflows.v1"})
	if len(msgs) != 1 {
		t.Fatalf("no-cap msgs = %v, want unavailable", msgs)
	}
	if _, ok := msgs[0].(*SyncUnavailableMessage); !ok {
		t.Fatalf("no-cap = %T, want unavailable", msgs[0])
	}

	hub2, client2 := syncProducerHub(t, SyncHubDeps{Workflows: workflows}, SyncViewer{
		MemberID: "m1", Capabilities: []string{WorkflowsCapability},
	})
	changes := syncSubscribeChanges(t, hub2, client2, "workflows.v1")
	if got := syncUpsertKeys(changes); len(got) != 1 || got[0] != detail.Summary.ID {
		t.Fatalf("workflow keys = %v, want [%s]", got, detail.Summary.ID)
	}
}

func TestSyncProducersChannelsAndLog(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	channels := NewChannelStore(db, channelAgentExists)
	lead := "a1"
	if _, err := channels.Save(ctx, "ch1", ChannelDraftInput{
		Name: "Ops", Title: "Operations", Instructions: "Be brief.",
		Members: []ChannelMember{{AgentID: "a1"}}, LeadAgentID: &lead,
	}, false); err != nil {
		t.Fatalf("Save channel: %v", err)
	}
	if _, err := channels.AppendChannelMessage(ctx, ChannelMessageRecord{
		ID: "cm1", ChannelID: "ch1",
		Author:  ChannelMessageAuthor{Kind: "member", ID: "m1", Name: "M"},
		Message: ChannelConversationMessage{ID: "cm1", Text: "hi", Author: "member", CreatedAt: "2026-01-01T00:00:00Z", Status: "completed"},
	}); err != nil {
		t.Fatalf("AppendChannelMessage: %v", err)
	}

	viewer := SyncViewer{MemberID: "m1", Capabilities: []string{ChannelChatsCapability}}
	hub, client := syncProducerHub(t, SyncHubDeps{Channels: channels}, viewer)

	changes := syncSubscribeChanges(t, hub, client, "channels.v1")
	if got := syncUpsertKeys(changes); len(got) != 1 || got[0] != "ch1" {
		t.Fatalf("channel keys = %v, want [ch1]", got)
	}

	changes = syncSubscribeChanges(t, hub, client, "channel-meta.v1:ch1")
	if len(changes[0].Upserts) != 1 {
		t.Fatalf("channel meta upserts = %+v, want 1", changes[0].Upserts)
	}
	meta, ok := changes[0].Upserts[0].Value.(map[string]any)
	if !ok {
		t.Fatalf("channel meta = %T, want map", changes[0].Upserts[0].Value)
	}
	channelBody, ok := meta["channel"].(map[string]any)
	if !ok || channelBody["id"] != "ch1" {
		t.Fatalf("channel meta channel = %+v, want id ch1", meta["channel"])
	}

	msgs := syncSubscribe(t, hub, client, SyncClientMessage{Type: "sync-log-subscribe", Log: "channel-messages.v1:ch1", Limit: 10})
	if len(msgs) != 1 {
		t.Fatalf("channel log msgs = %v, want 1", msgs)
	}
	logChanges, ok := msgs[0].(*SyncLogChangesMessage)
	if !ok || !logChanges.Reset || len(logChanges.Rows) != 1 || logChanges.Rows[0].Key != "cm1" {
		t.Fatalf("channel log = %+v, want reset [cm1]", msgs[0])
	}
	wantOrder, err := syncOrderNumber(1)
	if err != nil {
		t.Fatal(err)
	}
	if logChanges.Rows[0].Order != wantOrder {
		t.Fatalf("row order = %q, want %q", logChanges.Rows[0].Order, wantOrder)
	}
}

func TestSyncAbsentProducersUnavailable(t *testing.T) {
	fake := newFakeStore()
	hub, client := syncProducerHub(t, SyncHubDeps{Store: fake}, SyncViewer{MemberID: "m1"})
	for _, collection := range []string{"crm-customers.v1", "queue.v1:a1"} {
		msgs := syncSubscribe(t, hub, client, SyncClientMessage{Type: "sync-subscribe", Collection: collection})
		if len(msgs) != 1 {
			t.Fatalf("%s msgs = %v, want unavailable (no producer in this host)", collection, msgs)
		}
		if _, ok := msgs[0].(*SyncUnavailableMessage); !ok {
			t.Fatalf("%s = %T, want unavailable", collection, msgs[0])
		}
	}
	// And the log side: an unregistered log answers unavailable too.
	msgs := syncSubscribe(t, hub, client, SyncClientMessage{Type: "sync-log-subscribe", Log: "channel-messages.v1:ch1", Limit: 5})
	if len(msgs) != 1 {
		t.Fatalf("unregistered log msgs = %v, want unavailable", msgs)
	}
	if _, ok := msgs[0].(*SyncUnavailableMessage); !ok {
		t.Fatalf("unregistered log = %T, want unavailable", msgs[0])
	}
}

func TestWithSyncStaysUnannounced(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	hub := router.WithSync(SyncHubDeps{Store: newFakeStore()})
	if hub == nil {
		t.Fatalf("WithSync returned nil hub")
	}
	for _, name := range router.Capabilities() {
		if name == SyncCapability {
			t.Fatalf("sync-v1 announced before the transport wiring lands (WithSync must stay unannounced)")
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// The manifest entry exists (guard-checked) but unannounced.
	found := false
	for _, def := range router.defs {
		if def.Name == SyncCapability {
			found = true
			if def.Announced {
				t.Fatalf("sync-v1 def announced, want false until transport lands")
			}
		}
	}
	if !found {
		t.Fatalf("sync-v1 def missing after WithSync")
	}
}
