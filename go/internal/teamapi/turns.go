package teamapi

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// Turn text and timeout bounds: the contract string(100_000) bound in
// UTF-16 units, the default prompt timeout the routes wait for (240s,
// harness parity) and the cap for a caller-supplied timeout (600s, the queue per-turn cap).
const (
	maxTurnTextLength  = 100_000
	defaultTurnTimeout = 240 * time.Second
	maxTurnTimeout     = 600 * time.Second
	// MaxAttachmentDrafts is the most draft ids one /messages call
	// carries (the contract list(identifier, 10) bound in
	// agent-thread-replies-v1).
	MaxAttachmentDrafts = 10
)

// TurnDriver is the turn driver the router calls: task start/send/stop,
// the chat message route, interrupt, and the queue routes. The
// implementation lives in internal/turns; the driver imports this
// package for the store and the error values, so the interface lives
// here and the driver satisfies it without a cycle.
type TurnDriver interface {
	StartTask(ctx context.Context, agentID, text, clientMessageID string) (Task, error)
	SendTask(ctx context.Context, agentID, taskID, text, clientMessageID string) (map[string]any, error)
	StopTask(ctx context.Context, agentID, taskID string) error
	CloseTask(ctx context.Context, agentID, taskID string) error
	SendMessage(ctx context.Context, agentID, text string, timeout time.Duration) (turnID, status, reply string, err error)
	// SendMessageWithFiles is SendMessage with attachment drafts: the
	// driver resolves them (404 attachment_not_found, 400
	// hash_mismatch), persists them on the user message and rides
	// them in the prompt as local file paths.
	SendMessageWithFiles(ctx context.Context, agentID, text string, draftIDs []string, timeout time.Duration) (turnID, status, reply string, err error)
	Interrupt(agentID string) bool
	QueueList(ctx context.Context, agentID string) (any, error)
	QueueReorder(ctx context.Context, agentID, taskID string, deliveryIDs []string) error
	// QueueUpdate rewrites one queued delivery's text and attachments
	// (keepAttachmentIds + attachmentDraftIds). An unknown or
	// no-longer-queued delivery is 404 delivery_not_found; a bad draft
	// is 404 attachment_not_found / 400 hash_mismatch; a missing file
	// store is 400 unsupported.
	QueueUpdate(ctx context.Context, agentID, deliveryID, text string, keep, drafts []string) error
	// QueueEdit applies one queue/edit action (begin/cancel/
	// retain-attachments/save, queue-edit-v1.ts) and returns the fresh
	// queue snapshot. The driver owns the session rules: unknown or
	// no-longer-queued delivery is 404 delivery_not_found, a session
	// held by another edit id or a stale one is 409 conflict (with the
	// "Queue edit rejected: " prefix the app matches), a bad draft is
	// 404 attachment_not_found / 400 hash_mismatch.
	QueueEdit(ctx context.Context, agentID string, req QueueEditRequest) (any, error)
	ActiveQueues(ctx context.Context, agentIDs []string) (any, error)
	PromoteQueued(ctx context.Context, agentID, deliveryID string) (Task, error)
}

// QueueEditCapability is the capability that owns POST
// /v1/agents/{id}/queue/edit (queue-edit-v1.ts in the pinned fork).
const QueueEditCapability = "queue-edit-v1"

// QueueEditAction is one queue/edit action (QueueEditRequest.Action).
type QueueEditAction string

const (
	// QueueEditBegin opens an edit session and holds the delivery.
	QueueEditBegin QueueEditAction = "begin"
	// QueueEditCancel closes an open session without saving.
	QueueEditCancel QueueEditAction = "cancel"
	// QueueEditRetain claims attachment drafts for an open session.
	QueueEditRetain QueueEditAction = "retain-attachments"
	// QueueEditSave applies text/attachments and closes the session.
	QueueEditSave QueueEditAction = "save"
)

