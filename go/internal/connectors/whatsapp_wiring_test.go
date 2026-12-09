package connectors

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// fakeWhatsAppWiringEngine is a hermetic WhatsAppEngineFace: it
// records every call (including the context it arrived on, so the
// tests can prove handler -> adapter -> engine propagation) and
// answers canned values or a canned error.
type fakeWhatsAppWiringEngine struct {
	mu sync.Mutex

	calls []string

	linkState WhatsAppLinkState
	overview  WhatsAppOverview
	groups    []WhatsAppGroup
	readOnly  []string
	every     []string
	sendID    string
	err       error

	lastCtx      context.Context
	gotMethod    string
	gotPhone     string
	gotOwn       bool
	gotWorkspace string
	gotSender    WhatsAppSender
	gotSenderID  string
	gotGroupID   string
	gotCode      string
	gotApprove   bool
	gotEnabled   bool
	gotReadOnly  bool
	gotEvery     bool
	gotMessage   OutgoingMessage
}

func (f *fakeWhatsAppWiringEngine) record(ctx context.Context, call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	if ctx != nil {
		f.lastCtx = ctx
	}
}

func (f *fakeWhatsAppWiringEngine) LinkStart(ctx context.Context, method, phoneNumber string, ownNumber bool) (WhatsAppLinkState, error) {
	f.record(ctx, "LinkStart")
	f.mu.Lock()
	f.gotMethod, f.gotPhone, f.gotOwn = method, phoneNumber, ownNumber
	f.mu.Unlock()
	return f.linkState, f.err
}

func (f *fakeWhatsAppWiringEngine) LinkState() WhatsAppLinkState {
	f.record(nil, "LinkState")
	return f.linkState
}

func (f *fakeWhatsAppWiringEngine) LinkCancel() { f.record(nil, "LinkCancel") }

func (f *fakeWhatsAppWiringEngine) Disconnect(ctx context.Context, workspaceID string) error {
	f.record(ctx, "Disconnect")
	f.mu.Lock()
	f.gotWorkspace = workspaceID
	f.mu.Unlock()
	return f.err
}

func (f *fakeWhatsAppWiringEngine) Reconnect(ctx context.Context, workspaceID string) error {
	f.record(ctx, "Reconnect")
	f.mu.Lock()
	f.gotWorkspace = workspaceID
	f.mu.Unlock()
	return f.err
}

func (f *fakeWhatsAppWiringEngine) Overview() WhatsAppOverview {
	f.record(nil, "Overview")
	return f.overview
}

func (f *fakeWhatsAppWiringEngine) Groups(ctx context.Context, workspaceID string) ([]WhatsAppGroup, error) {
	f.record(ctx, "Groups")
	f.mu.Lock()
	f.gotWorkspace = workspaceID
	f.mu.Unlock()
	return f.groups, f.err
}

func (f *fakeWhatsAppWiringEngine) AddSender(ctx context.Context, workspaceID string, sender WhatsAppSender) error {
	f.record(ctx, "AddSender")
	f.mu.Lock()
	f.gotWorkspace, f.gotSender = workspaceID, sender
	f.mu.Unlock()
	return f.err
}

func (f *fakeWhatsAppWiringEngine) RemoveSender(workspaceID, senderID string) error {
	f.record(nil, "RemoveSender")
	f.mu.Lock()
	f.gotWorkspace, f.gotSenderID = workspaceID, senderID
	f.mu.Unlock()
	return f.err
}

func (f *fakeWhatsAppWiringEngine) AnswerRequest(ctx context.Context, workspaceID, code string, approve bool) error {
	f.record(ctx, "AnswerRequest")
	f.mu.Lock()
	f.gotWorkspace, f.gotCode, f.gotApprove = workspaceID, code, approve
	f.mu.Unlock()
	return f.err
}

