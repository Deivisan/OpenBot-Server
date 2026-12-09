package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
)

// Thread extensions: the remaining §6 threads rows over the existing
// task/thread stores.
//
//   - agent-archived-threads-v1 (list-archived) and
//     agent-thread-branches-v1 (branch/branches) have a real
//     producer today: the SQLStore methods in
//     thread_extensions_store.go. WithThreadExtensions attaches
//     them and announces both capabilities.
//   - agent-thread-files-v1 (start-with-files/send-with-files) and
//     agent-thread-replies-v1 (send-reply) are seam-only: the
//     routes are declared in the core table (honest 400, capability
//     unannounced) and the handlers below attach only when the
//     turn driver implements ThreadFilesDriver/ThreadReplyDriver.
//     The Go driver has no task-level file/reply send today (only
//     the current-thread messages route resolves drafts), and the
//     queued-replay path does not persist a reply reference, so
//     announcing either capability now would advertise a button
//     that fails. A turns-lane follow-up implements the two seam
//     interfaces (StartTaskWithOptions already accepts resolved
//     attachments; the missing pieces are task-level draft
//     resolution, the queued entry carrying drafts, and replyTo
//     persistence on the user message — see the seam docs).
//   - agent-thread-requests-v1 (thread-requests/list) is seam-only
//     the same way: the awaited-reply producer is the inter-agent
//     mailbox machinery, which this host does not have (the queue
//     mirror holds self-deliveries only, so deriving requests from
//     it would fabricate data). WithThreadRequests attaches only
//     when the store implements ThreadRequestsSource.
//   - agent-thread-naming-v1 has no route: it is the `naming: true`
//     side projection on task snapshots while the auto-naming
//     pipeline pends. This host runs no naming pipeline, so the
//     capability stays unannounced. The store verb it will call
//     (NameThreadAutomatically) exists in
//     thread_extensions_store.go.
//   - agent-thread-reads-events-v1 is an event-only capability
//     (`agent-thread-reads-changed` {agentId}). The teamapi router
//     owns no event sink (turn events ride the driver), so there
//     is no honest producer hook here; the capability stays
//     unannounced until the reads mutations emit through the
//     driver/daemon event path.
//   - agent-welcome-v1 (and its queue-welcome-v1 side projection)
//     gate the welcome turn enqueued at agent creation. This host
//     has no welcome delivery producer (agent creation does not
//     enqueue a hidden welcome message), so both stay unannounced.
//
// Rename (agent-threads-v1) is already served by threads.go and is
// not duplicated here.

// Thread extension capability names (agent-archived-threads-v1.ts,
// agent-thread-branches-v1.ts, agent-thread-files-v1.ts,
// agent-thread-replies-v1.ts, agent-thread-requests-v1.ts).
const (
	AgentArchivedThreadsCapability = "agent-archived-threads-v1"
	AgentThreadBranchesCapability  = "agent-thread-branches-v1"
	AgentThreadFilesCapability     = "agent-thread-files-v1"
	AgentThreadRepliesCapability   = "agent-thread-replies-v1"
	AgentThreadRequestsCapability  = "agent-thread-requests-v1"
)

// Thread extension route paths.
const (
	AgentArchivedThreadsRoute = "/v1/agent-threads/list-archived"
	AgentThreadBranchRoute    = "/v1/agent-threads/branch"
	AgentThreadBranchesRoute  = "/v1/agent-threads/branches"
	AgentThreadReplyRoute     = "/v1/agent-threads/send-reply"
	AgentThreadRequestsRoute  = "/v1/agent-thread-requests/list"
)

// threadExtensionsStore is the store seam the archived/branches
// routes need. *SQLStore implements it (thread_extensions_store.go).
type threadExtensionsStore interface {
	ListArchivedTasksPage(ctx context.Context, agentID string, before *ArchivedThreadCursor) ([]Task, bool, error)
	ListThreadBranchLinks(ctx context.Context, agentID string) ([]ThreadBranchListLink, error)
	BranchThreadTask(ctx context.Context, agentID string, sourceTaskID *string, messageID, requestID string) (Task, ThreadBranchLink, error)
}

