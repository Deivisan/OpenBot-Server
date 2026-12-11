package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Channel send/task producer (inventory §6 channels, §10 item 4):
// the send/stop/resume/reassign/cancel commands channels.go deferred
// as honest 400s, now over a narrow runner seam. This file is new
// and self-contained: WithChannelsSend swaps the already-registered
// command route handler, delegating save/archive/restore/read to
// the existing channelCommandServed and running the five task
// commands here. channels.go stays untouched; until WithChannelsSend
// is called with a runner, the old honest-400 behavior is preserved
// exactly (and channel-chats-v1 stays unannounced).
//
// Bun semantics mirrored (channel-service.ts at the fork pin):
//   - Who can send: any peer that can see the channel (route
//     requireVisibleChannel: 404 when unknown or all-members-hidden
//     for a non-admin). There is no admin gate on send/stop/resume/
//     reassign; archive/restore/delete keep theirs. The recipient
//     must be a channel member that still exists (requireMember).
//   - Routing: explicit recipientAgentId first, then leading
//     @[name](agent:id) mentions, then @everyone. One task per
//     recipient; the message links to the first task. replyTo a
//     tasked message continues that task; replyTo an agent message
//     with no task routes back to its author. With no recipient at
//     all the Bun pump gives a lone eligible member the task, else
//     lets the lead agent LLM-route it. This host has no routing
//     producer, so the shortcut is: lone eligible member, else the
//     lead member runs it, else the task stays queued ownerless.
//     The typed "@Name" address form is likewise not parsed (the
//     seam carries no agent roster names); both are documented
//     divergences, not silent ones.
//   - Archived channels refuse every task command. Unknown task is
//     404; a completed/cancelled task refuses stop/resume/reassign/
//     cancel. Cancel additionally requires a paused/failed task (a
//     queued or running task must be stopped first) and the peer's
//     channel-task-cancel-v1 claim (route gate, remote peers).
//     Cancel discards the selected task's whole root run.
//   - Stop pauses the selected task's branch and interrupts its
//     turns; resume re-queues the branch; reassign re-queues the
//     selected task (plus its paused/failed descendants) under the
//     new owner and interrupts the old assignments.
//   - Commands serialize per channel (Bun #serialize). Bun exempts
//     stop so it can preempt a long apply; here the send handler
//     never waits on a turn (the pump owns turns), so applying stop
//     under the lane is short and safe — the one blocking call is
//     the runner interrupt, which the turn driver signals
//     independently of this lane.
//
// Turn lifetimes (the known bug class in this host): a dispatch
// goroutine runs under the producer lifetime context created in
// NewChannelProducer — never under the request context that decoded
// the command. The HTTP caller that sent the message may disconnect
// at once; the turn ends only on its own timeout, an explicit stop
// (runner interrupt plus the local turn-context cancel), or
// producer Close. The per-turn context carries the prompt timeout
// and its cancel func is always called by the goroutine that owns
// it. A stale completion (the task was stopped/reassigned while its
// turn ran) never overwrites the newer state: completions compare
// the dispatch revision before writing.
//
// Coordinator wiring (exact lines, see the lane report): the daemon
// builds a ChannelTurnRunner adapter over turns.Driver and calls
// WithChannelsSend after WithTurnDriver, passing the same
// ChannelStore and OnChanged as WithChannels. Only then does the
// attach announce channel-chats-v1 and channel-task-cancel-v1.

// ChannelTaskCancelCapability is the capability a remote peer must
// claim to cancel a channel task (Bun channel-task-cancel-v1.ts
// route gate).
const ChannelTaskCancelCapability = "channel-task-cancel-v1"

// Channel task command errors. Bun answers these as channelFailure
// texts (400); the Go host maps them to its machine codes, keeping
// ErrChannelNotFound/ErrTaskNotFound 404s for unknown ids.
var (
	errChannelMemberRequired = &Error{Code: "invalid_request", Message: "Select an available member of this channel.", Status: 400}
	errChannelArchived       = &Error{Code: "invalid_request", Message: "Restore this channel before changing it.", Status: 400}
	errChannelTaskComplete   = &Error{Code: "invalid_request", Message: "This task is already complete.", Status: 400}
	errChannelTaskNotStopped = &Error{Code: "invalid_request", Message: "Only a stopped or failed task can be cancelled.", Status: 400}
	errChannelReferenceGone  = &Error{Code: "invalid_request", Message: "The referenced channel message is unavailable.", Status: 400}
)

const (
	channelTaskExpectedResult = "Complete the requested work and report the result."
	channelTaskStoppedError   = "channel task stopped"
	channelTaskFailedError    = "channel turn failed"
)

// channelTurnStatus values a ChannelTurnRunner reports, mirroring
// the turns driver TurnResult statuses.
const (
	channelTurnCompleted   = "completed"
	channelTurnInterrupted = "interrupted"
	channelTurnFailed      = "failed"
)

// ChannelTurnRequest is one dispatched channel turn: the member
// agent runs Text on its channel thread (resolved from
// projection_channel_contexts by the producer). AttachmentDraftIDs
// ride through unresolved; resolving drafts is the runner's job
// (turns.SendMessageToThreadWithFiles parity).
type ChannelTurnRequest struct {
	ChannelID          string
	TaskID             string
	RequestMessageID   string
	AgentID            string
	ThreadID           string
	Text               string
	Instruction        string
	AttachmentDraftIDs []string
	ReplyToMessageID   *string
	Timeout            time.Duration
}

