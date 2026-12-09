package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// listPlacesRegistry builds a registry with one enabled connection
// per platform: Slack T123, Discord G1, Telegram chat 123456.
func listPlacesRegistry(t *testing.T) *Registry {
	t.Helper()
	r := NewRegistry()
	agentID := "agent-1"
	r.connections[PlatformSlack] = map[string]*MessagingConnection{
		testSlackTeamID: {
			WorkspaceID:         testSlackTeamID,
			Platform:            PlatformSlack,
			Enabled:             true,
			State:               "connected",
			WorkspaceName:       "Workspace",
			BotUserID:           strPtr(testSlackBotUserID),
			OrchestratorAgentID: &agentID,
		},
	}
	r.connections[PlatformDiscord] = map[string]*MessagingConnection{
		testDiscordGuildID: {
			WorkspaceID:         testDiscordGuildID,
			Platform:            PlatformDiscord,
			Enabled:             true,
			State:               "connected",
			WorkspaceName:       "Guild",
			OrchestratorAgentID: &agentID,
		},
	}
	r.connections[PlatformTelegram] = map[string]*MessagingConnection{
		"123456": {
			WorkspaceID:         "123456",
			Platform:            PlatformTelegram,
			Enabled:             true,
			State:               "connected",
			WorkspaceName:       "Chat Title",
			OrchestratorAgentID: &agentID,
		},
	}
	r.telegramChats["123456"] = newTelegramChatState("Chat Title", "bot")
	return r
}

func listPlacesResult(t *testing.T, value any) map[string]any {
	t.Helper()
	out, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("result = %#v, want a map", value)
	}
	return out
}

