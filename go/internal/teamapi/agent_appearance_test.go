package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
)

// --- agent-colors-v1 / chat-colors-v1 ------------------------------------------

func appearanceFixture(t *testing.T) (*Router, *SQLStore) {
	t.Helper()
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	var changed []string
	announced := router.WithAgentAppearance(AgentAppearanceDeps{
		Store: sqlStore,
		OnAgentColorsChanged: func(snapshot AgentColorsSnapshot) {
			changed = append(changed, "agent")
		},
		OnChatColorsChanged: func(snapshot ChatColorsSnapshot) {
			changed = append(changed, "chat")
		},
	})
	_ = changed
	want := []string{AgentColorsCapability, ChatColorsCapability}
	if len(announced) != len(want) {
		t.Fatalf("announced = %v, want %v", announced, want)
	}
	for _, name := range want {
		if !capabilityAnnounced(router, name) {
			t.Fatalf("capabilities %v: %s not announced", router.Capabilities(), name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithAgentAppearance: %v", err)
	}
	return router, sqlStore
}

func readAgentColors(t *testing.T, router *Router) AgentColorsSnapshot {
	t.Helper()
	res := dispatchJSON(t, router, "POST", "/v1/agent-colors", `{}`)
	if res.Status != 200 {
		t.Fatalf("agent-colors read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	return decodeMemoryBody[AgentColorsSnapshot](t, res)
}

func readChatColors(t *testing.T, router *Router) ChatColorsSnapshot {
	t.Helper()
	res := dispatchJSON(t, router, "POST", "/v1/chat-colors", `{}`)
	if res.Status != 200 {
		t.Fatalf("chat-colors read status = %d, want 200 (%v)", res.Status, res.Body)
	}
	return decodeMemoryBody[ChatColorsSnapshot](t, res)
}

func TestAgentAppearanceDefaultsAndRoundTrip(t *testing.T) {
	router, sqlStore := appearanceFixture(t)

	// Defaults: both snapshots empty (and rendered [], not null).
	if got := readAgentColors(t, router); len(got.Agents) != 0 {
		t.Fatalf("default agent colors = %+v, want empty", got)
	}
	if got := readChatColors(t, router); len(got.Agents) != 0 || len(got.Members) != 0 {
		t.Fatalf("default chat colors = %+v, want both empty", got)
	}
	encoded, _ := json.Marshal(readChatColors(t, router))
	if !strings.Contains(string(encoded), `"members":[]`) {
		t.Fatalf("chat colors wire = %s, want members rendered []", encoded)
	}

	// Set the avatar color; read it back.
	res := dispatchJSON(t, router, "POST", "/v1/agent-colors/set", `{"agentId":"a1","color":"#1a2b3c"}`)
	if res.Status != 200 {
		t.Fatalf("agent color set status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := readAgentColors(t, router); len(got.Agents) != 1 ||
		got.Agents[0].AgentID != "a1" || got.Agents[0].Color != "#1a2b3c" {
		t.Fatalf("agent colors after set = %+v, want a1 #1a2b3c", got)
	}

	// The chat color is an independent field: setting it leaves the
	// avatar color untouched, and vice versa.
	res = dispatchJSON(t, router, "POST", "/v1/chat-colors/set", `{"agentId":"a1","color":"#ff8800"}`)
	if res.Status != 200 {
		t.Fatalf("chat color set status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := readChatColors(t, router); len(got.Agents) != 1 || got.Agents[0].Color != "#ff8800" {
		t.Fatalf("chat colors after set = %+v, want a1 #ff8800", got)
	}
	if got := readAgentColors(t, router); len(got.Agents) != 1 || got.Agents[0].Color != "#1a2b3c" {
		t.Fatalf("agent colors after chat set = %+v, want unchanged #1a2b3c", got)
	}

	// Null clears the key (not stored as JSON null in agent_json).
	res = dispatchJSON(t, router, "POST", "/v1/agent-colors/set", `{"agentId":"a1","color":null}`)
	if res.Status != 200 {
		t.Fatalf("agent color clear status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := readAgentColors(t, router); len(got.Agents) != 0 {
		t.Fatalf("agent colors after clear = %+v, want empty", got)
	}
	raw, found, err := sqlStore.Agent(context.Background(), "a1")
	if err != nil || !found {
		t.Fatalf("agent a1: found=%v err=%v", found, err)
	}
	if strings.Contains(string(raw), `"avatarColor"`) {
		t.Fatalf("agent_json after clear = %s, want avatarColor key deleted", raw)
	}
	if !strings.Contains(string(raw), `"chatColor":"#ff8800"`) {
		t.Fatalf("agent_json after clear = %s, want chatColor kept", raw)
	}
}

func TestAgentAppearanceValidationAndGates(t *testing.T) {
	router, _ := appearanceFixture(t)

	invalid := []string{
		`{"agentId":"a1","color":"#1A2B3C"}`,       // uppercase hex
		`{"agentId":"a1","color":"#12345"}`,        // too short
		`{"agentId":"a1","color":"123456"}`,        // missing #
		`{"agentId":"a1","color":"red"}`,           // named color
		`{"agentId":"a1","color":123456}`,          // number
		`{"agentId":"a1"}`,                         // missing color
		`{"agentId":"a1","color":"#a1b2c3","x":1}`, // extra key
		`{"color":"#a1b2c3"}`,                      // missing agentId
		// 65 astral runes = 130 UTF-16 units > the 128 identifier cap.
		`{"agentId":"` + strings.Repeat("\U0001F600", 65) + `","color":"#a1b2c3"}`,
	}
	for _, body := range invalid {
		if res := dispatchJSON(t, router, "POST", "/v1/agent-colors/set", body); res.Status != 400 {
			t.Errorf("agent color set %s status = %d, want 400", body, res.Status)
		}
		if res := dispatchJSON(t, router, "POST", "/v1/chat-colors/set", body); res.Status != 400 {
			t.Errorf("chat color set %s status = %d, want 400", body, res.Status)
		}
	}
	if got := readAgentColors(t, router); len(got.Agents) != 0 {
		t.Fatalf("agent colors after invalid sets = %+v, want still empty", got)
	}

	// Unknown agent: 404.
	if res := dispatchJSON(t, router, "POST", "/v1/agent-colors/set", `{"agentId":"ghost","color":"#a1b2c3"}`); res.Status != 404 {
		t.Fatalf("ghost agent color set status = %d, want 404", res.Status)
	}

	// Non-empty body on the reads: 400.
	if res := dispatchJSON(t, router, "POST", "/v1/agent-colors", `{"x":1}`); res.Status != 400 {
		t.Fatalf("agent-colors read with body status = %d, want 400", res.Status)
	}

	// The sets are Admin: a member peer is refused, an admin peer
	// passes. The reads are member routes.
	ctx := context.Background()
	member := memberPeer("member")
	body := json.RawMessage(`{"agentId":"a1","color":"#0a0b0c"}`)
	if res := router.DispatchPeer(ctx, "POST", "/v1/agent-colors/set", member, body); res.Status != 403 {
		t.Fatalf("member agent color set status = %d, want 403", res.Status)
	}
	if res := router.DispatchPeer(ctx, "POST", "/v1/chat-colors", member, json.RawMessage(`{}`)); res.Status != 200 {
		t.Fatalf("member chat colors read status = %d, want 200", res.Status)
	}
	admin := memberPeer("admin")
	if res := router.DispatchPeer(ctx, "POST", "/v1/chat-colors/set", admin, body); res.Status != 200 {
		t.Fatalf("admin chat color set status = %d, want 200 (%v)", res.Status, res.Body)
	}
}

func TestAgentAppearanceHiddenFiltering(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	router.WithAgentAppearance(AgentAppearanceDeps{Store: sqlStore})
	hiddenStore := &fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a1": {AgentID: "a1", HiddenAt: "2026-12-09T00:00:00Z"},
	}}
	router.WithHiddenAgents(hiddenStore)

	// Seed a color directly (the set route refuses hidden agents).
	color := "#112233"
	if err := sqlStore.SetAgentAvatarColor(context.Background(), "a1", &color); err != nil {
		t.Fatalf("seed avatar color: %v", err)
	}

	// The snapshot drops the hidden agent.
	if got := readAgentColors(t, router); len(got.Agents) != 0 {
		t.Fatalf("agent colors with a1 hidden = %+v, want empty", got)
	}
	// A set naming the hidden agent answers 404 (handler-level check:
	// /v1/agent-colors is outside the dispatcher body prefixes).
	res := dispatchJSON(t, router, "POST", "/v1/agent-colors/set", `{"agentId":"a1","color":"#445566"}`)
	if res.Status != 404 {
		t.Fatalf("hidden agent color set status = %d, want 404", res.Status)
	}
	if stored := mustStoredColor(t, sqlStore, "a1"); stored == nil || *stored != "#112233" {
		t.Fatalf("stored avatarColor = %v, want #112233 unchanged", stored)
	}
}

func mustStoredColor(t *testing.T, sqlStore *SQLStore, agentID string) *string {
	t.Helper()
	values, found, err := sqlStore.AgentOwnSettings(context.Background(), agentID)
	if err != nil || !found {
		t.Fatalf("own settings %s: found=%v err=%v", agentID, found, err)
	}
	_ = values
	colors, err := sqlStore.AgentAvatarColors(context.Background())
	if err != nil {
		t.Fatalf("avatar colors: %v", err)
	}
	for _, entry := range colors {
		if entry.AgentID == agentID {
			color := entry.Color
			return &color
		}
	}
	return nil
}

func TestAgentAppearanceUnattachedIsHonest404(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	if announced := router.WithAgentAppearance(AgentAppearanceDeps{}); len(announced) != 0 {
		t.Fatalf("announced without store = %v, want none", announced)
	}
	if capabilityAnnounced(router, AgentColorsCapability) || capabilityAnnounced(router, ChatColorsCapability) {
		t.Fatal("colors capabilities announced without a store")
	}
	if res := dispatchJSON(t, router, "POST", "/v1/agent-colors", `{}`); res.Status != 404 {
		t.Fatalf("unattached agent-colors status = %d, want 404", res.Status)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestAgentAppearanceMalformedStoredColorReadsAsUnset(t *testing.T) {
	sqlStore, db := sqlStoreFixture(t)
	ctx := context.Background()
	// Hand-damage a1's avatarColor (uppercase) and chatColor (number):
	// both read as unset (lenient per-field), the agent still lists.
	if _, err := db.Exec(ctx,
		`UPDATE projection_agents SET agent_json = '{"id":"a1","avatarColor":"#AABBCC","chatColor":42}' WHERE agent_id = 'a1'`); err != nil {
		t.Fatalf("damage agent_json: %v", err)
	}
	router := NewRouter(sqlStore, "test")
	router.WithAgentAppearance(AgentAppearanceDeps{Store: sqlStore})
	if got := readAgentColors(t, router); len(got.Agents) != 0 {
		t.Fatalf("agent colors with malformed stored = %+v, want empty", got)
	}
	if got := readChatColors(t, router); len(got.Agents) != 0 {
		t.Fatalf("chat colors with malformed stored = %+v, want empty", got)
	}
}

func TestAgentAppearanceMemberSeamSanitizes(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	router.WithAgentAppearance(AgentAppearanceDeps{
		Store: sqlStore,
		Members: func(ctx context.Context) ([]MemberChatColorEntry, error) {
			return []MemberChatColorEntry{
				{MemberID: "m1", Color: "#101010"},
				{MemberID: "m1", Color: "#202020"}, // duplicate: first wins
				{MemberID: "m2", Color: "blue"},    // off-pattern: dropped
				{MemberID: "", Color: "#303030"},   // blank id: dropped
			}, nil
		},
	})
	got := readChatColors(t, router)
	if len(got.Members) != 1 || got.Members[0].MemberID != "m1" || got.Members[0].Color != "#101010" {
		t.Fatalf("chat members = %+v, want only m1 #101010", got.Members)
	}
}