// WithThreadExtensions attaches POST /v1/agent-threads/list-archived,
// /branch and /branches and announces agent-archived-threads-v1 and
// agent-thread-branches-v1 when the store implements the seam
// (*SQLStore does). Without the seam it attaches nothing and
// returns nil. Call it once at startup.
func (r *Router) WithThreadExtensions(store Store) []string {
	seam, ok := store.(threadExtensionsStore)
	if store == nil || !ok {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == AgentArchivedThreadsCapability {
			if def.Announced {
				return []string{AgentArchivedThreadsCapability, AgentThreadBranchesCapability}
			}
			return nil
		}
	}
	r.routes = append(r.routes,
		Route{Method: "POST", Pattern: AgentArchivedThreadsRoute, Capability: AgentArchivedThreadsCapability, Handler: listArchivedThreads(store, seam)},
		Route{Method: "POST", Pattern: AgentThreadBranchRoute, Capability: AgentThreadBranchesCapability, Handler: branchAgentThread(store, seam)},
		Route{Method: "POST", Pattern: AgentThreadBranchesRoute, Capability: AgentThreadBranchesCapability, Handler: listAgentThreadBranches(store, seam)},
	)
	r.defs = append(r.defs,
		CapabilityDef{
			Name:      AgentArchivedThreadsCapability,
			Routes:    []RouteRef{{Method: "POST", Path: AgentArchivedThreadsRoute}},
			Announced: true,
		},
		CapabilityDef{
			Name: AgentThreadBranchesCapability,
			Routes: []RouteRef{
				{Method: "POST", Path: AgentThreadBranchRoute},
				{Method: "POST", Path: AgentThreadBranchesRoute},
			},
			Announced: true,
		},
	)
	return []string{AgentArchivedThreadsCapability, AgentThreadBranchesCapability}
}

// decodeArchivedThreadsBody decodes the list-archived body
// {agentId, before} (agent-archived-threads-v1.ts): before is
// required and either null or exactly {updatedAt, threadId} with
// updatedAt a string of at most 160 UTF-16 units.
func decodeArchivedThreadsBody(body json.RawMessage) (string, *ArchivedThreadCursor, error) {
	raw, err := decodeTurnBody(body, []string{"agentId", "before"}, nil)
	if err != nil {
		return "", nil, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return "", nil, err
	}
	if string(raw["before"]) == "null" {
		return agentID, nil, nil
	}
	cursorRaw, err := decodeExactBody(raw["before"], "updatedAt", "threadId")
	if err != nil {
		return "", nil, err
	}
	var updatedAt string
	if err := json.Unmarshal(cursorRaw["updatedAt"], &updatedAt); err != nil {
		return "", nil, errInvalid("updatedAt must be a string")
	}
	if utf16Len(updatedAt) > 160 {
		return "", nil, errInvalid("updatedAt must fit 160 UTF-16 units")
	}
	threadID, err := decodeStringField(cursorRaw, "threadId")
	if err != nil {
		return "", nil, err
	}
	return agentID, &ArchivedThreadCursor{UpdatedAt: updatedAt, ThreadID: threadID}, nil
}

// listArchivedThreads serves POST /v1/agent-threads/list-archived
// {agentId, before} -> {tasks, hasMore} (agent-archived-threads-v1).
func listArchivedThreads(store Store, seam threadExtensionsStore) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, before, err := decodeArchivedThreadsBody(req.Body)
		if err != nil {
			return Result{}, err
		}
		if req.HiddenAgents[agentID] {
			return Result{}, ErrAgentNotFound
		}
		tasks, hasMore, err := seam.ListArchivedTasksPage(ctx, agentID, before)
		if err != nil {
			return Result{}, err
		}
		if tasks == nil {
			tasks = []Task{}
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"tasks":   tasks,
			"hasMore": hasMore,
		}}, nil
	}
}

