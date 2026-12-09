package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
)

// Attention queue (attention-queue-v1.ts; Bun route-attention-queue.ts
// over backend/agent/attention-queue.ts buildAttentionQueue):
//   - POST /v1/attention-queue/list {} -> {items}
//
// The queue is the ordered list of things waiting on the user, capped
// at 100 items (ATTENTION_QUEUE_ITEM_LIMIT):
//
//   - waits first: one item per live pending hold — kind "question"
//     for ACP question holds, "approval" for permission holds —
//     sorted newest-first by the owning task's updatedAt (holds
//     without a task sort last, null updatedAt).
//   - then threads: finished tasks (state idle, outcome set) that
//     have unread messages and are not already waiting on a hold,
//     newest-first; kind "failed" when the outcome is failed, else
//     "reply". The summary is the task error for a failure, else the
//     latest reply text (markdown-preview approximation: whitespace
//     collapse, the channels_store.go precedent), else progress.
//
// Waits derive from the same PendingInputSource seam the
// pending-input routes serve (pending_inputs.go): the live ACP holds
// across every running turn. Threads derive from the router Store
// (task list + read state + latest message), which is the same store
// the agent-tasks routes already serve. The Bun "takeover" wait kind
// (browser takeover holds) has no producer on this host — the browser
// host is honest-empty only — so takeover items simply never appear;
// no item is fabricated for them. Pictures ride the reply's own
// attachments (kind "image", at most 4, deduped by id); Bun also
// folds in generated turn attachments from separate agent_attachment
// messages, which this host persists as attachments on the assistant
// message itself (internal/files AttachmentJSON shape).
//
// Visibility mirrors the Bun route: agents the peer cannot see
// (user-hidden) drop out entirely, holds for agents outside the
// roster drop out, and a peer whose claimed capabilities lack
// attention-queue-v1 gets the honest 400 (pendingPeerGate; a nil
// capability list — local socket, tests — passes).
//
// Announce policy (the repo invariant: announce only with route +
// producer + test): WithAttentionQueue requires BOTH producers — a
// Store and a PendingInputSource — and announces attention-queue-v1
// only then. With either nil it attaches nothing (the route stays
// absent, 404), exactly like WithPendingInputs' nil-source rule. The
// daemon already holds both (the turns driver aggregates the holds;
// the SQL store backs the router), so the coordinator wiring is one
// call: router.WithAttentionQueue(teamapi.AttentionQueueDeps{Store:
// <router store>, Pending: <turns driver>}) after WithPendingInputs.

// Capability name and route (the pinned attention-queue-v1 contract).
const (
	AttentionQueueCapability       = "attention-queue-v1"
	AttentionQueueListRoute        = "/v1/attention-queue/list"
	attentionQueueItemLimit        = 100
	attentionQueuePictureLimit     = 4
	attentionQueueTitleLimit       = 200
	attentionQueueSummaryLimit     = 500
	attentionQueueTimeLimit        = 160
	attentionQueuePictureNameLimit = 255
	attentionQueuePictureMimeLimit = 255
	attentionQueuePictureIDLimit   = 128
)

// AttentionQueueDeps is everything the attention-queue route needs.
// Both fields are required: waits without threads (or threads
// without waits) would silently truncate the Bun list, so the
// attach refuses to register a partial queue.
type AttentionQueueDeps struct {
	Store   Store
	Pending PendingInputSource
}

// WithAttentionQueue appends the attention-queue list route and
// announces attention-queue-v1. Call it once at startup, beside
// WithPendingInputs, with the live store and holds source. It
// returns the capability names it announced, for the daemon to log;
// with either producer nil it attaches nothing and returns nil.
func (r *Router) WithAttentionQueue(deps AttentionQueueDeps) []string {
	if deps.Store == nil || deps.Pending == nil {
		return nil
	}
	svc := &attentionQueueService{store: deps.Store, pending: deps.Pending}
	routes := []Route{
		{Method: "POST", Pattern: AttentionQueueListRoute, Capability: AttentionQueueCapability, Handler: svc.list},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(AttentionQueueCapability, routeRefsOf(routes))
	r.setAnnouncedLocked(AttentionQueueCapability)
	return []string{AttentionQueueCapability}
}

type attentionQueueService struct {
	store   Store
	pending PendingInputSource
}

// attentionQueuePicture is one contract picture (attention-queue-v1
// AttentionQueuePicture). Width/Height are null when the attachment
// summary carries no dimensions (this host's summaries do not).
type attentionQueuePicture struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	MimeType string `json:"mimeType"`
	Width    *int64 `json:"width"`
	Height   *int64 `json:"height"`
}

