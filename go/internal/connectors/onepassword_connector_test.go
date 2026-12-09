package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Hermetic coverage for the 1Password connector: fake vault
// clients only (no `op` binary, no network, no real token), the
// file store in t.TempDir() with the real obk1 cipher. All
// tokens are fakes.

type fakeOnePasswordClient struct {
	vaults   []OnePasswordVault
	items    map[string][]OnePasswordItem
	vaultErr error
	itemErr  error
}

func (c *fakeOnePasswordClient) ListVaults(context.Context) ([]OnePasswordVault, error) {
	if c.vaultErr != nil {
		return nil, c.vaultErr
	}
	out := make([]OnePasswordVault, len(c.vaults))
	copy(out, c.vaults)
	return out, nil
}

func (c *fakeOnePasswordClient) ListItems(_ context.Context, vaultID string) ([]OnePasswordItem, error) {
	if c.itemErr != nil {
		return nil, c.itemErr
	}
	out := make([]OnePasswordItem, len(c.items[vaultID]))
	copy(out, c.items[vaultID])
	return out, nil
}

type fakeOnePasswordFactory struct {
	client *fakeOnePasswordClient
	err    error
	calls  atomic.Int32
	tokens []string
}

func (f *fakeOnePasswordFactory) factory(_ context.Context, token string) (OnePasswordVaultClient, error) {
	f.calls.Add(1)
	f.tokens = append(f.tokens, token)
	if f.err != nil {
		return nil, f.err
	}
	return f.client, nil
}

func onePasswordTestService(st OnePasswordTokenStore, factory *fakeOnePasswordFactory, now *time.Time) *OnePasswordConnectorService {
	return NewOnePasswordConnectorService(OnePasswordOptions{
		Store:   st,
		Factory: factory.factory,
		Now:     func() time.Time { return *now },
	})
}

func goodOnePasswordClient() *fakeOnePasswordClient {
	return &fakeOnePasswordClient{
		vaults: []OnePasswordVault{
			{ID: "v-shared", Title: "Shared with OpenBot"},
			{ID: "v-private", Title: "Private"},
		},
		items: map[string][]OnePasswordItem{
			"v-shared": {
				{ID: "i1", Title: "Example login", Category: "LOGIN"},
				{ID: "i2", Title: "Second login", Category: "LOGIN"},
				{ID: "i3", Title: "A note", Category: "NOTE"},
			},
			"v-private": {
				{ID: "i4", Title: "Private login", Category: "Login"},
			},
		},
	}
}

func onePasswordRouteHandler(t *testing.T, svc *OnePasswordConnectorService, pattern string) teamapi.Handler {
	t.Helper()
	for _, route := range OnePasswordRoutes(svc) {
		if route.Pattern == pattern {
			return route.Handler
		}
	}
	t.Fatalf("route %s not registered", pattern)
	return nil
}

func onePasswordCallRoute(t *testing.T, svc *OnePasswordConnectorService, pattern, body string) OnePasswordWireStatus {
	t.Helper()
	result, err := onePasswordRouteHandler(t, svc, pattern)(context.Background(), teamapi.Request{
		Method: "POST",
		Path:   pattern,
		Body:   json.RawMessage(body),
	})
	if err != nil {
		t.Fatalf("%s: %v", pattern, err)
	}
	if result.Status != 200 {
		t.Fatalf("%s: status %d, want 200", pattern, result.Status)
	}
	status, ok := result.Body.(OnePasswordWireStatus)
	if !ok {
		t.Fatalf("%s: body is %T, want OnePasswordWireStatus", pattern, result.Body)
	}
	return status
}

func onePasswordFixedNow() *time.Time {
	now := time.Unix(1700000000, 0)
	return &now
}

