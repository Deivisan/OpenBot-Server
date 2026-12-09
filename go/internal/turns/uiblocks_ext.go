package turns

import (
	"context"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// UI block sink wiring (lane uiblocks2): the turns half of the
// producer chain the derivation lane (uiblocks.go) left as seams.
//
//   - acp forwards tool_call session updates through
//     Client.SetToolCallSink (acp/subagents_producer.go), but the
//     slot is single and runTurn registers only foldToolCall
//     (subagents). uiBlockToolCallSink below is the multiplexer:
//     it folds subagents exactly as today and additionally feeds
//     the attached UiBlockProducer, so one coordinator line in
//     runTurn lights both consumers without either knowing the
//     other. With no producer attached it behaves byte-identically
//     to the status quo.
//   - The persistent sink writes each derived block through the
//     teamapi store (InsertMessageWithUiBlock — the Bun
//     #persistQuestionPrompt shape), idempotently by message id,
//     then notifies the sync message-appended hook (the
//     question_prompt row is a real persisted message) and the
//     optional prompt hook the daemon uses to broadcast the Bun
//     `prompt` event. It runs on the acp forwarder's goroutine
//     (forwardToolCallUpdate spawns one per update, like
//     OnPending), never on the ACP read loop, and carries no
//     request context: the sink signature has none, and the
//     persist must outlive whichever route started the turn (the
//     producer's ToolCallSink precedent uses Background for the
//     same reason).
//
// Gating that is not the producer's (Bun surfaceUiBlock refusals:
// messaging-thread and channel threads for the sensitive cards)
// stays caller-owned state: UiBlockPersistOptions.Skip is the
// seam. A skipped block is dropped after derivation — the daemon
// wires Skip to whatever thread classification it owns; the
// pending-answer lane additionally needs the refusal text to
// reach the blocked MCP tool call, which this sink cannot do (it
// only observes the already-running call). Until the MCP bridge
// offers the ui tools and holds their calls for answers, live
// blocks can only come from tool calls an external MCP server
// surfaces under a ui-block tool name — see the coordinator
// lines in docs/lanes/uiblocks2.md.

// UiBlockStore is the persistence the persistent sink needs:
// the question_prompt insert plus the existence probe that makes
// surfacing idempotent (Bun #persistQuestionPrompt finds the
// existing message and does not append twice).
// *teamapi.SQLStore satisfies it.
type UiBlockStore interface {
	InsertMessageWithUiBlock(ctx context.Context, threadID, messageID, turnID, requestID, text string, block *teamapi.ConversationUiBlock, questions []teamapi.AgentPromptQuestion) error
	MessageRow(ctx context.Context, threadID, messageID string) (*teamapi.MessageRow, error)
}

// UiBlockPersistOptions tunes the persistent sink. Skip, when set
// and true for (agentID, threadID), drops the block without
// persisting (the Bun messaging/channel refusal seam). Logf, when
// set, receives persist failures: the sink never fails the turn
// for a card write (the agent's tool call outcome is the pending
// lane's business, not the observer's).
type UiBlockPersistOptions struct {
	Skip func(agentID, threadID string) bool
	Logf func(format string, args ...any)
}

func (o UiBlockPersistOptions) logf(format string, args ...any) {
	if o.Logf != nil {
		o.Logf(format, args...)
	}
}

// uiBlocksExtState is the per-driver producer/hook slot. The
// sync.Map registry keyed by *Driver (the sync_msg_hooks.go
// precedent) keeps this lane out of the Driver struct in
// turns.go.
type uiBlocksExtState struct {
	mu         sync.Mutex
	producer   *UiBlockProducer
	promptHook func(UiBlockSurfaced)
}

var uiBlocksExtStates sync.Map // *Driver -> *uiBlocksExtState

func (d *Driver) uiBlocksExt() *uiBlocksExtState {
	if d == nil {
		return &uiBlocksExtState{}
	}
	if existing, ok := uiBlocksExtStates.Load(d); ok {
		return existing.(*uiBlocksExtState)
	}
	st := &uiBlocksExtState{}
	actual, _ := uiBlocksExtStates.LoadOrStore(d, st)
	return actual.(*uiBlocksExtState)
}

func (s *uiBlocksExtState) producerNow() *UiBlockProducer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.producer
}

func (s *uiBlocksExtState) promptHookNow() func(UiBlockSurfaced) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.promptHook
}

// AttachUiBlockProducer registers the producer the multiplexed
// tool-call sink feeds. A nil producer detaches (the sink then
// folds subagents only, exactly as before this lane). Safe for
// concurrent use with uiBlockToolCallSink; call once at startup.
func (d *Driver) AttachUiBlockProducer(p *UiBlockProducer) {
	if d == nil {
		return
	}
	st := d.uiBlocksExt()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.producer = p
}