func TestMessagingListPlacesNoConnection(t *testing.T) {
	r := listPlacesRegistry(t)
	value, err := r.messagingListPlacesTool(context.Background(), map[string]any{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	out := listPlacesResult(t, value)
	entries, ok := out["connections"].([]map[string]any)
	if !ok {
		t.Fatalf("connections = %#v, want a list", out["connections"])
	}
	if len(entries) != 3 {
		t.Fatalf("connections = %d, want 3", len(entries))
	}
	// Sorted by (platform, workspace): discord, slack, telegram.
	if entries[0]["platform"] != "Discord" || entries[0]["name"] != "Guild" {
		t.Fatalf("first = %v, want the Discord guild", entries[0])
	}
	if entries[1]["platform"] != "Slack" || entries[1]["name"] != "Workspace" {
		t.Fatalf("second = %v, want the Slack workspace", entries[1])
	}
	if entries[2]["platform"] != "Telegram" || entries[2]["name"] != "Chat Title" {
		t.Fatalf("third = %v, want the Telegram chat", entries[2])
	}
	for _, entry := range entries {
		id, _ := entry["connection"].(string)
		if !strings.HasPrefix(id, "messaging-") {
			t.Fatalf("connection = %q, want the messaging- prefix", id)
		}
	}
	// The Telegram note rides the list.
	if note, _ := out["note"].(string); !strings.Contains(note, "Each Telegram connection is one chat") {
		t.Fatalf("note = %q, want the linked-chats note", note)
	}
	// Every listed id resolves back to its workspace.
	platform, workspace, ok := r.resolveMessagingConnectionID(context.Background(), entries[1]["connection"].(string))
	if !ok || platform != PlatformSlack || workspace != testSlackTeamID {
		t.Fatalf("resolve = %v %q %v, want slack %s", platform, workspace, ok, testSlackTeamID)
	}
}

func TestMessagingListPlacesNoConnections(t *testing.T) {
	r := NewRegistry()
	value, err := r.messagingListPlacesTool(context.Background(), map[string]any{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	out := listPlacesResult(t, value)
	entries, ok := out["connections"].([]map[string]any)
	if !ok || len(entries) != 0 {
		t.Fatalf("connections = %#v, want an empty list", out["connections"])
	}
	if _, ok := out["note"]; ok {
		t.Fatalf("note present with no Telegram connection")
	}
	// An empty list serializes as [] — never null.
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), `"connections":null`) {
		t.Fatalf("json = %s, want [] not null", raw)
	}
}

func TestMessagingListPlacesDisabledExcluded(t *testing.T) {
	r := listPlacesRegistry(t)
	r.connections[PlatformSlack][testSlackTeamID].Enabled = false
	value, err := r.messagingListPlacesTool(context.Background(), map[string]any{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	out := listPlacesResult(t, value)
	entries, _ := out["connections"].([]map[string]any)
	if len(entries) != 2 {
		t.Fatalf("connections = %d, want 2 (disabled Slack excluded)", len(entries))
	}
	for _, entry := range entries {
		if entry["platform"] == "Slack" {
			t.Fatalf("disabled Slack listed: %v", entry)
		}
	}
	// The disabled connection's id is unknown to the tool.
	id := r.ensureMessagingConnectionID(context.Background(), PlatformSlack, testSlackTeamID, "Workspace")
	_, err = r.messagingListPlacesTool(context.Background(), map[string]any{"connection": id})
	if err == nil || !strings.Contains(err.Error(), "No enabled connection has that id") {
		t.Fatalf("disabled err = %v, want the Bun unknown-id text", err)
	}
}

func TestMessagingListPlacesBadArgs(t *testing.T) {
	r := NewRegistry()
	for _, args := range []map[string]any{
		{"place": "C1"},
		{"connection": 42},
		{"connection": ""},
	} {
		if _, err := r.messagingListPlacesTool(context.Background(), args); err == nil {
			t.Fatalf("args %v: want an error", args)
		}
	}
}

func TestMessagingListPlacesUnknownConnection(t *testing.T) {
	r := listPlacesRegistry(t)
	_, err := r.messagingListPlacesTool(context.Background(), map[string]any{"connection": "messaging-nope"})
	if err == nil || err.Error() != "No enabled connection has that id. Call openbot.messaging_list_places for the ids." {
		t.Fatalf("err = %v, want the Bun unknown-id text", err)
	}
}

func TestMessagingListPlacesSlack(t *testing.T) {
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		_ = r.ParseForm()
		if r.Form.Get("cursor") == "" {
			writeSlackJSON(w, http.StatusOK, `{"ok":true,"channels":[{"id":"C1","name":"general"},{"id":"C2","name":"secret","is_private":true}],"response_metadata":{"next_cursor":"c2"}}`)
			return
		}
		writeSlackJSON(w, http.StatusOK, `{"ok":true,"channels":[{"id":"C3","name":"random"}],"response_metadata":{}}`)
	})
	r := slackNameRegistry(t, f)
	// The Slack connection of the list-places registry.
	agentID := "agent-1"
	r.connections[PlatformSlack] = map[string]*MessagingConnection{
		testSlackTeamID: {
			WorkspaceID:         testSlackTeamID,
			Platform:            PlatformSlack,
			Enabled:             true,
			State:               "connected",
			WorkspaceName:       "Workspace",
			BotUserID:           strPtr(testSlackBotUserID),
			OrchestratorAgentID: &agentID,
		},
	}
	id := r.ensureMessagingConnectionID(context.Background(), PlatformSlack, testSlackTeamID, "Workspace")
	value, err := r.messagingListPlacesTool(context.Background(), map[string]any{"connection": id})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	out := listPlacesResult(t, value)
	places, ok := out["places"].([]messagingPlace)
	if !ok {
		t.Fatalf("places = %#v, want a list", out["places"])
	}
	if len(places) != 3 {
		t.Fatalf("places = %v, want 3 across two pages", places)
	}
	if places[0] != (messagingPlace{ID: "C1", Name: "#general", Kind: "channel"}) {
		t.Fatalf("first = %+v, want #general channel", places[0])
	}
	if places[1] != (messagingPlace{ID: "C2", Name: "#secret", Kind: "private"}) {
		t.Fatalf("second = %+v, want #secret private", places[1])
	}
	if places[2] != (messagingPlace{ID: "C3", Name: "#random", Kind: "channel"}) {
		t.Fatalf("third = %+v, want #random channel", places[2])
	}
	if n := countSlackCalls(f, "/api/users.conversations"); n != 2 {
		t.Fatalf("users.conversations calls = %d, want 2 pages", n)
	}
	if _, ok := out["note"]; ok {
		t.Fatalf("note present on Slack places")
	}
}

func TestMessagingListPlacesSlackRefused(t *testing.T) {
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		writeSlackJSON(w, http.StatusOK, `{"ok":false,"error":"channel_not_found"}`)
	})
	r := slackNameRegistry(t, f)
	agentID := "agent-1"
	r.connections[PlatformSlack] = map[string]*MessagingConnection{
		testSlackTeamID: {
			WorkspaceID:         testSlackTeamID,
			Platform:            PlatformSlack,
			Enabled:             true,
			State:               "connected",
			WorkspaceName:       "Workspace",
			BotUserID:           strPtr(testSlackBotUserID),
			OrchestratorAgentID: &agentID,
		},
	}
	id := r.ensureMessagingConnectionID(context.Background(), PlatformSlack, testSlackTeamID, "Workspace")
	_, err := r.messagingListPlacesTool(context.Background(), map[string]any{"connection": id})
	if err == nil || err.Error() != "The platform refused the call: channel_not_found. Check the connection and place ids with openbot.messaging_list_places." {
		t.Fatalf("err = %v, want the Bun refusal text", err)
	}
}

