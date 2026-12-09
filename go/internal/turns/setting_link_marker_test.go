package turns

// Hermetic tests for the setting-link marker producer
// (setting_link_marker.go + setting_link_marker_titles.go): fake
// store + temp-dir SQLStore (testStore), zero network. Search
// expectations are the Bun runtime's own answers at pin 5221b9a
// (searchSettingLinks probes), catalog expectations are the
// teamapi RoutExt scope table plus verbatim Bun titles.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

func TestSettingLinkMarkerCatalogMatchesRoutExtScopes(t *testing.T) {
	t.Parallel()
	if len(settingLinkMarkerEntries) != 57 {
		t.Fatalf("catalog entries = %d, want 57 (Bun SETTING_LINK_IDS at 5221b9a)", len(settingLinkMarkerEntries))
	}
	if len(teamapi.RoutExtSettingLinkScopes) != len(settingLinkMarkerEntries) {
		t.Fatalf("rout_ext scopes = %d, catalog = %d, want equal id sets",
			len(teamapi.RoutExtSettingLinkScopes), len(settingLinkMarkerEntries))
	}
	seen := make(map[string]bool, len(settingLinkMarkerEntries))
	for _, entry := range settingLinkMarkerEntries {
		if seen[entry.ID] {
			t.Errorf("duplicate catalog id %q", entry.ID)
		}
		seen[entry.ID] = true
		scope, ok := teamapi.RoutExtSettingLinkScopes[entry.ID]
		if !ok {
			t.Errorf("catalog id %q missing from RoutExtSettingLinkScopes", entry.ID)
			continue
		}
		if scope != entry.Scope {
			t.Errorf("id %q scope = %q, want %q (rout_ext)", entry.ID, entry.Scope, scope)
		}
		if entry.Title == "" || entry.Place == "" || entry.About == "" || entry.Words == "" {
			t.Errorf("id %q has an empty catalog field: %+v", entry.ID, entry)
		}
	}
	for id := range teamapi.RoutExtSettingLinkScopes {
		if !seen[id] {
			t.Errorf("rout_ext id %q missing from the catalog", id)
		}
	}
	// Bun SETTING_LINK_IDS order anchor points (contracts key order).
	ids := SettingLinkMarkerIDs()
	if ids[0] != "general.send-shortcut" || ids[len(ids)-1] != "agent.builtin-memory" {
		t.Errorf("catalog order anchors = %q..%q", ids[0], ids[len(ids)-1])
	}
}

func TestSettingLinkMarkerBuild(t *testing.T) {
	t.Parallel()
	marker, ok := BuildSettingLinkMarker("agent.model")
	if !ok {
		t.Fatal("BuildSettingLinkMarker(agent.model) = !ok, want a marker")
	}
	if marker.ItemType != "setting-link:agent.model" ||
		marker.Text != "Showed a setting: Agent model." ||
		marker.Summary.Scope != "agent" || marker.Summary.Title != "Agent model" {
		t.Fatalf("marker = %+v, want the Bun card for agent.model", marker)
	}
	// The template renders verbatim over a title ending in "?".
	credits, ok := BuildSettingLinkMarker("credits.explainer")
	if !ok || credits.Text != "Showed a setting: What are credits?." {
		t.Fatalf("credits marker = %+v ok=%v, want the verbatim template render", credits, ok)
	}
	for _, id := range []string{"", "agent.nope", "dark mode", "general.theme"} {
		if _, ok := BuildSettingLinkMarker(id); ok {
			t.Errorf("BuildSettingLinkMarker(%q) = ok, want rejection", id)
		}
	}
}

