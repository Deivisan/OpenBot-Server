package connectors

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// fakeWhatsAppTransport is a hermetic WhatsAppTransport: sessions
// record every call and emit scripted events synchronously from the
// test goroutine. It stands in for the future whatsmeow adapter
// (whatsapp_transport.go header lists the surface it implements).
type fakeWhatsAppTransport struct {
	mu sync.Mutex

	// scripted at Open time
	identityNumber string
	identityLID    string
	identityName   string
	identityOK     bool
	pairingCode    string
	pairingErr     error
	registered     []string
	groups         []WhatsAppGroup
	media          map[string][]byte

	sessions []*fakeWhatsAppSession
	deleted  []string
	openErr  error
}

func newFakeWhatsAppTransport() *fakeWhatsAppTransport {
	return &fakeWhatsAppTransport{
		identityNumber: testWhatsAppNumber,
		identityName:   "Deivi",
		identityOK:     true,
		pairingCode:    "AB-CD 2345",
		media:          map[string][]byte{},
	}
}

const (
	testWhatsAppNumber   = "5511987654321"
	testWhatsAppContact  = "5511911111111"
	testWhatsAppStranger = "5511922222222"
	testWhatsAppGroupJID = "120363012345678901@g.us"
)

func (f *fakeWhatsAppTransport) Open(_ context.Context, storeID string, storeKey []byte, pairing bool, events WhatsAppSessionEvents) (WhatsAppLinkSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.openErr != nil {
		return nil, f.openErr
	}
	session := &fakeWhatsAppSession{
		transport:  f,
		storeID:    storeID,
		key:        append([]byte(nil), storeKey...),
		pairing:    pairing,
		events:     events,
		number:     f.identityNumber,
		lid:        f.identityLID,
		name:       f.identityName,
		identityOK: f.identityOK,
		ownPosts:   map[string]bool{},
	}
	f.sessions = append(f.sessions, session)
	return session, nil
}

func (f *fakeWhatsAppTransport) DeleteStore(storeID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, storeID)
	return nil
}

func (f *fakeWhatsAppTransport) lastSession(t *testing.T) *fakeWhatsAppSession {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sessions) == 0 {
		t.Fatal("no whatsapp session opened")
	}
	return f.sessions[len(f.sessions)-1]
}

func (f *fakeWhatsAppTransport) sessionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sessions)
}

func (f *fakeWhatsAppTransport) deletedStores() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

// fakeWhatsAppSession records calls and replays scripted events.
type fakeWhatsAppSession struct {
	transport *fakeWhatsAppTransport
	storeID   string
	key       []byte
	pairing   bool
	events    WhatsAppSessionEvents

	number     string
	lid        string
	name       string
	identityOK bool

	mu              sync.Mutex
	started         bool
	codeLink        bool
	stopped         bool
	loggedOut       bool
	reconnected     int
	pairingRequests []string
	sent            []fakeWhatsAppSent
	mediaSent       []fakeWhatsAppMediaSent
	reactions       []fakeWhatsAppReaction
	ownPosts        map[string]bool
	nextID          int
	sendErr         error
}

type fakeWhatsAppSent struct {
	jid  string
	text string
	opts WhatsAppSendOptions
	id   string
}

type fakeWhatsAppMediaSent struct {
	jid   string
	media WhatsAppMedia
	id    string
}

type fakeWhatsAppReaction struct {
	jid       string
	messageID string
	emoji     string
}

func (s *fakeWhatsAppSession) Start(_ context.Context, codeLink bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = true
	s.codeLink = codeLink
	return nil
}

func (s *fakeWhatsAppSession) Stop(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	return nil
}

func (s *fakeWhatsAppSession) Logout(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loggedOut = true
	s.stopped = true
	return nil
}

func (s *fakeWhatsAppSession) Reconnect(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reconnected++
	return nil
}

func (s *fakeWhatsAppSession) RequestPairingCode(_ context.Context, phoneNumber string) (string, error) {
	s.mu.Lock()
	s.pairingRequests = append(s.pairingRequests, phoneNumber)
	s.mu.Unlock()
	s.transport.mu.Lock()
	defer s.transport.mu.Unlock()
	if s.transport.pairingErr != nil {
		return "", s.transport.pairingErr
	}
	return s.transport.pairingCode, nil
}

