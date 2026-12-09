package connectors

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Hermetic coverage for whatsapp-agent-connector-v1 against the
// pinned contract (whatsapp-agent-connector-v1.ts:36-46) and the Bun
// producer semantics (messaging-service.ts:542-649). A fake probe,
// a fake agent lookup and the in-memory credential store stand in
// for the Cloud API, the agent list and the sealed file: no network
// (the HTTP probe tests use a loopback httptest server), no
// userData, no real token.

const whatsappAgentFakeToken = "fake-whatsapp-agent-token-123456"

type fakeWhatsAppAgentProbe struct {
	offset    *int64
	err       error
	calls     int
	gotTokens []string
}

func (f *fakeWhatsAppAgentProbe) Probe(ctx context.Context, token string) (*int64, error) {
	f.calls++
	f.gotTokens = append(f.gotTokens, token)
	if f.err != nil {
		return nil, f.err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f.offset, nil
}

func whatsappAgentTestService(probe *fakeWhatsAppAgentProbe, store MessagingCredentialStore, agents map[string]string) *WhatsAppAgentService {
	return NewWhatsAppAgentService(WhatsAppAgentOptions{
		Driver:      probe,
		Credentials: store,
		AgentName: func(_ context.Context, id string) (string, bool) {
			name, ok := agents[id]
			return name, ok
		},
	})
}

func whatsappAgentWantWorkspaceID(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "wa-" + hex.EncodeToString(sum[:])[:24]
}

func whatsappAgentCallErr(t *testing.T, h teamapi.Handler, body string) error {
	t.Helper()
	_, err := h(context.Background(), teamapi.Request{Method: "POST", Body: json.RawMessage(body)})
	if err == nil {
		t.Fatalf("handler(%s) succeeded, want error", body)
	}
	return err
}

func whatsappAgentConnectBody(token, agentID string) string {
	return fmt.Sprintf(`{"token":%q,"agentId":%q}`, token, agentID)
}

func TestWhatsAppAgentOverviewEmptyHonest(t *testing.T) {
	// No service at all: the routes still answer the honest empty
	// overview (200, never 500 — not connected is a state).
	routes := WhatsAppAgentRoutes(nil)
	if got := whatsappCapsBodyJSON(t, whatsappCapsCall(t, routes[0].Handler, `{}`)); got != `{"connections":[]}` {
		t.Fatalf("nil-service overview = %s, want {\"connections\":[]}", got)
	}
	if err := whatsappAgentCallErr(t, routes[0].Handler, `{"workspaceId":"x"}`); err != nil {
		whatsappWiringCheckErr(t, err, "invalid_request", 400)
	}
	// A wired but empty service answers the same.
	svc := whatsappAgentTestService(&fakeWhatsAppAgentProbe{}, &MemoryMessagingCredentialStore{}, nil)
	if got := whatsappCapsBodyJSON(t, whatsappCapsCall(t, whatsappAgentOverview(svc), ``)); got != `{"connections":[]}` {
		t.Fatalf("empty overview = %s, want {\"connections\":[]}", got)
	}
}

func TestWhatsAppAgentConnectShapeAndOverview(t *testing.T) {
	offset := int64(42)
	probe := &fakeWhatsAppAgentProbe{offset: &offset}
	store := &MemoryMessagingCredentialStore{}
	svc := whatsappAgentTestService(probe, store, map[string]string{"agent-1": "  Helper Bot  "})

	// Token arrives padded: Bun trims before the shape check.
	res := whatsappCapsCall(t, whatsappAgentConnect(svc), whatsappAgentConnectBody("  "+whatsappAgentFakeToken+"  ", "agent-1"))
	wantWS := whatsappAgentWantWorkspaceID(whatsappAgentFakeToken)
	encoded, _ := json.Marshal(res.Body)
	if string(encoded) != fmt.Sprintf(`{"workspaceId":%q}`, wantWS) {
		t.Fatalf("connect body = %s, want workspaceId %q", encoded, wantWS)
	}
	if strings.Contains(string(encoded), whatsappAgentFakeToken) {
		t.Fatal("connect response leaks the token")
	}
	if probe.calls != 1 || probe.gotTokens[0] != whatsappAgentFakeToken {
		t.Fatalf("probe calls=%d tokens=%v, want one trimmed-token probe", probe.calls, probe.gotTokens)
	}

	// Sealed record: Bun value keys, offset seeded from the probe.
	stored, err := store.LoadCredentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	values := stored[messagingConnectionID(PlatformWhatsAppAgent, wantWS)]
	if values[whatsappAgentCredentialKey] != whatsappAgentFakeToken ||
		values["whatsappAgentWorkspaceId"] != wantWS ||
		values["chatTitle"] != "Helper Bot" ||
		values["whatsappAgentOffset"] != "42" ||
		values["orchestratorAgentId"] != "agent-1" {
		t.Fatalf("stored values = %v", values)
	}

	// Overview: the contract connection shape, state "connecting"
	// (no polling transport producer on this host yet — never a
	// fabricated "connected"), token nowhere in the answer.
	overview := whatsappCapsBodyJSON(t, whatsappCapsCall(t, whatsappAgentOverview(svc), `{}`))
	want := fmt.Sprintf(`{"connections":[{"workspaceId":%q,"platform":"whatsapp-agent","enabled":true,"state":"connecting","workspaceName":"Helper Bot","botUserId":null,"missingScopes":[],"retryAt":null,"credentials":"saved","orchestratorAgentId":"agent-1"}]}`, wantWS)
	if overview != want {
		t.Fatalf("overview = %s\nwant     %s", overview, want)
	}
	if strings.Contains(overview, whatsappAgentFakeToken) {
		t.Fatal("overview leaks the token")
	}
}

func TestWhatsAppAgentConnectErrors(t *testing.T) {
	agents := map[string]string{"agent-1": "Helper"}

	t.Run("no driver is honest unsupported", func(t *testing.T) {
		svc := NewWhatsAppAgentService(WhatsAppAgentOptions{
			Credentials: &MemoryMessagingCredentialStore{},
			AgentName:   func(context.Context, string) (string, bool) { return "Helper", true },
		})
		err := whatsappAgentCallErr(t, whatsappAgentConnect(svc), whatsappAgentConnectBody(whatsappAgentFakeToken, "agent-1"))
		whatsappWiringCheckErr(t, err, "unsupported", 400)
		if te := err.(*teamapi.Error); te.Message != whatsappAgentUnsupportedText {
			t.Fatalf("message = %q, want Bun unsupported text", te.Message)
		}
	})

	t.Run("no agent lookup is honest unsupported", func(t *testing.T) {
		svc := NewWhatsAppAgentService(WhatsAppAgentOptions{Driver: &fakeWhatsAppAgentProbe{}})
		err := whatsappAgentCallErr(t, whatsappAgentConnect(svc), whatsappAgentConnectBody(whatsappAgentFakeToken, "agent-1"))
		whatsappWiringCheckErr(t, err, "unsupported", 400)
	})

	t.Run("agent missing", func(t *testing.T) {
		probe := &fakeWhatsAppAgentProbe{}
		svc := whatsappAgentTestService(probe, &MemoryMessagingCredentialStore{}, agents)
		err := whatsappAgentCallErr(t, whatsappAgentConnect(svc), whatsappAgentConnectBody(whatsappAgentFakeToken, "agent-404"))
		whatsappWiringCheckErr(t, err, "invalid_request", 400)
		if te := err.(*teamapi.Error); te.Message != whatsappAgentMissingText {
			t.Fatalf("message = %q, want Bun agent-missing text", te.Message)
		}
		if probe.calls != 0 {
			t.Fatalf("probe calls = %d, want 0 (agent check precedes the probe)", probe.calls)
		}
	})

	t.Run("token refused keeps state and never logs the token", func(t *testing.T) {
		var logs []string
		probe := &fakeWhatsAppAgentProbe{
			err: fmt.Errorf("dial failed with %s: %w", whatsappAgentFakeToken, ErrWhatsAppAgentTokenRefused),
		}
		svc := NewWhatsAppAgentService(WhatsAppAgentOptions{
			Driver:      probe,
			Credentials: &MemoryMessagingCredentialStore{},
			AgentName:   func(_ context.Context, id string) (string, bool) { n, ok := agents[id]; return n, ok },
			Logf:        func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
		})
		err := whatsappAgentCallErr(t, whatsappAgentConnect(svc), whatsappAgentConnectBody(whatsappAgentFakeToken, "agent-1"))
		whatsappWiringCheckErr(t, err, "invalid_request", 400)
		if te := err.(*teamapi.Error); te.Message != whatsappAgentRefusedText {
			t.Fatalf("message = %q, want Bun token-refused text", te.Message)
		}
		if got := whatsappCapsBodyJSON(t, whatsappCapsCall(t, whatsappAgentOverview(svc), `{}`)); got != `{"connections":[]}` {
			t.Fatalf("overview after refused probe = %s, want empty", got)
		}
		if joined := strings.Join(logs, "\n"); strings.Contains(joined, whatsappAgentFakeToken) {
			t.Fatalf("log leaks the token: %s", joined)
		}
	})

	t.Run("unreachable is distinct from refused", func(t *testing.T) {
		probe := &fakeWhatsAppAgentProbe{err: errors.New("connection reset")}
		svc := whatsappAgentTestService(probe, &MemoryMessagingCredentialStore{}, agents)
		err := whatsappAgentCallErr(t, whatsappAgentConnect(svc), whatsappAgentConnectBody(whatsappAgentFakeToken, "agent-1"))
		whatsappWiringCheckErr(t, err, "unsupported", 400)
		if te := err.(*teamapi.Error); te.Message != whatsappAgentUnreachableText {
			t.Fatalf("message = %q, want Bun unreachable text", te.Message)
		}
	})

	t.Run("bad token shapes refused before the probe", func(t *testing.T) {
		probe := &fakeWhatsAppAgentProbe{}
		svc := whatsappAgentTestService(probe, &MemoryMessagingCredentialStore{}, agents)
		for _, token := range []string{"short", "has a space inside it ok"} {
			err := whatsappAgentCallErr(t, whatsappAgentConnect(svc), whatsappAgentConnectBody(token, "agent-1"))
			whatsappWiringCheckErr(t, err, "invalid_request", 400)
			if te := err.(*teamapi.Error); te.Message != whatsappAgentRefusedText {
				t.Fatalf("token %q message = %q, want refused text", token[:12], te.Message)
			}
		}
		// Over the contract's string(2048) cap the handler refuses at
		// the field limit before the token shape check.
		err := whatsappAgentCallErr(t, whatsappAgentConnect(svc), whatsappAgentConnectBody(strings.Repeat("x", 2049), "agent-1"))
		whatsappWiringCheckErr(t, err, "invalid_request", 400)
		if probe.calls != 0 {
			t.Fatalf("probe calls = %d, want 0 for shape failures", probe.calls)
		}
	})

	t.Run("missing agentId", func(t *testing.T) {
		svc := whatsappAgentTestService(&fakeWhatsAppAgentProbe{}, &MemoryMessagingCredentialStore{}, agents)
		err := whatsappAgentCallErr(t, whatsappAgentConnect(svc), fmt.Sprintf(`{"token":%q}`, whatsappAgentFakeToken))
		whatsappWiringCheckErr(t, err, "invalid_request", 400)
	})
}

func TestWhatsAppAgentLimit(t *testing.T) {
	store := &MemoryMessagingCredentialStore{}
	probe := &fakeWhatsAppAgentProbe{}
	svc := whatsappAgentTestService(probe, store, map[string]string{"agent-1": "Helper"})
	tokens := make([]string, 0, 6)
	for i := 0; i < 6; i++ {
		tokens = append(tokens, fmt.Sprintf("fake-token-%02d-abcdefghij", i))
	}
	for i := 0; i < 5; i++ {
		whatsappCapsCall(t, whatsappAgentConnect(svc), whatsappAgentConnectBody(tokens[i], "agent-1"))
	}
	// Sixth distinct token: the Bun limit failure, before any probe.
	err := whatsappAgentCallErr(t, whatsappAgentConnect(svc), whatsappAgentConnectBody(tokens[5], "agent-1"))
	whatsappWiringCheckErr(t, err, "invalid_request", 400)
	if te := err.(*teamapi.Error); te.Message != whatsappAgentLimitText {
		t.Fatalf("message = %q, want Bun limit text", te.Message)
	}
	// Reconnecting an existing token at the limit targets the same
	// workspace and is allowed (Bun excludes the target).
	res := whatsappCapsCall(t, whatsappAgentConnect(svc), whatsappAgentConnectBody(tokens[0], "agent-1"))
	encoded, _ := json.Marshal(res.Body)
	if string(encoded) != fmt.Sprintf(`{"workspaceId":%q}`, whatsappAgentWantWorkspaceID(tokens[0])) {
		t.Fatalf("same-token reconnect body = %s", encoded)
	}
}

func TestWhatsAppAgentReplaceAndSameToken(t *testing.T) {
	store := &MemoryMessagingCredentialStore{}
	offset := int64(7)
	probe := &fakeWhatsAppAgentProbe{offset: &offset}
	svc := whatsappAgentTestService(probe, store, map[string]string{"agent-1": "One", "agent-2": "Two"})
	tokenA := "fake-token-alpha-abcdefghij"
	tokenB := "fake-token-bravo-abcdefghij"

	whatsappCapsCall(t, whatsappAgentConnect(svc), whatsappAgentConnectBody(tokenA, "agent-1"))
	wsA := whatsappAgentWantWorkspaceID(tokenA)

	// Replace: a new token into the existing workspace keeps the id,
	// rotates the credential and the orchestrator.
	res := whatsappCapsCall(t, whatsappAgentConnect(svc),
		fmt.Sprintf(`{"token":%q,"agentId":"agent-2","replaceWorkspaceId":%q}`, tokenB, wsA))
	encoded, _ := json.Marshal(res.Body)
	if string(encoded) != fmt.Sprintf(`{"workspaceId":%q}`, wsA) {
		t.Fatalf("replace body = %s, want %q", encoded, wsA)
	}
	stored, _ := store.LoadCredentials(context.Background())
	values := stored[messagingConnectionID(PlatformWhatsAppAgent, wsA)]
	if values[whatsappAgentCredentialKey] != tokenB || values["orchestratorAgentId"] != "agent-2" || values["chatTitle"] != "Two" {
		t.Fatalf("replaced values = %v", values)
	}

	// Same token wins over a (bogus) replace target; a nil-offset
	// probe (204 class) preserves the earlier poll offset.
	probe.offset = nil
	res = whatsappCapsCall(t, whatsappAgentConnect(svc),
		fmt.Sprintf(`{"token":%q,"agentId":"agent-2","replaceWorkspaceId":"wa-does-not-exist"}`, tokenB))
	encoded, _ = json.Marshal(res.Body)
	if string(encoded) != fmt.Sprintf(`{"workspaceId":%q}`, wsA) {
		t.Fatalf("same-token body = %s, want %q", encoded, wsA)
	}
	stored, _ = store.LoadCredentials(context.Background())
	if got := stored[messagingConnectionID(PlatformWhatsAppAgent, wsA)]["whatsappAgentOffset"]; got != "7" {
		t.Fatalf("offset after same-token 204 probe = %q, want preserved 7", got)
	}

	// A different token with a nil-offset probe does NOT inherit the
	// replaced record's offset (Bun: sameKey gate).
	whatsappCapsCall(t, whatsappAgentConnect(svc),
		fmt.Sprintf(`{"token":%q,"agentId":"agent-1","replaceWorkspaceId":%q}`, tokenA, wsA))
	stored, _ = store.LoadCredentials(context.Background())
	if _, present := stored[messagingConnectionID(PlatformWhatsAppAgent, wsA)]["whatsappAgentOffset"]; present {
		t.Fatal("offset inherited across a token change, want absent")
	}
}

func TestWhatsAppAgentDisconnect(t *testing.T) {
	store := &MemoryMessagingCredentialStore{}
	svc := whatsappAgentTestService(&fakeWhatsAppAgentProbe{}, store, map[string]string{"agent-1": "Helper"})

	err := whatsappAgentCallErr(t, whatsappAgentDisconnect(svc), `{"workspaceId":"wa-unknown"}`)
	whatsappWiringCheckErr(t, err, "not_found", 404)
	if te := err.(*teamapi.Error); te.Message != whatsappNotConnectedText {
		t.Fatalf("message = %q, want Bun not-connected text", te.Message)
	}

	whatsappCapsCall(t, whatsappAgentConnect(svc), whatsappAgentConnectBody(whatsappAgentFakeToken, "agent-1"))
	ws := whatsappAgentWantWorkspaceID(whatsappAgentFakeToken)
	res := whatsappCapsCall(t, whatsappAgentDisconnect(svc), fmt.Sprintf(`{"workspaceId":%q}`, ws))
	encoded, _ := json.Marshal(res.Body)
	if string(encoded) != `{}` {
		t.Fatalf("disconnect body = %s, want {}", encoded)
	}
	if got := whatsappCapsBodyJSON(t, whatsappCapsCall(t, whatsappAgentOverview(svc), `{}`)); got != `{"connections":[]}` {
		t.Fatalf("overview after disconnect = %s, want empty", got)
	}
	stored, _ := store.LoadCredentials(context.Background())
	if _, present := stored[messagingConnectionID(PlatformWhatsAppAgent, ws)]; present {
		t.Fatal("credential record survives disconnect")
	}
	err = whatsappAgentCallErr(t, whatsappAgentDisconnect(svc), fmt.Sprintf(`{"workspaceId":%q}`, ws))
	whatsappWiringCheckErr(t, err, "not_found", 404)
}

// whatsappAgentFailStore fails every save (a broken sealed store).
type whatsappAgentFailStore struct{ err error }

func (s whatsappAgentFailStore) LoadCredentials(context.Context) (map[string]map[string]string, error) {
	return map[string]map[string]string{}, nil
}
func (s whatsappAgentFailStore) SaveCredentials(context.Context, string, map[string]string) error {
	return s.err
}
func (s whatsappAgentFailStore) DeleteCredentials(context.Context, string) error { return nil }

func TestWhatsAppAgentStoreFailureKeepsState(t *testing.T) {
	svc := whatsappAgentTestService(&fakeWhatsAppAgentProbe{}, whatsappAgentFailStore{err: errors.New("disk full")}, map[string]string{"agent-1": "Helper"})
	err := whatsappAgentCallErr(t, whatsappAgentConnect(svc), whatsappAgentConnectBody(whatsappAgentFakeToken, "agent-1"))
	whatsappWiringCheckErr(t, err, "host_error", 500)
	if got := whatsappCapsBodyJSON(t, whatsappCapsCall(t, whatsappAgentOverview(svc), `{}`)); got != `{"connections":[]}` {
		t.Fatalf("overview after store failure = %s, want empty (no half-created connection)", got)
	}
}

func TestWhatsAppAgentLoadRestores(t *testing.T) {
	store := &MemoryMessagingCredentialStore{}
	ws := "wa-0123456789abcdef01234567"
	key := messagingConnectionID(PlatformWhatsAppAgent, ws)
	if err := store.SaveCredentials(context.Background(), key, map[string]string{
		whatsappAgentCredentialKey: whatsappAgentFakeToken,
		"whatsappAgentWorkspaceId": ws,
		"chatTitle":                "Restored Bot",
		"whatsappAgentOffset":      "123",
		"whatsappAgentOwnerId":     "5511999",
		"orchestratorAgentId":      "agent-9",
		"unrelatedPlatformRecord":  "ignored",
	}); err != nil {
		t.Fatal(err)
	}
	// A non-agent record sharing the file is skipped, not adopted.
	if err := store.SaveCredentials(context.Background(), "slack:somewhere", map[string]string{"botToken": "x", "workspaceId": "somewhere"}); err != nil {
		t.Fatal(err)
	}

	svc := whatsappAgentTestService(&fakeWhatsAppAgentProbe{}, store, nil)
	if err := svc.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	overview := svc.Overview()
	if len(overview.Connections) != 1 || overview.Connections[0].WorkspaceID != ws ||
		overview.Connections[0].WorkspaceName != "Restored Bot" ||
		overview.Connections[0].OrchestratorAgentID == nil || *overview.Connections[0].OrchestratorAgentID != "agent-9" ||
		overview.Connections[0].State != "connecting" || !overview.Connections[0].Enabled {
		t.Fatalf("restored overview = %+v", overview.Connections)
	}
	// Restored connections disconnect like fresh ones.
	if err := svc.Disconnect(context.Background(), ws); err != nil {
		t.Fatal(err)
	}
}

func TestWhatsAppAgentRoutesTable(t *testing.T) {
	routes := WhatsAppAgentRoutes(nil)
	if len(routes) != 3 {
		t.Fatalf("routes = %d, want 3", len(routes))
	}
	want := []string{
		"/v1/admin/connectors/whatsapp-agent/overview",
		"/v1/admin/connectors/whatsapp-agent/connect",
		"/v1/admin/connectors/whatsapp-agent/disconnect",
	}
	for i, route := range routes {
		if route.Method != "POST" || route.Pattern != want[i] || route.Capability != CapabilityWhatsAppAgent {
			t.Errorf("route %d = %s %s (%s)", i, route.Method, route.Pattern, route.Capability)
		}
		if route.Handler == nil {
			t.Errorf("route %s has no handler", route.Pattern)
		}
		if !route.Admin {
			t.Errorf("route %s Admin=false, want true (Bun requireAdmin)", route.Pattern)
		}
	}
	if CapabilityWhatsAppAgent != "whatsapp-agent-connector-v1" {
		t.Fatalf("capability = %q", CapabilityWhatsAppAgent)
	}
	// WithWhatsAppAgent on a nil router is a safe no-op and announces
	// nothing (the manifest def is the coordinator's teamapi batch).
	if announced := WithWhatsAppAgent(nil, nil); announced != nil {
		t.Fatalf("WithWhatsAppAgent(nil) = %v, want nil (nothing announced)", announced)
	}
}

func TestWhatsAppAgentHTTPProbe(t *testing.T) {
	var gotAuth, gotPath, gotQuery string
	status := http.StatusOK
	body := `{"entry":[],"next_offset":99}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	probe := NewWhatsAppAgentHTTPProbe(srv.URL, srv.Client())
	offset, err := probe.Probe(context.Background(), whatsappAgentFakeToken)
	if err != nil {
		t.Fatal(err)
	}
	if offset == nil || *offset != 99 {
		t.Fatalf("offset = %v, want 99", offset)
	}
	if gotPath != "/agent/v1/updates" || !strings.Contains(gotQuery, "limit=100") || !strings.Contains(gotQuery, "timeout=0") {
		t.Fatalf("probe request = %s?%s", gotPath, gotQuery)
	}
	if gotAuth != "Bearer "+whatsappAgentFakeToken {
		t.Fatal("probe did not carry the Bearer token")
	}

	status = http.StatusNoContent
	body = ""
	offset, err = probe.Probe(context.Background(), whatsappAgentFakeToken)
	if err != nil || offset != nil {
		t.Fatalf("204 probe = %v, %v; want nil offset, nil error", offset, err)
	}

	for name, tc := range map[string]struct {
		status  int
		body    string
		refused bool
	}{
		"401":          {http.StatusUnauthorized, `{"error":{"code":190}}`, true},
		"400 code 100": {http.StatusBadRequest, `{"error":{"code":100}}`, true},
		"500 code 1":   {http.StatusInternalServerError, `{"error":{"code":1}}`, false},
		"garbage 200":  {http.StatusOK, `not json`, false},
	} {
		status, body = tc.status, tc.body
		_, err := probe.Probe(context.Background(), whatsappAgentFakeToken)
		if err == nil {
			t.Fatalf("%s: probe succeeded, want error", name)
		}
		if refused := errors.Is(err, ErrWhatsAppAgentTokenRefused); refused != tc.refused {
			t.Fatalf("%s: refused=%v, want %v (err=%v)", name, refused, tc.refused, err)
		}
		if strings.Contains(err.Error(), whatsappAgentFakeToken) {
			t.Fatalf("%s: probe error leaks the token: %v", name, err)
		}
	}
}
