package e2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/daemon"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

func bulkItos(n int) string {
	if n < 10 {
		return "0" + string(rune('0'+n))
	}
	return string(rune('0'+n/10)) + string(rune('0'+n%10))
}

// TestRemoteDaemonPlanStreamingSyncPeer is the sync-subscribed
// counterpart of TestRemoteDaemonPlanStreaming (bug B8): a peer that
// claims sync-v1 and conversation-pagination (the mobile app) must
// see the checklist both as sync-log diff upserts (Bun journal) and
// as direct conversation-page applies mid-turn, flipping step by
// step with no conversation-invalidated in between. The page path
// bypasses the mobile client's sync-read/loadLatest path.
func TestRemoteDaemonPlanStreamingSyncPeer(t *testing.T) {
	skipIfNoUDP(t)
	t.Setenv("OPENBOT_OPENCODE_PATH", os.Args[0])
	t.Setenv(stubEnv, "1")
	t.Setenv(stubModeEnv, "plan")
	releasePlan := filepath.Join(t.TempDir(), "finish-plan")
	t.Setenv(stubPlanReleaseEnv, releasePlan)
	t.Cleanup(func() { _ = os.WriteFile(releasePlan, nil, 0600) })

	userData := t.TempDir()
	db, err := store.Open(userData)
	if err != nil {
		t.Fatal(err)
	}
	seedE2E(t, db)
	// Bulk history so the sync subscribe window is partial
	// (complete=false on the client, like the device thread).
	for i := 0; i < 60; i++ {
		minutes := 1 + i
		created := "2026-12-07T00:" + bulkItos(minutes/60) + ":" + bulkItos(minutes%60) + ".000Z"
		turn := "bulk-turn-" + bulkItos(i)
		id := "bulk-" + bulkItos(i)
		if _, err := db.Exec(t.Context(), `INSERT INTO projection_thread_messages
			(message_id, thread_id, turn_id, author, status, created_at, ordinal, group_start, group_first, group_id, turn_rank, message_json, item_type)
			VALUES (?, 'openbot-thread-agent-sim', ?, 'assistant', 'completed', ?, ?, ?, 1, ?, 3, ?, NULL)`,
			id, turn, created, 10+i, created, "turn:"+turn,
			`{"id":"`+id+`","author":"assistant","text":"bulk message `+bulkItos(i)+`","createdAt":"`+created+`","status":"completed","turnId":"`+turn+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	// Install the Bun v71 sync journal (the device DB shape) so the
	// hub takes the diff path instead of window resets.
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS sync_message_changes (
			sequence INTEGER PRIMARY KEY AUTOINCREMENT,
			scope TEXT NOT NULL CHECK(scope IN ('thread', 'channel')),
			owner_id TEXT NOT NULL,
			message_id TEXT NOT NULL,
			deleted INTEGER NOT NULL CHECK(deleted IN (0, 1)),
			UNIQUE(scope, owner_id, message_id))`,
		`CREATE INDEX IF NOT EXISTS sync_message_changes_owner ON sync_message_changes(scope, owner_id, sequence)`,
		`CREATE TRIGGER IF NOT EXISTS sync_thread_message_insert AFTER INSERT ON projection_thread_messages BEGIN
			DELETE FROM sync_message_changes WHERE scope = 'thread' AND owner_id = new.thread_id AND message_id = new.message_id;
			INSERT INTO sync_message_changes (scope, owner_id, message_id, deleted) VALUES ('thread', new.thread_id, new.message_id, 0);
		END`,
		`CREATE TRIGGER IF NOT EXISTS sync_thread_message_update AFTER UPDATE ON projection_thread_messages
			WHEN (old.thread_id, old.message_id, old.turn_id, old.author, old.status, old.item_type, old.created_at, old.ordinal, old.message_json, old.group_start, old.group_first, old.group_id, old.turn_rank) IS NOT (new.thread_id, new.message_id, new.turn_id, new.author, new.status, new.item_type, new.created_at, new.ordinal, new.message_json, new.group_start, new.group_first, new.group_id, new.turn_rank) BEGIN
			DELETE FROM sync_message_changes WHERE scope = 'thread' AND owner_id = old.thread_id AND message_id = old.message_id;
			DELETE FROM sync_message_changes WHERE scope = 'thread' AND owner_id = new.thread_id AND message_id = new.message_id;
			INSERT INTO sync_message_changes (scope, owner_id, message_id, deleted)
				SELECT 'thread', old.thread_id, old.message_id, 1
				WHERE old.thread_id IS NOT new.thread_id OR old.message_id IS NOT new.message_id;
			INSERT INTO sync_message_changes (scope, owner_id, message_id, deleted) VALUES ('thread', new.thread_id, new.message_id, 0);
		END`,
		`CREATE TRIGGER IF NOT EXISTS sync_thread_message_delete AFTER DELETE ON projection_thread_messages BEGIN
			DELETE FROM sync_message_changes WHERE scope = 'thread' AND owner_id = old.thread_id AND message_id = old.message_id;
			INSERT INTO sync_message_changes (scope, owner_id, message_id, deleted) VALUES ('thread', old.thread_id, old.message_id, 1);
		END`,
	} {
		if _, err := db.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("install sync journal: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	hostID := "host-" + randHex(8)
	signal, err := NewFakeSignal(hostID)
	if err != nil {
		t.Fatal(err)
	}
	signal.Start()
	defer signal.Close()
	account := newRemoteTestAccount(t, signal, hostID)
	d, err := daemon.New(daemon.Config{UserData: userData, WorkDir: t.TempDir(), Account: account, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	waitRemoteOnline(t, planRemoteStatus(d.RemoteStatus), 15*time.Second)
	ticket, err := signal.ClientTicket()
	if err != nil {
		t.Fatal(err)
	}
	phone := NewPhone(t, PhoneConfig{
		HostID: hostID, HostName: "SimHost", HostPubPEM: account.HostPublicKeyPEM(), SessionID: signal.SessionID(),
		Ticket: ticket, SignalURL: signal.WSURL(), Seed: signal.ClientSeed(),
	})
	defer phone.Close()
	for _, step := range []func() error{phone.ConnectSignal, phone.Offer, phone.WaitChannelsOpen, phone.Auth} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}

	caps := []string{"sync-v1", teamapi.ConversationPaginationCapability, teamapi.AgentRuntimeSnapshotsCapability,
		teamapi.AgentExtPlanStepsCapability, "agent-plan-card-v1"}
	// Track the claims on the peer via a benign RPC carrying them.
	req := webrtc.RPCRequest{Version: 2, Type: "request", RequestID: "pre-caps", Operation: "http.request",
		Payload: webrtc.RPCPayload{Method: "GET", Path: "/v1/agents/agent-sim/conversation-page", Capabilities: caps}}
	if err := phone.sendOn(webrtc.ChannelRPC, req); err != nil {
		t.Fatal(err)
	}
	if _, err := phone.waitRPCFrame(func(f map[string]any) bool {
		return f["type"] == "response" && f["requestId"] == "pre-caps"
	}, 30*time.Second); err != nil {
		t.Fatal(err)
	}

	control := func(c map[string]any) {
		if err := phone.sendOn(webrtc.ChannelEvents, map[string]any{
			"version": 2, "type": "event-control", "control": c,
		}); err != nil {
			t.Fatal(err)
		}
	}
	control(map[string]any{"type": "sync-subscribe", "collection": teamapi.SyncConversationMetaName("agent-sim"), "have": []any{}})
	control(map[string]any{"type": "sync-log-subscribe", "log": teamapi.SyncAgentMessagesLogName("agent-sim"), "limit": 50})

	// Observed mid-turn evidence, in wire order.
	var (
		planPages          []string // step tuples from conversation-page events
		planPageIDs        []string
		planCreated        []string
		planRevisions      []uint64
		planSyncDiffs      int
		planTurnID         string
		planProgress       []teamapi.AgentEventsPlanStepEntry
		nextSequence       int
		sawLogReset        bool
		agentRosterPreview string
	)
	pagesAtFirstInvalidated := -1
	completed := false

	collect := func(dur time.Duration, done func() bool) {
		deadline := time.Now().Add(dur)
		for time.Now().Before(deadline) && !done() {
			in, ok := phone.recv(time.Until(deadline))
			if !ok {
				break
			}
			value, isStr := in.data.(string)
			if !isStr || in.kind != webrtc.ChannelEvents {
				continue
			}
			var frame struct {
				Type         string          `json:"type"`
				Sequence     int             `json:"sequence"`
				NextSequence int             `json:"nextSequence"`
				Payload      json.RawMessage `json:"payload"`
			}
			if err := json.Unmarshal([]byte(value), &frame); err != nil {
				t.Fatal(err)
			}
			switch frame.Type {
			case "event-reset":
				if nextSequence != 0 || frame.NextSequence <= 0 {
					t.Fatalf("unexpected event reset: next %d, expected %d", frame.NextSequence, nextSequence)
				}
				nextSequence = frame.NextSequence
				continue
			case "event":
				if nextSequence == 0 || frame.Sequence != nextSequence {
					t.Fatalf("event stream gap: expected %d, got %d", nextSequence, frame.Sequence)
				}
				nextSequence++
			default:
				t.Fatalf("unexpected events frame: %q", frame.Type)
			}
			var probe struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(frame.Payload, &probe); err != nil {
				continue
			}
			switch probe.Type {
			case "sync-log-changes":
				var f struct {
					Reset bool `json:"reset"`
					Rows  []struct {
						Key   string `json:"key"`
						Value struct {
							ItemType string `json:"itemType"`
						} `json:"value"`
					} `json:"rows"`
				}
				if err := json.Unmarshal(frame.Payload, &f); err != nil {
					t.Fatal(err)
				}
				sawLogReset = sawLogReset || f.Reset
				for _, r := range f.Rows {
					if r.Value.ItemType == "plan" && !f.Reset {
						planSyncDiffs++
					}
				}
			case "conversation-page":
				var f struct {
					Page struct {
						ActiveTurnID string                        `json:"activeTurnId"`
						Revision     uint64                        `json:"revision"`
						Messages     []teamapi.ConversationMessage `json:"messages"`
					} `json:"page"`
				}
				if err := json.Unmarshal(frame.Payload, &f); err != nil {
					t.Fatal(err)
				}
				i := slices.IndexFunc(f.Page.Messages, func(m teamapi.ConversationMessage) bool { return m.ItemType == "plan" })
				if i < 0 {
					continue
				}
				m := f.Page.Messages[i]
				if f.Page.ActiveTurnID == "" || m.TurnID == nil || *m.TurnID != f.Page.ActiveTurnID ||
					m.Status != "streaming" || (planTurnID != "" && f.Page.ActiveTurnID != planTurnID) {
					t.Fatalf("plan page does not belong to the active turn: status=%q active=%q", m.Status, f.Page.ActiveTurnID)
				}
				planTurnID = f.Page.ActiveTurnID
				tuple := ""
				if m.Plan != nil {
					parts := make([]string, len(m.Plan.Steps))
					for j, s := range m.Plan.Steps {
						parts[j] = s.Status
					}
					tuple = strings.Join(parts, "/")
				}
				planPages = append(planPages, tuple)
				planPageIDs = append(planPageIDs, m.ID)
				planCreated = append(planCreated, m.CreatedAt)
				planRevisions = append(planRevisions, f.Page.Revision)
			case "agents-changed":
				var f struct {
					Agents []struct {
						ID      string `json:"id"`
						Preview string `json:"preview"`
					} `json:"agents"`
				}
				if err := json.Unmarshal(frame.Payload, &f); err != nil {
					t.Fatal(err)
				}
				for _, agent := range f.Agents {
					if agent.ID == "agent-sim" {
						agentRosterPreview = agent.Preview
					}
				}
				if completed {
					t.Fatal("agents-changed arrived after turn-completed")
				}
			case "runtime-snapshot":
				var f struct {
					Snapshot struct {
						PlanSteps []teamapi.AgentEventsPlanStepEntry `json:"planSteps"`
					} `json:"snapshot"`
				}
				if err := json.Unmarshal(frame.Payload, &f); err != nil {
					t.Fatal(err)
				}
				planProgress = append(planProgress, f.Snapshot.PlanSteps...)
			case "conversation-invalidated":
				if pagesAtFirstInvalidated < 0 {
					pagesAtFirstInvalidated = len(planPages)
				}
			case "turn-completed":
				completed = true
			}
		}
	}

	collect(10*time.Second, func() bool { return sawLogReset })
	if !sawLogReset {
		t.Fatal("did not receive the initial sync log window")
	}

	request := webrtc.RPCRequest{Version: 2, Type: "request", RequestID: "plan-send", Operation: "http.request",
		Payload: webrtc.RPCPayload{Method: "POST", Path: "/v1/agents/agent-sim/messages",
			Body:         json.RawMessage(`{"text":"PLAN-OK"}`),
			Capabilities: caps}}
	if err := phone.sendOn(webrtc.ChannelRPC, request); err != nil {
		t.Fatal(err)
	}
	ack, err := phone.waitRPCFrame(func(f map[string]any) bool {
		return f["type"] == "response" && f["requestId"] == request.RequestID
	}, 5*time.Second)
	if err != nil {
		t.Fatalf("send receipt must arrive before the agent finishes: %v", err)
	}
	ackResult, _ := ack["result"].(map[string]any)
	ackBody, _ := ackResult["body"].(map[string]any)
	messageID, _ := ackBody["messageId"].(string)
	entries, _ := ackBody["deliveries"].([]any)
	if ackResult["status"] != float64(202) || messageID == "" || len(entries) != 1 {
		t.Fatalf("expected 202 with a message receipt, got %v", ack)
	}
	entry, _ := entries[0].(map[string]any)
	if entry["status"] != "running" {
		t.Fatalf("receipt did not describe a live delivery: %v", entry)
	}
	collect(10*time.Second, func() bool { return len(planPages) >= 3 || completed })
	if completed || len(planPages) < 3 || planTurnID != messageID {
		t.Fatalf("expected live plan pages for receipt %q, got turn=%q pages=%v completed=%v",
			messageID, planTurnID, planPages, completed)
	}
	if err := os.WriteFile(releasePlan, nil, 0600); err != nil {
		t.Fatal(err)
	}
	collect(25*time.Second, func() bool { return completed })

	if !completed {
		t.Fatal("turn never completed")
	}
	if planSyncDiffs == 0 {
		t.Fatal("no sync-log diff frame carried the plan row mid-turn")
	}
	// The page path: at least the three stub states, in order, on
	// one stable plan identity with strictly increasing revisions.
	want := []string{"pending/pending", "inProgress/pending", "completed/inProgress"}
	at := -1
	for _, w := range want {
		next := slices.Index(planPages[at+1:], w)
		if next < 0 {
			t.Fatalf("plan pages %v missing %q in order", planPages, w)
		}
		at += next + 1
	}
	if !slices.Contains(planProgress, teamapi.AgentEventsPlanStepEntry{BotID: "agent-sim", TurnID: planTurnID, Current: 1, Total: 2}) {
		t.Fatalf("no live runtime plan progress for turn %q: %v", planTurnID, planProgress)
	}
	for i := 1; i < len(planPageIDs); i++ {
		if planPageIDs[i] != planPageIDs[0] || planCreated[i] != planCreated[0] {
			t.Fatalf("plan identity changed mid-turn: %v %v", planPageIDs, planCreated)
		}
		if planRevisions[i] <= planRevisions[i-1] {
			t.Fatalf("plan page revisions not increasing: %v", planRevisions)
		}
	}
	// No invalidation may arrive before the last mid-turn plan
	// page: the card must flip live without a reload cycle (the
	// completion invalidation, after the final page, is fine).
	if pagesAtFirstInvalidated >= 0 && pagesAtFirstInvalidated < len(planPages) {
		t.Fatalf("conversation-invalidated after plan page %d of %d (mid-turn reload)",
			pagesAtFirstInvalidated, len(planPages))
	}

	// Terminal RPC page: same plan, completed, no active turn.
	body, err := phone.RPCBody("plan-final", "GET", "/v1/agents/agent-sim/conversation-page", nil)
	if err != nil {
		t.Fatal(err)
	}
	var final struct {
		Active   *string                       `json:"activeTurnId"`
		Messages []teamapi.ConversationMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &final); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(agentRosterPreview) == "" {
		t.Fatal("no agents-changed preview before completion")
	}
	agentsBody, err := phone.RPCBody("plan-agents", "GET", "/v1/agents", nil)
	if err != nil {
		t.Fatal(err)
	}
	var agents []struct {
		ID      string `json:"id"`
		Preview string `json:"preview"`
	}
	if err := json.Unmarshal(agentsBody, &agents); err != nil {
		t.Fatal(err)
	}
	if len(agents) == 0 || agents[0].ID != "agent-sim" || agents[0].Preview != agentRosterPreview {
		t.Fatalf("agent roster preview after the turn: %+v (event %q)", agents, agentRosterPreview)
	}
	i := slices.IndexFunc(final.Messages, func(m teamapi.ConversationMessage) bool { return m.ID == planPageIDs[0] })
	if final.Active != nil || i < 0 || final.Messages[i].Status != "completed" || final.Messages[i].CreatedAt != planCreated[0] {
		t.Fatalf("terminal page did not finalize the same plan: %+v", final)
	}
}
