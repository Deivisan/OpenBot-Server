package teamapi

// Lane publish_signedin hermetic tests: a fake account whose
// BearerToken performs the real access-token exchange shape
// against an httptest loopback CentralAuth (POST
// /v1/auth/access-token with the session fixture, account
// fetchBearer parity, session-token fallback), the sibling fake
// marketplace server (marketplace_remote_test.go) behind it, and
// the shared SQLite fixture. Zero external network, zero real
// userData, zero real tokens — every credential below is a canned
// fixture asserted to never appear in a route body or an error.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

const (
	publishSignedInSessionToken = "sess-fixture-do-not-log"
	publishSignedInAccessToken  = "acc-fixture-do-not-log"
)

// --- fake account (MarketplaceRemoteTokenSource) ------------------------

// publishSignedInFakeAccount mirrors account.Client on the seam the
// marketplace client rides: local State gate + BearerToken exchange
// (POST /v1/auth/access-token with the session token; any failure
// falls back to the session token, account.fetchBearer parity).
// Mutable state lets one test flip signed_out -> signed_in ->
// signed_out on the same router.
type publishSignedInFakeAccount struct {
	mu         sync.Mutex
	state      string
	session    string
	apiURL     string
	httpClient *http.Client
}

var _ MarketplaceRemoteTokenSource = (*publishSignedInFakeAccount)(nil)

func (f *publishSignedInFakeAccount) State() string {
	if f == nil {
		return "signed_out"
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

func (f *publishSignedInFakeAccount) APIURL() string {
	if f == nil {
		return ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.apiURL
}

func (f *publishSignedInFakeAccount) setState(state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = state
}

func (f *publishSignedInFakeAccount) BearerToken(ctx context.Context) (string, error) {
	if f == nil {
		return "", errors.New("publish_signedin fake: nil account")
	}
	f.mu.Lock()
	state, session, apiURL, client := f.state, f.session, f.apiURL, f.httpClient
	f.mu.Unlock()
	if state != "signed_in" {
		// Signed out: no exchange, no request leaves the host.
		return "", errors.New("publish_signedin fake: signed out")
	}
	if client == nil {
		client = http.DefaultClient
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/v1/auth/access-token", nil)
	if err != nil {
		return session, nil // fetchBearer fallback
	}
	req.Header.Set("Authorization", "Bearer "+session)
	resp, err := client.Do(req)
	if err != nil {
		return session, nil // fetchBearer fallback
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return session, nil // fetchBearer fallback
	}
	var out struct {
		AccessToken string `json:"accessToken"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || strings.TrimSpace(out.AccessToken) == "" {
		return session, nil // fetchBearer fallback
	}
	return out.AccessToken, nil
}

// --- fake CentralAuth: access-token exchange + sibling marketplace -------

type publishSignedInCentralAuth struct {
	fake *marketplaceRemoteFakeCentralAuth

	mu            sync.Mutex
	exchangeAuths []string
}

func (c *publishSignedInCentralAuth) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/auth/access-token" {
			c.mu.Lock()
			c.exchangeAuths = append(c.exchangeAuths, r.Header.Get("Authorization"))
			c.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accessToken":"` + publishSignedInAccessToken + `"}`))
			return
		}
		c.fake.handler().ServeHTTP(w, r)
	})
}

func (c *publishSignedInCentralAuth) exchanges() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string{}, c.exchangeAuths...)
}

func publishSignedInNewServer(t *testing.T, fake *marketplaceRemoteFakeCentralAuth) (*httptest.Server, *publishSignedInCentralAuth) {
	t.Helper()
	if fake.detailJSON == "" {
		fake.detailJSON = marketplaceRemoteDetailJSON
	}
	if fake.listingJSON == "" {
		fake.listingJSON = marketplaceRemoteListingJSON
	}
	central := &publishSignedInCentralAuth{fake: fake}
	server := httptest.NewServer(central.handler())
	t.Cleanup(server.Close)
	return server, central
}