// threadBranchAnswer is the branch route answer: the new task in
// wire shape plus its branch link (agent-thread-branches-v1.ts
// branchAnswer merges {branch} into the task start response).
type threadBranchAnswer struct {
	Task
	Branch ThreadBranchLink `json:"branch"`
}

// decodeBranchBody decodes the branch body {agentId, taskId,
// messageId, requestId} (agent-thread-branches-v1.ts): taskId is a
// required nullable identifier (null branches the current thread).
func decodeBranchBody(body json.RawMessage) (agentID string, sourceTaskID *string, messageID, requestID string, err error) {
	raw, err := decodeTurnBody(body, []string{"agentId", "taskId", "messageId", "requestId"}, nil)
	if err != nil {
		return "", nil, "", "", err
	}
	agentID, err = decodeStringField(raw, "agentId")
	if err != nil {
		return "", nil, "", "", err
	}
	if string(raw["taskId"]) != "null" {
		taskID, err := decodeStringField(raw, "taskId")
		if err != nil {
			return "", nil, "", "", err
		}
		sourceTaskID = &taskID
	}
	messageID, err = decodeStringField(raw, "messageId")
	if err != nil {
		return "", nil, "", "", err
	}
	requestID, err = decodeStringField(raw, "requestId")
	if err != nil {
		return "", nil, "", "", err
	}
	return agentID, sourceTaskID, messageID, requestID, nil
}

// branchAgentThread serves POST /v1/agent-threads/branch
// {agentId, taskId, messageId, requestId} -> the new task with its
// branch link. Unknown source answers 404; a busy source or a full
// thread room answers 409 (Bun route-agent-threads.ts).
func branchAgentThread(store Store, seam threadExtensionsStore) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, sourceTaskID, messageID, requestID, err := decodeBranchBody(req.Body)
		if err != nil {
			return Result{}, err
		}
		if req.HiddenAgents[agentID] {
			return Result{}, ErrAgentNotFound
		}
		task, link, err := seam.BranchThreadTask(ctx, agentID, sourceTaskID, messageID, requestID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: threadBranchAnswer{Task: task, Branch: link}}, nil
	}
}

// listAgentThreadBranches serves POST /v1/agent-threads/branches
// {agentId} -> {branches} (agent-thread-branches-v1.ts list).
func listAgentThreadBranches(store Store, seam threadExtensionsStore) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, err := decodeAgentID(req.Body)
		if err != nil {
			return Result{}, err
		}
		if req.HiddenAgents[agentID] {
			return Result{}, ErrAgentNotFound
		}
		links, err := seam.ListThreadBranchLinks(ctx, agentID)
		if err != nil {
			return Result{}, err
		}
		if links == nil {
			links = []ThreadBranchListLink{}
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"branches": links,
		}}, nil
	}
}

// --- thread-files / thread-replies seams ------------------------------------

// ThreadFilesDriver is the turn-driver seam the thread-files
// routes need (the task-level counterparts of the current-thread
// SendMessageWithFiles). The driver in internal/turns does not
// implement it yet, so WithThreadFiles attaches nothing today.
type ThreadFilesDriver interface {
	// StartTaskWithFiles starts a task whose opening message
	// carries the resolved drafts (empty text allowed when drafts
	// are present), answering the new task. Unknown agent is
	// ErrAgentNotFound; an unknown draft is 404
	// attachment_not_found; a tampered draft file is 400
	// hash_mismatch; no file store is 400 unsupported.
	StartTaskWithFiles(ctx context.Context, agentID, text string, draftIDs []string, clientMessageID string) (Task, error)
	// SendTaskWithFiles sends one message with drafts to a task
	// (idle runs now, busy enqueues with the drafts attached),
	// answering the send receipt.
	SendTaskWithFiles(ctx context.Context, agentID, taskID, text string, draftIDs []string, clientMessageID string) (map[string]any, error)
}

