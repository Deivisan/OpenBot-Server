package teamapi

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"
)

// Hermetic guard for the re-audited extras addendum
// (baseline_reaudit_caps.go). Producer completeness is pinned by
// the lane audit (docs/lanes/baseline_reaudit.md) and the dump,
// not here; what this test pins is the addendum's integrity, its
// exact expected rows, its disjointness from the original pinned
// table, and its agreement with the Bun-proposed set in
// docs/bun-proposed-capabilities.md — so a change on either side
// forces a re-audit instead of drifting silently.

func TestBaselineReauditTableIntegrity(t *testing.T) {
	t.Parallel()
	extras := BaselineReauditExtras()
	if len(extras) != 14 {
		t.Fatalf("BaselineReauditExtras() has %d rows, want the audited 14", len(extras))
	}
	// The exact frozen ruling (name, class, Bun gate, since). Any
	// edit here must come with a re-audit, not a quiet tweak.
	want := []BaselineExtra{
		{Name: "acp-registry-v1", Class: BaselineExtraAhead, BunGate: "admin.acpRegistry", Since: 7},
		{Name: "email-domain-rules-v1", Class: BaselineExtraAhead, BunGate: "email", Since: 10},
		{Name: "email-files-v1", Class: BaselineExtraAhead, BunGate: "email", Since: 10},
		{Name: "email-multi-account-v1", Class: BaselineExtraAhead, BunGate: "email", Since: 10},
		{Name: "email-suggest-v1", Class: BaselineExtraAhead, BunGate: "email", Since: 10},
		{Name: "email-sync-v1", Class: BaselineExtraAhead, BunGate: "email", Since: 10},
		{Name: "mcp-access-v1", Class: BaselineExtraAhead, BunGate: "mcpServers+mcpAccess", Since: 9},
		{Name: "mcp-servers-v1", Class: BaselineExtraAhead, BunGate: "mcpServers", Since: 1},
		{Name: "mcp-sign-in-app-v1", Class: BaselineExtraAhead, BunGate: "mcpServers+mcpSignIns", Since: 7},
		{Name: "mcp-sign-in-v1", Class: BaselineExtraAhead, BunGate: "mcpServers+mcpSignIns", Since: 1},
		{Name: "routine-results-v1", Class: BaselineExtraAhead, BunGate: "admin.routineResults", Since: 7},
		{Name: "workflows-chats-v1", Class: BaselineExtraMarker, BunGate: "workflows+admin.routineResults", Since: 9},
		{Name: "workflows-github-v1", Class: BaselineExtraAhead, BunGate: "workflows.github", Since: 9},
		{Name: "workflows-portable-v1", Class: BaselineExtraAhead, BunGate: "workflows.files", Since: 10},
	}
	seen := map[string]bool{}
	markers := map[string]bool{}
	for i, extra := range extras {
		if extra.Name == "" {
			t.Fatalf("row %d: empty name", i)
		}
		if seen[extra.Name] {
			t.Fatalf("duplicate extra %q", extra.Name)
		}
		seen[extra.Name] = true
		if i > 0 && extras[i-1].Name >= extra.Name {
			t.Fatalf("table not sorted: %q after %q", extra.Name, extras[i-1].Name)
		}
		switch extra.Class {
		case BaselineExtraAhead:
		case BaselineExtraMarker:
			markers[extra.Name] = true
		default:
			t.Fatalf("%s: unknown class %q", extra.Name, extra.Class)
		}
		if extra.BunGate == "" {
			t.Fatalf("%s: empty BunGate (every extra is gated in #servedCapabilities)", extra.Name)
		}
		switch extra.Since {
		case 1, 7, 8, 9, 10: // registry placements (current.ts)
		default:
			t.Fatalf("%s: since %d is not a registry placement", extra.Name, extra.Since)
		}
		if extra != want[i] {
			t.Fatalf("row %d = %+v, want the audited %+v", i, extra, want[i])
		}
	}
	wantMarkers := []string{"workflows-chats-v1"}
	if len(markers) != len(wantMarkers) {
		t.Fatalf("markers = %v, want exactly %v", markers, wantMarkers)
	}
	for _, name := range wantMarkers {
		if !markers[name] {
			t.Fatalf("expected marker %q missing from the table", name)
		}
	}
	// The audit's flip point: no re-audited extra is announced
	// without a producer.
	if indevidos := BaselineReauditIndevidos(); len(indevidos) != 0 {
		t.Fatalf("BaselineReauditIndevidos() = %v, want empty (see baseline_reaudit_caps.go)", indevidos)
	}
	// Names accessor must mirror the table, in order.
	names := BaselineReauditExtraNames()
	if len(names) != len(extras) {
		t.Fatalf("BaselineReauditExtraNames() has %d names, table has %d rows", len(names), len(extras))
	}
	for i, extra := range extras {
		if names[i] != extra.Name {
			t.Fatalf("BaselineReauditExtraNames()[%d] = %q, want %q", i, names[i], extra.Name)
		}
	}
}

