package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// --- providers gated (§6 providers, 30 modules) -------------------------------

// Expected Bun refusal texts are pinned as literals (independent of
// the production consts) from en/error/team.ts so a const typo fails.
const (
	wantProvidersUnsupportedText           = "Provider settings are not supported by this connection."
	wantProviderUseUnsupportedText         = "Turning providers on and off is not supported by this connection."
	wantProviderDefaultUnsupportedText     = "The default provider is not supported by this connection."
	wantProviderEnvironmentUnsupportedText = "This connection does not support provider variables."
	wantProviderDetectionUnsupportedText   = "This connection cannot find the model servers and agents of the server."
	wantProviderModelSourceUnsupportedText = "This connection cannot show where the models of a provider come from."
	wantClaudeCompactUnsupportedText       = "This connection does not support the Claude compaction size."
	wantClaudeUserSetupUnsupportedText     = "This connection does not support the Claude Code setup switch."
	wantSignInRelayUnsupportedText         = "This server cannot relay sign-ins. Update OpenBot on the host."
	wantMCPUnsupportedText                 = "MCP servers are not supported by this connection."
)

func gatedError(t *testing.T, res Result) (code, message string) {
	t.Helper()
	body, ok := res.Body.(map[string]any)
	if !ok {
		t.Fatalf("error body type %T, want map (%v)", res.Body, res.Body)
	}
	errObj, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("error body shape %v, want {error:{code,message,...}}", res.Body)
	}
	code, _ = errObj["code"].(string)
	message, _ = errObj["message"].(string)
	return code, message
}

func providersGatedRouter(t *testing.T, deps ProvidersGatedDeps) *Router {
	t.Helper()
	router := NewRouter(newFakeStore(), "test")
	router.WithProvidersGated(deps)
	return router
}

type gatedRouteCase struct {
	path    string
	message string
}