func (f *fakeWhatsAppWiringEngine) SetOwnNumber(ctx context.Context, workspaceID string, ownNumber bool) error {
	f.record(ctx, "SetOwnNumber")
	f.mu.Lock()
	f.gotWorkspace, f.gotOwn = workspaceID, ownNumber
	f.mu.Unlock()
	return f.err
}

func (f *fakeWhatsAppWiringEngine) SetEnabled(workspaceID string, enabled bool) error {
	f.record(nil, "SetEnabled")
	f.mu.Lock()
	f.gotWorkspace, f.gotEnabled = workspaceID, enabled
	f.mu.Unlock()
	return f.err
}

func (f *fakeWhatsAppWiringEngine) SetSenderReadOnly(workspaceID, senderID string, readOnly bool) error {
	f.record(nil, "SetSenderReadOnly")
	f.mu.Lock()
	f.gotWorkspace, f.gotSenderID, f.gotReadOnly = workspaceID, senderID, readOnly
	f.mu.Unlock()
	return f.err
}

func (f *fakeWhatsAppWiringEngine) SetGroupEveryMessage(workspaceID, groupID string, every bool) error {
	f.record(nil, "SetGroupEveryMessage")
	f.mu.Lock()
	f.gotWorkspace, f.gotGroupID, f.gotEvery = workspaceID, groupID, every
	f.mu.Unlock()
	return f.err
}

func (f *fakeWhatsAppWiringEngine) ReadOnlySenders(workspaceID string) ([]string, error) {
	f.record(nil, "ReadOnlySenders")
	f.mu.Lock()
	f.gotWorkspace = workspaceID
	f.mu.Unlock()
	return f.readOnly, f.err
}

func (f *fakeWhatsAppWiringEngine) EveryMessageGroups(workspaceID string) ([]string, error) {
	f.record(nil, "EveryMessageGroups")
	f.mu.Lock()
	f.gotWorkspace = workspaceID
	f.mu.Unlock()
	return f.every, f.err
}

func (f *fakeWhatsAppWiringEngine) Send(ctx context.Context, workspaceID string, msg OutgoingMessage) (string, error) {
	f.record(ctx, "Send")
	f.mu.Lock()
	f.gotWorkspace, f.gotMessage = workspaceID, msg
	f.mu.Unlock()
	return f.sendID, f.err
}

func (f *fakeWhatsAppWiringEngine) callCount(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == call {
			n++
		}
	}
	return n
}

type whatsappWiringCtxKey string

const whatsappWiringTestCtxKey whatsappWiringCtxKey = "whatsapp-wiring-test"

func whatsappWiringCheckErr(t *testing.T, err error, code string, status int) {
	t.Helper()
	te, ok := err.(*teamapi.Error)
	if !ok || te.Code != code || te.Status != status {
		t.Fatalf("error = %v, want %s/%d", err, code, status)
	}
}