// ChannelTurnResult is one finished channel turn. Reply is the full
// assistant text (partial text when Status is interrupted; the
// producer drops partials). AgentName is optional display-name
// attribution for the reply message; empty falls back to the agent
// id (the Bun memberName fallback).
type ChannelTurnResult struct {
	TurnID    string
	Status    string
	Reply     string
	AgentName string
}

// ChannelInterruptRequest identifies the turn to interrupt. TurnID
// is empty while the synchronous seam has not learned it (see the
// coordinator note on the async turns addition); the current
// adapter interrupts the agent's current turn, which the per-agent
// turn lock makes unambiguous.
type ChannelInterruptRequest struct {
	ChannelID string
	TaskID    string
	AgentID   string
	ThreadID  string
	TurnID    string
}

// ChannelTurnRunner is the narrow seam between the channel producer
// and the turn driver. It mirrors the existing turns.Driver
// surface (SendMessageToThread / SendMessageToThreadWithFiles /
// Interrupt) without importing it: teamapi cannot import
// internal/turns (the driver imports teamapi), so the coordinator
// wires an adapter in the daemon. An adapter must tolerate its
// context being cancelled after Interrupt: report the turn as
// interrupted rather than failed.
type ChannelTurnRunner interface {
	SendToChannelThread(ctx context.Context, req ChannelTurnRequest) (ChannelTurnResult, error)
	InterruptChannelTurn(ctx context.Context, req ChannelInterruptRequest) bool
}

// ChannelsSendDeps is the attach surface for WithChannelsSend.
// Store is the same *ChannelStore WithChannels received. Runner is
// the turn seam; a nil Runner keeps the honest-400 behavior and
// announces nothing. OnChanged mirrors ChannelsDeps.OnChanged (the
// daemon emits channels-changed from it) and fires once per
// committed command and once per pump completion transition. Logf
// receives pump failures (single handling rule: the pump logs there
// instead of returning errors nobody reads).
type ChannelsSendDeps struct {
	Store     *ChannelStore
	Runner    ChannelTurnRunner
	OnChanged func(channelID string, revision int64)
	Logf      func(format string, args ...any)
}

// WithChannelsSend attaches the send/stop/resume/reassign/cancel
// producer by swapping the command route WithChannels registered:
// save/archive/restore/read keep their existing handler, the five
// task commands run here. Call it once, after WithChannels, with
// the live store and runner. When Runner is non-nil it also
// announces channel-chats-v1 and channel-task-cancel-v1 — the
// announcement is the coordinator's flip, and it happens only
// because this producer exists end-to-end through the seam. It
// returns nil (and changes nothing) when the store is nil or
// WithChannels has not run yet, so a misordered attach cannot
// half-serve the route.
func (r *Router) WithChannelsSend(deps ChannelsSendDeps) *ChannelProducer {
	if deps.Store == nil {
		return nil
	}
	producer := newChannelProducer(deps)
	r.mu.Lock()
	defer r.mu.Unlock()
	found := false
	for i := range r.routes {
		if r.routes[i].Method == "POST" && r.routes[i].Pattern == ChannelCommandRoute {
			r.routes[i].Handler = producer.handler()
			found = true
		}
	}
	if !found {
		producer.Close()
		return nil
	}
	if deps.Runner != nil {
		for i := range r.defs {
			if r.defs[i].Name == ChannelChatsCapability {
				r.defs[i].Announced = true
			}
		}
		hasCancel := false
		for _, def := range r.defs {
			if def.Name == ChannelTaskCancelCapability {
				hasCancel = true
			}
		}
		if !hasCancel {
			r.defs = append(r.defs, CapabilityDef{
				Name:      ChannelTaskCancelCapability,
				Routes:    []RouteRef{{Method: "POST", Path: ChannelCommandRoute}},
				Announced: true,
			})
		}
	}
	return producer
}

// channelInflight is one dispatched turn the pump goroutine owns.
type channelInflight struct {
	channelID string
	taskID    string
	agentID   string
	revision  int64
	cancel    context.CancelFunc
}

// ChannelProducer owns the send pump: per-channel lanes, in-flight
// turn bookkeeping and the producer lifetime context every turn
// derives from. The zero value is not usable; build it through
// WithChannelsSend. Close must be called at shutdown.
type ChannelProducer struct {
	store     *ChannelStore
	runner    ChannelTurnRunner
	onChanged func(channelID string, revision int64)
	logf      func(format string, args ...any)

	// ctx is the producer lifetime: every turn context derives from
	// it (with its own timeout), never from a route context, so a
	// disconnecting client cannot cancel a legitimate turn.
	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	lanes    map[string]*sync.Mutex // per-channel command serialization
	inflight map[string]*channelInflight
	byAgent  map[string]string // agentID -> taskID currently running for it

	wg sync.WaitGroup // pump goroutines; Add happens before every go
}

// newChannelProducer builds a producer over its own lifetime
// context. The context derives from Background at this top-level
// wiring point only; request contexts never feed it.
func newChannelProducer(deps ChannelsSendDeps) *ChannelProducer {
	ctx, cancel := context.WithCancel(context.Background())
	return &ChannelProducer{
		store:     deps.Store,
		runner:    deps.Runner,
		onChanged: deps.OnChanged,
		logf:      deps.Logf,
		ctx:       ctx,
		cancel:    cancel,
		lanes:     make(map[string]*sync.Mutex),
		inflight:  make(map[string]*channelInflight),
		byAgent:   make(map[string]string),
	}
}

