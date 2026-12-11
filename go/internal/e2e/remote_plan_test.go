package e2e

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/daemon"
	"github.com/Deivisan/OpenBot-Server/go/internal/remote"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

type planRemoteStatus func() remote.Status

func (f planRemoteStatus) Status() remote.Status { return f() }

func TestRemoteDaemonPlanStreaming(t *testing.T) {
	skipIfNoUDP(t)
	t.Setenv("OPENBOT_OPENCODE_PATH", os.Args[0])
	t.Setenv(stubEnv, "1")
	t.Setenv(stubModeEnv, "plan")

	userData := t.TempDir()
	db, err := store.Open(userData)
	if err != nil {
		t.Fatal(err)
	}
	seedE2E(t, db)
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

	// A page-based client claims plan progress, while using the
	// paginated Team API for the full chat and no sync subscription.
	request := webrtc.RPCRequest{Version: 2, Type: "request", RequestID: "plan-send", Operation: "http.request",
		Payload: webrtc.RPCPayload{Method: "POST", Path: "/v1/agents/agent-sim/messages",
			Body:         json.RawMessage(`{"text":"PLAN-OK"}`),
			Capabilities: []string{teamapi.ConversationPaginationCapability, teamapi.AgentRuntimeSnapshotsCapability, teamapi.AgentExtPlanStepsCapability}}}
	if err := phone.sendOn(webrtc.ChannelRPC, request); err != nil {
		t.Fatal(err)
	}
	var got []string
	var planID, createdAt string
	var revision uint64
	haveStep := false
	completed := false
	deadline := time.Now().Add(15 * time.Second)
	for !completed && time.Now().Before(deadline) {
		in, ok := phone.recv(time.Until(deadline))
		if !ok {
			break
		}
		value, ok := in.data.(string)
		if !ok || in.kind != webrtc.ChannelEvents {
			continue
		}
		var frame struct {
			Payload struct {
				Type string `json:"type"`
				Page struct {
					Active   string                        `json:"activeTurnId"`
					Revision uint64                        `json:"revision"`
					Messages []teamapi.ConversationMessage `json:"messages"`
				} `json:"page"`
				Snapshot struct {
					PlanSteps []struct {
						BotID   string `json:"botId"`
						Current int    `json:"current"`
						Total   int    `json:"total"`
					} `json:"planSteps"`
				} `json:"snapshot"`
			} `json:"payload"`
		}
		if err := json.Unmarshal([]byte(value), &frame); err != nil {
			t.Fatal(err)
		}
		ev := frame.Payload
		switch ev.Type {
		case "runtime-snapshot":
			for _, step := range ev.Snapshot.PlanSteps {
				haveStep = haveStep || step.BotID == "agent-sim" && step.Current == 1 && step.Total == 2
			}
		case "conversation-page":
			i := slices.IndexFunc(ev.Page.Messages, func(m teamapi.ConversationMessage) bool { return m.ItemType == "plan" })
			if i < 0 {
				t.Fatal("plan update page missing the plan")
			}
			m := ev.Page.Messages[i]
			if m.Plan == nil || len(m.Plan.Steps) != 2 || m.TurnID == nil || *m.TurnID != ev.Page.Active ||
				m.Status != "streaming" || ev.Page.Revision <= revision {
				t.Fatalf("bad live plan: message=%+v active=%q revision=%d after %d", m, ev.Page.Active, ev.Page.Revision, revision)
			}
			if planID != "" && (planID != m.ID || createdAt != m.CreatedAt) {
				t.Fatalf("live update replaced the plan identity: %q/%q", m.ID, m.CreatedAt)
			}
			planID, createdAt, revision = m.ID, m.CreatedAt, ev.Page.Revision
			got = append(got, m.Plan.Steps[0].Status+"/"+m.Plan.Steps[1].Status)
		case "conversation-invalidated":
			// Completion retains its established invalidation. There
			// must have been three applied pages before any invalidation.
			if len(got) != 3 {
				t.Fatalf("mid-turn invalidation after progress %v", got)
			}
		case "turn-completed":
			completed = true
		}
	}
	want := []string{"pending/pending", "inProgress/pending", "completed/inProgress"}
	if !completed || !haveStep || !reflect.DeepEqual(got, want) {
		t.Fatalf("progress %v, want %v, runtime step=%v complete=%v", got, want, haveStep, completed)
	}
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
	i := slices.IndexFunc(final.Messages, func(m teamapi.ConversationMessage) bool { return m.ID == planID })
	if final.Active != nil || i < 0 || final.Messages[i].Status != "completed" || final.Messages[i].CreatedAt != createdAt {
		t.Fatalf("terminal page did not finalize the same plan: %+v", final)
	}
}
