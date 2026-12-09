package daemon

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
	"github.com/Deivisan/OpenBot-Server/go/internal/remote"
)

// fakePushAccount is a remote.Account that answers a fixed machine
// token (or an error) for the push relay tests.
type fakePushAccount struct {
	hostID string
	token  string
	err    error
}

func (a *fakePushAccount) State() string { return "signed_in" }
func (a *fakePushAccount) HostID() string {
	if a == nil {
		return ""
	}
	return a.hostID
}
func (a *fakePushAccount) HostName() string { return "TestHost" }
func (a *fakePushAccount) OwnerID() string  { return "owner-1" }
func (a *fakePushAccount) DevicePublicKey() string {
	return ""
}
func (a *fakePushAccount) Register(ctx context.Context) (string, error) {
	return a.token, a.err
}
func (a *fakePushAccount) MachineToken(ctx context.Context) (string, error) {
	return a.token, a.err
}
func (a *fakePushAccount) IssueTicket(ctx context.Context, failedSignalURL string) (string, string, error) {
	return "", "", nil
}
func (a *fakePushAccount) VerifyClientTicket(ctx context.Context, ticket string) (map[string]any, error) {
	return nil, nil
}
func (a *fakePushAccount) HostPrivateKey() (ed25519.PrivateKey, error) {
	return nil, nil
}
func (a *fakePushAccount) AuthorizeSlack(ctx context.Context, hostNonce, hostPublicKey string) (string, error) {
	return "", errors.New("messaging authorize not supported by test account")
}
func (a *fakePushAccount) AuthorizeDiscord(ctx context.Context, hostNonce, hostPublicKey string) (string, error) {
	return "", errors.New("messaging authorize not supported by test account")
}
func (a *fakePushAccount) CreateTelegramLink(ctx context.Context) (string, string, error) {
	return "", "", errors.New("messaging authorize not supported by test account")
}

var _ remote.Account = (*fakePushAccount)(nil)

// recordedRelayRequest is one HTTP request the fake relay saw.
type recordedRelayRequest struct {
	method string
	path   string
	body   map[string]any
}

type recordingRelay struct {
	t        *testing.T
	mu       sync.Mutex
	requests []recordedRelayRequest
}

func (f *recordingRelay) handler(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("read relay body: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(body, &fields); err != nil {
		f.t.Errorf("relay body is not JSON: %v", err)
	}
	f.mu.Lock()
	f.requests = append(f.requests, recordedRelayRequest{method: r.Method, path: r.URL.Path, body: fields})
	f.mu.Unlock()
	w.WriteHeader(200)
	_, _ = w.Write([]byte(`{}`))
}

func (f *recordingRelay) last() (recordedRelayRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		return recordedRelayRequest{}, false
	}
	return f.requests[len(f.requests)-1], true
}

// registerTestAndroid registers an away Android phone on the service
// (away so Notify flushes a send immediately, as in the checks-a
// service tests) and returns its secret.
func registerTestAndroid(t *testing.T, svc *push.Service, sessionID string) string {
	t.Helper()
	secretBytes := make([]byte, push.SecretBytes)
	if _, err := rand.Read(secretBytes); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	secret := base64.RawURLEncoding.EncodeToString(secretBytes)
	raw, err := json.Marshal(push.AndroidRegistration{
		ServerID: "host-1", Token: "android-token-0123456789abcdefghij012345",
		Secret: secret, Locale: "en", Away: true, Level: push.LevelAll,
		Preview: true, Sound: push.SoundDefault,
	})
	if err != nil {
		t.Fatalf("marshal android registration: %v", err)
	}
	err = svc.Register(sessionID, push.Viewer{MemberID: "member-1", Protocol: 10, Capabilities: map[string]bool{}}, push.StoredRegistration{
		SessionID: sessionID, MemberID: "member-1", Protocol: 10,
		Platform: "android", Value: raw,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	return secret
}

func TestPushRelayWithAccountToken(t *testing.T) {
	relay := &recordingRelay{t: t}
	srv := httptest.NewServer(http.HandlerFunc(relay.handler))
	defer srv.Close()
	t.Setenv("OPENBOT_CENTRAL_RELAY_URL", srv.URL)

	var logs []string
	var logMu sync.Mutex
	logf := func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, format)
		logMu.Unlock()
	}

	svc, err := newPushWithAccount(t.TempDir(), logf, &fakePushAccount{hostID: "host-1", token: "machine-token-1"}, nil, nil)
	if err != nil {
		t.Fatalf("newPushWithAccount: %v", err)
	}
	defer svc.Stop()

	registerTestAndroid(t, svc, "sess-1")
	svc.Notify(context.Background(), push.Notice{
		AgentID: "agent-1", ThreadID: "thread-1",
		Kind: push.KindReply, Title: "Reply", Body: "The answer.",
	})
	svc.Wait()

	req, ok := relay.last()
	if !ok {
		t.Fatalf("relay saw no request (logs: %v)", logs)
	}
	if req.method != "POST" || req.path != "/v2/remote/hosts/host-1/android-notification" {
		t.Fatalf("relay request = %s %s", req.method, req.path)
	}
	if req.body["machineToken"] != "machine-token-1" {
		t.Fatalf("relay machineToken = %v, want machine-token-1", req.body["machineToken"])
	}
	if req.body["token"] != "android-token-0123456789abcdefghij012345" {
		t.Fatalf("relay token = %v", req.body["token"])
	}
}

func TestPushRelayWithoutAccount(t *testing.T) {
	relay := &recordingRelay{t: t}
	srv := httptest.NewServer(http.HandlerFunc(relay.handler))
	defer srv.Close()
	t.Setenv("OPENBOT_CENTRAL_RELAY_URL", srv.URL)

	var logs []string
	var logMu sync.Mutex
	logf := func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, format)
		logMu.Unlock()
	}

	// No account: the service keeps the honest error — no host id, no
	// token, no relay call, and a "credential is unavailable" warning.
	svc, err := newPushWithAccount(t.TempDir(), logf, nil, nil, nil)
	if err != nil {
		t.Fatalf("newPushWithAccount: %v", err)
	}
	defer svc.Stop()

	registerTestAndroid(t, svc, "sess-1")
	svc.Notify(context.Background(), push.Notice{
		AgentID: "agent-1", ThreadID: "thread-1",
		Kind: push.KindReply, Title: "Reply", Body: "The answer.",
	})
	svc.Wait()

	if _, ok := relay.last(); ok {
		t.Fatalf("relay saw a request without an account")
	}
	found := false
	for _, msg := range logs {
		if strings.Contains(msg, "credential is unavailable") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no credential-unavailable warning in logs: %v", logs)
	}
}
