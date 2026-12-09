package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Hermetic coverage for the WhatsApp Agent polling transport
// (whatsapp_agent_transport.go) against the Bun producer semantics
// (whatsapp-agent-api.ts / whatsapp-agent-driver.ts @ 5221b9a222):
// a scripted loopback Cloud API stands in for api.whatsapp.com, a
// recording fake runner stands in for the turn runner. No network
// beyond loopback, no real token (whatsappAgentFakeToken from the
// connector tests), no userData.

// waCloudCall is one recorded Cloud API request.
type waCloudCall struct {
	method string
	path   string
	auth   string
	query  map[string]string
	body   map[string]any
}

// waCloudServer is a scriptable fake of the Agent API. updatesFn
// answers GET /agent/v1/updates by call index (0-based); nil means
// always 204.
type waCloudServer struct {
	mu        sync.Mutex
	calls     []waCloudCall
	updatesFn func(callIdx int, q map[string]string) (status int, body string)
	delay     time.Duration
}

func (s *waCloudServer) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := waCloudCall{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization")}
		if r.URL.RawQuery != "" {
			call.query = map[string]string{}
			for k, vs := range r.URL.Query() {
				if len(vs) > 0 {
					call.query[k] = vs[0]
				}
			}
		}
		if r.Body != nil {
			raw, _ := io.ReadAll(r.Body)
			if len(raw) > 0 {
				_ = json.Unmarshal(raw, &call.body)
			}
		}
		s.mu.Lock()
		idx := 0
		for _, c := range s.calls {
			if c.method == http.MethodGet {
				idx++
			}
		}
		s.calls = append(s.calls, call)
		fn := s.updatesFn
		delay := s.delay
		s.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/agent/v1/updates":
			status, body := http.StatusNoContent, ""
			if fn != nil {
				status, body = fn(idx, call.query)
			}
			w.WriteHeader(status)
			if body != "" {
				_, _ = w.Write([]byte(body))
			}
		case r.Method == http.MethodPost && r.URL.Path == "/agent/v1/messages":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"messages":[{"id":"out-1"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/agent/v1/statuses":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func (s *waCloudServer) snapshot() []waCloudCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]waCloudCall, len(s.calls))
	copy(out, s.calls)
	return out
}

func (s *waCloudServer) getCalls() []waCloudCall {
	var out []waCloudCall
	for _, c := range s.snapshot() {
		if c.method == http.MethodGet {
			out = append(out, c)
		}
	}
	return out
}

func (s *waCloudServer) postsTo(path string) []waCloudCall {
	var out []waCloudCall
	for _, c := range s.snapshot() {
		if c.method == http.MethodPost && c.path == path {
			out = append(out, c)
		}
	}
	return out
}

// waSleepRec records backoff waits and sleeps 1ms for real so poll
// loops stay deterministic without spinning hot.
type waSleepRec struct {
	mu    sync.Mutex
	waits []time.Duration
}

func (s *waSleepRec) sleep(ctx context.Context, d time.Duration) error {
	s.mu.Lock()
	s.waits = append(s.waits, d)
	s.mu.Unlock()
	timer := time.NewTimer(time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *waSleepRec) recorded() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]time.Duration, len(s.waits))
	copy(out, s.waits)
	return out
}

// waRunnerRec is the fake turn runner.
type waRunnerRec struct {
	mu     sync.Mutex
	texts  []string
	agents []string
	reply  string
	err    error
}

func (r *waRunnerRec) run(_ context.Context, agentID, text string, _ []string) (string, string, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.texts = append(r.texts, text)
	r.agents = append(r.agents, agentID)
	if r.err != nil {
		return "", "", "", r.err
	}
	return "turn-1", r.reply, "done", nil
}

func (r *waRunnerRec) got() ([]string, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.texts...), append([]string(nil), r.agents...)
}

func waWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func waPageBody(nextOffset int64, messages string) string {
	return fmt.Sprintf(`{"entry":[{"id":"agent-wamid","changes":[{"value":{"contacts":[{"wa_id":"5511999998888","profile":{"name":"Maria"}}],"messages":[%s]}}]}],"next_offset":%d}`,
		messages, nextOffset)
}

