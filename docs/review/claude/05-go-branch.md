# Wave 5 — `go` branch (structure only, no code review)

Read only: `go.mod`, workflows, `AGENTS.md`, package/file counts. **None of the Go code was reviewed or built**
(the sandbox cannot fetch Go modules from the module proxy, and the Go tree is too large for the time available).

## Facts
- `origin/go` @ `121de07`; merge-base with `rust` is `e50499ea` (the branches have diverged).
- Module `github.com/Deivisan/OpenBot-Server/go`, `go 1.26.0`; deps include pion/webrtc v4, whatsmeow, modernc sqlite, gorilla/websocket.
- 1,054 `.go` files, about 393k lines including 464 `_test.go` files, versus about 96k lines of Rust (also including tests and examples). Largest package: `teamapi` (482 files), then `connectors` (134), `turns` (86).
- `.github/workflows/go.yml` runs `go build ./...`, `go vet ./...`, `go test ./...` on pushes/PRs to `go`.

## CR-040 — two full-host implementations with contradictory branch docs
- Severity: medium (planning/ownership risk, not a code bug).
- Evidence: `AGENTS.md` on `go` says Rust was archived and Go is now the candidate for the full host
  (`host_impl=go`); `AGENTS.md` on `rust` says Bun and Rust are both first-class and does not mention Go.
  Each branch's docs describe the other as non-current.
- Fix: write one ADR (`docs/decisions/`) naming the host of record, the role of each branch, and the merge/archival plan;
  make both branches' `AGENTS.md` point to it.
- Verify: both `AGENTS.md` files link the same ADR and agree.

## CR-041 — Rust CI does not cover `go`, Go CI does not cover `rust`; branches diverged
- Severity: low.
- Evidence: `ci.yml` (Rust) triggers on `master` pushes and PRs; `go.yml` triggers on `go`. Shared files (module, controller, docs) can drift silently.
- Fix: decide which shared paths are authoritative and add a path-filtered check on the other branch, or converge the branches.

## Not reviewed
All Go source. Recommended next: `go build/vet/test` in CI output, then the same targeted security read as wave 3 (`teamapi` auth, `webrtc`, `vault`, `connectors`, `push`), then the streaming path (`turns`, `remote`, `queue`) against CR-030/CR-031.
