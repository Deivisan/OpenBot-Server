package teamapi

import (
	"context"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

func TestSQLStoreEnsureMessagingConnectionMintsID(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	rec, err := sqlStore.EnsureMessagingConnection(ctx, "slack", "T123", "Acme")
	if err != nil {
		t.Fatalf("EnsureMessagingConnection: %v", err)
	}
	if !strings.HasPrefix(rec.ConnectionID, "messaging-") {
		t.Fatalf("ConnectionID = %q, want the messaging- prefix", rec.ConnectionID)
	}
	// A fresh row is disabled (Bun inserts enabled=0; the start
	// flips it on).
	if rec.Enabled {
		t.Fatalf("fresh row Enabled = true, want false (Bun inserts enabled=0)")
	}
	if rec.Platform != "slack" || rec.WorkspaceID != "T123" || rec.WorkspaceName != "Acme" {
		t.Fatalf("record = %+v, want slack/T123/Acme", rec)
	}
	// A second ensure for the same workspace adopts the row, it
	// does not mint a new id.
	again, err := sqlStore.EnsureMessagingConnection(ctx, "slack", "T123", "Acme")
	if err != nil {
		t.Fatalf("EnsureMessagingConnection again: %v", err)
	}
	if again.ConnectionID != rec.ConnectionID {
		t.Fatalf("second ensure id = %q, want %q", again.ConnectionID, rec.ConnectionID)
	}
	if got, err := sqlStore.MessagingConnectionByID(ctx, rec.ConnectionID); err != nil || got == nil || got.WorkspaceID != "T123" {
		t.Fatalf("MessagingConnectionByID = %+v, %v, want the row", got, err)
	}
	if got, err := sqlStore.MessagingConnectionForWorkspace(ctx, "slack", "T123"); err != nil || got == nil || got.ConnectionID != rec.ConnectionID {
		t.Fatalf("MessagingConnectionForWorkspace = %+v, %v, want the row", got, err)
	}
	if got, err := sqlStore.MessagingConnectionByID(ctx, "messaging-nope"); err != nil || got != nil {
		t.Fatalf("MessagingConnectionByID unknown = %+v, %v, want nil", got, err)
	}
	if got, err := sqlStore.MessagingConnectionForWorkspace(ctx, "slack", "nope"); err != nil || got != nil {
		t.Fatalf("MessagingConnectionForWorkspace unknown = %+v, %v, want nil", got, err)
	}
}

func TestSQLStoreUpdateMessagingConnection(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()
	rec, err := sqlStore.EnsureMessagingConnection(ctx, "discord", "g1", "Guild")
	if err != nil {
		t.Fatalf("EnsureMessagingConnection: %v", err)
	}
	enabled := true
	botID := "U1"
	if err := sqlStore.UpdateMessagingConnection(ctx, rec.ConnectionID, MessagingConnectionChanges{Enabled: &enabled, BotUserID: &botID}); err != nil {
		t.Fatalf("UpdateMessagingConnection: %v", err)
	}
	got, err := sqlStore.MessagingConnectionByID(ctx, rec.ConnectionID)
	if err != nil || got == nil || !got.Enabled || got.BotUserID == nil || *got.BotUserID != "U1" {
		t.Fatalf("after update = %+v, %v, want enabled with bot U1", got, err)
	}
	// A partial update keeps the untouched fields.
	name := "Renamed"
	if err := sqlStore.UpdateMessagingConnection(ctx, rec.ConnectionID, MessagingConnectionChanges{WorkspaceName: &name}); err != nil {
		t.Fatalf("UpdateMessagingConnection rename: %v", err)
	}
	got, _ = sqlStore.MessagingConnectionByID(ctx, rec.ConnectionID)
	if got == nil || got.WorkspaceName != "Renamed" || !got.Enabled || got.BotUserID == nil || *got.BotUserID != "U1" {
		t.Fatalf("after rename = %+v, want Renamed, still enabled with bot U1", got)
	}
	// The last error sets, then clears to NULL.
	code := "boom"
	if err := sqlStore.UpdateMessagingConnection(ctx, rec.ConnectionID, MessagingConnectionChanges{LastErrorCode: &code}); err != nil {
		t.Fatalf("UpdateMessagingConnection error code: %v", err)
	}
	got, _ = sqlStore.MessagingConnectionByID(ctx, rec.ConnectionID)
	if got == nil || got.LastErrorCode == nil || *got.LastErrorCode != "boom" {
		t.Fatalf("after error code = %+v, want boom", got)
	}
	if err := sqlStore.UpdateMessagingConnection(ctx, rec.ConnectionID, MessagingConnectionChanges{ClearLastErrorCode: true}); err != nil {
		t.Fatalf("UpdateMessagingConnection clear: %v", err)
	}
	got, _ = sqlStore.MessagingConnectionByID(ctx, rec.ConnectionID)
	if got == nil || got.LastErrorCode != nil {
		t.Fatalf("after clear = %+v, want nil last error", got)
	}
	// Updating an unknown id is a no-op success, like the Bun
	// bare UPDATE.
	if err := sqlStore.UpdateMessagingConnection(ctx, "messaging-nope", MessagingConnectionChanges{Enabled: &enabled}); err != nil {
		t.Fatalf("UpdateMessagingConnection unknown: %v, want nil", err)
	}
}

func TestSQLStoreMessagingConnectionSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	first := NewSQLStore(db)
	rec, err := first.EnsureMessagingConnection(ctx, "telegram", "111", "Chat")
	if err != nil {
		t.Fatalf("EnsureMessagingConnection: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	// A fresh store over the same userData dir is the restart: the
	// same opaque id resolves, it is not re-minted.
	db2, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	second := NewSQLStore(db2)
	t.Cleanup(func() { _ = second.Close() })
	got, err := second.MessagingConnectionByID(ctx, rec.ConnectionID)
	if err != nil || got == nil || got.WorkspaceID != "111" || got.Platform != "telegram" {
		t.Fatalf("after restart ByID = %+v, %v, want the telegram row", got, err)
	}
	again, err := second.EnsureMessagingConnection(ctx, "telegram", "111", "Chat")
	if err != nil || again.ConnectionID != rec.ConnectionID {
		t.Fatalf("after restart ensure = %q, %v, want %q", again.ConnectionID, err, rec.ConnectionID)
	}
}