func TestSettingLinkMarkerClassifyToolCall(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		obs  ToolCallObservation
		want string // setting id; "" = no marker
	}{
		{name: "bare exact id", obs: ToolCallObservation{ToolCallID: "c1", Name: "show_setting", Status: "pending", UpdateKind: "tool_call", RawInput: map[string]any{"setting": "agent.model"}}, want: "agent.model"},
		{name: "openbot.dot prefix", obs: ToolCallObservation{ToolCallID: "c2", Name: "openbot.show_setting", RawInput: map[string]any{"setting": "appearance.theme"}}, want: "appearance.theme"},
		{name: "openbot underscore prefix", obs: ToolCallObservation{ToolCallID: "c3", Name: "openbot_show_setting", RawInput: map[string]any{"setting": "voice.dictation"}}, want: "voice.dictation"},
		{name: "title fallback", obs: ToolCallObservation{ToolCallID: "c4", Title: "openbot.show_setting", RawInput: map[string]any{"setting": "agent.routines"}}, want: "agent.routines"},
		{name: "trimmed exact id", obs: ToolCallObservation{ToolCallID: "c5", Name: "show_setting", RawInput: map[string]any{"setting": "  agent.memories  "}}, want: "agent.memories"},
		{name: "json string input", obs: ToolCallObservation{ToolCallID: "c6", Name: "show_setting", RawInput: `{"setting":"credits.explainer"}`}, want: "credits.explainer"},
		{name: "json raw input", obs: ToolCallObservation{ToolCallID: "c7", Name: "show_setting", RawInput: json.RawMessage(`{"setting":"dock.show"}`)}, want: "dock.show"},
		{name: "words search branch", obs: ToolCallObservation{ToolCallID: "c8", Name: "show_setting", RawInput: map[string]any{"setting": "dark mode"}}, want: ""},
		{name: "unknown id", obs: ToolCallObservation{ToolCallID: "c9", Name: "show_setting", RawInput: map[string]any{"setting": "agent.nope"}}, want: ""},
		{name: "other tool", obs: ToolCallObservation{ToolCallID: "c10", Name: "read", RawInput: map[string]any{"setting": "agent.model"}}, want: ""},
		{name: "non-string setting", obs: ToolCallObservation{ToolCallID: "c11", Name: "show_setting", RawInput: map[string]any{"setting": 42}}, want: ""},
		{name: "missing setting", obs: ToolCallObservation{ToolCallID: "c12", Name: "show_setting", RawInput: map[string]any{"other": "agent.model"}}, want: ""},
		{name: "empty setting", obs: ToolCallObservation{ToolCallID: "c13", Name: "show_setting", RawInput: map[string]any{"setting": ""}}, want: ""},
		{name: "spaces only", obs: ToolCallObservation{ToolCallID: "c14", Name: "show_setting", RawInput: map[string]any{"setting": "   "}}, want: ""},
		{name: "overlong token", obs: ToolCallObservation{ToolCallID: "c15", Name: "show_setting", RawInput: map[string]any{"setting": strings.Repeat("x", 201)}}, want: ""},
		{name: "no input", obs: ToolCallObservation{ToolCallID: "c16", Name: "show_setting"}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			marker, ok := SettingLinkMarkerClassifyToolCall(tt.obs)
			if tt.want == "" {
				if ok {
					t.Fatalf("classify = %+v, want no marker", marker)
				}
				return
			}
			if !ok || marker.SettingID != tt.want || marker.ItemType != "setting-link:"+tt.want {
				t.Fatalf("classify = %+v ok=%v, want setting %q", marker, ok, tt.want)
			}
		})
	}
}

func TestSearchSettingLinkMarkersProbes(t *testing.T) {
	t.Parallel()
	// Expected ids are searchSettingLinks(query) evaluated on the
	// Bun fork at 5221b9a (limit defaults to 5 there too).
	tests := []struct {
		query string
		want  []string
	}{
		{"dark mode", []string{"appearance.theme", "agent.model", "agent.backup-models", "voice.speech-voice", "credits.explainer"}},
		{"speech", []string{"voice.speech-speed", "voice.dictation", "voice.dictation-language", "voice.read-replies", "voice.codex-live"}},
		{"memory", []string{"agent.builtin-memory", "agent.memories"}},
		{"keyboard", []string{"general.send-shortcut", "voice.talk-key", "agent.computer-use"}},
		{"credits", []string{"credits.explainer"}},
		{"notification sound", []string{"notifications.task-sound", "notifications.action-sounds", "notifications.desktop", "notifications.preview", "agent.notification-level"}},
		{"router", nil},
		{"", nil},
		{"model", []string{"agent.model", "agent.backup-models", "appearance.theme", "voice.speech-voice", "credits.explainer"}},
		{"routine schedule", []string{"agent.routines", "app.keep-awake", "agent.local-scripts"}},
		{"theme", []string{"appearance.theme", "credits.explainer", "agent.access"}},
		{"microphone talk", []string{"voice.dictation", "voice.talk-key", "voice.codex-live"}},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			t.Parallel()
			got := SearchSettingLinkMarkers(tt.query, 0)
			ids := make([]string, len(got))
			for i, summary := range got {
				ids[i] = summary.ID
			}
			if strings.Join(ids, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("search(%q) = %v, want %v (Bun 5221b9a)", tt.query, ids, tt.want)
			}
		})
	}
	// Explicit limit truncates in rank order.
	if got := SearchSettingLinkMarkers("speech", 2); len(got) != 2 || got[0].ID != "voice.speech-speed" {
		t.Fatalf("search(speech, 2) = %v, want the top-2 of the default ranking", got)
	}
}

