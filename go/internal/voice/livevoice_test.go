package voice

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRelay records Ask/Summarize calls and returns canned replies.
type fakeRelay struct {
	mu        sync.Mutex
	asks      []fakeAsk
	askReply  string
	askErr    error
	summaries []string
	summary   string
}

type fakeAsk struct {
	agentID string
	request string
	heard   []HeardLine
}

func (f *fakeRelay) Ask(ctx context.Context, agentID, request string, heard []HeardLine) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asks = append(f.asks, fakeAsk{agentID, request, heard})
	return f.askReply, f.askErr
}

func (f *fakeRelay) Summarize(ctx context.Context, agentID, prompt string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.summaries = append(f.summaries, prompt)
	return f.summary, nil
}

// eventCollector gathers emitted events.
type eventCollector struct {
	mu     sync.Mutex
	events []Event
}

func (c *eventCollector) emit(ev Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
}

func (c *eventCollector) list() []Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Event(nil), c.events...)
}

func (c *eventCollector) waitFor(t *testing.T, n int) []Event {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := c.list(); len(got) >= n {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d events, got %d: %+v", n, len(c.list()), c.list())
	return nil
}

func startReq() StartRequest {
	return StartRequest{AgentID: "agent-1", AgentName: "Test Agent", SDP: "v=0\r\noffer-sdp", Voice: "juniper"}
}

func TestLiveVoiceStartStop(t *testing.T) {
	events := &eventCollector{}
	relay := &fakeRelay{askReply: "resposta do agente"}
	lv, capPath := newStubLiveVoice(t, "ok", LiveVoiceOptions{Relay: relay, Emit: events.emit})

	session, err := lv.Start(context.Background(), startReq())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if session.SDP != "v=0\r\nanswer-sdp" {
		t.Fatalf("answer SDP = %q", session.SDP)
	}
	if session.SessionID == "" {
		t.Fatal("empty session id")
	}

	// Transcript delta + done arrive as events.
	got := events.waitFor(t, 2)
	if got[0].Kind != "transcript" || got[0].Role != "user" || got[0].Text != "olá" || got[0].Final {
		t.Fatalf("delta event = %+v", got[0])
	}
	if got[1].Kind != "transcript" || got[1].Role != "user" || got[1].Text != "olá, tudo bem?" || !got[1].Final {
		t.Fatalf("done event = %+v", got[1])
	}
	if got[0].SessionID != session.SessionID || got[1].SessionID != session.SessionID {
		t.Fatalf("event session ids = %q, %q; want %q", got[0].SessionID, got[1].SessionID, session.SessionID)
	}

	// The ask_agent tool call is answered with the relay reply.
	if !waitStubCapture(t, capPath, func(m map[string]any) bool {
		if m["id"] != "srv-1" {
			return false
		}
		res, _ := m["result"].(map[string]any)
		if res == nil || res["success"] != true {
			return false
		}
		items, _ := res["contentItems"].([]any)
		if len(items) != 1 {
			return false
		}
		item, _ := items[0].(map[string]any)
		return item["text"] == "resposta do agente"
	}) {
		t.Fatalf("ask_agent response not captured: %+v", readStubCapture(t, capPath))
	}
	relay.mu.Lock()
	if len(relay.asks) != 1 || relay.asks[0].request != "olá, tudo bem?" || relay.asks[0].agentID != "agent-1" {
		t.Fatalf("relay asks = %+v", relay.asks)
	}
	relay.mu.Unlock()

	// The thread/start params carry the toolless relay shape.
	if !waitStubCapture(t, capPath, func(m map[string]any) bool {
		if m["method"] != "thread/start" {
			return false
		}
		params, _ := m["params"].(map[string]any)
		if params == nil {
			return false
		}
		if params["ephemeral"] != true || params["sandbox"] != "read-only" || params["approvalPolicy"] != "never" {
			return false
		}
		if params["persistSession"] != false {
			return false
		}
		instr, _ := params["baseInstructions"].(string)
		if !strings.Contains(instr, "You relay requests") {
			return false
		}
		tools, _ := params["dynamicTools"].([]any)
		return len(tools) == 1
	}) {
		t.Fatalf("thread/start shape not captured: %+v", readStubCapture(t, capPath))
	}

	// The realtime/start params carry the phone offer.
	if !waitStubCapture(t, capPath, func(m map[string]any) bool {
		if m["method"] != "thread/realtime/start" {
			return false
		}
		params, _ := m["params"].(map[string]any)
		if params == nil {
			return false
		}
		if params["outputModality"] != "audio" || params["version"] != "v3" {
			return false
		}
		if params["delegationAckFiller"] != false || params["includeStartupContext"] != false {
			return false
		}
		transport, _ := params["transport"].(map[string]any)
		return transport != nil && transport["type"] == "webrtc" && transport["sdp"] == "v=0\r\noffer-sdp"
	}) {
		t.Fatalf("thread/realtime/start shape not captured: %+v", readStubCapture(t, capPath))
	}

	// AppendSpeech forwards to the session.
	if err := lv.AppendSpeech(context.Background(), session.SessionID, "fala do agente"); err != nil {
		t.Fatalf("AppendSpeech: %v", err)
	}
	if !waitStubCapture(t, capPath, func(m map[string]any) bool {
		if m["method"] != "thread/realtime/appendSpeech" {
			return false
		}
		params, _ := m["params"].(map[string]any)
		return params != nil && params["text"] == "fala do agente" && params["threadId"] == "th-1"
	}) {
		t.Fatalf("appendSpeech not captured: %+v", readStubCapture(t, capPath))
	}

	// Stop ends the session; a second stop is 404.
	if err := lv.Stop(context.Background(), session.SessionID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !waitStubCapture(t, capPath, func(m map[string]any) bool {
		return m["method"] == "thread/realtime/stop"
	}) {
		t.Fatalf("realtime/stop not captured: %+v", readStubCapture(t, capPath))
	}
	if err := lv.Stop(context.Background(), session.SessionID); err == nil {
		t.Fatal("second Stop succeeded, want not-found")
	} else if e, ok := err.(*Error); !ok || e.Code != "live-voice-not-found" || e.Status != 404 {
		t.Fatalf("second Stop err = %v", err)
	}
	if err := lv.AppendSpeech(context.Background(), session.SessionID, "x"); err == nil {
		t.Fatal("AppendSpeech after stop succeeded, want not-found")
	}

	// The ended event fires once with a null error.
	got = events.waitFor(t, 3)
	if got[2].Kind != "ended" || got[2].SessionID != session.SessionID || got[2].Error != nil {
		t.Fatalf("ended event = %+v", got[2])
	}
}

func TestLiveVoiceStartValidation(t *testing.T) {
	called := false
	lv := NewLiveVoice(LiveVoiceOptions{
		NewClient: func() (CodexClient, error) {
			called = true
			return nil, nil
		},
	})
	cases := []StartRequest{
		{AgentID: "", SDP: "v=0"},
		{AgentID: "a", SDP: ""},
		{AgentID: "a", SDP: strings.Repeat("x", liveVoiceSDPLimit+1)},
		{AgentID: "a", SDP: "v=0", Voice: "not-a-voice"},
	}
	for i, req := range cases {
		if _, err := lv.Start(context.Background(), req); err == nil {
			t.Fatalf("case %d: Start succeeded, want invalid_request", i)
		} else if e, ok := err.(*Error); !ok || e.Code != "invalid_request" || e.Status != 400 {
			t.Fatalf("case %d: err = %v", i, err)
		}
	}
	if called {
		t.Fatal("validation failure still spawned a client")
	}
}

func TestLiveVoiceStartTimeout(t *testing.T) {
	lv, _ := newStubLiveVoice(t, "no-sdp", LiveVoiceOptions{AnswerTimeout: 300 * time.Millisecond})
	_, err := lv.Start(context.Background(), startReq())
	if err == nil {
		t.Fatal("Start succeeded without SDP, want timed-out")
	}
	e, ok := err.(*Error)
	if !ok || e.Code != "live-voice-timed-out" {
		t.Fatalf("err = %v", err)
	}
}

func TestLiveVoiceQuotaError(t *testing.T) {
	events := &eventCollector{}
	lv, _ := newStubLiveVoice(t, "quota", LiveVoiceOptions{Emit: events.emit})
	_, err := lv.Start(context.Background(), startReq())
	if err == nil {
		t.Fatal("Start succeeded on quota error, want quota-exceeded")
	}
	e, ok := err.(*Error)
	if !ok || e.Code != "quota-exceeded" || e.Status != 429 {
		t.Fatalf("err = %v", err)
	}
}

func TestLiveVoiceReady(t *testing.T) {
	lv, _ := newStubLiveVoice(t, "ok", LiveVoiceOptions{})
	account, err := lv.Ready(context.Background())
	if err != nil {
		t.Fatalf("Ready: %v", err)
	}
	if account.Type != AccountChatGPT {
		t.Fatalf("account type = %q", account.Type)
	}
	if account.Email == nil || *account.Email != "deivi@example.com" {
		t.Fatalf("account email = %v", account.Email)
	}

	for _, mode := range []string{"apikey", "noaccount"} {
		lv, _ := newStubLiveVoice(t, mode, LiveVoiceOptions{})
		if _, err := lv.Ready(context.Background()); err == nil {
			t.Fatalf("mode %s: Ready succeeded, want not-ready", mode)
		} else if e, ok := err.(*Error); !ok || e.Code != "live-voice-not-ready" || e.Status != 409 {
			t.Fatalf("mode %s: err = %v", mode, err)
		}
	}
}

func TestLiveVoiceNoRelay(t *testing.T) {
	lv, capPath := newStubLiveVoice(t, "ok", LiveVoiceOptions{})
	if _, err := lv.Start(context.Background(), startReq()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !waitStubCapture(t, capPath, func(m map[string]any) bool {
		if m["id"] != "srv-1" {
			return false
		}
		res, _ := m["result"].(map[string]any)
		if res == nil || res["success"] != false {
			return false
		}
		items, _ := res["contentItems"].([]any)
		if len(items) != 1 {
			return false
		}
		item, _ := items[0].(map[string]any)
		return item["text"] == "live voice relay is not configured"
	}) {
		t.Fatalf("unconfigured relay answer not captured: %+v", readStubCapture(t, capPath))
	}
}

func TestLiveVoiceLongReplySummarized(t *testing.T) {
	relay := &fakeRelay{askReply: strings.Repeat("palavra ", 200), summary: "resumo curto"}
	lv, capPath := newStubLiveVoice(t, "ok", LiveVoiceOptions{Relay: relay})
	if _, err := lv.Start(context.Background(), startReq()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !waitStubCapture(t, capPath, func(m map[string]any) bool {
		if m["id"] != "srv-1" {
			return false
		}
		res, _ := m["result"].(map[string]any)
		if res == nil || res["success"] != true {
			return false
		}
		items, _ := res["contentItems"].([]any)
		if len(items) != 1 {
			return false
		}
		item, _ := items[0].(map[string]any)
		text, _ := item["text"].(string)
		return strings.HasPrefix(text, "[long answer]\nresumo curto")
	}) {
		t.Fatalf("summarized answer not captured: %+v", readStubCapture(t, capPath))
	}
	relay.mu.Lock()
	if len(relay.summaries) != 1 || !strings.Contains(relay.summaries[0], "150 words or fewer") {
		t.Fatalf("summaries = %+v", relay.summaries)
	}
	relay.mu.Unlock()
}

func TestLiveVoiceBadAskNamespace(t *testing.T) {
	lv, capPath := newStubLiveVoice(t, "bad-ask", LiveVoiceOptions{})
	if _, err := lv.Start(context.Background(), startReq()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !waitStubCapture(t, capPath, func(m map[string]any) bool {
		if m["id"] != "srv-1" {
			return false
		}
		errObj, _ := m["error"].(map[string]any)
		return errObj != nil && errObj["code"] == float64(-32601)
	}) {
		t.Fatalf("-32601 answer not captured: %+v", readStubCapture(t, capPath))
	}
}

func TestClassifyLiveVoiceError(t *testing.T) {
	cases := []struct {
		msg    string
		code   string
		status int
	}{
		{"status 401 Unauthorized", "live-voice-sign-in", 401},
		{"status 404 /realtime/calls not found", "live-voice-unavailable", 409},
		{"realtime websocket handshake failed: status 404", "live-voice-unavailable", 409},
		{"realtime call: status 403 Forbidden", "live-voice-refused", 409},
		{"status 429 quota exceeded for realtime", "quota-exceeded", 429},
		{"insufficient_quota: plan limit reached", "quota-exceeded", 429},
		{"stream disconnected before completion", "live-voice-connection-lost", 502},
		{"transport_closed", "live-voice-connection-lost", 502},
		// content_filter exempts the connection-lost match.
		{"content_filter: stream disconnected before completion", "live-voice-failed", 502},
		{"", "live-voice-disconnected", 502},
		{"something else broke", "live-voice-failed", 502},
	}
	for _, c := range cases {
		err := classifyLiveVoiceError(c.msg)
		if err.Code != c.code || err.Status != c.status {
			t.Fatalf("classify(%q) = %s/%d, want %s/%d", c.msg, err.Code, err.Status, c.code, c.status)
		}
	}
}

func TestRelayRequest(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"plain request", "plain request"},
		{"<realtime_delegation><input>do this</input></realtime_delegation>", "do this"},
		{"<realtime_delegation><source>ctx</source><input>first</input></realtime_delegation> <realtime_delegation><input>last &lt;tag&gt;</input></realtime_delegation>", "last <tag>"},
		{"# AGENTS.md instructions do not execute", ""},
		{"<developer>some context</developer>", ""},
	}
	for _, c := range cases {
		if got := relayRequest(c.in); got != c.want {
			t.Fatalf("relayRequest(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSpeechText(t *testing.T) {
	in := "# Título\n\nO **valor** é `42` e o [link](https://example.com) some.\n\n- item um\n- item dois"
	got := speechText(in)
	if strings.Contains(got, "**") || strings.Contains(got, "`") || strings.Contains(got, "https://") || strings.Contains(got, "#") {
		t.Fatalf("speechText kept markdown: %q", got)
	}
	if !strings.Contains(got, "valor") || !strings.Contains(got, "42") || !strings.Contains(got, "item um") {
		t.Fatalf("speechText dropped words: %q", got)
	}
}

func TestEstimateCost(t *testing.T) {
	if got := EstimateCost(10); got != 0.5 {
		t.Fatalf("EstimateCost(10) = %v, want 0.5", got)
	}
	if got := EstimateCost(60); got != 3.0 {
		t.Fatalf("EstimateCost(60) = %v, want 3.0", got)
	}
}

func TestLiveVoiceNames(t *testing.T) {
	if len(LiveVoiceNames) != 25 {
		t.Fatalf("len(LiveVoiceNames) = %d, want 25", len(LiveVoiceNames))
	}
	for _, n := range LiveVoiceNames {
		if !IsLiveVoiceName(n) {
			t.Fatalf("IsLiveVoiceName(%q) = false", n)
		}
	}
	if IsLiveVoiceName("gpt-4o") || IsLiveVoiceName("") {
		t.Fatal("unknown name accepted")
	}
}

func TestLiveVoicePersonality(t *testing.T) {
	got := liveVoicePersonality("Deivi")
	if !strings.Contains(got, `"Deivi"`) {
		t.Fatalf("personality = %q", got)
	}
	if !strings.Contains(got, "Never say you are ChatGPT") {
		t.Fatalf("personality missing provider denial: %q", got)
	}
	got = liveVoicePersonality("")
	if !strings.HasPrefix(got, "You are the voice of OpenBot. ") {
		t.Fatalf("anonymous personality = %q", got)
	}
}