func TestOnePasswordStatusDisconnectedRoute(t *testing.T) {
	now := onePasswordFixedNow()
	svc := onePasswordTestService(&MemoryOnePasswordStore{}, &fakeOnePasswordFactory{client: goodOnePasswordClient()}, now)

	status := onePasswordCallRoute(t, svc, "/v1/admin/connectors/onepassword/status", `{}`)

	if status.State != "disconnected" {
		t.Fatalf("state = %q, want disconnected", status.State)
	}
	if status.VaultNames == nil || len(status.VaultNames) != 0 {
		t.Fatalf("vaultNames = %v, want empty non-nil", status.VaultNames)
	}
	if status.LoginCount != nil || status.Error != nil {
		t.Fatalf("loginCount/error = %v/%v, want nil/nil", status.LoginCount, status.Error)
	}
	encoded, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"state":"disconnected","vaultNames":[],"loginCount":null,"error":null}`
	if string(encoded) != want {
		t.Fatalf("wire = %s, want %s", encoded, want)
	}
	if svc.Connected() {
		t.Fatal("Connected() = true on a fresh service")
	}
}

// TestOnePasswordConnectWithTokenSuccess: the Bun #save path —
// vaults list, Login items counted across vaults with either
// casing, trimmed token sealed, index served from memory.
func TestOnePasswordConnectWithTokenSuccess(t *testing.T) {
	now := onePasswordFixedNow()
	mem := &MemoryOnePasswordStore{}
	factory := &fakeOnePasswordFactory{client: goodOnePasswordClient()}
	svc := onePasswordTestService(mem, factory, now)

	status := onePasswordCallRoute(t, svc, "/v1/admin/connectors/onepassword/connect",
		`{"token":"  ops_fake-service-token  "}`)

	if status.State != "connected" {
		t.Fatalf("state = %q, want connected (error %v)", status.State, status.Error)
	}
	if len(status.VaultNames) != 2 || status.VaultNames[0] != "Shared with OpenBot" || status.VaultNames[1] != "Private" {
		t.Fatalf("vaultNames = %v", status.VaultNames)
	}
	if status.LoginCount == nil || *status.LoginCount != 3 {
		t.Fatalf("loginCount = %v, want 3 (2 LOGIN + 1 Login, NOTE excluded)", status.LoginCount)
	}
	if status.Error != nil {
		t.Fatalf("error = %v, want nil", *status.Error)
	}
	if len(factory.tokens) != 1 || factory.tokens[0] != "ops_fake-service-token" {
		t.Fatalf("factory tokens = %q, want the trimmed token once", factory.tokens)
	}
	rec, err := mem.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rec == nil || rec.Token != "ops_fake-service-token" || rec.AccountID != nil {
		t.Fatalf("stored record = %+v", rec)
	}
	if rec.ConnectedAt != now.UnixMilli() {
		t.Fatalf("connectedAt = %d, want %d", rec.ConnectedAt, now.UnixMilli())
	}

	// A status right after connect serves the fresh index
	// without another vault read.
	calls := factory.calls.Load()
	again := onePasswordCallRoute(t, svc, "/v1/admin/connectors/onepassword/status", `{}`)
	if again.State != "connected" || again.LoginCount == nil || *again.LoginCount != 3 {
		t.Fatalf("status after connect = %+v", again)
	}
	if factory.calls.Load() != calls {
		t.Fatalf("factory called again on fresh status (%d -> %d)", calls, factory.calls.Load())
	}
}

func TestOnePasswordConnectTokenRejected(t *testing.T) {
	now := onePasswordFixedNow()
	mem := &MemoryOnePasswordStore{}
	factory := &fakeOnePasswordFactory{err: errors.New("invalid service account token")}
	svc := onePasswordTestService(mem, factory, now)

	status := onePasswordCallRoute(t, svc, "/v1/admin/connectors/onepassword/connect",
		`{"token":"ops_fake-bad-token"}`)

	if status.State != "disconnected" {
		t.Fatalf("state = %q, want disconnected", status.State)
	}
	if status.Error == nil || *status.Error != onePasswordTextTokenRejected {
		t.Fatalf("error = %v, want token-rejected text", status.Error)
	}
	rec, err := mem.Load(context.Background())
	if err != nil || rec != nil {
		t.Fatalf("stored record = %+v, %v; want nothing persisted", rec, err)
	}
}

func TestOnePasswordConnectNoVault(t *testing.T) {
	now := onePasswordFixedNow()
	mem := &MemoryOnePasswordStore{}
	factory := &fakeOnePasswordFactory{client: &fakeOnePasswordClient{
		vaults: nil,
		items:  map[string][]OnePasswordItem{},
	}}
	svc := onePasswordTestService(mem, factory, now)

	status := svc.ConnectWithToken(context.Background(), "ops_fake-token")

	if status.State != "disconnected" || status.Error == nil || *status.Error != onePasswordTextNoVault {
		t.Fatalf("status = %+v, want disconnected + no-vault error", status)
	}
	rec, _ := mem.Load(context.Background())
	if rec != nil {
		t.Fatalf("stored record = %+v, want nothing persisted", rec)
	}
}

// TestOnePasswordConnectMissingCLI: no `op` binary is an honest
// error, never a successful connection.
func TestOnePasswordConnectMissingCLI(t *testing.T) {
	now := onePasswordFixedNow()
	mem := &MemoryOnePasswordStore{}
	factory := &fakeOnePasswordFactory{err: ErrOnePasswordCLIMissing}
	svc := onePasswordTestService(mem, factory, now)

	status := svc.ConnectWithToken(context.Background(), "ops_fake-token")

	if status.State != "disconnected" || status.Error == nil || *status.Error != onePasswordTextCLIMissing {
		t.Fatalf("status = %+v, want disconnected + CLI-missing error", status)
	}
	rec, _ := mem.Load(context.Background())
	if rec != nil {
		t.Fatalf("stored record = %+v, want nothing persisted", rec)
	}
}

// TestOnePasswordConnectFailureKeepsPriorConnection: Bun parity
// — #save fails before the write, so a bad new token does not
// drop the working connection; the reason rides status.error.
func TestOnePasswordConnectFailureKeepsPriorConnection(t *testing.T) {
	now := onePasswordFixedNow()
	mem := &MemoryOnePasswordStore{}
	factory := &fakeOnePasswordFactory{client: goodOnePasswordClient()}
	svc := onePasswordTestService(mem, factory, now)

	good := svc.ConnectWithToken(context.Background(), "ops_fake-good")
	if good.State != "connected" || good.Error != nil {
		t.Fatalf("good connect = %+v", good)
	}
	factory.err = errors.New("invalid service account token")
	factory.client = nil

	bad := svc.ConnectWithToken(context.Background(), "ops_fake-bad")
	if bad.State != "connected" {
		t.Fatalf("state after failed reconnect = %q, want connected", bad.State)
	}
	if bad.Error == nil || *bad.Error != onePasswordTextTokenRejected {
		t.Fatalf("error = %v, want token-rejected", bad.Error)
	}
	if len(bad.VaultNames) != 2 {
		t.Fatalf("vaultNames after failed reconnect = %v, want the prior index", bad.VaultNames)
	}
	rec, _ := mem.Load(context.Background())
	if rec == nil || rec.Token != "ops_fake-good" {
		t.Fatalf("stored record = %+v, want the good token kept", rec)
	}
}

func TestOnePasswordDisconnectRoute(t *testing.T) {
	now := onePasswordFixedNow()
	mem := &MemoryOnePasswordStore{}
	svc := onePasswordTestService(mem, &fakeOnePasswordFactory{client: goodOnePasswordClient()}, now)

	connected := svc.ConnectWithToken(context.Background(), "ops_fake-token")
	if connected.State != "connected" {
		t.Fatalf("connect = %+v", connected)
	}
	status := onePasswordCallRoute(t, svc, "/v1/admin/connectors/onepassword/disconnect", `{}`)

	if status.State != "disconnected" || len(status.VaultNames) != 0 || status.LoginCount != nil || status.Error != nil {
		t.Fatalf("disconnect status = %+v", status)
	}
	rec, _ := mem.Load(context.Background())
	if rec != nil || svc.Connected() {
		t.Fatalf("after disconnect: record=%+v connected=%v", rec, svc.Connected())
	}
}

// TestOnePasswordFileStoreRoundTripAndSeal: the file store is
// the Bun envelope ({version:1, record:base64 obk1 JSON}) — the
// plaintext token never lands on disk, a fresh service Load +
// Refresh restores the connected status, and a Bun-written
// record (sealed with the same cipher shape) loads here.
func TestOnePasswordFileStoreRoundTripAndSeal(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	now := onePasswordFixedNow()
	factory := &fakeOnePasswordFactory{client: goodOnePasswordClient()}
	svc := onePasswordTestService(NewFileOnePasswordStore(cipher, dir), factory, now)

	status := svc.ConnectWithToken(context.Background(), "ops_fake-file-token")
	if status.State != "connected" {
		t.Fatalf("connect = %+v", status)
	}
	raw, err := os.ReadFile(filepath.Join(dir, onePasswordConnectorFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "ops_fake-file-token") {
		t.Fatal("plaintext token found in the store file")
	}
	var envelope struct {
		Version int    `json:"version"`
		Record  string `json:"record"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Version != 1 || envelope.Record == "" {
		t.Fatalf("envelope = %+v, want {version:1, record:<sealed>}", envelope)
	}

	svc2 := onePasswordTestService(NewFileOnePasswordStore(cipher, dir), factory, now)
	if err := svc2.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	restored := svc2.Refresh(context.Background())
	if restored.State != "connected" || restored.LoginCount == nil || *restored.LoginCount != 3 {
		t.Fatalf("restored status = %+v", restored)
	}

	// Bun-written record: seal the exact Bun JSON payload.
	sealed, err := cipher.Seal(`{"token":"ops_fake-bun","accountId":null,"connectedAt":42}`)
	if err != nil {
		t.Fatal(err)
	}
	bunRaw, err := json.Marshal(map[string]any{"version": 1, "record": sealed})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, onePasswordConnectorFile), bunRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	rec, err := NewFileOnePasswordStore(cipher, dir).Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rec == nil || rec.Token != "ops_fake-bun" || rec.ConnectedAt != 42 || rec.AccountID != nil {
		t.Fatalf("Bun-written record loaded as %+v", rec)
	}
}