// QueueEditRequest is one decoded POST /v1/agents/{id}/queue/edit
// body (decodeQueueEditRequest in queue-edit-v1.ts). Text and the
// attachment lists are only meaningful for save; drafts only for
// retain-attachments and save.
type QueueEditRequest struct {
	Action             QueueEditAction
	DeliveryID         string
	EditID             string
	Text               string
	KeepAttachmentIDs  []string
	AttachmentDraftIDs []string
}

// WithTurnDriver attaches the turn driver to the task, queue and
// messages routes and announces the four capabilities they own. Call
// it once at startup, after NewRouter, with the live driver. Until it
// is called the routes answer an honest 400 and the capabilities stay
// unannounced. The messages/interrupt routes announce nothing: they
// are host-defined REF routes (the e2e harness serves them), with no
// capability in the pinned contracts.
func (r *Router) WithTurnDriver(d TurnDriver) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.routes {
		switch r.routes[i].Pattern {
		case "/v1/agent-tasks/start":
			r.routes[i].Handler = startTask(d)
		case "/v1/agent-tasks/send":
			r.routes[i].Handler = sendTask(d)
		case "/v1/agent-tasks/stop":
			r.routes[i].Handler = stopTask(d)
		case "/v1/agent-tasks/close":
			r.routes[i].Handler = closeTaskDriver(d)
		case "/v1/agent-thread-queue/list":
			r.routes[i].Handler = listThreadQueue(d)
		case "/v1/agent-thread-queue/reorder":
			r.routes[i].Handler = reorderThreadQueue(d)
		case "/v1/agents/{id}/queue/update":
			r.routes[i].Handler = queueUpdate(d)
		case "/v1/agents/{id}/queue/edit":
			r.routes[i].Handler = queueEdit(d)
		case "/v1/agent-active-queues/list":
			r.routes[i].Handler = listActiveQueues(d)
		case "/v1/agent-tasks/from-queued-message":
			r.routes[i].Handler = fromQueuedMessage(d)
		case "/v1/agents/{id}/messages":
			r.routes[i].Handler = agentMessages(d)
		case "/v1/agents/{id}/interrupt":
			r.routes[i].Handler = agentInterrupt(d)
		}
	}
	for i := range r.defs {
		switch r.defs[i].Name {
		case "agent-tasks-v1", "agent-thread-queue-v1", "agent-active-queues-v1", "agent-queue-task-v1", "queue-edit-v1":
			r.defs[i].Announced = true
		}
	}
}

// --- decoders ---------------------------------------------------------------

// decodeTurnBody extracts the named keys from a request body that must
// be a JSON object carrying the required keys plus the listed optional
// ones (the contract's `exact` decoder with optional keys).
func decodeTurnBody(body json.RawMessage, required, optional []string) (map[string]json.RawMessage, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, errInvalid("request body must be a JSON object")
	}
	allowed := make(map[string]bool, len(required)+len(optional))
	for _, key := range required {
		allowed[key] = true
	}
	for _, key := range optional {
		allowed[key] = true
	}
	for key := range raw {
		if !allowed[key] {
			return nil, errInvalid("request body has unexpected key " + key)
		}
	}
	for _, key := range required {
		if _, ok := raw[key]; !ok {
			return nil, errInvalid("request body is missing " + key)
		}
	}
	return raw, nil
}

// decodeTurnText extracts a required `text` field: trimmed, non-empty,
// at most 100_000 UTF-16 units (the contract string(100_000) bound).
func decodeTurnText(raw map[string]json.RawMessage, key string) (string, error) {
	var value string
	if err := json.Unmarshal(raw[key], &value); err != nil {
		return "", errInvalid(key + " must be a string")
	}
	value = strings.TrimSpace(value)
	if value == "" || len(utf16.Encode([]rune(value))) > maxTurnTextLength {
		return "", errInvalid(key + " is required and must fit 100000 UTF-16 units")
	}
	return value, nil
}

