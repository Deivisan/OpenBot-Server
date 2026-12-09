package turns

import (
	"reflect"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Agent-events apply sink composition (lane agent_events_apply):
// the single call surface the coordinator installs to switch the
// ACP tool-call sink from fold+tracker to fold+tracker+plan and to
// register the analytics usage recorder exactly once. Everything
// here delegates to the agent_events_final producers
// (agent_events_final_producer.go); this file adds only the
// composition order, the bare-feed wrapper and the idempotent
// recorder registration the daemon wiring needs.
//
// Coordinator anchors (exact lines in docs/lanes/
// agent_events_apply.md):
//
//   - uiblocks_ext.go uiBlockToolCallSink: replace
//     d.ObserveAgentEventsToolCall(rec, upd) with
//     d.ObserveAgentEventsApplyToolCall(rec, upd) — NOT in addition
//     (the fold would run twice per update).
//   - daemon startup: AgentEventsApplyWiring.Attach (remote
//     package) registers the recorder; drivers built without the
//     wiring may call AttachAgentEventsApplyUsageRecorder directly.

// ObserveAgentEventsApplyToolCall is the composed ACP sink for one
// turn record: subagent fold FIRST, agent-events tracker SECOND
// (turn-progress events to the attached hook), todowrite plan
// producer LAST, firing the armed snapshot hook when the derived
// plan step changes (non-quiet turns only). It is exactly
// ObserveAgentEventsFinalToolCall under the name the coordinator
// installs; the final-lane name stays the internal step so either
// anchor works during the transition. Nil driver/record are
// no-ops, matching foldToolCall.
func (d *Driver) ObserveAgentEventsApplyToolCall(rec *turnRecord, upd acp.ToolCallUpdate) {
	if d == nil || rec == nil {
		return
	}
	d.ObserveAgentEventsFinalToolCall(rec, upd)
}

// AgentEventsApplyToolCallSink returns the ObserveAgentEventsApply-
// ToolCall closure for one turn record, for registrations that
// hold a bare acp.ToolCallUpdate sink instead of calling the
// multiplexer in uiblocks_ext.go. The returned sink is safe for
// concurrent use exactly like the sink it replaces.
func (d *Driver) AgentEventsApplyToolCallSink(rec *turnRecord) func(acp.ToolCallUpdate) {
	return func(upd acp.ToolCallUpdate) {
		d.ObserveAgentEventsApplyToolCall(rec, upd)
	}
}

// WrapAgentEventsApplyToolCallSink is the composed sink for bare
// feeds (callers that hold agent/thread/turn ids instead of a
// turnRecord — tests and alternate conduits). Per update, in
// order: next FIRST (typically the subagent fold, or a fake in
// tests), then tracker.Observe (turn-progress events to hook),
// then the todowrite plan producer; a derived-step change fires
// onPlanChange. Quiet feeds fold tracker + plan state but emit
// nothing (the driver chunk convention). A nil tracker makes the
// wrapper exactly next; a nil hook folds silently; a nil now
// stamps with time.Now. The result is safe for concurrent calls
// when next and hook are (the tracker serializes itself).
func WrapAgentEventsApplyToolCallSink(tracker *AgentEventsTracker, hook func(map[string]any), onPlanChange func(), quiet bool, now func() time.Time, next AgentEventsToolCallFeed) AgentEventsToolCallFeed {
	return func(agentID, threadID, turnID string, upd acp.ToolCallUpdate) {
		if next != nil {
			next(agentID, threadID, turnID, upd)
		}
		if tracker == nil {
			return
		}
		stamp := time.Now()
		if now != nil {
			stamp = now()
		}
		events := tracker.Observe(agentID, threadID, turnID, upd, stamp)
		if hook != nil && !quiet {
			for _, ev := range events {
				hook(ev.Map())
			}
		}
		// The plan producer folds even for quiet feeds (the final
		// sink's convention); quiet suppresses only the hook.
		if tracker.ObserveFinalPlanTool(agentID, threadID, turnID, upd) && onPlanChange != nil && !quiet {
			onPlanChange()
		}
	}
}

// agentEventsApplyRecorderIsNil reports whether an
// AgentEventsFinalUsageRecorder interface value is nil or wraps a
// typed-nil concrete value (the classic trap: a (*SQLStore)(nil)
// boxed in the interface is != nil and its writer would panic on
// the nil db handle). Only the kinds that can be nil are probed.
func agentEventsApplyRecorderIsNil(recorder teamapi.AgentEventsFinalUsageRecorder) bool {
	if recorder == nil {
		return true
	}
	v := reflect.ValueOf(recorder)
	switch v.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Chan, reflect.Func, reflect.Interface, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// AttachAgentEventsApplyUsageRecorder registers the analytics
// usage recorder (teamapi *SQLStore in production, a fake in
// tests) unless one is already registered: first registration
// wins, later calls are no-ops returning false. It reports
// whether this call performed the registration. A nil recorder
// (including a typed-nil concrete) never registers and never
// reports success — the Record* glue stays a no-op without a real
// recorder, exactly as in agent_events_final_producer.go.
func (d *Driver) AttachAgentEventsApplyUsageRecorder(recorder teamapi.AgentEventsFinalUsageRecorder) bool {
	if d == nil || agentEventsApplyRecorderIsNil(recorder) {
		return false
	}
	if existing := d.agentEventsFinalRecorder(); !agentEventsApplyRecorderIsNil(existing) {
		return false
	}
	d.AttachAgentEventsFinalUsageRecorder(recorder)
	return true
}

// AgentEventsApplyRecorderAttached reports whether a real usage
// recorder is registered on this driver.
func (d *Driver) AgentEventsApplyRecorderAttached() bool {
	if d == nil {
		return false
	}
	return !agentEventsApplyRecorderIsNil(d.agentEventsFinalRecorder())
}
