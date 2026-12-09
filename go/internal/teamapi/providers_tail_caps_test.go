package teamapi

import (
	"strings"
	"testing"
)

// --- providers tail (the six §6 MISSING markers + many-accounts-v2) --------

// providersTailNames lists the seven capabilities this lane owns:
// the six no-route MISSING markers/event plus the v2 addendum.
var providersTailNames = []string{
	AntigravityCodeSignInCapability,
	ClaudeAPIKeyCapability,
	CodexAPIKeyCapability,
	MistralCodeSignInCapability,
	ProviderAccountPoolModelsCapability,
	ProviderAccountsEventsCapability,
	ProviderManyAccountsV2Capability,
}

func providersTailDefCount(router *Router, name string) int {
	count := 0
	for _, def := range router.defs {
		if def.Name == name {
			count++
		}
	}
	return count
}

func TestProvidersTailDeclaresDefsAndAnnouncesNone(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithProvidersTailCapabilities()
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none under the opencode-only lock", announced)
	}
	for _, name := range providersTailNames {
		if count := providersTailDefCount(router, name); count != 1 {
			t.Errorf("def count for %s = %d, want exactly 1", name, count)
		}
		if hostCapabilityAnnounced(router, name) {
			t.Errorf("%s announced without a producer", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithProvidersTailCapabilities: %v", err)
	}
}

func TestProvidersTailIdempotentWithProvidersGated(t *testing.T) {
	t.Parallel()
	orders := map[string]func(*Router){
		"gated then tail": func(r *Router) {
			r.WithProvidersGated(ProvidersGatedDeps{})
			r.WithProvidersTailCapabilities()
		},
		"tail then gated": func(r *Router) {
			r.WithProvidersTailCapabilities()
			r.WithProvidersGated(ProvidersGatedDeps{})
		},
		"tail twice": func(r *Router) {
			r.WithProvidersTailCapabilities()
			r.WithProvidersTailCapabilities()
		},
	}
	for name, attach := range orders {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			router := NewRouter(newFakeStore(), "test")
			attach(router)
			for _, capName := range providersTailNames {
				if count := providersTailDefCount(router, capName); count != 1 {
					t.Errorf("def count for %s = %d, want exactly 1 (idempotent ensure)", capName, count)
				}
				if hostCapabilityAnnounced(router, capName) {
					t.Errorf("%s announced; no producer under the lock", capName)
				}
			}
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
		})
	}
}

func TestProvidersTailRegistersNoRoutes(t *testing.T) {
	t.Parallel()
	// The tail attach fabricates no producer: without the gated
	// attach the marker families' routes stay honest 404s.
	router := NewRouter(newFakeStore(), "test")
	router.WithProvidersTailCapabilities()
	for _, path := range []string{
		"/v1/admin/providers/accounts/list",
		"/v1/admin/providers/accounts/pool",
		"/v1/admin/providers/api-key/state",
		"/v1/admin/providers/code-login/start",
	} {
		if res := dispatchJSON(t, router, "POST", path, `{}`); res.Status != 404 {
			t.Errorf("tail-only %s status = %d, want 404 (%v)", path, res.Status, res.Body)
		}
	}

	// With the gated attach wired too, the families keep the Bun
	// named 400 — the tail attach does not upgrade or un-gate them.
	both := NewRouter(newFakeStore(), "test")
	both.WithProvidersGated(ProvidersGatedDeps{})
	both.WithProvidersTailCapabilities()
	res := dispatchJSON(t, both, "POST", "/v1/admin/providers/accounts/list", `{}`)
	if res.Status != 400 {
		t.Fatalf("gated+tail accounts/list status = %d, want 400 (%v)", res.Status, res.Body)
	}
	if _, message := gatedError(t, res); message != wantProvidersUnsupportedText {
		t.Fatalf("gated+tail accounts/list message = %q, want %q", message, wantProvidersUnsupportedText)
	}
}

func TestProvidersTailPeerAccountLimit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		claimsV2 bool
		claimsV1 bool
		want     int
	}{
		{name: "v2 wins over v1", claimsV2: true, claimsV1: true, want: ProvidersTailManyAccountsV2Limit},
		{name: "v2 only", claimsV2: true, want: ProvidersTailManyAccountsV2Limit},
		{name: "v1 only", claimsV1: true, want: ProvidersTailManyAccountsLimit},
		{name: "neither is the frozen limit", want: ProvidersTailFrozenAccountsLimit},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ProvidersTailPeerAccountLimit(tt.claimsV2, tt.claimsV1); got != tt.want {
				t.Errorf("ProvidersTailPeerAccountLimit(%v, %v) = %d, want %d", tt.claimsV2, tt.claimsV1, got, tt.want)
			}
		})
	}
	// Pinned against the contract literals (100/20/10), independent
	// of the production consts.
	if ProvidersTailFrozenAccountsLimit != 10 || ProvidersTailManyAccountsLimit != 20 || ProvidersTailManyAccountsV2Limit != 100 {
		t.Errorf("limits = %d/%d/%d, want frozen 10, v1 20, v2 100",
			ProvidersTailFrozenAccountsLimit, ProvidersTailManyAccountsLimit, ProvidersTailManyAccountsV2Limit)
	}
}