// Every gated POST route of §6 providers (70), with its Bun family
// refusal. Model-sources is the one served route, tested separately.
var gatedProviderRoutes = []gatedRouteCase{
	// providers-v1
	{"/v1/admin/providers/code-login/start", wantProvidersUnsupportedText},
	{"/v1/admin/providers/code-login/cancel", wantProvidersUnsupportedText},
	{"/v1/admin/providers/api-key/state", wantProvidersUnsupportedText},
	{"/v1/admin/providers/api-key/set", wantProvidersUnsupportedText},
	{"/v1/admin/providers/api-key/clear", wantProvidersUnsupportedText},
	{"/v1/admin/providers/runtimes/status", wantProvidersUnsupportedText},
	{"/v1/admin/providers/runtimes/download", wantProvidersUnsupportedText},
	{"/v1/admin/providers/runtimes/cancel", wantProvidersUnsupportedText},
	{"/v1/admin/providers/runtimes/check-updates", wantProvidersUnsupportedText},
	{"/v1/admin/providers/custom/list", wantProvidersUnsupportedText},
	{"/v1/admin/providers/custom/save", wantProvidersUnsupportedText},
	{"/v1/admin/providers/custom/delete", wantProvidersUnsupportedText},
	// custom-provider-edit-v1
	{"/v1/admin/providers/custom-edit/list", wantProvidersUnsupportedText},
	{"/v1/admin/providers/custom-edit/save", wantProvidersUnsupportedText},
	{"/v1/admin/providers/custom-edit/update", wantProvidersUnsupportedText},
	{"/v1/admin/providers/custom-edit/delete", wantProvidersUnsupportedText},
	// custom-provider-harness-v1
	{"/v1/admin/providers/custom-harness/list", wantProvidersUnsupportedText},
	{"/v1/admin/providers/custom-harness/save", wantProvidersUnsupportedText},
	{"/v1/admin/providers/custom-harness/delete", wantProvidersUnsupportedText},
	// custom-provider-harness-choice-v1
	{"/v1/admin/providers/custom-harness-choice/list", wantProvidersUnsupportedText},
	{"/v1/admin/providers/custom-harness-choice/save", wantProvidersUnsupportedText},
	{"/v1/admin/providers/custom-harness-choice/update", wantProvidersUnsupportedText},
	{"/v1/admin/providers/custom-harness-choice/delete", wantProvidersUnsupportedText},
	// provider-accounts-v1
	{"/v1/admin/providers/accounts/list", wantProvidersUnsupportedText},
	{"/v1/admin/providers/accounts/usage", wantProvidersUnsupportedText},
	{"/v1/admin/providers/accounts/sign-in/start", wantProvidersUnsupportedText},
	{"/v1/admin/providers/accounts/sign-in/status", wantProvidersUnsupportedText},
	{"/v1/admin/providers/accounts/sign-in/cancel", wantProvidersUnsupportedText},
	{"/v1/admin/providers/accounts/rename", wantProvidersUnsupportedText},
	{"/v1/admin/providers/accounts/remove", wantProvidersUnsupportedText},
	{"/v1/admin/providers/accounts/agent", wantProvidersUnsupportedText},
	// provider-account-models-v1
	{"/v1/admin/providers/accounts/models", wantProvidersUnsupportedText},
	// provider-account-pool-v1
	{"/v1/admin/providers/accounts/pool", wantProvidersUnsupportedText},
	{"/v1/admin/providers/accounts/pool/update", wantProvidersUnsupportedText},
	// provider-account-pool-strategy-v1
	{"/v1/admin/providers/accounts/pool/strategy", wantProvidersUnsupportedText},
	{"/v1/admin/providers/accounts/pool/strategy/update", wantProvidersUnsupportedText},
	// provider-account-code-v1
	{"/v1/admin/providers/accounts/code/start", wantProvidersUnsupportedText},
	{"/v1/admin/providers/accounts/code/submit", wantProvidersUnsupportedText},
	{"/v1/admin/providers/accounts/code/status", wantProvidersUnsupportedText},
	{"/v1/admin/providers/accounts/code/cancel", wantProvidersUnsupportedText},
	// provider-account-keys-v1
	{"/v1/admin/providers/accounts/key/connect", wantProvidersUnsupportedText},
	// provider-host-sign-in-v1
	{"/v1/admin/providers/host-sign-in/start", wantProvidersUnsupportedText},
	{"/v1/admin/providers/host-sign-in/status", wantProvidersUnsupportedText},
	{"/v1/admin/providers/host-sign-in/cancel", wantProvidersUnsupportedText},
	// provider-sign-out-v1
	{"/v1/admin/providers/sign-out", wantProvidersUnsupportedText},
	// provider-usage-reset-v1
	{"/v1/admin/providers/usage-reset/list", wantProvidersUnsupportedText},
	{"/v1/admin/providers/usage-reset/consume", wantProvidersUnsupportedText},
	// provider-use-v1
	{"/v1/admin/provider-use/list", wantProviderUseUnsupportedText},
	{"/v1/admin/provider-use/set", wantProviderUseUnsupportedText},
	// provider-default-v1
	{"/v1/admin/host/default-provider", wantProviderDefaultUnsupportedText},
	{"/v1/admin/host/default-provider/update", wantProviderDefaultUnsupportedText},
	// provider-environment-v1
	{"/v1/admin/host/provider-environment", wantProviderEnvironmentUnsupportedText},
	{"/v1/admin/host/provider-environment/update", wantProviderEnvironmentUnsupportedText},
	// provider-detection-v1
	{"/v1/admin/provider-detection/settings", wantProviderDetectionUnsupportedText},
	{"/v1/admin/provider-detection/settings/update", wantProviderDetectionUnsupportedText},
	{"/v1/admin/provider-detection/scan-model-servers", wantProviderDetectionUnsupportedText},
	{"/v1/admin/provider-detection/scan-agents", wantProviderDetectionUnsupportedText},
	{"/v1/admin/provider-detection/discover-models", wantProviderDetectionUnsupportedText},
	// claude-compact-window-v1
	{"/v1/admin/host/claude-compact-window", wantClaudeCompactUnsupportedText},
	{"/v1/admin/host/claude-compact-window/update", wantClaudeCompactUnsupportedText},
	// claude-user-setup-v1
	{"/v1/admin/host/claude-user-setup", wantClaudeUserSetupUnsupportedText},
	{"/v1/admin/host/claude-user-setup/update", wantClaudeUserSetupUnsupportedText},
	// sign-in-relay-v1
	{"/v1/admin/sign-in-relay/mcp/start", wantSignInRelayUnsupportedText},
	{"/v1/admin/sign-in-relay/provider/start", wantSignInRelayUnsupportedText},
	{"/v1/admin/sign-in-relay/link/start", wantSignInRelayUnsupportedText},
	{"/v1/admin/sign-in-relay/status", wantSignInRelayUnsupportedText},
	{"/v1/admin/sign-in-relay/complete", wantSignInRelayUnsupportedText},
	{"/v1/admin/sign-in-relay/cancel", wantSignInRelayUnsupportedText},
	// sign-in-relay-deep-link-v1
	{"/v1/admin/sign-in-relay/mcp/start-deep-link", wantSignInRelayUnsupportedText},
	// provider-account-relay-v1
	{"/v1/admin/sign-in-relay/provider-account/start", wantSignInRelayUnsupportedText},
}

