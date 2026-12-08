// Package checks_test holds the hermetic P3 surface checks for the Go host.
//
// Style: these mirror the Bun checks in
// packages/server-headless/scripts/*-check.ts (fork, pin e65d5921e7).
// Each check exercises the REAL package over scratch userData (no network,
// no LLM, no real provider), fails with a clear message on divergence, and
// reports through the normal `go test` failure path. They run under
// `go test ./...` and are listed by `scripts/verify-go.sh` (P4).
//
// Location decision: Go test files under go/tests/checks/ (not scripts/).
// A _test.go file is discovered by `go test ./...` with no extra wiring,
// and the package under test is imported the same way production code
// imports it — so the check proves the real public API, not a copy.
//
// Scope: the IN-PROCESS half of each Bun check only. The Bun checks also
// boot the real server and drive the team-API routes over loopback HTTP;
// that half belongs to the wired daemon and is covered by the remote-e2e /
// integration gate (P2 exit), not here — the P3 routes are not wired yet.
//
// Assumed interfaces: the skills/push/vault packages are being written by
// parallel lanes and do not exist yet at this base. Each check file states
// its ASSUMED INTERFACE in its header — the exact exported symbols the
// check calls. The coordinator adjusts the checks at merge time, after the
// packages land, if the lanes' real APIs differ. A check must never be
// weakened to fit an implementation; fix the package or the check's
// assumption, and record the change.
package checks_test

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"log"
	"testing"
)

// newScratchDir returns a fresh empty directory that the test framework
// removes when the test ends.
func newScratchDir(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

// skillBundleZip builds an in-memory skill bundle in the publish format the
// Bun LocalSkillLibrary writes: a zip holding a single SKILL.md with YAML
// frontmatter (name + description) and a short body.
func skillBundleZip(t *testing.T, name, description string) []byte {
	t.Helper()
	skillMD := "---\n" +
		"name: " + name + "\n" +
		"description: " + description + "\n" +
		"---\n" +
		"\n" +
		"# " + name + "\n" +
		"\n" +
		"Do probe things.\n"
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, err := w.Create("SKILL.md")
	if err != nil {
		t.Fatalf("create SKILL.md in bundle: %v", err)
	}
	if _, err := f.Write([]byte(skillMD)); err != nil {
		t.Fatalf("write SKILL.md in bundle: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close bundle zip: %v", err)
	}
	return buf.Bytes()
}

// randomToken returns n random bytes encoded base64url (no padding), the
// wire format for push tokens/secrets.
func randomToken(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("random bytes: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// captureLogger returns a stdlib logger writing to a buffer the test can
// inspect, plus the buffer itself.
func captureLogger() (*log.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return log.New(&buf, "", 0), &buf
}
