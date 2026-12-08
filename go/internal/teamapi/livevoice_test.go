package teamapi

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/voice"
)

// fakeLiveVoice is an in-memory LiveVoiceService for router tests.
type fakeLiveVoice struct {
	sessions   map[string]*voice.Session
	account    *voice.Account
	accountErr error
	startErr   error
	stopped    []string
	speeches   []string
}

func newFakeLiveVoice() *fakeLiveVoice {
	return &fakeLiveVoice{
		sessions: map[string]*voice.Session{},
		account:  &voice.Account{Type: voice.AccountChatGPT},
	}
}

func (f *fakeLiveVoice) Start(ctx context.Context, req voice.StartRequest) (*voice.Session, error) {
	if f.startErr != nil {
		return nil, f.startErr
	}
	session := &voice.Session{SessionID: "sess-1", SDP: "v=0\r\nanswer"}
	f.sessions[session.SessionID] = session
	return session, nil
}

func (f *fakeLiveVoice) AppendSpeech(ctx context.Context, sessionID, text string) error {
	if _, ok := f.sessions[sessionID]; !ok {
		return voice.ErrLiveVoiceNotFound(sessionID)
	}
	f.speeches = append(f.speeches, text)
	return nil
}

func (f *fakeLiveVoice) Stop(ctx context.Context, sessionID string) error {
	if _, ok := f.sessions[sessionID]; !ok {
		return voice.ErrLiveVoiceNotFound(sessionID)
	}
	delete(f.sessions, sessionID)
	f.stopped = append(f.stopped, sessionID)
	return nil
}

func (f *fakeLiveVoice) Account(ctx context.Context) (*voice.Account, error) {
	return f.account, f.accountErr
}

func TestLiveVoiceRoutesUnwired(t *testing.T) {
	store := newFakeStore()
	router := NewRouter(store, "0.0.1-go-headless")
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate unwired: %v", err)
	}
	for _, cap := range router.Capabilities() {
		if cap == voice.LiveVoiceCapability || cap == voice.LiveVoiceAccountCapability {
			t.Fatalf("capability %q announced before wiring", cap)
		}
	}
	// Known routes answer honest 400 before wiring.
	res := router.Dispatch(context.Background(), "POST", "/v1/live-voice/start", json.RawMessage(`{"agentId":"a","sdp":"v=0"}`))
	if res.Status != 400 {
		t.Fatalf("unwired start status = %d, want 400", res.Status)
	}
	res = router.Dispatch(context.Background(), "GET", "/v1/admin/providers/accounts/live-voice", nil)
	if res.Status != 400 {
		t.Fatalf("unwired account status = %d, want 400", res.Status)
	}
}

func TestLiveVoiceRoutesWired(t *testing.T) {
	store := newFakeStore()
	store.addAgent("agent-1", `{"name":"Test Agent"}`)
	userData := t.TempDir()
	router := NewRouter(store, "0.0.1-go-headless")
	lv := newFakeLiveVoice()
	router.WithLiveVoice(lv, store, userData)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate wired: %v", err)
	}
	announced := false
	for _, cap := range router.Capabilities() {
		if cap == voice.LiveVoiceCapability {
			announced = true
		}
		if cap == voice.LiveVoiceAccountCapability {
			t.Fatal("live-voice-account-v1 announced; it must stay unannounced (single-account headless)")
		}
	}
	if !announced {
		t.Fatal("live-voice-v1 not announced after WithLiveVoice")
	}

	// start: unknown agent 404s; known agent returns the session.
	res := router.Dispatch(context.Background(), "POST", "/v1/live-voice/start", json.RawMessage(`{"agentId":"ghost","sdp":"v=0"}`))
	if res.Status != 404 {
		t.Fatalf("unknown agent start status = %d, want 404", res.Status)
	}
	res = router.Dispatch(context.Background(), "POST", "/v1/live-voice/start", json.RawMessage(`{"agentId":"agent-1","sdp":"v=0"}`))
	if res.Status != 200 {
		t.Fatalf("start status = %d, body = %+v", res.Status, res.Body)
	}
	body, _ := json.Marshal(res.Body)
	var session voice.Session
	if err := json.Unmarshal(body, &session); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	if session.SessionID != "sess-1" || session.SDP != "v=0\r\nanswer" {
		t.Fatalf("session = %+v", session)
	}

	// stop: unknown session 404s; known session stops.
	res = router.Dispatch(context.Background(), "POST", "/v1/live-voice/stop", json.RawMessage(`{"sessionId":"nope"}`))
	if res.Status != 404 {
		t.Fatalf("unknown stop status = %d, want 404", res.Status)
	}
	res = router.Dispatch(context.Background(), "POST", "/v1/live-voice/stop", json.RawMessage(`{"sessionId":"sess-1"}`))
	if res.Status != 200 {
		t.Fatalf("stop status = %d", res.Status)
	}
	if len(lv.stopped) != 1 || lv.stopped[0] != "sess-1" {
		t.Fatalf("stopped = %+v", lv.stopped)
	}

	// account settings: default choice null, live type chatgpt.
	res = router.Dispatch(context.Background(), "GET", "/v1/admin/providers/accounts/live-voice", nil)
	if res.Status != 200 {
		t.Fatalf("account status = %d", res.Status)
	}
	body, _ = json.Marshal(res.Body)
	var account struct {
		AccountID   *string `json:"accountId"`
		AccountType *string `json:"accountType"`
	}
	if err := json.Unmarshal(body, &account); err != nil {
		t.Fatalf("decode account: %v", err)
	}
	if account.AccountID != nil || account.AccountType == nil || *account.AccountType != "chatgpt" {
		t.Fatalf("account = %+v", account)
	}

	// account update: null clears (ok); a non-null id is refused.
	res = router.Dispatch(context.Background(), "POST", "/v1/admin/providers/accounts/live-voice/update", json.RawMessage(`{"accountId":null}`))
	if res.Status != 200 {
		t.Fatalf("update null status = %d", res.Status)
	}
	res = router.Dispatch(context.Background(), "POST", "/v1/admin/providers/accounts/live-voice/update", json.RawMessage(`{"accountId":"other"}`))
	if res.Status != 400 {
		t.Fatalf("update non-null status = %d, want 400", res.Status)
	}
}