type settingLinkMarkerCaptured struct {
	threadID, messageID, turnID, author, status, itemType, text string
}

type settingLinkMarkerFakeStore struct {
	mu       sync.Mutex
	rows     []settingLinkMarkerCaptured
	failNext int
}

func (f *settingLinkMarkerFakeStore) InsertMessage(_ context.Context, threadID, messageID, turnID, author, status, itemType, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext > 0 {
		f.failNext--
		return errors.New("setting-link marker test: forced insert failure")
	}
	f.rows = append(f.rows, settingLinkMarkerCaptured{threadID, messageID, turnID, author, status, itemType, text})
	return nil
}

func (f *settingLinkMarkerFakeStore) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.rows)
}

func settingLinkMarkerObs(toolCallID, status, setting string) ToolCallObservation {
	return ToolCallObservation{
		ToolCallID: toolCallID, Name: "openbot.show_setting", Status: status,
		UpdateKind: "tool_call", RawInput: map[string]any{"setting": setting},
	}
}

func TestSettingLinkMarkerProducerPostsOncePerToolCall(t *testing.T) {
	t.Parallel()
	store := &settingLinkMarkerFakeStore{}
	producer := NewSettingLinkMarkerProducer(store)
	if !producer.SettingLinkMarkerSourceReady() {
		t.Fatal("producer over a store must report ready")
	}
	var hookCalls []string
	producer.AttachSettingLinkMarkerHook(func(agentID, threadID, messageID string) {
		hookCalls = append(hookCalls, agentID+"|"+threadID+"|"+messageID)
	})
	ctx := context.Background()

	first := producer.ObserveToolCall(ctx, "a1", "th1", "turn1", settingLinkMarkerObs("call-1", "pending", "agent.model"))
	if first.Marker == nil || !first.Posted || first.MessageID == "" {
		t.Fatalf("first sighting = %+v, want posted with a message id", first)
	}
	// Completion sighting of the same call: classifies, dedups.
	second := producer.ObserveToolCall(ctx, "a1", "th1", "turn1", settingLinkMarkerObs("call-1", "completed", "agent.model"))
	if second.Marker == nil || second.Posted || second.MessageID != "" {
		t.Fatalf("repeat sighting = %+v, want classified but not re-posted", second)
	}
	if store.count() != 1 {
		t.Fatalf("stored cards = %d, want 1", store.count())
	}
	row := store.rows[0]
	if row.threadID != "th1" || row.turnID != "turn1" || row.author != "system" || row.status != "completed" ||
		row.itemType != "setting-link:agent.model" || row.text != "Showed a setting: Agent model." ||
		row.messageID != first.MessageID {
		t.Fatalf("stored card = %+v, want the Bun system card on turn1", row)
	}
	if len(hookCalls) != 1 || hookCalls[0] != "a1|th1|"+first.MessageID {
		t.Fatalf("hook calls = %v, want one post notification", hookCalls)
	}

	// A second call to the same setting is a second card (Bun
	// posts per execution).
	third := producer.ObserveToolCall(ctx, "a1", "th1", "turn1", settingLinkMarkerObs("call-2", "pending", "agent.model"))
	if !third.Posted || store.count() != 2 {
		t.Fatalf("second call = %+v rows=%d, want a second card", third, store.count())
	}
}

func TestSettingLinkMarkerProducerRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("failed first sighting never posts but does not claim", func(t *testing.T) {
		store := &settingLinkMarkerFakeStore{}
		producer := NewSettingLinkMarkerProducer(store)
		failed := producer.ObserveToolCall(ctx, "a1", "th1", "turn1", settingLinkMarkerObs("call-f", "failed", "agent.model"))
		if failed.Marker == nil || failed.Posted || store.count() != 0 {
			t.Fatalf("failed sighting = %+v rows=%d, want classified, nothing posted", failed, store.count())
		}
		retry := producer.ObserveToolCall(ctx, "a1", "th1", "turn1", settingLinkMarkerObs("call-f", "completed", "agent.model"))
		if !retry.Posted || store.count() != 1 {
			t.Fatalf("completed retry = %+v rows=%d, want posted", retry, store.count())
		}
	})

	t.Run("empty tool call id never posts", func(t *testing.T) {
		store := &settingLinkMarkerFakeStore{}
		producer := NewSettingLinkMarkerProducer(store)
		out := producer.ObserveToolCall(ctx, "a1", "th1", "turn1", settingLinkMarkerObs("", "pending", "agent.model"))
		if out.Marker == nil || out.Posted || store.count() != 0 {
			t.Fatalf("id-less sighting = %+v rows=%d, want classified, nothing posted", out, store.count())
		}
	})

	t.Run("words and other tools post nothing", func(t *testing.T) {
		store := &settingLinkMarkerFakeStore{}
		producer := NewSettingLinkMarkerProducer(store)
		if out := producer.ObserveToolCall(ctx, "a1", "th1", "turn1", settingLinkMarkerObs("c1", "pending", "dark mode")); out.Marker != nil {
			t.Fatalf("words sighting = %+v, want no marker (Bun search branch)", out)
		}
		other := ToolCallObservation{ToolCallID: "c2", Name: "read", RawInput: map[string]any{"setting": "agent.model"}}
		if out := producer.ObserveToolCall(ctx, "a1", "th1", "turn1", other); out.Marker != nil {
			t.Fatalf("other-tool sighting = %+v, want no marker", out)
		}
		if store.count() != 0 {
			t.Fatalf("stored cards = %d, want 0", store.count())
		}
	})

	t.Run("empty thread posts nothing", func(t *testing.T) {
		store := &settingLinkMarkerFakeStore{}
		producer := NewSettingLinkMarkerProducer(store)
		out := producer.ObserveToolCall(ctx, "a1", "", "turn1", settingLinkMarkerObs("c1", "pending", "agent.model"))
		if out.Posted || store.count() != 0 {
			t.Fatalf("thread-less sighting = %+v rows=%d, want nothing posted", out, store.count())
		}
	})

	t.Run("insert failure rolls the claim back", func(t *testing.T) {
		store := &settingLinkMarkerFakeStore{failNext: 1}
		producer := NewSettingLinkMarkerProducer(store)
		first := producer.ObserveToolCall(ctx, "a1", "th1", "turn1", settingLinkMarkerObs("c1", "pending", "agent.model"))
		if first.Posted || store.count() != 0 {
			t.Fatalf("failing sighting = %+v rows=%d, want nothing posted", first, store.count())
		}
		second := producer.ObserveToolCall(ctx, "a1", "th1", "turn1", settingLinkMarkerObs("c1", "completed", "agent.model"))
		if !second.Posted || store.count() != 1 {
			t.Fatalf("retry sighting = %+v rows=%d, want posted after rollback", second, store.count())
		}
	})

	t.Run("unattached producer classifies but never posts", func(t *testing.T) {
		producer := NewSettingLinkMarkerProducer(nil)
		if producer.SettingLinkMarkerSourceReady() {
			t.Fatal("nil-store producer must report not ready")
		}
		out := producer.ObserveToolCall(ctx, "a1", "th1", "turn1", settingLinkMarkerObs("c1", "pending", "agent.model"))
		if out.Marker == nil || out.Posted {
			t.Fatalf("unattached sighting = %+v, want classified only", out)
		}
		var nilProducer *SettingLinkMarkerProducer
		if nilProducer.SettingLinkMarkerSourceReady() {
			t.Fatal("typed-nil producer must report not ready")
		}
		if out := nilProducer.ObserveACP("a1", "th1", "turn1", acp.ToolCallUpdate{}); out.Marker != nil || out.Posted {
			t.Fatalf("typed-nil ObserveACP = %+v, want empty", out)
		}
	})
}

