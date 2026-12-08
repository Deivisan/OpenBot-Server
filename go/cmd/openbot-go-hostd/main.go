// Command openbot-go-hostd is the Go front of the OpenBot headless host.
//
// Role (redefined 2026-12-08, owner decision): FULL host replacement
// candidate, same contract as the shipped Bun host (control socket,
// Team API, Signal/WebRTC, ACP, SQLite stores) — selectable via
// `openbot-host-mode go`. The earlier sidecar-behind-Rust framing is
// obsolete: Rust is archived (branch `rust` is the blueprint), Bun is
// the shipped host, and this front migrates the whole surface —
// including the wave2 modules (skills, push, vault, connectors, voice,
// extras) — to Go. Migration brief, phases and exit criteria:
// docs/go-migration-prompt.md (the living progress log lives there too).
//
// This file is still the skeleton: module wiring only, no families
// wired yet. Each phase lands behind the gates in the brief, measured
// against the pinned contracts in the fork.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "openbot-go-hostd: skeleton — no families wired yet; the Rust host is the entrypoint")
	os.Exit(0)
}