func TestWhatsAppWiringAdapterDelegatesToFakeEngine(t *testing.T) {
	fake := &fakeWhatsAppWiringEngine{
		linkState: WhatsAppLinkState{Status: "waiting"},
		overview: WhatsAppOverview{
			Connections: []MessagingConnection{{WorkspaceID: "5511"}},
			Accounts:    []WhatsAppAccount{{WorkspaceID: "5511"}},
		},
		groups:   []WhatsAppGroup{{ID: "g1@g.us", Name: "G1"}},
		readOnly: []string{"5511999"},
		every:    []string{"g1@g.us"},
		sendID:   "msg-1",
	}
	a := NewWhatsAppEngineAdapter(fake)
	ctx := context.WithValue(context.Background(), whatsappWiringTestCtxKey, "trace-1")

	state, err := a.LinkStart(ctx, "code", "+5511999", true)
	if err != nil || state.Status != "waiting" {
		t.Fatalf("LinkStart = %+v, %v", state, err)
	}
	if fake.gotMethod != "code" || fake.gotPhone != "+5511999" || !fake.gotOwn {
		t.Fatalf("LinkStart args = %q %q %v", fake.gotMethod, fake.gotPhone, fake.gotOwn)
	}
	if got := fake.lastCtx.Value(whatsappWiringTestCtxKey); got != "trace-1" {
		t.Fatalf("LinkStart ctx value = %v, want the caller's ctx propagated", got)
	}

	if ov := a.Overview(); len(ov.Connections) != 1 || len(ov.Accounts) != 1 {
		t.Fatalf("Overview = %+v", ov)
	}
	if st := a.LinkState(); st.Status != "waiting" {
		t.Fatalf("LinkState = %+v", st)
	}
	a.LinkCancel()
	if fake.callCount("LinkCancel") != 1 {
		t.Fatal("LinkCancel not delegated")
	}
	if err := a.Disconnect(ctx, "5511"); err != nil || fake.gotWorkspace != "5511" {
		t.Fatalf("Disconnect = %v ws=%q", err, fake.gotWorkspace)
	}
	if err := a.Reconnect(ctx, "5511"); err != nil {
		t.Fatalf("Reconnect = %v", err)
	}
	groups, err := a.Groups(ctx, "5511")
	if err != nil || len(groups) != 1 || groups[0].ID != "g1@g.us" {
		t.Fatalf("Groups = %v, %v", groups, err)
	}
	sender := WhatsAppSender{ID: "5511888", Kind: "contact", Name: "Ana"}
	if err := a.AddSender(ctx, "5511", sender); err != nil || fake.gotSender != sender {
		t.Fatalf("AddSender = %v sender=%+v", err, fake.gotSender)
	}
	if err := a.RemoveSender("5511", "5511888"); err != nil || fake.gotSenderID != "5511888" {
		t.Fatalf("RemoveSender = %v", err)
	}
	if err := a.AnswerRequest(ctx, "5511", "ABC123", true); err != nil || fake.gotCode != "ABC123" || !fake.gotApprove {
		t.Fatalf("AnswerRequest = %v code=%q approve=%v", err, fake.gotCode, fake.gotApprove)
	}
	if err := a.SetOwnNumber(ctx, "5511", false); err != nil || fake.gotOwn {
		t.Fatalf("SetOwnNumber = %v own=%v", err, fake.gotOwn)
	}
	if err := a.SetEnabled("5511", true); err != nil || !fake.gotEnabled {
		t.Fatalf("SetEnabled(true) = %v enabled=%v", err, fake.gotEnabled)
	}
	if err := a.SetEnabled("5511", false); err != nil || fake.gotEnabled {
		t.Fatalf("SetEnabled(false) = %v enabled=%v", err, fake.gotEnabled)
	}
	if err := a.SetSenderReadOnly("5511", "5511888", true); err != nil || !fake.gotReadOnly || fake.gotSenderID != "5511888" {
		t.Fatalf("SetSenderReadOnly = %v flag=%v id=%q", err, fake.gotReadOnly, fake.gotSenderID)
	}
	if err := a.SetGroupEveryMessage("5511", "g1@g.us", true); err != nil || !fake.gotEvery || fake.gotGroupID != "g1@g.us" {
		t.Fatalf("SetGroupEveryMessage = %v flag=%v group=%q", err, fake.gotEvery, fake.gotGroupID)
	}
	ids, err := a.ReadOnlySenders("5511")
	if err != nil || len(ids) != 1 || ids[0] != "5511999" {
		t.Fatalf("ReadOnlySenders = %v, %v", ids, err)
	}
	ids, err = a.EveryMessageGroups("5511")
	if err != nil || len(ids) != 1 || ids[0] != "g1@g.us" {
		t.Fatalf("EveryMessageGroups = %v, %v", ids, err)
	}
	id, err := a.Send(ctx, "5511", OutgoingMessage{To: "5511888@s.whatsapp.net", Text: "hi"})
	if err != nil || id != "msg-1" || fake.gotMessage.Text != "hi" {
		t.Fatalf("Send = %q, %v (msg %+v)", id, err, fake.gotMessage)
	}

	// Engine errors pass through untouched (same *teamapi.Error).
	fake.err = errNotFound("whatsapp workspace not found")
	if err := a.SetEnabled("nope", true); err == nil {
		t.Fatal("SetEnabled with engine error succeeded")
	} else {
		whatsappWiringCheckErr(t, err, "not_found", 404)
	}
}