// Close ends the producer lifetime: in-flight turn contexts are
// cancelled and Close waits for the pump goroutines to unwind. A
// real turns.Driver turn keeps running under the driver lifetime
// after its Wait returns (see turns.Wait), so Close bounds the
// producer's own goroutines, not the agent's ACP child; the daemon
// closes the driver right after. Close is safe to call twice.
func (p *ChannelProducer) Close() {
	p.cancel()
	p.wg.Wait()
}

func (p *ChannelProducer) log(format string, args ...any) {
	if p.logf != nil {
		p.logf(format, args...)
	}
}

// laneFor returns the serialization mutex for one channel. Lock
// ordering is always lane -> p.mu; p.mu alone is released before
// any lane is taken.
func (p *ChannelProducer) laneFor(channelID string) *sync.Mutex {
	p.mu.Lock()
	defer p.mu.Unlock()
	lane, ok := p.lanes[channelID]
	if !ok {
		lane = &sync.Mutex{}
		p.lanes[channelID] = lane
	}
	return lane
}

// Wake re-runs the pump for one channel (the coordinator calls it
// when a turn-completed event frees an agent, so a task parked in
// `waiting` behind a busy agent dispatches without a new command).
func (p *ChannelProducer) Wake(channelID string) {
	lane := p.laneFor(channelID)
	lane.Lock()
	defer lane.Unlock()
	p.wakeLocked(p.ctx, channelID)
}

// handler is the swapped command handler: core commands delegate to
// channelCommandServed (channels.go), task commands run here.
func (p *ChannelProducer) handler() Handler {
	core := ChannelsDeps{Store: p.store, OnChanged: p.onChanged}
	return func(ctx context.Context, req Request) (Result, error) {
		var probe struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(req.Body, &probe); err != nil || probe.Type == "" {
			return Result{}, errInvalid("channel command type is required")
		}
		switch probe.Type {
		case "save", "archive", "restore", "read":
			return channelCommandServed(core, ctx, req, probe.Type)
		case "send", "stop", "resume", "reassign", "cancel":
			return p.taskCommand(ctx, req, probe.Type)
		default:
			return Result{}, errInvalid("unknown channel command type")
		}
	}
}

// taskCommand serves the five task commands. The lane serializes
// the whole apply (Bun #serialize); the pump goroutines it spawns
// never run under it. Ordering mirrors the Bun route + service:
// decode, receipt replay, visible-channel 404, cancel capability
// gate (remote peers), archived refusal, then the per-type apply.
func (p *ChannelProducer) taskCommand(ctx context.Context, req Request, commandType string) (Result, error) {
	raw, err := decodeChannelCommandCommon(req.Body, commandType)
	if err != nil {
		return Result{}, err
	}
	if p.runner == nil {
		return Result{}, errUnsupported("channel command " + commandType + " is not served by this host")
	}
	operationID, err := decodeChannelIdentifier(raw["operationId"], "operationId")
	if err != nil {
		return Result{}, err
	}
	channelID, err := decodeChannelIdentifier(raw["channelId"], "channelId")
	if err != nil {
		return Result{}, err
	}
	lane := p.laneFor(channelID)
	lane.Lock()
	defer lane.Unlock()

	actorID, actorName := channelCommandActor(req)
	receiptKey := "channels:" + actorID + ":" + operationID
	seen, err := p.store.channelSendReceiptSeen(ctx, receiptKey)
	if err != nil {
		return Result{}, err
	}
	if seen {
		// Bun #finishCommitted: a replayed operation answers the
		// current channel without reapplying.
		channel, found, err := p.store.Get(ctx, channelID)
		if err != nil {
			return Result{}, err
		}
		if !found || !channelVisibleTo(req, channel) {
			return Result{}, ErrChannelNotFound
		}
		return channelResult(channel)
	}

	channel, found, err := p.store.Get(ctx, channelID)
	if err != nil {
		return Result{}, err
	}
	if !found || !channelVisibleTo(req, channel) {
		return Result{}, ErrChannelNotFound
	}
	if commandType == "cancel" && req.Peer.IsRemote() && !hasPeerCapability(req, ChannelTaskCancelCapability) {
		return Result{}, errUnsupported("channel task cancel unsupported for this peer")
	}
	if channel.Archived {
		return Result{}, errChannelArchived
	}

	switch commandType {
	case "send":
		err = p.applySendLocked(ctx, channel, raw, actorID, actorName)
	case "stop", "resume", "reassign", "cancel":
		err = p.applyTaskCommandLocked(ctx, channel, raw, commandType)
	}
	if err != nil {
		return Result{}, err
	}
	updated, err := p.bumpChannelLocked(ctx, channelID)
	if err != nil {
		return Result{}, err
	}
	if err := p.store.saveChannelSendReceipt(ctx, receiptKey, channelID); err != nil {
		return Result{}, err
	}
	return channelResult(updated)
}

// channelResult renders the post-command channel (Bun peerChannel).
func channelResult(channel *Channel) (Result, error) {
	body, err := channelWire(channel)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: body}, nil
}