func TestSettingLinkMarkerDriverObserve(t *testing.T) {
	t.Parallel()
	upd := acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate, ToolCallID: "call-9",
		Name: "openbot.show_setting", Status: "pending",
		RawInput: map[string]any{"setting": "appearance.theme"},
	}
	rec := &turnRecord{id: "turn9", agentID: "a1", threadID: "th1"}

	// No producer attached: byte-identical no-op path.
	plain := &Driver{}
	plain.ObserveSettingLinkMarkerToolCall(rec, upd)
	plain.ObserveSettingLinkMarkerToolCall(nil, upd)
	var nilDriver *Driver
	nilDriver.ObserveSettingLinkMarkerToolCall(rec, upd)

	// Attached: posts once and notifies the sync-appended hook.
	store := &settingLinkMarkerFakeStore{}
	driver := &Driver{}
	driver.AttachSettingLinkMarkerProducer(NewSettingLinkMarkerProducer(store))
	notified := 0
	driver.AttachSyncMessageAppendedHook(func(agentID string) {
		if agentID == "a1" {
			notified++
		}
	})
	driver.ObserveSettingLinkMarkerToolCall(rec, upd)
	driver.ObserveSettingLinkMarkerToolCall(rec, acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallUpdateSessionUpdate, ToolCallID: "call-9",
		Name: "openbot.show_setting", Status: "completed",
		RawInput: map[string]any{"setting": "appearance.theme"},
	})
	if store.count() != 1 || notified != 1 {
		t.Fatalf("posts=%d notified=%d, want 1/1", store.count(), notified)
	}
	// Detach restores the no-op.
	driver.AttachSettingLinkMarkerProducer(nil)
	driver.ObserveSettingLinkMarkerToolCall(rec, upd)
	if store.count() != 1 {
		t.Fatalf("posts after detach = %d, want still 1", store.count())
	}
}

func TestSettingLinkMarkerProducerOverRealStore(t *testing.T) {
	sqlStore := testStore(t)
	producer := NewSettingLinkMarkerProducer(sqlStore)
	ctx := context.Background()
	rec := &turnRecord{id: "turn-real", agentID: "a1", threadID: "th1"}
	driver := &Driver{}
	driver.AttachSettingLinkMarkerProducer(producer)
	upd := acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate, ToolCallID: "call-real",
		Name: "show_setting", Status: "pending",
		RawInput: map[string]any{"setting": "agent.routines"},
	}
	driver.ObserveSettingLinkMarkerToolCall(rec, upd)
	driver.ObserveSettingLinkMarkerToolCall(rec, upd)

	rows, err := sqlStore.ListMessages(ctx, "th1", nil, 50)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	found := 0
	for _, row := range rows {
		if !strings.Contains(row.MessageJSON, "setting-link:agent.routines") {
			continue
		}
		found++
		if row.Author != "system" || row.Status != "completed" || row.TurnID != "turn-real" {
			t.Fatalf("stored row envelope = %q/%q turn=%q, want system/completed on turn-real",
				row.Author, row.Status, row.TurnID)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(row.MessageJSON), &doc); err != nil {
			t.Fatalf("stored JSON does not parse: %v", err)
		}
		if doc["text"] != "Showed a setting: Routines." || doc["itemType"] != "setting-link:agent.routines" {
			t.Fatalf("stored doc = %v/%v, want the Routines card", doc["itemType"], doc["text"])
		}
	}
	if found != 1 {
		t.Fatalf("stored setting-link rows = %d, want exactly 1 after two sightings", found)
	}
}