// publishSignedInRouterFixture mirrors the daemon boot shape:
// extras routes on the router, svc.AgentSource derived from the
// store (daemon/admin.go), rich a1 row for the publish snapshot.
func publishSignedInRouterFixture(t *testing.T) (*Router, *extras.Service, AgentMarketplaceDeps, *SQLStore, *routines.Store) {
	t.Helper()
	local, sqlStore, db, _ := agentMarketplaceFixture(t)
	marketplaceAccountRichAgentRow(t, sqlStore)
	routinesStore := routines.NewStore(db, func(ctx context.Context, id string) (bool, error) {
		_, found, err := sqlStore.Agent(ctx, id)
		return found, err
	})
	svc, _ := extras.LoadService(t.TempDir())
	svc.AgentSource = NewMarketplaceAccountAgentSource(sqlStore)
	router := NewRouter(sqlStore, "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})
	return router, svc, local, sqlStore, routinesStore
}

func publishSignedInInput(acct MarketplaceRemoteTokenSource, client *http.Client, local AgentMarketplaceDeps, rs *routines.Store) MarketplaceAccountDepsInput {
	return MarketplaceAccountDepsInput{
		Account:    acct,
		HTTPClient: client,
		Local:      local,
		Routines:   rs,
	}
}

func publishSignedInCard() string {
	return base64.StdEncoding.EncodeToString(marketplaceRemoteCardPNG())
}

// --- decision matrix -------------------------------------------------------

func TestPublishSignedInDecisionMatrix(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{}
	server, central := publishSignedInNewServer(t, fake)
	_, _, local, _, rs := publishSignedInRouterFixture(t)

	signedIn := &publishSignedInFakeAccount{state: "signed_in", session: publishSignedInSessionToken, apiURL: server.URL, httpClient: server.Client()}
	signedOut := &publishSignedInFakeAccount{state: "signed_out", session: publishSignedInSessionToken, apiURL: server.URL, httpClient: server.Client()}
	var typedNil *publishSignedInFakeAccount

	cases := []struct {
		name       string
		account    MarketplaceRemoteTokenSource
		local      AgentMarketplaceDeps
		wantSigned bool
		wantOK     bool
		wantReason string
	}{
		{"nil account", nil, local, false, false, publishSignedInReasonNoAccount},
		{"typed nil account", typedNil, local, false, false, publishSignedInReasonNoAccount},
		{"signed out", signedOut, local, false, false, publishSignedInReasonNoAccount},
		{"signed in without store", signedIn, AgentMarketplaceDeps{}, true, false, publishSignedInReasonIncomplete},
		{"signed in with store", signedIn, local, true, true, publishSignedInReasonOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wiring, decision := NewPublishSignedInWiring(publishSignedInInput(tc.account, server.Client(), tc.local, rs))
			if decision.SignedIn != tc.wantSigned || decision.RemoteOK != tc.wantOK || wiring.RemoteOK != tc.wantOK {
				t.Fatalf("decision = %+v (wiring.RemoteOK=%v), want signed=%v ok=%v",
					decision, wiring.RemoteOK, tc.wantSigned, tc.wantOK)
			}
			if decision.Reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", decision.Reason, tc.wantReason)
			}
			if tc.wantOK {
				if strings.Join(decision.Capabilities, ",") != strings.Join(PublishSignedInCapabilities(), ",") {
					t.Fatalf("capabilities = %v, want %v", decision.Capabilities, PublishSignedInCapabilities())
				}
			} else if decision.Capabilities != nil {
				t.Fatalf("capabilities = %v, want nil while gated", decision.Capabilities)
			}
			if PublishSignedInGate(tc.account) != tc.wantSigned {
				t.Fatalf("PublishSignedInGate = %v, want %v", PublishSignedInGate(tc.account), tc.wantSigned)
			}
		})
	}

	// The capability list is a fresh copy: mutating it must not
	// poison the next caller's view of the gate.
	caps := PublishSignedInCapabilities()
	caps[0] = "mutated"
	if got := PublishSignedInCapabilities()[0]; got != "agent-publish-v1" {
		t.Fatalf("capabilities poisoned by caller mutation: %q", got)
	}
	// Decision resolution is local: no bearer exchange, no request.
	if got := central.exchanges(); len(got) != 0 {
		t.Fatalf("decision matrix ran %d exchanges, want none", len(got))
	}
	if requests, _, _ := fake.counts(); requests != 0 {
		t.Fatalf("decision matrix sent %d requests, want none", requests)
	}
}

