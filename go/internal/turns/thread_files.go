package turns

import (
	"context"
	"encoding/json"
	"io"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Thread-files driver (agent-thread-files-v1, fork pin 0850):
// POST /v1/agent-threads/start-with-files and /send-with-files, the
// task-level counterparts of the current-thread SendMessageWithFiles.
// Bun route-agent-threads.ts routeAgentThreadFiles answers the same
// startTask/sendMessage the plain task routes call, with the drafts
// resolved inside the driver; this file is that driver half for Go.
//
// The seam is teamapi.ThreadFilesDriver (teamapi/thread_extensions.go);
// the handlers there already decode the body (text trimmed, empty only
// with drafts, at most MaxAttachmentDrafts draft ids, clientMessageId
// optional) and answer 200/202, so these methods only need the driver
// semantics:
//
//   - draft resolution per task: drafts resolve through the same
//     resolveDrafts the messages route uses (unknown id 404
//     attachment_not_found, tampered file 400 hash_mismatch, no file
//     store 400 unsupported) BEFORE any task, turn, message or queue
//     entry is created, so a bad draft leaves no side effect behind.
//   - queued send with drafts: a busy agent enqueues an entry that
//     carries the resolved draft ids and summaries (queue.Entry
//     already persists both in the mirror); the drain worker's
//     RunTurn re-resolves the drafts at replay time, exactly like a
//     queue/update edit.
//   - replyToMessageId persistence: SendTaskReply (the
//     agent-thread-replies-v1 seam) additionally carries the reply
//     target onto the user message and onto the queued entry. The
//     store has no reply-aware insert yet, so the idle path goes
//     through the narrow threadFilesReplyStore seam below and refuses
//     honestly (400 unsupported) until the coordinator lands the
//     store method; see the seam doc. The queued entry already
//     persists ReplyToMessageID in the mirror, but replaying it onto
//     the user message still needs the RunOptions/beginTurn/RunTurn
//     lines listed there, so agent-thread-replies-v1 must stay
//     unannounced (no WithThreadReplies call) until they land.
//
// Everything here is additive: the methods mirror StartTaskWithOptions
// and SendTask (same locking, wait and receipt shapes) instead of
// editing them, because those paths validate non-empty text before
// attachments are consulted and cannot carry drafts or a reply target
// on the queued entry. The one behavioural addition over them is
// allowing empty text when drafts are present, validated with
// validateTurnText(text, len(draftIDs) > 0) like SendMessageWithFiles.

// Compile-time seam checks: Driver is the turns-lane producer behind
// teamapi.WithThreadFiles / WithThreadReplies.
var (
	_ teamapi.ThreadFilesDriver = (*Driver)(nil)
	_ teamapi.ThreadReplyDriver = (*Driver)(nil)
)

// errThreadFilesReplyUnsupported is the honest refusal SendTaskReply
// answers while the store cannot persist replyToMessageId on the user
// message: announcing agent-thread-replies-v1 on a driver that drops
// the reference would advertise a button that fails (the same rule the
// threads lane applied to the seam itself).
var errThreadFilesReplyUnsupported = &teamapi.Error{
	Code:    "unsupported",
	Message: "reply persistence unavailable",
	Status:  400,
}

// threadFilesReplyStore is the narrow store seam SendTaskReply needs:
// InsertMessageWithAttachments plus the reply target in the persisted
// message JSON (`replyToMessageId`, the key pages.go already reads).
// *teamapi.SQLStore does not implement it yet; the coordinator change
// is one added method there (delegate of InsertMessageWithAttachments
// with the extra key, mirroring how attachments were added) plus, for
// the queued replay, passing entry.ReplyToMessageID through RunOptions
// in beginTurn/RunTurn. Until then this seam is what keeps the reply
// path honest: present -> persist, absent -> refuse before any side
// effect. Defining the seam here (consumer side) lets the driver pick
// it up by type assertion the moment the store grows the method, with
// no TurnStore interface change required for the idle path.
type threadFilesReplyStore interface {
	InsertMessageWithAttachmentsAndReplyTo(ctx context.Context, threadID, messageID, turnID, author, status, itemType, text string, attachments []map[string]any, replyToMessageID string) error
}

// resolveThreadFilesDrafts resolves drafts only when the request
// actually carries ids: resolveDrafts answers ErrAttachmentsUnavailable
// whenever no file store is wired, even for an empty list, and a
// text-only start/send-with-files (empty drafts) must behave exactly
// like the plain task routes on a host without a file store.
func (d *Driver) resolveThreadFilesDrafts(draftIDs []string) ([]Attachment, error) {
	if len(draftIDs) == 0 {
		return nil, nil
	}
	return d.resolveDrafts(draftIDs)
}

// StartTaskWithFiles starts a task whose opening message carries the
// resolved drafts (empty text allowed when drafts are present) and
// answers the new task, re-read after the first turn like StartTask: a
// failed turn still leaves a created, idle task. Unknown agent is
// ErrAgentNotFound (checked before draft resolution, the Bun route
// order: requireListedAgent runs before startTask resolves drafts); an
// unknown draft is ErrAttachmentNotFound and a tampered file is
// ErrAttachmentHashMismatch, both before any task exists; no file
// store with drafts is ErrAttachmentsUnavailable; a busy agent is
// ErrTurnBusy and creates no task (the Go one-turn-per-agent slot,
// StartTask parity — the queue owns the line, a start never enqueues).
// clientMessageID is dropped on the idle path exactly like
// StartTaskWithOptions: the receipt id is the turn id and the client
// id rides no row.
func (d *Driver) StartTaskWithFiles(ctx context.Context, agentID, text string, draftIDs []string, clientMessageID string) (teamapi.Task, error) {
	text, err := validateTurnText(text, len(draftIDs) > 0)
	if err != nil {
		return teamapi.Task{}, err
	}
	if _, found, err := d.store.Agent(ctx, agentID); err != nil {
		return teamapi.Task{}, err
	} else if !found {
		return teamapi.Task{}, ErrAgentNotFound
	}
	atts, err := d.resolveThreadFilesDrafts(draftIDs)
	if err != nil {
		return teamapi.Task{}, err
	}
	mu := d.TurnLock(agentID)
	if !mu.TryLock() {
		return teamapi.Task{}, ErrTurnBusy
	}
	title := taskTitle(text)
	if title == "" && len(atts) > 0 {
		// Attachments-only opening: name the task after its first
		// file instead of leaving an empty title row.
		title = atts[0].Name
	}
	taskID, threadID, err := d.store.CreateTask(ctx, agentID, title)
	if err != nil {
		mu.Unlock()
		return teamapi.Task{}, err
	}
	turnID, err := d.beginTurn(ctx, agentID, threadID, text, RunOptions{Attachments: atts}, mu)
	if err != nil {
		// The task exists; only the turn failed to start. Release the
		// slot: beginTurn did not start a goroutine to release it
		// (StartTaskWithOptions parity).
		mu.Unlock()
		d.log("turns: start task %s with files: turn did not start: %v", taskID, err)
		return d.loadTask(ctx, agentID, taskID, threadID), nil
	}
	_ = clientMessageID // see doc: the turn id is the receipt id
	if _, err := d.Wait(ctx, agentID, turnID); err != nil {
		d.log("turns: start task with files %s: waiter gave up: %v", taskID, err)
	}
	return d.loadTask(ctx, agentID, taskID, threadID), nil
}

// SendTaskWithFiles sends one message with drafts to a task: idle runs
// the turn now (the user message persists the attachment summaries and
// the prompt rides the resolved files), busy enqueues the message with
// the drafts attached and answers the queued receipt. The receipt is
// the contract `{messageId, deliveries:[{id, recipientAgentId, status,
// position}]}` SendTask answers. Unknown agent is ErrAgentNotFound,
// unknown task is ErrTaskNotFound, and draft resolution runs before
// the thread is repointed or anything enqueues, so a bad draft leaves
// the task untouched (404 attachment_not_found / 400 hash_mismatch /
// 400 unsupported when no file store is wired).
func (d *Driver) SendTaskWithFiles(ctx context.Context, agentID, taskID, text string, draftIDs []string, clientMessageID string) (map[string]any, error) {
	return d.sendTaskThreadFiles(ctx, agentID, taskID, text, draftIDs, "", clientMessageID, false)
}

// SendTaskReply sends one message to a task carrying
// replyToMessageId: the thread-files send plus the reply reference,
// persisted on the user message on the idle path and carried on the
// queued entry (durable in the queue mirror) on the busy path. It is
// the agent-thread-replies-v1 seam (teamapi.ThreadReplyDriver).
//
// While the store lacks threadFilesReplyStore this refuses with
// errThreadFilesReplyUnsupported before resolving drafts, repointing
// the thread or starting anything, so a caller that wires
// WithThreadReplies early gets an honest 400 instead of a silently
// dropped reference. That refusal is NOT the queued-replay story: with
// the seam present the queued entry carries the reference durably, but
// RunTurn still needs the coordinator line that forwards
// entry.ReplyToMessageID into the turn (see threadFilesReplyStore) —
// until it lands, replies stay unannounced.
func (d *Driver) SendTaskReply(ctx context.Context, agentID, taskID, text string, draftIDs []string, replyToMessageID, clientMessageID string) (map[string]any, error) {
	return d.sendTaskThreadFiles(ctx, agentID, taskID, text, draftIDs, replyToMessageID, clientMessageID, true)
}

// sendTaskThreadFiles is the shared SendTaskWithFiles/SendTaskReply
// body: SendTask's order (agent, task thread, repoint, turn slot) with
// draft resolution inserted before the repoint and the reply target
// threaded into both the idle begin and the queued entry. reply=true
// selects the reply-aware begin (and its seam refusal); the files send
// never needs the seam.
func (d *Driver) sendTaskThreadFiles(ctx context.Context, agentID, taskID, text string, draftIDs []string, replyToMessageID, clientMessageID string, reply bool) (map[string]any, error) {
	text, err := validateTurnText(text, len(draftIDs) > 0)
	if err != nil {
		return nil, err
	}
	if _, found, err := d.store.Agent(ctx, agentID); err != nil {
		return nil, err
	} else if !found {
		return nil, ErrAgentNotFound
	}
	threadID, err := d.store.ResolveTaskThread(ctx, agentID, taskID)
	if err != nil {
		return nil, ErrTaskNotFound
	}
	if reply {
		if _, ok := d.store.(threadFilesReplyStore); !ok {
			return nil, errThreadFilesReplyUnsupported
		}
	}
	atts, err := d.resolveThreadFilesDrafts(draftIDs)
	if err != nil {
		return nil, err
	}
	if err := d.store.RepointAgentThread(ctx, agentID, threadID); err != nil {
		return nil, err
	}
	mu := d.TurnLock(agentID)
	if !mu.TryLock() {
		return d.enqueueThreadFilesSend(ctx, agentID, threadID, text, atts, replyToMessageID, clientMessageID)
	}
	opts := RunOptions{Attachments: atts}
	var turnID string
	if reply {
		turnID, err = d.beginThreadFilesReplyTurn(ctx, agentID, threadID, text, opts, mu, replyToMessageID)
	} else {
		turnID, err = d.beginTurn(ctx, agentID, threadID, text, opts, mu)
	}
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	deliveryID := d.turnDeliveryID(turnID)
	position, registered := d.registerIdleDelivery(ctx, agentID, threadID, turnID, deliveryID, text)
	result, err := d.Wait(ctx, agentID, turnID)
	d.finishIdleDelivery(ctx, agentID, deliveryID, registered)
	if err != nil {
		return nil, err
	}
	return idleSendReceipt(agentID, turnID, deliveryID, result.Status, position), nil
}

// enqueueThreadFilesSend queues one thread-files message when the
// agent is busy: enqueueSend's shape (fresh delivery id, the client id
// becomes the message id when valid, the entry carries the task's
// thread id, one queue-changed, the drain wakes) plus the resolved
// drafts. The entry stores both faces of the drafts: AttachmentDraftIDs
// (the ids RunTurn re-resolves at replay, deduped in request order by
// resolveDrafts) and Attachments (the summaries the queue snapshot
// shows), and ReplyToMessageID when the send is a reply. The mirror
// persists all three columns, so a restart replays the same files; the
// replay body repeats them for the worker's text/timeout fallbacks.
// No queue runtime attached is ErrQueueUnavailable, like enqueueSend.
func (d *Driver) enqueueThreadFilesSend(ctx context.Context, agentID, threadID, text string, atts []Attachment, replyToMessageID, clientMessageID string) (map[string]any, error) {
	d.queueMu.Lock()
	rt := d.queueRT
	d.queueMu.Unlock()
	if rt == nil {
		return nil, ErrQueueUnavailable
	}
	messageID := clientMessageID
	if messageID == "" {
		messageID = newUUID()
	}
	draftIDs := make([]string, 0, len(atts))
	summaries := make([]json.RawMessage, 0, len(atts))
	for _, a := range atts {
		draftIDs = append(draftIDs, a.ID)
		raw, err := json.Marshal(a.Summary)
		if err != nil {
			return nil, err
		}
		summaries = append(summaries, raw)
	}
	bodyMap := map[string]any{"text": text}
	if len(draftIDs) > 0 {
		bodyMap["attachmentDraftIds"] = draftIDs
	}
	if replyToMessageID != "" {
		bodyMap["replyToMessageId"] = replyToMessageID
	}
	if clientMessageID != "" {
		bodyMap["clientMessageId"] = clientMessageID
	}
	body, err := json.Marshal(bodyMap)
	if err != nil {
		return nil, err
	}
	entry := queue.NewEntry(newUUID(), messageID, text, body)
	entry.ThreadID = threadID
	entry.AttachmentDraftIDs = draftIDs
	entry.Attachments = summaries
	if clientMessageID != "" {
		entry.ClientMessageID = &clientMessageID
	}
	if replyToMessageID != "" {
		entry.ReplyToMessageID = &replyToMessageID
	}
	position := rt.Enqueue(ctx, agentID, entry)
	d.emitQueueChanged(ctx, agentID)
	d.EnsureQueueWorker(ctx, agentID)
	return map[string]any{
		"messageId": entry.MessageID,
		"deliveries": []any{map[string]any{
			"id": entry.ID, "recipientAgentId": agentID,
			"status": "queued", "position": position,
		}},
	}, nil
}

// beginThreadFilesReplyTurn is beginTurn with the reply-aware user
// message insert: identical bookkeeping (driver-lifetime turn context,
// previous finished record pruning, best-effort persist logged not
// fatal, goroutine owns the slot release) except the user message goes
// through threadFilesReplyStore so replyToMessageId lands in the
// persisted message JSON. It exists as a copy because beginTurn cannot
// be parameterised without editing turns.go; the coordinator change
// that retires this copy is RunOptions.ReplyToMessageID consulted in
// beginTurn (then SendTaskReply's idle path is just beginTurn again).
// The seam check runs before any record, context or goroutine exists,
// so a refusal leaves the agent untouched and releases nothing (the
// caller still holds and must unlock the slot — sendTaskThreadFiles
// does, on any begin error).
func (d *Driver) beginThreadFilesReplyTurn(ctx context.Context, agentID, threadID, text string, opts RunOptions, mu sync.Locker, replyToMessageID string) (string, error) {
	seam, ok := d.store.(threadFilesReplyStore)
	if !ok {
		return "", errThreadFilesReplyUnsupported
	}
	turnID := newUUID()
	turnCtx, cancel := context.WithTimeout(d.ctx, promptTimeout(opts))
	client := d.newClient()
	client.Stderr = io.Discard
	if caps := d.clientCapsSnapshot(); len(caps) > 0 {
		client.NoteClientCapabilities(caps)
	}
	if revoke := d.ApplyUiBlockFinalIdentity(client, agentID, threadID, turnID); revoke != nil {
		turnCancel := cancel
		cancel = func() { turnCancel(); revoke() }
	}
	origin := opts.Origin
	if origin == "" {
		origin = OriginUser
	}
	rec := &turnRecord{
		id:          turnID,
		agentID:     agentID,
		threadID:    threadID,
		deliveryID:  newUUID(),
		quiet:       opts.Quiet,
		routine:     opts.Routine,
		origin:      origin,
		answersUser: opts.AnswersUser,
		attachments: opts.Attachments,
		cancel:      cancel,
		client:      client,
		done:        make(chan struct{}),
	}
	d.mu.Lock()
	if prevID, ok := d.byAgent[agentID]; ok {
		if prev, ok := d.turns[prevID]; ok {
			select {
			case <-prev.done:
				delete(d.turns, prevID)
			default:
			}
		}
	}
	d.turns[turnID] = rec
	d.byAgent[agentID] = turnID
	d.mu.Unlock()
	summaries := make([]map[string]any, 0, len(opts.Attachments))
	for _, a := range opts.Attachments {
		summaries = append(summaries, a.Summary)
	}
	if err := seam.InsertMessageWithAttachmentsAndReplyTo(ctx, threadID, turnID, turnID, "user", "completed", "", text, summaries, replyToMessageID); err != nil {
		d.log("turns: insert reply user message agent=%s turn=%s: %v", agentID, turnID, err)
	} else {
		d.notifySyncMessageAppended(agentID)
	}
	go d.runTurn(turnCtx, rec, text, opts, mu)
	return turnID, nil
}
