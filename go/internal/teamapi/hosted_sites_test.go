package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// Hermetic tests for the hosted_sites lane: gated 400 without a
// producer seam, exact list/delete wire shapes with a fake seam,
// the Bun gate order on delete (400 before 403), 409 mapping, and
// the declared-never-announced marker/payment/wallet defs. No
// network, no store writes beyond the in-memory fake.

func hostedSitesDispatch(t *testing.T, router *Router, path, body string) Result {
	t.Helper()
	return router.Dispatch(context.Background(), "POST", path, json.RawMessage(body))
}

func hostedSitesErrMsg(t *testing.T, res Result) string {
	t.Helper()
	body, ok := res.Body.(map[string]any)
	if !ok {
		t.Fatalf("status %d body %v is not an error envelope", res.Status, res.Body)
	}
	errObj, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("status %d body %v has no error object", res.Status, res.Body)
	}
	msg, _ := errObj["message"].(string)
	return msg
}

func hostedSitesDef(t *testing.T, router *Router, name string) CapabilityDef {
	t.Helper()
	var found *CapabilityDef
	for i := range router.defs {
		if router.defs[i].Name == name {
			if found != nil {
				t.Fatalf("def %q declared more than once", name)
			}
			found = &router.defs[i]
		}
	}
	if found == nil {
		t.Fatalf("def %q missing from manifest", name)
	}
	return *found
}

func hostedSitesFakeDeps() HostedSitesDeps {
	expires := "2099-01-01T00:00:00.000Z"
	serverID := "host-1"
	return HostedSitesDeps{
		Sites: func(ctx context.Context) (HostedSitesList, error) {
			return HostedSitesList{
				Limit: -3,
				Used:  2,
				Sites: []HostedSite{
					{
						ID: "site-1", Hostname: "demo.openbot.site",
						URL: "https://demo.openbot.site/", Title: "Demo",
						Description: "first", Framework: "vanilla", Status: "active",
						FileCount: 3, Size: 1024, ExpiresAt: &expires,
						UpdatedAt: "2026-12-09T10:00:00.000Z", ServerID: &serverID,
					},
					{
						ID: "site-2", Hostname: "blog.openbot.site",
						URL: "https://blog.openbot.site/", Title: "Blog",
						Framework: "astro", Status: "expired",
						UpdatedAt: "2026-12-08T10:00:00.000Z",
					},
					// Dropped: duplicate id.
					{ID: "site-1", Framework: "vanilla", Status: "active"},
					// Dropped: unknown framework enum.
					{ID: "site-3", Framework: "hugo", Status: "active"},
					// Dropped: negative size count.
					{ID: "site-4", Framework: "vanilla", Status: "active", Size: -1},
					// Dropped: title over the codec bound.
					{ID: "site-5", Framework: "vanilla", Status: "active", Title: strings.Repeat("x", 1025)},
					// Dropped: empty identifier.
					{ID: "", Framework: "vanilla", Status: "active"},
				},
			}, nil
		},
		Delete: func(ctx context.Context, siteID string) error { return nil },
	}
}

func TestHostedSitesNilSeamGatedUnannounced(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithHostedSitesCapabilities(HostedSitesDeps{})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without producer seams", announced)
	}
	for _, name := range []string{
		HostedSitesCapability, HostedSiteEventMarkersCapability,
		RoutinesMarkersNearPaymentCapability, NearWalletCapability,
	} {
		if capabilityAnnounced(router, name) {
			t.Errorf("capability %q announced in %v, want unannounced", name, router.Capabilities())
		}
		hostedSitesDef(t, router, name)
	}
	if def := hostedSitesDef(t, router, HostedSitesCapability); len(def.Routes) != 2 {
		t.Fatalf("hosted-sites-v1 routes = %v, want the 2 codec routes", def.Routes)
	}
	if def := hostedSitesDef(t, router, NearWalletCapability); len(def.Routes) != 16 {
		t.Fatalf("near-wallet-v1 routes = %d, want 16 refs", len(def.Routes))
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	for _, tc := range []struct{ path, body string }{
		{HostedSitesListRoute, `{}`},
		{HostedSitesDeleteRoute, `{"siteId":"site-1"}`},
	} {
		res := hostedSitesDispatch(t, router, tc.path, tc.body)
		if res.Status != 400 {
			t.Errorf("%s status = %d, want gated 400 (%v)", tc.path, res.Status, res.Body)
		} else if msg := hostedSitesErrMsg(t, res); msg != hostedSitesUnsupportedMessage {
			t.Errorf("%s message = %q, want the Bun gated text", tc.path, msg)
		}
	}

	// Bun order: the unsupported gate precedes requireAdmin, so a
	// remote member still gets the named 400 here, not 403.
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	res := router.DispatchPeer(context.Background(), "POST", HostedSitesDeleteRoute, member, json.RawMessage(`{"siteId":"site-1"}`))
	if res.Status != 400 {
		t.Fatalf("gated delete as member status = %d, want 400 (%v)", res.Status, res.Body)
	}
}

