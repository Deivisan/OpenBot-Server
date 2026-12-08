package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// All tests are hermetic: temp dirs only, no network, no opencode binary,
// no real userData. The coordinator runs them; the harness itself never
// runs on this machine (it targets the device).

func TestCrossreadMissingFixture(t *testing.T) {
	report := checkBunFixture(filepath.Join(t.TempDir(), "does-not-exist"), false)
	if report.Passed {
		t.Fatal("missing fixture must fail")
	}
	if len(report.Checks) == 0 || report.Checks[0].Status != "fail" {
		t.Fatalf("first check must fail, got %+v", report.Checks)
	}
	if !strings.Contains(report.Checks[0].Detail, "orchestrator") {
		t.Fatalf("failure must name what the orchestrator must provide, got: %s", report.Checks[0].Detail)
	}
}

func TestCrossreadCmdMissingFixture(t *testing.T) {
	out := t.TempDir()
	// The Go fixture is still written (independent direction), but the
	// command must fail because the Bun fixture is missing.
	err := runCrossreadCmd([]string{"--fixture", filepath.Join(t.TempDir(), "nope"), "--out", filepath.Join(out, "go-fixture")})
	if err == nil {
		t.Fatal("missing Bun fixture must fail the command")
	}
	if !strings.Contains(err.Error(), "cross-read NOT proven") {
		t.Fatalf("error must say the cross-read is not proven, got: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "go-fixture", "manifest.json")); err != nil {
		t.Fatalf("Go fixture should still have been written: %v", err)
	}
}

func TestGoFixtureRoundTrip(t *testing.T) {
	out := filepath.Join(t.TempDir(), "go-fixture")
	report := writeGoFixture(out, false)
	if !report.Passed {
		t.Fatalf("writing the Go fixture must pass: %+v", report.Checks)
	}
	// The Go fixture has the same layout as a Bun fixture, so the Bun→Go
	// reader must verify it end to end: DB opens, sealed values decrypt,
	// manifest expectations match.
	readBack := checkBunFixture(out, true)
	if !readBack.Passed {
		t.Fatalf("reading the Go fixture back must pass: %+v", readBack.Checks)
	}
	for _, want := range []string{"bun-db", "bun-key", "bun-stores", "bun-manifest"} {
		found := false
		for _, c := range readBack.Checks {
			if c.Name == want && c.Status == "pass" {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected a passing %q check, got %+v", want, readBack.Checks)
		}
	}
}

func TestGoFixtureRefusesNonEmptyDir(t *testing.T) {
	out := filepath.Join(t.TempDir(), "go-fixture")
	if report := writeGoFixture(out, false); !report.Passed {
		t.Fatalf("first write must pass: %+v", report.Checks)
	}
	second := writeGoFixture(out, false)
	if second.Passed {
		t.Fatal("second write into a non-empty dir must fail without --force")
	}
	third := writeGoFixture(out, true)
	if !third.Passed {
		t.Fatalf("second write with --force must pass: %+v", third.Checks)
	}
}

func TestFindSealed(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("ensure cipher: %v", err)
	}
	sealed, err := cipher.Seal("p1-probe-value")
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	doc := map[string]any{
		"plain":  "just a string",
		"looks":  "b2JrMQ==", // valid base64, but not an obk1 envelope
		"nested": map[string]any{"secret": sealed},
		"list":   []any{"a", sealed},
	}
	var found []sealedValue
	findSealed(doc, "", &found)
	if len(found) != 2 {
		t.Fatalf("expected 2 sealed values, got %+v", found)
	}
	paths := map[string]bool{}
	for _, v := range found {
		paths[v.Path] = true
	}
	if !paths["nested.secret"] || !paths["list.1"] {
		t.Fatalf("unexpected sealed paths: %+v", found)
	}
}

func TestLookupPath(t *testing.T) {
	doc := map[string]any{
		"a": map[string]any{"b": "hit"},
		"l": []any{"x", "y"},
	}
	if v, ok := lookupPath(doc, "a.b"); !ok || v != "hit" {
		t.Fatalf("a.b should be 'hit', got %v %v", v, ok)
	}
	if v, ok := lookupPath(doc, "l.1"); !ok || v != "y" {
		t.Fatalf("l.1 should be 'y', got %v %v", v, ok)
	}
	if _, ok := lookupPath(doc, "a.missing"); ok {
		t.Fatal("a.missing must not resolve")
	}
	if _, ok := lookupPath(doc, "l.9"); ok {
		t.Fatal("l.9 must not resolve")
	}
}

func TestTurnMissingBinary(t *testing.T) {
	// No opencode binary here: the turn must fail fast naming the binary,
	// not hang. OPENBOT_OPENCODE_PATH wins over the device shim.
	t.Setenv("OPENBOT_OPENCODE_PATH", filepath.Join(t.TempDir(), "no-such-opencode"))
	err := runTurnCmd([]string{"--prompt", "say hello", "--timeout", "5s", "--quiet"})
	if err == nil {
		t.Fatal("turn with a missing opencode binary must fail")
	}
	if !strings.Contains(err.Error(), "no-such-opencode") {
		t.Fatalf("error must name the binary path, got: %v", err)
	}
}
