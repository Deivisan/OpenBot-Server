package connectors

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

// fakeSlackCall records Slack Web API calls and answers them from a
// script: method -> envelope. It stands in for SlackWebAPI.Call.
type fakeSlackCall struct {
	mu    sync.Mutex
	calls []slackCallRecord
	// answer returns the envelope for a method, or nil for ok:true
	// with a ts.
	answer func(method string, params map[string]any) (map[string]any, error)
}

type slackCallRecord struct {
	method string
	params map[string]any
}

func (f *fakeSlackCall) call(_ context.Context, method string, params map[string]any) (map[string]any, error) {
	f.mu.Lock()
	f.calls = append(f.calls, slackCallRecord{method: method, params: params})
	f.mu.Unlock()
	if f.answer != nil {
		return f.answer(method, params)
	}
	return map[string]any{"ok": true, "ts": "1700000000.000300"}, nil
}

func (f *fakeSlackCall) recorded() []slackCallRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]slackCallRecord, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *fakeSlackCall) callsFor(method string) []slackCallRecord {
	var out []slackCallRecord
	for _, c := range f.recorded() {
		if c.method == method {
			out = append(out, c)
		}
	}
	return out
}

// waitFor polls cond until it is true or the deadline passes.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the expected effect")
}

const (
	testSlackTeamID    = "T123"
	testSlackChannelID = "C1"
	testSlackBotUserID = "Ubot"
	testSlackAppID     = "A123"
)

// newSlackTransportRegistry builds a registry with a connected Slack
// workspace (orchestrator agent-1), a fake turn runner and a fake
// Slack Web API server behind SlackAPI.
func newSlackTransportRegistry(t *testing.T) (*Registry, *slackAPIFixture, *fakeTurnRunner) {
	t.Helper()
	r := NewRegistry()
	f := newSlackAPIFixture(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeSlackJSON(w, http.StatusOK, `{"ok":true,"ts":"1700000000.000300"}`)
	})
	r.SlackAPI = f.api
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
	r.tokens[PlatformSlack] = map[string]string{testSlackTeamID: "xoxb-test"}
	r.slackAppIDs[testSlackTeamID] = testSlackAppID
	turns := &fakeTurnRunner{reply: "the answer", status: "completed"}
	r.TurnRunner = turns.run
	return r, f, turns
}

func strPtr(s string) *string { return &s }

// slackEventsDelivery renders an Events API delivery body from an
// event map.
func slackEventsDelivery(teamID string, event map[string]any) []byte {
	body, _ := json.Marshal(slackEventsBody(teamID, event))
	return body
}

func TestSlackTransportMessageRunsTurnAndReplies(t *testing.T) {
	r, f, turns := newSlackTransportRegistry(t)
	ctx := context.Background()
	event := slackMessageEvent(testSlackChannelID, "U1", "hi")
	event["channel_type"] = "im"
	ans := r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "events", slackEventsDelivery(testSlackTeamID, event)))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(turns.calls) == 1 })
	if turns.calls[0].agentID != "agent-1" || turns.calls[0].text != "hi" {
		t.Fatalf("turn call = %+v, want agent-1/hi", turns.calls[0])
	}
	waitFor(t, func() bool { return len(f.recordedRequests()) >= 4 })
	reqs := f.recordedRequests()
	// Working post (chat.postMessage with a Stop button), then the
	// answer edits it (chat.update), plus the received/done
	// reactions.
	var posts, updates, reacts int
	for _, req := range reqs {
		switch req.path {
		case "/api/chat.postMessage":
			posts++
			if !strings.Contains(req.body, "openbot_stop") {
				t.Errorf("working post body = %q, want a Stop button", req.body)
			}
		case "/api/chat.update":
			updates++
		case "/api/reactions.add":
			reacts++
		}
	}
	if posts != 1 || updates != 1 || reacts != 2 {
		t.Fatalf("requests: posts=%d updates=%d reacts=%d, want 1/1/2", posts, updates, reacts)
	}
}