// decodeClientMessageID extracts the optional `clientMessageId`: a
// malformed id is discarded silently (Rust/Bun parity), so the caller
// gets "" for it.
func decodeClientMessageID(raw map[string]json.RawMessage) string {
	encoded, ok := raw["clientMessageId"]
	if !ok || string(encoded) == "null" {
		return ""
	}
	var id string
	if err := json.Unmarshal(encoded, &id); err != nil {
		return ""
	}
	if !validIdentifier(id) {
		return ""
	}
	return id
}

// decodeTimeoutSeconds reads one whole-second timeout from the body
// keys (`timeout_s`, `timeout`, `timeoutSec` — the queue per-turn
// timeout keys): absent means def, a non-integer or non-positive value
// is invalid, above the cap is clamped.
func decodeTimeoutSeconds(raw map[string]json.RawMessage, def time.Duration) (time.Duration, error) {
	for _, key := range []string{"timeout_s", "timeout", "timeoutSec"} {
		encoded, ok := raw[key]
		if !ok || string(encoded) == "null" {
			continue
		}
		var n float64
		if err := json.Unmarshal(encoded, &n); err != nil {
			return 0, errInvalid(key + " must be a number of seconds")
		}
		if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) || n <= 0 {
			return 0, errInvalid(key + " must be a positive whole number of seconds")
		}
		timeout := time.Duration(n) * time.Second
		if timeout > maxTurnTimeout {
			timeout = maxTurnTimeout
		}
		return timeout, nil
	}
	return def, nil
}

// decodeDeliveryIDs extracts a `deliveryIds` array: at most 100 valid
// identifiers (the contract list(identifier, 100) bound).
func decodeDeliveryIDs(raw map[string]json.RawMessage) ([]string, error) {
	var ids []string
	if err := json.Unmarshal(raw["deliveryIds"], &ids); err != nil {
		return nil, errInvalid("deliveryIds must be an array of strings")
	}
	if len(ids) > 100 {
		return nil, errInvalid("deliveryIds must hold at most 100 ids")
	}
	for _, id := range ids {
		if !validIdentifier(id) {
			return nil, errInvalid("invalid deliveryId")
		}
	}
	if ids == nil {
		ids = []string{}
	}
	return ids, nil
}

// decodeAgentIDs extracts an optional `agentIds` array: at most 1000
// valid identifiers (the contract list(identifier, 1000) bound). A
// missing or null field reads as nil (list every agent).
func decodeAgentIDs(raw map[string]json.RawMessage) ([]string, error) {
	encoded, ok := raw["agentIds"]
	if !ok || string(encoded) == "null" {
		return nil, nil
	}
	var ids []string
	if err := json.Unmarshal(encoded, &ids); err != nil {
		return nil, errInvalid("agentIds must be an array of strings")
	}
	if len(ids) > 1000 {
		return nil, errInvalid("agentIds must hold at most 1000 ids")
	}
	for _, id := range ids {
		if !validIdentifier(id) {
			return nil, errInvalid("invalid agentId")
		}
	}
	return ids, nil
}

// decodeIDList extracts an identifier-list field: at most max valid
// identifiers (the contract list(identifier, N) bound). A missing or
// null field reads as no ids.
func decodeIDList(raw map[string]json.RawMessage, key string, max int) ([]string, error) {
	encoded, ok := raw[key]
	if !ok || string(encoded) == "null" {
		return nil, nil
	}
	var ids []string
	if err := json.Unmarshal(encoded, &ids); err != nil {
		return nil, errInvalid(key + " must be an array of strings")
	}
	if len(ids) > max {
		return nil, errInvalid(key + " must hold at most " + strconv.Itoa(max) + " ids")
	}
	for _, id := range ids {
		if !validIdentifier(id) {
			return nil, errInvalid("invalid " + key + " id")
		}
	}
	return ids, nil
}

