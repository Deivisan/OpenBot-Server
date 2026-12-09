package e2e

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/remote"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// remoteTestAccount is the Account the production glue consumes in the
// live test: tickets come from the fake Signal (fresh per call), and
// client tickets verify ES256 against the fake JWKS over HTTP (stdlib
// only), mirroring the harness Host.verifyTicket.
type remoteTestAccount struct {
	mu        sync.Mutex
	fake      *FakeSignal
	hostID    string
	priv      ed25519.PrivateKey
	pubPEM    string
	tickets   int
	failedURL []string
	jwks      map[string]any
}

func newRemoteTestAccount(t *testing.T, fake *FakeSignal, hostID string) *remoteTestAccount {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("account key: %v", err)
	}
	return &remoteTestAccount{
		fake:   fake,
		hostID: hostID,
		priv:   priv,
		pubPEM: webrtc.SPKIPEM(priv.Public().(ed25519.PublicKey)),
	}
}

func (a *remoteTestAccount) State() string { return "signed_in" }

func (a *remoteTestAccount) HostID() string { return a.hostID }

func (a *remoteTestAccount) HostName() string { return "SimHost" }

func (a *remoteTestAccount) OwnerID() string { return "owner-1" }

func (a *remoteTestAccount) DevicePublicKey() string { return a.pubPEM }

func (a *remoteTestAccount) Register(ctx context.Context) (string, error) {
	return "machine-token-test", nil
}

func (a *remoteTestAccount) MachineToken(ctx context.Context) (string, error) {
	return "machine-token-test", nil
}

func (a *remoteTestAccount) IssueTicket(ctx context.Context, failedSignalURL string) (string, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tickets++
	if failedSignalURL != "" {
		a.failedURL = append(a.failedURL, failedSignalURL)
	}
	ticket, err := a.fake.HostTicket()
	if err != nil {
		return "", "", err
	}
	return a.fake.WSURL(), ticket, nil
}

func (a *remoteTestAccount) VerifyClientTicket(ctx context.Context, ticket string) (map[string]any, error) {
	a.mu.Lock()
	jwks := a.jwks
	a.mu.Unlock()
	if jwks == nil {
		resp, err := http.Get(a.fake.HTTPURL() + "/.well-known/jwks.json")
		if err != nil {
			return nil, fmt.Errorf("e2e: fetch JWKS: %w", err)
		}
		defer resp.Body.Close()
		var decoded map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
			return nil, fmt.Errorf("e2e: decode JWKS: %w", err)
		}
		a.mu.Lock()
		a.jwks = decoded
		jwks = decoded
		a.mu.Unlock()
	}
	parts := strings.Split(ticket, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("e2e: ticket not three parts")
	}
	hb, err := b64urlDecode(parts[0])
	if err != nil {
		return nil, fmt.Errorf("e2e: ticket header: %w", err)
	}
	var header map[string]any
	if err := json.Unmarshal(hb, &header); err != nil {
		return nil, fmt.Errorf("e2e: ticket header json: %w", err)
	}
	kid, _ := header["kid"].(string)
	pub, err := jwksPublicKey(jwks, kid)
	if err != nil {
		return nil, err
	}
	return verifyES256(ticket, pub)
}

func (a *remoteTestAccount) HostPrivateKey() (ed25519.PrivateKey, error) {
	return a.priv, nil
}

// Messaging authorize is not exercised by the remote e2e harness.
func (a *remoteTestAccount) AuthorizeSlack(ctx context.Context, hostNonce, hostPublicKey string) (string, error) {
	return "", errors.New("messaging authorize not supported by test account")
}
func (a *remoteTestAccount) AuthorizeDiscord(ctx context.Context, hostNonce, hostPublicKey string) (string, error) {
	return "", errors.New("messaging authorize not supported by test account")
}
func (a *remoteTestAccount) CreateTelegramLink(ctx context.Context) (string, string, error) {
	return "", "", errors.New("messaging authorize not supported by test account")
}

func (a *remoteTestAccount) HostPublicKeyPEM() string { return a.pubPEM }

func (a *remoteTestAccount) ticketCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.tickets
}

// remotePhase is the status surface the wait helpers poll: the production
// Glue, or a stub in tests.
type remotePhase interface {
	Status() remote.Status
}

