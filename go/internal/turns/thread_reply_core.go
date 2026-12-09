package turns

import (
	"context"
	"encoding/json"

	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Thread-reply core plumbing (agent-thread-replies-v1 unlock): the
// store seam and the two helpers the turns.go coordinator lines call.
//
//   - threadReplyCoreStore is the narrow reply-aware insert seam. It
//     duplicates threadFilesReplyStore (thread_files.go) on purpose:
//     if the coordinator retires the beginThreadFilesReplyTurn copy
//     and its seam type, the queued-replay path below keeps compiling.
//     *teamapi.SQLStore implements it (teamapi/thread_reply_core.go).
//   - persistThreadReplyCoreUserMessage is beginTurn's user-message
//     persist with the reply target: the coordinator branch in
//     beginTurn calls it when opts.ReplyToMessageID is set, so the
//     branch stays two lines in the shared turns.go.
//   - threadReplyCoreEntryReplyTo extracts the reply target a queued
//     entry carries (the persisted column first, the replay body as
//     fallback), so the coordinator's RunTurn line stays one line.
//
// Both helpers take the reply target as an explicit string (never
// opts.ReplyToMessageID), so this file compiles before and after the
// coordinator adds the RunOptions field.

// Compile-time check: the production store satisfies the seam.
var _ threadReplyCoreStore = (*teamapi.SQLStore)(nil)

// threadReplyCoreStore is the store seam the reply path needs:
// InsertMessageWithAttachments plus the reply target persisted as
// `replyToMessageId` in the message JSON (the key pages.go reads).
type threadReplyCoreStore interface {
	InsertMessageWithAttachmentsAndReplyTo(ctx context.Context, threadID, messageID, turnID, author, status, itemType, text string, attachments []map[string]any, replyToMessageID string) error
}

// threadReplyCoreEntryReplyTo returns the reply target a queued entry
// carries for replay onto its user message: ReplyToMessageID (the
// mirror-persisted column) when set, else the replay body's
// replyToMessageId (entries recorded before the column existed ride
// only the body the enqueuer built), else "". A body that is not a
// JSON object or whose replyToMessageId is not a string reads as "".
func (d *Driver) threadReplyCoreEntryReplyTo(entry queue.Entry) string {
	if entry.ReplyToMessageID != nil && *entry.ReplyToMessageID != "" {
		return *entry.ReplyToMessageID
	}
	if len(entry.Body) == 0 {
		return ""
	}
	var body map[string]any
	if err := json.Unmarshal(entry.Body, &body); err != nil {
		return ""
	}
	replyTo, _ := body["replyToMessageId"].(string)
	return replyTo
}

// persistThreadReplyCoreUserMessage persists one reply turn's user
// message (message id == turn id, the beginTurn shape) through the
// reply-aware insert so replyToMessageId lands in the persisted JSON,
// attachments included. Best effort like beginTurn: a persist failure
// is logged, never blocks the turn. A store without the seam falls
// back to the plain insert (text and attachments survive) and logs
// the dropped reference, so the loss is observable instead of silent;
// the production *teamapi.SQLStore always has the seam.
func (d *Driver) persistThreadReplyCoreUserMessage(ctx context.Context, agentID, threadID, turnID, text string, atts []Attachment, replyToMessageID string) {
	summaries := make([]map[string]any, 0, len(atts))
	for _, a := range atts {
		summaries = append(summaries, a.Summary)
	}
	if seam, ok := d.store.(threadReplyCoreStore); ok {
		if err := seam.InsertMessageWithAttachmentsAndReplyTo(ctx, threadID, turnID, turnID, "user", "completed", "", text, summaries, replyToMessageID); err != nil {
			d.log("turns: insert user message agent=%s turn=%s: %v", agentID, turnID, err)
		} else {
			d.notifySyncMessageAppended(agentID)
		}
		return
	}
	if len(summaries) > 0 {
		if err := d.store.InsertMessageWithAttachments(ctx, threadID, turnID, turnID, "user", "completed", "", text, summaries); err != nil {
			d.log("turns: insert user message agent=%s turn=%s: %v", agentID, turnID, err)
		} else {
			d.notifySyncMessageAppended(agentID)
		}
	} else if err := d.store.InsertMessage(ctx, threadID, turnID, turnID, "user", "completed", "", text); err != nil {
		d.log("turns: insert user message agent=%s turn=%s: %v", agentID, turnID, err)
	} else {
		d.notifySyncMessageAppended(agentID)
	}
	if replyToMessageID != "" {
		d.log("turns: insert user message agent=%s turn=%s: replyToMessageId %q dropped (store has no reply-aware insert)", agentID, turnID, replyToMessageID)
	}
}
