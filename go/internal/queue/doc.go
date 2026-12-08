// Package queue is the per-agent message queue for the Go host: the
// in-memory runtime plus the durable mirror of pending deliveries.
//
// While a chat turn is running, further messages are enqueued here
// instead of blocking on the turn lock: the caller gets the usual 202
// queued receipt at once and a worker drains the queue in order. Entries
// live in memory, keyed by agent id, and are mirrored to
// `projection_queue_deliveries` in the same `openbot.db` the task/thread
// projections use, so a host restart resumes the pending line instead of
// dropping it. Memory stays authoritative: a mirror failure is logged
// and the turn goes on, never the other way around.
//
// The model ports the Rust host (branch `rust`,
// `crates/openbot-queue/src/{queue,queue_store,worker,hold}.rs`) and the
// app contracts (`packages/contracts/src/team-protocol/agent-thread-queue-v1.ts`,
// `agent-active-queues-v1.ts`, `agent-queue-task-v1.ts`, `queue-edit-v1.ts`):
//
//   - Wire shapes are `QueueSnapshot` / `QueueDelivery`: positions number
//     the waiting line only (1-based for queued entries, null while
//     running); both `agentId`/`botId` and `recipientAgentId`/
//     `recipientBotId` keys are emitted.
//   - Strict FIFO: only the head runs, and only when queued and not held
//     by an open edit session. An entry being edited blocks the line.
//   - The worker slot is epoch-guarded: a worker that dies without
//     releasing it leaves a stale note, and the next claim re-queues its
//     running entry — never a `running` ghost after a restart. A reloaded
//     entry always waits again (`queued`, never `running`, no edit
//     session survives the restart).
//   - Turn deadline: the per-turn timeout from the entry body
//     (`timeout_s`, `timeout` or `timeoutSec`), default 180 s, capped at
//     600 s — doubled before the worker cancels. A cancelled turn gets a
//     10 s grace to unwind; if it does not, the agent child is killed.
//   - A failed turn is visible to the app: the `error` frame (with the
//     retry card target) plus `turn-completed` failed — emitted only when
//     the turn did not already report its own error, or the app shows two
//     retry cards for one failed turn.
//
// The package is the producer the Team API queue routes will use
// (`agent-thread-queue-v1` list/reorder, `agent-active-queues-v1` list,
// `agent-queue-task-v1` from-queued-message); the wiring into the
// dispatcher is the coordinator's job at merge time. The turn executor
// (ACP) is injected through the Runner interface, so this package never
// imports the ACP client.
package queue