func TestProvidersGatedRoutesRefuseWithBunTexts(t *testing.T) {
	router := providersGatedRouter(t, ProvidersGatedDeps{})
	if len(gatedProviderRoutes) != 70 {
		t.Fatalf("gated route table = %d routes, want 70", len(gatedProviderRoutes))
	}
	for _, tc := range gatedProviderRoutes {
		res := dispatchJSON(t, router, "POST", tc.path, `{}`)
		if res.Status != 400 {
			t.Errorf("%s status = %d, want 400 (%v)", tc.path, res.Status, res.Body)
			continue
		}
		code, message := gatedError(t, res)
		if code != "unsupported" {
			t.Errorf("%s error code = %q, want unsupported", tc.path, code)
		}
		if message != tc.message {
			t.Errorf("%s message = %q, want %q", tc.path, message, tc.message)
		}
	}
}

func TestProvidersGatedRefusalIsPeerIndependent(t *testing.T) {
	// Bun's gate precedes requireAdmin: member, admin and local all
	// receive the same named 400 in the gated state.
	router := providersGatedRouter(t, ProvidersGatedDeps{})
	ctx := context.Background()
	representatives := []gatedRouteCase{
		{"/v1/admin/providers/accounts/list", wantProvidersUnsupportedText},
		{"/v1/admin/provider-use/list", wantProviderUseUnsupportedText},
		{"/v1/admin/host/default-provider", wantProviderDefaultUnsupportedText},
		{"/v1/admin/providers/accounts/key/connect", wantProvidersUnsupportedText},
		{"/v1/admin/sign-in-relay/provider/start", wantSignInRelayUnsupportedText},
		{"/v1/admin/host/claude-compact-window", wantClaudeCompactUnsupportedText},
	}
	peers := map[string]PeerContext{
		"member": memberPeer("member"),
		"admin":  memberPeer("admin"),
		"owner":  memberPeer("owner"),
	}
	for _, tc := range representatives {
		for name, peer := range peers {
			res := router.DispatchPeer(ctx, "POST", tc.path, peer, json.RawMessage(`{}`))
			if res.Status != 400 {
				t.Errorf("%s as %s status = %d, want 400 named (%v)", tc.path, name, res.Status, res.Body)
				continue
			}
			if _, message := gatedError(t, res); message != tc.message {
				t.Errorf("%s as %s message = %q, want %q", tc.path, name, message, tc.message)
			}
		}
	}
}

func TestProvidersGatedUnattachedIs404(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	for _, path := range []string{
		"/v1/admin/providers/accounts/list",
		"/v1/admin/providers/runtimes/status",
		"/v1/admin/sign-in-relay/mcp/start",
		"/v1/providers/model-sources",
	} {
		if res := dispatchJSON(t, router, "POST", path, `{}`); res.Status != 404 {
			t.Errorf("unattached %s status = %d, want 404", path, res.Status)
		}
	}
	for _, name := range []string{ProviderModelSourceCapability, ProviderManyAccountsCapability} {
		if hostCapabilityAnnounced(router, name) {
			t.Errorf("%s announced without WithProvidersGated", name)
		}
	}
}

