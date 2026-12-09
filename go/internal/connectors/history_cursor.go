// The persisted history cursor (Bun MessagingStore.touch,
// messaging-store.ts:380, and MessagingThreads.prepare,
// messaging-threads.ts:736-737): a link's history_cursor is the
// platform message id of the last message whose turn started.
// The next history fetch passes it as afterId, so the messages it
// covers — their files and their context lines — are never
// fetched again, and a host restart never re-gives their files.
// The cursor advances to the current message id when its turn
// starts, even when the history fetch never returned an earlier
// file: a file history() never returned is skipped forever, not
// retried on the next turn (Bun never retries those either).
package connectors

import (
	"context"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// messagingHistoryCursor returns the stored cursor of a link, or
// "" when the link has none (a fresh link, or a link the Bun host
// never wrote a cursor for): no lower bound on the history fetch.
func messagingHistoryCursor(link *teamapi.MessagingLink) string {
	if link == nil || link.HistoryCursor == nil {
		return ""
	}
	return *link.HistoryCursor
}

// advanceMessagingCursor persists the link history cursor after a
// turn started (Bun MessagingThreads.prepare → store.touch). An
// empty cursor advances nothing, like Bun's `if (prompt.cursor)`
// guard. A failed write only warns: the in-memory given set
// (Telegram) / given set (Discord) still guards this process.
func (r *Registry) advanceMessagingCursor(ctx context.Context, link *teamapi.MessagingLink, cursor string) {
	if r.MessagingThreads == nil || link == nil || link.LinkID == "" || cursor == "" {
		return
	}
	if err := r.MessagingThreads.TouchMessagingLink(ctx, link.LinkID, cursor); err != nil && r.Logf != nil {
		r.Logf("connectors: messaging history cursor for link=%s failed: %v", link.LinkID, err)
	}
}
