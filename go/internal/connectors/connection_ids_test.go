package connectors

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// fakeMessagingConnectionStore is an in-memory
// MessagingConnectionStore, with the same ensure semantics as the
// real one: an existing (platform, workspace) row is adopted, a
// missing one is minted with the `messaging-` prefix, disabled.
type fakeMessagingConnectionStore struct {
	mu   sync.Mutex
	byID map[string]teamapi.MessagingConnectionRecord
}

func (f *fakeMessagingConnectionStore) EnsureMessagingConnection(_ context.Context, platform, workspaceID, workspaceName string) (teamapi.MessagingConnectionRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, rec := range f.byID {
		if rec.Platform == platform && rec.WorkspaceID == workspaceID {
			return rec, nil
		}
	}
	rec := teamapi.MessagingConnectionRecord{
		ConnectionID:  "messaging-" + newMessagingUUID(),
		Platform:      platform,
		WorkspaceID:   workspaceID,
		WorkspaceName: workspaceName,
	}
	f.byID[rec.ConnectionID] = rec
	return rec, nil
}

func (f *fakeMessagingConnectionStore) MessagingConnectionByID(_ context.Context, connectionID string) (*teamapi.MessagingConnectionRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.byID[connectionID]
	if !ok {
		return nil, nil
	}
	return &rec, nil
}

func (f *fakeMessagingConnectionStore) UpdateMessagingConnection(_ context.Context, connectionID string, changes teamapi.MessagingConnectionChanges) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.byID[connectionID]
	if !ok {
		return nil
	}
	if changes.Enabled != nil {
		rec.Enabled = *changes.Enabled
	}
	if changes.WorkspaceName != nil {
		rec.WorkspaceName = *changes.WorkspaceName
	}
	if changes.BotUserID != nil {
		rec.BotUserID = changes.BotUserID
	}
	if changes.AppID != nil {
		rec.AppID = changes.AppID
	}
	if changes.OrchestratorAgentID != nil {
		rec.OrchestratorAgentID = changes.OrchestratorAgentID
	}
	if changes.ClearLastErrorCode {
		rec.LastErrorCode = nil
	} else if changes.LastErrorCode != nil {
		rec.LastErrorCode = changes.LastErrorCode
	}
	f.byID[connectionID] = rec
	return nil
}

func TestRegistryConnectionIDMintAndResolve(t *testing.T) {
	r := NewRegistry()
	f := &fakeMessagingConnectionStore{byID: map[string]teamapi.MessagingConnectionRecord{}}
	r.MessagingConnections = f
	ctx := context.Background()
	id := r.ensureMessagingConnectionID(ctx, PlatformSlack, "T123", "Acme")
	if !strings.HasPrefix(id, "messaging-") {
		t.Fatalf("connection id = %q, want the messaging- prefix", id)
	}
	// A second ensure for the same workspace returns the same id.
	if again := r.ensureMessagingConnectionID(ctx, PlatformSlack, "T123", "Acme"); again != id {
		t.Fatalf("second ensure id = %q, want %q", again, id)
	}
	platform, workspace, ok := r.resolveMessagingConnectionID(ctx, id)
	if !ok || platform != PlatformSlack || workspace != "T123" {
		t.Fatalf("resolve = %q %q %v, want slack T123 true", platform, workspace, ok)
	}
	if _, _, ok := r.resolveMessagingConnectionID(ctx, "messaging-nope"); ok {
		t.Fatal("resolve unknown: want not found")
	}
	// The row is enabled after ensure (Bun start flow).
	rec, _ := f.MessagingConnectionByID(ctx, id)
	if rec == nil || !rec.Enabled {
		t.Fatalf("stored row = %+v, want enabled after ensure", rec)
	}
}

func TestRegistryConnectionIDAdoptsBunRow(t *testing.T) {
	// A Bun-written row (messaging-<uuid>, enabled) is adopted,
	// not replaced by a fresh mint.
	seed := "messaging-11111111-2222-4333-8444-555555555555"
	f := &fakeMessagingConnectionStore{byID: map[string]teamapi.MessagingConnectionRecord{
		seed: {ConnectionID: seed, Platform: "slack", WorkspaceID: "T123", WorkspaceName: "Acme", Enabled: true},
	}}
	r := NewRegistry()
	r.MessagingConnections = f
	ctx := context.Background()
	if id := r.ensureMessagingConnectionID(ctx, PlatformSlack, "T123", "Acme"); id != seed {
		t.Fatalf("ensure id = %q, want the Bun row %q", id, seed)
	}
	if platform, workspace, ok := r.resolveMessagingConnectionID(ctx, seed); !ok || platform != PlatformSlack || workspace != "T123" {
		t.Fatalf("resolve seeded = %q %q %v, want slack T123 true", platform, workspace, ok)
	}
}

