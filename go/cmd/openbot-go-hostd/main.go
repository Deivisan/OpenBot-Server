// Command openbot-go-hostd is the Go front of the OpenBot headless host.
//
// Role in the three-front layout (see branch docs): the Rust host stays
// the only public/stream-facing process (Signal/WebRTC, auth, dispatch,
// queue, control.sock). This Go sidecar is internal-only: it serves new
// administrative/integration route families over a Unix socket that the
// Rust host proxies to. One family has exactly one owner; a family is
// Rust or Go, never both.
//
// This file is the skeleton: module wiring only. Route families land
// incrementally behind the Rust router, measured against the pinned
// contracts (scripts/check-capability-routes.py) and the golden Rust
// baseline (verify-headless.sh green on deivinho/rust-100).
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "openbot-go-hostd: skeleton — no families wired yet; the Rust host is the entrypoint")
	os.Exit(0)
}