// AttachUiBlockPromptHook registers the downstream hook each
// successfully persisted question_prompt forwards to (the daemon
// passes its prompt-event broadcast). A nil hook detaches. The
// hook runs on the sink goroutine after the persist committed,
// with no lock held.
func (d *Driver) AttachUiBlockPromptHook(hook func(UiBlockSurfaced)) {
	if d == nil {
		return
	}
	st := d.uiBlocksExt()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.promptHook = hook
}

// observationFromACP maps one acp tool-call update onto the
// producer's observation shape (the seam turns/uiblocks.go
// named). Child-session updates carry no RawInput and never
// derive: the producer only acts on tool_call updates.
func observationFromACP(upd acp.ToolCallUpdate) ToolCallObservation {
	return ToolCallObservation{
		ToolCallID: upd.ToolCallID,
		Name:       upd.Name,
		Title:      upd.Title,
		Kind:       upd.Kind,
		Status:     upd.Status,
		UpdateKind: upd.UpdateKind,
		RawInput:   upd.RawInput,
		RawOutput:  upd.RawOutput,
	}
}

// ACPSink returns the closure an ACP client (or the multiplexer
// below) calls for one (agent, thread, turn): it adapts each acp
// update to a ToolCallObservation and derives through the
// producer. A nil producer drops every update.
func (p *UiBlockProducer) ACPSink(agentID, threadID, turnID string) func(acp.ToolCallUpdate) {
	sink := p.ToolCallSink(agentID, threadID, turnID)
	return func(upd acp.ToolCallUpdate) {
		if p == nil {
			return
		}
		sink(observationFromACP(upd))
	}
}

// uiBlockToolCallSink is the multiplexed ACP tool-call sink for
// one turn: subagent folding (unchanged) plus ui-block derivation
// when a producer is attached. runTurn registers it in place of
// the bare foldToolCall closure (coordinator line, see the lane
// report). It runs on the acp forwarder's goroutine per update;
// the producer is stateless and the store serializes writes, so
// concurrent updates need no extra locking here.
func (d *Driver) uiBlockToolCallSink(rec *turnRecord) func(acp.ToolCallUpdate) {
	return func(upd acp.ToolCallUpdate) {
		if d == nil || rec == nil {
			return
		}
		d.ObserveAgentEventsApplyToolCall(rec, upd)
		d.ObserveSettingLinkMarkerToolCall(rec, upd)
		if p := d.uiBlocksExt().producerNow(); p != nil {
			p.ACPSink(rec.agentID, rec.threadID, rec.id)(upd)
		}
	}
}

// uiBlockPersistSink builds the UiBlockSink that persists each
// surfaced block as its question_prompt message. Failures are
// logged through opts, never propagated: derivation already
// returned the block to its caller, and a lost card must not fail
// the agent's turn.
func (d *Driver) uiBlockPersistSink(store UiBlockStore, opts UiBlockPersistOptions) UiBlockSink {
	return func(s UiBlockSurfaced) {
		if store == nil {
			opts.logf("turns: ui-block persist without store agent=%s block=%s", s.AgentID, s.Block.BlockID)
			return
		}
		if s.ThreadID == "" {
			opts.logf("turns: ui-block persist without thread agent=%s block=%s", s.AgentID, s.Block.BlockID)
			return
		}
		if opts.Skip != nil && opts.Skip(s.AgentID, s.ThreadID) {
			return
		}
		requestID := s.ToolCallID
		if requestID == "" {
			requestID = s.Block.BlockID
		}
		messageID := teamapi.QuestionPromptMessageID(s.TurnID, requestID)
		// No caller context exists on this path (see the file
		// header): Background, bounded by the store's own
		// busy timeout, mirroring ToolCallSink.
		ctx := context.Background()
		if row, err := store.MessageRow(ctx, s.ThreadID, messageID); err == nil && row != nil {
			return // already surfaced (Bun existing-message check)
		}
		text := teamapi.UiBlockQuestionPromptText(s.Questions)
		block := s.Block
		if err := store.InsertMessageWithUiBlock(ctx, s.ThreadID, messageID, s.TurnID, requestID, text, &block, s.Questions); err != nil {
			opts.logf("turns: ui-block persist agent=%s thread=%s message=%s: %v", s.AgentID, s.ThreadID, messageID, err)
			return
		}
		d.notifySyncMessageAppended(s.AgentID)
		if hook := d.uiBlocksExt().promptHookNow(); hook != nil {
			hook(s)
		}
	}
}

// NewPersistentUiBlockProducer builds the producer with the
// persistent sink (unless opts.Sink is preset — a caller-provided
// sink then owns the write path entirely) and registers it on
// the driver so uiBlockToolCallSink feeds it. The daemon calls
// it once at startup with the SQL store; tests call it with
// fakes. Vault/plan-card/Gmail seams ride opts unchanged.
func (d *Driver) NewPersistentUiBlockProducer(store UiBlockStore, opts UiBlockProducerOptions, persist UiBlockPersistOptions) *UiBlockProducer {
	if opts.Sink == nil {
		opts.Sink = d.uiBlockPersistSink(store, persist)
	}
	p := NewUiBlockProducer(opts)
	d.AttachUiBlockProducer(p)
	return p
}
