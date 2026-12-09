package account

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// testHost is one fixture host with a real Ed25519 identity.
type testHost struct {
	id        string
	name      string
	ownerID   string
	ownerAcct string
	priv      ed25519.PrivateKey
	privPEM   string
	pubPEM    string
}

func newTestHost(t *testing.T) testHost {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	pubDer, err := x509.MarshalPKIXPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	return testHost{
		id:        "host-1",
		name:      "Test Host",
		ownerID:   "member-owner",
		ownerAcct: "acct-owner",
		priv:      priv,
		privPEM:   privPEM,
		pubPEM:    string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDer})),
	}
}

func writeSession(t *testing.T, dir string, token string, tokens map[string]string) {
	t.Helper()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	raw := map[string]any{
		"version":      2,
		"sessionToken": token,
		"teamHostTokens": func() map[string]any {
			m := map[string]any{}
			for k, v := range tokens {
				m[k] = v
			}
			return m
		}(),
	}
	plain, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := cipher.Seal(string(plain))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, SessionFileName), []byte(sealed), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeTeamStore(t *testing.T, dir string, h testHost, activeAcct string) {
	t.Helper()
	file := map[string]any{
		"activeAccountId": activeAcct,
		"hosts": []any{
			map[string]any{
				"serverId":   h.id,
				"serverName": h.name,
				"publicKey":  h.pubPEM,
				"privateKey": h.privPEM,
				"members": []any{
					map[string]any{"id": h.ownerID, "accountId": h.ownerAcct, "role": "owner"},
					map[string]any{"id": "member-2", "accountId": "acct-2", "role": "member"},
				},
			},
		},
	}
	raw, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, TeamFileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readSessionTokens(t *testing.T, dir string) map[string]string {
	t.Helper()
	cipher, err := store.NewCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(filepath.Join(dir, SessionFileName))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := cipher.Open(strings.TrimSpace(string(text)))
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		TeamHostTokens map[string]string `json:"teamHostTokens"`
	}
	if err := json.Unmarshal([]byte(plain), &raw); err != nil {
		t.Fatal(err)
	}
	return raw.TeamHostTokens
}

// fakeAuth is a CentralAuth stand-in: it records requests and answers
// from scripted handlers.
type fakeAuth struct {
	mu        sync.Mutex
	requests  []fakeRequest
	access    func(w http.ResponseWriter, r *http.Request)
	register  func(w http.ResponseWriter, r *http.Request)
	ticket    func(w http.ResponseWriter, r *http.Request)
	jwks      func(w http.ResponseWriter, r *http.Request)
	authorize func(w http.ResponseWriter, r *http.Request)
	hostRoute func(w http.ResponseWriter, r *http.Request)
}

type fakeRequest struct {
	method string
	path   string
	auth   string
	body   map[string]any
}