func TestMessagingListPlacesSlackNotRunning(t *testing.T) {
	r := listPlacesRegistry(t)
	id := r.ensureMessagingConnectionID(context.Background(), PlatformSlack, testSlackTeamID, "Workspace")
	_, err := r.messagingListPlacesTool(context.Background(), map[string]any{"connection": id})
	if err == nil || err.Error() != messagingNotRunning {
		t.Fatalf("err = %v, want not-running without a Slack API", err)
	}
}

func TestMessagingListPlacesSlackTimeout(t *testing.T) {
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		time.Sleep(200 * time.Millisecond)
		writeSlackJSON(w, http.StatusOK, `{"ok":true,"channels":[]}`)
	})
	r := slackNameRegistry(t, f)
	agentID := "agent-1"
	r.connections[PlatformSlack] = map[string]*MessagingConnection{
		testSlackTeamID: {
			WorkspaceID:         testSlackTeamID,
			Platform:            PlatformSlack,
			Enabled:             true,
			State:               "connected",
			WorkspaceName:       "Workspace",
			BotUserID:           strPtr(testSlackBotUserID),
			OrchestratorAgentID: &agentID,
		},
	}
	old := messagingListPlacesTimeout
	messagingListPlacesTimeout = 50 * time.Millisecond
	t.Cleanup(func() { messagingListPlacesTimeout = old })
	id := r.ensureMessagingConnectionID(context.Background(), PlatformSlack, testSlackTeamID, "Workspace")
	_, err := r.messagingListPlacesTool(context.Background(), map[string]any{"connection": id})
	if err == nil || err.Error() != "The platform did not answer. Try again in a minute." {
		t.Fatalf("err = %v, want the Bun timeout text", err)
	}
}

func TestMessagingListPlacesDiscord(t *testing.T) {
	fake := &fakeDiscordCall{}
	fake.answer = func(request map[string]any) (json.RawMessage, error) {
		if request["op"] != "listChannels" || request["guildId"] != testDiscordGuildID {
			return nil, fmt.Errorf("unexpected request %v", request)
		}
		return json.RawMessage(`{"channels":[{"id":"111111111111111111","name":"general","kind":"channel"},{"id":"222222222222222222","name":"old-thread","kind":"thread"}],"omitted":2}`), nil
	}
	r := listPlacesRegistry(t)
	r.DiscordCall = fake.call
	id := r.ensureMessagingConnectionID(context.Background(), PlatformDiscord, testDiscordGuildID, "Guild")
	value, err := r.messagingListPlacesTool(context.Background(), map[string]any{"connection": id})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	out := listPlacesResult(t, value)
	places, ok := out["places"].([]messagingPlace)
	if !ok || len(places) != 2 {
		t.Fatalf("places = %#v, want 2", out["places"])
	}
	if places[0] != (messagingPlace{ID: "111111111111111111", Name: "#general", Kind: "channel"}) {
		t.Fatalf("first = %+v, want #general channel", places[0])
	}
	if places[1] != (messagingPlace{ID: "222222222222222222", Name: "old-thread", Kind: "thread"}) {
		t.Fatalf("second = %+v, want the thread without #", places[1])
	}
	wantNote := "This server has 2 more places that this list leaves out: the oldest threads first. messaging_post also takes the id of a place that is not listed, such as the last number of its Discord link. messaging_history reads only listed places."
	if note, _ := out["note"].(string); note != wantNote {
		t.Fatalf("note = %q, want the omitted-places note", note)
	}
}