func (s *fakeWhatsAppSession) Identity() (string, string, string, bool) {
	return s.number, s.lid, s.name, s.identityOK
}

func (s *fakeWhatsAppSession) IsOwnPost(messageID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ownPosts[messageID]
}

func (s *fakeWhatsAppSession) SendText(_ context.Context, jid, text string, opts WhatsAppSendOptions) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendErr != nil {
		return "", s.sendErr
	}
	s.nextID++
	id := fmt.Sprintf("sent-%d", s.nextID)
	s.sent = append(s.sent, fakeWhatsAppSent{jid: jid, text: text, opts: opts, id: id})
	return id, nil
}

func (s *fakeWhatsAppSession) SendMedia(_ context.Context, jid string, media WhatsAppMedia) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendErr != nil {
		return "", s.sendErr
	}
	s.nextID++
	id := fmt.Sprintf("sent-%d", s.nextID)
	media.Data = append([]byte(nil), media.Data...)
	s.mediaSent = append(s.mediaSent, fakeWhatsAppMediaSent{jid: jid, media: media, id: id})
	return id, nil
}

func (s *fakeWhatsAppSession) DownloadMedia(_ context.Context, ref string, maxBytes int64) ([]byte, error) {
	s.transport.mu.Lock()
	defer s.transport.mu.Unlock()
	data, ok := s.transport.media[ref]
	if !ok {
		return nil, errors.New("fake: unknown media ref")
	}
	if int64(len(data)) > maxBytes {
		return data[:maxBytes], nil
	}
	return append([]byte(nil), data...), nil
}

func (s *fakeWhatsAppSession) React(_ context.Context, jid, messageID, emoji string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reactions = append(s.reactions, fakeWhatsAppReaction{jid: jid, messageID: messageID, emoji: emoji})
	return nil
}

func (s *fakeWhatsAppSession) Groups(context.Context) ([]WhatsAppGroup, error) {
	s.transport.mu.Lock()
	defer s.transport.mu.Unlock()
	return append([]WhatsAppGroup(nil), s.transport.groups...), nil
}

// RegisteredNumbers implements WhatsAppNumberRegistry: the scripted
// existing user parts among the requested forms.
func (s *fakeWhatsAppSession) RegisteredNumbers(_ context.Context, numbers []string) ([]string, error) {
	s.transport.mu.Lock()
	defer s.transport.mu.Unlock()
	var out []string
	for _, n := range numbers {
		for _, existing := range s.transport.registered {
			if existing == n {
				out = append(out, n)
			}
		}
	}
	return out, nil
}

// emit helpers drive the engine callbacks synchronously, like the
// adapter read loop would.
func (s *fakeWhatsAppSession) emitQR(qr string) {
	if s.events.OnQR != nil {
		s.events.OnQR(qr)
	}
}

func (s *fakeWhatsAppSession) emitState(state WhatsAppConnState) {
	if s.events.OnState != nil {
		s.events.OnState(state)
	}
}

func (s *fakeWhatsAppSession) emitMessage(msg WhatsAppInboundMessage) {
	if s.events.OnMessage != nil {
		s.events.OnMessage(msg)
	}
}

func (s *fakeWhatsAppSession) sentSnapshot() []fakeWhatsAppSent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fakeWhatsAppSent(nil), s.sent...)
}

func (s *fakeWhatsAppSession) mediaSnapshot() []fakeWhatsAppMediaSent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fakeWhatsAppMediaSent(nil), s.mediaSent...)
}

func (s *fakeWhatsAppSession) reactionSnapshot() []fakeWhatsAppReaction {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fakeWhatsAppReaction(nil), s.reactions...)
}

func (s *fakeWhatsAppSession) isStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

// newFakeWhatsAppEngine builds an engine over the fake transport
// with a memory credential store; the engine shuts down at cleanup.
func newFakeWhatsAppEngine(t *testing.T, configure func(*WhatsAppEngineOptions, *fakeWhatsAppTransport)) (*WhatsAppEngine, *fakeWhatsAppTransport, *MemoryMessagingCredentialStore) {
	t.Helper()
	transport := newFakeWhatsAppTransport()
	store := &MemoryMessagingCredentialStore{}
	opts := WhatsAppEngineOptions{Transport: transport, Credentials: store}
	if configure != nil {
		configure(&opts, transport)
	}
	engine := NewWhatsAppEngine(context.Background(), opts)
	t.Cleanup(func() {
		_ = engine.Shutdown(context.Background())
	})
	return engine, transport, store
}