// ThreadReplyDriver is the turn-driver seam the send-reply route
// needs. The driver does not implement it yet (no reply reference
// is persisted on task sends today), so WithThreadReplies attaches
// nothing today.
type ThreadReplyDriver interface {
	// SendTaskReply sends one message to a task carrying
	// replyToMessageId (persisted on the user message, queued
	// deliveries included), answering the send receipt.
	SendTaskReply(ctx context.Context, agentID, taskID, text string, draftIDs []string, replyToMessageID, clientMessageID string) (map[string]any, error)
}

// WithThreadFiles attaches the thread-files handlers and announces
// agent-thread-files-v1 when the driver implements
// ThreadFilesDriver. The routes are already declared in the core
// table (honest 400 until attached). Call it once at startup,
// after NewRouter.
func (r *Router) WithThreadFiles(d TurnDriver) []string {
	if d == nil {
		return nil
	}
	seam, ok := d.(ThreadFilesDriver)
	if !ok {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.routes {
		switch r.routes[i].Pattern {
		case "/v1/agent-threads/start-with-files":
			r.routes[i].Handler = startThreadWithFiles(seam)
		case "/v1/agent-threads/send-with-files":
			r.routes[i].Handler = sendThreadWithFiles(seam)
		}
	}
	r.setAnnouncedLocked(AgentThreadFilesCapability)
	return []string{AgentThreadFilesCapability}
}

// WithThreadReplies attaches POST /v1/agent-threads/send-reply and
// announces agent-thread-replies-v1 when the driver implements
// ThreadReplyDriver. Call it once at startup, after NewRouter.
func (r *Router) WithThreadReplies(d TurnDriver) []string {
	if d == nil {
		return nil
	}
	seam, ok := d.(ThreadReplyDriver)
	if !ok {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == AgentThreadRepliesCapability {
			if def.Announced {
				return []string{AgentThreadRepliesCapability}
			}
			return nil
		}
	}
	r.routes = append(r.routes,
		Route{Method: "POST", Pattern: AgentThreadReplyRoute, Capability: AgentThreadRepliesCapability, Handler: sendThreadReply(seam)},
	)
	r.defs = append(r.defs, CapabilityDef{
		Name:      AgentThreadRepliesCapability,
		Routes:    []RouteRef{{Method: "POST", Path: AgentThreadReplyRoute}},
		Announced: true,
	})
	return []string{AgentThreadRepliesCapability}
}

// decodeThreadFilesFields extracts the shared thread-files fields
// (agent-thread-files-v1.ts message()): text trimmed, at most
// 100_000 UTF-16 units, empty only with drafts; drafts at most
// MaxAttachmentDrafts identifiers.
func decodeThreadFilesFields(raw map[string]json.RawMessage) (text string, drafts []string, err error) {
	drafts, err = decodeDraftIDs(raw)
	if err != nil {
		return "", nil, err
	}
	text, err = decodeTurnTextAllowEmpty(raw, "text")
	if err != nil {
		return "", nil, err
	}
	if text == "" && len(drafts) == 0 {
		return "", nil, errInvalid("text is required when there are no attachments")
	}
	return text, drafts, nil
}

// startThreadWithFiles serves POST /v1/agent-threads/start-with-files
// {agentId, text, attachmentDraftIds, clientMessageId?} -> the new
// task (200, the Bun start-with-files answer).
func startThreadWithFiles(d ThreadFilesDriver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body,
			[]string{"agentId", "text", "attachmentDraftIds"}, []string{"clientMessageId"})
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		text, drafts, err := decodeThreadFilesFields(raw)
		if err != nil {
			return Result{}, err
		}
		task, err := d.StartTaskWithFiles(ctx, agentID, text, drafts, decodeClientMessageID(raw))
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: task}, nil
	}
}

// sendThreadWithFiles serves POST /v1/agent-threads/send-with-files
// {agentId, taskId, text, attachmentDraftIds, clientMessageId?} ->
// the send receipt (202, the Bun send answer).
func sendThreadWithFiles(d ThreadFilesDriver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body,
			[]string{"agentId", "taskId", "text", "attachmentDraftIds"}, []string{"clientMessageId"})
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
		text, drafts, err := decodeThreadFilesFields(raw)
		if err != nil {
			return Result{}, err
		}
		receipt, err := d.SendTaskWithFiles(ctx, agentID, taskID, text, drafts, decodeClientMessageID(raw))
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusAccepted, Body: receipt}, nil
	}
}