// waitRemoteOnline polls the glue status until it is online. It returns
// at once when the phase is already Online — after a socket drop that
// means the stale phase, not the reconnect: callers that wait for a
// reconnect must call waitRemoteNotOnline first (see below).
func waitRemoteOnline(t *testing.T, g remotePhase, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if st := g.Status(); st.Phase == remote.PhaseOnline {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("glue not online within %s (status %+v)", timeout, g.Status())
}

// waitRemoteNotOnline polls the glue status until it leaves online: the
// socket drop must be observed (phase Idle/Error) before waiting for the
// reconnect, or a poll for Online passes on the stale phase and the
// caller asserts before the reconnect cycle even started.
func waitRemoteNotOnline(t *testing.T, g remotePhase, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if st := g.Status(); st.Phase != remote.PhaseOnline {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("glue stayed online within %s after the drop (status %+v)", timeout, g.Status())
}

// TestRemoteProductionE2E is the production counterpart of
// TestRemoteE2E: the same phone flow (pair -> auth -> rpc -> streaming
// chat -> attachment -> interrupt) against the production glue
// (internal/remote) over the real bridge, the real turn driver and the
// real files.Store — plus a socket drop and a re-pair with a fresh
// ticket. Nothing here touches the network or a real account.
func TestRemoteProductionE2E(t *testing.T) {
	skipIfNoUDP(t)

	// --- fake account + Signal -------------------------------------------
	hostID := "host-" + randHex(8)
	fake, err := NewFakeSignal(hostID)
	if err != nil {
		t.Fatalf("fake signal: %v", err)
	}
	fake.Start()
	defer fake.Close()

	clientTicket, err := fake.ClientTicket()
	if err != nil {
		t.Fatalf("client ticket: %v", err)
	}

	// --- userData + seed --------------------------------------------------
	userData := t.TempDir()
	db, err := store.Open(userData)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	seedE2E(t, db)
	defer db.Close()

	// --- production stack -------------------------------------------------
	account := newRemoteTestAccount(t, fake, hostID)
	sqlStore := teamapi.NewSQLStore(db)
	router := teamapi.NewRouter(sqlStore, "0.0.0-e2e")
	fileStore := files.New(userData)
	glue := remote.NewGlue(remote.Config{
		Account: account,
		Router:  router,
		Files:   fileStore,
		Logf:    t.Logf,
		// Short lifecycle delays (like the hermetic lifecycle test):
		// the reconnect step must not wait the Rust-parity 5s/10s
		// defaults in CI.
		ReconnectDelay:     200 * time.Millisecond,
		TerminalRetryDelay: 500 * time.Millisecond,
	})
	if glue == nil {
		t.Fatal("remote glue is nil")
	}
	var modeMu sync.Mutex
	mode := "reply"
	driver := turns.New(turns.Options{
		Version: "0.0.0-e2e",
		WorkDir: t.TempDir(),
		Store:   sqlStore,
		Emit:    glue.EmitTurnEvent,
		Logf:    t.Logf,
		NewClient: func() *acp.Client {
			modeMu.Lock()
			m := mode
			modeMu.Unlock()
			c := acp.New(os.Args[0], "0.0.0-e2e")
			c.Env = []string{"GO_E2E_ACP_STUB=1", "GO_E2E_STUB_MODE=" + m}
			return c
		},
	})
	router.WithTurnDriver(driver)
	glue.Start()
	defer glue.Stop()
	waitRemoteOnline(t, glue, 30*time.Second)
	t.Log("glue online: PASS")

	// --- phone ------------------------------------------------------------
	phone := NewPhone(t, PhoneConfig{
		HostID:     hostID,
		HostName:   "SimHost",
		HostPubPEM: account.HostPublicKeyPEM(),
		SessionID:  fake.SessionID(),
		Ticket:     clientTicket,
		SignalURL:  fake.WSURL(),
		Seed:       fake.ClientSeed(),
	})
	defer phone.Close()
	if err := phone.ConnectSignal(); err != nil {
		t.Fatalf("phone signal: %v", err)
	}
	if err := phone.Offer(); err != nil {
		t.Fatalf("phone offer: %v", err)
	}
	if err := phone.WaitChannelsOpen(); err != nil {
		t.Fatalf("phone channels: %v", err)
	}
	if err := phone.Auth(); err != nil {
		t.Fatalf("phone auth: %v", err)
	}
	t.Log("pair + auth: PASS")

	// --- step: compatibility ----------------------------------------------
	compatBody, err := phone.RPCBody("prod-compat", "GET", "/v1/compatibility", map[string]any{})
	if err != nil {
		t.Fatalf("compatibility: %v", err)
	}
	var compat struct {
		AppVersion string `json:"appVersion"`
	}
	if err := json.Unmarshal(compatBody, &compat); err != nil || compat.AppVersion == "" {
		t.Fatalf("compatibility: bad body %s", compatBody)
	}
	t.Log("compatibility: PASS")

	// --- step: agents ------------------------------------------------------
	agentsBody, err := phone.RPCBody("prod-agents", "GET", "/v1/agents", map[string]any{})
	if err != nil {
		t.Fatalf("agents: %v", err)
	}
	if !strings.Contains(string(agentsBody), "agent-sim") {
		t.Fatalf("agents: agent-sim not in %s", agentsBody)
	}
	t.Log("agents: PASS")

	// --- step: conversation-page -------------------------------------------
	// The real route (contracts v1 `GET conversation-page`, Rust
	// blueprint, app_sim): GET /v1/agents/{id}/conversation-page.
	pageBody, err := phone.RPCBody("prod-page", "GET", "/v1/agents/agent-sim/conversation-page?limit=10", nil)
	if err != nil {
		t.Fatalf("conversation-page: %v", err)
	}
	if !strings.Contains(string(pageBody), "hello seed") {
		t.Fatalf("conversation-page: seed message not in %s", pageBody)
	}
	t.Log("conversation-page: PASS")

	// --- step: chat-reply (streaming) ---------------------------------------
	if _, err := phone.SendMessage("agent-sim", "REPLY-OK", "REPLY-OK"); err != nil {
		t.Fatalf("chat-reply: %v", err)
	}
	if err := phone.WaitTurnCompleted("completed", 60*time.Second); err != nil {
		t.Fatalf("chat-reply turn-completed: %v", err)
	}
	pageBody, err = phone.RPCBody("prod-page-2", "GET", "/v1/agents/agent-sim/conversation-page?limit=10", nil)
	if err != nil {
		t.Fatalf("conversation-page after chat: %v", err)
	}
	if !strings.Contains(string(pageBody), "REPLY-OK") {
		t.Fatalf("conversation-page after chat: reply not in %s", pageBody)
	}
	t.Log("chat-reply: PASS")

	// --- step: attachment upload + download ---------------------------------
	attachData := []byte("production e2e attachment payload: hello from the phone")
	attachID, err := phone.UploadAttachment("e2e-note.txt", "text/plain", attachData)
	if err != nil {
		t.Fatalf("attachment-upload: %v", err)
	}
	downloaded, err := phone.DownloadAttachment(attachID)
	if err != nil {
		t.Fatalf("attachment-download: %v", err)
	}
	if string(downloaded) != string(attachData) {
		t.Fatalf("attachment-download: bytes differ (%d vs %d)", len(downloaded), len(attachData))
	}
	t.Log("attachment-upload + download: PASS")

	// --- step: interrupt -----------------------------------------------------
	modeMu.Lock()
	mode = "hang"
	modeMu.Unlock()
	if _, err := phone.SendMessageAsync("agent-sim", "HANG-MARKER"); err != nil {
		t.Fatalf("interrupt send: %v", err)
	}
	time.Sleep(2 * time.Second) // let the turn start
	cancelled, err := phone.Interrupt("agent-sim")
	if err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	if !cancelled {
		t.Fatalf("interrupt: cancelled=false, want true")
	}
	if err := phone.WaitTurnCompleted("interrupted", 30*time.Second); err != nil {
		t.Fatalf("interrupt turn-completed: %v", err)
	}
	t.Log("interrupt: PASS")

	// --- step: socket drop + reconnect with a fresh ticket ------------------
	// waitRemoteOnline returns at once while the phase is still Online,
	// so poll for Online alone would pass on the stale phase before the
	// drop is even observed: wait for the glue to leave Online first
	// (the close is observed), then for the fresh-ticket reconnect to
	// bring it back.
	ticketsBefore := account.ticketCount()
	phone.Close()
	fake.DropHost()
	waitRemoteNotOnline(t, glue, 10*time.Second)
	waitRemoteOnline(t, glue, 30*time.Second)
	if n := account.ticketCount(); n <= ticketsBefore {
		t.Fatalf("reconnect took no fresh ticket (tickets %d, was %d)", n, ticketsBefore)
	}
	t.Log("socket drop + fresh ticket reconnect: PASS")

	// --- step: re-pair after the reconnect ----------------------------------
	clientTicket2, err := fake.ClientTicket()
	if err != nil {
		t.Fatalf("client ticket 2: %v", err)
	}
	phone2 := NewPhone(t, PhoneConfig{
		HostID:     hostID,
		HostName:   "SimHost",
		HostPubPEM: account.HostPublicKeyPEM(),
		SessionID:  fake.SessionID(),
		Ticket:     clientTicket2,
		SignalURL:  fake.WSURL(),
		Seed:       fake.ClientSeed(),
	})
	defer phone2.Close()
	if err := phone2.ConnectSignal(); err != nil {
		t.Fatalf("phone2 signal: %v", err)
	}
	if err := phone2.Offer(); err != nil {
		t.Fatalf("phone2 offer: %v", err)
	}
	if err := phone2.WaitChannelsOpen(); err != nil {
		t.Fatalf("phone2 channels: %v", err)
	}
	if err := phone2.Auth(); err != nil {
		t.Fatalf("phone2 auth: %v", err)
	}
	if _, err := phone2.RPCBody("prod-compat-2", "GET", "/v1/compatibility", map[string]any{}); err != nil {
		t.Fatalf("phone2 compatibility: %v", err)
	}
	t.Log("re-pair after reconnect: PASS")
}