// decodeDraftIDs extracts an `attachmentDraftIds` array: at most
// MaxAttachmentDrafts valid identifiers (the contract
// list(identifier, 10) bound). A missing or null field reads as no
// drafts.
func decodeDraftIDs(raw map[string]json.RawMessage) ([]string, error) {
	return decodeIDList(raw, "attachmentDraftIds", MaxAttachmentDrafts)
}

// decodeTurnTextAllowEmpty is decodeTurnText with empty text allowed
// (the contract: text may be empty when attachmentDraftIds is
// non-empty). The length bound still applies.
func decodeTurnTextAllowEmpty(raw map[string]json.RawMessage, key string) (string, error) {
	var value string
	if err := json.Unmarshal(raw[key], &value); err != nil {
		return "", errInvalid(key + " must be a string")
	}
	value = strings.TrimSpace(value)
	if len(utf16.Encode([]rune(value))) > maxTurnTextLength {
		return "", errInvalid(key + " is required and must fit 100000 UTF-16 units")
	}
	return value, nil
}

// --- task routes ------------------------------------------------------------

// startTask serves POST /v1/agent-tasks/start `{agentId, text,
// clientMessageId?}` -> the task. The route waits for the first turn
// (defaultTurnTimeout): a busy agent answers 409 `turn_busy`. The
// wait timeout only bounds the wait: the turn runs under the driver
// lifetime and keeps going after the route stops waiting (bug #1 fix).
func startTask(d TurnDriver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"agentId", "text"}, []string{"clientMessageId"})
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		text, err := decodeTurnText(raw, "text")
		if err != nil {
			return Result{}, err
		}
		ctx, cancel := context.WithTimeout(ctx, defaultTurnTimeout)
		defer cancel()
		task, err := d.StartTask(ctx, agentID, text, decodeClientMessageID(raw))
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: task}, nil
	}
}

// sendTask serves POST /v1/agent-tasks/send `{agentId, taskId, text,
// clientMessageId?}` -> the receipt `{messageId, deliveries}`. The
// route waits for the turn (defaultTurnTimeout); a busy agent enqueues
// instead and answers the `queued` receipt. The wait timeout only
// bounds the wait: the turn runs under the driver lifetime and keeps
// going after the route stops waiting (bug #1 fix).
func sendTask(d TurnDriver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"agentId", "taskId", "text"}, []string{"clientMessageId"})
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		taskID, err := decodeStringField(raw, "taskId")
		if err != nil {
			return Result{}, err
		}
		text, err := decodeTurnText(raw, "text")
		if err != nil {
			return Result{}, err
		}
		ctx, cancel := context.WithTimeout(ctx, defaultTurnTimeout)
		defer cancel()
		receipt, err := d.SendTask(ctx, agentID, taskID, text, decodeClientMessageID(raw))
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: receipt}, nil
	}
}

// stopTask serves POST /v1/agent-tasks/stop `{agentId, taskId}` -> `{}`.
// The answer is `{}` whether or not a turn was running (Rust parity).
func stopTask(d TurnDriver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, taskID, err := decodeTaskRef(req.Body)
		if err != nil {
			return Result{}, err
		}
		if err := d.StopTask(ctx, agentID, taskID); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// --- queue routes -----------------------------------------------------------

// listThreadQueue serves POST /v1/agent-thread-queue/list `{agentId}`
// -> `{agentId, threads}`.
func listThreadQueue(d TurnDriver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, err := decodeAgentID(req.Body)
		if err != nil {
			return Result{}, err
		}
		out, err := d.QueueList(ctx, agentID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: out}, nil
	}
}