func TestOnePasswordRouteValidation(t *testing.T) {
	now := onePasswordFixedNow()
	svc := onePasswordTestService(&MemoryOnePasswordStore{}, &fakeOnePasswordFactory{client: goodOnePasswordClient()}, now)

	cases := []struct {
		name    string
		pattern string
		body    string
	}{
		{"connect missing token", "/v1/admin/connectors/onepassword/connect", `{}`},
		{"connect blank token", "/v1/admin/connectors/onepassword/connect", `{"token":"   "}`},
		{"connect numeric token", "/v1/admin/connectors/onepassword/connect", `{"token":123}`},
		{"connect overlong token", "/v1/admin/connectors/onepassword/connect", fmt.Sprintf(`{"token":%q}`, strings.Repeat("a", 4097))},
		{"status non-empty body", "/v1/admin/connectors/onepassword/status", `{"x":1}`},
		{"disconnect non-empty body", "/v1/admin/connectors/onepassword/disconnect", `{"x":1}`},
		{"status array body", "/v1/admin/connectors/onepassword/status", `[]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := onePasswordRouteHandler(t, svc, tc.pattern)(context.Background(), teamapi.Request{
				Method: "POST",
				Path:   tc.pattern,
				Body:   json.RawMessage(tc.body),
			})
			if err == nil {
				t.Fatalf("err = nil, want invalid_request")
			}
			var apiErr *teamapi.Error
			if !errors.As(err, &apiErr) || apiErr.Code != "invalid_request" || apiErr.Status != 400 {
				t.Fatalf("err = %v, want teamapi invalid_request 400", err)
			}
			if strings.Contains(err.Error(), "ops_fake") {
				t.Fatalf("err leaks the token: %v", err)
			}
		})
	}
}

// TestOnePasswordErrorRedactsToken: a driver error echoing the
// token surfaces scrubbed.
func TestOnePasswordErrorRedactsToken(t *testing.T) {
	now := onePasswordFixedNow()
	factory := &fakeOnePasswordFactory{err: errors.New("upstream replied ops_SUPERSECRET twice ops_SUPERSECRET")}
	svc := onePasswordTestService(&MemoryOnePasswordStore{}, factory, now)

	status := svc.ConnectWithToken(context.Background(), "ops_SUPERSECRET")

	if status.Error == nil {
		t.Fatal("error = nil, want the unexpected-answer text")
	}
	if strings.Contains(*status.Error, "ops_SUPERSECRET") {
		t.Fatalf("error leaks the token: %q", *status.Error)
	}
	if !strings.Contains(*status.Error, "[redacted]") {
		t.Fatalf("error = %q, want [redacted] markers", *status.Error)
	}
	encoded, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "ops_SUPERSECRET") {
		t.Fatalf("wire leaks the token: %s", encoded)
	}
}

// TestOnePasswordPassingErrorTexts: rate-limit and unreachable
// classifications (Bun passingFailureText).
func TestOnePasswordPassingErrorTexts(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"rate limited", errors.New("RateLimitExceededError: rate limit exceeded"), onePasswordTextRequestLimit},
		{"unreachable", errors.New("error sending request: dial tcp: connect: connection refused"), onePasswordTextUnreachable},
		{"http 429", &OnePasswordHTTPError{StatusCode: 429}, onePasswordTextRequestLimit},
		{"http 401", &OnePasswordHTTPError{StatusCode: 401}, onePasswordTextTokenRejected},
		{"http 403", &OnePasswordHTTPError{StatusCode: 403}, onePasswordTextTokenRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := onePasswordFixedNow()
			factory := &fakeOnePasswordFactory{err: tc.err}
			svc := onePasswordTestService(&MemoryOnePasswordStore{}, factory, now)
			status := svc.ConnectWithToken(context.Background(), "ops_fake-token")
			if status.Error == nil || *status.Error != tc.want {
				t.Fatalf("error = %v, want %q", status.Error, tc.want)
			}
		})
	}
}

// TestOnePasswordRefreshFailureKeepsIndex: a stale-index
// rebuild failure reports readFailed but keeps serving the last
// good index in the connected state; the next good read clears
// the error.
func TestOnePasswordRefreshFailureKeepsIndex(t *testing.T) {
	now := onePasswordFixedNow()
	factory := &fakeOnePasswordFactory{client: goodOnePasswordClient()}
	svc := onePasswordTestService(&MemoryOnePasswordStore{}, factory, now)
	if err := svc.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	connected := svc.ConnectWithToken(context.Background(), "ops_fake-token")
	if connected.State != "connected" {
		t.Fatalf("connect = %+v", connected)
	}

	*now = now.Add(time.Minute)
	factory.err = errors.New("vault read exploded")
	factory.client = nil
	stale := svc.Refresh(context.Background())
	if stale.State != "connected" {
		t.Fatalf("state = %q, want connected", stale.State)
	}
	if stale.Error == nil || *stale.Error != onePasswordTextReadFailed {
		t.Fatalf("error = %v, want read-failed text", stale.Error)
	}
	if len(stale.VaultNames) != 2 || stale.LoginCount == nil || *stale.LoginCount != 3 {
		t.Fatalf("stale status lost the last good index: %+v", stale)
	}

	*now = now.Add(time.Minute)
	factory.err = nil
	factory.client = &fakeOnePasswordClient{
		vaults: []OnePasswordVault{{ID: "v-only", Title: "Only"}},
		items: map[string][]OnePasswordItem{
			"v-only": {{ID: "i9", Title: "Solo", Category: "Login"}},
		},
	}
	fresh := svc.Refresh(context.Background())
	if fresh.Error != nil {
		t.Fatalf("error after recovery = %v, want nil", *fresh.Error)
	}
	if len(fresh.VaultNames) != 1 || fresh.VaultNames[0] != "Only" {
		t.Fatalf("fresh vaultNames = %v, want the rebuilt index", fresh.VaultNames)
	}
}

// TestOnePasswordWireStatusCaps: the Bun wireStatus caps — 500
// vaults, 1024 UTF-16 units per name, 2000 per error — and the
// disconnected projection dropping names/count.
func TestOnePasswordWireStatusCaps(t *testing.T) {
	names := make([]string, 0, 501)
	names = append(names, strings.Repeat("é", 2000)) // 2000 UTF-16 units -> 1024 kept
	names = append(names, strings.Repeat("😀", 600))  // 1200 UTF-16 units -> 512 kept
	for i := 2; i < 501; i++ {
		names = append(names, fmt.Sprintf("vault-%d", i))
	}
	count := 7
	longErr := strings.Repeat("x", 3000)
	wire := onePasswordWireStatus(onePasswordStatus{
		state:      "connected",
		vaultNames: names,
		loginCount: &count,
		errText:    &longErr,
	})
	if len(wire.VaultNames) != 500 {
		t.Fatalf("vaultNames = %d entries, want 500 cap", len(wire.VaultNames))
	}
	if got := utf16Len(wire.VaultNames[0]); got != 1024 {
		t.Fatalf("long BMP name = %d UTF-16 units, want 1024", got)
	}
	if got := utf16Len(wire.VaultNames[1]); got != 1024 {
		t.Fatalf("astral name = %d UTF-16 units, want 1024", got)
	}
	if wire.LoginCount == nil || *wire.LoginCount != 7 {
		t.Fatalf("loginCount = %v, want 7", wire.LoginCount)
	}
	if wire.Error == nil || utf16Len(*wire.Error) != 2000 {
		t.Fatalf("error = %d UTF-16 units, want 2000 cap", utf16Len(*wire.Error))

	}

	down := onePasswordWireStatus(onePasswordStatus{
		state:      "choose-account",
		vaultNames: names,
		loginCount: &count,
	})
	if down.State != "disconnected" || len(down.VaultNames) != 0 || down.LoginCount != nil {
		t.Fatalf("choose-account projection = %+v, want bare disconnected", down)
	}
}

func TestOnePasswordRoutesShapeAndAttach(t *testing.T) {
	now := onePasswordFixedNow()
	svc := onePasswordTestService(&MemoryOnePasswordStore{}, &fakeOnePasswordFactory{client: goodOnePasswordClient()}, now)

	routes := OnePasswordRoutes(svc)
	wantPatterns := []string{
		"/v1/admin/connectors/onepassword/status",
		"/v1/admin/connectors/onepassword/connect",
		"/v1/admin/connectors/onepassword/disconnect",
	}
	if len(routes) != len(wantPatterns) {
		t.Fatalf("routes = %d, want %d", len(routes), len(wantPatterns))
	}
	for i, route := range routes {
		if route.Method != "POST" || route.Pattern != wantPatterns[i] {
			t.Fatalf("route %d = %s %s", i, route.Method, route.Pattern)
		}
		if route.Capability != CapabilityOnePassword || !route.Admin {
			t.Fatalf("route %s capability/admin = %q/%v, want %s/true", route.Pattern, route.Capability, route.Admin, CapabilityOnePassword)
		}
		if route.Handler == nil {
			t.Fatalf("route %s has no handler", route.Pattern)
		}
	}
	if CapabilityOnePassword != "onepassword-connector-v1" {
		t.Fatalf("capability const = %q", CapabilityOnePassword)
	}

	// WithOnePassword attaches to a live router without
	// panicking; the announcement flip is the coordinator's
	// manifest line, not asserted here.
	router := teamapi.NewRouter(nil, "0.0.0-test")
	WithOnePassword(router, svc)
	WithOnePassword(router, nil)
	WithOnePassword(nil, svc)

	// A nil service answers the honest Bun 400, never a panic.
	for _, route := range OnePasswordRoutes(nil) {
		if _, err := route.Handler(context.Background(), teamapi.Request{Body: json.RawMessage(`{}`)}); err == nil {
			t.Fatalf("nil-service %s: err = nil, want unsupported", route.Pattern)
		}
	}
}
