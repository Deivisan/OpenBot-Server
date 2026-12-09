// Package turns is the ACP turn driver: one agent turn at a time, from
// the Team API route to the persisted conversation.
//
// It is the production port of the e2e harness glue
// (internal/e2e/host.go startTurn/interruptTurn/insertMessage): a fresh
// ACP client per turn (the harness pattern),
// streaming chunks as events, the user message persisted before the
// prompt and the assistant answer after it, `turn-completed` at the
// end. Turns with attachments resolve the drafts first (sha256-
// verified), persist the summaries on the user message and ride the
// prompt as local file paths, images inline as base64 blocks (Bun
// deliveryPromptInput + promptBlocks parity). The harness's fake Signal gateway and stub ACP are not here —
// the client is the real one (acp.NewFromEnv), injectable through
// Options.NewClient for hermetic tests.
//
// One turn per agent: a second start while a turn runs answers the
// honest ErrTurnBusy instead of queueing (the queue runtime owns the
// line; task send is the exception — it enqueues, Rust parity). The
// driver also implements queue.Runner (the drain worker runs queued
// entries through it) and routines.Executor (the scheduler runs routine
// instructions through it), so every turn in the host flows through the
// same path: model application, turn context, chunk sink, persistence,
// events.
//
// Events go to the Options.Emit sink: `turn-started` once per turn
// (the Rust production shape), then `agent_message_chunk` per streamed
// chunk and `turn-completed` at the end (the harness shapes); the
// daemon logs them until the bridge owns the event stream. No transport
// is invented here. A quiet run emits only `turn-completed` (with
// `quiet: true`) — no `turn-started`, no chunks, no `error` frame — so
// the bridge never notifies for scheduled work. Turn-started and
// turn-completed carry the turn origin (`origin`: "user", "routine",
// "agent" or "unknown" — the contract AgentTurnOrigin, the sender kind
// of the delivery that started the turn); turn-completed also carries
// `answersUser: true` on the final turn of a teammate chain. Chunks
// and the error frame carry neither (harness shapes, no contract
// field).
//
// Deviations from the Rust host (rpc_shared.rs send_chat), recorded for
// the bridge lane:
//   - The Rust host streams `turn-started` + `conversation-delta`
//     (with revisions); this driver emits `turn-started` plus the
//     harness shapes (`agent_message_chunk` + `turn-completed`) the
//     e2e phone simulator speaks. The bridge lane must settle the
//     production event protocol (PERGUNTA).
//   - Event frames carry both `agentId` (the Go teamapi convention)
//     and `botId` (the Rust wire convention) with the same value; the
//     `error` retry frame is queue.FailureEvents verbatim (`botId`
//     only), shared with the queue worker path.
//   - The default prompt timeout is 240s (harness parity); the Rust send_chat defaults to 180s. A body timeout
//     overrides it, capped at 600s.
package turns
