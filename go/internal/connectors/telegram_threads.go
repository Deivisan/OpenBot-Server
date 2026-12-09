// Per-chat threads for the Telegram transport: every chat (and
// forum topic) talks on its own agent thread, mirroring the Bun
// MessagingThreads.receive (messaging-threads.ts) over
// MessagingStore.ensureLink (messaging-store.ts). The link key is
// (connection, channel, thread key); the thread itself is a normal
// projection_threads row, not a task registry row.
package connectors

import (
	"context"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// MessagingThreads is the threads store the Telegram transport
// resolves per-chat threads against (Bun MessagingStore.ensureLink
// + linkByKey + touch). The daemon wires it to the teamapi
// SQLStore; nil means the transport falls back to the legacy
// single-thread behavior (every message on the agent's first task
// thread via TurnRunner).
type MessagingThreads interface {
	EnsureMessagingLink(ctx context.Context, input teamapi.MessagingLinkInput) (teamapi.MessagingLink, error)
	// TouchMessagingLink advances a link's history cursor (Bun
	// MessagingStore.touch(linkId, historyCursor)): the turn
	// that started covers every message up to the cursor.
	TouchMessagingLink(ctx context.Context, linkID, historyCursor string) error
	// TurnMessages returns the messages of one turn on a thread,
	// oldest first (Bun MessagingThreads.#turnMessages: the
	// conversation messages filtered by turnId). The caller takes
	// the assistant rows and resolves their attachments.
	TurnMessages(ctx context.Context, threadID, turnID string) ([]teamapi.MessageRow, error)
}

// telegramLinkTitle computes the thread title for a fresh link
// (Bun MessagingService.#receive: direct chats take the author
// name; group chats take "<place> · <first 80 chars of the
// message>", falling back to the author name when the message is
// empty). The title is capped at MESSAGING_LIMITS.name (256,
// packages/contracts/src/ipc-messaging.ts). Both slices count
// UTF-16 units, like the JS .slice the Bun code uses.
func (r *Registry) telegramLinkTitle(conn *MessagingConnection, msg *telegramInboundMessage) string {
	var title string
	if msg.isDirect {
		title = msg.authorName
	} else {
		place := conn.WorkspaceName
		snippet := truncateUTF16(strings.TrimSpace(msg.text), 80)
		if place != "" && snippet != "" {
			title = place + " · " + snippet
		} else if place != "" {
			title = place
		} else {
			title = msg.authorName
		}
	}
	if title == "" {
		title = msg.authorName
	}
	return truncateUTF16(title, 256)
}

// truncateUTF16 cuts s to at most max UTF-16 code units (the unit
// JS .length and .slice count), never splitting a surrogate pair.
func truncateUTF16(s string, max int) string {
	if utf16Len(s) <= max {
		return s
	}
	units := 0
	for i, r := range s {
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if units+w > max {
			return s[:i]
		}
		units += w
	}
	return s
}

// telegramThreadFor resolves the agent thread an inbound Telegram
// message runs on, and the link behind it (Bun
// MessagingThreads.receive → ensureLink). It returns ("", nil)
// when the store or the per-thread runner is not wired, or the
// lookup fails — the caller falls back to the legacy first-task-
// thread runner. A lookup failure only warns: the message still
// gets answered on the old thread instead of being dropped.
func (r *Registry) telegramThreadFor(ctx context.Context, conn *MessagingConnection, agentID string, msg *telegramInboundMessage) (string, *teamapi.MessagingLink) {
	if r.MessagingThreads == nil || r.TurnRunnerToThread == nil {
		return "", nil
	}
	link, err := r.MessagingThreads.EnsureMessagingLink(ctx, teamapi.MessagingLinkInput{
		ConnectionID:      messagingConnectionID(PlatformTelegram, conn.WorkspaceID),
		AgentID:           agentID,
		PlatformChannelID: conn.WorkspaceID,
		ThreadKey:         msg.threadKey,
		IsDirect:          msg.isDirect,
		Title:             r.telegramLinkTitle(conn, msg),
	})
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram link for chat=%s failed, using the first task thread: %v", conn.WorkspaceID, err)
		}
		return "", nil
	}
	return link.ThreadID, &link
}
