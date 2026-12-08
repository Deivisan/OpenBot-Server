// Package extrascheck is the hermetic check for the extras surface (P3
// item 5, Server #18), the Go equivalent of
// packages/server-headless/scripts/extras-check.ts (fork pin e65d5921e7).
//
// The Bun check boots the real host on scratch userData and hits the
// routes over loopback. The Go Team API is not wired yet, so this check
// exercises the real extras Service in-process through its Dispatch
// (same semantics as the teamapi dispatcher: unknown path 404, wrong
// method 405, route without a producer honest 400) on a scratch
// userData directory, plus the pure functions the stores are built on:
// no network, no marketplace, no agent roster.
//
// What it proves:
//  1. Dashboard: an empty snapshot (never null); add/update/move/
//     resize/remove round-trips with revision bumps; the honest
//     refusals (card-limit, taken-id, unknown-card, size, chart,
//     content, refresh); chart source validation; the view strips
//     the refresh command; decode validation of snapshots/actions.
//  2. Sidebar pins: empty snapshot per member; set/read round-trip
//     (per-member isolation); invalid kind, 1001 pins, bad time;
//     VisiblePins drops hidden ids.
//  3. Sidebar layout: create/read/rename/move/delete round-trips;
//     the built-in people/unassigned sections are always there.
//  4. Library folders: create/rename/move/delete round-trips;
//     placing an unknown file is an honest refusal, never a 500.
//  5. Templates: preview from a roster agent (skillsError field,
//     publication null); publish/unpublish without a publisher refuse
//     honestly; installs refuse honestly while the marketplace slot
//     gate is closed, and proceed through a fake installer when it
//     opens.
//  6. Agent import: staging a minimal manifest zip; apply through a
//     fake creator (selected agents created, the rest skipped with
//     "not selected"); a token mismatch is refused.
//  7. Hermes import: reading an empty home answers an honest empty
//     preview; apply through a fake creator; validation of items and
//     previews.
//  8. Capabilities: only the four local-file surfaces are announced;
//     the Validate guard fails when an announced capability lacks a
//     handler and passes when unannounced routes lack one; the Gate
//     opens only when both slots are set; unknown routes 404, wrong
//     methods 405, and nothing answers 500.
package extrascheck
