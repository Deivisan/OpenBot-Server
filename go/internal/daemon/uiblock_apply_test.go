package daemon

import (
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
)

// TestUiBlockApplyAnnouncesFiveFacets proves the F0–F7 wiring
// end to end (lane uiblock_apply): a daemon built in a temp
// userData dir carries the final ui-block wiring, Attach
// registered the six bridge tools and announced exactly the
// five facets through the real Router, and the capability
// guard accepts the announced set.
func TestUiBlockApplyAnnouncesFiveFacets(t *testing.T) {
	d, err := New(Config{Version: "0.0.1-test", UserData: t.TempDir(), WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer d.Close()

	if d.uiBlockWiring == nil {
		t.Fatal("uiBlockWiring is nil after New (F1 missing)")
	}
	if ready, missing := d.uiBlockWiring.Ready(); !ready {
		t.Fatalf("uiBlockWiring not ready: missing=%v", missing)
	}

	want := []string{
		mcp.UiBlockVaultCapability,
		mcp.UiBlockHealthCapability,
		mcp.UiBlockLocationCapability,
		mcp.UiBlockAutoAnswerCapability,
		mcp.UiBlockPreviewEditCapability,
	}
	got := d.uiBlockWiring.Announced()
	if len(got) != len(want) {
		t.Fatalf("Announced()=%v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Announced()[%d]=%q want %q (all=%v)", i, got[i], want[i], got)
		}
	}

	router := d.Router()
	if router == nil {
		t.Fatal("Router() is nil")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	announced := map[string]bool{}
	for _, cap := range router.Capabilities() {
		announced[cap] = true
	}
	for _, cap := range want {
		if !announced[cap] {
			t.Errorf("capabilities %v: %q not announced", router.Capabilities(), cap)
		}
	}
}
