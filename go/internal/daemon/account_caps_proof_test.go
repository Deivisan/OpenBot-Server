package daemon

// account_caps_proof (lane account_caps_proof): proves what a
// signed-in account/glue does to the announced capability set —
// the set the no-account capability dump undercounts.
//
// The dump that feeds scripts/go-capability-coverage.py builds the
// daemon with Config.Account == nil (see the gate dump path), so
// every capability whose producer is only attached on the
// account branch of daemon.New is missing from the count even
// though a real signed-in host announces it:
//
//   - context-usage-v1: usage.ContextUsageProducer is built and
//     Attached only inside `if cfg.Account != nil`
//     (daemon.go remote-bridge block); with the real turns driver
//     + SQL store it is Ready and announces.
//   - conversation-delta-item-type-v1: remote.NewGlue needs a
//     non-nil account (+ router + files); the tracker over the
//     glue + SQLStore revision source is Ready, so
//     WithConversationDeltaSource announces.
//   - agent-publish-v1 / agent-install-v1 / agent-update-v1:
//     AttachAdmin (admin.go) only forwards cfg.Account to the
//     marketplace wiring when it is the concrete *account.Client;
//     signed in, the wiring's RemoteOK gate opens and the three
//     announce (teamapi.PublishSignedInCapabilities).
//
// Hermetic: the signed-in client is the real account.Client loaded
// from a sealed fake session + fake team store written into
// t.TempDir (same fixture shape as internal/account's own tests),
// pointed at an httptest CentralAuth that answers 500 to
// everything; the glue's ticket loop fails on that 500 and sleeps,
// Close stops it. No real network, no real token (every token
// string below is an obvious test fake), no real userData.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/account"
	"github.com/Deivisan/OpenBot-Server/go/internal/remote"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// accountCapsProofFive are the five capabilities this lane proves.
var accountCapsProofFive = []string{
	"agent-publish-v1",
	"agent-install-v1",
	"agent-update-v1",
	"context-usage-v1",
	"conversation-delta-item-type-v1",
}

func accountCapsProofAnnounced(d *Daemon) map[string]bool {
	out := map[string]bool{}
	for _, name := range d.Router().Capabilities() {
		out[name] = true
	}
	return out
}

func accountCapsProofDiscardLog(format string, args ...any) {}

// accountCapsProofSignedInClient loads a real *account.Client in
// the signed_in state from userData (returned for reuse as the
// daemon's UserData, exactly like production main), backed by a
// fake CentralAuth at srvURL that refuses everything. The session
// token and machine token are test fakes, never real credentials.
func accountCapsProofSignedInClient(t *testing.T, srvURL string) (*account.Client, string) {
	t.Helper()
	dir := t.TempDir()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	teamStore := map[string]any{
		"activeAccountId": "acct-owner",
		"hosts": []any{
			map[string]any{
				"serverId":   "host-test-1",
				"serverName": "Test Host",
				"publicKey":  string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})),
				"privateKey": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})),
				"members": []any{
					map[string]any{"id": "member-owner", "accountId": "acct-owner", "role": "owner"},
				},
			},
		},
	}
	teamRaw, err := json.Marshal(teamStore)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, account.TeamFileName), teamRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	sessionRaw, err := json.Marshal(map[string]any{
		"version":        2,
		"sessionToken":   "test-session-token-not-a-real-credential",
		"teamHostTokens": map[string]any{"host-test-1": "test-machine-token-not-real"},
	})
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := cipher.Seal(string(sessionRaw))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, account.SessionFileName), []byte(sealed), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("OPENBOT_AUTH_API_URL", srvURL)
	client, err := account.Load(dir)
	if err != nil {
		t.Fatalf("account.Load: %v", err)
	}
	if client.State() != "signed_in" {
		t.Fatalf("fixture client State() = %q, want signed_in (session+identity must load)", client.State())
	}
	return client, dir
}

