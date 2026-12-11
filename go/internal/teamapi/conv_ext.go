// Conversation extensions surface (lane conv2): chat-history-v1,
// conversation-file-search-v1, context-compact-v1, context-reset-v1
// (HTTP routes) plus the six no-route side-projection codecs
// conversation-delta-item-type-v1, history-extent-v1,
// message-client-id-v1, prompt-detail-v1, prompt-multi-select-v1 and
// user-answer-turn-v1 (pure projection producers below).
//
// Contract sources at the fork pin 5221b9a222
// (~/Projetos/openbot-0850/packages/contracts/src/team-protocol/):
//   - chat-history-v1.ts: POST /v1/agent-history/delete {agentId},
//     /v1/channels/context/clear {channelId},
//     /v1/channels/context/compact {channelId},
//     /v1/channels/history/delete {channelId} -> {} (adminRoute empty).
//   - context-compact-v1.ts: POST /v1/agent-context/compact {agentId},
//     /v1/agent-context/compact-task {agentId, taskId} -> {}.
//   - context-reset-v1.ts: POST /v1/agent-context/clear {agentId} -> {}.
//   - conversation-file-search-v1.ts: POST /v1/conversation-files/search
//     {query <=255, cursor <=2048|null, limit?} ->
//     {results <=100 [{agentId, messageId, createdAt <=64, attachment}],
//     nextCursor <=2048|null}; PAGE_LIMIT = 100.
//   - conversation-delta-item-type-v1.ts: withConversationDeltaItemType /
//     withAgentTaskDeltaItemType copy a bounded itemType (INPUT_LIMITS.
//     identifier = 128 UTF-16 units) onto conversation-delta events.
//   - history-extent-v1.ts: olderCount (safe int >= 0) and oldestAt
//     (<= 64 UTF-16 units) merged into pageInfo of conversation pages
//     (GET /v1/agents/{id}/conversation-page, direct page, channel read).
//   - message-client-id-v1.ts: decodeMessageClientId (identifier rule).
//   - prompt-detail-v1.ts: addPromptQuestionDetails copies question
//     `detail` strings (INPUT_LIMITS.promptQuestion = 2000, non-empty)
//     between source and projected trees, depth-capped at 12.
//   - prompt-multi-select-v1.ts: copies multiSelect:true from source
//     questionPrompt questions onto projected ones (invalid flag throws).
//   - user-answer-turn-v1.ts: user-answer-turn-completed events and
//     their turn-completed translation (origin agent, answersUser true).
//
// Bun implementation sources (same pin):
// src/main/team-api/route-chat-history.ts, route-context-compact.ts,
// route-context-reset.ts, route-conversation-files.ts;
// src/backend/agent-service.ts (clearAgentContext ~5541,
// deleteAgentHistory ~5590, compactAgentContext/TaskContext ~5647/5672,
// clearChannelContext/compactChannelContext/deleteChannelHistory via
// channel-service.ts:395-496); search in
// src/backend/database/conversation-queries.ts:635; thread-history
// delete in src/backend/database/conversation-writer.ts:625; channel
// extent in src/backend/channel-store.ts:691.
//
// Announce policy (route + producer + hermetic test, repo invariant):
//   - conversation-file-search-v1: announced when the store implements
//     the ConvExt SQL seam (*SQLStore does). The producer is the Bun
//     query over projection_attachments (rows written by the Bun host
//     surface here; see Risks in docs/lanes/conv2.md).
//   - context-compact-v1 / context-reset-v1: announced only when
//     ConvExtDeps.ContextOps is wired. The Go ACP client has no
//     compaction method today (reset is ResetSession on a per-turn
//     client), so the routes decode, validate and answer the honest
//     flag-off 400 while unwired, exactly like turn_retry.go.
//   - chat-history-v1: announced only when the store seam, a channel
//     store AND the context seam are all wired (all four routes have
//     producers; the channel compact route ends/compacts through the
//     seam). Without a channel store or seam the channel routes answer
//     honest 400 and the capability stays unannounced (the
//     message-delete precedent).
//   - history-extent-v1: announced with the store seam because the
//     extent producers below query the real message/channel stores;
//     merging the fields into the page answers is coordinator wiring
//     in pages.go / channels.go listed in docs/lanes/conv2.md (the
//     fields are optional on the wire, so a client tolerates absence,
//     but the wiring is what makes the announcement true).
//   - The other five side-projections are implemented as pure
//     producers with tests but stay UNANNOUNCED: their application
//     points live in shared files this lane may not edit (the turns
//     event sink emits no conversation-delta events today; prompts
//     carry no detail/multiSelect signal in acp.PendingRequest;
//     ConversationMessage carries no questionPrompt/itemType fields;
//     the user-answer translation rides the daemon event sink). The
//     exact coordinator lines and activation conditions are in
//     docs/lanes/conv2.md (attachment/memory-changes precedent).
//
// Permission mapping (this host has no per-agent ACL): Bun
// requireAgentLevel "manage" (agent history delete) maps to a server
// admin peer or the local socket (the message-delete precedent);
// "chat" (context routes) maps to any visible agent; the channel
// history delete keeps Bun's canAdministerServer gate.
package teamapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Capability names (the pinned *-v1 contracts).
const (
	ConvExtChatHistoryCapability       = "chat-history-v1"
	ConvExtConversationDeltaCapability = "conversation-delta-item-type-v1"
	ConvExtConversationFileSearchCap   = "conversation-file-search-v1"
	ConvExtMessageClientIDCapability   = "message-client-id-v1"
	ConvExtHistoryExtentCapability     = "history-extent-v1"
	ConvExtPromptDetailCapability      = "prompt-detail-v1"
	ConvExtPromptMultiSelectCapability = "prompt-multi-select-v1"
	ConvExtUserAnswerTurnCapability    = "user-answer-turn-v1"
	ConvExtContextCompactCapability    = "context-compact-v1"
	ConvExtContextResetCapability      = "context-reset-v1"
	convExtIdentifierUTF16             = 128
	convExtFileSearchQueryUTF16        = 255
	convExtFileSearchCursorUTF16       = 2048
	convExtFileSearchPageLimit         = 100
	convExtFileSearchDefaultLimit      = 50
	convExtHistoryOldestAtUTF16        = 64
	convExtPromptDetailMaxUTF16        = 2000
	convExtPromptDetailMaxDepth        = 12
	convExtContextResetText            = "Context cleared. A new chat starts here."
	convExtChannelClearPersonName      = "Team member"
)

// ConvExtContextResetItemType is CONTEXT_RESET_ITEM_TYPE
// (ipc-conversation-events.ts): the itemType of the marker message a
// context clear appends.
const ConvExtContextResetItemType = "context-reset"

// Conversation file-search and context route paths (the pinned
// contracts).
const (
	ConvExtAgentHistoryDeleteRoute   = "/v1/agent-history/delete"
	ConvExtChannelContextClearRoute  = "/v1/channels/context/clear"
	ConvExtChannelContextCompact     = "/v1/channels/context/compact"
	ConvExtChannelHistoryDeleteRoute = "/v1/channels/history/delete"
	ConvExtContextCompactRoute       = "/v1/agent-context/compact"
	ConvExtContextCompactTaskRoute   = "/v1/agent-context/compact-task"
	ConvExtContextClearRoute         = "/v1/agent-context/clear"
	ConvExtConversationFilesRoute    = "/v1/conversation-files/search"
)

// convExtAgentTaskReadRoute and convExtChannelReadRoute are the paths
// the prompt-multi-select projections apply to (AGENT_TASKS_ROUTES.read
// and CHANNEL_ROUTES.read in the contracts).
const (
	convExtAgentTaskReadRoute = "/v1/agent-tasks/read"
	convExtChannelReadRoute   = "/v1/channels/read"
)

// Honest refusals (Bun sourceText strings at the pin; 409 in the Bun
// routes for ContextResetBusyError / ContextCompactRefusedError and
// the channel refusal set).
var (
	ErrConvExtWaitClearContext = &Error{Code: "conflict", Message: "Wait for the active turn and queue to finish before starting a new chat.", Status: 409}
	ErrConvExtWaitCompact      = &Error{Code: "conflict", Message: "Wait for the active turn and queue to finish before compacting the context.", Status: 409}
	ErrConvExtWaitDeleteHist   = &Error{Code: "conflict", Message: "Wait for the active turn and queue to finish before deleting the history.", Status: 409}
	ErrConvExtCompactUnavail   = &Error{Code: "conflict", Message: "This agent cannot compact its context now.", Status: 409}
	ErrConvExtContextRefused   = &Error{Code: "conflict", Message: "context operation refused", Status: 409}
	ErrConvExtHistoryForbidden = &Error{Code: "forbidden", Message: "cannot delete another member's history", Status: 403}
	ErrConvExtChanArchived     = &Error{Code: "conflict", Message: "Restore this channel before sending messages or changing tasks.", Status: 409}
	ErrConvExtChanWaitNew      = &Error{Code: "conflict", Message: "Wait until the work in this channel stops, then start a new conversation.", Status: 409}
	ErrConvExtChanWaitCompact  = &Error{Code: "conflict", Message: "Wait until the work in this channel stops, then compact it.", Status: 409}
	ErrConvExtChanWaitDelete   = &Error{Code: "conflict", Message: "Wait until the work in this channel stops, then delete its history.", Status: 409}
	ErrConvExtChanNoSession    = &Error{Code: "conflict", Message: "The members of this channel have no conversation to compact yet. Compact it after a member answers in the channel.", Status: 409}
	ErrConvExtChanCompactUnav  = &Error{Code: "conflict", Message: "No member of this channel can compact its context now. A member must answer in the channel first, and its provider must support compaction.", Status: 409}
	ErrConvExtChanDeleteForbid = &Error{Code: "forbidden", Message: "members cannot delete channel history", Status: 403}
)