func TestWhatsAppAgentTransportFetchUpdates(t *testing.T) {
	now := time.Now().Unix()
	msgBody := fmt.Sprintf(
		`{"from":"5511999998888","id":"wamid.1","timestamp":"%d","type":"text","text":{"body":"hello agent"}}`,
		now)
	mediaBody := fmt.Sprintf(
		`{"from":"5511999998888","id":"wamid.2","timestamp":"%d","type":"image","image":{"id":"media9","mime_type":"image/jpeg","filename":"cat.jpg","caption":"look"}}`,
		now)
	page := waPageBody(42, msgBody+","+mediaBody)

	cases := []struct {
		name    string
		status  int
		body    string
		wantErr error // sentinel class; nil = success/nil-page
	}{
		{"page", 200, page, nil},
		{"empty 204", 204, "", nil},
		{"401 refused", 401, `{"error":{"code":190}}`, ErrWhatsAppAgentInvalidToken},
		{"code 190", 403, `{"error":{"code":190}}`, ErrWhatsAppAgentInvalidToken},
		{"400 code 100", 400, `{"error":{"code":100}}`, ErrWhatsAppAgentInvalidToken},
		{"409 replaced", 409, `{"error":{"code":1752041}}`, ErrWhatsAppAgentPollReplaced},
		{"code 1752041", 400, `{"error":{"code":1752041}}`, ErrWhatsAppAgentPollReplaced},
		{"429 rate limited", 429, `{"error":{"code":4}}`, ErrWhatsAppAgentRateLimited},
		{"500 generic", 500, `{"error":{"code":1}}`, nil},
		{"malformed 200", 200, `{"entry":[]}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := &waCloudServer{updatesFn: func(int, map[string]string) (int, string) {
				return tc.status, tc.body
			}}
			srv := httptest.NewServer(cloud.handler())
			defer srv.Close()
			tp := NewWhatsAppAgentTransport(srv.URL, srv.Client())
			offset := int64(7)
			got, err := tp.FetchUpdates(context.Background(), whatsappAgentFakeToken, &offset, 0)
			calls := cloud.getCalls()
			if len(calls) != 1 {
				t.Fatalf("calls = %d, want 1", len(calls))
			}
			c := calls[0]
			if c.path != "/agent/v1/updates" || c.auth != "Bearer "+whatsappAgentFakeToken {
				t.Fatalf("call = %+v, want updates path with Bearer", c)
			}
			if c.query["limit"] != "100" || c.query["timeout"] != "0" || c.query["offset"] != "7" {
				t.Fatalf("query = %v, want limit=100 timeout=0 offset=7", c.query)
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want wrap %v", err, tc.wantErr)
				}
				if strings.Contains(err.Error(), whatsappAgentFakeToken) {
					t.Fatal("error leaks the token")
				}
				return
			}
			if tc.name == "500 generic" || tc.name == "malformed 200" {
				if err == nil {
					t.Fatalf("err = nil, want generic failure (page=%+v)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if tc.name == "empty 204" {
				if got != nil {
					t.Fatalf("page = %+v, want nil on 204", got)
				}
				return
			}
			if got.NextOffset != 42 || got.AgentID != "agent-wamid" {
				t.Fatalf("page = %+v, want offset 42 agent-wamid", got)
			}
			if got.Names["5511999998888"] != "Maria" {
				t.Fatalf("names = %v, want Maria", got.Names)
			}
			if len(got.Messages) != 2 || got.Messages[0].Text != "hello agent" {
				t.Fatalf("messages = %+v", got.Messages)
			}
			m2 := got.Messages[1]
			if m2.Text != "look" || len(m2.Files) != 1 || m2.Files[0].ID != "media9" || m2.Files[0].Name != "cat.jpg" {
				t.Fatalf("media message = %+v", m2)
			}
		})
	}
}

func TestWhatsAppAgentTransportProbe(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		wantOff *int64
		refused bool
		wantErr bool
	}{
		{"page seeds offset", 200, waPageBody(9, ""), func() *int64 { v := int64(9); return &v }(), false, false},
		{"204 no offset", 204, "", nil, false, false},
		{"401 refused", 401, `{"error":{"code":190}}`, nil, true, true},
		{"500 unreachable", 500, `{}`, nil, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := &waCloudServer{updatesFn: func(int, map[string]string) (int, string) {
				return tc.status, tc.body
			}}
			srv := httptest.NewServer(cloud.handler())
			defer srv.Close()
			tp := NewWhatsAppAgentTransport(srv.URL, srv.Client())
			off, err := tp.Probe(context.Background(), whatsappAgentFakeToken)
			if tc.wantErr && err == nil {
				t.Fatalf("err = nil, want failure (offset=%v)", off)
			}
			if err != nil && strings.Contains(err.Error(), whatsappAgentFakeToken) {
				t.Fatal("probe error leaks the token")
			}
			if refused := errors.Is(err, ErrWhatsAppAgentTokenRefused); refused != tc.refused {
				t.Fatalf("refused = %v, want %v (err=%v)", refused, tc.refused, err)
			}
			if (off == nil) != (tc.wantOff == nil) {
				t.Fatalf("offset = %v, want %v", off, tc.wantOff)
			}
			if off != nil && tc.wantOff != nil && *off != *tc.wantOff {
				t.Fatalf("offset = %d, want %d", *off, *tc.wantOff)
			}
		})
	}
}

func TestWhatsAppAgentTransportRetryWait(t *testing.T) {
	// Bun: min(60s, 2s·2^min(failures,5)), failures pre-incremented.
	want := []time.Duration{4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, w := range want {
		if got := whatsappAgentRetryWait(i+1, 2*time.Second, 60*time.Second); got != w {
			t.Fatalf("failures=%d wait=%s, want %s", i+1, got, w)
		}
	}
}

func TestWhatsAppAgentMessageEventFilters(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	names := map[string]string{"5511": "Maria"}
	ts := func(sec int64) string { return strconv.FormatInt(sec, 10) }
	cases := []struct {
		name string
		msg  WhatsAppAgentMessage
		want bool
	}{
		{"text", WhatsAppAgentMessage{From: "5511", ID: "a", Timestamp: ts(now.Unix()), Type: "text", Text: "hi"}, true},
		{"reaction", WhatsAppAgentMessage{From: "5511", ID: "a", Timestamp: ts(now.Unix()), Type: "reaction"}, false},
		{"bad timestamp", WhatsAppAgentMessage{From: "5511", ID: "a", Timestamp: "soon", Type: "text", Text: "hi"}, false},
		{"older than 24h", WhatsAppAgentMessage{From: "5511", ID: "a", Timestamp: ts(now.Add(-25 * time.Hour).Unix()), Type: "text", Text: "hi"}, false},
		{"exactly 24h", WhatsAppAgentMessage{From: "5511", ID: "a", Timestamp: ts(now.Add(-24 * time.Hour).Unix()), Type: "text", Text: "hi"}, true},
		{"empty", WhatsAppAgentMessage{From: "5511", ID: "a", Timestamp: ts(now.Unix()), Type: "text"}, false},
		{"media only", WhatsAppAgentMessage{From: "5511", ID: "a", Timestamp: ts(now.Unix()), Type: "image", Files: []WhatsAppAgentInboundFile{{ID: "m", Name: "cat.jpg", MIMEType: "image/jpeg"}}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev, ok := whatsappAgentMessageEvent(tc.msg, names, now, 24*time.Hour)
			if ok != tc.want {
				t.Fatalf("deliverable = %v, want %v (event=%+v)", ok, tc.want, ev)
			}
			if !ok {
				return
			}
			if ev.dedupKey != "5511:a" || ev.authorName != "Maria" || ev.from != "5511" {
				t.Fatalf("event = %+v", ev)
			}
		})
	}
	// Unknown sender falls back to Bun's default name.
	ev, _ := whatsappAgentMessageEvent(WhatsAppAgentMessage{From: "999", ID: "x", Timestamp: ts(now.Unix()), Type: "text", Text: "hi"}, names, now, 24*time.Hour)
	if ev.authorName != "WhatsApp user" {
		t.Fatalf("authorName = %q, want WhatsApp user", ev.authorName)
	}
	// Dedup window: first sighting passes, replay drops.
	seen := newWhatsAppAgentSeenKeys()
	if seen.remember("5511:a") {
		t.Fatal("first sighting reported duplicate")
	}
	if !seen.remember("5511:a") {
		t.Fatal("replay not reported duplicate")
	}
	// Media naming mirrors Bun inboundFile.
	voice := whatsappAgentInboundFile("audio", whatsappAgentWireMedia{ID: "v1", MIMEType: "audio/ogg; codecs=opus", Voice: true})
	if voice.Name != "voice-message.ogg" || voice.MIMEType != "audio/ogg" {
		t.Fatalf("voice file = %+v", voice)
	}
	pic := whatsappAgentInboundFile("image", whatsappAgentWireMedia{ID: "p1", MIMEType: "image/png"})
	if pic.Name != "image.png" {
		t.Fatalf("image file = %+v", pic)
	}
}

func TestWhatsAppAgentTransportSendAndMarkRead(t *testing.T) {
	cloud := &waCloudServer{}
	srv := httptest.NewServer(cloud.handler())
	defer srv.Close()
	tp := NewWhatsAppAgentTransport(srv.URL, srv.Client())
	ctx := context.Background()
	id, err := tp.SendText(ctx, whatsappAgentFakeToken, "5511999998888", "the answer")
	if err != nil || id != "out-1" {
		t.Fatalf("send = %q, %v", id, err)
	}
	if err := tp.MarkRead(ctx, whatsappAgentFakeToken, "wamid.1"); err != nil {
		t.Fatalf("markRead = %v", err)
	}
	posts := cloud.postsTo("/agent/v1/messages")
	if len(posts) != 1 {
		t.Fatalf("message posts = %d, want 1", len(posts))
	}
	body := posts[0].body
	if posts[0].auth != "Bearer "+whatsappAgentFakeToken || body["messaging_product"] != "whatsapp" || body["to"] != "5511999998888" || body["type"] != "text" {
		t.Fatalf("post = %+v", posts[0])
	}
	if txt, ok := body["text"].(map[string]any); !ok || txt["body"] != "the answer" {
		t.Fatalf("post body = %v", body)
	}
	reads := cloud.postsTo("/agent/v1/statuses")
	if len(reads) != 1 || reads[0].body["status"] != "read" || reads[0].body["message_id"] != "wamid.1" {
		t.Fatalf("read posts = %+v", reads)
	}
	// Refused token classifies and never leaks.
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":190}}`))
	}))
	defer refusing.Close()
	_, err = NewWhatsAppAgentTransport(refusing.URL, refusing.Client()).SendText(ctx, whatsappAgentFakeToken, "5511", "x")
	if !errors.Is(err, ErrWhatsAppAgentInvalidToken) {
		t.Fatalf("send refused err = %v, want invalid token", err)
	}
	if strings.Contains(err.Error(), whatsappAgentFakeToken) {
		t.Fatal("send error leaks the token")
	}
}