func TestWhatsAppWiringAdapterNilEngineHonest(t *testing.T) {
	for _, a := range []*WhatsAppEngineAdapter{nil, NewWhatsAppEngineAdapter(nil)} {
		ctx := context.Background()
		ov := a.Overview()
		if ov.Connections == nil || ov.Accounts == nil || len(ov.Connections) != 0 || len(ov.Accounts) != 0 {
			t.Fatalf("nil-engine Overview = %+v, want empty non-nil", ov)
		}
		if st := a.LinkState(); st.Status != "idle" {
			t.Fatalf("nil-engine LinkState = %+v, want idle", st)
		}
		a.LinkCancel() // no-op, must not panic

		// Bad method wins over unsupported (legacy/engine order).
		_, err := a.LinkStart(ctx, "smoke-signal", "", false)
		whatsappWiringCheckErr(t, err, "invalid_request", 400)
		_, err = a.LinkStart(ctx, "qr", "", false)
		whatsappWiringCheckErr(t, err, "unsupported", 400)

		notFoundOps := []func() error{
			func() error { return a.Disconnect(ctx, "ws-1") },
			func() error { _, err := a.Groups(ctx, "ws-1"); return err },
			func() error {
				return a.AddSender(ctx, "ws-1", WhatsAppSender{ID: "s1", Kind: "contact"})
			},
			func() error { return a.RemoveSender("ws-1", "s1") },
			func() error { return a.AnswerRequest(ctx, "ws-1", "ABC123", true) },
			func() error { return a.SetOwnNumber(ctx, "ws-1", true) },
			func() error { return a.SetEnabled("ws-1", true) },
			func() error { return a.SetSenderReadOnly("ws-1", "s1", true) },
			func() error { return a.SetGroupEveryMessage("ws-1", "g1@g.us", true) },
			func() error { _, err := a.ReadOnlySenders("ws-1"); return err },
			func() error { _, err := a.EveryMessageGroups("ws-1"); return err },
		}
		for i, op := range notFoundOps {
			if err := op(); err == nil {
				t.Fatalf("nil-engine op %d succeeded, want not_found", i)
			} else {
				whatsappWiringCheckErr(t, err, "not_found", 404)
			}
		}

		if err := a.Reconnect(ctx, "ws-1"); err == nil {
			t.Fatal("nil-engine Reconnect succeeded")
		} else {
			whatsappWiringCheckErr(t, err, "unsupported", 400)
		}
		if _, err := a.Send(ctx, "ws-1", OutgoingMessage{Text: "hi"}); err == nil {
			t.Fatal("nil-engine Send succeeded")
		} else {
			whatsappWiringCheckErr(t, err, "unsupported", 400)
		}
		if _, _, err := a.Orchestrator(); err == nil {
			t.Fatal("Orchestrator succeeded, want honest unsupported")
		} else {
			whatsappWiringCheckErr(t, err, "unsupported", 400)
		}
	}
}

func TestWhatsAppWiringAdapterOrchestratorStaysHonestWithEngine(t *testing.T) {
	a := NewWhatsAppEngineAdapter(&fakeWhatsAppWiringEngine{})
	if _, _, err := a.Orchestrator(); err == nil {
		t.Fatal("Orchestrator succeeded with an engine wired, want honest unsupported")
	} else {
		whatsappWiringCheckErr(t, err, "unsupported", 400)
	}
}