// waitForWhatsApp polls cond until it holds or the deadline passes
// (engine turns/finishes run on tracked goroutines).
func waitForWhatsApp(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

// linkWhatsApp drives a QR link to completion and returns the
// promoted session.
func linkWhatsApp(t *testing.T, engine *WhatsAppEngine, transport *fakeWhatsAppTransport, ownNumber bool) *fakeWhatsAppSession {
	t.Helper()
	ctx := context.Background()
	state, err := engine.LinkStart(ctx, "qr", "", ownNumber)
	if err != nil {
		t.Fatalf("LinkStart: %v", err)
	}
	if state.Status != "waiting" {
		t.Fatalf("LinkStart state = %+v, want waiting", state)
	}
	session := transport.lastSession(t)
	session.emitQR("qr-payload")
	session.emitState(WhatsAppConnOpen)
	waitForWhatsApp(t, "link to finish", func() bool {
		return engine.LinkState().Status == "linked"
	})
	// The welcome send is dispatched async; let it land.
	waitForWhatsApp(t, "welcome send", func() bool {
		return len(session.sentSnapshot()) >= 1
	})
	return session
}

func TestWhatsAppLinkStartNoTransportHonest(t *testing.T) {
	engine := NewWhatsAppEngine(context.Background(), WhatsAppEngineOptions{})
	defer func() { _ = engine.Shutdown(context.Background()) }()

	if _, err := engine.LinkStart(context.Background(), "carrier-pigeon", "", false); err == nil {
		t.Fatal("invalid method accepted")
	} else {
		var te *teamapi.Error
		if !errors.As(err, &te) || te.Code != "invalid_request" {
			t.Fatalf("invalid method error = %v, want invalid_request", err)
		}
	}
	if _, err := engine.LinkStart(context.Background(), "qr", "", false); err == nil {
		t.Fatal("link start with no transport accepted")
	} else {
		var te *teamapi.Error
		if !errors.As(err, &te) || te.Code != "unsupported" {
			t.Fatalf("no-transport error = %v, want unsupported", err)
		}
	}
	if state := engine.LinkState(); state.Status != "idle" {
		t.Fatalf("state = %+v, want idle", state)
	}
}

func TestWhatsAppLinkQRFlow(t *testing.T) {
	engine, transport, store := newFakeWhatsAppEngine(t, nil)
	ctx := context.Background()

	state, err := engine.LinkStart(ctx, "qr", "", true)
	if err != nil {
		t.Fatalf("LinkStart: %v", err)
	}
	if state.Status != "waiting" || state.QR != nil {
		t.Fatalf("initial state = %+v, want waiting without qr", state)
	}
	session := transport.lastSession(t)
	if !session.pairing {
		t.Fatal("session opened without pairing=true")
	}
	session.mu.Lock()
	started, codeLink := session.started, session.codeLink
	session.mu.Unlock()
	if !started || codeLink {
		t.Fatalf("session started=%v codeLink=%v, want started without codeLink", started, codeLink)
	}
	if len(session.key) != 32 {
		t.Fatalf("store key = %d bytes, want 32", len(session.key))
	}

	session.emitQR("qr-first")
	if got := engine.LinkState(); got.QR == nil || *got.QR != "qr-first" {
		t.Fatalf("state after QR = %+v, want qr-first", got)
	}
	session.emitQR("qr-second")
	if got := engine.LinkState(); got.QR == nil || *got.QR != "qr-second" {
		t.Fatalf("state after rotation = %+v, want qr-second (latest wins)", got)
	}

	session.emitState(WhatsAppConnOpen)
	waitForWhatsApp(t, "linked state", func() bool {
		return engine.LinkState().Status == "linked"
	})
	state = engine.LinkState()
	if state.WorkspaceID == nil || *state.WorkspaceID != testWhatsAppNumber {
		t.Fatalf("linked workspaceId = %+v, want %s", state.WorkspaceID, testWhatsAppNumber)
	}
	if state.QR != nil || state.Code != nil || state.Error != nil {
		t.Fatalf("linked state carries leftovers: %+v", state)
	}

	overview := engine.Overview()
	if len(overview.Connections) != 1 || len(overview.Accounts) != 1 {
		t.Fatalf("overview = %+v, want 1 connection + 1 account", overview)
	}
	conn := overview.Connections[0]
	if conn.WorkspaceID != testWhatsAppNumber || conn.State != "connected" || !conn.Enabled {
		t.Fatalf("connection = %+v", conn)
	}
	wantName := "Deivi (+" + strings.Repeat("•", len(testWhatsAppNumber)-4) + testWhatsAppNumber[len(testWhatsAppNumber)-4:] + ")"
	if conn.WorkspaceName != wantName {
		t.Fatalf("workspaceName = %q, want %q", conn.WorkspaceName, wantName)
	}
	if overview.Accounts[0].OwnNumber != true {
		t.Fatalf("account ownNumber = false, want true: %+v", overview.Accounts[0])
	}

	// Credentials sealed under the Go key with the Bun field names.
	values, err := store.LoadCredentials(ctx)
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	record := values["whatsapp:"+testWhatsAppNumber]
	if record["storeId"] != session.storeID || record["ownNumber"] != "1" || record["workspaceId"] != testWhatsAppNumber {
		t.Fatalf("sealed record = %+v", record)
	}
	key, derr := base64.StdEncoding.DecodeString(record["whatsappStoreKey"])
	if derr != nil || string(key) != string(session.key) {
		t.Fatalf("sealed key mismatch: %v", derr)
	}

	// The welcome goes to the own chat with the own-number text.
	waitForWhatsApp(t, "welcome", func() bool { return len(session.sentSnapshot()) == 1 })
	sent := session.sentSnapshot()[0]
	if sent.jid != whatsappUserJID(testWhatsAppNumber) {
		t.Fatalf("welcome jid = %q, want own chat", sent.jid)
	}
	if !strings.Contains(sent.text, "Write here to ask your agents.") {
		t.Fatalf("welcome text = %q, want the own-number welcome", sent.text)
	}
}

func TestWhatsAppLinkCodeFlow(t *testing.T) {
	engine, transport, _ := newFakeWhatsAppEngine(t, nil)
	ctx := context.Background()
	transport.mu.Lock()
	transport.pairingCode = "ab-cd 2345"
	transport.mu.Unlock()

	state, err := engine.LinkStart(ctx, "code", testWhatsAppNumber, false)
	if err != nil {
		t.Fatalf("LinkStart: %v", err)
	}
	if state.Status != "waiting" {
		t.Fatalf("state = %+v, want waiting", state)
	}
	session := transport.lastSession(t)
	session.emitQR("qr-payload")
	waitForWhatsApp(t, "pairing code in state", func() bool {
		return engine.LinkState().Code != nil
	})
	state = engine.LinkState()
	if *state.Code != "ABCD2345" {
		t.Fatalf("code = %q, want cleaned ABCD2345", *state.Code)
	}
	if state.QR != nil {
		t.Fatalf("code mode exposed the QR: %+v", state)
	}
	// A second QR must not re-request the code (Bun codeRequested).
	session.emitQR("qr-again")
	session.mu.Lock()
	requests := append([]string(nil), session.pairingRequests...)
	codeLink := session.codeLink
	session.mu.Unlock()
	if len(requests) != 1 || requests[0] != testWhatsAppNumber {
		t.Fatalf("pairing code requests = %v, want one for the typed number", requests)
	}
	if !codeLink {
		t.Fatal("session started without codeLink identity")
	}

	session.emitState(WhatsAppConnOpen)
	waitForWhatsApp(t, "linked", func() bool { return engine.LinkState().Status == "linked" })
	waitForWhatsApp(t, "welcome", func() bool { return len(session.sentSnapshot()) == 1 })
	if text := session.sentSnapshot()[0].text; !strings.Contains(text, "A new person gets a code") {
		t.Fatalf("welcome = %q, want the dedicated-number welcome", text)
	}
	if engine.Overview().Accounts[0].OwnNumber {
		t.Fatal("dedicated link recorded ownNumber=true")
	}
}

func TestWhatsAppLinkFailures(t *testing.T) {
	cases := []struct {
		name      string
		emit      WhatsAppConnState
		identity  bool
		wantError string
	}{
		{name: "logged out", emit: WhatsAppConnLoggedOut, identity: true, wantError: "refused"},
		{name: "replaced", emit: WhatsAppConnReplaced, identity: true, wantError: "refused"},
		{name: "unreachable", emit: WhatsAppConnUnreachable, identity: true, wantError: "unavailable"},
		{name: "stopped", emit: WhatsAppConnStopped, identity: true, wantError: "timeout"},
		{name: "open without identity", emit: WhatsAppConnOpen, identity: false, wantError: "refused"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine, transport, _ := newFakeWhatsAppEngine(t, func(_ *WhatsAppEngineOptions, tr *fakeWhatsAppTransport) {
				tr.identityOK = tc.identity
			})
			if _, err := engine.LinkStart(context.Background(), "qr", "", false); err != nil {
				t.Fatalf("LinkStart: %v", err)
			}
			session := transport.lastSession(t)
			session.emitQR("qr-payload")
			session.emitState(tc.emit)
			waitForWhatsApp(t, "failed state", func() bool {
				return engine.LinkState().Status == "failed"
			})
			state := engine.LinkState()
			if state.Error == nil || *state.Error != tc.wantError {
				t.Fatalf("error = %+v, want %q", state.Error, tc.wantError)
			}
			if state.QR != nil {
				t.Fatalf("failed state kept the QR: %+v", state)
			}
			if !session.isStopped() {
				t.Fatal("failed link session not stopped")
			}
			deleted := transport.deletedStores()
			if len(deleted) != 1 || deleted[0] != session.storeID {
				t.Fatalf("deleted stores = %v, want [%s]", deleted, session.storeID)
			}
			if len(engine.Overview().Accounts) != 0 {
				t.Fatalf("failed link created an account: %+v", engine.Overview())
			}
		})
	}
}

