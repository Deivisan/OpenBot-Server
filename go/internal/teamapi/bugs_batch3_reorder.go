package teamapi

import "net/http"

// ErrQueueOrderStale marks a thread-queue reorder refused because the
// requested delivery ids do not match the live lane (issue #34). The
// status and message are the Bun route's (`route-agent-thread-queue.ts`
// answers 409 with the `error.backend.queueOrderStale` source text for
// exactly this refusal).
var ErrQueueOrderStale = &Error{Code: "conflict", Message: "Queue order is stale. Refresh the queue and try again.", Status: http.StatusConflict}