func TestWhatsAppWiringAdapterSetEngineSwap(t *testing.T) {
	ctx := context.Background()
	a := NewWhatsAppEngineAdapter(nil)
	if _, err := a.LinkStart(ctx, "qr", "", false); err == nil {
		t.Fatal("LinkStart before SetEngine succeeded")
	}

	fake := &fakeWhatsAppWiringEngine{linkState: WhatsAppLinkState{Status: "waiting"}}
	a.SetEngine(fake)
	state, err := a.LinkStart(ctx, "qr", "", false)
	if err != nil || state.Status != "waiting" || fake.callCount("LinkStart") != 1 {
		t.Fatalf("LinkStart after SetEngine = %+v, %v (calls %d)", state, err, fake.callCount("LinkStart"))
	}

	a.SetEngine(nil)
	if _, err := a.LinkStart(ctx, "qr", "", false); err == nil {
		t.Fatal("LinkStart after SetEngine(nil) succeeded")
	} else {
		whatsappWiringCheckErr(t, err, "unsupported", 400)
	}
	// SetEngine on a nil adapter is a safe no-op, not a panic.
	(*WhatsAppEngineAdapter)(nil).SetEngine(fake)
}

func TestWhatsAppWiringHandlers(t *testing.T) {
	fake := &fakeWhatsAppWiringEngine{
		linkState: WhatsAppLinkState{Status: "waiting"},
		overview:  WhatsAppOverview{Connections: []MessagingConnection{}, Accounts: []WhatsAppAccount{}},
		groups:    []WhatsAppGroup{{ID: "g1@g.us", Name: "G1"}},
		readOnly:  []string{"5511888"},
		every:     []string{"g1@g.us"},
	}
	a := NewWhatsAppEngineAdapter(fake)
	ctx := context.WithValue(context.Background(), whatsappWiringTestCtxKey, "trace-2")
	call := func(h teamapi.Handler, body string) (teamapi.Result, error) {
		return h(ctx, teamapi.Request{Method: "POST", Body: json.RawMessage(body)})
	}
	mustOK := func(name string, h teamapi.Handler, body string) teamapi.Result {
		t.Helper()
		res, err := call(h, body)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.Status != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", name, res.Status)
		}
		return res
	}

	mustOK("overview", whatsappWiringOverview(a), "")
	mustOK("link/state", whatsappWiringLinkState(a), "")
	res := mustOK("link/start", whatsappWiringLinkStart(a), `{"method":"code","phoneNumber":"+5511999","ownNumber":true}`)
	if state, ok := res.Body.(WhatsAppLinkState); !ok || state.Status != "waiting" {
		t.Fatalf("link/start body = %#v, want waiting state", res.Body)
	}
	if fake.gotMethod != "code" || fake.gotPhone != "+5511999" || !fake.gotOwn {
		t.Fatalf("link/start args = %q %q %v", fake.gotMethod, fake.gotPhone, fake.gotOwn)
	}
	if got := fake.lastCtx.Value(whatsappWiringTestCtxKey); got != "trace-2" {
		t.Fatalf("link/start ctx propagated = %v, want trace-2", got)
	}
	mustOK("link/cancel", whatsappWiringLinkCancel(a), "")
	mustOK("disconnect", whatsappWiringDisconnect(a), `{"workspaceId":"5511"}`)
	mustOK("reconnect", whatsappWiringReconnect(a), `{"workspaceId":"5511"}`)
	mustOK("enabled", whatsappWiringEnabled(a), `{"workspaceId":"5511","enabled":true}`)
	if !fake.gotEnabled {
		t.Fatal("enabled handler did not forward enabled=true")
	}
	mustOK("enabled off", whatsappWiringEnabled(a), `{"workspaceId":"5511","enabled":false}`)
	if fake.gotEnabled {
		t.Fatal("enabled handler did not forward enabled=false")
	}
	// Orchestrator stays the legacy honest refusal.
	if _, err := call(whatsappWiringOrchestrator(a), ""); err == nil {
		t.Fatal("orchestrator handler succeeded, want honest unsupported")
	} else {
		whatsappWiringCheckErr(t, err, "unsupported", 400)
	}
	res = mustOK("groups", whatsappWiringGroups(a), `{"workspaceId":"5511"}`)
	bodyJSON, _ := json.Marshal(res.Body)
	if !strings.Contains(string(bodyJSON), `"g1@g.us"`) {
		t.Fatalf("groups body = %s", bodyJSON)
	}
	mustOK("senders/add", whatsappWiringSenderAdd(a),
		`{"workspaceId":"5511","sender":{"id":"5511888","kind":"contact","name":"Ana"}}`)
	if fake.gotSender.ID != "5511888" || fake.gotSender.Kind != "contact" || fake.gotSender.Name != "Ana" {
		t.Fatalf("senders/add sender = %+v", fake.gotSender)
	}
	mustOK("senders/remove", whatsappWiringSenderRemove(a), `{"workspaceId":"5511","senderId":"5511888"}`)
	mustOK("requests/answer", whatsappWiringRequestAnswer(a), `{"workspaceId":"5511","code":"ABC123","approve":true}`)
	if fake.gotCode != "ABC123" || !fake.gotApprove {
		t.Fatalf("requests/answer args = %q %v", fake.gotCode, fake.gotApprove)
	}
	// gotOwn is true from link/start above; flip it both ways so
	// the assertion proves forwarding either direction.
	mustOK("own-number off", whatsappWiringOwnNumber(a), `{"workspaceId":"5511","ownNumber":false}`)
	if fake.gotOwn {
		t.Fatal("own-number handler did not forward ownNumber=false")
	}
	mustOK("own-number", whatsappWiringOwnNumber(a), `{"workspaceId":"5511","ownNumber":true}`)
	if !fake.gotOwn {
		t.Fatal("own-number handler did not forward ownNumber=true")
	}

	// whatsapp-read-only-v1: canonical fields and aliases.
	res = mustOK("read-only", whatsappWiringReadOnly(a), `{"workspaceId":"5511"}`)
	bodyJSON, _ = json.Marshal(res.Body)
	if !strings.Contains(string(bodyJSON), `"readOnly":["5511888"]`) {
		t.Fatalf("read-only body = %s", bodyJSON)
	}
	mustOK("read-only/update", whatsappWiringReadOnlyUpdate(a),
		`{"workspaceId":"5511","senderId":"5511888","readOnly":true}`)
	if !fake.gotReadOnly || fake.gotSenderID != "5511888" {
		t.Fatalf("read-only/update args = id %q flag %v", fake.gotSenderID, fake.gotReadOnly)
	}
	mustOK("read-only/update alias", whatsappWiringReadOnlyUpdate(a),
		`{"workspaceId":"5511","id":"5511777","enabled":false}`)
	if fake.gotReadOnly || fake.gotSenderID != "5511777" {
		t.Fatalf("read-only/update alias args = id %q flag %v", fake.gotSenderID, fake.gotReadOnly)
	}

	// whatsapp-every-message-v1: canonical fields and aliases.
	res = mustOK("every-message", whatsappWiringEveryMessage(a), `{"workspaceId":"5511"}`)
	bodyJSON, _ = json.Marshal(res.Body)
	if !strings.Contains(string(bodyJSON), `"everyMessage":["g1@g.us"]`) {
		t.Fatalf("every-message body = %s", bodyJSON)
	}
	mustOK("every-message/update", whatsappWiringEveryMessageUpdate(a),
		`{"workspaceId":"5511","groupId":"g2@g.us","everyMessage":true}`)
	if !fake.gotEvery || fake.gotGroupID != "g2@g.us" {
		t.Fatalf("every-message/update args = group %q flag %v", fake.gotGroupID, fake.gotEvery)
	}
	mustOK("every-message/update alias", whatsappWiringEveryMessageUpdate(a),
		`{"workspaceId":"5511","groupId":"g2@g.us","every":false}`)
	if fake.gotEvery {
		t.Fatal("every-message/update alias did not forward every=false")
	}
}

