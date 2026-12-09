package teamapi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// wfAttachSeedAgentStore creates the SQLStore agent schema over db
// (the proven sqlstore_test pattern) and seeds one agent row.
func wfAttachSeedAgent(t *testing.T, db *store.DB) {
	t.Helper()
	ctx := context.Background()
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
		VALUES ('a1', 'th1', 'opencode', '2026-12-09T00:00:00Z', '{"id":"a1","name":"Ada","title":"Coder"}', 1)`); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
}

// wfAttachSeedFile saves one real attachment into fileStore and
// returns its id (the portable Attachment seam re-stats the path).
func wfAttachSeedFile(t *testing.T, fileStore *files.Store) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "brief.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	summary, fault := fileStore.SaveAttachment(files.Staged{Path: path, Name: "brief.txt", Mime: "text/plain", Size: 5}, "", "")
	if fault != nil {
		t.Fatalf("save attachment: %v", fault)
	}
	id, _ := summary["id"].(string)
	if id == "" {
		t.Fatalf("saved attachment has no id: %v", summary)
	}
	return id
}

func TestWorkflowAttachDerivesConcreteStores(t *testing.T) {
	ctx := context.Background()
	router, wfStore, db := openWorkflowRouter(t, WorkflowsDeps{})
	router.WithWorkflowMisc(WorkflowMiscDeps{Store: wfStore})

	wfAttachSeedAgent(t, db)
	channelStore := NewChannelStore(db, nil)
	if _, err := channelStore.Save(ctx, "chan-1", ChannelDraftInput{Name: "general"}, false); err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	fileStore := files.New(t.TempDir())
	fileID := wfAttachSeedFile(t, fileStore)

	sent := map[string][]WorkflowSpotEvent{}
	wiring := NewWorkflowDaemonWiring(WorkflowDaemonWiringDeps{
		WorkflowStore: wfStore,
		Router:        router,
		SQLStore:      NewSQLStore(db),
		Channels:      channelStore,
		Files:         fileStore,
		GitHubToken:   wfWireFakeToken{token: "tok-attach"},
		BotLogin:      "attach-bot",
		RoutineResults: wfWireFakeRoutineSource{rows: []RoutineResultConnection{
			{ConnectionID: "conn-slack", Platform: "slack", ConnectionName: "Acme",
				Places: []RoutineResultPlace{{ID: "C1", Name: "general"}}},
			{ConnectionID: "conn-wa", Platform: "whatsapp", ConnectionName: "WA",
				Places: []RoutineResultPlace{{ID: "w1", Name: "me"}}},
		}},
		AppVersion: "9.9.9",
		Timezone:   func() string { return "America/Sao_Paulo" },
		Presence:   true,
		PresenceSend: func(key string, event WorkflowSpotEvent) {
			sent[key] = append(sent[key], event)
		},
	})

	// Every producer derived from the concrete stores.
	if wiring.Portable == nil || wiring.GitHub == nil || wiring.RoutineResults == nil ||
		wiring.Presence == nil || wiring.PresenceBridge == nil {
		t.Fatalf("daemon wiring should build every producer: portable=%v github=%v routine=%v presence=%v",
			wiring.Portable != nil, wiring.GitHub != nil, wiring.RoutineResults != nil, wiring.Presence != nil)
	}
	if wiring.PresenceBridge.Transport() != wiring.Presence {
		t.Fatalf("bridge should wrap the wiring transport")
	}
	if wiring.GitHub.BotLogin != "attach-bot" {
		t.Fatalf("github bot login passthrough: %q", wiring.GitHub.BotLogin)
	}
	if wiring.GitHub.Runs != nil {
		t.Fatalf("runs should stay nil when the daemon has no run producer yet")
	}

	// Portable seams read the seeded concrete stores end to end.
	agents, err := wiring.Portable.Agents(ctx)
	if err != nil || len(agents) != 1 || agents[0] != (WorkflowPortableAgentRef{ID: "a1", Name: "Ada", Title: "Coder"}) {
		t.Fatalf("portable agents from SQLStore: %v err=%v", agents, err)
	}
	if name, found, err := wiring.Portable.ChannelName(ctx, "chan-1"); err != nil || !found || name != "general" {
		t.Fatalf("portable channel from ChannelStore: %q found=%v err=%v", name, found, err)
	}
	if got, found, err := wiring.Portable.Attachment(ctx, fileID); err != nil || !found || got.Name != "brief.txt" || got.Type != "text/plain" || got.Size != 5 {
		t.Fatalf("portable attachment from files.Store: %+v found=%v err=%v", got, found, err)
	}
	if wiring.Portable.AppVersion != "9.9.9" {
		t.Fatalf("app version passthrough: %q", wiring.Portable.AppVersion)
	}
	if wiring.Portable.Timezone() != "America/Sao_Paulo" {
		t.Fatalf("timezone override: %q", wiring.Portable.Timezone())
	}
	if !wiring.Portable.HasSecret("Authorization: Bearer abcdefgh12345678") {
		t.Fatalf("nil HasSecret should fall back to the default detector")
	}

	// Token / routine-results seams pass through (whatsapp filtered
	// by the producer, as in lane workflow_wire).
	if tok, err := wiring.GitHub.Token(ctx, "owner/repo"); err != nil || tok != "tok-attach" {
		t.Fatalf("github token: %q err=%v", tok, err)
	}
	if options, err := wiring.RoutineResults.Options(ctx); err != nil || len(options) != 1 || options[0].Platform != "slack" {
		t.Fatalf("routine options: %v err=%v", options, err)
	}

	// Attach announces every producer-backed capability.
	announced := wiring.Attach(router)
	for _, want := range []string{
		WorkflowsPortableCapability, WorkflowsGitHubCapability, WorkflowsChatsCapability,
		WorkflowPresenceCapability, RoutineResultsCapability,
	} {
		if !wfMiscHasCapability(announced, want) {
			t.Fatalf("announced %v: %s missing", announced, want)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Portable export through the daemon-derived adapters.
	graph := strings.Replace(workflowProducersGraph, "file-9", fileID, 1)
	id, _ := mustCreateWorkflow(t, router, `{"title":"Ship it","graph":`+graph+`}`)
	body, _ := json.Marshal(map[string]string{"workflowId": id})
	res := router.Dispatch(ctx, "POST", WorkflowPortableExportRoute, body)
	if res.Status != 200 {
		t.Fatalf("export through daemon wiring: status %d body %v", res.Status, res.Body)
	}
	got := workflowBody(t, res)
	if got["problem"] != nil {
		t.Fatalf("export problem: %v", got["problem"])
	}
	text, _ := got["text"].(string)
	var file map[string]any
	if err := json.Unmarshal([]byte(text), &file); err != nil {
		t.Fatalf("export text not JSON: %v", err)
	}
	if file["minAppVersion"] != "9.9.9" {
		t.Fatalf("export app version: %v", file["minAppVersion"])
	}
	refs, _ := file["references"].(map[string]any)
	if agentRef, _ := refs["agent-1"].(map[string]any); agentRef["name"] != "Ada" || agentRef["title"] != "Coder" {
		t.Fatalf("export agent ref: %v", agentRef)
	}
	if chanRef, _ := refs["channel-1"].(map[string]any); chanRef["name"] != "general" {
		t.Fatalf("export channel ref: %v", chanRef)
	}
	if !strings.Contains(text, "brief.txt") {
		t.Fatalf("export should reference the saved attachment: %s", text)
	}

	// Presence relays through the bridge PresenceSend binding.
	spot := `{"type":"workflow-spot","workflowId":"` + id + `","at":{"x":1,"y":2},"selected":"n1"}`
	if handled, err := wiring.PresenceBridge.HandleFrame("peer-a", "member-a", spot); !handled || err != nil {
		t.Fatalf("bridge spot A: handled=%v err=%v", handled, err)
	}
	if handled, err := wiring.PresenceBridge.HandleFrame("peer-b", "member-b", spot); !handled || err != nil {
		t.Fatalf("bridge spot B: handled=%v err=%v", handled, err)
	}
	if len(sent["peer-b"]) != 1 || sent["peer-b"][0].MemberID != "member-a" {
		t.Fatalf("bridge snapshot: %v", sent["peer-b"])
	}
	wiring.PresenceBridge.Leave("peer-a")
}

func TestWorkflowAttachGating(t *testing.T) {
	ctx := context.Background()

	t.Run("nil workflow store builds an empty wiring", func(t *testing.T) {
		wiring := NewWorkflowDaemonWiring(WorkflowDaemonWiringDeps{
			GitHubToken:    wfWireFakeToken{token: "tok"},
			RoutineResults: wfWireFakeRoutineSource{},
			Presence:       true,
		})
		if wiring.Portable != nil || wiring.GitHub != nil || wiring.RoutineResults != nil ||
			wiring.Presence != nil || wiring.PresenceBridge != nil {
			t.Fatalf("nil-store wiring should be empty: %+v", wiring)
		}
		router, _, _ := openWorkflowRouter(t, WorkflowsDeps{})
		if got := wiring.Attach(router); len(got) != 0 {
			t.Fatalf("nil-store attach should announce nothing: %v", got)
		}
	})

	t.Run("store only announces portable", func(t *testing.T) {
		router, wfStore, _ := openWorkflowRouter(t, WorkflowsDeps{})
		router.WithWorkflowMisc(WorkflowMiscDeps{Store: wfStore})
		wiring := NewWorkflowDaemonWiring(WorkflowDaemonWiringDeps{WorkflowStore: wfStore, Router: router})
		if wiring.Portable == nil {
			t.Fatalf("portable should build with a store")
		}
		if wiring.GitHub != nil || wiring.RoutineResults != nil || wiring.Presence != nil || wiring.PresenceBridge != nil {
			t.Fatalf("ungated producers should stay nil")
		}
		announced := wiring.Attach(router)
		if !wfMiscHasCapability(announced, WorkflowsPortableCapability) {
			t.Fatalf("announced %v: portable missing", announced)
		}
		for _, unwanted := range []string{WorkflowsGitHubCapability, WorkflowsChatsCapability, WorkflowPresenceCapability, RoutineResultsCapability} {
			if wfMiscHasCapability(announced, unwanted) {
				t.Fatalf("announced %v: %s announced without a producer", announced, unwanted)
			}
		}
	})

	t.Run("typed nil concrete stores degrade to empty portable tables", func(t *testing.T) {
		router, wfStore, _ := openWorkflowRouter(t, WorkflowsDeps{})
		wiring := NewWorkflowDaemonWiring(WorkflowDaemonWiringDeps{
			WorkflowStore: wfStore,
			Router:        router,
			SQLStore:      (*SQLStore)(nil),
			Channels:      (*ChannelStore)(nil),
			Files:         (*files.Store)(nil),
		})
		if wiring.Portable == nil {
			t.Fatalf("portable should build with a workflow store")
		}
		if rows, err := wiring.Portable.Agents(ctx); err != nil || rows == nil || len(rows) != 0 {
			t.Fatalf("typed-nil SQLStore agents: %v err=%v", rows, err)
		}
		if _, found, err := wiring.Portable.ChannelName(ctx, "chan-1"); err != nil || found {
			t.Fatalf("typed-nil ChannelStore: found=%v err=%v", found, err)
		}
		if _, found, err := wiring.Portable.Attachment(ctx, "file-1"); err != nil || found {
			t.Fatalf("typed-nil files.Store: found=%v err=%v", found, err)
		}
	})

	t.Run("timezone and has-secret defaults", func(t *testing.T) {
		t.Setenv("TZ", "UTC")
		_, wfStore, _ := openWorkflowRouter(t, WorkflowsDeps{})
		wiring := NewWorkflowDaemonWiring(WorkflowDaemonWiringDeps{WorkflowStore: wfStore})
		if got := wiring.Portable.Timezone(); got != "UTC" {
			t.Fatalf("default timezone from TZ: %q", got)
		}
		custom := NewWorkflowDaemonWiring(WorkflowDaemonWiringDeps{
			WorkflowStore: wfStore,
			Timezone:      func() string { return "Asia/Tokyo" },
			HasSecret:     func(string) bool { return false },
		})
		if got := custom.Portable.Timezone(); got != "Asia/Tokyo" {
			t.Fatalf("custom timezone: %q", got)
		}
		if custom.Portable.HasSecret("Authorization: Bearer abcdefgh12345678") {
			t.Fatalf("custom HasSecret should override the default detector")
		}
	})
}
