package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Lane workflow_connectors tests: hermetic (fixed clock, fake token,
// local registry, fake Discord call — zero network, zero real
// credentials). Token assertions never print the token value.

func TestWorkflowConnectorsGitHubAccessToken(t *testing.T) {
	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	future := now.Add(time.Hour)
	past := now.Add(-time.Minute)
	const fakeToken = "fake-workflow-connector-token"

	tests := []struct {
		name string
		svc  func() *GitHubService
		want string
	}{
		{
			name: "nil service",
			svc:  func() *GitHubService { return nil },
			want: "",
		},
		{
			name: "no token stored",
			svc:  func() *GitHubService { return &GitHubService{} },
			want: "",
		},
		{
			name: "live token without expiry",
			svc: func() *GitHubService {
				return &GitHubService{token: &TokenSet{AccessToken: fakeToken}}
			},
			want: fakeToken,
		},
		{
			name: "live token before expiry",
			svc: func() *GitHubService {
				return &GitHubService{
					Now:   func() time.Time { return now },
					token: &TokenSet{AccessToken: fakeToken, AccessTokenExpiresAt: &future},
				}
			},
			want: fakeToken,
		},
		{
			name: "expired token",
			svc: func() *GitHubService {
				return &GitHubService{
					Now:   func() time.Time { return now },
					token: &TokenSet{AccessToken: fakeToken, AccessTokenExpiresAt: &past},
				}
			},
			want: "",
		},
		{
			name: "token expiring exactly now",
			svc: func() *GitHubService {
				return &GitHubService{
					Now:   func() time.Time { return now },
					token: &TokenSet{AccessToken: fakeToken, AccessTokenExpiresAt: &now},
				}
			},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := tt.svc()
			if got := svc.AccessToken(); got != tt.want {
				t.Fatalf("AccessToken() length = %d, want length %d", len(got), len(tt.want))
			}
			// Through the producer-side interface, typed nil included.
			var src teamapi.WorkflowWireGitHubTokenSource = svc
			if got := src.AccessToken(); got != tt.want {
				t.Fatalf("interface AccessToken() length = %d, want length %d", len(got), len(tt.want))
			}
		})
	}
}

func TestWorkflowConnectorsGitHubTokenSourceTypedNil(t *testing.T) {
	var svc *GitHubService
	// The pitfall the helper exists for: a typed nil in an interface
	// is not == nil, so wiring gating on it would announce wrongly.
	var direct teamapi.WorkflowWireGitHubTokenSource = svc
	if direct == nil {
		t.Fatal("typed-nil interface is nil; the helper would be unnecessary")
	}
	if got := WorkflowGitHubTokenSource(svc); got != nil {
		t.Fatal("WorkflowGitHubTokenSource(nil service) must be a nil interface")
	}
	live := WorkflowGitHubTokenSource(&GitHubService{token: &TokenSet{AccessToken: "fake"}})
	if live == nil {
		t.Fatal("WorkflowGitHubTokenSource(live service) must be non-nil")
	}
	if got := live.AccessToken(); got != "fake" {
		t.Fatalf("live source token length = %d, want 4", len(got))
	}
}

func TestWorkflowConnectorsRoutineResultOptions(t *testing.T) {
	r := listPlacesRegistry(t)
	rows, err := r.RoutineResultOptions(context.Background())
	if err != nil {
		t.Fatalf("RoutineResultOptions: %v", err)
	}
	if rows == nil || len(rows) != 3 {
		t.Fatalf("rows = %d (nil=%v), want 3", len(rows), rows == nil)
	}
	// Sorted by (platform, workspace): discord, slack, telegram.
	// Platform rides the raw value (the producer filters/maps it),
	// not the display name messaging_list_places shows.
	if rows[0].Platform != "discord" || rows[0].ConnectionName != "Guild" {
		t.Fatalf("first row = %s/%q, want discord Guild", rows[0].Platform, rows[0].ConnectionName)
	}
	if !strings.HasPrefix(rows[0].ConnectionID, "messaging-") {
		t.Fatalf("discord connection id = %q, want the messaging- prefix", rows[0].ConnectionID)
	}
	// No DiscordCall/SlackAPI wired: both platforms fail per-row,
	// never as a top-level error.
	if !rows[0].PlacesFailed {
		t.Fatal("discord row must carry PlacesFailed without a call path")
	}
	if rows[1].Platform != "slack" || rows[1].ConnectionName != "Workspace" || !rows[1].PlacesFailed {
		t.Fatalf("second row = %s/%q failed=%v, want slack Workspace failed", rows[1].Platform, rows[1].ConnectionName, rows[1].PlacesFailed)
	}
	if rows[2].Platform != "telegram" || rows[2].ConnectionName != "Chat Title" || rows[2].PlacesFailed {
		t.Fatalf("third row = %s/%q failed=%v, want telegram ok", rows[2].Platform, rows[2].ConnectionName, rows[2].PlacesFailed)
	}
	if len(rows[2].Places) != 1 || rows[2].Places[0] != (teamapi.RoutineResultPlace{ID: "123456", Name: "Chat Title"}) {
		t.Fatalf("telegram places = %+v, want the single linked chat", rows[2].Places)
	}
	// Every minted id resolves back to its workspace.
	platform, workspace, ok := r.resolveMessagingConnectionID(context.Background(), rows[2].ConnectionID)
	if !ok || platform != PlatformTelegram || workspace != "123456" {
		t.Fatalf("resolve telegram id = %v %q %v", platform, workspace, ok)
	}
	ids := map[string]bool{}
	for _, row := range rows {
		if ids[row.ConnectionID] {
			t.Fatalf("connection id %q minted twice", row.ConnectionID)
		}
		ids[row.ConnectionID] = true
	}
}