func TestRegistryConnectionIDWithoutStore(t *testing.T) {
	// With no store wired the id is process-local: minted on
	// demand, resolvable in this process, never persisted.
	r := NewRegistry()
	ctx := context.Background()
	id := r.ensureMessagingConnectionID(ctx, PlatformDiscord, "g1", "Guild")
	if !strings.HasPrefix(id, "messaging-") {
		t.Fatalf("connection id = %q, want the messaging- prefix", id)
	}
	if platform, workspace, ok := r.resolveMessagingConnectionID(ctx, id); !ok || platform != PlatformDiscord || workspace != "g1" {
		t.Fatalf("resolve = %q %q %v, want discord g1 true", platform, workspace, ok)
	}
}

func TestOutboundPostByConnection(t *testing.T) {
	r, calls, _ := newOutboundDiscordRegistry(t)
	r.MessagingConnections = &fakeMessagingConnectionStore{byID: map[string]teamapi.MessagingConnectionRecord{}}
	ctx := context.Background()
	id := r.ensureMessagingConnectionID(ctx, PlatformDiscord, "g1", "Guild")
	result := r.OutboundPostByConnection(ctx, id, OutboundTarget{ChannelID: "c1"}, "hello", nil, nil)
	if !result.Posted || result.MessageID != "msg-1" {
		t.Fatalf("result = %+v, want posted msg-1", result)
	}
	if posts := calls.callsFor("createMessage"); len(posts) != 1 {
		t.Fatalf("createMessage calls = %d, want 1", len(posts))
	}
	// An unknown id answers not-running, like Bun's #live miss —
	// and posts nothing.
	unknown := r.OutboundPostByConnection(ctx, "messaging-nope", OutboundTarget{ChannelID: "c1"}, "hello", nil, nil)
	if unknown.Posted || unknown.Failure != "not-running" || unknown.Error != messagingNotRunning {
		t.Fatalf("unknown result = %+v, want not-running", unknown)
	}
	if posts := calls.callsFor("createMessage"); len(posts) != 1 {
		t.Fatalf("createMessage calls after unknown = %d, want still 1", len(posts))
	}
}

func TestRegistryConnectionIDSurvivesRestart(t *testing.T) {
	// The fake store is the durable backing: a fresh registry
	// over it is the restart, and the same id resolves.
	f := &fakeMessagingConnectionStore{byID: map[string]teamapi.MessagingConnectionRecord{}}
	ctx := context.Background()
	first := NewRegistry()
	first.MessagingConnections = f
	id := first.ensureMessagingConnectionID(ctx, PlatformSlack, "T123", "Acme")
	second := NewRegistry()
	second.MessagingConnections = f
	if got := second.ensureMessagingConnectionID(ctx, PlatformSlack, "T123", "Acme"); got != id {
		t.Fatalf("after restart ensure = %q, want %q", got, id)
	}
	if platform, workspace, ok := second.resolveMessagingConnectionID(ctx, id); !ok || platform != PlatformSlack || workspace != "T123" {
		t.Fatalf("after restart resolve = %q %q %v, want slack T123 true", platform, workspace, ok)
	}
}

func TestRegistryDisconnectDisablesConnection(t *testing.T) {
	r := NewRegistry()
	f := &fakeMessagingConnectionStore{byID: map[string]teamapi.MessagingConnectionRecord{}}
	r.MessagingConnections = f
	r.connections[PlatformSlack] = map[string]*MessagingConnection{
		"T123": {WorkspaceID: "T123", Platform: PlatformSlack, Enabled: true, State: "connected", WorkspaceName: "Acme"},
	}
	ctx := context.Background()
	id := r.ensureMessagingConnectionID(ctx, PlatformSlack, "T123", "Acme")
	if err := r.Disconnect(ctx, PlatformSlack, "T123"); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	// The durable row stays, flipped to disabled (Bun disconnect
	// flow); the id still resolves, but with no live connection
	// the post answers not-running.
	rec, _ := f.MessagingConnectionByID(ctx, id)
	if rec == nil || rec.Enabled {
		t.Fatalf("stored row after disconnect = %+v, want disabled", rec)
	}
	if _, _, ok := r.resolveMessagingConnectionID(ctx, id); !ok {
		t.Fatal("resolve after disconnect: want the id to still resolve")
	}
	result := r.OutboundPostByConnection(ctx, id, OutboundTarget{ChannelID: "C1"}, "hi", nil, nil)
	if result.Posted || result.Failure != "not-running" {
		t.Fatalf("post after disconnect = %+v, want not-running", result)
	}
}
