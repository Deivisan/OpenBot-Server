package daemon

import (
	"context"
	"encoding/json"
	"testing"
)

// TestAttachAdmin builds a daemon, attaches the admin routes, and
// checks the guard passes, the skills/vault/extras capabilities are
// announced, the served-but-unannounced split holds, and one route
// per surface answers from a real producer.
func TestAttachAdmin(t *testing.T) {
	d, err := New(Config{Version: "0.0.1-test", UserData: t.TempDir(), WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer d.Close()
	if err := d.AttachAdmin(); err != nil {
		t.Fatalf("AttachAdmin: %v", err)
	}

	router := d.Router()
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	announced := map[string]bool{}
	for _, cap := range router.Capabilities() {
		announced[cap] = true
	}
	for _, cap := range []string{
		"skill-library-v1", "skills-admin-v1", "skill-learning-v1",
		"skill-problems-v1", "skills-events-v1", "github-skills-v1",
		"vault-v1", "vault-v2", "vault-v3", "vault-v4",
		"dashboard-v1", "sidebar-pins-v1", "sidebar-folders-v1", "library-folders-v1",
		"vault-import-v1", "agent-import-v1", "agent-import-v2", "hermes-import-v1",
	} {
		if !announced[cap] {
			t.Errorf("capability %q not announced: %v", cap, router.Capabilities())
		}
	}
	for _, cap := range []string{
		"agent-publish-v1", "agent-install-v1",
	} {
		if announced[cap] {
			t.Errorf("capability %q announced, want unannounced", cap)
		}
	}

	ctx := context.Background()
	// Skills library list answers from the (empty) library.
	res := router.Dispatch(ctx, "POST", "/v1/admin/skills/library/list", json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Errorf("library list status = %d body %v, want 200", res.Status, res.Body)
	}
	// Vault list answers from the real vault (empty).
	res = router.Dispatch(ctx, "POST", "/v1/admin/vault/list", json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Errorf("vault list status = %d body %v, want 200", res.Status, res.Body)
	}
	// Dashboard answers from the extras service.
	res = router.Dispatch(ctx, "GET", "/v1/dashboard", nil)
	if res.Status != 200 {
		t.Errorf("dashboard status = %d body %v, want 200", res.Status, res.Body)
	}
	// Vault import is declared but has no producer: honest 400.
	res = router.Dispatch(ctx, "POST", "/v1/admin/vault/import", json.RawMessage(`{}`))
	if res.Status != 400 {
		t.Errorf("vault import status = %d, want 400", res.Status)
	}
	// Unknown route still 404s.
	res = router.Dispatch(ctx, "POST", "/v1/nope", json.RawMessage(`{}`))
	if res.Status != 404 {
		t.Errorf("unknown route status = %d, want 404", res.Status)
	}
}