func TestHostedSitesServesWithSeam(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithHostedSitesCapabilities(hostedSitesFakeDeps())
	if len(announced) != 1 || announced[0] != HostedSitesCapability {
		t.Fatalf("announced = %v, want exactly %q", announced, HostedSitesCapability)
	}
	for _, name := range []string{
		HostedSiteEventMarkersCapability,
		RoutinesMarkersNearPaymentCapability, NearWalletCapability,
	} {
		if capabilityAnnounced(router, name) {
			t.Errorf("capability %q announced, want unannounced (no producer)", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	res := hostedSitesDispatch(t, router, HostedSitesListRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("list status = %d (%v)", res.Status, res.Body)
	}
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal list body: %v", err)
	}
	var wire struct {
		Sites []struct {
			ID          string  `json:"id"`
			Hostname    string  `json:"hostname"`
			URL         string  `json:"url"`
			Title       string  `json:"title"`
			Description string  `json:"description"`
			Framework   string  `json:"framework"`
			Status      string  `json:"status"`
			FileCount   int64   `json:"fileCount"`
			Size        int64   `json:"size"`
			ExpiresAt   *string `json:"expiresAt"`
			UpdatedAt   string  `json:"updatedAt"`
			ServerID    *string `json:"serverId"`
		} `json:"sites"`
		Limit int64 `json:"limit"`
		Used  int64 `json:"used"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("list body is not the codec shape: %v (%s)", err, raw)
	}
	if wire.Limit != 0 || wire.Used != 2 {
		t.Errorf("limit/used = %d/%d, want clamped 0/2", wire.Limit, wire.Used)
	}
	if len(wire.Sites) != 2 {
		t.Fatalf("sites = %d, want 2 surviving rows (%s)", len(wire.Sites), raw)
	}
	first := wire.Sites[0]
	if first.ID != "site-1" || first.Framework != "vanilla" || first.Status != "active" ||
		first.FileCount != 3 || first.Size != 1024 ||
		first.ExpiresAt == nil || *first.ExpiresAt != "2099-01-01T00:00:00.000Z" ||
		first.ServerID == nil || *first.ServerID != "host-1" {
		t.Errorf("first site = %+v, want the site-1 row verbatim", first)
	}
	second := wire.Sites[1]
	if second.ID != "site-2" || second.ExpiresAt != nil || second.ServerID != nil {
		t.Errorf("second site = %+v, want nullable fields as null", second)
	}

	// The list route is a member route in Bun (no requireAdmin).
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	res = router.DispatchPeer(context.Background(), "POST", HostedSitesListRoute, member, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("list as member status = %d, want 200 (%v)", res.Status, res.Body)
	}
}

func TestHostedSitesDeleteFlow(t *testing.T) {
	t.Parallel()
	var deleted []string
	deps := hostedSitesFakeDeps()
	deps.Delete = func(ctx context.Context, siteID string) error {
		deleted = append(deleted, siteID)
		switch siteID {
		case "gone":
			return fmt.Errorf("central-auth: %w", ErrHostedSiteNotFound)
		case "boom":
			return errors.New("dial central-auth: secret-token-leak")
		}
		return nil
	}
	router := NewRouter(newFakeStore(), "test")
	router.WithHostedSitesCapabilities(deps)

	// Remote member: 403 (Bun requireAdmin), seam untouched.
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	res := router.DispatchPeer(context.Background(), "POST", HostedSitesDeleteRoute, member, json.RawMessage(`{"siteId":"site-1"}`))
	if res.Status != 403 {
		t.Fatalf("delete as member status = %d, want 403 (%v)", res.Status, res.Body)
	}
	if len(deleted) != 0 {
		t.Fatalf("seam called for a refused member: %v", deleted)
	}

	// Local socket (no peer): served, exact {} answer.
	res = hostedSitesDispatch(t, router, HostedSitesDeleteRoute, `{"siteId":"site-1"}`)
	if res.Status != 200 {
		t.Fatalf("delete status = %d (%v)", res.Status, res.Body)
	}
	if body, _ := json.Marshal(res.Body); string(body) != `{}` {
		t.Fatalf("delete body = %s, want {}", body)
	}
	if len(deleted) != 1 || deleted[0] != "site-1" {
		t.Fatalf("deleted = %v, want [site-1]", deleted)
	}

	// Remote admin: served too.
	admin := PeerContext{SessionID: "s2", MemberID: "m2", Role: RoleAdmin}
	res = router.DispatchPeer(context.Background(), "POST", HostedSitesDeleteRoute, admin, json.RawMessage(`{"siteId":"site-2"}`))
	if res.Status != 200 {
		t.Fatalf("delete as admin status = %d, want 200 (%v)", res.Status, res.Body)
	}

	// Invalid bodies: 400, seam untouched.
	for _, body := range []string{`{}`, `{"siteId":""}`, `{"siteId":42}`, `{"siteId":"x","extra":1}`} {
		res = hostedSitesDispatch(t, router, HostedSitesDeleteRoute, body)
		if res.Status != 400 {
			t.Errorf("delete body %s status = %d, want 400 (%v)", body, res.Status, res.Body)
		}
	}

	// Producer failures: Bun 409 — not-found keeps its text, other
	// errors are redacted (never the seam's message).
	res = hostedSitesDispatch(t, router, HostedSitesDeleteRoute, `{"siteId":"gone"}`)
	if res.Status != 409 || hostedSitesErrMsg(t, res) != hostedSiteNotFoundMessage {
		t.Errorf("delete gone = %d %q, want 409 %q", res.Status, hostedSitesErrMsg(t, res), hostedSiteNotFoundMessage)
	}
	res = hostedSitesDispatch(t, router, HostedSitesDeleteRoute, `{"siteId":"boom"}`)
	if res.Status != 409 || hostedSitesErrMsg(t, res) != hostedSiteOperationFailed {
		t.Errorf("delete boom = %d %q, want 409 %q (redacted)", res.Status, hostedSitesErrMsg(t, res), hostedSiteOperationFailed)
	}
}

func TestHostedSitesListProducerErrorIs409(t *testing.T) {
	t.Parallel()
	deps := hostedSitesFakeDeps()
	deps.Sites = func(ctx context.Context) (HostedSitesList, error) {
		return HostedSitesList{}, errors.New("central-auth timeout cookie=abc")
	}
	router := NewRouter(newFakeStore(), "test")
	router.WithHostedSitesCapabilities(deps)
	res := hostedSitesDispatch(t, router, HostedSitesListRoute, `{}`)
	if res.Status != 409 || hostedSitesErrMsg(t, res) != hostedSiteOperationFailed {
		t.Fatalf("list with failing seam = %d %q, want 409 redacted", res.Status, hostedSitesErrMsg(t, res))
	}
}

func TestHostedSitesHalfWiredNeverAnnounces(t *testing.T) {
	t.Parallel()
	deps := hostedSitesFakeDeps()
	deps.Delete = nil
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithHostedSitesCapabilities(deps)
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none with a half-wired seam", announced)
	}
	if res := hostedSitesDispatch(t, router, HostedSitesListRoute, `{}`); res.Status != 200 {
		t.Fatalf("list (wired half) status = %d, want 200 (%v)", res.Status, res.Body)
	}
	res := hostedSitesDispatch(t, router, HostedSitesDeleteRoute, `{"siteId":"site-1"}`)
	if res.Status != 400 || hostedSitesErrMsg(t, res) != hostedSitesUnsupportedMessage {
		t.Fatalf("delete (unwired half) = %d, want gated 400", res.Status)
	}
}

// The near-wallet manifest def merges idempotently with the
// misc-admin attach (which owns the sixteen gated refusal routes):
// either attach order yields one def, 16 refs, 400 vault text.
func TestHostedSitesNearWalletDefMergesWithMiscAdmin(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	router.WithHostedSitesCapabilities(HostedSitesDeps{})
	router.WithMiscAdminCapabilities(MiscAdminDeps{Dir: t.TempDir()})

	def := hostedSitesDef(t, router, NearWalletCapability)
	if len(def.Routes) != 16 {
		t.Fatalf("near-wallet routes after both attaches = %d, want 16 merged", len(def.Routes))
	}
	if capabilityAnnounced(router, NearWalletCapability) {
		t.Fatal("near-wallet-v1 announced, want never (no wallet service)")
	}
	res := hostedSitesDispatch(t, router, "/v1/admin/near-wallet/v1/status", `{}`)
	if res.Status != 400 || hostedSitesErrMsg(t, res) != nearWalletUnsupportedMessage {
		t.Fatalf("near-wallet status route = %d %q, want the gated vault 400", res.Status, hostedSitesErrMsg(t, res))
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}