// ConvExtContextOps is the ACP seam for context compaction and reset
// (Bun AgentService.compactAgentContext / compactTaskContext /
// clearAgentContext and #compaction.request, plus the members.end
// hooks of clearChannelContext / deleteChannelHistory). The daemon
// wires an adapter over the live ACP clients (per-agent sessions,
// compaction reserve/request state); this lane defines only the seam.
//
// Implementations return ErrConvExtContextRefused (or their own
// *Error) for honest refusals (no provider session, provider cannot
// compact on request, compaction already held); any other error
// answers 500. The routes check the busy state (active turn / queued
// deliveries) before calling, mirroring the Bun pre-checks.
type ConvExtContextOps interface {
	CompactAgentContext(ctx context.Context, agentID, threadID string) error
	CompactTaskContext(ctx context.Context, agentID, taskID, threadID string) error
	ClearAgentContext(ctx context.Context, agentID, threadID string) error
	CompactChannelContext(ctx context.Context, channelID, agentID, threadID string) error
}

// ConvExtDeps is the attach surface for WithConvExt. Channels may be
// nil (the channel history routes then answer honest 400 and
// chat-history-v1 stays unannounced). ContextOps may be nil (compact
// and reset answer honest 400, unannounced). OnChannelChanged fires
// after a successful channel clear/delete with the post-change
// revision; OnAgentChanged fires after an agent history delete (the
// daemon emits agents-changed, Bun listAgents).
type ConvExtDeps struct {
	Channels         *ChannelStore
	ContextOps       ConvExtContextOps
	OnChannelChanged func(channelID string, revision int64)
	OnAgentChanged   func(agentID string)
}

// convExtStore is the narrow SQL seam the routes need. *SQLStore
// implements it with the ConvExt* methods in this file.
type convExtStore interface {
	ConvExtThreadBusy(ctx context.Context, agentID, threadID string) (bool, error)
	ConvExtDeleteThreadHistory(ctx context.Context, agentID, threadID string) error
	ConvExtAppendContextResetMarker(ctx context.Context, agentID, threadID string) (bool, error)
	ConvExtSearchConversationFiles(ctx context.Context, query string, offset, limit int, excludedAgents map[string]bool) (ConvExtFileSearchPage, error)
	ConvExtHistoryExtent(ctx context.Context, threadID string, before *OrderKey) (ConvExtHistoryExtent, error)
}

// WithConvExt attaches the conversation-extension routes and announces
// each capability whose producer is complete (see the file header).
// Without the SQL store seam it attaches nothing and returns nil.
// Call it once at startup. It returns the capability names it
// announced, for the daemon to log.
func (r *Router) WithConvExt(store Store, deps ConvExtDeps) []string {
	seam, ok := store.(convExtStore)
	if store == nil || !ok {
		return nil
	}
	svc := &convExtService{store: store, seam: seam, deps: deps}
	routes := []Route{
		{Method: "POST", Pattern: ConvExtAgentHistoryDeleteRoute, Capability: ConvExtChatHistoryCapability, Handler: svc.agentHistoryDelete},
		{Method: "POST", Pattern: ConvExtChannelContextClearRoute, Capability: ConvExtChatHistoryCapability, Handler: svc.channelContextClear},
		{Method: "POST", Pattern: ConvExtChannelContextCompact, Capability: ConvExtChatHistoryCapability, Handler: svc.channelContextCompact},
		{Method: "POST", Pattern: ConvExtChannelHistoryDeleteRoute, Capability: ConvExtChatHistoryCapability, Handler: svc.channelHistoryDelete},
		{Method: "POST", Pattern: ConvExtContextCompactRoute, Capability: ConvExtContextCompactCapability, Handler: svc.contextCompact},
		{Method: "POST", Pattern: ConvExtContextCompactTaskRoute, Capability: ConvExtContextCompactCapability, Handler: svc.contextCompactTask},
		{Method: "POST", Pattern: ConvExtContextClearRoute, Capability: ConvExtContextResetCapability, Handler: svc.contextClear},
		{Method: "POST", Pattern: ConvExtConversationFilesRoute, Capability: ConvExtConversationFileSearchCap, Handler: svc.conversationFileSearch},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == ConvExtChatHistoryCapability {
			return convExtAnnouncedNames(r.defs)
		}
	}
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(ConvExtChatHistoryCapability, routeRefsOf(routes[:4]))
	r.ensureCapabilityDefLocked(ConvExtContextCompactCapability, routeRefsOf(routes[4:6]))
	r.ensureCapabilityDefLocked(ConvExtContextResetCapability, routeRefsOf(routes[6:7]))
	r.ensureCapabilityDefLocked(ConvExtConversationFileSearchCap, routeRefsOf(routes[7:]))
	// Side-projection deferrals: manifest entries with no routes of
	// their own, unannounced until their application points are wired
	// (history-extent announces below with its store producers).
	for _, name := range []string{
		ConvExtConversationDeltaCapability,
		ConvExtMessageClientIDCapability,
		ConvExtPromptDetailCapability,
		ConvExtPromptMultiSelectCapability,
		ConvExtUserAnswerTurnCapability,
	} {
		r.ensureCapabilityDefLocked(name, nil)
	}
	r.ensureCapabilityDefLocked(ConvExtHistoryExtentCapability, nil)
	r.setAnnouncedLocked(ConvExtConversationFileSearchCap)
	r.setAnnouncedLocked(ConvExtHistoryExtentCapability)
	if deps.ContextOps != nil {
		r.setAnnouncedLocked(ConvExtContextCompactCapability)
		r.setAnnouncedLocked(ConvExtContextResetCapability)
	}
	if deps.Channels != nil && deps.ContextOps != nil {
		r.setAnnouncedLocked(ConvExtChatHistoryCapability)
	}
	return convExtAnnouncedNames(r.defs)
}

// convExtAnnouncedNames lists the conv2 capabilities the manifest
// currently announces (the caller holds the lock).
func convExtAnnouncedNames(defs []CapabilityDef) []string {
	out := []string{}
	for _, def := range defs {
		if !def.Announced {
			continue
		}
		switch def.Name {
		case ConvExtChatHistoryCapability, ConvExtContextCompactCapability,
			ConvExtContextResetCapability, ConvExtConversationFileSearchCap,
			ConvExtHistoryExtentCapability:
			out = append(out, def.Name)
		}
	}
	return out
}

type convExtService struct {
	store Store
	seam  convExtStore
	deps  ConvExtDeps
}

// convExtOpsErr maps a seam failure: *Error values (the refusals)
// pass through; anything else propagates as a plain error (500).
func convExtOpsErr(err error) error {
	if err == nil {
		return nil
	}
	if rpcErr, ok := err.(*Error); ok {
		return rpcErr
	}
	return err
}