// waConnectedService builds a service with one stored connection the
// way Connect would (probe offset nil), ready for the manager.
func waConnectedService(t *testing.T, store MessagingCredentialStore) (*WhatsAppAgentService, string) {
	t.Helper()
	probe := &fakeWhatsAppAgentProbe{}
	svc := whatsappAgentTestService(probe, store, map[string]string{"agent-1": "Helper"})
	ws, err := svc.Connect(context.Background(), whatsappAgentFakeToken, "agent-1", nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	return svc, ws
}

func TestWhatsAppAgentTransportPollDelivers(t *testing.T) {
	now := time.Now().Unix()
	m1 := fmt.Sprintf(`{"from":"5511999998888","id":"wamid.1","timestamp":"%d","type":"text","text":{"body":"hello agent"}}`, now)
	m2 := fmt.Sprintf(`{"from":"5511999998888","id":"wamid.2","timestamp":"%d","type":"image","image":{"id":"media9","mime_type":"image/jpeg","filename":"cat.jpg"}}`, now)
	cloud := &waCloudServer{delay: 2 * time.Millisecond, updatesFn: func(call int, q map[string]string) (int, string) {
		switch call {
		case 0: // first poll: no offset yet (probe seeded none), timeout 0
			return 200, waPageBody(8, m1)
		case 1: // m1 replay (dedup) + m2 media-only
			return 200, waPageBody(9, m1+","+m2)
		default:
			return 204, ""
		}
	}}
	srv := httptest.NewServer(cloud.handler())
	defer srv.Close()

	var logLines []string
	var logMu sync.Mutex
	store := &MemoryMessagingCredentialStore{}
	svc, ws := waConnectedService(t, store)
	runner := &waRunnerRec{reply: "the answer"}
	sleep := &waSleepRec{}
	mgr := NewWhatsAppAgentTransportManager(svc, WhatsAppAgentTransportOptions{
		Transport:    &WhatsAppAgentTransport{Origin: srv.URL, HTTP: srv.Client(), Sleep: sleep.sleep},
		Runner:       runner.run,
		SyncInterval: 5 * time.Millisecond,
		Logf: func(format string, args ...any) {
			logMu.Lock()
			defer logMu.Unlock()
			logLines = append(logLines, fmt.Sprintf(format, args...))
		},
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer mgr.Stop()

	waWaitFor(t, "two turn deliveries", func() bool {
		texts, _ := runner.got()
		return len(texts) == 2
	})
	waWaitFor(t, "two reply posts", func() bool {
		return len(cloud.postsTo("/agent/v1/messages")) == 2
	})
	waWaitFor(t, "connected state", func() bool {
		ov := svc.Overview()
		return len(ov.Connections) == 1 && ov.Connections[0].State == "connected"
	})

	texts, agents := runner.got()
	if texts[0] != "hello agent" || texts[1] != "cat.jpg" {
		t.Fatalf("turn texts = %q, want [hello agent cat.jpg] (dedup + media fallback)", texts)
	}
	if agents[0] != "agent-1" || agents[1] != "agent-1" {
		t.Fatalf("turn agents = %q", agents)
	}
	for _, post := range cloud.postsTo("/agent/v1/messages") {
		if post.body["to"] != "5511999998888" {
			t.Fatalf("reply post = %+v", post.body)
		}
		if txt, ok := post.body["text"].(map[string]any); !ok || txt["body"] != "the answer" {
			t.Fatalf("reply body = %v", post.body)
		}
	}
	if got := len(cloud.postsTo("/agent/v1/statuses")); got != 2 {
		t.Fatalf("mark-read posts = %d, want 2", got)
	}
	gets := cloud.getCalls()
	if len(gets) < 2 {
		t.Fatalf("poll calls = %d, want >= 2", len(gets))
	}
	if _, hasOffset := gets[0].query["offset"]; hasOffset {
		t.Fatalf("first poll query = %v, want no offset (probe seeded none)", gets[0].query)
	}
	if gets[0].query["timeout"] != "0" || gets[1].query["timeout"] != "25" || gets[1].query["offset"] != "8" {
		t.Fatalf("poll queries = %v / %v, want timeout 0→25 and offset 8", gets[0].query, gets[1].query)
	}
	// Offset + owner persisted under the Bun keys (the persist runs
	// after the deliveries, so wait for it explicitly).
	var values map[string]string
	waWaitFor(t, "offset 9 persisted", func() bool {
		stored, err := store.LoadCredentials(context.Background())
		if err != nil {
			return false
		}
		values = stored[messagingConnectionID(PlatformWhatsAppAgent, ws)]
		return values["whatsappAgentOffset"] == "9"
	})
	if values["whatsappAgentOffset"] != "9" || values["whatsappAgentOwnerId"] != "5511999998888" {
		t.Fatalf("stored offset/owner = %q/%q, want 9/5511999998888", values["whatsappAgentOffset"], values["whatsappAgentOwnerId"])
	}
	logMu.Lock()
	for _, line := range logLines {
		if strings.Contains(line, whatsappAgentFakeToken) {
			t.Fatalf("log leaks the token: %s", line)
		}
	}
	logMu.Unlock()
}

func TestWhatsAppAgentTransportBackoff(t *testing.T) {
	cloud := &waCloudServer{delay: time.Millisecond, updatesFn: func(int, map[string]string) (int, string) {
		return 500, `{"error":{"code":1}}`
	}}
	srv := httptest.NewServer(cloud.handler())
	defer srv.Close()
	store := &MemoryMessagingCredentialStore{}
	svc, _ := waConnectedService(t, store)
	sleep := &waSleepRec{}
	mgr := NewWhatsAppAgentTransportManager(svc, WhatsAppAgentTransportOptions{
		Transport: &WhatsAppAgentTransport{
			Origin: srv.URL, HTTP: srv.Client(),
			RetryBase: 10 * time.Millisecond, RetryMax: 25 * time.Millisecond,
			Sleep: sleep.sleep,
		},
		Runner:       (&waRunnerRec{reply: "unused"}).run,
		SyncInterval: 5 * time.Millisecond,
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer mgr.Stop()
	waWaitFor(t, "four backoff waits", func() bool { return len(sleep.recorded()) >= 4 })
	waits := sleep.recorded()
	// failures 1..4 with base 10ms/max 25ms: 20ms, 25ms(cap), 25ms, 25ms.
	want := []time.Duration{20 * time.Millisecond, 25 * time.Millisecond, 25 * time.Millisecond, 25 * time.Millisecond}
	for i, w := range want {
		if waits[i] != w {
			t.Fatalf("waits = %v, want prefix %v", waits, want)
		}
	}
	waWaitFor(t, "reconnecting state", func() bool {
		ov := svc.Overview()
		return len(ov.Connections) == 1 && ov.Connections[0].State == "reconnecting"
	})
}

func TestWhatsAppAgentTransportInvalidTokenStops(t *testing.T) {
	cloud := &waCloudServer{updatesFn: func(int, map[string]string) (int, string) {
		return 401, `{"error":{"code":190}}`
	}}
	srv := httptest.NewServer(cloud.handler())
	defer srv.Close()
	store := &MemoryMessagingCredentialStore{}
	svc, _ := waConnectedService(t, store)
	mgr := NewWhatsAppAgentTransportManager(svc, WhatsAppAgentTransportOptions{
		Transport:    &WhatsAppAgentTransport{Origin: srv.URL, HTTP: srv.Client(), Sleep: (&waSleepRec{}).sleep},
		Runner:       (&waRunnerRec{reply: "unused"}).run,
		SyncInterval: 5 * time.Millisecond,
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer mgr.Stop()
	waWaitFor(t, "invalid_token state", func() bool {
		ov := svc.Overview()
		return len(ov.Connections) == 1 && ov.Connections[0].State == "invalid_token"
	})
	calls := len(cloud.getCalls())
	// Several sync intervals pass: the dead loop must not resurrect.
	time.Sleep(60 * time.Millisecond)
	if got := len(cloud.getCalls()); got != calls {
		t.Fatalf("poll calls grew %d → %d after invalid_token; loop must stay dead", calls, got)
	}
}

func TestWhatsAppAgentTransportReplacedAndRateLimited(t *testing.T) {
	cloud := &waCloudServer{delay: time.Millisecond, updatesFn: func(call int, q map[string]string) (int, string) {
		switch call {
		case 0:
			return 409, `{"error":{"code":1752041}}`
		case 1:
			return 429, `{"error":{"code":4}}`
		case 2:
			return 200, `{"entry":[],"next_offset":3}`
		default:
			return 204, ""
		}
	}}
	srv := httptest.NewServer(cloud.handler())
	defer srv.Close()
	store := &MemoryMessagingCredentialStore{}
	svc, ws := waConnectedService(t, store)
	sleep := &waSleepRec{}
	mgr := NewWhatsAppAgentTransportManager(svc, WhatsAppAgentTransportOptions{
		Transport: &WhatsAppAgentTransport{
			Origin: srv.URL, HTTP: srv.Client(),
			ReplacedWait: 7 * time.Millisecond, RateLimitWait: 9 * time.Millisecond,
			Sleep: sleep.sleep,
		},
		Runner:       (&waRunnerRec{reply: "unused"}).run,
		SyncInterval: 5 * time.Millisecond,
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer mgr.Stop()
	waWaitFor(t, "connected after replaced+rate waits", func() bool {
		ov := svc.Overview()
		return len(ov.Connections) == 1 && ov.Connections[0].State == "connected"
	})
	waits := sleep.recorded()
	if len(waits) < 2 || waits[0] != 7*time.Millisecond || waits[1] != 9*time.Millisecond {
		t.Fatalf("waits = %v, want [7ms 9ms ...] (replaced then rate-limited)", waits)
	}
	stored, err := store.LoadCredentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := stored[messagingConnectionID(PlatformWhatsAppAgent, ws)]["whatsappAgentOffset"]; got != "3" {
		t.Fatalf("stored offset = %q, want 3", got)
	}
}

func TestWhatsAppAgentTransportBusyAndNoAgent(t *testing.T) {
	now := time.Now().Unix()
	m1 := fmt.Sprintf(`{"from":"5511999998888","id":"wamid.1","timestamp":"%d","type":"text","text":{"body":"hi"}}`, now)
	// Keyed on the long-poll timeout, not the global call index:
	// both managers in this test start with a timeout=0 first poll.
	cloud := &waCloudServer{delay: 2 * time.Millisecond, updatesFn: func(_ int, q map[string]string) (int, string) {
		if q["timeout"] == "0" {
			return 200, waPageBody(5, m1)
		}
		return 204, ""
	}}
	srv := httptest.NewServer(cloud.handler())
	defer srv.Close()

	// Busy runner → busy text posted back.
	store := &MemoryMessagingCredentialStore{}
	svc, _ := waConnectedService(t, store)
	busy := &waRunnerRec{err: &teamapi.Error{Code: "turn_busy", Message: "busy", Status: 409}}
	mgr := NewWhatsAppAgentTransportManager(svc, WhatsAppAgentTransportOptions{
		Transport:    &WhatsAppAgentTransport{Origin: srv.URL, HTTP: srv.Client(), Sleep: (&waSleepRec{}).sleep},
		Runner:       busy.run,
		SyncInterval: 5 * time.Millisecond,
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	waWaitFor(t, "busy text post", func() bool {
		for _, p := range cloud.postsTo("/agent/v1/messages") {
			if txt, ok := p.body["text"].(map[string]any); ok && txt["body"] == whatsappAgentBusyText {
				return true
			}
		}
		return false
	})
	mgr.Stop()

	// No orchestrator on the record → no-agent text, runner untouched.
	svc2 := NewWhatsAppAgentService(WhatsAppAgentOptions{
		Driver:      &fakeWhatsAppAgentProbe{},
		Credentials: &MemoryMessagingCredentialStore{},
		AgentName:   func(_ context.Context, id string) (string, bool) { return "Helper", id == "agent-1" },
	})
	if _, err := svc2.Connect(context.Background(), whatsappAgentFakeToken, "agent-1", nil); err != nil {
		t.Fatal(err)
	}
	svc2.mu.Lock()
	for _, conn := range svc2.conns {
		conn.orchestratorID = ""
	}
	svc2.mu.Unlock()
	runner2 := &waRunnerRec{reply: "unused"}
	mgr2 := NewWhatsAppAgentTransportManager(svc2, WhatsAppAgentTransportOptions{
		Transport:    &WhatsAppAgentTransport{Origin: srv.URL, HTTP: srv.Client(), Sleep: (&waSleepRec{}).sleep},
		Runner:       runner2.run,
		SyncInterval: 5 * time.Millisecond,
	})
	if err := mgr2.Start(context.Background()); err != nil {
		t.Fatalf("start2: %v", err)
	}
	defer mgr2.Stop()
	waWaitFor(t, "no-agent text post", func() bool {
		for _, p := range cloud.postsTo("/agent/v1/messages") {
			if txt, ok := p.body["text"].(map[string]any); ok && txt["body"] == whatsappAgentNoAgentText {
				return true
			}
		}
		return false
	})
	if texts, _ := runner2.got(); len(texts) != 0 {
		t.Fatalf("runner called %d times, want 0 without orchestrator", len(texts))
	}
}

func TestWhatsAppAgentTransportLimitFive(t *testing.T) {
	cloud := &waCloudServer{delay: time.Millisecond}
	srv := httptest.NewServer(cloud.handler())
	defer srv.Close()
	svc := NewWhatsAppAgentService(WhatsAppAgentOptions{
		Driver:      &fakeWhatsAppAgentProbe{},
		Credentials: &MemoryMessagingCredentialStore{},
		AgentName:   func(_ context.Context, id string) (string, bool) { return "Helper", true },
	})
	for i := 0; i < 6; i++ {
		ws := fmt.Sprintf("wa-limit-%d", i)
		svc.conns[ws] = &whatsappAgentConn{
			workspaceID: ws, workspaceName: "Helper", orchestratorID: "agent-1",
			enabled: true, token: fmt.Sprintf("limit-token-%d-abcdefghij", i),
		}
	}
	mgr := NewWhatsAppAgentTransportManager(svc, WhatsAppAgentTransportOptions{
		Transport:    &WhatsAppAgentTransport{Origin: srv.URL, HTTP: srv.Client(), Sleep: (&waSleepRec{}).sleep},
		Runner:       (&waRunnerRec{reply: "unused"}).run,
		SyncInterval: 5 * time.Millisecond,
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer mgr.Stop()
	waWaitFor(t, "five poll loops", func() bool {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		return len(mgr.loops) == whatsappAgentMaxConnections
	})
}

func TestWithWhatsAppAgentTransportGating(t *testing.T) {
	runner := (&waRunnerRec{reply: "x"}).run
	svc := whatsappAgentTestService(&fakeWhatsAppAgentProbe{}, &MemoryMessagingCredentialStore{}, nil)

	// No runner: nothing announced, no manager (routes-only honesty).
	announced, mgr := WithWhatsAppAgentTransport(context.Background(), nil, svc, WhatsAppAgentTransportOptions{})
	if announced != nil || mgr != nil {
		t.Fatalf("no-runner attach = %v/%v, want nil/nil", announced, mgr)
	}
	// No service: same.
	announced, mgr = WithWhatsAppAgentTransport(context.Background(), nil, nil, WhatsAppAgentTransportOptions{Runner: runner})
	if announced != nil || mgr != nil {
		t.Fatalf("nil-service attach = %v/%v, want nil/nil", announced, mgr)
	}
	// Manager refuses to start without a runner too.
	if err := NewWhatsAppAgentTransportManager(svc, WhatsAppAgentTransportOptions{}).Start(context.Background()); err == nil {
		t.Fatal("start without runner succeeded, want honest refusal")
	}
	// Live transport: announced exactly the capability; Stop flips Live.
	announced, mgr = WithWhatsAppAgentTransport(context.Background(), nil, svc, WhatsAppAgentTransportOptions{Runner: runner})
	if len(announced) != 1 || announced[0] != CapabilityWhatsAppAgent {
		t.Fatalf("announced = %v, want [%s]", announced, CapabilityWhatsAppAgent)
	}
	if mgr == nil || !mgr.Live() {
		t.Fatalf("manager not live: %v", mgr)
	}
	mgr.Stop()
	if mgr.Live() {
		t.Fatal("manager still live after Stop")
	}
	// Nil manager is inert.
	var nilMgr *WhatsAppAgentTransportManager
	if nilMgr.Live() {
		t.Fatal("nil manager reports live")
	}
	nilMgr.Stop()
}