// reorderThreadQueue serves POST /v1/agent-thread-queue/reorder
// `{agentId, taskId, deliveryIds}` -> `{}`.
func reorderThreadQueue(d TurnDriver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"agentId", "taskId", "deliveryIds"}, nil)
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		taskID, err := decodeStringField(raw, "taskId")
		if err != nil {
			return Result{}, err
		}
		deliveryIDs, err := decodeDeliveryIDs(raw)
		if err != nil {
			return Result{}, err
		}
		if err := d.QueueReorder(ctx, agentID, taskID, deliveryIDs); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// queueUpdate serves POST /v1/agents/{id}/queue/update
// `{deliveryId, text, keepAttachmentIds, attachmentDraftIds}` -> `{}`.
// The exact codec (v1.ts "POST queue-update") requires all four keys;
// the app client always sends them (UpdateQueuedMessageInput). Text
// may be empty when attachments survive — the driver enforces the
// empty-text rule, since keep counts too. The Bun route answers 204
// empty; this host answers 200 `{}` like its other queue mutations
// (reorder) and the Rust host.
func queueUpdate(d TurnDriver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID := req.Params["id"]
		if !validIdentifier(agentID) {
			return Result{}, errInvalid("invalid agentId")
		}
		raw, err := decodeTurnBody(req.Body,
			[]string{"deliveryId", "text", "keepAttachmentIds", "attachmentDraftIds"}, nil)
		if err != nil {
			return Result{}, err
		}
		deliveryID, err := decodeStringField(raw, "deliveryId")
		if err != nil {
			return Result{}, err
		}
		keep, err := decodeIDList(raw, "keepAttachmentIds", MaxAttachmentDrafts)
		if err != nil {
			return Result{}, err
		}
		drafts, err := decodeDraftIDs(raw)
		if err != nil {
			return Result{}, err
		}
		text, err := decodeTurnTextAllowEmpty(raw, "text")
		if err != nil {
			return Result{}, err
		}
		if err := d.QueueUpdate(ctx, agentID, deliveryID, text, keep, drafts); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// queueEdit serves POST /v1/agents/{id}/queue/edit
// `{action, deliveryId, editId, ...}` -> the queue snapshot. One
// route for the four session actions (queue-edit-v1.ts): begin opens
// the session and holds the delivery, cancel closes it without
// saving, retain-attachments claims drafts for the session, save
// applies text/attachments and closes it. The Bun answers the
// snapshot (200) for every action; the Rust host does the same. The
// peer gate runs first (Bun route-agent-queue.ts): protocol >= 3 and
// the peer declared queue-edit-v1, else 400 queueEditUnsupported; no
// authenticated peer is 401, like the push routes.
func queueEdit(d TurnDriver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID := req.Params["id"]
		if !validIdentifier(agentID) {
			return Result{}, errInvalid("invalid agentId")
		}
		if err := queueEditPeerGate(req.Peer); err != nil {
			return Result{}, err
		}
		decoded, err := decodeQueueEdit(req.Body)
		if err != nil {
			return Result{}, err
		}
		out, err := d.QueueEdit(ctx, agentID, decoded)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: out}, nil
	}
}

// queueEditPeerGate mirrors the Bun gate for queue/edit: the peer
// must be authenticated and must have declared queue-edit-v1 (protocol
// >= 3), else 400 unsupported. The phone claims the current capability
// list for the negotiated protocol on every request
// (teamCapabilitiesForProtocol), so a peer that can call the route
// declares it.
func queueEditPeerGate(peer PeerContext) error {
	if peer.SessionID == "" || peer.MemberID == "" {
		return &Error{Code: "unauthenticated", Message: "peer is not authenticated", Status: 401}
	}
	if peer.Protocol < 3 {
		return errUnsupported("This client does not support queue editing.")
	}
	for _, c := range peer.Capabilities {
		if c == QueueEditCapability {
			return nil
		}
	}
	return errUnsupported("This client does not support queue editing.")
}