// agentHistoryDelete serves POST /v1/agent-history/delete {agentId}
// -> {}: the agent's current thread history is deleted (messages,
// pins, attachments and summaries go; the thread row stays). Bun:
// unknown/hidden 404, then manage-level 403, then the busy refusal.
func (s *convExtService) agentHistoryDelete(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeConvBody(req.Body)
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeConvIdentifier(raw["agentId"], "agentId")
	if err != nil {
		return Result{}, err
	}
	if req.HiddenAgents[agentID] {
		return Result{}, ErrAgentNotFound
	}
	threadID, err := s.store.RequireAgent(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	if !channelPrivileged(req) {
		return Result{}, ErrConvExtHistoryForbidden
	}
	if threadID == "" {
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
	busy, err := s.seam.ConvExtThreadBusy(ctx, agentID, threadID)
	if err != nil {
		return Result{}, err
	}
	if busy {
		return Result{}, ErrConvExtWaitDeleteHist
	}
	if err := s.seam.ConvExtDeleteThreadHistory(ctx, agentID, threadID); err != nil {
		return Result{}, err
	}
	if s.deps.OnAgentChanged != nil {
		s.deps.OnAgentChanged(agentID)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// contextCompact serves POST /v1/agent-context/compact {agentId} -> {}.
func (s *convExtService) contextCompact(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeConvBody(req.Body)
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeConvIdentifier(raw["agentId"], "agentId")
	if err != nil {
		return Result{}, err
	}
	if req.HiddenAgents[agentID] {
		return Result{}, ErrAgentNotFound
	}
	threadID, err := s.store.RequireAgent(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	if s.deps.ContextOps == nil {
		return Result{}, errUnsupported("Compacting the context is not supported by this connection.")
	}
	if threadID == "" {
		return Result{}, ErrConvExtCompactUnavail
	}
	busy, err := s.seam.ConvExtThreadBusy(ctx, agentID, threadID)
	if err != nil {
		return Result{}, err
	}
	if busy {
		return Result{}, ErrConvExtWaitCompact
	}
	if err := convExtOpsErr(s.deps.ContextOps.CompactAgentContext(ctx, agentID, threadID)); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// contextCompactTask serves POST /v1/agent-context/compact-task
// {agentId, taskId} -> {}.
func (s *convExtService) contextCompactTask(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeConvBody(req.Body)
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeConvIdentifier(raw["agentId"], "agentId")
	if err != nil {
		return Result{}, err
	}
	taskID, err := decodeConvIdentifier(raw["taskId"], "taskId")
	if err != nil {
		return Result{}, err
	}
	if req.HiddenAgents[agentID] {
		return Result{}, ErrAgentNotFound
	}
	threadID, err := s.store.ResolveTaskThread(ctx, agentID, taskID)
	if err != nil {
		return Result{}, err
	}
	if s.deps.ContextOps == nil {
		return Result{}, errUnsupported("Compacting the context is not supported by this connection.")
	}
	busy, err := s.seam.ConvExtThreadBusy(ctx, agentID, threadID)
	if err != nil {
		return Result{}, err
	}
	if busy {
		return Result{}, ErrConvExtWaitCompact
	}
	if err := convExtOpsErr(s.deps.ContextOps.CompactTaskContext(ctx, agentID, taskID, threadID)); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// contextClear serves POST /v1/agent-context/clear {agentId} -> {}:
// appends the context-reset marker (unless the last message already
// is one or the thread is empty, the Bun snapshot rules) and ends the
// ACP thread context through the seam.
func (s *convExtService) contextClear(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeConvBody(req.Body)
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeConvIdentifier(raw["agentId"], "agentId")
	if err != nil {
		return Result{}, err
	}
	if req.HiddenAgents[agentID] {
		return Result{}, ErrAgentNotFound
	}
	threadID, err := s.store.RequireAgent(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	if s.deps.ContextOps == nil {
		return Result{}, errUnsupported("Starting a new chat is not supported by this connection.")
	}
	if threadID == "" {
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
	busy, err := s.seam.ConvExtThreadBusy(ctx, agentID, threadID)
	if err != nil {
		return Result{}, err
	}
	if busy {
		return Result{}, ErrConvExtWaitClearContext
	}
	if _, err := s.seam.ConvExtAppendContextResetMarker(ctx, agentID, threadID); err != nil {
		return Result{}, err
	}
	if err := convExtOpsErr(s.deps.ContextOps.ClearAgentContext(ctx, agentID, threadID)); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// convExtChannelPreamble decodes one channel history/context body and
// resolves the visible channel (Bun: unknown channel 404, invisible
// channel 404). The channel-store and context-seam gates run before
// the channel load (Bun checks the capability first).
func (s *convExtService) convExtChannelPreamble(ctx context.Context, req Request) (*Channel, []ConvExtChannelContext, error) {
	raw, err := decodeConvBody(req.Body)
	if err != nil {
		return nil, nil, err
	}
	channelID, err := decodeConvIdentifier(raw["channelId"], "channelId")
	if err != nil {
		return nil, nil, err
	}
	if s.deps.Channels == nil {
		return nil, nil, errUnsupported("Channel chats are not supported by this connection.")
	}
	if s.deps.ContextOps == nil {
		return nil, nil, errUnsupported("Channel context is not supported by this connection.")
	}
	channel, found, err := s.deps.Channels.Get(ctx, channelID)
	if err != nil {
		return nil, nil, err
	}
	if !found || !channelVisibleTo(req, channel) {
		return nil, nil, ErrChannelNotFound
	}
	contexts, err := s.deps.Channels.ConvExtContexts(ctx, channelID)
	if err != nil {
		return nil, nil, err
	}
	return channel, contexts, nil
}

// convExtChannelBusy reports whether any member context of the
// channel has an active turn (Bun #channelSessionBusy over the
// working snapshot / readActiveTurnId; the compaction-hold half rides
// the seam's own refusal here).
func (s *convExtService) convExtChannelBusy(ctx context.Context, contexts []ConvExtChannelContext) (bool, error) {
	for _, ref := range contexts {
		busy, err := s.seam.ConvExtThreadBusy(ctx, ref.AgentID, ref.ThreadID)
		if err != nil {
			return false, err
		}
		if busy {
			return true, nil
		}
	}
	return false, nil
}

// convExtChannelIdle reports whether no channel task is running
// (Bun #requireIdle over tasks/assignments; this host's task mirror
// is the task_counts running half).
func (s *convExtService) convExtChannelIdle(ctx context.Context, channelID string) (bool, error) {
	running, _, err := s.deps.Channels.taskCounts(ctx, channelID)
	if err != nil {
		return false, err
	}
	return running == 0, nil
}

// channelContextClear serves POST /v1/channels/context/clear
// {channelId} -> {}.
func (s *convExtService) channelContextClear(ctx context.Context, req Request) (Result, error) {
	channel, contexts, err := s.convExtChannelPreamble(ctx, req)
	if err != nil {
		return Result{}, err
	}
	if channel.Archived {
		return Result{}, ErrConvExtChanArchived
	}
	idle, err := s.convExtChannelIdle(ctx, channel.ID)
	if err != nil {
		return Result{}, err
	}
	if !idle {
		return Result{}, ErrConvExtChanWaitNew
	}
	busy, err := s.convExtChannelBusy(ctx, contexts)
	if err != nil {
		return Result{}, err
	}
	if busy {
		return Result{}, ErrConvExtChanWaitNew
	}
	personID := convMemberID(req)
	revision, needsEnd, err := s.deps.Channels.ConvExtClearChannelContext(ctx, channel.ID, personID, convExtChannelClearPersonName)
	if err != nil {
		return Result{}, err
	}
	if needsEnd {
		for _, ref := range contexts {
			if err := convExtOpsErr(s.deps.ContextOps.ClearAgentContext(ctx, ref.AgentID, ref.ThreadID)); err != nil {
				return Result{}, err
			}
		}
	}
	if s.deps.OnChannelChanged != nil {
		s.deps.OnChannelChanged(channel.ID, revision)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// channelContextCompact serves POST /v1/channels/context/compact
// {channelId} -> {}. At least one member context must compact
// through the seam (Bun reserves sessions, then requests compaction
// for each; a run with no reservation answers the 409 refusal).
func (s *convExtService) channelContextCompact(ctx context.Context, req Request) (Result, error) {
	channel, contexts, err := s.convExtChannelPreamble(ctx, req)
	if err != nil {
		return Result{}, err
	}
	if channel.Archived {
		return Result{}, ErrConvExtChanArchived
	}
	if len(contexts) == 0 {
		return Result{}, ErrConvExtChanNoSession
	}
	idle, err := s.convExtChannelIdle(ctx, channel.ID)
	if err != nil {
		return Result{}, err
	}
	if !idle {
		return Result{}, ErrConvExtChanWaitCompact
	}
	busy, err := s.convExtChannelBusy(ctx, contexts)
	if err != nil {
		return Result{}, err
	}
	if busy {
		return Result{}, ErrConvExtChanWaitCompact
	}
	var firstRefusal error
	compacted := 0
	for _, ref := range contexts {
		err := s.deps.ContextOps.CompactChannelContext(ctx, channel.ID, ref.AgentID, ref.ThreadID)
		if err == nil {
			compacted++
			continue
		}
		if firstRefusal == nil {
			firstRefusal = err
		}
	}
	if compacted == 0 {
		if rpcErr, ok := firstRefusal.(*Error); ok {
			return Result{}, rpcErr
		}
		return Result{}, ErrConvExtChanCompactUnav
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// channelHistoryDelete serves POST /v1/channels/history/delete
// {channelId} -> {} (admin only, Bun membersCannotDeleteChannelHistory).
func (s *convExtService) channelHistoryDelete(ctx context.Context, req Request) (Result, error) {
	channel, contexts, err := s.convExtChannelPreamble(ctx, req)
	if err != nil {
		return Result{}, err
	}
	if channel.Archived {
		return Result{}, ErrConvExtChanArchived
	}
	if !channelPrivileged(req) {
		return Result{}, ErrConvExtChanDeleteForbid
	}
	idle, err := s.convExtChannelIdle(ctx, channel.ID)
	if err != nil {
		return Result{}, err
	}
	if !idle {
		return Result{}, ErrConvExtChanWaitDelete
	}
	busy, err := s.convExtChannelBusy(ctx, contexts)
	if err != nil {
		return Result{}, err
	}
	if busy {
		return Result{}, ErrConvExtChanWaitDelete
	}
	revision, err := s.deps.Channels.ConvExtDeleteChannelHistory(ctx, channel.ID)
	if err != nil {
		return Result{}, err
	}
	for _, ref := range contexts {
		if err := s.seam.ConvExtDeleteThreadHistory(ctx, ref.AgentID, ref.ThreadID); err != nil {
			return Result{}, err
		}
		if err := convExtOpsErr(s.deps.ContextOps.ClearAgentContext(ctx, ref.AgentID, ref.ThreadID)); err != nil {
			return Result{}, err
		}
	}
	if s.deps.OnChannelChanged != nil {
		s.deps.OnChannelChanged(channel.ID, revision)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// conversationFileSearch serves POST /v1/conversation-files/search
// {query, cursor, limit?} -> {results, nextCursor} (Bun
// route-conversation-files.ts): query is a required string of at most
// 255 UTF-16 units (empty allowed), cursor a nullable string of at
// most 2048, limit a number clamped to 1..100 (default 50; a
// non-number rides the default, a non-integer reaches the store
// limit check and fails there, both Bun parity).
func (s *convExtService) conversationFileSearch(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeConvBody(req.Body)
	if err != nil {
		return Result{}, err
	}
	queryRaw, ok := raw["query"]
	if !ok || string(queryRaw) == "null" {
		return Result{}, errInvalid("query is required")
	}
	var query string
	if err := json.Unmarshal(queryRaw, &query); err != nil {
		return Result{}, errInvalid("query is required")
	}
	if utf16Len(query) > convExtFileSearchQueryUTF16 {
		return Result{}, errInvalid("query is too long")
	}
	offset := 0
	if cursorRaw, present := raw["cursor"]; present && string(cursorRaw) != "null" && string(cursorRaw) != `""` {
		var cursor string
		if err := json.Unmarshal(cursorRaw, &cursor); err != nil {
			return Result{}, errInvalid("cursor must be a string")
		}
		if utf16Len(cursor) > convExtFileSearchCursorUTF16 {
			return Result{}, errInvalid("cursor is too long")
		}
		decoded, err := convExtDecodeSearchCursor(cursor)
		if err != nil {
			return Result{}, err
		}
		offset = decoded
	}
	limit := convExtFileSearchDefaultLimit
	if limitRaw, present := raw["limit"]; present && string(limitRaw) != "null" {
		var num json.Number
		if err := json.Unmarshal(limitRaw, &num); err == nil {
			value, err := num.Float64()
			if err != nil {
				return Result{}, err
			}
			if value != float64(int64(value)) {
				// Bun: the route clamps the float, the store page
				// limit then rejects the non-integer.
				return Result{}, fmt.Errorf("the conversation page limit is invalid")
			}
			limit = int(value)
			if limit < 1 {
				limit = 1
			}
			if limit > convExtFileSearchPageLimit {
				limit = convExtFileSearchPageLimit
			}
		}
	}
	page, err := s.seam.ConvExtSearchConversationFiles(ctx, query, offset, limit, req.HiddenAgents)
	if err != nil {
		return Result{}, err
	}
	if page.Results == nil {
		page.Results = []ConvExtFileSearchResult{}
	}
	return Result{Status: http.StatusOK, Body: page}, nil
}

// --- wire shapes ------------------------------------------------------------

// ConvExtAttachmentSummary is the attachment object of a file-search
// result (the contract's attachment fields). Size rides verbatim from
// the stored metadata so integer sizes stay integers on the wire.
type ConvExtAttachmentSummary struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Size        json.RawMessage `json:"size"`
	Kind        string          `json:"kind"`
	MimeType    string          `json:"mimeType"`
	PreviewKind string          `json:"previewKind"`
	PreviewURL  *string         `json:"previewUrl"`
	Width       *int64          `json:"width,omitempty"`
	Height      *int64          `json:"height,omitempty"`
	Thumbhash   *string         `json:"thumbhash,omitempty"`
}

// ConvExtFileSearchResult is one conversation-file-search-v1 result.
type ConvExtFileSearchResult struct {
	AgentID    string                   `json:"agentId"`
	MessageID  string                   `json:"messageId"`
	CreatedAt  string                   `json:"createdAt"`
	Attachment ConvExtAttachmentSummary `json:"attachment"`
}

// ConvExtFileSearchPage is the conversation-file-search-v1 answer.
type ConvExtFileSearchPage struct {
	Results    []ConvExtFileSearchResult `json:"results"`
	NextCursor *string                   `json:"nextCursor"`
}

// ConvExtHistoryExtent is the older-history extent of one page
// (history-extent-v1): the count of rows older than the page's first
// row and the thread's oldest createdAt. OlderCount rides the wire
// only when > 0 at the pageInfo merge (Bun); OldestAt rides when set.
type ConvExtHistoryExtent struct {
	OlderCount int64
	OldestAt   *string
}

// ConvExtChannelContext is one member-agent thread of a channel
// (projection_channel_contexts).
type ConvExtChannelContext struct {
	AgentID  string `json:"agentId"`
	ThreadID string `json:"threadId"`
}

// --- SQLStore: busy, thread-history delete, reset marker -------------------

// ConvExtThreadBusy reports whether the thread cannot start a
// context operation: an active turn is recorded, or the queue mirror
// holds a queued/starting/running delivery in the thread (Bun:
// workingSnapshot.activeTurnId / readActiveTurnId plus the mailbox
// unfinished-delivery check over what this host mirrors).
func (s *SQLStore) ConvExtThreadBusy(ctx context.Context, agentID, threadID string) (bool, error) {
	if threadID == "" {
		return false, nil
	}
	_, activeTurnID, err := s.ThreadMeta(ctx, agentID, threadID)
	if err != nil {
		return false, err
	}
	if activeTurnID != nil && *activeTurnID != "" {
		return true, nil
	}
	if !s.tableExists(ctx, "projection_queue_deliveries") {
		return false, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT 1 AS found FROM projection_queue_deliveries
		 WHERE thread_id = ? AND status IN ('queued', 'starting', 'running') LIMIT 1`,
		threadID)
	if err != nil {
		if isNoSuchTable(err) {
			return false, nil
		}
		return false, err
	}
	return len(rows) > 0, nil
}

// ConvExtDeleteThreadHistory deletes one thread's history in place
// (Bun deleteThreadHistory in conversation-writer.ts): messages,
// pins, thread attachments and summaries go, read cursors reset to
// null, the deleted ids are recorded when the log table exists, and
// the thread revision bumps by one. The thread row itself stays.
func (s *SQLStore) ConvExtDeleteThreadHistory(ctx context.Context, agentID, threadID string) error {
	hasDeletedLog := s.tableExists(ctx, "projection_deleted_thread_messages")
	hasPins := s.tableExists(ctx, "projection_pinned_thread_messages")
	hasReads := s.tableExists(ctx, "projection_thread_reads")
	hasSummaries := s.tableExists(ctx, "projection_thread_summaries")
	hasAttachments := s.tableExists(ctx, "projection_attachments")
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if hasDeletedLog {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO projection_deleted_thread_messages (thread_id, message_id, deleted_at)
			 SELECT thread_id, message_id, ? FROM projection_thread_messages WHERE thread_id = ?`,
			nowRFC3339Millis(), threadID); err != nil {
			return err
		}
	}
	if hasPins {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM projection_pinned_thread_messages WHERE thread_id = ?", threadID); err != nil {
			return err
		}
	}
	if hasReads {
		if _, err := tx.ExecContext(ctx,
			"UPDATE projection_thread_reads SET through_message_id = NULL WHERE thread_id = ?", threadID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM projection_thread_messages WHERE thread_id = ?", threadID); err != nil {
		return err
	}
	if hasSummaries {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM projection_thread_summaries WHERE thread_id = ?", threadID); err != nil {
			return err
		}
	}
	if hasAttachments {
		// Bun deleteThreadAttachments: owner_id in
		// [threadId+":", threadId+";") covers "<thread>:<message>".
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM projection_attachments WHERE owner_kind = 'thread-message' AND owner_id >= ? AND owner_id < ?",
			threadID+":", threadID+";"); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE projection_threads SET last_event_sequence = last_event_sequence + 1, updated_at = ? WHERE thread_id = ?",
		nowRFC3339Millis(), threadID); err != nil {
		return err
	}
	return tx.Commit()
}

// convExtIsContextResetMarkerRow mirrors isContextResetMarker over a
// stored row: system author, completed, itemType context-reset, and
// source system when the stored JSON carries one (Go-written rows
// have no source key; Bun-written marker rows do).
func convExtIsContextResetMarkerRow(row MessageRow) bool {
	if row.Author != "system" || row.Status != "completed" {
		return false
	}
	var parsed struct {
		ItemType string `json:"itemType"`
		Source   string `json:"source"`
	}
	if row.MessageJSON != "" {
		_ = json.Unmarshal([]byte(row.MessageJSON), &parsed)
	}
	return parsed.ItemType == ConvExtContextResetItemType && (parsed.Source == "" || parsed.Source == "system")
}

// ConvExtAppendContextResetMarker appends the context-reset marker
// to the thread unless the newest message already is one, and
// reports whether it appended (Bun clearAgentContext: an empty
// thread appends nothing either). The marker is a system message
// with the Bun context-cleared text.
func (s *SQLStore) ConvExtAppendContextResetMarker(ctx context.Context, agentID, threadID string) (bool, error) {
	rows, err := s.ListMessages(ctx, threadID, nil, 1)
	if err != nil {
		return false, err
	}
	if len(rows) == 0 {
		return false, nil
	}
	if convExtIsContextResetMarkerRow(rows[0]) {
		return false, nil
	}
	if err := s.InsertMessage(ctx, threadID, "context-reset-"+newUUID(), "", "system", "completed", ConvExtContextResetItemType, convExtContextResetText); err != nil {
		return false, err
	}
	return true, nil
}

// --- SQLStore: conversation file search ------------------------------------

// convExtEncodeSearchCursor renders the Bun search cursor:
// base64url(JSON {version:1, offset}) without padding.
func convExtEncodeSearchCursor(offset int) string {
	body := fmt.Sprintf(`{"version":1,"offset":%d}`, offset)
	return base64.RawURLEncoding.EncodeToString([]byte(body))
}

// convExtDecodeSearchCursor validates a search cursor (Bun
// decodeSearchCursor): an object with version 1 and a safe
// non-negative integer offset. Any failure is the Bun throw, which
// the route surfaces as a 500.
func convExtDecodeSearchCursor(value string) (int, error) {
	invalid := fmt.Errorf("the conversation search cursor is invalid")
	body, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		body, err = base64.URLEncoding.DecodeString(value)
		if err != nil {
			return 0, invalid
		}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return 0, invalid
	}
	var version json.Number
	if err := json.Unmarshal(fields["version"], &version); err != nil || version.String() != "1" {
		return 0, invalid
	}
	var offset json.Number
	if err := json.Unmarshal(fields["offset"], &offset); err != nil {
		return 0, invalid
	}
	value64, err := offset.Int64()
	if err != nil || value64 < 0 {
		return 0, invalid
	}
	return int(value64), nil
}

// convExtParseAttachmentSummary validates one stored attachment
// metadata value (isAttachmentSummary in ipc-attachments.ts).
// Invalid metadata drops the result row, never the page.
func convExtParseAttachmentSummary(raw string) (ConvExtAttachmentSummary, bool) {
	var out ConvExtAttachmentSummary
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil || fields == nil {
		return out, false
	}
	strField := func(key string, maxUTF16 int) (string, bool) {
		encoded, ok := fields[key]
		if !ok || string(encoded) == "null" {
			return "", false
		}
		var value string
		if err := json.Unmarshal(encoded, &value); err != nil || utf16Len(value) > maxUTF16 {
			return "", false
		}
		return value, true
	}
	id, ok := strField("id", convExtIdentifierUTF16)
	if !ok || id == "" {
		return out, false
	}
	name, ok := strField("name", 255)
	if !ok {
		return out, false
	}
	sizeRaw, present := fields["size"]
	if !present || string(sizeRaw) == "null" {
		return out, false
	}
	var size float64
	if err := json.Unmarshal(sizeRaw, &size); err != nil || size < 0 {
		return out, false
	}
	kind, ok := strField("kind", 255)
	if !ok || (kind != "image" && kind != "file") {
		return out, false
	}
	mimeType, ok := strField("mimeType", 255)
	if !ok {
		return out, false
	}
	previewKind, ok := strField("previewKind", 255)
	if !ok {
		return out, false
	}
	switch previewKind {
	case "image", "pdf", "text", "none":
	default:
		return out, false
	}
	previewRaw, present := fields["previewUrl"]
	if !present {
		return out, false
	}
	var previewURL *string
	if string(previewRaw) != "null" {
		var value string
		if err := json.Unmarshal(previewRaw, &value); err != nil || utf16Len(value) > 2048 {
			return out, false
		}
		previewURL = &value
	}
	var width, height *int64
	for key, dst := range map[string]**int64{"width": &width, "height": &height} {
		encoded, present := fields[key]
		if !present {
			continue
		}
		if string(encoded) == "null" {
			return out, false
		}
		var num json.Number
		if err := json.Unmarshal(encoded, &num); err != nil {
			return out, false
		}
		value, err := num.Int64()
		if err != nil || value <= 0 || value > 100000 {
			return out, false
		}
		*dst = &value
	}
	var thumbhash *string
	if encoded, present := fields["thumbhash"]; present {
		var value string
		if err := json.Unmarshal(encoded, &value); err != nil || !IsAttachmentThumbhash(value) {
			return out, false
		}
		thumbhash = &value
	}
	out = ConvExtAttachmentSummary{
		ID: id, Name: name, Size: json.RawMessage(sizeRaw), Kind: kind,
		MimeType: mimeType, PreviewKind: previewKind, PreviewURL: previewURL,
		Width: width, Height: height, Thumbhash: thumbhash,
	}
	return out, true
}

// ConvExtSearchConversationFiles searches thread-message attachments
// by name (Bun ConversationQueries.searchConversationFiles): the
// query is trimmed, whitespace-collapsed and lowercased, matched as
// a LIKE pre-filter over the attachment name with an in-Go collapsed
// containment check (the SearchMessages precedent for the UDFs the
// Bun host registers), queued/cancelled deliveries and side threads
// (channel contexts and every projection_agent_threads registry
// thread, the Bun SIDE_THREAD_EXCLUSION) excluded, hidden agents
// excluded, newest first. Rows whose metadata fails the attachment
// summary validation drop out after paging, Bun parity.
func (s *SQLStore) ConvExtSearchConversationFiles(ctx context.Context, query string, offset, limit int, excludedAgents map[string]bool) (ConvExtFileSearchPage, error) {
	page := ConvExtFileSearchPage{Results: []ConvExtFileSearchResult{}}
	if limit < 1 {
		limit = 1
	}
	if limit > convExtFileSearchPageLimit {
		limit = convExtFileSearchPageLimit
	}
	normalized := strings.ToLower(collapseWhitespace(query))
	hasChannels := s.tableExists(ctx, "projection_channel_contexts")
	hasRegistry := s.tableExists(ctx, "projection_agent_threads")
	var b strings.Builder
	b.WriteString(`SELECT thread.agent_id AS agent_id, message.message_id AS message_id,
		attachment.created_at AS created_at, attachment.metadata_json AS metadata_json,
		attachment.name AS attachment_name
		FROM projection_attachments attachment
		JOIN projection_threads thread
		  ON thread.thread_id = substr(attachment.owner_id, 1, instr(attachment.owner_id, ':') - 1)
		JOIN projection_thread_messages message
		  ON message.thread_id = thread.thread_id
		 AND message.message_id = substr(attachment.owner_id, instr(attachment.owner_id, ':') + 1)
		WHERE attachment.owner_kind = 'thread-message'
		  AND instr(attachment.owner_id, ':') > 1
		  AND COALESCE(json_extract(message.message_json, '$.delivery.status'), '') NOT IN ('queued', 'cancelled')`)
	args := []any{}
	if normalized != "" {
		b.WriteString(" AND LOWER(attachment.name) LIKE ? ESCAPE '\\'")
		args = append(args, "%"+escapeLike(normalized)+"%")
	}
	if hasChannels {
		b.WriteString(" AND message.thread_id NOT IN (SELECT thread_id FROM projection_channel_contexts)")
	}
	if hasRegistry {
		b.WriteString(" AND message.thread_id NOT IN (SELECT thread_id FROM projection_agent_threads)")
	}
	if len(excludedAgents) > 0 {
		ids := make([]string, 0, len(excludedAgents))
		for id := range excludedAgents {
			ids = append(ids, id)
		}
		placeholders := make([]string, 0, len(ids))
		for _, id := range ids {
			placeholders = append(placeholders, "?")
			args = append(args, id)
		}
		b.WriteString(" AND thread.agent_id NOT IN (" + strings.Join(placeholders, ",") + ")")
	}
	b.WriteString(" ORDER BY attachment.created_at DESC, attachment.attachment_id DESC LIMIT ? OFFSET ?")
	args = append(args, limit+1, offset)
	rows, err := s.db.Query(ctx, b.String(), args...)
	if err != nil {
		if isNoSuchTable(err) {
			return page, nil
		}
		return page, err
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	for _, row := range rows {
		if normalized != "" {
			name := strings.ToLower(collapseWhitespace(rowString(row, "attachment_name")))
			if !strings.Contains(name, normalized) {
				continue
			}
		}
		summary, ok := convExtParseAttachmentSummary(rowString(row, "metadata_json"))
		if !ok {
			continue
		}
		page.Results = append(page.Results, ConvExtFileSearchResult{
			AgentID:    rowString(row, "agent_id"),
			MessageID:  rowString(row, "message_id"),
			CreatedAt:  rowString(row, "created_at"),
			Attachment: summary,
		})
	}
	if hasMore {
		cursor := convExtEncodeSearchCursor(offset + limit)
		page.NextCursor = &cursor
	}
	return page, nil
}

// --- SQLStore: history extent ----------------------------------------------

// ConvExtHistoryExtent computes the page extent of one thread (Bun
// #conversationRowsBefore): OlderCount counts every stored row older
// than the before key (nil = no older rows counted), OldestAt is the
// thread's oldest created_at. The Bun marker exclusions (routine /
// hosted-site / setting-link noise keys on peer capabilities) are
// not modeled in the Go page path today, the same divergence
// conversation_unread.go records for its read filter.
func (s *SQLStore) ConvExtHistoryExtent(ctx context.Context, threadID string, before *OrderKey) (ConvExtHistoryExtent, error) {
	extent := ConvExtHistoryExtent{}
	if threadID == "" {
		return extent, nil
	}
	if before != nil {
		rows, err := s.db.Query(ctx,
			"SELECT COUNT(*) AS n FROM projection_thread_messages WHERE thread_id = ? AND ("+pageOrderKey+") < (?, ?, ?, ?, ?, ?, ?)",
			threadID, before.GroupStart, before.GroupFirst, before.GroupID, before.TurnRank, before.CreatedAt, before.Ordinal, before.MessageID)
		if err != nil {
			if isNoSuchTable(err) {
				return extent, nil
			}
			return extent, err
		}
		if len(rows) > 0 {
			extent.OlderCount = rowInt(rows[0], "n")
		}
	}
	rows, err := s.db.Query(ctx,
		"SELECT created_at FROM projection_thread_messages WHERE thread_id = ? ORDER BY created_at ASC, ordinal ASC, message_id ASC LIMIT 1",
		threadID)
	if err != nil {
		if isNoSuchTable(err) {
			return extent, nil
		}
		return extent, err
	}
	if len(rows) > 0 {
		if at := rowString(rows[0], "created_at"); at != "" {
			extent.OldestAt = &at
		}
	}
	return extent, nil
}

// --- ChannelStore: contexts, clear, delete, extent -------------------------

// ConvExtContexts lists the member-agent threads of a channel
// (Bun ChannelStore.contexts, ORDER BY agent_id).
func (s *ChannelStore) ConvExtContexts(ctx context.Context, channelID string) ([]ConvExtChannelContext, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		"SELECT agent_id, thread_id FROM projection_channel_contexts WHERE channel_id = ? ORDER BY agent_id",
		channelID)
	if err != nil {
		return nil, err
	}
	contexts := make([]ConvExtChannelContext, 0, len(rows))
	for _, row := range rows {
		contexts = append(contexts, ConvExtChannelContext{
			AgentID:  rowString(row, "agent_id"),
			ThreadID: rowString(row, "thread_id"),
		})
	}
	return contexts, nil
}

// convExtChannelSummaryRead reads the summary row (version, through
// sequence); a missing row reads as version 0 / through 0 (the Bun
// summary() default).
func (s *ChannelStore) convExtChannelSummaryRead(ctx context.Context, channelID string) (int64, int64, error) {
	rows, err := s.db.Query(ctx,
		"SELECT version, through_sequence FROM projection_channel_summaries WHERE channel_id = ? LIMIT 1",
		channelID)
	if err != nil {
		if isNoSuchTable(err) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	if len(rows) == 0 {
		return 0, 0, nil
	}
	return rowInt(rows[0], "version"), rowInt(rows[0], "through_sequence"), nil
}

const convExtChannelSummaryUpsert = `INSERT INTO projection_channel_summaries VALUES (?, ?, ?, ?)
	ON CONFLICT(channel_id) DO UPDATE SET version = excluded.version, through_sequence = excluded.through_sequence, text = excluded.text`

// convExtChannelMarker is the stored channel message JSON slice the
// clear route inspects (the message half of a ChannelMessage entry).
type convExtChannelMarkerProbe struct {
	Message struct {
		Author   string `json:"author"`
		Source   string `json:"source"`
		Status   string `json:"status"`
		ItemType string `json:"itemType"`
	} `json:"message"`
}

// ConvExtClearChannelContext applies the channel context clear
// (Bun ChannelService.clearContext over the store): with no shown
// message nothing happens and the member contexts are not ended; a
// trailing context-reset marker only advances the summary through
// sequence; otherwise a marker message is appended, the channel
// revision bumps and the summary resets (version + 1, text "").
// It returns the post-change revision and whether the member
// contexts must end (the handler runs the seam ends).
func (s *ChannelStore) ConvExtClearChannelContext(ctx context.Context, channelID, personID, personName string) (int64, bool, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return 0, false, err
	}
	channel, found, err := s.Get(ctx, channelID)
	if err != nil {
		return 0, false, err
	}
	if !found {
		return 0, false, ErrChannelNotFound
	}
	rows, err := s.db.Query(ctx,
		"SELECT sequence, message_json FROM projection_channel_messages WHERE channel_id = ? AND "+shownMessageSQL+" ORDER BY sequence DESC, message_id DESC LIMIT 1",
		channelID)
	if err != nil {
		return 0, false, err
	}
	if len(rows) == 0 {
		return channel.Revision, false, nil
	}
	summaryVersion, summaryThrough, err := s.convExtChannelSummaryRead(ctx, channelID)
	if err != nil {
		return 0, false, err
	}
	lastSequence := rowInt(rows[0], "sequence")
	var probe convExtChannelMarkerProbe
	_ = json.Unmarshal([]byte(rowString(rows[0], "message_json")), &probe)
	isMarker := probe.Message.Author == "system" && probe.Message.Source == "system" &&
		probe.Message.Status == "completed" && probe.Message.ItemType == ConvExtContextResetItemType
	if isMarker {
		if summaryThrough >= lastSequence {
			return channel.Revision, true, nil
		}
		tx, err := s.db.SQL.BeginTx(ctx, nil)
		if err != nil {
			return 0, false, err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, convExtChannelSummaryUpsert, channelID, summaryVersion+1, lastSequence, ""); err != nil {
			return 0, false, err
		}
		if err := tx.Commit(); err != nil {
			return 0, false, err
		}
		return channel.Revision, true, nil
	}
	stored, err := s.storedSequence(ctx, channelID)
	if err != nil {
		return 0, false, err
	}
	markerID := "context-reset-" + newUUID()
	sequence := stored + 1
	entry, err := json.Marshal(map[string]any{
		"id":         markerID,
		"channelId":  channelID,
		"taskId":     nil,
		"author":     map[string]any{"kind": "member", "id": personID, "name": personName},
		"sequence":   sequence,
		"superseded": false,
		"message": map[string]any{
			"id":        markerID,
			"text":      convExtContextResetText,
			"author":    "system",
			"source":    "system",
			"createdAt": nowRFC3339Millis(),
			"status":    "completed",
			"itemType":  ConvExtContextResetItemType,
		},
	})
	if err != nil {
		return 0, false, err
	}
	channel.Revision++
	encoded, err := json.Marshal(channel)
	if err != nil {
		return 0, false, err
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO projection_channel_messages (channel_id, message_id, sequence, message_json) VALUES (?, ?, ?, ?)",
		channelID, markerID, sequence, string(entry)); err != nil {
		return 0, false, err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE projection_channels SET channel_json = ? WHERE channel_id = ?",
		string(encoded), channelID); err != nil {
		return 0, false, err
	}
	if _, err := tx.ExecContext(ctx, convExtChannelSummaryUpsert, channelID, summaryVersion+1, sequence, ""); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return channel.Revision, true, nil
}

// ConvExtDeleteChannelHistory tombstones every shown channel message
// and resets the summary (Bun ChannelStore.deleteHistory): revision
// + 1, summary version + 1 through the stored sequence with empty
// text; an empty channel (stored sequence 0) is a no-op. The member
// thread histories and context ends stay with the handler. It
// returns the post-change revision.
func (s *ChannelStore) ConvExtDeleteChannelHistory(ctx context.Context, channelID string) (int64, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return 0, err
	}
	channel, found, err := s.Get(ctx, channelID)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, ErrChannelNotFound
	}
	through, err := s.storedSequence(ctx, channelID)
	if err != nil {
		return 0, err
	}
	if through == 0 {
		return channel.Revision, nil
	}
	summaryVersion, _, err := s.convExtChannelSummaryRead(ctx, channelID)
	if err != nil {
		return 0, err
	}
	rows, err := s.db.Query(ctx,
		"SELECT message_id, message_json FROM projection_channel_messages WHERE channel_id = ? AND "+shownMessageSQL,
		channelID)
	if err != nil {
		return 0, err
	}
	type tombstone struct {
		id   string
		body string
	}
	tombs := make([]tombstone, 0, len(rows))
	for _, row := range rows {
		body, err := channelMessageTombstone(rowString(row, "message_json"))
		if err != nil {
			return 0, err
		}
		tombs = append(tombs, tombstone{id: rowString(row, "message_id"), body: string(body)})
	}
	channel.Revision++
	encoded, err := json.Marshal(channel)
	if err != nil {
		return 0, err
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, t := range tombs {
		if _, err := tx.ExecContext(ctx,
			"UPDATE projection_channel_messages SET message_json = ? WHERE channel_id = ? AND message_id = ?",
			t.body, channelID, t.id); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE projection_channels SET channel_json = ? WHERE channel_id = ?",
		string(encoded), channelID); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, convExtChannelSummaryUpsert, channelID, summaryVersion+1, through, ""); err != nil {
		return 0, err
	}
	return channel.Revision, tx.Commit()
}

// ConvExtOlderExtent computes the channel read extent (Bun
// ChannelStore.olderExtent): shown messages below the before
// sequence, and the oldest shown message's createdAt.
func (s *ChannelStore) ConvExtOlderExtent(ctx context.Context, channelID string, before int64) (ConvExtHistoryExtent, error) {
	extent := ConvExtHistoryExtent{}
	if err := s.EnsureSchema(ctx); err != nil {
		return extent, err
	}
	rows, err := s.db.Query(ctx,
		"SELECT COUNT(*) AS n FROM projection_channel_messages WHERE channel_id = ? AND sequence < ? AND "+shownMessageSQL,
		channelID, before)
	if err != nil {
		return extent, err
	}
	if len(rows) > 0 {
		extent.OlderCount = rowInt(rows[0], "n")
	}
	rows, err = s.db.Query(ctx,
		"SELECT json_extract(message_json, '$.message.createdAt') AS oldest_at FROM projection_channel_messages WHERE channel_id = ? AND "+shownMessageSQL+" ORDER BY sequence LIMIT 1",
		channelID)
	if err != nil {
		return extent, err
	}
	if len(rows) > 0 {
		if at := rowString(rows[0], "oldest_at"); at != "" {
			extent.OldestAt = &at
		}
	}
	return extent, nil
}

// --- pure side-projection producers ----------------------------------------
//
// The helpers below mirror the Bun contract transformers over decoded
// JSON values (map[string]any / []any). They never mutate their
// projected input; source/record inputs are read-only. They are the
// producers the coordinator wires into the encode paths (see the file
// header); until then their capabilities stay unannounced.

// convExtRecord reports whether value is a JSON object.
func convExtRecord(value any) (map[string]any, bool) {
	record, ok := value.(map[string]any)
	return record, ok && record != nil
}

// convExtCopyRecord shallow-copies one JSON object.
func convExtCopyRecord(record map[string]any) map[string]any {
	out := make(map[string]any, len(record))
	for key, value := range record {
		out[key] = value
	}
	return out
}

// convExtApplyDeltaItemType is the shared core of the two Bun delta
// transformers: on a projected event of the wanted type, a bounded
// source itemType (string of at most 128 UTF-16 units) is copied
// over; an invalid one throws unless sending (then it drops).
func convExtApplyDeltaItemType(projected any, wantType string, source any, sending bool, errMessage string) (any, error) {
	record, ok := convExtRecord(projected)
	if !ok || record["type"] != wantType {
		return projected, nil
	}
	src, ok := convExtRecord(source)
	if !ok {
		return projected, nil
	}
	raw, present := src["itemType"]
	if !present {
		return projected, nil
	}
	if text, isString := raw.(string); isString && utf16Len(text) <= convExtIdentifierUTF16 {
		out := convExtCopyRecord(record)
		out["itemType"] = text
		return out, nil
	}
	if sending {
		return projected, nil
	}
	return nil, errors.New(errMessage)
}

// ConvExtWithConversationDeltaItemType mirrors
// withConversationDeltaItemType for conversation-delta events.
func ConvExtWithConversationDeltaItemType(projected, source any, sending bool) (any, error) {
	return convExtApplyDeltaItemType(projected, "conversation-delta", source, sending, "Invalid conversation delta item type.")
}

// ConvExtWithAgentTaskDeltaItemType mirrors withAgentTaskDeltaItemType
// for agent-task-conversation-delta events.
func ConvExtWithAgentTaskDeltaItemType(event, source any, sending bool) (any, error) {
	return convExtApplyDeltaItemType(event, "agent-task-conversation-delta", source, sending, "Invalid agent task delta item type.")
}

// convExtExtentNumber reports whether value is a safe non-negative
// integer (Bun: isNumber && Number.isSafeInteger && >= 0) and returns
// it as int64. JSON-decoded numbers arrive as float64; direct Go
// callers may pass ints.
func convExtExtentNumber(value any) (int64, bool) {
	switch v := value.(type) {
	case float64:
		if v < 0 || v != float64(int64(v)) || v > 9007199254740991 {
			return 0, false
		}
		return int64(v), true
	case int:
		if v < 0 {
			return 0, false
		}
		return int64(v), true
	case int64:
		if v < 0 {
			return 0, false
		}
		return v, true
	case json.Number:
		parsed, err := v.Int64()
		return parsed, err == nil && parsed >= 0
	}
	return 0, false
}

// ConvExtValidateHistoryExtent mirrors historyExtent(source): the
// olderCount/oldestAt fields of one source object, validated. A
// non-record source yields no fields; an invalid field throws.
func ConvExtValidateHistoryExtent(source any) (map[string]any, error) {
	record, ok := convExtRecord(source)
	if !ok {
		return map[string]any{}, nil
	}
	out := map[string]any{}
	if raw, present := record["olderCount"]; present {
		count, valid := convExtExtentNumber(raw)
		if !valid {
			return nil, errors.New("Invalid history olderCount.")
		}
		out["olderCount"] = count
	}
	if raw, present := record["oldestAt"]; present {
		text, isString := raw.(string)
		if !isString || utf16Len(text) > convExtHistoryOldestAtUTF16 {
			return nil, errors.New("Invalid history oldestAt.")
		}
		out["oldestAt"] = text
	}
	return out, nil
}

// ConvExtWithPageHistoryExtent mirrors withPageHistoryExtent: merges
// the validated extent of source.pageInfo into projected.pageInfo.
func ConvExtWithPageHistoryExtent(projected, source any) (any, error) {
	record, ok := convExtRecord(projected)
	if !ok {
		return projected, nil
	}
	pageInfo, ok := convExtRecord(record["pageInfo"])
	if !ok {
		return projected, nil
	}
	if _, ok := convExtRecord(source); !ok {
		return projected, nil
	}
	extent, err := ConvExtValidateHistoryExtent(convExtRecordValue(source, "pageInfo"))
	if err != nil {
		return nil, err
	}
	if len(extent) == 0 {
		return projected, nil
	}
	out := convExtCopyRecord(record)
	merged := convExtCopyRecord(pageInfo)
	for key, value := range extent {
		merged[key] = value
	}
	out["pageInfo"] = merged
	return out, nil
}

// ConvExtWithChannelHistoryExtent mirrors withChannelHistoryExtent:
// merges the validated extent of source into the projected top level.
func ConvExtWithChannelHistoryExtent(projected, source any) (any, error) {
	record, ok := convExtRecord(projected)
	if !ok {
		return projected, nil
	}
	extent, err := ConvExtValidateHistoryExtent(source)
	if err != nil {
		return nil, err
	}
	if len(extent) == 0 {
		return projected, nil
	}
	out := convExtCopyRecord(record)
	for key, value := range extent {
		out[key] = value
	}
	return out, nil
}

// convExtRecordValue reads one field of a record value (nil when the
// value is not a record).
func convExtRecordValue(value any, key string) any {
	record, ok := convExtRecord(value)
	if !ok {
		return nil
	}
	return record[key]
}

// ConvExtDecodeMessageClientID mirrors decodeMessageClientId: an
// absent clientMessageId yields ok=false; a present one must be an
// identifier (non-empty string of at most 128 UTF-16 units — the Bun
// rule, spaces included) or it throws. Note the send routes keep
// their silent-drop decode (decodeClientMessageID in turns.go); this
// strict form is the adapter projection rule.
func ConvExtDecodeMessageClientID(source any) (string, bool, error) {
	record, ok := convExtRecord(source)
	if !ok {
		return "", false, nil
	}
	raw, present := record["clientMessageId"]
	if !present {
		return "", false, nil
	}
	text, isString := raw.(string)
	if !isString || text == "" || utf16Len(text) > convExtIdentifierUTF16 {
		return "", false, errors.New("Invalid client message id.")
	}
	return text, true, nil
}

// convExtPromptDetailValid mirrors isPromptQuestionDetail: a bounded
// non-empty string (INPUT_LIMITS.promptQuestion UTF-16 units).
func convExtPromptDetailValid(value any) (string, bool) {
	text, ok := value.(string)
	if !ok || text == "" || utf16Len(text) > convExtPromptDetailMaxUTF16 {
		return "", false
	}
	return text, true
}

// convExtPromptPrefix mirrors promptPrefix: a prompt record's
// question key prefix, or false when the record carries no usable
// requestId (string or number).
func convExtPromptPrefix(prompt map[string]any) ([]any, bool) {
	requestID, present := prompt["requestId"]
	if !present {
		return nil, false
	}
	switch requestID.(type) {
	case string, float64, int, int64, json.Number:
	default:
		return nil, false
	}
	var agentID any
	if text, ok := prompt["agentId"].(string); ok {
		agentID = text
	} else if text, ok := prompt["botId"].(string); ok {
		agentID = text
	}
	threadID, hasThread := prompt["threadId"]
	if !hasThread {
		threadID = nil
	}
	turnID, hasTurn := prompt["turnId"]
	if !hasTurn {
		turnID = nil
	}
	return []any{"prompt", agentID, threadID, turnID, requestID}, true
}

// convExtVisitPromptQuestions mirrors visitQuestions: visit each
// question record that carries a string id under one prefix.
func convExtVisitPromptQuestions(prefix []any, questions any, visit func(key string, question map[string]any)) {
	list, ok := questions.([]any)
	if !ok {
		return
	}
	for _, item := range list {
		record, ok := convExtRecord(item)
		if !ok {
			continue
		}
		id, ok := record["id"].(string)
		if !ok {
			continue
		}
		keyParts := make([]any, 0, len(prefix)+1)
		keyParts = append(keyParts, prefix...)
		keyParts = append(keyParts, id)
		encoded, err := json.Marshal(keyParts)
		if err != nil {
			continue
		}
		visit(string(encoded), record)
	}
}

// convExtWalkPromptQuestions mirrors eachQuestion: messages carry
// their questions under questionPrompt (keyed by message id), prompt
// records under questions (keyed by the prompt prefix); depth is
// capped (depth > 12 stops).
func convExtWalkPromptQuestions(value any, depth int, visit func(key string, question map[string]any)) {
	if depth > convExtPromptDetailMaxDepth {
		return
	}
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			convExtWalkPromptQuestions(item, depth+1, visit)
		}
	case map[string]any:
		messagePrompt := false
		if id, isString := v["id"].(string); isString {
			if qp, ok := convExtRecord(v["questionPrompt"]); ok {
				messagePrompt = true
				convExtVisitPromptQuestions([]any{"message", id}, qp["questions"], visit)
			}
		}
		if !messagePrompt {
			if _, isArray := v["questions"].([]any); isArray {
				if prefix, ok := convExtPromptPrefix(v); ok {
					convExtVisitPromptQuestions(prefix, v["questions"], visit)
				}
			}
		}
		for key, child := range v {
			if messagePrompt && key == "questionPrompt" {
				continue
			}
			convExtWalkPromptQuestions(child, depth+1, visit)
		}
	}
}

// ConvExtAddPromptQuestionDetails mirrors addPromptQuestionDetails:
// every valid question detail found in source is copied onto the
// matching question of target (mutated in place; both trees must be
// decoded JSON values). No match or no valid detail is a no-op.
func ConvExtAddPromptQuestionDetails(target, source any) {
	details := map[string]string{}
	convExtWalkPromptQuestions(source, 0, func(key string, question map[string]any) {
		if detail, ok := convExtPromptDetailValid(question["detail"]); ok {
			details[key] = detail
		}
	})
	if len(details) == 0 {
		return
	}
	convExtWalkPromptQuestions(target, 0, func(key string, question map[string]any) {
		if detail, ok := details[key]; ok {
			question["detail"] = detail
		}
	})
}

// ConvExtWithPromptQuestionDetails mirrors withPromptQuestionDetails:
// applies the source details to the JSON text `encoded` and returns
// the re-encoded text (unchanged when the source carries none).
func ConvExtWithPromptQuestionDetails(encoded string, source any) (string, error) {
	details := map[string]string{}
	convExtWalkPromptQuestions(source, 0, func(key string, question map[string]any) {
		if detail, ok := convExtPromptDetailValid(question["detail"]); ok {
			details[key] = detail
		}
	})
	if len(details) == 0 {
		return encoded, nil
	}
	var value any
	if err := json.Unmarshal([]byte(encoded), &value); err != nil {
		return "", err
	}
	convExtWalkPromptQuestions(value, 0, func(key string, question map[string]any) {
		if detail, ok := details[key]; ok {
			question["detail"] = detail
		}
	})
	out, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// convExtWithQuestionsMultiSelect mirrors withQuestionsMultiSelect:
// a source multiSelect flag must be a boolean (else it throws) and
// only `true` is copied onto the projected question.
func convExtWithQuestionsMultiSelect(projected []any, source any) ([]any, error) {
	from, ok := source.([]any)
	if !ok {
		return projected, nil
	}
	out := make([]any, len(projected))
	copy(out, projected)
	for i, question := range projected {
		if i >= len(from) {
			break
		}
		record, ok := convExtRecord(question)
		if !ok {
			continue
		}
		srcRecord, ok := convExtRecord(from[i])
		if !ok {
			continue
		}
		raw, present := srcRecord["multiSelect"]
		if !present {
			continue
		}
		flag, isBool := raw.(bool)
		if !isBool {
			return nil, errors.New("Invalid prompt multi-select flag.")
		}
		if flag {
			copied := convExtCopyRecord(record)
			copied["multiSelect"] = true
			out[i] = copied
		}
	}
	return out, nil
}

// ConvExtWithConversationPromptMultiSelect mirrors
// withConversationPromptMultiSelect over one conversation snapshot
// (messages plus references questionPrompts).
func ConvExtWithConversationPromptMultiSelect(projected, source any) (any, error) {
	record, ok := convExtRecord(projected)
	if !ok {
		return projected, nil
	}
	src, ok := convExtRecord(source)
	if !ok {
		return projected, nil
	}
	prompts := map[string]any{}
	collect := func(list []any) {
		for _, entry := range list {
			message, ok := convExtRecord(entry)
			if !ok {
				continue
			}
			id, ok := message["id"].(string)
			if !ok {
				continue
			}
			qp, ok := convExtRecord(message["questionPrompt"])
			if !ok {
				continue
			}
			prompts[id] = qp["questions"]
		}
	}
	if list, ok := src["messages"].([]any); ok {
		collect(list)
	}
	if refs, ok := convExtRecord(src["references"]); ok {
		values := make([]any, 0, len(refs))
		for _, value := range refs {
			values = append(values, value)
		}
		collect(values)
	}
	if len(prompts) == 0 {
		return projected, nil
	}
	withFlags := func(message any) (any, error) {
		rec, ok := convExtRecord(message)
		if !ok {
			return message, nil
		}
		id, ok := rec["id"].(string)
		if !ok {
			return message, nil
		}
		qp, ok := convExtRecord(rec["questionPrompt"])
		if !ok {
			return message, nil
		}
		questions, ok := qp["questions"].([]any)
		if !ok {
			return message, nil
		}
		updated, err := convExtWithQuestionsMultiSelect(questions, prompts[id])
		if err != nil {
			return nil, err
		}
		outMessage := convExtCopyRecord(rec)
		outPrompt := convExtCopyRecord(qp)
		outPrompt["questions"] = updated
		outMessage["questionPrompt"] = outPrompt
		return outMessage, nil
	}
	out := convExtCopyRecord(record)
	if list, ok := out["messages"].([]any); ok {
		updated := make([]any, len(list))
		for i, message := range list {
			value, err := withFlags(message)
			if err != nil {
				return nil, err
			}
			updated[i] = value
		}
		out["messages"] = updated
	}
	if refs, ok := convExtRecord(out["references"]); ok {
		updated := make(map[string]any, len(refs))
		for id, value := range refs {
			next, err := withFlags(value)
			if err != nil {
				return nil, err
			}
			updated[id] = next
		}
		out["references"] = updated
	}
	return out, nil
}

// ConvExtEventHasPromptQuestions mirrors eventHasPromptQuestions.
func ConvExtEventHasPromptQuestions(eventType any) bool {
	if eventType == "prompt" || eventType == "runtime-snapshot" {
		return true
	}
	_, ok := convExtEventConversationKey(eventType)
	return ok
}

// convExtEventConversationKey mirrors eventConversationKey
// (conversation-plan-v4.ts).
func convExtEventConversationKey(eventType any) (string, bool) {
	switch eventType {
	case "conversation":
		return "snapshot", true
	case "conversation-page":
		return "page", true
	}
	return "", false
}

// ConvExtWithEventPromptMultiSelect mirrors withEventPromptMultiSelect
// for prompt, runtime-snapshot and conversation-carrying events.
func ConvExtWithEventPromptMultiSelect(projected, source any) (any, error) {
	record, ok := convExtRecord(projected)
	if !ok {
		return projected, nil
	}
	src, ok := convExtRecord(source)
	if !ok {
		return projected, nil
	}
	switch record["type"] {
	case "prompt":
		questions, ok := record["questions"].([]any)
		if !ok {
			return projected, nil
		}
		updated, err := convExtWithQuestionsMultiSelect(questions, src["questions"])
		if err != nil {
			return nil, err
		}
		out := convExtCopyRecord(record)
		out["questions"] = updated
		return out, nil
	case "runtime-snapshot":
		snapshot, ok := convExtRecord(record["snapshot"])
		if !ok {
			return projected, nil
		}
		fromSnapshot, ok := convExtRecord(src["snapshot"])
		if !ok {
			return projected, nil
		}
		pending, ok := snapshot["pendingPrompts"].([]any)
		if !ok {
			return projected, nil
		}
		fromPrompts, _ := fromSnapshot["pendingPrompts"].([]any)
		updated := make([]any, len(pending))
		for i, prompt := range pending {
			updated[i] = prompt
			if i >= len(fromPrompts) {
				continue
			}
			promptRecord, ok := convExtRecord(prompt)
			if !ok {
				continue
			}
			fromRecord, ok := convExtRecord(fromPrompts[i])
			if !ok {
				continue
			}
			questions, ok := promptRecord["questions"].([]any)
			if !ok {
				continue
			}
			next, err := convExtWithQuestionsMultiSelect(questions, fromRecord["questions"])
			if err != nil {
				return nil, err
			}
			copied := convExtCopyRecord(promptRecord)
			copied["questions"] = next
			updated[i] = copied
		}
		out := convExtCopyRecord(record)
		outSnapshot := convExtCopyRecord(snapshot)
		outSnapshot["pendingPrompts"] = updated
		out["snapshot"] = outSnapshot
		return out, nil
	}
	key, ok := convExtEventConversationKey(record["type"])
	if !ok {
		return projected, nil
	}
	conversation, present := record[key]
	if !present {
		return projected, nil
	}
	updated, err := ConvExtWithConversationPromptMultiSelect(conversation, src[key])
	if err != nil {
		return nil, err
	}
	out := convExtCopyRecord(record)
	out[key] = updated
	return out, nil
}

// ConvExtWithChannelPromptMultiSelect mirrors
// withChannelPromptMultiSelect (channel read pages only).
func ConvExtWithChannelPromptMultiSelect(path string, projected, source any) (any, error) {
	if path != convExtChannelReadRoute {
		return projected, nil
	}
	record, ok := convExtRecord(projected)
	if !ok {
		return projected, nil
	}
	messages, ok := record["messages"].([]any)
	if !ok {
		return projected, nil
	}
	src, ok := convExtRecord(source)
	if !ok {
		return projected, nil
	}
	fromMessages := map[string]any{}
	if list, ok := src["messages"].([]any); ok {
		for _, entry := range list {
			entryRecord, ok := convExtRecord(entry)
			if !ok {
				continue
			}
			id, ok := entryRecord["id"].(string)
			if !ok {
				continue
			}
			fromMessages[id] = entryRecord["message"]
		}
	}
	updated := make([]any, len(messages))
	for i, entry := range messages {
		updated[i] = entry
		entryRecord, ok := convExtRecord(entry)
		if !ok {
			continue
		}
		id, ok := entryRecord["id"].(string)
		if !ok {
			continue
		}
		message, ok := convExtRecord(entryRecord["message"])
		if !ok {
			continue
		}
		prompt, ok := convExtRecord(message["questionPrompt"])
		if !ok {
			continue
		}
		questions, ok := prompt["questions"].([]any)
		if !ok {
			continue
		}
		from, ok := convExtRecord(fromMessages[id])
		if !ok {
			continue
		}
		fromPrompt, ok := convExtRecord(from["questionPrompt"])
		if !ok {
			continue
		}
		next, err := convExtWithQuestionsMultiSelect(questions, fromPrompt["questions"])
		if err != nil {
			return nil, err
		}
		outEntry := convExtCopyRecord(entryRecord)
		outMessage := convExtCopyRecord(message)
		outPrompt := convExtCopyRecord(prompt)
		outPrompt["questions"] = next
		outMessage["questionPrompt"] = outPrompt
		outEntry["message"] = outMessage
		updated[i] = outEntry
	}
	out := convExtCopyRecord(record)
	out["messages"] = updated
	return out, nil
}

// ConvExtWithAgentTaskPromptMultiSelect mirrors
// withAgentTaskPromptMultiSelect (agent task reads only).
func ConvExtWithAgentTaskPromptMultiSelect(path string, projected, source any) (any, error) {
	if path != convExtAgentTaskReadRoute {
		return projected, nil
	}
	return ConvExtWithConversationPromptMultiSelect(projected, source)
}

// ConvExtWithAgentTaskEventPromptMultiSelect mirrors
// withAgentTaskEventPromptMultiSelect: the event snapshot is
// deep-copied, projected, and must still validate as a conversation
// snapshot (record with a messages array; the full Bun snapshot
// validator rides the shared projection layer).
func ConvExtWithAgentTaskEventPromptMultiSelect(event, source any) (any, error) {
	eventRecord, ok := convExtRecord(event)
	if !ok || eventRecord["type"] != "agent-task-conversation" {
		return event, nil
	}
	src, ok := convExtRecord(source)
	if !ok {
		return event, nil
	}
	encoded, err := json.Marshal(eventRecord["snapshot"])
	if err != nil {
		return nil, err
	}
	var snapshot any
	if err := json.Unmarshal(encoded, &snapshot); err != nil {
		return nil, err
	}
	updated, err := ConvExtWithConversationPromptMultiSelect(snapshot, src["snapshot"])
	if err != nil {
		return nil, err
	}
	updatedRecord, ok := convExtRecord(updated)
	if !ok {
		return nil, errors.New("Invalid agent task conversation event.")
	}
	if _, ok := updatedRecord["messages"].([]any); !ok {
		return nil, errors.New("Invalid agent task conversation event.")
	}
	out := convExtCopyRecord(eventRecord)
	out["snapshot"] = updated
	return out, nil
}

// ConvExtUserAnswerTurnEvent is the user-answer-turn-completed wire
// event (user-answer-turn-v1.ts).
type ConvExtUserAnswerTurnEvent struct {
	Type     string `json:"type"`
	AgentID  string `json:"agentId"`
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	Status   string `json:"status"`
}

// ConvExtDecodeUserAnswerTurn mirrors userAnswerTurnEvent: a
// non-matching value yields (nil, nil); a matching type with a
// non-string identity field throws.
func ConvExtDecodeUserAnswerTurn(value any) (*ConvExtUserAnswerTurnEvent, error) {
	record, ok := convExtRecord(value)
	if !ok || record["type"] != "user-answer-turn-completed" {
		return nil, nil
	}
	agentID, ok1 := record["agentId"].(string)
	threadID, ok2 := record["threadId"].(string)
	turnID, ok3 := record["turnId"].(string)
	status, ok4 := record["status"].(string)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return nil, errors.New("Invalid user answer turn completion.")
	}
	return &ConvExtUserAnswerTurnEvent{
		Type: "user-answer-turn-completed", AgentID: agentID,
		ThreadID: threadID, TurnID: turnID, Status: status,
	}, nil
}

// ConvExtUserAnswerTurnToCurrent mirrors userAnswerTurnToCurrent:
// the turn-completed form for clients without the dedicated event.
func ConvExtUserAnswerTurnToCurrent(event *ConvExtUserAnswerTurnEvent) map[string]any {
	return map[string]any{
		"type":        "turn-completed",
		"agentId":     event.AgentID,
		"threadId":    event.ThreadID,
		"turnId":      event.TurnID,
		"status":      event.Status,
		"origin":      "agent",
		"answersUser": true,
	}
}

// ConvExtShouldEmitUserAnswerTurn mirrors the Bun broadcast rule
// (team-api-server.ts): a turn-completed event that answers the
// user, is not quiet, and reaches a peer that claimed
// user-answer-turn-v1 is re-emitted as user-answer-turn-completed.
func ConvExtShouldEmitUserAnswerTurn(event any, peerHasCapability bool) bool {
	if !peerHasCapability {
		return false
	}
	record, ok := convExtRecord(event)
	if !ok || record["type"] != "turn-completed" {
		return false
	}
	if record["answersUser"] != true {
		return false
	}
	if record["quiet"] == true {
		return false
	}
	return true
}
