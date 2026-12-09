package queue

import (
	"encoding/json"
	"time"
)

// Entry statuses. A reloaded entry is always StatusQueued: the worker
// that owned a running entry did not survive the restart.
const (
	StatusQueued  = "queued"
	StatusRunning = "running"
)

// Entry is one queued user message awaiting (or undergoing) its turn.
// It mirrors the Rust QueuedMessage
// (`crates/openbot-queue/src/queue.rs`): the delivery id is what queue
// mutations address, MessageID is the id the 202 receipt carried, and
// Body is the original POST body the worker replays through the normal
// turn path so persistence/streaming stay identical.
//
// Only the delivery fields are persisted by the mirror — never the
// request body wholesale, a credential or an attachment path. The
// worker's replay body is rebuilt from Text, AttachmentDraftIDs,
// ReplyToMessageID and ClientMessageID when a row is read back, so a
// reloaded entry loses any other body field it carried (notably a custom
// per-turn timeout, which then falls back to the default).
type Entry struct {
	// ID is the delivery id (the id queue mutations address).
	ID string
	// MessageID is the user message id returned in the 202 receipt.
	MessageID string
	// ClientMessageID is the client-supplied id, when the app sent one.
	ClientMessageID *string
	Text            string
	// Attachments are the attachment summaries (AttachmentSummary wire
	// objects).
	Attachments []json.RawMessage
	// AttachmentDraftIDs are the draft ids the worker resolves again
	// at turn time.
	AttachmentDraftIDs []string
	ReplyToMessageID   *string
	Status             string // StatusQueued or StatusRunning
	// Editing marks an entry held by an open queue/edit session, with
	// the session id in EditID.
	Editing bool
	EditID  *string
	// EditStartedAt is when the current edit hold started (Bun
	// QUEUE_EDIT_HOLD_MS: the hold expires 10 minutes after begin).
	// Zero when no session is open; the mirror never persists it — a
	// reloaded entry has no edit session.
	EditStartedAt time.Time
	TurnID        *string
	CreatedAt     string
	// ThreadID is the task thread the entry was sent to (Bun
	// queuedTaskMessages: each queued delivery belongs to its task).
	// Set by the enqueuer (turns.enqueueSend); "" means the entry was
	// recorded before the link existed and it belongs to no task, so a
	// per-task cancel never touches it. The worker runs the entry on
	// this thread, falling back to the agent's current thread when
	// empty.
	ThreadID string
	// Body is the original POST body, replayed by the worker.
	Body json.RawMessage
}

// NewEntry builds an entry for enqueueing. Body defaults to the minimal
// replay body (`{"text": ...}`); the caller should overwrite it with
// the full original request body when it carries more than text (for
// example a per-turn timeout), because QueuedTurnTimeout reads it.
func NewEntry(deliveryID, messageID, text string, body json.RawMessage) Entry {
	if len(body) == 0 {
		body = rebuildBody(text, nil, nil, nil)
	}
	return Entry{
		ID:                 deliveryID,
		MessageID:          messageID,
		Text:               text,
		Attachments:        []json.RawMessage{},
		AttachmentDraftIDs: []string{},
		Status:             StatusQueued,
		CreatedAt:          nowRFC3339Millis(),
		Body:               body,
	}
}

// Sender is the `sender` object of a delivery: always a user.
type Sender struct {
	Kind string `json:"kind"`
}

// Delivery is one `QueueDelivery` wire object. Position is 1-based for
// queued entries and null while running; Error is always null on the
// wire (a failed turn reports through the failure frames, not the
// delivery); Editing and ClientMessageID are only present when set.
type Delivery struct {
	ID               string            `json:"id"`
	MessageID        string            `json:"messageId"`
	RecipientAgentID string            `json:"recipientAgentId"`
	RecipientBotID   string            `json:"recipientBotId"`
	Sender           Sender            `json:"sender"`
	Text             string            `json:"text"`
	Attachments      []json.RawMessage `json:"attachments"`
	ReplyToMessageID *string           `json:"replyToMessageId"`
	Status           string            `json:"status"`
	Position         *int              `json:"position"`
	TurnID           *string           `json:"turnId"`
	Error            any               `json:"error"`
	CreatedAt        string            `json:"createdAt"`
	Editing          bool              `json:"editing,omitempty"`
	ClientMessageID  *string           `json:"clientMessageId,omitempty"`
}

// Snapshot is one `QueueSnapshot` wire object for an agent's entries,
// in queue order. Hold carries the provider-restart hold when one is
// set (see SnapshotWithHold); it is absent otherwise.
type Snapshot struct {
	AgentID    string     `json:"agentId"`
	BotID      string     `json:"botId"`
	Deliveries []Delivery `json:"deliveries"`
	Hold       any        `json:"hold,omitempty"`
}

// deliveryValue renders one entry as a QueueDelivery. Positions number
// the waiting line only: the running entry has no position and does not
// consume a slot (the Bun mailbox-store does the same).
func deliveryValue(agentID string, e Entry, position *int) Delivery {
	atts := e.Attachments
	if atts == nil {
		atts = []json.RawMessage{}
	}
	return Delivery{
		ID:               e.ID,
		MessageID:        e.MessageID,
		RecipientAgentID: agentID,
		RecipientBotID:   agentID,
		Sender:           Sender{Kind: "user"},
		Text:             e.Text,
		Attachments:      atts,
		ReplyToMessageID: e.ReplyToMessageID,
		Status:           e.Status,
		Position:         position,
		TurnID:           e.TurnID,
		Error:            nil,
		CreatedAt:        e.CreatedAt,
		Editing:          e.Editing,
		ClientMessageID:  e.ClientMessageID,
	}
}

// snapshotValue renders entries as a QueueSnapshot, in queue order.
func snapshotValue(agentID string, entries []Entry) Snapshot {
	position := 0
	deliveries := make([]Delivery, 0, len(entries))
	for _, e := range entries {
		var slot *int
		if e.Status != StatusRunning {
			position++
			p := position
			slot = &p
		}
		deliveries = append(deliveries, deliveryValue(agentID, e, slot))
	}
	return Snapshot{AgentID: agentID, BotID: agentID, Deliveries: deliveries}
}

// rebuildBody rebuilds the worker's replay body from the persisted
// delivery fields. Only these fields survive a restart.
func rebuildBody(text string, draftIDs []string, replyTo, client *string) json.RawMessage {
	body := map[string]any{"text": text}
	if len(draftIDs) > 0 {
		body["attachmentDraftIds"] = draftIDs
	}
	if replyTo != nil {
		body["replyToMessageId"] = *replyTo
	}
	if client != nil {
		body["clientMessageId"] = *client
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return json.RawMessage(`{"text":""}`)
	}
	return raw
}

// nowRFC3339Millis returns the current time as RFC3339 with
// milliseconds, the timestamp format the wire uses.
func nowRFC3339Millis() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00")
}