func TestWorkflowConnectorsRoutineResultOptionsDiscordPlaces(t *testing.T) {
	fake := &fakeDiscordCall{}
	fake.answer = func(request map[string]any) (json.RawMessage, error) {
		if request["op"] != "listChannels" || request["guildId"] != testDiscordGuildID {
			return nil, fmt.Errorf("unexpected request %v", request)
		}
		return json.RawMessage(`{"channels":[{"id":"111111111111111111","name":"general","kind":"channel"},{"id":"222222222222222222","name":"old-thread","kind":"thread"}],"omitted":0}`), nil
	}
	r := listPlacesRegistry(t)
	r.DiscordCall = fake.call
	rows, err := r.RoutineResultOptions(context.Background())
	if err != nil {
		t.Fatalf("RoutineResultOptions: %v", err)
	}
	var discord *teamapi.RoutineResultConnection
	for i := range rows {
		if rows[i].Platform == "discord" {
			discord = &rows[i]
		}
	}
	if discord == nil || discord.PlacesFailed {
		t.Fatalf("discord row = %+v, want places without failure", discord)
	}
	want := []teamapi.RoutineResultPlace{
		{ID: "111111111111111111", Name: "#general"},
		{ID: "222222222222222222", Name: "old-thread"},
	}
	if len(discord.Places) != len(want) {
		t.Fatalf("discord places = %+v, want %v", discord.Places, want)
	}
	for i := range want {
		if discord.Places[i] != want[i] {
			t.Fatalf("place %d = %+v, want %+v (kind must not leak into the producer shape)", i, discord.Places[i], want[i])
		}
	}
}

func TestWorkflowConnectorsRoutineResultOptionsNilAndEmpty(t *testing.T) {
	var r *Registry
	rows, err := r.RoutineResultOptions(context.Background())
	if err != nil || rows == nil || len(rows) != 0 {
		t.Fatalf("nil registry = %v err=%v, want empty non-nil list", rows, err)
	}
	// Typed nil through the producer-side interface answers the same.
	var src teamapi.WorkflowWireRoutineResultSource = r
	rows, err = src.RoutineResultOptions(context.Background())
	if err != nil || rows == nil || len(rows) != 0 {
		t.Fatalf("typed-nil source = %v err=%v, want empty non-nil list", rows, err)
	}
	if got := WorkflowRoutineResultSource(r); got != nil {
		t.Fatal("WorkflowRoutineResultSource(nil registry) must be a nil interface")
	}
	if got := WorkflowRoutineResultSource(NewRegistry()); got == nil {
		t.Fatal("WorkflowRoutineResultSource(live registry) must be non-nil")
	}
	rows, err = NewRegistry().RoutineResultOptions(context.Background())
	if err != nil || rows == nil || len(rows) != 0 {
		t.Fatalf("empty registry = %v err=%v, want empty non-nil list", rows, err)
	}
	// A nil context means Background, never a panic in WithTimeout.
	rows, err = listPlacesRegistry(t).RoutineResultOptions(nil)
	if err != nil || len(rows) != 3 {
		t.Fatalf("nil ctx = %d rows err=%v, want 3 rows", len(rows), err)
	}
}

func TestWorkflowConnectorsRoutineResultOptionsDisabledAndNilConn(t *testing.T) {
	r := listPlacesRegistry(t)
	r.connections[PlatformSlack][testSlackTeamID].Enabled = false
	// A nil entry in the connections map must be skipped, not panic.
	r.connections[PlatformSlack]["ghost"] = nil
	rows, err := r.RoutineResultOptions(context.Background())
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %d err=%v, want 2 (disabled slack and nil entry excluded)", len(rows), err)
	}
	for _, row := range rows {
		if row.Platform == "slack" {
			t.Fatalf("disabled slack listed: %+v", row)
		}
	}
	// A cancelled context degrades per connection (PlacesFailed),
	// never as a top-level error for the whole list.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rows, err = r.RoutineResultOptions(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("cancelled ctx = %d rows err=%v, want 2 rows and no error", len(rows), err)
	}
}
