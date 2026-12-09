package teamapi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// miscAdminFixture builds a router over an empty fake store with
// the misc-admin surface wired into a temp userData dir and fake
// model seams: four opencode models (one new, one older, two to be
// hidden by the test; one of those in use) plus one claude model.
func miscAdminFixture(t *testing.T) (*Router, string) {
	t.Helper()
	dir := t.TempDir()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithMiscAdminCapabilities(MiscAdminDeps{
		Dir: dir,
		Models: func(ctx context.Context) ([]MiscAdminModel, error) {
			return []MiscAdminModel{
				{Provider: "opencode", ID: "m-new", Name: "New", Listing: "new"},
				{Provider: "opencode", ID: "m-old", Name: "Old", Listing: "older"},
				{Provider: "opencode", ID: "m-hide", Name: "Hide"},
				{Provider: "opencode", ID: "m-kept", Name: "Kept"},
				{Provider: "claude", ID: "c-1", Name: "Claude One"},
			}, nil
		},
		SteeringModels: func(ctx context.Context) ([]MiscAdminModelRef, error) {
			return []MiscAdminModelRef{
				{Provider: "opencode", ID: "m-new"},
				{Provider: "opencode", ID: "m-hide"},
				{Provider: "claude", ID: "c-1"},
			}, nil
		},
		InUse: func(ctx context.Context) ([]MiscAdminModelRef, error) {
			return []MiscAdminModelRef{{Provider: "opencode", ID: "m-kept"}}, nil
		},
	})
	want := []string{
		PromptCacheTtlCapability, PromptCacheTtlPICapability,
		CacheExpiryCompactionCapability, ContextCompactionSizesCapability,
		ModelVisibilityCapability, ModelVisibilityKeptCapability,
		ModelSteeringCapability,
	}
	if len(announced) != len(want) {
		t.Fatalf("announced = %v, want %v", announced, want)
	}
	for _, name := range want {
		if !capabilityAnnounced(router, name) {
			t.Fatalf("capabilities %v: %s not announced", router.Capabilities(), name)
		}
	}
	for _, name := range []string{CustomAgentsCapability, NearWalletCapability} {
		if capabilityAnnounced(router, name) {
			t.Fatalf("%s must never be announced here", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithMiscAdminCapabilities: %v", err)
	}
	return router, dir
}

func miscAdminDispatch(t *testing.T, router *Router, path, body string) Result {
	t.Helper()
	return router.Dispatch(context.Background(), "POST", path, json.RawMessage(body))
}

func miscAdminErrMsg(t *testing.T, res Result) string {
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

type miscAdminVisibilityWire struct {
	Provider string `json:"provider"`
	Models   []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"models"`
	Shown   []string `json:"shown"`
	Changed bool     `json:"changed"`
}

func TestMiscAdminPromptCacheTtl(t *testing.T) {
	router, dir := miscAdminFixture(t)

	res := miscAdminDispatch(t, router, "/v1/admin/host/prompt-cache-ttl", `{}`)
	if res.Status != 200 {
		t.Fatalf("settings status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[struct {
		TTL string `json:"ttl"`
	}](t, res); got.TTL != "5m" {
		t.Fatalf("default ttl = %q, want 5m", got.TTL)
	}

	res = miscAdminDispatch(t, router, "/v1/admin/host/prompt-cache-ttl/update", `{"ttl":"1h"}`)
	if res.Status != 200 {
		t.Fatalf("update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[struct {
		TTL string `json:"ttl"`
	}](t, res); got.TTL != "1h" {
		t.Fatalf("updated ttl = %q, want 1h", got.TTL)
	}
	// Persists in the Bun-named file with the Bun shape.
	raw, err := os.ReadFile(filepath.Join(dir, promptCacheTtlPreferenceFile))
	if err != nil {
		t.Fatalf("read ttl file: %v", err)
	}
	var file map[string]any
	if err := json.Unmarshal(raw, &file); err != nil || file["version"] != float64(1) || file["ttl"] != "1h" {
		t.Fatalf("ttl file = %s, want {version:1, ttl:1h}", raw)
	}
	if got := (&PromptCacheTtlStore{Path: filepath.Join(dir, promptCacheTtlPreferenceFile)}).Load(); got != "1h" {
		t.Fatalf("reloaded ttl = %q, want 1h", got)
	}

	for _, tc := range []struct{ name, body string }{
		{"bad choice", `{"ttl":"30m"}`},
		{"non-string", `{"ttl":60}`},
		{"extra key", `{"ttl":"5m","x":1}`},
		{"missing", `{}`},
	} {
		res := miscAdminDispatch(t, router, "/v1/admin/host/prompt-cache-ttl/update", tc.body)
		if res.Status != 400 {
			t.Errorf("%s: status = %d, want 400 (%v)", tc.name, res.Status, res.Body)
		}
	}
	// A corrupt file reads as the Bun default.
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"version":2,"ttl":"1h"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := (&PromptCacheTtlStore{Path: bad}).Load(); got != "5m" {
		t.Fatalf("wrong-version ttl = %q, want default 5m", got)
	}
}

func TestMiscAdminCacheExpiryCompaction(t *testing.T) {
	router, dir := miscAdminFixture(t)

	res := miscAdminDispatch(t, router, "/v1/admin/host/cache-expiry-compaction", `{}`)
	if res.Status != 200 {
		t.Fatalf("settings status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[struct {
		Enabled bool `json:"enabled"`
	}](t, res); !got.Enabled {
		t.Fatalf("default enabled = false, want true (Bun default)")
	}

	res = miscAdminDispatch(t, router, "/v1/admin/host/cache-expiry-compaction/update", `{"enabled":false}`)
	if res.Status != 200 {
		t.Fatalf("update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[struct {
		Enabled bool `json:"enabled"`
	}](t, res); got.Enabled {
		t.Fatalf("updated enabled = true, want false")
	}
	if got := (&CacheExpiryCompactionStore{Path: filepath.Join(dir, cacheExpiryCompactionPreferenceFile)}).Load(); got {
		t.Fatalf("reloaded enabled = true, want false (persisted)")
	}

	for _, body := range []string{`{"enabled":"yes"}`, `{"enabled":null}`, `{}`} {
		res := miscAdminDispatch(t, router, "/v1/admin/host/cache-expiry-compaction/update", body)
		if res.Status != 400 {
			t.Errorf("update %s: status = %d, want 400 (%v)", body, res.Status, res.Body)
		}
	}
}

type miscAdminSizesWire struct {
	Sizes []struct {
		Provider string `json:"provider"`
		Tokens   *int   `json:"tokens"`
	} `json:"sizes"`
}

func TestMiscAdminContextCompactionSizes(t *testing.T) {
	router, dir := miscAdminFixture(t)

	res := miscAdminDispatch(t, router, "/v1/admin/host/context-compaction-sizes", `{}`)
	if res.Status != 200 {
		t.Fatalf("settings status = %d, want 200 (%v)", res.Status, res.Body)
	}
	got := decodeMemoryBody[miscAdminSizesWire](t, res)
	if len(got.Sizes) != 8 {
		t.Fatalf("sizes = %d rows, want 8 (%v)", len(got.Sizes), got.Sizes)
	}
	for i, row := range got.Sizes {
		if row.Provider != MiscAdminCompactionProviders[i] {
			t.Fatalf("sizes[%d].provider = %q, want %q", i, row.Provider, MiscAdminCompactionProviders[i])
		}
		if row.Tokens == nil || *row.Tokens != 200_000 {
			t.Fatalf("sizes[%d] (%s) tokens = %v, want default 200000", i, row.Provider, row.Tokens)
		}
	}

	// Non-claude update merges into the sizes file.
	res = miscAdminDispatch(t, router, "/v1/admin/host/context-compaction-sizes/update", `{"provider":"codex","tokens":300000}`)
	if res.Status != 200 {
		t.Fatalf("codex update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	got = decodeMemoryBody[miscAdminSizesWire](t, res)
	if got.Sizes[1].Tokens == nil || *got.Sizes[1].Tokens != 300_000 {
		t.Fatalf("codex tokens after update = %v, want 300000", got.Sizes[1].Tokens)
	}
	if got.Sizes[0].Tokens == nil || *got.Sizes[0].Tokens != 200_000 {
		t.Fatalf("claude tokens changed by codex update: %v", got.Sizes[0].Tokens)
	}

	// Claude update goes to its own Bun file and accepts null.
	res = miscAdminDispatch(t, router, "/v1/admin/host/context-compaction-sizes/update", `{"provider":"claude","tokens":null}`)
	if res.Status != 200 {
		t.Fatalf("claude update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	got = decodeMemoryBody[miscAdminSizesWire](t, res)
	if got.Sizes[0].Tokens != nil {
		t.Fatalf("claude tokens after null update = %v, want null", *got.Sizes[0].Tokens)
	}
	claudeStore := &ClaudeCompactWindowStore{Path: filepath.Join(dir, claudeCompactWindowPreferenceFile)}
	if v := claudeStore.Load(); v != nil {
		t.Fatalf("claude store tokens = %v, want null (persisted)", v)
	}
	raw, err := os.ReadFile(filepath.Join(dir, contextCompactionSizesPreferenceFile))
	if err != nil {
		t.Fatalf("read sizes file: %v", err)
	}
	if strings.Contains(string(raw), `"claude"`) {
		t.Fatalf("sizes file must never carry claude (Bun decodeSavedSizes): %s", raw)
	}

	for _, tc := range []struct{ name, body string }{
		{"unknown provider", `{"provider":"nope","tokens":300000}`},
		{"below min", `{"provider":"pi","tokens":99999}`},
		{"above max", `{"provider":"pi","tokens":1000001}`},
		{"fractional", `{"provider":"pi","tokens":200000.5}`},
		{"string tokens", `{"provider":"pi","tokens":"200000"}`},
	} {
		res := miscAdminDispatch(t, router, "/v1/admin/host/context-compaction-sizes/update", tc.body)
		if res.Status != 400 {
			t.Errorf("%s: status = %d, want 400 (%v)", tc.name, res.Status, res.Body)
		} else if msg := miscAdminErrMsg(t, res); msg != contextCompactionSizesUnsupportedMessage {
			t.Errorf("%s: message = %q, want the Bun route text", tc.name, msg)
		}
	}
}

func TestMiscAdminModelVisibility(t *testing.T) {
	router, dir := miscAdminFixture(t)

	res := miscAdminDispatch(t, router, "/v1/admin/host/model-visibility", `{"provider":"opencode"}`)
	if res.Status != 200 {
		t.Fatalf("settings status = %d, want 200 (%v)", res.Status, res.Body)
	}
	snap := decodeMemoryBody[miscAdminVisibilityWire](t, res)
	if snap.Provider != "opencode" || len(snap.Models) != 4 || len(snap.Shown) != 4 || snap.Changed {
		t.Fatalf("initial snapshot = %+v, want 4 models/shown, changed=false", snap)
	}

	// Hide m-hide and m-kept (shown keeps the other two).
	res = miscAdminDispatch(t, router, "/v1/admin/host/model-visibility/update", `{"provider":"opencode","shown":["m-new","m-old"]}`)
	if res.Status != 200 {
		t.Fatalf("update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	snap = decodeMemoryBody[miscAdminVisibilityWire](t, res)
	if snap.Changed != true || len(snap.Shown) != 2 || snap.Shown[0] != "m-new" || snap.Shown[1] != "m-old" {
		t.Fatalf("snapshot after update = %+v, want shown=[m-new m-old], changed=true", snap)
	}
	// Persisted in the Bun file shape.
	store := &ModelVisibilityStore{Path: filepath.Join(dir, modelVisibilityPreferenceFile)}
	hidden := store.LoadHidden()["opencode"]
	if len(hidden) != 2 {
		t.Fatalf("persisted hidden = %v, want [m-hide m-kept]", hidden)
	}

	// Listing: seam new/older pass through; hidden non-in-use drops.
	type listingWire struct {
		Models []struct {
			Provider string `json:"provider"`
			ID       string `json:"id"`
			Listing  string `json:"listing"`
		} `json:"models"`
	}
	res = miscAdminDispatch(t, router, "/v1/model-visibility/listing", `{}`)
	if res.Status != 200 {
		t.Fatalf("listing status = %d, want 200 (%v)", res.Status, res.Body)
	}
	listing := decodeMemoryBody[listingWire](t, res)
	if len(listing.Models) != 2 || listing.Models[0].ID != "m-new" || listing.Models[0].Listing != "new" ||
		listing.Models[1].ID != "m-old" || listing.Models[1].Listing != "older" {
		t.Fatalf("listing = %+v, want [m-new/new m-old/older]", listing.Models)
	}

	// Kept: the hidden model an agent still uses.
	type keptWire struct {
		Models []struct {
			Provider string `json:"provider"`
			ID       string `json:"id"`
		} `json:"models"`
	}
	res = miscAdminDispatch(t, router, "/v1/model-visibility/kept", `{}`)
	if res.Status != 200 {
		t.Fatalf("kept status = %d, want 200 (%v)", res.Status, res.Body)
	}
	kept := decodeMemoryBody[keptWire](t, res)
	if len(kept.Models) != 1 || kept.Models[0].ID != "m-kept" || kept.Models[0].Provider != "opencode" {
		t.Fatalf("kept = %+v, want [opencode/m-kept]", kept.Models)
	}

	// Steering: hidden non-in-use drops out of the steering list.
	type steeringWire struct {
		Models []struct {
			Provider string `json:"provider"`
			ID       string `json:"id"`
		} `json:"models"`
	}
	res = miscAdminDispatch(t, router, "/v1/model-steering/list", `{}`)
	if res.Status != 200 {
		t.Fatalf("steering status = %d, want 200 (%v)", res.Status, res.Body)
	}
	steering := decodeMemoryBody[steeringWire](t, res)
	if len(steering.Models) != 2 || steering.Models[0].ID != "m-new" || steering.Models[1].ID != "c-1" {
		t.Fatalf("steering = %+v, want [m-new c-1] with m-hide dropped", steering.Models)
	}

	// shown:null clears the provider's hidden set (Bun #set).
	res = miscAdminDispatch(t, router, "/v1/admin/host/model-visibility/update", `{"provider":"opencode","shown":null}`)
	if res.Status != 200 {
		t.Fatalf("clear status = %d, want 200 (%v)", res.Status, res.Body)
	}
	snap = decodeMemoryBody[miscAdminVisibilityWire](t, res)
	if snap.Changed || len(snap.Shown) != 4 {
		t.Fatalf("snapshot after clear = %+v, want 4 shown, changed=false", snap)
	}
	res = miscAdminDispatch(t, router, "/v1/model-visibility/kept", `{}`)
	if kept := decodeMemoryBody[keptWire](t, res); len(kept.Models) != 0 {
		t.Fatalf("kept after clear = %+v, want empty", kept.Models)
	}

	// Unknown (valid-pattern) provider: empty snapshot, arrays render [].
	res = miscAdminDispatch(t, router, "/v1/admin/host/model-visibility", `{"provider":"zzz"}`)
	if res.Status != 200 {
		t.Fatalf("unknown provider status = %d, want 200 (%v)", res.Status, res.Body)
	}
	rawBody, _ := json.Marshal(res.Body)
	if !strings.Contains(string(rawBody), `"models":[]`) || !strings.Contains(string(rawBody), `"shown":[]`) {
		t.Fatalf("unknown provider body = %s, want empty arrays, not null", rawBody)
	}

	for _, tc := range []struct{ name, path, body string }{
		{"bad provider chars", "/v1/admin/host/model-visibility", `{"provider":"Bad Provider"}`},
		{"missing provider", "/v1/admin/host/model-visibility", `{}`},
		{"bad shown id", "/v1/admin/host/model-visibility/update", `{"provider":"opencode","shown":["ok-1","bad id"]}`},
		{"shown not array", "/v1/admin/host/model-visibility/update", `{"provider":"opencode","shown":"m-new"}`},
	} {
		res := miscAdminDispatch(t, router, tc.path, tc.body)
		if res.Status != 400 {
			t.Errorf("%s: status = %d, want 400 (%v)", tc.name, res.Status, res.Body)
		}
	}
}

func TestMiscAdminNilSeamsAreHonest(t *testing.T) {
	dir := t.TempDir()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithMiscAdminCapabilities(MiscAdminDeps{Dir: dir})
	for _, name := range []string{ModelVisibilityCapability, ModelVisibilityKeptCapability, ModelSteeringCapability} {
		if capabilityAnnounced(router, name) {
			t.Errorf("%s announced without its seam", name)
		}
	}
	for _, name := range announced {
		if name == ModelVisibilityCapability || name == ModelSteeringCapability {
			t.Errorf("announced %v without seams", announced)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	for _, tc := range []struct{ path, body string }{
		{"/v1/admin/host/model-visibility", `{"provider":"opencode"}`},
		{"/v1/admin/host/model-visibility/update", `{"provider":"opencode","shown":[]}`},
		{"/v1/model-visibility/listing", `{}`},
		{"/v1/model-visibility/kept", `{}`},
		{"/v1/model-steering/list", `{}`},
	} {
		res := miscAdminDispatch(t, router, tc.path, tc.body)
		if res.Status != 400 {
			t.Errorf("%s status = %d, want gated 400 (%v)", tc.path, res.Status, res.Body)
		} else if msg := miscAdminErrMsg(t, res); msg != modelVisibilityUnsupportedMessage {
			t.Errorf("%s message = %q, want the Bun gated text", tc.path, msg)
		}
	}
	// The settings families with a real store still serve.
	res := miscAdminDispatch(t, router, "/v1/admin/host/prompt-cache-ttl", `{}`)
	if res.Status != 200 {
		t.Fatalf("prompt-cache-ttl status = %d, want 200 (%v)", res.Status, res.Body)
	}
}

func TestMiscAdminGatedCustomAgentsAndNearWallet(t *testing.T) {
	router, _ := miscAdminFixture(t)

	for _, path := range []string{
		"/v1/admin/custom-agents/list",
		"/v1/admin/custom-agents/save",
		"/v1/admin/custom-agents/delete",
	} {
		res := miscAdminDispatch(t, router, path, `{}`)
		if res.Status != 400 {
			t.Errorf("%s status = %d, want gated 400 (%v)", path, res.Status, res.Body)
		} else if msg := miscAdminErrMsg(t, res); msg != customAgentsUnavailableMessage {
			t.Errorf("%s message = %q, want customAgentsUnavailable text", path, msg)
		}
	}

	for _, path := range []string{
		"/v1/admin/near-wallet/v1/status",
		"/v1/admin/near-wallet/v1/create",
		"/v1/admin/near-wallet/v1/set-budget",
		"/v1/admin/near-wallet/v1/set-agents",
		"/v1/admin/near-wallet/v1/renew-grant",
		"/v1/admin/near-wallet/v1/freeze",
		"/v1/admin/near-wallet/v1/unfreeze",
		"/v1/admin/near-wallet/v1/deposit",
		"/v1/admin/near-wallet/v1/save-rule",
		"/v1/admin/near-wallet/v1/remove-rule",
		"/v1/admin/near-wallet/v1/allow-payment",
		"/v1/admin/near-wallet/v1/cancel-signing",
		"/v1/admin/near-wallet/v1/check-backup",
		"/v1/admin/near-wallet/v1/disconnect",
		"/v1/admin/near-wallet/v1/signing-page",
		"/v1/admin/near-wallet/v1/signature",
	} {
		res := miscAdminDispatch(t, router, path, `{}`)
		if res.Status != 400 {
			t.Errorf("%s status = %d, want gated 400 (%v)", path, res.Status, res.Body)
		} else if msg := miscAdminErrMsg(t, res); msg != nearWalletUnsupportedMessage {
			t.Errorf("%s message = %q, want the Bun headless vault text", path, msg)
		}
	}

	// Gated routes precede the admin gate (Bun): a remote member
	// still gets the named 400, not 403 — while a served admin
	// settings route answers 403 to the same peer.
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: "member"}
	res := router.DispatchPeer(context.Background(), "POST", "/v1/admin/custom-agents/list", member, json.RawMessage(`{}`))
	if res.Status != 400 {
		t.Fatalf("gated route as member status = %d, want 400 (%v)", res.Status, res.Body)
	}
	res = router.DispatchPeer(context.Background(), "POST", "/v1/admin/host/prompt-cache-ttl", member, json.RawMessage(`{}`))
	if res.Status != 403 {
		t.Fatalf("admin settings as member status = %d, want 403 (%v)", res.Status, res.Body)
	}
	// Member routes (listing/kept/steering) are reachable by members.
	res = router.DispatchPeer(context.Background(), "POST", "/v1/model-visibility/kept", member, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("kept as member status = %d, want 200 (%v)", res.Status, res.Body)
	}
}

func TestMiscAdminEmptyDir(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithMiscAdminCapabilities(MiscAdminDeps{})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without Dir", announced)
	}
	// Gated refusals are still registered (400, not 404)…
	res := miscAdminDispatch(t, router, "/v1/admin/custom-agents/list", `{}`)
	if res.Status != 400 {
		t.Fatalf("custom-agents status = %d, want gated 400 (%v)", res.Status, res.Body)
	}
	// …while the settings families stay unknown.
	res = miscAdminDispatch(t, router, "/v1/admin/host/prompt-cache-ttl", `{}`)
	if res.Status != 404 {
		t.Fatalf("prompt-cache-ttl status = %d, want 404 without Dir (%v)", res.Status, res.Body)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}