// TestBaselineReauditUnionWithPinned pins the relationship
// between the two tables: disjoint, and their union is the
// 82-name extras set of the frozen 249-capability dump,
// including the three extras named in the lane brief.
func TestBaselineReauditUnionWithPinned(t *testing.T) {
	t.Parallel()
	pinned := BaselineExtraNames()
	addendum := BaselineReauditExtraNames()
	if len(pinned) != 68 {
		t.Fatalf("pinned table has %d names, want the audited 68", len(pinned))
	}
	seen := map[string]bool{}
	for _, name := range pinned {
		seen[name] = true
	}
	for _, name := range addendum {
		if seen[name] {
			t.Fatalf("%q is in both the pinned table and the re-audit addendum; merge or re-audit, do not duplicate", name)
		}
		seen[name] = true
	}
	for _, name := range []string{"acp-registry-v1", "email-domain-rules-v1", "email-multi-account-v1"} {
		found := false
		for _, candidate := range addendum {
			if candidate == name {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("brief-named extra %q missing from the re-audit addendum", name)
		}
	}
	union := BaselineReauditUnionNames()
	if len(union) != 82 {
		t.Fatalf("BaselineReauditUnionNames() has %d names, want 68 pinned + 14 re-audited = 82", len(union))
	}
	for i := 1; i < len(union); i++ {
		if union[i-1] >= union[i] {
			t.Fatalf("union not strictly sorted at %d: %q after %q", i, union[i], union[i-1])
		}
	}
	for _, name := range union {
		if !seen[name] {
			t.Fatalf("union name %q not in either source table", name)
		}
	}
	if len(seen) != len(union) {
		t.Fatalf("source tables hold %d distinct names, union has %d", len(seen), len(union))
	}
}

var baselineReauditProposedRow = regexp.MustCompile("^\\| `([^`]+)` \\| (yes|—) \\| (yes|—) \\|")

// TestBaselineReauditStayOutsideProposed recomputes the
// Bun-proposed sets from docs/bun-proposed-capabilities.md
// (full-table rows) and requires every re-audited extra to stay
// outside both the p9 and the p10 sets. Mirrors
// TestBaselineExtrasStayOutsideProposed for the addendum.
func TestBaselineReauditStayOutsideProposed(t *testing.T) {
	t.Parallel()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Skip("cannot locate this test file to find the repo doc")
	}
	doc := filepath.Join(filepath.Dir(thisFile), "..", "..", "..", "docs", "bun-proposed-capabilities.md")
	data, err := os.ReadFile(doc)
	if err != nil {
		t.Skipf("proposed-capabilities doc not readable at %s: %v", doc, err)
	}
	proposed := map[string]bool{} // proposed at p9 or p10
	for _, line := range regexp.MustCompile("\n").Split(string(data), -1) {
		m := baselineReauditProposedRow.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if m[2] == "yes" || m[3] == "yes" {
			proposed[m[1]] = true
		}
	}
	if len(proposed) == 0 {
		t.Fatalf("parsed no proposed rows from %s", doc)
	}
	for _, extra := range BaselineReauditExtras() {
		if proposed[extra.Name] {
			t.Fatalf("%s is proposed by Bun headless (p9/p10) in %s but still classified as an extra; re-audit the table", extra.Name, doc)
		}
	}
}