// bumpChannelLocked bumps the channel revision and fires OnChanged.
// The caller holds the channel lane.
func (p *ChannelProducer) bumpChannelLocked(ctx context.Context, channelID string) (*Channel, error) {
	updated, err := p.store.BumpChannelRevision(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if p.onChanged != nil {
		p.onChanged(updated.ID, updated.Revision)
	}
	return updated, nil
}

// channelCommandActor resolves the message author for one command.
// Bun uses the authenticated member's id and display name; the Go
// PeerContext carries no display name, so the name is the Bun
// signed-out default. A local socket (no member) is Bun's
// SIGNED_OUT_CHANNEL_MEMBER_ID "local".
func channelCommandActor(req Request) (id, name string) {
	id = req.Member
	if id == "" {
		id = "local"
	}
	return id, "Team member"
}

// nullableChannelIdentifier decodes a nullable identifier field the
// common decoder already validated: null reads as nil.
func nullableChannelIdentifier(raw json.RawMessage, field string) (*string, error) {
	if string(raw) == "null" {
		return nil, nil
	}
	value, err := decodeChannelIdentifier(raw, field)
	if err != nil {
		return nil, err
	}
	return &value, nil
}

// eligibleMembers returns the channel members that still exist as
// agents (Bun eligibleMembers against the live roster). A nil
// checker on the store skips the existence half, mirroring Save.
func (p *ChannelProducer) eligibleMembers(ctx context.Context, channel *Channel) ([]string, error) {
	out := make([]string, 0, len(channel.Members))
	for _, member := range channel.Members {
		if p.store.agentExists != nil {
			exists, err := p.store.agentExists(ctx, member.AgentID)
			if err != nil {
				return nil, err
			}
			if !exists {
				continue
			}
		}
		out = append(out, member.AgentID)
	}
	return out, nil
}

// requireChannelMember enforces Bun requireMember over the eligible
// set: the agent must be a channel member that still exists.
func requireChannelMember(eligible []string, agentID string) error {
	for _, id := range eligible {
		if id == agentID {
			return nil
		}
	}
	return errChannelMemberRequired
}

func channelContainsID(ids []string, id string) bool {
	for _, candidate := range ids {
		if candidate == id {
			return true
		}
	}
	return false
}

// applySendLocked persists the member message and its task(s), then
// wakes the pump. The caller holds the lane, has decoded the common
// fields, and passed the visible/archived gates.
func (p *ChannelProducer) applySendLocked(ctx context.Context, channel *Channel, raw map[string]json.RawMessage, actorID, actorName string) error {
	var text string
	if err := json.Unmarshal(raw["text"], &text); err != nil {
		return errInvalid("text must be a string")
	}
	recipient, err := nullableChannelIdentifier(raw["recipientAgentId"], "recipientAgentId")
	if err != nil {
		return err
	}
	replyTo, err := nullableChannelIdentifier(raw["replyToMessageId"], "replyToMessageId")
	if err != nil {
		return err
	}
	var drafts []string
	if err := json.Unmarshal(raw["attachmentDraftIds"], &drafts); err != nil {
		return errInvalid("invalid attachmentDraftIds")
	}
	if drafts == nil {
		drafts = []string{}
	}

	eligible, err := p.eligibleMembers(ctx, channel)
	if err != nil {
		return err
	}
	if recipient != nil {
		if err := requireChannelMember(eligible, *recipient); err != nil {
			return err
		}
	}
	recipients := channelRecipients(eligible, text, recipient)

	var continued *ChannelTask
	var repliedAgent *string
	if replyTo != nil {
		referenced, found, err := p.store.GetChannelMessage(ctx, channel.ID, *replyTo)
		if err != nil {
			return err
		}
		if !found {
			return errChannelReferenceGone
		}
		if referenced.TaskID != nil {
			if task, ok, err := p.store.GetChannelTask(ctx, channel.ID, *referenced.TaskID); err != nil {
				return err
			} else if ok {
				continued = task
			}
		} else if referenced.Author.Kind == "agent" && channelContainsID(eligible, referenced.Author.ID) {
			authorID := referenced.Author.ID
			repliedAgent = &authorID
		}
	}

	messageID := newUUID()
	now := nowRFC3339Millis()

	if continued != nil {
		task := *continued
		if len(recipients) > 0 {
			owner := recipients[0]
			task.OwnerAgentID = &owner
		}
		task.State = ChannelTaskQueued
		task.Error = nil
		task.AssignmentCount = 0
		task.Revision++
		if len(drafts) > 0 {
			task.AttachmentDraftIDs = append([]string(nil), drafts...)
		}
		task.SourceMessageIDs = append(task.SourceMessageIDs, messageID)
		if len(task.SourceMessageIDs) > 31 {
			task.SourceMessageIDs = task.SourceMessageIDs[len(task.SourceMessageIDs)-31:]
		}
		if _, err := p.store.AppendChannelMessage(ctx, channelSendMessageRecord(
			channel.ID, messageID, actorID, actorName, task.ID, text, now, replyTo)); err != nil {
			return err
		}
		if err := p.store.UpdateChannelTasks(ctx, channel.ID, []ChannelTask{task}); err != nil {
			return err
		}
		p.wakeLocked(ctx, channel.ID)
		return nil
	}

	owners := recipients
	if len(owners) == 0 && repliedAgent != nil {
		owners = []string{*repliedAgent}
	}
	if len(owners) == 0 {
		switch {
		case len(eligible) == 1:
			owners = eligible
		case channel.LeadAgentID != nil && channelContainsID(eligible, *channel.LeadAgentID):
			// Documented shortcut for the Bun lead-routing pump
			// step (see the file header): the lead runs the task
			// instead of LLM-routing it to a member.
			owners = []string{*channel.LeadAgentID}
		}
	}

	tasks := make([]ChannelTask, 0, len(owners)+1)
	if len(owners) == 0 {
		tasks = append(tasks, newChannelTask(channel.ID, messageID, text, drafts, nil))
	} else {
		for _, owner := range owners {
			agentID := owner
			tasks = append(tasks, newChannelTask(channel.ID, messageID, text, drafts, &agentID))
		}
	}
	if _, err := p.store.AppendChannelMessage(ctx, channelSendMessageRecord(
		channel.ID, messageID, actorID, actorName, tasks[0].ID, text, now, replyTo)); err != nil {
		return err
	}
	if err := p.store.UpdateChannelTasks(ctx, channel.ID, tasks); err != nil {
		return err
	}
	p.wakeLocked(ctx, channel.ID)
	return nil
}

// newChannelTask builds one queued task row (Bun newTask). The
// draft ids ride the task row so the pump can hand them to the
// runner after a restart; Bun keeps them on the message instead
// (see the lane report divergence note).
func newChannelTask(channelID, messageID, text string, drafts []string, owner *string) ChannelTask {
	id := newUUID()
	draftCopy := append([]string{}, drafts...)
	return ChannelTask{
		ID:                 id,
		ChannelID:          channelID,
		ParentTaskID:       nil,
		RootTaskID:         id,
		OwnerAgentID:       owner,
		RequestMessageID:   messageID,
		Instruction:        text,
		AttachmentDraftIDs: draftCopy,
		ExpectedResult:     channelTaskExpectedResult,
		SourceMessageIDs:   []string{messageID},
		Dependencies:       []string{},
		Resources:          []string{},
		State:              ChannelTaskQueued,
		Revision:           0,
		AssignmentCount:    0,
		Error:              nil,
	}
}

// channelSendMessageRecord builds the member message row for a send
// (Bun ChannelService.message with a member author).
func channelSendMessageRecord(channelID, messageID, actorID, actorName, taskID, text, now string, replyTo *string) ChannelMessageRecord {
	return ChannelMessageRecord{
		ID:        messageID,
		ChannelID: channelID,
		Author: ChannelMessageAuthor{
			Kind: "member",
			ID:   actorID,
			Name: truncateUTF16(actorName, 120),
		},
		TaskID:     &taskID,
		Superseded: false,
		Message: ChannelConversationMessage{
			ID:               messageID,
			Text:             text,
			Author:           "user",
			CreatedAt:        now,
			Status:           "completed",
			ReplyToMessageID: replyTo,
		},
	}
}

// applyTaskCommandLocked runs stop/resume/reassign/cancel against
// the stored tasks. The caller holds the lane and passed the
// visible/archived (and, for cancel, capability) gates.
func (p *ChannelProducer) applyTaskCommandLocked(ctx context.Context, channel *Channel, raw map[string]json.RawMessage, commandType string) error {
	taskID, err := decodeChannelIdentifier(raw["taskId"], "taskId")
	if err != nil {
		return err
	}
	recipient, err := nullableChannelIdentifier(raw["recipientAgentId"], "recipientAgentId")
	if err != nil {
		return err
	}

	tasks, err := p.store.ListChannelTasks(ctx, channel.ID)
	if err != nil {
		return err
	}
	var selected *ChannelTask
	for i := range tasks {
		if tasks[i].ID == taskID {
			selected = &tasks[i]
			break
		}
	}
	if selected == nil {
		return ErrChannelTaskNotFound
	}
	if channelTaskTerminal(*selected) {
		return errChannelTaskComplete
	}

	switch commandType {
	case "cancel":
		if selected.State != ChannelTaskPaused && selected.State != ChannelTaskFailed {
			return errChannelTaskNotStopped
		}
		cancelled := channelTaskDescendants(tasks, selected.RootTaskID)
		for i := range cancelled {
			cancelled[i].State = ChannelTaskCancelled
			cancelled[i].Error = nil
			cancelled[i].Revision++
		}
		if err := p.store.UpdateChannelTasks(ctx, channel.ID, cancelled); err != nil {
			return err
		}
		p.interruptTasksLocked(ctx, cancelled)
		p.wakeLocked(ctx, channel.ID)
		return nil
	case "stop":
		branch := channelTaskDescendants(tasks, selected.ID)
		stopped := channelTaskStoppedError
		for i := range branch {
			branch[i].State = ChannelTaskPaused
			branch[i].Error = &stopped
			branch[i].Revision++
		}
		if err := p.store.UpdateChannelTasks(ctx, channel.ID, branch); err != nil {
			return err
		}
		p.interruptTasksLocked(ctx, branch)
		return nil
	case "resume":
		branch := channelTaskDescendants(tasks, selected.ID)
		for i := range branch {
			branch[i].State = ChannelTaskQueued
			branch[i].Error = nil
			branch[i].AssignmentCount = 0
			branch[i].Revision++
		}
		if err := p.store.UpdateChannelTasks(ctx, channel.ID, branch); err != nil {
			return err
		}
		p.wakeLocked(ctx, channel.ID)
		return nil
	case "reassign":
		if recipient == nil {
			return errInvalid("channel recipient is required")
		}
		eligible, err := p.eligibleMembers(ctx, channel)
		if err != nil {
			return err
		}
		if err := requireChannelMember(eligible, *recipient); err != nil {
			return err
		}
		branch := channelTaskDescendants(tasks, selected.ID)
		affected := make([]ChannelTask, 0, len(branch))
		for _, task := range branch {
			if task.ID == selected.ID || task.State == ChannelTaskPaused || task.State == ChannelTaskFailed {
				affected = append(affected, task)
			}
		}
		for i := range affected {
			affected[i].State = ChannelTaskQueued
			affected[i].Error = nil
			affected[i].AssignmentCount = 0
			affected[i].Revision++
			if affected[i].ID == selected.ID {
				owner := *recipient
				affected[i].OwnerAgentID = &owner
			}
		}
		if err := p.store.UpdateChannelTasks(ctx, channel.ID, affected); err != nil {
			return err
		}
		p.interruptTasksLocked(ctx, affected)
		p.wakeLocked(ctx, channel.ID)
		return nil
	}
	return errInvalid("unknown channel command type")
}

// channelTaskDescendants mirrors Bun descendants(): the task itself
// plus its parentTaskId closure, terminal rows excluded. The input
// order is preserved, so revision bumps apply in stored order.
func channelTaskDescendants(tasks []ChannelTask, id string) []ChannelTask {
	selected := map[string]bool{id: true}
	for changed := true; changed; {
		changed = false
		for _, task := range tasks {
			if task.ParentTaskID != nil && selected[*task.ParentTaskID] && !selected[task.ID] {
				selected[task.ID] = true
				changed = true
			}
		}
	}
	out := make([]ChannelTask, 0, len(tasks))
	for _, task := range tasks {
		if selected[task.ID] && !channelTaskTerminal(task) {
			out = append(out, task)
		}
	}
	return out
}

// interruptTasksLocked interrupts the in-flight turns of the given
// tasks through the seam, then cancels their local turn contexts.
// The caller holds the lane; the runner interrupt signals the turn
// driver independently of the lane, and the pump goroutine that
// owns each turn clears its own in-flight entry when the runner
// call returns. Unknown or already-finished tasks are no-ops.
func (p *ChannelProducer) interruptTasksLocked(ctx context.Context, tasks []ChannelTask) {
	p.mu.Lock()
	snapshots := make([]*channelInflight, 0, len(tasks))
	for _, task := range tasks {
		if rec, ok := p.inflight[task.ID]; ok {
			snapshots = append(snapshots, rec)
		}
	}
	p.mu.Unlock()
	for _, rec := range snapshots {
		threadID, _, _ := p.store.ChannelContextThread(ctx, rec.channelID, rec.agentID)
		p.runner.InterruptChannelTurn(ctx, ChannelInterruptRequest{
			ChannelID: rec.channelID,
			TaskID:    rec.taskID,
			AgentID:   rec.agentID,
			ThreadID:  threadID,
		})
		rec.cancel()
	}
}

// channelDispatch is the immutable snapshot one pump goroutine
// runs: everything the runner needs, copied before the goroutine
// starts so no field races a later command.
type channelDispatch struct {
	channelID        string
	taskID           string
	agentID          string
	threadID         string
	requestMessageID string
	text             string
	instruction      string
	draftIDs         []string
	replyTo          *string
	revision         int64
}

// wakeLocked dispatches queued/waiting tasks with an owner, one
// turn per agent at a time (the turns driver holds the same rule
// per agent; a busy answer parks the task in `waiting` for the next
// wake). The caller holds the lane; each dispatch transitions the
// task to running and registers its in-flight entry before the
// goroutine starts.
func (p *ChannelProducer) wakeLocked(ctx context.Context, channelID string) {
	tasks, err := p.store.ListChannelTasks(ctx, channelID)
	if err != nil {
		p.log("channels: wake list tasks channel=%s: %v", channelID, err)
		return
	}
	channel, found, err := p.store.Get(ctx, channelID)
	if err != nil || !found {
		if err != nil {
			p.log("channels: wake get channel=%s: %v", channelID, err)
		}
		return
	}
	if channel.Archived {
		// Bun pump: archived channels never dispatch (the archive
		// command itself pauses open tasks in the Bun service; the
		// Go core archive stays a flag flip, so this guard is what
		// keeps queued work from running under an archived channel).
		return
	}
	eligible, err := p.eligibleMembers(ctx, channel)
	if err != nil {
		p.log("channels: wake eligible channel=%s: %v", channelID, err)
		return
	}
	for _, task := range tasks {
		if task.State != ChannelTaskQueued && task.State != ChannelTaskWaiting {
			continue
		}
		if task.OwnerAgentID == nil {
			continue
		}
		agentID := *task.OwnerAgentID
		if !channelContainsID(eligible, agentID) {
			continue
		}
		p.mu.Lock()
		_, taskBusy := p.inflight[task.ID]
		_, agentBusy := p.byAgent[agentID]
		p.mu.Unlock()
		if taskBusy || agentBusy {
			continue
		}
		threadID, err := p.store.EnsureChannelContext(ctx, channelID, agentID, channel.Name)
		if err != nil {
			p.log("channels: wake thread channel=%s agent=%s: %v", channelID, agentID, err)
			continue
		}
		running := task
		running.State = ChannelTaskRunning
		running.Revision++
		running.AssignmentCount++
		if err := p.store.UpdateChannelTasks(ctx, channelID, []ChannelTask{running}); err != nil {
			p.log("channels: wake mark running task=%s: %v", task.ID, err)
			continue
		}
		dispatch := p.dispatchSnapshot(ctx, channelID, running, agentID, threadID)
		turnCtx, cancel := context.WithTimeout(p.ctx, defaultTurnTimeout)
		dispatchCtx := channelDispatchContext{
			dispatch: dispatch,
			cancel:   cancel,
		}
		p.mu.Lock()
		p.inflight[task.ID] = &channelInflight{
			channelID: channelID,
			taskID:    task.ID,
			agentID:   agentID,
			revision:  running.Revision,
			cancel:    cancel,
		}
		p.byAgent[agentID] = task.ID
		p.mu.Unlock()
		p.wg.Add(1)
		go p.runTurn(turnCtx, dispatchCtx)
	}
}

// channelDispatchContext bundles the turn-context cancel with its
// dispatch snapshot: the cancel must be called exactly by the
// goroutine that owns the turn (plus stop, which cancels early),
// never leaked by the lane that created it.
type channelDispatchContext struct {
	dispatch channelDispatch
	cancel   context.CancelFunc
}

// dispatchSnapshot copies everything one turn needs. Text is the
// newest source message text when one is stored (a continued task's
// follow-up), else the task instruction (the common new-task case,
// where they are the same).
func (p *ChannelProducer) dispatchSnapshot(ctx context.Context, channelID string, task ChannelTask, agentID, threadID string) channelDispatch {
	text := task.Instruction
	var replyTo *string
	if len(task.SourceMessageIDs) > 0 {
		last := task.SourceMessageIDs[len(task.SourceMessageIDs)-1]
		if record, found, err := p.store.GetChannelMessage(ctx, channelID, last); err == nil && found {
			if record.Message.Text != "" {
				text = record.Message.Text
			}
			if record.Message.ReplyToMessageID != nil {
				value := *record.Message.ReplyToMessageID
				replyTo = &value
			}
		}
	}
	return channelDispatch{
		channelID:        channelID,
		taskID:           task.ID,
		agentID:          agentID,
		threadID:         threadID,
		requestMessageID: task.RequestMessageID,
		text:             text,
		instruction:      task.Instruction,
		draftIDs:         append([]string{}, task.AttachmentDraftIDs...),
		replyTo:          replyTo,
		revision:         task.Revision,
	}
}

// runTurn executes one dispatched turn and finalizes its task. It
// is the only goroutine the producer spawns, and it always exits:
// the runner returns on turn end, interrupt, timeout, or producer
// Close (the turn context derives from p.ctx). On exit it clears
// its in-flight entry BEFORE the completion wake, so the freed
// agent can redispatch in the same wake.
func (p *ChannelProducer) runTurn(turnCtx context.Context, dc channelDispatchContext) {
	defer p.wg.Done()
	defer dc.cancel()
	d := dc.dispatch

	result, err := p.runner.SendToChannelThread(turnCtx, ChannelTurnRequest{
		ChannelID:          d.channelID,
		TaskID:             d.taskID,
		RequestMessageID:   d.requestMessageID,
		AgentID:            d.agentID,
		ThreadID:           d.threadID,
		Text:               d.text,
		Instruction:        d.instruction,
		AttachmentDraftIDs: append([]string(nil), d.draftIDs...),
		ReplyToMessageID:   d.replyTo,
		Timeout:            defaultTurnTimeout,
	})

	p.mu.Lock()
	if rec, ok := p.inflight[d.taskID]; ok && rec.revision == d.revision {
		delete(p.inflight, d.taskID)
		if p.byAgent[d.agentID] == d.taskID {
			delete(p.byAgent, d.agentID)
		}
	}
	p.mu.Unlock()

	if p.ctx.Err() != nil {
		// Producer closing: leave the stored task untouched rather
		// than racing daemon shutdown writes. A running row at
		// boot is recovered by the next wake-side sweep the
		// coordinator owns (see the lane report).
		p.log("channels: turn ended during close channel=%s task=%s agent=%s status=%s err=%v",
			d.channelID, d.taskID, d.agentID, result.Status, err)
		return
	}

	lane := p.laneFor(d.channelID)
	lane.Lock()
	defer lane.Unlock()

	current, found, gerr := p.store.GetChannelTask(p.ctx, d.channelID, d.taskID)
	if gerr != nil {
		p.log("channels: turn reload task=%s: %v", d.taskID, gerr)
		return
	}
	if !found || current.Revision != d.revision || current.State != ChannelTaskRunning {
		// Stale: a command stopped/reassigned/cancelled/resumed the
		// task while its turn ran. The newer state wins; wake so a
		// re-queued task redispatches on the freed agent.
		p.wakeLocked(p.ctx, d.channelID)
		return
	}

	updated := *current
	switch {
	case err != nil && errors.Is(err, ErrTurnBusy):
		updated.State = ChannelTaskWaiting
		updated.Error = nil
		updated.Revision++
	case err != nil || result.Status == channelTurnFailed:
		updated.State = ChannelTaskFailed
		message := channelTaskFailedError
		if err != nil {
			message = truncateUTF16(err.Error(), 100000)
		}
		updated.Error = &message
		updated.Revision++
	case result.Status == channelTurnInterrupted:
		// Not a stale stop (those bump the revision above): the
		// turn itself ended interrupted, so the task parks paused
		// like a Bun interrupted assignment. Partial reply text is
		// dropped (documented divergence).
		stopped := channelTaskStoppedError
		updated.State = ChannelTaskPaused
		updated.Error = &stopped
		updated.Revision++
	case result.Status != channelTurnCompleted:
		// An adapter that answers neither completed, interrupted
		// nor failed (or no status at all) failed the turn: never
		// persist its text as a reply.
		failed := channelTaskFailedError
		updated.State = ChannelTaskFailed
		updated.Error = &failed
		updated.Revision++
	default:
		reply := truncateUTF16(result.Reply, 100000)
		if reply != "" {
			name := result.AgentName
			if name == "" {
				name = d.agentID
			}
			record := ChannelMessageRecord{
				ID:        newUUID(),
				ChannelID: d.channelID,
				Author: ChannelMessageAuthor{
					Kind: "agent",
					ID:   d.agentID,
					Name: truncateUTF16(name, 120),
				},
				TaskID:     &d.taskID,
				Superseded: false,
				Message: ChannelConversationMessage{
					Text:      reply,
					Author:    "assistant",
					CreatedAt: nowRFC3339Millis(),
					Status:    "completed",
				},
			}
			record.Message.ID = record.ID
			if _, aerr := p.store.AppendChannelMessage(p.ctx, record); aerr != nil {
				p.log("channels: append reply task=%s: %v", d.taskID, aerr)
				failed := channelTaskFailedError
				updated.State = ChannelTaskFailed
				updated.Error = &failed
				updated.Revision++
				break
			}
		}
		updated.State = ChannelTaskCompleted
		updated.Error = nil
		updated.Revision++
	}

	if uerr := p.store.UpdateChannelTasks(p.ctx, d.channelID, []ChannelTask{updated}); uerr != nil {
		p.log("channels: finalize task=%s: %v", d.taskID, uerr)
		return
	}
	if _, berr := p.bumpChannelLocked(p.ctx, d.channelID); berr != nil {
		p.log("channels: finalize bump channel=%s: %v", d.channelID, berr)
		return
	}
	p.wakeLocked(p.ctx, d.channelID)
}

// --- recipient resolution ---------------------------------------------------

var channelChatTagPattern = regexp.MustCompile(`@\[([^\]\r\n]+)\]\((agent|skill|mcp|quote|tab|thread)(\+uri)?:([^)\r\n]+)\)`)

// channelRecipients mirrors Bun #recipients minus the typed-address
// form: the explicit recipient first, then leading chat-tag
// mentions, then @everyone expands to every eligible member.
func channelRecipients(eligible []string, text string, explicit *string) []string {
	mentions, everyone := leadingChannelAddress(text, eligible)
	out := []string{}
	seen := map[string]bool{}
	add := func(id string) {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	if explicit != nil {
		add(*explicit)
	}
	if len(mentions) > 0 || everyone {
		for _, id := range mentions {
			add(id)
		}
	}
	if everyone {
		for _, id := range eligible {
			add(id)
		}
	}
	return out
}

// leadingChannelAddress scans the leading address of a message the
// way Bun leadingAddress does: separators (whitespace, commas, &,
// "and", @everyone) may precede each @[name](kind:id) reference;
// agent references collect, quote references pass through, any
// other reference or non-separator content ends the address. The
// @everyone flag also counts when it appears in the separator
// prefix before non-address content. Percent-encoded (+uri) ids
// are decoded; plain ids pass through verbatim.
func leadingChannelAddress(text string, eligible []string) (mentions []string, everyone bool) {
	matches := channelChatTagPattern.FindAllStringSubmatchIndex(text, -1)
	end := 0
	for i := 0; i <= len(matches); i++ {
		gapEnd := len(text)
		var match []int
		if i < len(matches) {
			match = matches[i]
			gapEnd = match[0]
		}
		gapEveryone, consumed := scanChannelAddressGap(text[end:gapEnd])
		everyone = everyone || gapEveryone
		if i == len(matches) || !consumed {
			break
		}
		kind := text[match[2]:match[3]]
		if kind != "agent" && kind != "quote" {
			break
		}
		if kind == "agent" {
			id := text[match[6]:match[7]]
			if len(match) > 4 && match[4] >= 0 {
				if decoded, derr := url.PathUnescape(id); derr == nil {
					id = decoded
				}
			}
			if channelContainsID(eligible, id) {
				mentions = append(mentions, id)
			}
		}
		end = match[1]
	}
	return mentions, everyone
}

// scanChannelAddressGap consumes one separator run and reports
// whether the whole gap was separators, plus whether @everyone
// appeared in the consumed prefix (Bun counts it from the matched
// separator prefix even when the gap is not fully consumed).
func scanChannelAddressGap(gap string) (everyone bool, consumed bool) {
	rest := gap
	for rest != "" {
		switch {
		case rest[0] == ' ' || rest[0] == '\t' || rest[0] == '\n' || rest[0] == '\r' || rest[0] == ',' || rest[0] == '&':
			rest = rest[1:]
		case len(rest) >= 3 && strings.EqualFold(rest[:3], "and") &&
			(len(rest) == 3 || !isChannelAddressWordByte(rest[3])):
			rest = rest[3:]
		case len(rest) >= len("@everyone") && strings.EqualFold(rest[:len("@everyone")], "@everyone") &&
			(len(rest) == len("@everyone") || !isChannelAddressWordByte(rest[len("@everyone")])):
			everyone = true
			rest = rest[len("@everyone"):]
		default:
			return everyone, false
		}
	}
	return everyone, true
}

// isChannelAddressWordByte reports whether the byte at a word
// boundary can continue a word (letter, digit, underscore, quote or
// hyphen), mirroring the Bun (?![\p{L}\p{N}_'’-]) lookahead loosely
// at byte level: UTF-8 continuation bytes count as word bytes, so a
// boundary before a multibyte letter is still a word boundary.
func isChannelAddressWordByte(b byte) bool {
	if b >= 0x80 {
		return true
	}
	return b == '_' || b == '\'' || b == '-' ||
		(b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
