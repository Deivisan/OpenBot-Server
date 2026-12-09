package teamapi

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"
)

// Hermetic guard for the extras audit table (baseline_extras_caps.go).
// Producer completeness is daemon-wiring territory and is pinned by
// the lane audit (docs/lanes/baseline_extras.md), not here; what this
// test pins is the table's integrity and its agreement with the
// Bun-proposed set in docs/bun-proposed-capabilities.md, so a change
// on either side forces a re-audit instead of drifting silently.

func TestBaselineExtrasTableIntegrity(t *testing.T) {
	t.Parallel()
	extras := BaselineExtras()
	if len(extras) != 68 {
		t.Fatalf("BaselineExtras() has %d rows, want the audited 68", len(extras))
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
	}
	wantMarkers := []string{
		"agent-task-ui-blocks-v1",
		"attachment-thumbhash-v1",
		"host-turn-limits-events-v1",
		"workflows-agent-files-v1",
		"workflows-answers-v1",
		"workflows-channels-v1",
	}
	if len(markers) != len(wantMarkers) {
		t.Fatalf("markers = %v, want exactly %v", markers, wantMarkers)
	}
	for _, name := range wantMarkers {
		if !markers[name] {
			t.Fatalf("expected marker %q missing from the table", name)
		}
	}
	// The audit's flip point: no extra is announced without a
	// producer. If a re-audit ever lists one here, this test is the
	// reminder to also unannounce it in its owning attach.
	if indevidos := BaselineExtraIndevidos(); len(indevidos) != 0 {
		t.Fatalf("BaselineExtraIndevidos() = %v, want empty (see baseline_extras_caps.go)", indevidos)
	}
	// Names accessor must mirror the table, in order.
	names := BaselineExtraNames()
	if len(names) != len(extras) {
		t.Fatalf("BaselineExtraNames() has %d names, table has %d rows", len(names), len(extras))
	}
	for i, extra := range extras {
		if names[i] != extra.Name {
			t.Fatalf("BaselineExtraNames()[%d] = %q, want %q", i, names[i], extra.Name)
		}
	}
}

var baselineProposedRow = regexp.MustCompile("^\\| `([^`]+)` \\| (yes|—) \\| (yes|—) \\|")

// TestBaselineExtrasStayOutsideProposed recomputes the Bun-proposed
// sets from docs/bun-proposed-capabilities.md (full-table rows) and
// requires every audited extra to stay outside both the p9 and the
// p10 sets. A doc update that proposes an extra (or the package
// moving out of tree) fails/skips loudly instead of letting the
// table rot.
func TestBaselineExtrasStayOutsideProposed(t *testing.T) {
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
		m := baselineProposedRow.FindStringSubmatch(line)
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
	for _, extra := range BaselineExtras() {
		if proposed[extra.Name] {
			t.Fatalf("%s is proposed by Bun headless (p9/p10) in %s but still classified as an extra; re-audit the table", extra.Name, doc)
		}
	}
}