// attentionQueueItem is one contract item (AttentionQueueItem).
// Pictures is always a non-nil slice so the wire renders [].
type attentionQueueItem struct {
	ID        string                  `json:"id"`
	Kind      string                  `json:"kind"`
	AgentID   string                  `json:"agentId"`
	TaskID    *string                 `json:"taskId"`
	MessageID *string                 `json:"messageId"`
	Title     string                  `json:"title"`
	Summary   string                  `json:"summary"`
	Pictures  []attentionQueuePicture `json:"pictures"`
	UpdatedAt *string                 `json:"updatedAt"`
}

// clipAttentionText is Bun clip(): trim, then cut to the limit with
// a trailing ellipsis taking the last unit. Limits are UTF-16 units.
func clipAttentionText(text string, limit int) string {
	trimmed := strings.TrimSpace(text)
	if utf16Len(trimmed) <= limit {
		return trimmed
	}
	if limit <= 0 {
		return ""
	}
	return truncateUTF16(trimmed, limit-1) + "…"
}

// attentionTimePtr renders a task timestamp for the wire: empty
// stays nil, over-long values are cut to the contract time bound so
// the app decoder never drops the item for it.
func attentionTimePtr(value string) *string {
	if value == "" {
		return nil
	}
	cut := truncateUTF16(value, attentionQueueTimeLimit)
	return &cut
}

func attentionStringPtr(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// attentionRequestIDString renders a hold's raw request id the way
// the Bun item id interpolates it (`prompt:<agentId>:<requestId>`):
// string ids unquote, numeric ids normalise through the registry
// key (1.0 -> "1").
func attentionRequestIDString(id json.RawMessage) string {
	var value string
	if err := json.Unmarshal(id, &value); err == nil {
		return value
	}
	return pendingInputKey(id)
}

// attentionCountOK is a non-negative safe integer check for a
// picture size/dimension decoded from a stored summary.
func attentionCountOK(value *int64) bool {
	return value != nil && *value >= 0
}

// attentionReplyPictures extracts the contract pictures from one
// stored message row's attachments (its own image attachments,
// deduped by id, capped at 4). Summaries that cannot satisfy the
// contract bounds (missing size, over-long id, negative numbers)
// are skipped rather than invalidating the whole item.
func attentionReplyPictures(row *MessageRow) []attentionQueuePicture {
	pictures := []attentionQueuePicture{}
	if row == nil || row.MessageJSON == "" {
		return pictures
	}
	var parsed struct {
		Attachments []struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			Size     *int64 `json:"size"`
			MimeType string `json:"mimeType"`
			Kind     string `json:"kind"`
			Width    *int64 `json:"width"`
			Height   *int64 `json:"height"`
		} `json:"attachments"`
	}
	if err := json.Unmarshal([]byte(row.MessageJSON), &parsed); err != nil {
		return pictures
	}
	seen := map[string]bool{}
	for _, attachment := range parsed.Attachments {
		if len(pictures) >= attentionQueuePictureLimit {
			break
		}
		if attachment.Kind != "image" || seen[attachment.ID] {
			continue
		}
		if attachment.ID == "" || utf16Len(attachment.ID) > attentionQueuePictureIDLimit {
			continue
		}
		if !attentionCountOK(attachment.Size) {
			continue
		}
		if attachment.Width != nil && !attentionCountOK(attachment.Width) {
			continue
		}
		if attachment.Height != nil && !attentionCountOK(attachment.Height) {
			continue
		}
		seen[attachment.ID] = true
		pictures = append(pictures, attentionQueuePicture{
			ID:       attachment.ID,
			Name:     truncateUTF16(attachment.Name, attentionQueuePictureNameLimit),
			Size:     *attachment.Size,
			MimeType: truncateUTF16(attachment.MimeType, attentionQueuePictureMimeLimit),
			Width:    attachment.Width,
			Height:   attachment.Height,
		})
	}
	return pictures
}