func TestSlackTransportNoAgent(t *testing.T) {
	r, f, turns := newSlackTransportRegistry(t)
	r.connections[PlatformSlack][testSlackTeamID].OrchestratorAgentID = nil
	event := slackMessageEvent(testSlackChannelID, "U1", "hi")
	event["channel_type"] = "im"
	ans := r.HandleSlackDelivery(context.Background(), ingressSlackDelivery(testSlackTeamID, "events", slackEventsDelivery(testSlackTeamID, event)))
	if ans.Status != 200 {
		t.Fatalf("delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(f.recordedRequests()) == 1 })
	if len(turns.calls) != 0 {
		t.Fatalf("turn calls = %d, want 0 (no agent)", len(turns.calls))
	}
	body := f.recordedRequests()[0].body
	if !strings.Contains(body, "Add+the+Slack+Orchestrator") {
		t.Fatalf("no-agent post body = %q, want the no-agent text", body)
	}
}

func TestSlackTransportDedup(t *testing.T) {
	r, _, turns := newSlackTransportRegistry(t)
	event := slackMessageEvent(testSlackChannelID, "U1", "hi")
	event["channel_type"] = "im"
	delivery := ingressSlackDelivery(testSlackTeamID, "events", slackEventsDelivery(testSlackTeamID, event))
	if ans := r.HandleSlackDelivery(context.Background(), delivery); ans.Status != 200 {
		t.Fatalf("first delivery status = %d, want 200", ans.Status)
	}
	if ans := r.HandleSlackDelivery(context.Background(), delivery); ans.Status != 200 {
		t.Fatalf("second delivery status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(turns.calls) == 1 })
	time.Sleep(50 * time.Millisecond)
	if len(turns.calls) != 1 {
		t.Fatalf("turn calls = %d, want 1 (dedup)", len(turns.calls))
	}
}

func TestSlackTransportWrongApp(t *testing.T) {
	r, _, _ := newSlackTransportRegistry(t)
	body := slackEventsBody(testSlackTeamID, slackMessageEvent(testSlackChannelID, "U1", "hi"))
	body["api_app_id"] = "A999"
	raw, _ := json.Marshal(body)
	ans := r.HandleSlackDelivery(context.Background(), ingressSlackDelivery(testSlackTeamID, "events", raw))
	if ans.Status != 404 {
		t.Fatalf("wrong-app status = %d, want 404", ans.Status)
	}
}

func TestSlackTransportTokensRevoked(t *testing.T) {
	r, _, _ := newSlackTransportRegistry(t)
	event := slackMessageEvent(testSlackChannelID, "U1", "hi")
	event["type"] = "tokens_revoked"
	ans := r.HandleSlackDelivery(context.Background(), ingressSlackDelivery(testSlackTeamID, "events", slackEventsDelivery(testSlackTeamID, event)))
	if ans.Status != 200 {
		t.Fatalf("tokens_revoked status = %d, want 200", ans.Status)
	}
	if got := r.connections[PlatformSlack][testSlackTeamID].State; got != "invalid_token" {
		t.Fatalf("connection state = %q, want invalid_token", got)
	}
}

func TestSlackTransportApprovalTap(t *testing.T) {
	r, f, _ := newSlackTransportRegistry(t)
	ctx := context.Background()
	// Register an approval card the Slack way: the shared registry,
	// the Slack platform, a channel to edit.
	req := &acp.PendingRequest{ID: json.RawMessage("7"), AgentID: "agent-1"}
	r.mu.Lock()
	_, accept, _, err := r.registerPendingApproval(req, testSlackTeamID, "", testSlackChannelID, "U1", PlatformSlack, "OpenBot asks for approval to continue.\n**Run a command**")
	r.mu.Unlock()
	if err != nil {
		t.Fatalf("registerPendingApproval: %v", err)
	}
	var responderCalls []string
	r.ApprovalResponder = func(_ context.Context, requestID json.RawMessage, decision string) error {
		responderCalls = append(responderCalls, decision)
		return nil
	}
	payload := map[string]any{
		"type":       "block_actions",
		"team":       map[string]any{"id": testSlackTeamID},
		"user":       map[string]any{"id": "U1"},
		"channel":    map[string]any{"id": testSlackChannelID},
		"message":    map[string]any{"ts": "1700000000.000200"},
		"actions":    []any{map[string]any{"action_id": "openbot_accept", "value": accept}},
		"api_app_id": testSlackAppID,
	}
	rawPayload, _ := json.Marshal(payload)
	form := url.Values{"payload": []string{string(rawPayload)}}.Encode()
	ans := r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "interactivity", []byte(form)))
	if ans.Status != 200 {
		t.Fatalf("interactivity status = %d, want 200", ans.Status)
	}
	if len(responderCalls) != 1 || responderCalls[0] != "accept" {
		t.Fatalf("responder calls = %v, want [accept]", responderCalls)
	}
	// The card edit runs in a goroutine: the answer carries the
	// outcome.
	waitFor(t, func() bool {
		for _, req := range f.recordedRequests() {
			if req.path == "/api/chat.update" && strings.Contains(req.body, "Approved+by") {
				return true
			}
		}
		return false
	})
}

func TestSlackTransportStopTap(t *testing.T) {
	r, _, _ := newSlackTransportRegistry(t)
	ctx := context.Background()
	r.mu.Lock()
	token, _, err := r.slackRegisterStop("agent-1", "", testSlackTeamID, testSlackChannelID, "U1")
	r.mu.Unlock()
	if err != nil {
		t.Fatalf("slackRegisterStop: %v", err)
	}
	var interrupts []string
	r.TurnInterrupt = func(_ context.Context, agentID string) bool {
		interrupts = append(interrupts, agentID)
		return true
	}
	payload := map[string]any{
		"type":       "block_actions",
		"team":       map[string]any{"id": testSlackTeamID},
		"user":       map[string]any{"id": "U1"},
		"channel":    map[string]any{"id": testSlackChannelID},
		"message":    map[string]any{"ts": "1700000000.000200"},
		"actions":    []any{map[string]any{"action_id": "openbot_stop", "value": token}},
		"api_app_id": testSlackAppID,
	}
	rawPayload, _ := json.Marshal(payload)
	form := url.Values{"payload": []string{string(rawPayload)}}.Encode()
	ans := r.HandleSlackDelivery(ctx, ingressSlackDelivery(testSlackTeamID, "interactivity", []byte(form)))
	if ans.Status != 200 {
		t.Fatalf("interactivity status = %d, want 200", ans.Status)
	}
	waitFor(t, func() bool { return len(interrupts) == 1 })
	if interrupts[0] != "agent-1" {
		t.Fatalf("interrupts = %v, want [agent-1]", interrupts)
	}
}

func TestSlackDriverPostAnswerEditsWorking(t *testing.T) {
	fake := &fakeSlackCall{}
	driver := NewSlackDriver(testSlackTeamID, "Acme", testSlackBotUserID, "", testSlackAppID, fake.call, nil)
	id, err := driver.PostAnswer(context.Background(), testSlackChannelID, "", "the **answer**", "1700000000.000100")
	if err != nil {
		t.Fatalf("PostAnswer: %v", err)
	}
	if id != "1700000000.000100" {
		t.Fatalf("PostAnswer id = %q, want the working post ts", id)
	}
	updates := fake.callsFor("chat.update")
	if len(updates) != 1 {
		t.Fatalf("chat.update calls = %d, want 1", len(updates))
	}
	if text, _ := updates[0].params["text"].(string); text != "the *answer*" {
		t.Fatalf("edited text = %q, want mrkdwn", text)
	}
	if blocks, _ := updates[0].params["blocks"].([]any); len(blocks) != 0 {
		t.Fatalf("edited blocks = %v, want empty (buttons cleared)", blocks)
	}
}

func TestSlackDriverPostAnswerEditFailurePostsFresh(t *testing.T) {
	fake := &fakeSlackCall{
		answer: func(method string, params map[string]any) (map[string]any, error) {
			if method == "chat.update" {
				return nil, &SlackAPIError{Method: "chat.update", Code: "message_not_found"}
			}
			return map[string]any{"ok": true, "ts": "1700000000.000400"}, nil
		},
	}
	driver := NewSlackDriver(testSlackTeamID, "Acme", testSlackBotUserID, "", testSlackAppID, fake.call, nil)
	id, err := driver.PostAnswer(context.Background(), testSlackChannelID, "", "hello", "1700000000.000100")
	if err != nil {
		t.Fatalf("PostAnswer: %v", err)
	}
	if id != "1700000000.000400" {
		t.Fatalf("PostAnswer id = %q, want the fresh post ts", id)
	}
	if len(fake.callsFor("chat.delete")) != 1 || len(fake.callsFor("chat.postMessage")) != 1 {
		t.Fatalf("calls = %+v, want one delete + one fresh post", fake.recorded())
	}
}

func TestSlackDriverReactSwallowsAlreadyReacted(t *testing.T) {
	fake := &fakeSlackCall{
		answer: func(method string, params map[string]any) (map[string]any, error) {
			return nil, &SlackAPIError{Method: "reactions.add", Code: "already_reacted"}
		},
	}
	driver := NewSlackDriver(testSlackTeamID, "Acme", testSlackBotUserID, "", testSlackAppID, fake.call, nil)
	if err := driver.React(context.Background(), testSlackChannelID, "1700000000.000100", "received", true); err != nil {
		t.Fatalf("React already_reacted = %v, want nil", err)
	}
}

// ingressSlackDelivery builds an ingress SlackDelivery for tests.
func ingressSlackDelivery(teamID, kind string, body []byte) ingress.SlackDelivery {
	return ingress.SlackDelivery{TeamID: teamID, Kind: kind, Body: body}
}