func TestProvidersGatedWrongMethodIs405(t *testing.T) {
	router := providersGatedRouter(t, ProvidersGatedDeps{})
	if res := dispatchJSON(t, router, "GET", "/v1/admin/providers/accounts/list", `{}`); res.Status != 405 {
		t.Fatalf("GET accounts/list status = %d, want 405 (%v)", res.Status, res.Body)
	}
}

func TestProvidersGatedAnnounceParity(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithProvidersGated(ProvidersGatedDeps{})
	want := map[string]bool{
		ProviderModelSourceCapability:  true,
		ProviderManyAccountsCapability: true,
	}
	if len(announced) != len(want) {
		t.Fatalf("announced = %v, want exactly %v", announced, want)
	}
	for _, name := range announced {
		if !want[name] {
			t.Fatalf("unexpected announced capability %s", name)
		}
		if !hostCapabilityAnnounced(router, name) {
			t.Fatalf("%s announced by attach but absent from Capabilities()", name)
		}
	}
	// Everything Bun headless gates off stays unannounced.
	for _, name := range []string{
		ProvidersAdminCapability, ProviderAccountsCapability,
		ProviderAccountModelsCapability, ProviderAccountPoolCapability,
		ProviderAccountPoolStrategyCapability, ProviderAccountPoolModelsCapability,
		ProviderAccountsEventsCapability, ProviderAccountKeysCapability,
		ProviderAccountAPIKeysCapability, ProviderAccountCodeCapability,
		ProviderAccountRelayCapability, ProviderHostSignInCapability,
		ProviderSignOutCapability, ProviderUsageResetCapability,
		ProviderUseCapability, ProviderDefaultCapability,
		ProviderEnvironmentCapability, ProviderDetectionCapability,
		CustomProviderEditCapability, CustomProviderHarnessCapability,
		CustomProviderHarnessChoiceCapability, ClaudeCompactWindowCapability,
		ClaudeUserSetupCapability, ClaudeAPIKeyCapability,
		CodexAPIKeyCapability, AntigravityCodeSignInCapability,
		MistralCodeSignInCapability, SignInRelayCapability,
		SignInRelayDeepLinkCapability,
	} {
		if hostCapabilityAnnounced(router, name) {
			t.Errorf("%s announced; Bun headless gates it off", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithProvidersGated: %v", err)
	}
}

type wireModelSources struct {
	Sources []struct {
		Provider string `json:"provider"`
		Source   struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"source"`
	} `json:"sources"`
}

func TestProviderModelSourcesEmptyAndPeerGate(t *testing.T) {
	router := providersGatedRouter(t, ProvidersGatedDeps{})
	ctx := context.Background()

	// Local socket (no claimed capabilities): honest empty list,
	// the Bun headless state.
	res := dispatchJSON(t, router, "POST", "/v1/providers/model-sources", `{}`)
	if res.Status != 200 {
		t.Fatalf("model-sources status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeMemoryBody[wireModelSources](t, res); len(got.Sources) != 0 {
		t.Fatalf("model-sources = %+v, want empty", got.Sources)
	}

	// A remote peer that sent a capability list without the claim
	// gets the Bun named 400 (route-agents.ts:202-203).
	peer := memberPeer("member")
	peer.Capabilities = []string{}
	res = router.DispatchPeer(ctx, "POST", "/v1/providers/model-sources", peer, json.RawMessage(`{}`))
	if res.Status != 400 {
		t.Fatalf("model-sources unclaimed status = %d, want 400 (%v)", res.Status, res.Body)
	}
	if _, message := gatedError(t, res); message != wantProviderModelSourceUnsupportedText {
		t.Fatalf("model-sources unclaimed message = %q, want %q", message, wantProviderModelSourceUnsupportedText)
	}

	// Claiming the capability serves the list.
	peer.Capabilities = []string{ProviderModelSourceCapability}
	res = router.DispatchPeer(ctx, "POST", "/v1/providers/model-sources", peer, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("model-sources claimed status = %d, want 200 (%v)", res.Status, res.Body)
	}

	// A non-empty body is a codec violation (empty request).
	if res := dispatchJSON(t, router, "POST", "/v1/providers/model-sources", `{"x":1}`); res.Status != 400 {
		t.Fatalf("model-sources with body status = %d, want 400", res.Status)
	}
}

func TestProviderModelSourcesSeamSanitized(t *testing.T) {
	deps := ProvidersGatedDeps{ModelSources: func(ctx context.Context) ([]ProviderModelSourceEntry, error) {
		return []ProviderModelSourceEntry{
			{Provider: "codex", Source: ProviderModelSource{Kind: "provider", Name: "ChatGPT"}},
			{Provider: "opencode", Source: ProviderModelSource{Kind: "catalog", Name: "ignored"}},
			{Provider: "", Source: ProviderModelSource{Kind: "catalog"}},
			{Provider: "bad provider", Source: ProviderModelSource{Kind: "catalog"}},
			{Provider: "grok", Source: ProviderModelSource{Kind: "bogus"}},
			{Provider: "claude", Source: ProviderModelSource{Kind: "provider"}},
			{Provider: "mistral", Source: ProviderModelSource{Kind: "provider", Name: strings.Repeat("n", ProviderModelSourceNameMaxUTF16+1)}},
			{Provider: "codex", Source: ProviderModelSource{Kind: "catalog"}}, // duplicate: first wins
		}, nil
	}}
	router := providersGatedRouter(t, deps)
	res := dispatchJSON(t, router, "POST", "/v1/providers/model-sources", `{}`)
	if res.Status != 200 {
		t.Fatalf("model-sources seam status = %d, want 200 (%v)", res.Status, res.Body)
	}
	got := decodeMemoryBody[wireModelSources](t, res)
	if len(got.Sources) != 2 {
		t.Fatalf("model-sources seam = %+v, want 2 sanitized entries", got.Sources)
	}
	if got.Sources[0].Provider != "codex" || got.Sources[0].Source.Kind != "provider" || got.Sources[0].Source.Name != "ChatGPT" {
		t.Fatalf("entry 0 = %+v, want codex provider ChatGPT", got.Sources[0])
	}
	if got.Sources[1].Provider != "opencode" || got.Sources[1].Source.Kind != "catalog" || got.Sources[1].Source.Name != "" {
		t.Fatalf("entry 1 = %+v, want opencode catalog without name", got.Sources[1])
	}
}

func TestProviderModelSourcesSeamCapAndError(t *testing.T) {
	entries := make([]ProviderModelSourceEntry, 0, 70)
	for i := 0; i < 70; i++ {
		entries = append(entries, ProviderModelSourceEntry{
			Provider: fmt.Sprintf("p%d", i),
			Source:   ProviderModelSource{Kind: "catalog"},
		})
	}
	router := providersGatedRouter(t, ProvidersGatedDeps{
		ModelSources: func(ctx context.Context) ([]ProviderModelSourceEntry, error) { return entries, nil },
	})
	res := dispatchJSON(t, router, "POST", "/v1/providers/model-sources", `{}`)
	if res.Status != 200 {
		t.Fatalf("model-sources cap status = %d, want 200", res.Status)
	}
	if got := decodeMemoryBody[wireModelSources](t, res); len(got.Sources) != ProviderModelSourceListCap {
		t.Fatalf("model-sources cap = %d entries, want %d", len(got.Sources), ProviderModelSourceListCap)
	}

	router = providersGatedRouter(t, ProvidersGatedDeps{
		ModelSources: func(ctx context.Context) ([]ProviderModelSourceEntry, error) {
			return nil, errors.New("catalog down")
		},
	})
	if res := dispatchJSON(t, router, "POST", "/v1/providers/model-sources", `{}`); res.Status != 500 {
		t.Fatalf("model-sources seam error status = %d, want 500 (%v)", res.Status, res.Body)
	}
}