// --- signed-in attach: announce + serve all three surfaces -----------------

func TestPublishSignedInAttachAnnouncesAndServesRoutes(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{}
	server, central := publishSignedInNewServer(t, fake)
	acct := &publishSignedInFakeAccount{state: "signed_in", session: publishSignedInSessionToken, apiURL: server.URL, httpClient: server.Client()}
	router, svc, local, _, rs := publishSignedInRouterFixture(t)

	wiring, decision := NewPublishSignedInWiring(publishSignedInInput(acct, server.Client(), local, rs))
	if !decision.SignedIn || !decision.RemoteOK {
		t.Fatalf("decision = %+v, want signed-in + remote bound", decision)
	}
	announced := wiring.Attach(router, svc)
	for _, want := range PublishSignedInCapabilities() {
		if !capabilityAnnounced(router, want) {
			t.Fatalf("%s not announced with signed-in account: %v", want, announced)
		}
	}
	if !svc.Gate.Open() {
		t.Fatal("install Gate closed with complete signed-in remote installer")
	}
	if svc.Publisher == nil || svc.Installer == nil {
		t.Fatal("extras producers not injected by signed-in attach")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	var bodies []string
	do := func(path, body string) Result {
		t.Helper()
		res := dispatchJSON(t, router, "POST", path, body)
		bodies = append(bodies, agentExtBodyJSON(t, res))
		return res
	}
	res := do("/v1/admin/agents/template-publish", `{"agentId":"a1","card":"`+publishSignedInCard()+`"}`)
	if res.Status != 200 || !strings.Contains(bodies[len(bodies)-1], marketplaceRemoteTestTemplateID) {
		t.Fatalf("template-publish = %d %s, want 200 with template id", res.Status, bodies[len(bodies)-1])
	}
	res = do("/v1/admin/agents/install-template", `{"templateId":"`+marketplaceRemoteTestTemplateID+`","timezone":"UTC","expectedUpdatedAt":"2026-12-01T00:00:00Z"}`)
	if res.Status != 200 || !strings.Contains(bodies[len(bodies)-1], "Helper Bot") {
		t.Fatalf("install-template = %d %s, want 200 Helper Bot", res.Status, bodies[len(bodies)-1])
	}
	res = do("/v1/admin/agents/install-marketplace", `{"listingId":"listing-1","timezone":"UTC","receiptId":"receipt-1"}`)
	if res.Status != 200 || !strings.Contains(bodies[len(bodies)-1], "Renamed Helper") {
		t.Fatalf("install-marketplace = %d %s, want 200 Renamed Helper", res.Status, bodies[len(bodies)-1])
	}
	res = do("/v1/admin/agents/update-marketplace", `{"agentId":"a1","listingId":"listing-1","timezone":"UTC"}`)
	if res.Status != 200 || !strings.Contains(bodies[len(bodies)-1], "Renamed Helper") {
		t.Fatalf("update-marketplace = %d %s, want 200 Renamed Helper", res.Status, bodies[len(bodies)-1])
	}

	// The exchange ran with the session fixture; every marketplace
	// request rode the exchanged access fixture (never the session one).
	exchanges := central.exchanges()
	if len(exchanges) == 0 {
		t.Fatal("no access-token exchange recorded")
	}
	for _, h := range exchanges {
		if h != "Bearer "+publishSignedInSessionToken {
			t.Fatalf("exchange auth = %q, want the session fixture", h)
		}
	}
	fake.mu.Lock()
	authHeaders := append([]string{}, fake.authHeaders...)
	publishes := fake.publishCount
	receipts := append([]string{}, fake.receiptPaths...)
	fake.mu.Unlock()
	if publishes != 1 {
		t.Fatalf("marketplace publishes = %d, want 1", publishes)
	}
	if len(receipts) != 1 || receipts[0] != "/v1/marketplace/agents/listing-1/install" {
		t.Fatalf("receipt paths = %v, want the listing install receipt", receipts)
	}
	if len(authHeaders) == 0 {
		t.Fatal("no marketplace requests recorded")
	}
	for _, h := range authHeaders {
		if h != "Bearer "+publishSignedInAccessToken {
			t.Fatalf("marketplace auth = %q, want the exchanged access fixture", h)
		}
	}
	for _, body := range bodies {
		if strings.Contains(body, publishSignedInSessionToken) || strings.Contains(body, publishSignedInAccessToken) {
			t.Fatalf("route body leaks a credential: %s", body)
		}
	}
}

// --- signed-out attach: gated, honest 400s, zero requests ------------------

func TestPublishSignedInSignedOutStaysGatedAndSilent(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{}
	server, central := publishSignedInNewServer(t, fake)
	acct := &publishSignedInFakeAccount{state: "signed_out", session: publishSignedInSessionToken, apiURL: server.URL, httpClient: server.Client()}
	router, svc, local, _, rs := publishSignedInRouterFixture(t)

	wiring, decision := NewPublishSignedInWiring(publishSignedInInput(acct, server.Client(), local, rs))
	if decision.SignedIn || decision.RemoteOK || decision.Capabilities != nil {
		t.Fatalf("signed-out decision = %+v, want fully gated", decision)
	}
	wiring.Attach(router, svc)
	for _, name := range PublishSignedInCapabilities() {
		if capabilityAnnounced(router, name) {
			t.Fatalf("%s announced while signed out", name)
		}
	}
	if svc.Gate.Open() {
		t.Fatal("install Gate open while signed out")
	}
	if svc.Publisher != nil || svc.Installer != nil {
		t.Fatal("remote producers injected while signed out")
	}

	// The extras routes (publish/install) are always registered and
	// answer their honest gate 400 without a producer; the update
	// route is only attached by the tail wiring when an updater
	// exists, so signed-out it is not registered at all (404).
	for path, tc := range map[string]struct {
		body string
		want int
	}{
		"/v1/admin/agents/template-publish":    {`{"agentId":"a1","card":"` + publishSignedInCard() + `"}`, 400},
		"/v1/admin/agents/install-marketplace": {`{"listingId":"listing-1","timezone":"UTC","receiptId":"receipt-1"}`, 400},
		"/v1/admin/agents/update-marketplace":  {`{"agentId":"a1","listingId":"listing-1","timezone":"UTC"}`, 404},
	} {
		res := dispatchJSON(t, router, "POST", path, tc.body)
		if res.Status != tc.want {
			t.Fatalf("%s signed-out = %d %s, want %d", path, res.Status, agentExtBodyJSON(t, res), tc.want)
		}
	}
	if requests, publishes, deletes := fake.counts(); requests != 0 || publishes != 0 || deletes != 0 {
		t.Fatalf("signed-out sent requests=%d publishes=%d deletes=%d, want all zero", requests, publishes, deletes)
	}
	if got := central.exchanges(); len(got) != 0 {
		t.Fatalf("signed-out ran %d access-token exchanges, want none", len(got))
	}
}

// --- flip: sign-in after boot announces on re-attach; sign-out closes calls -

func TestPublishSignedInFlipOnReattach(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{}
	server, central := publishSignedInNewServer(t, fake)
	acct := &publishSignedInFakeAccount{state: "signed_out", session: publishSignedInSessionToken, apiURL: server.URL, httpClient: server.Client()}
	router, svc, local, _, rs := publishSignedInRouterFixture(t)
	in := publishSignedInInput(acct, server.Client(), local, rs)
	publishBody := `{"agentId":"a1","card":"` + publishSignedInCard() + `"}`

	// Boot signed out: gated.
	wiring, decision := NewPublishSignedInWiring(in)
	if decision.RemoteOK {
		t.Fatal("signed-out wiring bound remote funcs")
	}
	wiring.Attach(router, svc)
	if capabilityAnnounced(router, "agent-publish-v1") {
		t.Fatal("agent-publish-v1 announced while signed out")
	}
	if res := dispatchJSON(t, router, "POST", "/v1/admin/agents/template-publish", publishBody); res.Status != 400 {
		t.Fatalf("publish signed-out = %d, want honest 400", res.Status)
	}

	// Sign in, rebuild the wiring, re-attach the same router: the
	// three capabilities flip on (Attach is the consolidated
	// re-decision; producers inject into svc's still-nil fields).
	acct.setState("signed_in")
	wiring, decision = NewPublishSignedInWiring(in)
	if !decision.SignedIn || !decision.RemoteOK {
		t.Fatalf("signed-in decision = %+v, want bound", decision)
	}
	wiring.Attach(router, svc)
	for _, want := range PublishSignedInCapabilities() {
		if !capabilityAnnounced(router, want) {
			t.Fatalf("%s not announced after sign-in re-attach", want)
		}
	}
	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/template-publish", publishBody)
	if res.Status != 200 {
		t.Fatalf("publish after sign-in = %d %s, want 200", res.Status, agentExtBodyJSON(t, res))
	}

	// Sign out again without re-attaching: the announcement is an
	// attach-time ruling, but the per-request gate closes — the
	// call fails honestly and no request leaves the host.
	acct.setState("signed_out")
	_, publishesBefore, _ := fake.counts()
	exchangesBefore := len(central.exchanges())
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/template-publish", publishBody)
	if res.Status == 200 {
		t.Fatalf("publish after sign-out = 200 %s, want honest failure", agentExtBodyJSON(t, res))
	}
	if _, publishesAfter, _ := fake.counts(); publishesAfter != publishesBefore {
		t.Fatalf("sign-out publish reached CentralAuth (publishes %d -> %d)", publishesBefore, publishesAfter)
	}
	if got := len(central.exchanges()); got != exchangesBefore {
		t.Fatalf("sign-out ran an access-token exchange (%d -> %d)", exchangesBefore, got)
	}
}

// --- remote failure hygiene ----------------------------------------------------

func TestPublishSignedInUnauthorizedLeaksNoToken(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{rejectStatus: http.StatusUnauthorized}
	server, _ := publishSignedInNewServer(t, fake)
	acct := &publishSignedInFakeAccount{state: "signed_in", session: publishSignedInSessionToken, apiURL: server.URL, httpClient: server.Client()}
	_, _, local, _, rs := publishSignedInRouterFixture(t)

	wiring, decision := NewPublishSignedInWiring(publishSignedInInput(acct, server.Client(), local, rs))
	if !decision.RemoteOK {
		t.Fatalf("decision = %+v, want bound", decision)
	}
	_, err := wiring.LocalDeps().RemotePublish("a1", publishSignedInCard())
	if err == nil {
		t.Fatal("publish against 401 CentralAuth succeeded, want error")
	}
	if strings.Contains(err.Error(), publishSignedInSessionToken) || strings.Contains(err.Error(), publishSignedInAccessToken) {
		t.Fatalf("error leaks a credential: %v", err)
	}
}