func TestWhatsAppLinkTimeout(t *testing.T) {
	engine, transport, _ := newFakeWhatsAppEngine(t, func(opts *WhatsAppEngineOptions, _ *fakeWhatsAppTransport) {
		opts.LinkTimeout = 60 * time.Millisecond
	})
	if _, err := engine.LinkStart(context.Background(), "qr", "", false); err != nil {
		t.Fatalf("LinkStart: %v", err)
	}
	session := transport.lastSession(t)
	waitForWhatsApp(t, "timeout failure", func() bool {
		state := engine.LinkState()
		return state.Status == "failed" && state.Error != nil && *state.Error == "timeout"
	})
	if !session.isStopped() {
		t.Fatal("timed-out link session not stopped")
	}
	if deleted := transport.deletedStores(); len(deleted) != 1 || deleted[0] != session.storeID {
		t.Fatalf("deleted stores = %v, want the link store", deleted)
	}
}

func TestWhatsAppLinkCancel(t *testing.T) {
	engine, transport, _ := newFakeWhatsAppEngine(t, nil)
	ctx := context.Background()
	if _, err := engine.LinkStart(ctx, "qr", "", false); err != nil {
		t.Fatalf("LinkStart: %v", err)
	}
	session := transport.lastSession(t)
	session.emitQR("qr-payload")
	engine.LinkCancel()
	if state := engine.LinkState(); state.Status != "idle" || state.QR != nil {
		t.Fatalf("after cancel = %+v, want idle without QR", state)
	}
	if !session.isStopped() {
		t.Fatal("cancelled session not stopped")
	}
	if deleted := transport.deletedStores(); len(deleted) != 1 || deleted[0] != session.storeID {
		t.Fatalf("deleted stores = %v, want the link store", deleted)
	}
	// Late events from the cancelled session are generation-guarded.
	session.emitQR("late")
	session.emitState(WhatsAppConnOpen)
	if state := engine.LinkState(); state.Status != "idle" {
		t.Fatalf("late events changed the state: %+v", state)
	}
	if len(engine.Overview().Accounts) != 0 {
		t.Fatal("cancelled link created an account")
	}
}