// sendThreadReply serves POST /v1/agent-threads/send-reply
// {agentId, taskId, text, attachmentDraftIds, replyToMessageId,
// clientMessageId?} -> the send receipt (202, the Bun answer).
func sendThreadReply(d ThreadReplyDriver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body,
			[]string{"agentId", "taskId", "text", "attachmentDraftIds", "replyToMessageId"}, []string{"clientMessageId"})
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
		replyTo, err := decodeStringField(raw, "replyToMessageId")
		if err != nil {
			return Result{}, err
		}
		text, drafts, err := decodeThreadFilesFields(raw)
		if err != nil {
			return Result{}, err
		}
		receipt, err := d.SendTaskReply(ctx, agentID, taskID, text, drafts, replyTo, decodeClientMessageID(raw))
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusAccepted, Body: receipt}, nil
	}
}

// --- thread-requests seam ----------------------------------------------------

// ThreadAwaitedRequest is one awaited inter-agent reply
// (agent-thread-requests-v1.ts `request`).
type ThreadAwaitedRequest struct {
	MessageID        string `json:"messageId"`
	RecipientAgentID string `json:"recipientAgentId"`
	Status           string `json:"status"` // "queued", "starting" or "running"
}

// ThreadRequestsGroup is one task's awaited requests.
type ThreadRequestsGroup struct {
	TaskID   string                 `json:"taskId"`
	Requests []ThreadAwaitedRequest `json:"requests"`
}

// ThreadRequestsSource is the store seam the thread-requests list
// needs (Bun MailboxStore.awaitedThreadRequests). No store in this
// host implements it yet (the awaited-reply machinery does not
// exist here), so WithThreadRequests attaches nothing today.
type ThreadRequestsSource interface {
	ListThreadRequests(ctx context.Context, agentID string) ([]ThreadRequestsGroup, error)
}

// WithThreadRequests attaches POST /v1/agent-thread-requests/list
// and announces agent-thread-requests-v1 when the store implements
// ThreadRequestsSource. Call it once at startup.
func (r *Router) WithThreadRequests(store Store) []string {
	seam, ok := store.(ThreadRequestsSource)
	if store == nil || !ok {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == AgentThreadRequestsCapability {
			if def.Announced {
				return []string{AgentThreadRequestsCapability}
			}
			return nil
		}
	}
	r.routes = append(r.routes,
		Route{Method: "POST", Pattern: AgentThreadRequestsRoute, Capability: AgentThreadRequestsCapability, Handler: listThreadRequests(store, seam)},
	)
	r.defs = append(r.defs, CapabilityDef{
		Name:      AgentThreadRequestsCapability,
		Routes:    []RouteRef{{Method: "POST", Path: AgentThreadRequestsRoute}},
		Announced: true,
	})
	return []string{AgentThreadRequestsCapability}
}

// listThreadRequests serves POST /v1/agent-thread-requests/list
// {agentId} -> {agentId, threads} (agent-thread-requests-v1.ts).
// An unknown agent answers 404 agent_not_found.
func listThreadRequests(store Store, seam ThreadRequestsSource) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, err := decodeAgentID(req.Body)
		if err != nil {
			return Result{}, err
		}
		if req.HiddenAgents[agentID] {
			return Result{}, ErrAgentNotFound
		}
		if _, err := store.RequireAgent(ctx, agentID); err != nil {
			return Result{}, err
		}
		groups, err := seam.ListThreadRequests(ctx, agentID)
		if err != nil {
			return Result{}, err
		}
		if groups == nil {
			groups = []ThreadRequestsGroup{}
		}
		for i := range groups {
			if groups[i].Requests == nil {
				groups[i].Requests = []ThreadAwaitedRequest{}
			}
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"agentId": agentID,
			"threads": groups,
		}}, nil
	}
}