func TestWhatsAppWiringHandlersNilEngine(t *testing.T) {
	a := NewWhatsAppEngineAdapter(nil)
	call := func(h teamapi.Handler, body string) (teamapi.Result, error) {
		return h(context.Background(), teamapi.Request{Method: "POST", Body: json.RawMessage(body)})
	}

	// Empty-body honest shapes survive with no engine.
	res, err := call(whatsappWiringOverview(a), "")
	if err != nil || res.Status != http.StatusOK {
		t.Fatalf("overview = (%v, %v)", res, err)
	}
	if ov, ok := res.Body.(WhatsAppOverview); !ok || ov.Connections == nil || ov.Accounts == nil {
		t.Fatalf("overview body = %#v, want empty non-nil", res.Body)
	}
	res, err = call(whatsappWiringLinkState(a), "")
	if err != nil {
		t.Fatalf("link/state: %v", err)
	}
	if st, ok := res.Body.(WhatsAppLinkState); !ok || st.Status != "idle" {
		t.Fatalf("link/state body = %#v, want idle", res.Body)
	}
	res, err = call(whatsappWiringLinkCancel(a), "")
	if err != nil || res.Status != http.StatusOK {
		t.Fatalf("link/cancel = (%v, %v)", res, err)
	}

	// Workspace-scoped routes answer the legacy 404s.
	_, err = call(whatsappWiringGroups(a), `{"workspaceId":"ws-unknown"}`)
	whatsappWiringCheckErr(t, err, "not_found", 404)
	_, err = call(whatsappWiringDisconnect(a), `{"workspaceId":"ws-unknown"}`)
	whatsappWiringCheckErr(t, err, "not_found", 404)
	_, err = call(whatsappWiringReadOnly(a), `{"workspaceId":"ws-unknown"}`)
	whatsappWiringCheckErr(t, err, "not_found", 404)
	_, err = call(whatsappWiringEveryMessageUpdate(a), `{"workspaceId":"ws-unknown","groupId":"g@g.us","everyMessage":true}`)
	whatsappWiringCheckErr(t, err, "not_found", 404)
}