func TestWhatsAppLinkSecondStartCancelsFirst(t *testing.T) {
	engine, transport, _ := newFakeWhatsAppEngine(t, nil)
	ctx := context.Background()
	if _, err := engine.LinkStart(ctx, "qr", "", false); err != nil {
		t.Fatalf("LinkStart A: %v", err)
	}
	first := transport.lastSession(t)
	first.emitQR("qr-a")
	if _, err := engine.LinkStart(ctx, "qr", "", false); err != nil {
		t.Fatalf("LinkStart B: %v", err)
	}
	second := transport.lastSession(t)
	if second == first {
		t.Fatal("second start reused the first session")
	}
	if !first.isStopped() {
		t.Fatal("replaced link session not stopped")
	}
	second.emitQR("qr-b")
	if got := engine.LinkState(); got.QR == nil || *got.QR != "qr-b" {
		t.Fatalf("state = %+v, want qr-b", got)
	}
	// The replaced link's late QR is dropped.
	first.emitQR("qr-a-late")
	if got := engine.LinkState(); got.QR == nil || *got.QR != "qr-b" {
		t.Fatalf("stale QR overwrote state: %+v", got)
	}
}

func TestWhatsAppLoadRestoresLinkedAccount(t *testing.T) {
	store := &MemoryMessagingCredentialStore{}
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	err := store.SaveCredentials(context.Background(), "whatsapp:"+testWhatsAppNumber, map[string]string{
		"whatsappStoreKey": base64.StdEncoding.EncodeToString(key),
		"storeId":          "store-restored",
		"ownNumber":        "0",
		"workspaceId":      testWhatsAppNumber,
	})
	if err != nil {
		t.Fatalf("seed credentials: %v", err)
	}
	transport := newFakeWhatsAppTransport()
	engine := NewWhatsAppEngine(context.Background(), WhatsAppEngineOptions{Transport: transport, Credentials: store})
	defer func() { _ = engine.Shutdown(context.Background()) }()

	if err := engine.Load(context.Background()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if transport.sessionCount() != 1 {
		t.Fatalf("sessions = %d, want 1 restored", transport.sessionCount())
	}
	session := transport.lastSession(t)
	if session.storeID != "store-restored" || session.pairing {
		t.Fatalf("restored session = store %q pairing %v", session.storeID, session.pairing)
	}
	if string(session.key) != string(key) {
		t.Fatal("restored session key mismatch")
	}
	session.mu.Lock()
	started := session.started
	session.mu.Unlock()
	if !started {
		t.Fatal("restored session not started")
	}
	overview := engine.Overview()
	if len(overview.Accounts) != 1 || overview.Accounts[0].OwnNumber {
		t.Fatalf("restored overview = %+v, want one dedicated account", overview)
	}
	// State replays through the session events (Bun startConnection).
	session.emitState(WhatsAppConnOpen)
	if got := engine.Overview().Connections[0].State; got != "connected" {
		t.Fatalf("connection state after open = %q, want connected", got)
	}
	session.emitState(WhatsAppConnLoggedOut)
	if got := engine.Overview().Connections[0].State; got != "invalid_token" {
		t.Fatalf("connection state after logout = %q, want invalid_token", got)
	}
	session.emitState(WhatsAppConnStopped)
	if got := engine.Overview().Connections[0].State; got != "invalid_token" {
		t.Fatalf("stopped must not dispatch a state, got %q", got)
	}
}

func TestWhatsAppDisconnectCleanup(t *testing.T) {
	engine, transport, store := newFakeWhatsAppEngine(t, nil)
	ctx := context.Background()
	session := linkWhatsApp(t, engine, transport, false)

	if err := engine.Disconnect(ctx, testWhatsAppNumber); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	session.mu.Lock()
	loggedOut, stopped := session.loggedOut, session.stopped
	session.mu.Unlock()
	if !loggedOut || !stopped {
		t.Fatalf("disconnect loggedOut=%v stopped=%v, want both", loggedOut, stopped)
	}
	deleted := transport.deletedStores()
	if len(deleted) != 1 || deleted[0] != session.storeID {
		t.Fatalf("deleted stores = %v, want [%s]", deleted, session.storeID)
	}
	values, _ := store.LoadCredentials(ctx)
	if _, ok := values["whatsapp:"+testWhatsAppNumber]; ok {
		t.Fatalf("credentials survived disconnect: %+v", values)
	}
	if overview := engine.Overview(); len(overview.Accounts) != 0 || len(overview.Connections) != 0 {
		t.Fatalf("overview after disconnect = %+v, want empty", overview)
	}
	if err := engine.Disconnect(ctx, testWhatsAppNumber); err == nil {
		t.Fatal("second disconnect accepted")
	} else {
		var te *teamapi.Error
		if !errors.As(err, &te) || te.Code != "not_found" {
			t.Fatalf("second disconnect error = %v, want not_found", err)
		}
	}
}
