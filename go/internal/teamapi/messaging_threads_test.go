package teamapi

import (
	"context"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

func TestSQLStoreEnsureMessagingLinkAdoptsFirstTask(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	input := MessagingLinkInput{
		ConnectionID: "telegram:111", AgentID: "a1",
		PlatformChannelID: "111", ThreadKey: "dm", IsDirect: true, Title: "Deivi",
	}
	link, err := sqlStore.EnsureMessagingLink(ctx, input)
	if err != nil {
		t.Fatalf("EnsureMessagingLink: %v", err)
	}
	// First link for the agent adopts the live first task thread
	// (th1 in the fixture), keeping the pre-lane history.
	if link.ThreadID != "th1" {
		t.Fatalf("ThreadID = %q, want the adopted first task thread th1", link.ThreadID)
	}
	if !strings.HasPrefix(link.LinkID, "messaging-link-") {
		t.Fatalf("LinkID = %q, want the messaging-link- prefix", link.LinkID)
	}
	if link.Title != "Deivi" {
		t.Fatalf("Title = %q, want %q", link.Title, "Deivi")
	}
	again, err := sqlStore.EnsureMessagingLink(ctx, input)
	if err != nil {
		t.Fatalf("EnsureMessagingLink again: %v", err)
	}
	if again.LinkID != link.LinkID || again.ThreadID != link.ThreadID {
		t.Fatalf("second ensure = %+v, want the same link %+v", again, link)
	}
	if got, err := sqlStore.MessagingLinkByKey(ctx, "telegram:111", "111", "dm"); err != nil || got == nil || got.LinkID != link.LinkID {
		t.Fatalf("MessagingLinkByKey = %+v, %v, want the link", got, err)
	}
}

func TestSQLStoreEnsureMessagingLinkFreshThread(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	base := MessagingLinkInput{
		ConnectionID: "telegram:111", AgentID: "a1",
		PlatformChannelID: "111", IsDirect: true,
	}
	first, err := sqlStore.EnsureMessagingLink(ctx, withThreadKey(base, "dm", "Deivi"))
	if err != nil {
		t.Fatalf("EnsureMessagingLink dm: %v", err)
	}
	if first.ThreadID != "th1" {
		t.Fatalf("first ThreadID = %q, want the adopted th1", first.ThreadID)
	}
	// A second thread key for the same agent gets a fresh thread,
	// not the adopted one.
	second, err := sqlStore.EnsureMessagingLink(ctx, withThreadKey(base, "t5", "Topic 5"))
	if err != nil {
		t.Fatalf("EnsureMessagingLink t5: %v", err)
	}
	if second.ThreadID == "th1" || !strings.HasPrefix(second.ThreadID, "openbot-thread-") {
		t.Fatalf("second ThreadID = %q, want a fresh openbot-thread-", second.ThreadID)
	}
	if second.LinkID == first.LinkID {
		t.Fatalf("second LinkID = %q, want a fresh link", second.LinkID)
	}
	// The fresh thread row exists in projection_threads with the
	// chat title, and it is NOT a task registry row (Bun parity:
	// ensureLink inserts only into projection_threads).
	rows, err := sqlStore.db.Query(ctx,
		`SELECT title FROM projection_threads WHERE thread_id = ?`, second.ThreadID)
	if err != nil || len(rows) != 1 || rowString(rows[0], "title") != "Topic 5" {
		t.Fatalf("thread row = %+v, %v, want one row titled Topic 5", rows, err)
	}
	rows, err = sqlStore.db.Query(ctx,
		`SELECT thread_id FROM projection_agent_threads WHERE thread_id = ?`, second.ThreadID)
	if err != nil || len(rows) != 0 {
		t.Fatalf("task registry rows = %d, %v, want none for a link thread", len(rows), err)
	}
}

func withThreadKey(in MessagingLinkInput, key, title string) MessagingLinkInput {
	in.ThreadKey = key
	in.Title = title
	return in
}

func TestSQLStoreEnsureMessagingLinkNoLiveTask(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	if _, err := db.Exec(ctx, `INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		VALUES ('a2', '', 'opencode', '2026-12-08T00:00:00Z', '{"id":"a2","name":"Two"}', 2)`); err != nil {
		t.Fatalf("insert agent a2: %v", err)
	}
	link, err := sqlStore.EnsureMessagingLink(ctx, MessagingLinkInput{
		ConnectionID: "telegram:222", AgentID: "a2",
		PlatformChannelID: "222", ThreadKey: "dm", IsDirect: true, Title: "Chat 2",
	})
	if err != nil {
		t.Fatalf("EnsureMessagingLink: %v", err)
	}
	if !strings.HasPrefix(link.ThreadID, "openbot-thread-") {
		t.Fatalf("ThreadID = %q, want a fresh openbot-thread- (no live task to adopt)", link.ThreadID)
	}
}

func TestSQLStoreEnsureMessagingLinkUnknownAgent(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	if _, err := sqlStore.EnsureMessagingLink(context.Background(), MessagingLinkInput{
		ConnectionID: "telegram:999", AgentID: "ghost",
		PlatformChannelID: "999", ThreadKey: "dm", Title: "Ghost",
	}); err == nil {
		t.Fatal("EnsureMessagingLink with an unknown agent: want an error")
	}
}

func TestSQLStoreMessagingLinkByKeyMissing(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	got, err := sqlStore.MessagingLinkByKey(context.Background(), "telegram:111", "111", "nope")
	if err != nil || got != nil {
		t.Fatalf("MessagingLinkByKey = %+v, %v, want (nil, nil)", got, err)
	}
}

func TestSQLStoreMessagingLinkPersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	for _, stmt := range strings.Split(sqlStoreSchema, ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("create schema: %v", err)
		}
	}
	if _, err := db.Exec(ctx, `INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		VALUES ('a1', '', 'opencode', '2026-12-08T00:00:00Z', '{"id":"a1","name":"Rodin"}', 1)`); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	sqlStore := NewSQLStore(db)
	link, err := sqlStore.EnsureMessagingLink(ctx, MessagingLinkInput{
		ConnectionID: "telegram:111", AgentID: "a1",
		PlatformChannelID: "111", ThreadKey: "dm", IsDirect: true, Title: "Deivi",
	})
	if err != nil {
		t.Fatalf("EnsureMessagingLink: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	db2, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = db2.Close() }()
	restored, err := NewSQLStore(db2).MessagingLinkByKey(ctx, "telegram:111", "111", "dm")
	if err != nil || restored == nil {
		t.Fatalf("MessagingLinkByKey after reopen = %+v, %v, want the link", restored, err)
	}
	if restored.LinkID != link.LinkID || restored.ThreadID != link.ThreadID {
		t.Fatalf("restored = %+v, want %+v", restored, link)
	}
}

func TestSQLStoreTouchMessagingLinkPersistsCursor(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	for _, stmt := range strings.Split(sqlStoreSchema, ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("create schema: %v", err)
		}
	}
	if _, err := db.Exec(ctx, `INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		VALUES ('a1', '', 'opencode', '2026-12-08T00:00:00Z', '{"id":"a1","name":"Rodin"}', 1)`); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	sqlStore := NewSQLStore(db)
	link, err := sqlStore.EnsureMessagingLink(ctx, MessagingLinkInput{
		ConnectionID: "telegram:111", AgentID: "a1",
		PlatformChannelID: "111", ThreadKey: "dm", IsDirect: true, Title: "Deivi",
	})
	if err != nil {
		t.Fatalf("EnsureMessagingLink: %v", err)
	}
	if link.HistoryCursor != nil {
		t.Fatalf("fresh link cursor = %v, want nil", link.HistoryCursor)
	}
	// Touch on an unknown link is a no-op success (Bun bare UPDATE).
	if err := sqlStore.TouchMessagingLink(ctx, "messaging-link-nope", "99"); err != nil {
		t.Fatalf("TouchMessagingLink unknown link: %v", err)
	}
	if err := sqlStore.TouchMessagingLink(ctx, link.LinkID, "42"); err != nil {
		t.Fatalf("TouchMessagingLink: %v", err)
	}
	got, err := sqlStore.MessagingLinkByKey(ctx, "telegram:111", "111", "dm")
	if err != nil || got == nil || got.HistoryCursor == nil || *got.HistoryCursor != "42" {
		t.Fatalf("MessagingLinkByKey cursor = %+v, %v, want 42", got, err)
	}
	// The cursor survives a reopen of the same userData: a restart
	// reads it back instead of re-giving the covered files.
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	db2, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = db2.Close() }()
	restored, err := NewSQLStore(db2).MessagingLinkByKey(ctx, "telegram:111", "111", "dm")
	if err != nil || restored == nil || restored.HistoryCursor == nil || *restored.HistoryCursor != "42" {
		t.Fatalf("cursor after reopen = %+v, %v, want 42", restored, err)
	}
}