func TestWhatsAppWiringHandlersMalformed(t *testing.T) {
	a := NewWhatsAppEngineAdapter(&fakeWhatsAppWiringEngine{})
	call := func(h teamapi.Handler, body string) error {
		_, err := h(context.Background(), teamapi.Request{Method: "POST", Body: json.RawMessage(body)})
		return err
	}
	cases := []struct {
		name string
		h    teamapi.Handler
		body string
	}{
		{"link/start missing ownNumber", whatsappWiringLinkStart(a), `{"method":"qr"}`},
		{"link/start missing method", whatsappWiringLinkStart(a), `{"ownNumber":false}`},
		{"senders/add missing sender", whatsappWiringSenderAdd(a), `{"workspaceId":"5511"}`},
		{"senders/add oversized name", whatsappWiringSenderAdd(a),
			`{"workspaceId":"5511","sender":{"id":"s1","kind":"contact","name":"` + strings.Repeat("n", 300) + `"}}`},
		{"read-only missing workspaceId", whatsappWiringReadOnly(a), `{}`},
		{"read-only/update missing flag", whatsappWiringReadOnlyUpdate(a), `{"workspaceId":"5511","senderId":"s1"}`},
		{"read-only/update non-bool flag", whatsappWiringReadOnlyUpdate(a), `{"workspaceId":"5511","senderId":"s1","readOnly":"yes"}`},
		{"every-message/update missing group", whatsappWiringEveryMessageUpdate(a), `{"workspaceId":"5511","everyMessage":true}`},
		{"every-message/update missing flag", whatsappWiringEveryMessageUpdate(a), `{"workspaceId":"5511","groupId":"g@g.us"}`},
		{"non-object body", whatsappWiringOverview(a), `[1,2]`},
	}
	for _, tc := range cases {
		if err := call(tc.h, tc.body); err == nil {
			t.Fatalf("%s succeeded, want invalid_request", tc.name)
		} else {
			whatsappWiringCheckErr(t, err, "invalid_request", 400)
		}
	}

	// Engine errors propagate with their code intact.
	fake := &fakeWhatsAppWiringEngine{err: errNotFound("whatsapp workspace not found")}
	af := NewWhatsAppEngineAdapter(fake)
	if err := call(whatsappWiringGroups(af), `{"workspaceId":"nope"}`); err == nil {
		t.Fatal("groups with engine 404 succeeded")
	} else {
		whatsappWiringCheckErr(t, err, "not_found", 404)
	}
}

