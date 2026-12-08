# Hermetic checks (P3)

Go equivalents of the Bun `packages/server-headless/scripts/*-check.ts`
harnesses (fork pin `e65d5921e7`). Each surface has its own subdirectory
and package, so the two checks lanes (A: skills/push/vault, B:
connectors/voice/extras) never collide on merge:

- `connectors/` — package `connectorscheck`
- `voice/` — package `voicecheck`
- `extras/` — package `extrascheck`

(A also owns `skills/`, `push/`, `vault/` under this same parent.)

## Style

Every check is a `TestCheck*` test function with `t.Run` subtests, one
per named assertion — the Go equivalent of the Bun checks' `PASS`/`FAIL`
lines (`go test -v` prints them; the exit code already fails the gate).
All checks are hermetic: scratch userData under `t.TempDir()`,
`httptest` servers instead of real network, mock/fake transports
instead of real providers, no API keys, no model files, no addon.
A check that could block uses a `context.WithTimeout` so a hang fails
instead of stalling the suite.

## What is checked here (service level)

The Bun checks boot the real host and drive HTTP routes. The Go host
daemon (P0) does not wire the Team API yet — that is the coordinator's
integration step — so these checks exercise the real service layer
in-process, the way `voice-check.ts` does for the voice services:

- **connectors**: GitHub device flow + service (disconnected status,
  device code, poll, repositories), messaging registry/drivers
  (overview, connect page, complete, send), channels pass-through
  (add/list/find/route), WhatsApp honest-idle service, and the 25
  route handlers (12 connectors-v1 + 13 whatsapp-connector-v1)
  invoked directly through `teamapi.Handler`.
- **voice**: Service gating (not-set-up / key-required /
  runtime-unavailable / model-unavailable), Groq batch client against
  a mock server (multipart shape, header strip, error mapping),
  ElevenLabs TTS adapter (raw PCM + JSON audio, error mapping), Scribe
  realtime session against a fake socket (ready, partial/committed
  join, finish, cancel, failure, 401 handshake through the real
  `DialWS`), key store round-trip.
- **extras**: the real Service through its `Dispatch` (same semantics
  as the teamapi dispatcher: unknown path 404, wrong method 405,
  route without a producer honest 400) on scratch userData, plus the
  pure functions underneath: dashboard change application
  (add/update/move/resize/remove, refusals, chart validation, command
  stripping), sidebar pins round-trip (per-member), sidebar layout
  create/read/rename/move/nest/delete, library folders
  create/rename/move/delete/restore (unknown file is an honest
  refusal), template preview/publish/install + the marketplaceAgents
  slot gate, agent import (stage a minimal manifest zip, apply
  through a fake creator), Hermes import (empty home answers an
  honest empty preview, apply through a fake creator), capability
  manifest + `Validate` guard, and store persistence across reloads.

## What is NOT checked here (belongs to the wiring step)

- HTTP route behaviour at the daemon level (login, control socket):
  the routes are not wired into the Go daemon yet. Once the
  coordinator wires the packages into the host, the route-level
  capability-refusal checks from `connectors-check.ts` (step 4) and
  `extras-check.ts` belong in the remote-e2e/host check, not here.
  The connectors route table and the extras `Dispatch` are covered
  here at handler level instead.
- The connectors capabilities (`connectors-v1`,
  `whatsapp-connector-v1`) are not announced by the package (see its
  `doc.go`): the coordinator adds them to the teamapi manifest at
  merge time, unannounced.
- Extras `assign` / `move-agent` sidebar actions and the library
  `place` action: the extras lane's draft declares
  `SidebarLayoutAction.SectionID` and `LibraryFolderAction.FolderID`
  as plain strings but uses them as `*string` in the apply code, so
  those two paths do not compile as drafted (see `folders_test.go`
  and the lane report). This check covers placement through the
  working path (`create` with `FileIDs`) and skips those actions
  until the lane fixes the field types to `*string`.
- Voice handshake 401 mapping through the real `DialWS`: covered
  hermetically here (httptest server answering 401). A successful
  handshake + `session_started` over a real socket needs a WS server
  implementation and belongs to the remote-e2e, not here.
- The Scribe open/idle/finish timers (15s/15s/10s/1.5s): the timeout
  fields are unexported, so the hermetic checks drive the session with
  a fake socket and do not wait out the real timers.

## Assumed interfaces

These checks are written against the package lanes' actual (draft,
uncommitted) code in `go-p3-connectors`, `go-p3-voice` and
`go-p3-extras` worktrees, read on 2026-12-08. If a lane renames a
symbol before landing, the coordinator adjusts the check at merge
time; the symbol list per surface is in each package's `doc.go`.