// decodeQueueEdit decodes one queue/edit body, mirroring
// decodeQueueEditRequest (queue-edit-v1.ts) field by field. The
// contract decoder is not exact: it validates the fields each action
// needs and ignores the rest, so this does not use decodeTurnBody's
// exact-key check. deliveryId/editId are identifiers; retain- and
// save-attachment lists cap at MaxAttachmentDrafts (10); save text is
// a bounded string (empty allowed — the driver enforces the
// empty-text rule, since keep counts too).
func decodeQueueEdit(body json.RawMessage) (QueueEditRequest, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return QueueEditRequest{}, errInvalid("request body must be a JSON object")
	}
	var action string
	if err := json.Unmarshal(raw["action"], &action); err != nil || action == "" {
		return QueueEditRequest{}, errInvalid("action is required")
	}
	req := QueueEditRequest{Action: QueueEditAction(action)}
	switch req.Action {
	case QueueEditBegin, QueueEditCancel, QueueEditRetain, QueueEditSave:
	default:
		return QueueEditRequest{}, errInvalid("action is invalid")
	}
	deliveryID, err := decodeStringField(raw, "deliveryId")
	if err != nil {
		return QueueEditRequest{}, err
	}
	if !validIdentifier(deliveryID) {
		return QueueEditRequest{}, errInvalid("invalid deliveryId")
	}
	req.DeliveryID = deliveryID
	editID, err := decodeStringField(raw, "editId")
	if err != nil {
		return QueueEditRequest{}, err
	}
	if !validIdentifier(editID) {
		return QueueEditRequest{}, errInvalid("invalid editId")
	}
	req.EditID = editID
	switch req.Action {
	case QueueEditRetain:
		drafts, err := decodeRequiredIDList(raw, "attachmentDraftIds")
		if err != nil {
			return QueueEditRequest{}, err
		}
		req.AttachmentDraftIDs = drafts
	case QueueEditSave:
		text, err := decodeTurnTextAllowEmpty(raw, "text")
		if err != nil {
			return QueueEditRequest{}, err
		}
		req.Text = text
		keep, err := decodeRequiredIDList(raw, "keepAttachmentIds")
		if err != nil {
			return QueueEditRequest{}, err
		}
		req.KeepAttachmentIDs = keep
		drafts, err := decodeRequiredIDList(raw, "attachmentDraftIds")
		if err != nil {
			return QueueEditRequest{}, err
		}
		req.AttachmentDraftIDs = drafts
	}
	return req, nil
}

// decodeRequiredIDList extracts a required id list: the key must be
// present and an array of identifiers, at most MaxAttachmentDrafts.
// decodeIDList treats a missing key as an empty list, which is wrong
// here — the contract decoder requires the array for retain/save.
func decodeRequiredIDList(raw map[string]json.RawMessage, key string) ([]string, error) {
	if _, ok := raw[key]; !ok {
		return nil, errInvalid(key + " is required")
	}
	return decodeIDList(raw, key, MaxAttachmentDrafts)
}

// listActiveQueues serves POST /v1/agent-active-queues/list
// `{agentIds?}` -> `{queues, omitted}`. An empty body reads as `{}`.
func listActiveQueues(d TurnDriver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		body := req.Body
		if len(strings.TrimSpace(string(body))) == 0 {
			body = json.RawMessage(`{}`)
		}
		raw, err := decodeTurnBody(body, nil, []string{"agentIds"})
		if err != nil {
			return Result{}, err
		}
		agentIDs, err := decodeAgentIDs(raw)
		if err != nil {
			return Result{}, err
		}
		out, err := d.ActiveQueues(ctx, agentIDs)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: out}, nil
	}
}

// fromQueuedMessage serves POST /v1/agent-tasks/from-queued-message
// `{agentId, deliveryId}` -> the task. The delivery leaves the line
// first; a failed task creation restores it.
func fromQueuedMessage(d TurnDriver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"agentId", "deliveryId"}, nil)
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		deliveryID, err := decodeStringField(raw, "deliveryId")
		if err != nil {
			return Result{}, err
		}
		task, err := d.PromoteQueued(ctx, agentID, deliveryID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: task}, nil
	}
}