// list serves POST /v1/attention-queue/list {} -> {items}.
func (s *attentionQueueService) list(ctx context.Context, req Request) (Result, error) {
	if err := pendingPeerGate(req, AttentionQueueCapability); err != nil {
		return Result{}, err
	}
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}

	// Shown agents: the roster minus hidden ones (Bun listAgents
	// filtered by hiddenAgentIds). Without a roster entry a hold or
	// a task cannot surface.
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		return Result{}, err
	}
	shown := map[string]bool{}
	order := []string{}
	for _, raw := range agents {
		var parsed struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil || parsed.ID == "" {
			continue
		}
		if req.HiddenAgents[parsed.ID] || shown[parsed.ID] {
			continue
		}
		shown[parsed.ID] = true
		order = append(order, parsed.ID)
	}

	// Tasks and main threads per shown agent, loaded once: waits
	// resolve their task by thread (the agent's main thread carries
	// no task, Bun waitItem), threads iterate the same list.
	tasksByAgent := map[string][]Task{}
	mainThread := map[string]string{}
	for _, agentID := range order {
		tasks, err := s.store.ListTasks(ctx, agentID)
		if err != nil {
			if err == ErrAgentNotFound {
				continue
			}
			return Result{}, err
		}
		tasksByAgent[agentID] = tasks
		if threadID, err := s.store.RequireAgent(ctx, agentID); err == nil {
			mainThread[agentID] = threadID
		}
	}
	findTask := func(agentID, threadID string) *Task {
		if threadID == "" || threadID == mainThread[agentID] {
			return nil
		}
		for i := range tasksByAgent[agentID] {
			if tasksByAgent[agentID][i].ThreadID == threadID {
				task := tasksByAgent[agentID][i]
				return &task
			}
		}
		return nil
	}

	// Waits: one item per live hold of a shown agent, in hold order
	// (the pending sources return registration order, oldest first).
	waits := []attentionQueueItem{}
	waitingThreads := map[string]bool{}
	for _, hold := range s.pending.PendingRequests() {
		if hold == nil || !shown[hold.AgentID] {
			continue
		}
		waitingThreads[hold.AgentID+":"+hold.ThreadID] = true
		task := findTask(hold.AgentID, hold.ThreadID)
		var taskID, updatedAt *string
		if task != nil {
			taskID = attentionStringPtr(task.ID)
			updatedAt = attentionTimePtr(task.UpdatedAt)
		}
		title := ""
		if hold.Title != nil {
			title = *hold.Title
		}
		var item attentionQueueItem
		if hold.IsQuestion() {
			// promptText: a non-blank header becomes the title and
			// the question the summary; otherwise swapped.
			header := strings.TrimSpace(title)
			itemTitle, itemSummary := header, title
			if header == "" {
				itemTitle, itemSummary = title, ""
			}
			item = attentionQueueItem{
				ID:        "prompt:" + hold.AgentID + ":" + attentionRequestIDString(hold.ID),
				Kind:      "question",
				AgentID:   hold.AgentID,
				TaskID:    taskID,
				MessageID: nil,
				Title:     clipAttentionText(itemTitle, attentionQueueTitleLimit),
				Summary:   clipAttentionText(itemSummary, attentionQueueSummaryLimit),
				Pictures:  []attentionQueuePicture{},
				UpdatedAt: updatedAt,
			}
		} else {
			// approvalText: a command becomes the title with the
			// reason (or cwd) as summary; else reason title, cwd
			// summary.
			command := ""
			if text, ok := hold.RawInput.(string); ok {
				command = strings.TrimSpace(text)
			}
			reason := strings.TrimSpace(title)
			itemTitle, itemSummary := reason, hold.Cwd
			if command != "" {
				itemTitle = command
				itemSummary = reason
				if itemSummary == "" {
					itemSummary = hold.Cwd
				}
			}
			item = attentionQueueItem{
				ID:        "approval:" + hold.AgentID + ":" + attentionRequestIDString(hold.ID),
				Kind:      "approval",
				AgentID:   hold.AgentID,
				TaskID:    taskID,
				MessageID: nil,
				Title:     clipAttentionText(itemTitle, attentionQueueTitleLimit),
				Summary:   clipAttentionText(itemSummary, attentionQueueSummaryLimit),
				Pictures:  []attentionQueuePicture{},
				UpdatedAt: updatedAt,
			}
		}
		waits = append(waits, item)
		if len(waits) >= attentionQueueItemLimit {
			break
		}
	}
	// newestFirst: updatedAt descending, nulls (empty) last.
	sort.SliceStable(waits, func(i, j int) bool {
		left, right := "", ""
		if waits[i].UpdatedAt != nil {
			left = *waits[i].UpdatedAt
		}
		if waits[j].UpdatedAt != nil {
			right = *waits[j].UpdatedAt
		}
		return left > right
	})

	// Threads: finished, not waiting, unread — newest first.
	candidates := []Task{}
	for _, agentID := range order {
		for _, task := range tasksByAgent[agentID] {
			if task.State != "idle" || task.Outcome == nil {
				continue
			}
			if waitingThreads[task.AgentID+":"+task.ThreadID] {
				continue
			}
			candidates = append(candidates, task)
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].UpdatedAt > candidates[j].UpdatedAt
	})

	threads := []attentionQueueItem{}
	for _, task := range candidates {
		if len(waits)+len(threads) >= attentionQueueItemLimit {
			break
		}
		readState, err := s.store.ReadState(ctx, task.ID, task.ThreadID)
		if err != nil {
			return Result{}, err
		}
		if readState.UnreadCount <= 0 {
			continue
		}
		// Latest projectable reply (newest first) and its row for
		// the pictures.
		var reply *ConversationMessage
		var replyRow *MessageRow
		rows, err := s.store.ListMessages(ctx, task.ThreadID, nil, 100)
		if err != nil {
			return Result{}, err
		}
		for i := range rows {
			if message := projectMessageRow(rows[i]); message != nil {
				reply = message
				row := rows[i]
				replyRow = &row
				break
			}
		}
		failed := task.Outcome != nil && *task.Outcome == "failed"
		kind := "reply"
		if failed {
			kind = "failed"
		}
		errorText := ""
		if task.Error != nil {
			errorText = clipAttentionText(*task.Error, attentionQueueSummaryLimit)
		}
		replyText := ""
		var messageID *string
		if reply != nil {
			replyText = clipAttentionText(collapseWhitespace(reply.Text), attentionQueueSummaryLimit)
			messageID = attentionStringPtr(reply.ID)
		}
		progress := ""
		if text, ok := task.Progress.(string); ok {
			progress = clipAttentionText(text, attentionQueueSummaryLimit)
		}
		summary := replyText
		if failed && errorText != "" {
			summary = errorText
		} else if summary == "" {
			summary = progress
		}
		threads = append(threads, attentionQueueItem{
			ID:        "thread:" + task.ID,
			Kind:      kind,
			AgentID:   task.AgentID,
			TaskID:    attentionStringPtr(task.ID),
			MessageID: messageID,
			Title:     clipAttentionText(task.Title, attentionQueueTitleLimit),
			Summary:   summary,
			Pictures:  attentionReplyPictures(replyRow),
			UpdatedAt: attentionTimePtr(task.UpdatedAt),
		})
	}

	items := make([]attentionQueueItem, 0, len(waits)+len(threads))
	items = append(items, waits...)
	items = append(items, threads...)
	if len(items) > attentionQueueItemLimit {
		items = items[:attentionQueueItemLimit]
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"items": items}}, nil
}