// TestAccountCapsProofSignedInDaemonAnnouncesFive is the main
// proof: with a signed-in (non-nil) account client, the daemon
// announces all five capabilities the no-account dump misses.
func TestAccountCapsProofSignedInDaemonAnnouncesFive(t *testing.T) {
	// Fake CentralAuth: refuse every call. The glue's ticket loop
	// errors and sleeps (5s reconnect delay, cut short by Close);
	// nothing dials the real network because every URL the client
	// builds starts from this httptest base.
	fakeAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"account_caps_proof fake auth: refusing test call"}`))
	}))
	defer fakeAuth.Close()

	client, userData := accountCapsProofSignedInClient(t, fakeAuth.URL)
	if !teamapi.PublishSignedInGate(client) {
		t.Fatal("PublishSignedInGate(signed-in fixture client) = false, want true")
	}

	d, err := New(Config{
		Version:  "0.0.1-test",
		UserData: userData,
		WorkDir:  t.TempDir(),
		Account:  client,
		Logf:     accountCapsProofDiscardLog,
	})
	if err != nil {
		t.Fatalf("New with signed-in fake client: %v", err)
	}
	defer d.Close()

	if err := d.Router().Validate(); err != nil {
		t.Fatalf("signed-in router Validate: %v", err)
	}
	announced := accountCapsProofAnnounced(d)
	// Release baseline: a wiring change that silently changes the advertised
	// set must fail here, not only in the docs.
	if len(announced) != 266 {
		t.Fatalf("signed-in daemon announces %d capabilities, want the audited 266", len(announced))
	}
	t.Logf("signed-in daemon announces %d capabilities; the five under test: publish=%v install=%v update=%v context-usage=%v conversation-delta=%v",
		len(announced),
		announced["agent-publish-v1"], announced["agent-install-v1"], announced["agent-update-v1"],
		announced["context-usage-v1"], announced["conversation-delta-item-type-v1"])
	for _, name := range accountCapsProofFive {
		if !announced[name] {
			t.Errorf("signed-in daemon does not announce %q (announced=%v)", name, d.Router().Capabilities())
		}
	}
	// The gate's own roster must agree with what Attached.
	for _, name := range teamapi.PublishSignedInCapabilities() {
		if !announced[name] {
			t.Errorf("PublishSignedInCapabilities gate name %q not announced by signed-in daemon", name)
		}
	}
}

// accountCapsProofFakeAccount is a generic remote.Account fake
// (not *account.Client): signed_in state, but every remote call
// refused locally — IssueTicket errors so the glue loop sleeps
// instead of dialing anything.
type accountCapsProofFakeAccount struct{}

var _ remote.Account = (*accountCapsProofFakeAccount)(nil)

func (a *accountCapsProofFakeAccount) State() string    { return "signed_in" }
func (a *accountCapsProofFakeAccount) HostID() string   { return "host-fake-1" }
func (a *accountCapsProofFakeAccount) HostName() string { return "Fake Host" }
func (a *accountCapsProofFakeAccount) OwnerID() string  { return "member-owner" }
func (a *accountCapsProofFakeAccount) DevicePublicKey() string {
	return ""
}
func (a *accountCapsProofFakeAccount) Register(ctx context.Context) (string, error) {
	return "test-machine-token-not-real", nil
}
func (a *accountCapsProofFakeAccount) MachineToken(ctx context.Context) (string, error) {
	return "test-machine-token-not-real", nil
}
func (a *accountCapsProofFakeAccount) IssueTicket(ctx context.Context, failedSignalURL string) (string, string, error) {
	return "", "", errors.New("account_caps_proof: fake ticket unavailable")
}
func (a *accountCapsProofFakeAccount) VerifyClientTicket(ctx context.Context, ticket string) (map[string]any, error) {
	return nil, nil
}
func (a *accountCapsProofFakeAccount) HostPrivateKey() (ed25519.PrivateKey, error) {
	return nil, nil
}
func (a *accountCapsProofFakeAccount) AuthorizeSlack(ctx context.Context, hostNonce, hostPublicKey string) (string, error) {
	return "", errors.New("account_caps_proof: fake authorize unavailable")
}
func (a *accountCapsProofFakeAccount) AuthorizeDiscord(ctx context.Context, hostNonce, hostPublicKey string) (string, error) {
	return "", errors.New("account_caps_proof: fake authorize unavailable")
}
func (a *accountCapsProofFakeAccount) CreateTelegramLink(ctx context.Context) (string, string, error) {
	return "", "", errors.New("account_caps_proof: fake telegram link unavailable")
}

// TestAccountCapsProofGenericFakeAccountGaps pins the current
// asymmetry honestly: any non-nil account opens the glue branch
// (context-usage + conversation-delta announce), but the
// publish/install/update trio stays dark for a generic fake
// because AttachAdmin forwards only the concrete *account.Client
// (admin.go accountToken cast). If the coordinator widens that
// cast to the MarketplaceRemoteTokenSource interface, this test
// must flip its publish expectations — that is the point of
// pinning it.
func TestAccountCapsProofGenericFakeAccountGaps(t *testing.T) {
	d, err := New(Config{
		Version:  "0.0.1-test",
		UserData: t.TempDir(),
		WorkDir:  t.TempDir(),
		Account:  &accountCapsProofFakeAccount{},
		Logf:     accountCapsProofDiscardLog,
	})
	if err != nil {
		t.Fatalf("New with generic fake account: %v", err)
	}
	defer d.Close()

	announced := accountCapsProofAnnounced(d)
	for _, name := range []string{"context-usage-v1", "conversation-delta-item-type-v1"} {
		if !announced[name] {
			t.Errorf("generic-fake daemon does not announce %q (want announced: glue branch needs only non-nil account)", name)
		}
	}
	for _, name := range teamapi.PublishSignedInCapabilities() {
		if announced[name] {
			t.Errorf("%q announced for a generic remote.Account fake; AttachAdmin only forwards *account.Client — if the cast was widened, flip this expectation deliberately", name)
		}
	}
}

// TestAccountCapsProofNoAccountAnnouncesNoneOfFive is the
// dump-condition control: with Account == nil (how the gate's
// capability dump builds the daemon), NONE of the five announce —
// exactly the undercount this lane measures. The signed-in proof
// above is the +5 the dump cannot see.
func TestAccountCapsProofNoAccountAnnouncesNoneOfFive(t *testing.T) {
	d, err := New(Config{
		Version:  "0.0.1-test",
		UserData: t.TempDir(),
		WorkDir:  t.TempDir(),
		Logf:     accountCapsProofDiscardLog,
	})
	if err != nil {
		t.Fatalf("New without account: %v", err)
	}
	defer d.Close()

	announced := accountCapsProofAnnounced(d)
	if len(announced) != 257 {
		t.Fatalf("no-account daemon announces %d capabilities, want the audited 257", len(announced))
	}
	for _, name := range accountCapsProofFive {
		if announced[name] {
			t.Errorf("no-account daemon announces %q; want absent (this is the dump condition that undercounts)", name)
		}
	}
	t.Logf("no-account daemon announces %d capabilities (dump condition); the five gaps above are absent here (the signed-in delta is larger than five — other account-gated caps flip too)", len(announced))
}