// --- chat routes (REF: e2e host) --------------------------------------------

// agentMessages serves POST /v1/agents/{id}/messages
// `{text, clientMessageId?, replyToMessageId?, timeout_s?/timeout?/
// timeoutSec?, attachmentDraftIds?}` -> `{id, status, text}` when the
// turn ends. The thread is the agent's newest live task (harness
// parity: no live task is 404 `agent_not_found`). The route waits at
// most `timeout` for the turn; the wait timeout only bounds the wait
// — the turn runs under the driver lifetime and keeps going after the
// route stops waiting (bug #1 fix). Attachment drafts
// resolve through the turn driver (unknown draft is 404
// `attachment_not_found`, a tampered file is 400 `hash_mismatch`);
// text may be empty when drafts are present (contract parity). A
// failed turn answers 500 (harness parity); a turn that does not
// unwind in time answers 500 too, and its answer still lands in the
// thread. Task start/send take no attachments in Bun, so this route
// is the only one that consumes drafts.
func agentMessages(d TurnDriver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID := req.Params["id"]
		if !validIdentifier(agentID) {
			return Result{}, errInvalid("invalid agentId")
		}
		raw, err := decodeTurnBody(req.Body,
			[]string{"text"},
			[]string{"clientMessageId", "replyToMessageId", "timeout_s", "timeout", "timeoutSec", "attachmentDraftIds", "timezone"})
		if err != nil {
			return Result{}, err
		}
		drafts, err := decodeDraftIDs(raw)
		if err != nil {
			return Result{}, err
		}
		var text string
		if len(drafts) > 0 {
			text, err = decodeTurnTextAllowEmpty(raw, "text")
		} else {
			text, err = decodeTurnText(raw, "text")
		}
		if err != nil {
			return Result{}, err
		}
		timeout, err := decodeTimeoutSeconds(raw, defaultTurnTimeout)
		if err != nil {
			return Result{}, err
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		var turnID, status string
		if len(drafts) > 0 {
			turnID, status, _, err = d.SendMessageWithFiles(ctx, agentID, text, drafts, timeout)
		} else {
			turnID, status, _, err = d.SendMessage(ctx, agentID, text, timeout)
		}
		if err != nil {
			if rpcErr, ok := err.(*Error); ok {
				return Result{}, rpcErr
			}
			return Result{}, &Error{Code: "host_error", Message: err.Error(), Status: 500}
		}
		switch status {
		case "completed", "interrupted":
			// Wire receipt (Bun route-agent-conversation.ts answers
			// 202 with {messageId, deliveries}); the phone's core
			// codec requires exactly that shape — the harness
			// {id,status,text} body made every successful turn an
			// invalid HTTP response and dropped the peer. The
			// reply text itself rides the turn events/sync log.
			// The driver mirrors the user message id in the turn
			// id (send_chat parity), and the single delivery is
			// the agent's own, already finished.
			return Result{Status: http.StatusAccepted, Body: map[string]any{
				"messageId": turnID,
				"deliveries": []any{map[string]any{
					"id":               turnID,
					"recipientBotId":   agentID,
					"recipientAgentId": agentID,
					"status":           status,
					"position":         1,
				}},
			}}, nil
		default:
			return Result{}, &Error{Code: "host_error", Message: "turn ended with status " + status, Status: 500}
		}
	}
}

// agentInterrupt serves POST /v1/agents/{id}/interrupt -> `{cancelled:
// bool}`. No agent-existence check (harness parity): interrupting a
// quiet agent is still `{cancelled: false}`.
func agentInterrupt(d TurnDriver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID := req.Params["id"]
		if !validIdentifier(agentID) {
			return Result{}, errInvalid("invalid agentId")
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"cancelled": d.Interrupt(agentID)}}, nil
	}
}