func (f *fakeAuth) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		f.mu.Lock()
		f.requests = append(f.requests, fakeRequest{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), body: body})
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/auth/access-token" && f.access != nil:
			f.access(w, r)
		case r.URL.Path == "/v2/remote/hosts/register" && f.register != nil:
			f.register(w, r)
		case r.URL.Path == "/v2/slack/authorize" && f.authorize != nil:
			f.authorize(w, r)
		case r.URL.Path == "/v2/discord/authorize" && f.authorize != nil:
			f.authorize(w, r)
		case strings.HasPrefix(r.URL.Path, "/v2/remote/hosts/") && (strings.HasSuffix(r.URL.Path, "/telegram-link") || strings.HasSuffix(r.URL.Path, "-route")) && f.hostRoute != nil:
			f.hostRoute(w, r)
		case strings.HasPrefix(r.URL.Path, "/v2/remote/hosts/") && strings.HasSuffix(r.URL.Path, "/ticket") && f.ticket != nil:
			f.ticket(w, r)
		case r.URL.Path == "/.well-known/jwks.json" && f.jwks != nil:
			f.jwks(w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"not found"}`)
		}
	})
}

func (f *fakeAuth) lastRequest(path string) (fakeRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.requests) - 1; i >= 0; i-- {
		if f.requests[i].path == path {
			return f.requests[i], true
		}
	}
	return fakeRequest{}, false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func signedInClient(t *testing.T, srv *httptest.Server, token string, tokens map[string]string) (*Client, string) {
	t.Helper()
	dir := t.TempDir()
	h := newTestHost(t)
	writeSession(t, dir, token, tokens)
	writeTeamStore(t, dir, h, h.ownerAcct)
	t.Setenv("OPENBOT_AUTH_API_URL", srv.URL)
	c, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.State() != "signed_in" {
		t.Fatalf("State = %q, want signed_in", c.State())
	}
	return c, dir
}

func TestLoadSignedOut(t *testing.T) {
	c, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load empty dir: %v", err)
	}
	if c.State() != "signed_out" {
		t.Fatalf("State = %q, want signed_out", c.State())
	}
	if c.HostID() != "" || c.HostName() != "" || c.OwnerID() != "" {
		t.Fatalf("signed-out identity not empty: %q %q %q", c.HostID(), c.HostName(), c.OwnerID())
	}
	ctx := context.Background()
	if _, err := c.Register(ctx); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("Register err = %v, want ErrSignedOut", err)
	}
	if _, _, err := c.IssueTicket(ctx, ""); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("IssueTicket err = %v, want ErrSignedOut", err)
	}
	if _, err := c.MachineToken(ctx); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("MachineToken err = %v, want ErrSignedOut", err)
	}
	if _, err := c.HostPrivateKey(); !errors.Is(err, ErrNoIdentity) {
		t.Fatalf("HostPrivateKey err = %v, want ErrNoIdentity", err)
	}
}

func TestLoadSignedInIdentity(t *testing.T) {
	srv := httptest.NewServer((&fakeAuth{}).handler())
	defer srv.Close()
	c, _ := signedInClient(t, srv, "sess-abc", nil)
	if c.HostID() != "host-1" || c.HostName() != "Test Host" || c.OwnerID() != "member-owner" {
		t.Fatalf("identity = %q %q %q", c.HostID(), c.HostName(), c.OwnerID())
	}
	if c.APIURL() != srv.URL {
		t.Fatalf("APIURL = %q, want %q", c.APIURL(), srv.URL)
	}
	priv, err := c.HostPrivateKey()
	if err != nil {
		t.Fatalf("HostPrivateKey: %v", err)
	}
	msg := []byte("auth transcript")
	sig := ed25519.Sign(priv, msg)
	if !ed25519.Verify(priv.Public().(ed25519.PublicKey), msg, sig) {
		t.Fatal("private key does not verify its own signature")
	}
	pubPEM, err := c.HostPublicKeyPEM()
	if err != nil {
		t.Fatalf("HostPublicKeyPEM: %v", err)
	}
	block, _ := pem.Decode([]byte(pubPEM))
	if block == nil || block.Type != "PUBLIC KEY" {
		t.Fatalf("public key PEM not SPKI: %q", pubPEM)
	}
}

func TestLoadCorruptSession(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, SessionFileName), []byte("not-base64!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err == nil {
		t.Fatal("Load corrupt session: want an error, got nil")
	}
}

func TestLoadCorruptTeamStore(t *testing.T) {
	dir := t.TempDir()
	writeSession(t, dir, "sess-abc", nil)
	if err := os.WriteFile(filepath.Join(dir, TeamFileName), []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err == nil {
		t.Fatal("Load corrupt team store: want an error, got nil")
	}
}

func TestFetchBearerFallback(t *testing.T) {
	fake := &fakeAuth{
		access: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "boom"})
		},
		register: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"machineToken": "mt-new"})
		},
	}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	c, _ := signedInClient(t, srv, "sess-abc", nil)
	ctx := context.Background()
	if _, err := c.Register(ctx); err != nil {
		t.Fatalf("Register: %v", err)
	}
	req, ok := fake.lastRequest("/v2/remote/hosts/register")
	if !ok {
		t.Fatal("register was not called")
	}
	if req.auth != "Bearer sess-abc" {
		t.Fatalf("register auth = %q, want the session token as bearer fallback", req.auth)
	}
}

func TestRegisterPersistsToken(t *testing.T) {
	fake := &fakeAuth{
		access: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"accessToken": "acc-1"})
		},
		register: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"machineToken": "mt-new"})
		},
	}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	c, dir := signedInClient(t, srv, "sess-abc", nil)
	ctx := context.Background()
	got, err := c.Register(ctx)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if got != "mt-new" {
		t.Fatalf("Register = %q, want mt-new", got)
	}
	req, _ := fake.lastRequest("/v2/remote/hosts/register")
	if req.body["rotateCredential"] != true {
		t.Fatalf("rotateCredential = %v, want true with no stored token", req.body["rotateCredential"])
	}
	if _, ok := req.body["machineToken"]; ok {
		t.Fatalf("machineToken sent with no stored token: %v", req.body)
	}
	if req.auth != "Bearer acc-1" {
		t.Fatalf("register auth = %q, want the access token", req.auth)
	}
	stored := readSessionTokens(t, dir)
	if stored["host-1"] != "mt-new" {
		t.Fatalf("persisted tokens = %v, want host-1 -> mt-new", stored)
	}

	// Second register: stored token is sent, rotateCredential is false.
	fake.mu.Lock()
	fake.requests = nil
	fake.mu.Unlock()
	got, err = c.Register(ctx)
	if err != nil {
		t.Fatalf("second Register: %v", err)
	}
	if got != "mt-new" {
		t.Fatalf("second Register = %q, want mt-new", got)
	}
	req, _ = fake.lastRequest("/v2/remote/hosts/register")
	if req.body["rotateCredential"] != false {
		t.Fatalf("rotateCredential = %v, want false with a stored token", req.body["rotateCredential"])
	}
	if req.body["machineToken"] != "mt-new" {
		t.Fatalf("machineToken = %v, want mt-new", req.body["machineToken"])
	}
}

func TestRegisterNoToken(t *testing.T) {
	fake := &fakeAuth{
		register: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{})
		},
	}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	c, _ := signedInClient(t, srv, "sess-abc", nil)
	if _, err := c.Register(context.Background()); !errors.Is(err, ErrNoMachineToken) {
		t.Fatalf("Register err = %v, want ErrNoMachineToken", err)
	}

	// With a stored token, an empty response keeps the stored one.
	c2, _ := signedInClient(t, srv, "sess-abc", map[string]string{"host-1": "mt-old"})
	got, err := c2.Register(context.Background())
	if err != nil {
		t.Fatalf("Register with stored token: %v", err)
	}
	if got != "mt-old" {
		t.Fatalf("Register = %q, want mt-old", got)
	}
}

func TestRegisterHTTPError(t *testing.T) {
	fake := &fakeAuth{
		register: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "bad session"})
		},
	}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	c, _ := signedInClient(t, srv, "sess-abc", nil)
	_, err := c.Register(context.Background())
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("Register err = %v, want an HTTP 401 error", err)
	}
	if strings.Contains(err.Error(), "sess-abc") {
		t.Fatalf("error leaks the session token: %v", err)
	}
}

func TestIssueTicket(t *testing.T) {
	fake := &fakeAuth{
		ticket: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{
				"ticket":    "tick-1",
				"signalUrl": "wss://signal.example.invalid/ws",
			})
		},
	}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	c, _ := signedInClient(t, srv, "sess-abc", map[string]string{"host-1": "mt-old"})
	ctx := context.Background()
	signalURL, ticket, err := c.IssueTicket(ctx, "")
	if err != nil {
		t.Fatalf("IssueTicket: %v", err)
	}
	if signalURL != "wss://signal.example.invalid/ws" || ticket != "tick-1" {
		t.Fatalf("IssueTicket = %q %q", signalURL, ticket)
	}
	req, _ := fake.lastRequest("/v2/remote/hosts/host-1/ticket")
	if req.body["signalHome"] != true {
		t.Fatalf("signalHome = %v, want true (Bun boot placement)", req.body["signalHome"])
	}
	if _, bad := req.body["failedSignalUrl"]; bad {
		t.Fatalf("unexpected failedSignalUrl in plain ticket body = %v", req.body)
	}

	// Failed signal URL: signalHome true + failedSignalUrl in the body.
	_, _, err = c.IssueTicket(ctx, "wss://dead.example.invalid/ws")
	if err != nil {
		t.Fatalf("IssueTicket with failed URL: %v", err)
	}
	req, _ = fake.lastRequest("/v2/remote/hosts/host-1/ticket")
	if req.body["signalHome"] != true || req.body["failedSignalUrl"] != "wss://dead.example.invalid/ws" {
		t.Fatalf("failed-signal body = %v", req.body)
	}
}

func TestIssueTicketBadSignalURL(t *testing.T) {
	for _, raw := range []string{"http://signal.example.invalid/ws", "ws://signal.example.invalid/ws", "ftp://x/"} {
		fake := &fakeAuth{
			ticket: func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, http.StatusOK, map[string]any{"ticket": "tick-1", "signalUrl": raw})
			},
		}
		srv := httptest.NewServer(fake.handler())
		c, _ := signedInClient(t, srv, "sess-abc", map[string]string{"host-1": "mt-old"})
		_, _, err := c.IssueTicket(context.Background(), "")
		srv.Close()
		if err == nil {
			t.Fatalf("signalUrl %q: want an error, got nil", raw)
		}
	}
	// ws loopback is allowed.
	fake := &fakeAuth{
		ticket: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"ticket": "tick-1", "signalUrl": "ws://127.0.0.1:9/ws"})
		},
	}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	c, _ := signedInClient(t, srv, "sess-abc", map[string]string{"host-1": "mt-old"})
	if _, _, err := c.IssueTicket(context.Background(), ""); err != nil {
		t.Fatalf("ws loopback IssueTicket: %v", err)
	}
}

// --- ES256 test keys and JWT helpers for VerifyClientTicket ---

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func es256Key(t *testing.T) (*ecdsa.PrivateKey, jwksKey) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	x := make([]byte, 32)
	y := make([]byte, 32)
	priv.PublicKey.X.FillBytes(x)
	priv.PublicKey.Y.FillBytes(y)
	return priv, jwksKey{KeyType: "EC", Curve: "P-256", KeyID: "kid-1", X: b64url(x), Y: b64url(y)}
}

func signTicket(t *testing.T, priv *ecdsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	header := b64url([]byte(`{"alg":"ES256","kid":"kid-1","typ":"JWT"}`))
	payloadRaw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	payload := b64url(payloadRaw)
	sum := sha256.Sum256([]byte(header + "." + payload))
	r, s, err := ecdsa.Sign(rand.Reader, priv, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	rb := make([]byte, 32)
	sb := make([]byte, 32)
	r.FillBytes(rb)
	s.FillBytes(sb)
	sig := append(rb, sb...)
	return header + "." + payload + "." + b64url(sig)
}

func validClaims() map[string]any {
	now := time.Now().Unix()
	return map[string]any{
		"aud":              RemoteTicketAudience,
		"sessionId":        "sess-remote-1",
		"hostId":           "host-1",
		"userId":           "user-1",
		"membershipId":     "member-owner",
		"role":             "owner",
		"authEpoch":        float64(3),
		"sessionExpiresAt": float64(now + 3600),
		"clientPublicKey":  "-----BEGIN PUBLIC KEY-----\nAAAA\n-----END PUBLIC KEY-----",
		"exp":              float64(now + 3600),
	}
}

func TestVerifyClientTicket(t *testing.T) {
	priv, key := es256Key(t)
	fake := &fakeAuth{
		jwks: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"keys": []any{key}})
		},
	}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	dir := t.TempDir()
	t.Setenv("OPENBOT_AUTH_API_URL", srv.URL)
	c, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	ctx := context.Background()
	claims, err := c.VerifyClientTicket(ctx, signTicket(t, priv, validClaims()))
	if err != nil {
		t.Fatalf("VerifyClientTicket: %v", err)
	}
	if claims["sessionId"] != "sess-remote-1" || claims["role"] != "owner" {
		t.Fatalf("claims = %v", claims)
	}

	cases := []struct {
		name   string
		mutate func(map[string]any)
		sign   bool
	}{
		{"wrong audience", func(m map[string]any) { m["aud"] = "other" }, true},
		{"bad role", func(m map[string]any) { m["role"] = "superuser" }, true},
		{"missing client key", func(m map[string]any) { delete(m, "clientPublicKey") }, true},
		{"non-integer epoch", func(m map[string]any) { m["authEpoch"] = 3.5 }, true},
		{"expired", func(m map[string]any) { m["exp"] = float64(time.Now().Unix() - 60) }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claims := validClaims()
			tc.mutate(claims)
			if _, err := c.VerifyClientTicket(ctx, signTicket(t, priv, claims)); err == nil {
				t.Fatalf("VerifyClientTicket(%s): want an error, got nil", tc.name)
			}
		})
	}

	// Tampered signature: same payload, signature over other bytes.
	t.Run("bad signature", func(t *testing.T) {
		good := signTicket(t, priv, validClaims())
		parts := strings.Split(good, ".")
		other := signTicket(t, priv, map[string]any{"aud": "x"})
		otherParts := strings.Split(other, ".")
		bad := parts[0] + "." + parts[1] + "." + otherParts[2]
		if _, err := c.VerifyClientTicket(ctx, bad); err == nil {
			t.Fatal("bad signature: want an error, got nil")
		}
	})
	t.Run("not a jwt", func(t *testing.T) {
		if _, err := c.VerifyClientTicket(ctx, "nope"); err == nil {
			t.Fatal("not a JWT: want an error, got nil")
		}
	})
}

func TestVerifyClientTicketRefetch(t *testing.T) {
	priv, key := es256Key(t)
	calls := 0
	fake := &fakeAuth{
		jwks: func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				// First fetch lacks the kid; the client must refetch once.
				writeJSON(w, http.StatusOK, map[string]any{"keys": []any{}})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"keys": []any{key}})
		},
	}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	dir := t.TempDir()
	t.Setenv("OPENBOT_AUTH_API_URL", srv.URL)
	c, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, err := c.VerifyClientTicket(context.Background(), signTicket(t, priv, validClaims())); err != nil {
		t.Fatalf("VerifyClientTicket after refetch: %v", err)
	}
	if calls != 2 {
		t.Fatalf("JWKS fetched %d times, want 2 (initial + refetch)", calls)
	}
}
