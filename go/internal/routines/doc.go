// Package routines is the routines runtime of the Go host: recurring
// routine CRUD plus the 30 s scheduler that fires due routines, and the
// one-shot routines-once surface.
//
// The schedule semantics are ported from the archived Rust host
// (`rust/openbot-headlessd`, branch `rust`, now the blueprint):
//
//   - `crates/openbot-core/src/routines.rs` — cron schedules in the
//     routine's own timezone, `next_occurrence`, DST handling.
//   - `crates/openbot-core/src/rpc_shared.rs` — `routine_wire`,
//     `routine_run_wire`, `save_routine`, `delete_routine`,
//     `list_routine_runs`, `finish_routine_run`.
//   - `crates/openbot-rpc/src/rpc.rs` — `scheduler_tick`,
//     `scheduler_loop`, `insert_routine_run`, `execute_routine_run`,
//     `run_routine_now`, `load_routines`.
//   - `crates/openbot-features-b/src/routines_once.rs` — the once table,
//     owner resolution, create/list/update and the once wire.
//
// Wire rules from `docs/device-bugs-2026-12-08.md` that this package
// must never break:
//
//   - The recurring wire emits both `botId` and `agentId`: the client
//     projects routines onto `["id","botId",...]` and rejects the whole
//     response when `botId` is absent.
//   - The recurring list excludes `kind:"once"` schedules (one-shots
//     live on `routines-once/*` only); a `once` row leaking into the
//     recurring list poisons the client's validator.
//   - Every wire string limit is in UTF-16 units (JS `.length`), not
//     bytes or runes.
//
// Tables (created lazily, `IF NOT EXISTS`, same shape the Bun host
// writes): `projection_agent_routines`, `projection_routine_triggers`,
// `projection_routine_runs`, `projection_routine_once`.
//
// This package builds the runtime only. It does not wire itself into
// the daemon or the Team API dispatcher — the coordinator does that at
// merge time. Run execution is an [Executor] the daemon supplies: the
// scheduler inserts the run row and drives its lifecycle
// (queued → running → succeeded/failed); the executor sends the
// instruction as a normal agent turn (quiet for scheduled runs).
package routines