func TestMessagingListPlacesDiscordInvalid(t *testing.T) {
	fake := &fakeDiscordCall{}
	fake.answer = func(request map[string]any) (json.RawMessage, error) {
		return json.RawMessage(`{"channels":[{"id":"not-a-snowflake","name":"x","kind":"channel"}]}`), nil
	}
	r := listPlacesRegistry(t)
	r.DiscordCall = fake.call
	id := r.ensureMessagingConnectionID(context.Background(), PlatformDiscord, testDiscordGuildID, "Guild")
	_, err := r.messagingListPlacesTool(context.Background(), map[string]any{"connection": id})
	if err == nil || !strings.Contains(err.Error(), "listChannels answer is invalid") {
		t.Fatalf("err = %v, want the strict-decode error", err)
	}
}

func TestMessagingListPlacesDiscordNotRunning(t *testing.T) {
	r := listPlacesRegistry(t)
	id := r.ensureMessagingConnectionID(context.Background(), PlatformDiscord, testDiscordGuildID, "Guild")
	_, err := r.messagingListPlacesTool(context.Background(), map[string]any{"connection": id})
	if err == nil || err.Error() != messagingNotRunning {
		t.Fatalf("err = %v, want not-running without a Discord call", err)
	}
}

func TestMessagingListPlacesTelegram(t *testing.T) {
	r := listPlacesRegistry(t)
	id := r.ensureMessagingConnectionID(context.Background(), PlatformTelegram, "123456", "Chat Title")
	value, err := r.messagingListPlacesTool(context.Background(), map[string]any{"connection": id})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	out := listPlacesResult(t, value)
	places, ok := out["places"].([]messagingPlace)
	if !ok || len(places) != 1 {
		t.Fatalf("places = %#v, want the single linked chat", out["places"])
	}
	if places[0] != (messagingPlace{ID: "123456", Name: "Chat Title", Kind: "chat"}) {
		t.Fatalf("place = %+v, want the titled chat", places[0])
	}
	if note, _ := out["note"].(string); !strings.Contains(note, "Each Telegram connection is one chat") {
		t.Fatalf("note = %q, want the linked-chats note", note)
	}
}

func TestMessagingListPlacesTelegramNoTitle(t *testing.T) {
	r := NewRegistry()
	agentID := "agent-1"
	r.connections[PlatformTelegram] = map[string]*MessagingConnection{
		"999": {
			WorkspaceID:         "999",
			Platform:            PlatformTelegram,
			Enabled:             true,
			State:               "connected",
			WorkspaceName:       "999",
			OrchestratorAgentID: &agentID,
		},
	}
	id := r.ensureMessagingConnectionID(context.Background(), PlatformTelegram, "999", "999")
	value, err := r.messagingListPlacesTool(context.Background(), map[string]any{"connection": id})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	out := listPlacesResult(t, value)
	places, _ := out["places"].([]messagingPlace)
	if len(places) != 1 || places[0].Name != "999" {
		t.Fatalf("places = %#v, want the chat id as the name", out["places"])
	}
}

func TestDecodeDiscordChannels(t *testing.T) {
	channels, omitted, err := decodeDiscordChannels(json.RawMessage(`{"channels":[{"id":"111111111111111111","name":"general","kind":"channel"}],"omitted":0}`))
	if err != nil || len(channels) != 1 || omitted != 0 {
		t.Fatalf("decode = %v %d %v, want 1 channel, omitted 0", channels, omitted, err)
	}
	for _, raw := range []string{
		`{"channels":[{"id":"111111111111111111","name":"x","kind":"dm"}]}`,
		`{"channels":[{"id":"111111111111111111","name":"","kind":"channel"}]}`,
		`{"channels":[],"omitted":-1}`,
		`{"channels":[],"omitted":1.5}`,
		`not json`,
	} {
		if _, _, err := decodeDiscordChannels(json.RawMessage(raw)); err == nil {
			t.Fatalf("raw %s: want an error", raw)
		}
	}
	// omitted defaults to 0 when absent.
	if _, omitted, err := decodeDiscordChannels(json.RawMessage(`{"channels":[]}`)); err != nil || omitted != 0 {
		t.Fatalf("decode = omitted %d err %v, want 0 nil", omitted, err)
	}
}