func TestProvidersTailParseAccountsReload(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		value   any
		wantAll bool
		want    []string
		wantOK  bool
	}{
		{name: "all", value: "all", wantAll: true, wantOK: true},
		{name: "single part", value: []any{"accounts"}, want: []string{"accounts"}, wantOK: true},
		{name: "several parts", value: []any{"accounts", "models", "liveVoice"}, want: []string{"accounts", "models", "liveVoice"}, wantOK: true},
		{name: "duplicates deduplicated", value: []any{"pools", "pools", "accounts"}, want: []string{"pools", "accounts"}, wantOK: true},
		{name: "unknown part widens to all", value: []any{"accounts", "bogus"}, wantAll: true, wantOK: true},
		{name: "non-string widens to all", value: []any{"accounts", 7}, wantAll: true, wantOK: true},
		{name: "overlong part name widens to all", value: []any{strings.Repeat("p", 65)}, wantAll: true, wantOK: true},
		{name: "empty array", value: []any{}, wantOK: false},
		{name: "other string", value: "accounts", wantOK: false},
		{name: "number", value: 3, wantOK: false},
		{name: "nil", value: nil, wantOK: false},
		{name: "record", value: map[string]any{"0": "accounts"}, wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := ProvidersTailParseAccountsReload(tt.value)
			if ok != tt.wantOK {
				t.Fatalf("parse ok = %v, want %v (%+v)", ok, tt.wantOK, got)
			}
			if !ok {
				return
			}
			if got.All != tt.wantAll {
				t.Errorf("All = %v, want %v", got.All, tt.wantAll)
			}
			if !tt.wantAll && strings.Join(got.Parts, ",") != strings.Join(tt.want, ",") {
				t.Errorf("Parts = %v, want %v", got.Parts, tt.want)
			}
		})
	}
}

func TestProvidersTailParseAccountsReloadCaps(t *testing.T) {
	t.Parallel()
	// 32 entries parse (widened by duplicates/unknowns as needed);
	// 33 entries are not a reload at all (PARTS_LIMIT).
	atLimit := make([]any, 0, 32)
	for i := 0; i < 32; i++ {
		atLimit = append(atLimit, "accounts")
	}
	if _, ok := ProvidersTailParseAccountsReload(atLimit); !ok {
		t.Fatal("32-entry reload must parse")
	}
	if _, ok := ProvidersTailParseAccountsReload(append(atLimit, "accounts")); ok {
		t.Fatal("33-entry reload must not parse")
	}
}

func TestProvidersTailIsAccountsReload(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		value any
		want  bool
	}{
		{name: "empty array is a valid (no-op) reload", value: []any{}, want: true},
		{name: "all", value: "all", want: true},
		{name: "distinct known parts", value: []any{"accounts", "models"}, want: true},
		{name: "duplicate part shrinks the list", value: []any{"accounts", "accounts"}, want: false},
		{name: "unknown part widens to all but is not itself all", value: []any{"bogus"}, want: false},
		{name: "other string", value: "accounts", want: false},
		{name: "number", value: 1, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ProvidersTailIsAccountsReload(tt.value); got != tt.want {
				t.Errorf("IsAccountsReload(%v) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}

func TestProvidersTailParseAccountsChangedEvent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		value   any
		wantAll bool
		want    []string
		wantOK  bool
	}{
		{
			name:    "all parts",
			value:   map[string]any{"type": "provider-accounts-changed", "parts": "all"},
			wantAll: true, wantOK: true,
		},
		{
			name:   "subset parts",
			value:  map[string]any{"type": "provider-accounts-changed", "parts": []any{"pools", "poolStrategies"}},
			want:   []string{"pools", "poolStrategies"},
			wantOK: true,
		},
		{name: "wrong type", value: map[string]any{"type": "crm-changed", "parts": "all"}, wantOK: false},
		{name: "missing parts", value: map[string]any{"type": "provider-accounts-changed"}, wantOK: false},
		{name: "empty parts", value: map[string]any{"type": "provider-accounts-changed", "parts": []any{}}, wantOK: false},
		{name: "not a record", value: "provider-accounts-changed", wantOK: false},
		{name: "nil", value: nil, wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := ProvidersTailParseAccountsChangedEvent(tt.value)
			if ok != tt.wantOK {
				t.Fatalf("parse ok = %v, want %v (%+v)", ok, tt.wantOK, got)
			}
			if !ok {
				return
			}
			if got.Reload.All != tt.wantAll {
				t.Errorf("All = %v, want %v", got.Reload.All, tt.wantAll)
			}
			if !tt.wantAll && strings.Join(got.Reload.Parts, ",") != strings.Join(tt.want, ",") {
				t.Errorf("Parts = %v, want %v", got.Reload.Parts, tt.want)
			}
		})
	}
}

func TestProvidersTailAccountsPartsListIsACopy(t *testing.T) {
	t.Parallel()
	want := []string{"accounts", "models", "pools", "poolStrategies", "liveVoice"}
	got := ProvidersTailAccountsPartsList()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("parts = %v, want %v", got, want)
	}
	got[0] = "mutated"
	if again := ProvidersTailAccountsPartsList(); again[0] != "accounts" {
		t.Fatalf("parts list aliases internal state: %v", again)
	}
}