func TestWhatsAppWiringEngineFlagGetters(t *testing.T) {
	e := &WhatsAppEngine{accounts: map[string]*whatsappAccountState{
		"5511": {
			readOnly:     map[string]bool{"b-sender": true, "a-sender": true, "off": false},
			everyMessage: map[string]bool{"g2@g.us": true, "g1@g.us": true},
		},
		"5522": {}, // nil flag maps: empty, non-nil
	}}

	ids, err := e.ReadOnlySenders("5511")
	if err != nil || len(ids) != 2 || ids[0] != "a-sender" || ids[1] != "b-sender" {
		t.Fatalf("ReadOnlySenders = %v, %v, want sorted [a-sender b-sender]", ids, err)
	}
	groups, err := e.EveryMessageGroups("5511")
	if err != nil || len(groups) != 2 || groups[0] != "g1@g.us" || groups[1] != "g2@g.us" {
		t.Fatalf("EveryMessageGroups = %v, %v, want sorted [g1@g.us g2@g.us]", groups, err)
	}
	ids, err = e.ReadOnlySenders("5522")
	if err != nil || ids == nil || len(ids) != 0 {
		t.Fatalf("ReadOnlySenders(nil maps) = %v, %v, want empty non-nil", ids, err)
	}
	if _, err := e.ReadOnlySenders("unknown"); err == nil {
		t.Fatal("ReadOnlySenders(unknown) succeeded")
	} else {
		whatsappWiringCheckErr(t, err, "not_found", 404)
	}
	if _, err := e.EveryMessageGroups("unknown"); err == nil {
		t.Fatal("EveryMessageGroups(unknown) succeeded")
	} else {
		whatsappWiringCheckErr(t, err, "not_found", 404)
	}
}

func TestWhatsAppWiringExtraRoutes(t *testing.T) {
	routes := whatsappWiringExtraRoutes(NewWhatsAppEngineAdapter(nil))
	if len(routes) != 4 {
		t.Fatalf("extra routes = %d, want 4", len(routes))
	}
	want := []struct {
		pattern    string
		capability string
	}{
		{"/v1/admin/connectors/whatsapp/read-only", CapabilityWhatsAppReadOnly},
		{"/v1/admin/connectors/whatsapp/read-only/update", CapabilityWhatsAppReadOnly},
		{"/v1/admin/connectors/whatsapp/every-message", CapabilityWhatsAppEveryMessage},
		{"/v1/admin/connectors/whatsapp/every-message/update", CapabilityWhatsAppEveryMessage},
	}
	for i, route := range routes {
		if route.Method != "POST" || route.Pattern != want[i].pattern || route.Capability != want[i].capability {
			t.Errorf("route %d = %s %s (%s), want POST %s (%s)", i, route.Method, route.Pattern, route.Capability, want[i].pattern, want[i].capability)
		}
		if route.Handler == nil {
			t.Errorf("route %s has no handler", route.Pattern)
		}
	}
	if CapabilityWhatsAppReadOnly != "whatsapp-read-only-v1" || CapabilityWhatsAppEveryMessage != "whatsapp-every-message-v1" {
		t.Fatalf("capability names = %q / %q", CapabilityWhatsAppReadOnly, CapabilityWhatsAppEveryMessage)
	}
}
