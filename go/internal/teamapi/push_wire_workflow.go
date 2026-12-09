package teamapi

import (
	"context"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// Workflow-finish wiring for push-notification-workflows-v1
// (push-notification-workflows-v1.ts has no routes: the capability
// only gates delivery in the push service). This file is the seam
// between the workflow run engine (workflows_runs.go) and
// push.Service.NotifyWorkflowFinished (live_activity_workflow.go):
// the coordinator adds WorkflowFinishedHook to WorkflowRunsDeps,
// calls it from the settle site (and, for approvals, from the
// await-approval site — see the mapping rules below), and passes
// the hook built here. Until that wiring lands the hook is inert
// and the capability stays unannounced, exactly as in the Bun
// headless host (which passes no workflowNotices source).
//
// Bun timing (workflows.ts execute switch): an approval notice
// fires when the step parks in awaitApproval, with the node's
// question as text; an output notice fires for a target-less
// output node, before the step settles. The Go engine settles
// target-less output steps inline, so mapping output+done at the
// settle site preserves the observable order (notice after the
// row is done, one notice per settled step). Approval keeps the
// Bun timing: the mapping accepts only the parked end
// (Status "approval"), never the later decide-approve settle, so
// no duplicate notice can fire. The Go output runner seam also
// settles output steps whose node target is non-empty; those
// settle done through the same site and would notify here — a
// documented divergence from Bun (whose channel/github/etc.
// targets deliver through their own paths and stay silent here).
// The daemon can suppress that case later by filtering on the
// node target at the call site; the hook keeps the simple
// settle shape the brief asks for.

// WorkflowFinishedHook is the callback the run engine invokes
// when a step ends in a way Bun would notify about (see the file
// header). step is the stored step as the engine saw it at the
// settle/park site; end is the terminal (or parked) end being
// applied, already clipped by settleLocked. A nil hook disables
// the wiring entirely (and the capability announcement).
type WorkflowFinishedHook func(ctx context.Context, step StoredWorkflowStep, end WorkflowStepEnd)

// Ready reports whether the hook is wired. A nil hook is the
// honest "no producer" state the attach helper gates the
// push-notification-workflows-v1 announcement on.
func (h WorkflowFinishedHook) Ready() bool { return h != nil }

// PushWireNotifier is the delivery surface the hook needs.
// *push.Service satisfies it (NotifyWorkflowFinished exists on
// the service); tests substitute a fake. A typed-nil
// *push.Service passed here is safe: NotifyWorkflowFinished
// nil-checks its receiver.
type PushWireNotifier interface {
	NotifyWorkflowFinished(ctx context.Context, producer *push.WorkflowPushProducer, n push.WorkflowFinishedNotice)
}

// WorkflowFinishedEmitter observes every notice the hook builds,
// after the push delivery call. It mirrors the Bun
// WorkflowNoticeSource (`dependencies.notify` in workflows.ts,
// consumed by the push service's notice listener): an internal
// event seam, not a new bridge wire event — workflows-changed
// already covers the bridge side via OnChanged, and inventing a
// second wire event here would double-notify clients. Nil
// emitter = delivery only.
type WorkflowFinishedEmitter interface {
	EmitWorkflowFinished(ctx context.Context, n push.WorkflowFinishedNotice)
}

// WorkflowFinishedEmitterFunc adapts a plain func to
// WorkflowFinishedEmitter.
type WorkflowFinishedEmitterFunc func(ctx context.Context, n push.WorkflowFinishedNotice)

// EmitWorkflowFinished implements WorkflowFinishedEmitter.
func (f WorkflowFinishedEmitterFunc) EmitWorkflowFinished(ctx context.Context, n push.WorkflowFinishedNotice) {
	if f != nil {
		f(ctx, n)
	}
}

// PushWireWorkflowDeps builds a WorkflowFinishedHook.
// Notifier is required (the push service). Producer, when set,
// is used as-is and must carry both hooks or the constructor
// returns nil; otherwise Store builds the producer: Detail
// resolves the title through WorkflowStore.Detail (the same
// lookup the daemon's satellite TitleOf uses), and Allows
// answers true — the per-member halves of Bun's workflowAllows
// (member store, agent levels) have no Go counterpart (see
// workflows.go's visibility note: only the hidden-agent half is
// enforced in this host), and that half is applied by the hook
// itself below via HiddenSet, because push producer Allows
// never learns the workflowId. Member-active, muted, token and
// rules/level gates still run inside NotifyWorkflowFinished.
//
// HiddenSet, when set, is consulted before any notice is built:
// a workflow whose graph names a hidden agent never notifies
// (Bun workflowGraphVisible half). FallbackOutput /
// FallbackApproval are the localized bodies for preview-off
// registrations (Bun notification.workflowOutput /
// notification.workflowApproval); empty leaves the push
// service's text fallback in charge. Plain, when set, prepares
// the preview text (markdown strip/redaction live with the
// caller, as in the daemon's turn notices); nil collapses
// whitespace only. Logf receives skipped-build diagnostics.
type PushWireWorkflowDeps struct {
	Notifier         PushWireNotifier
	Producer         *push.WorkflowPushProducer
	Store            *WorkflowStore
	HiddenSet        func() map[string]bool
	FallbackOutput   string
	FallbackApproval string
	Plain            func(string) string
	Emitter          WorkflowFinishedEmitter
	Logf             func(format string, args ...any)
}

// NewPushWireWorkflowHook builds the hook, or returns nil when
// the wiring is incomplete (nil notifier, or neither a complete
// Producer nor a Store). Returning nil — not a no-op func — is
// load-bearing: the attach helper announces
// push-notification-workflows-v1 only for a non-nil hook.
func NewPushWireWorkflowHook(deps PushWireWorkflowDeps) WorkflowFinishedHook {
	if deps.Notifier == nil {
		return nil
	}
	producer := deps.Producer
	if producer == nil {
		if deps.Store == nil {
			return nil
		}
		store := deps.Store
		producer = &push.WorkflowPushProducer{
			Detail: func(workflowID string) (string, bool) {
				// The producer seam carries no context; the
				// store lookup is a local DB read (the daemon's
				// TitleOf does the same).
				detail, found, err := store.Detail(context.Background(), workflowID)
				if err != nil || !found || detail == nil {
					return "", false
				}
				return detail.Summary.Title, true
			},
			Allows: func(memberID string, protocol int, capabilities map[string]bool, need push.WorkflowPushNeed) bool {
				// See the deps comment: the hidden half runs in
				// the hook; every other gate runs in the push
				// service. Returning true here is not "allow
				// anyone": NotifyWorkflowFinished still applies
				// capability/token/muted/member/rules checks.
				return true
			},
		}
	}
	if producer.Detail == nil || producer.Allows == nil {
		return nil
	}
	plain := deps.Plain
	if plain == nil {
		plain = pushWirePlainText
	}
	logf := deps.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	hook := func(ctx context.Context, step StoredWorkflowStep, end WorkflowStepEnd) {
		if ctx == nil {
			ctx = context.Background()
		}
		title := ""
		if deps.Store != nil {
			detail, found, err := deps.Store.Detail(ctx, step.WorkflowID)
			if err != nil {
				logf("push_wire: workflow detail for %s: %v", step.WorkflowID, err)
				return
			}
			if found && detail != nil {
				title = detail.Summary.Title
				if deps.HiddenSet != nil && workflowHiddenSetHasAny(workflowGraphAgentIDs(&detail.Graph), deps.HiddenSet()) {
					return
				}
			}
		}
		if title == "" {
			// Explicit-producer path (no Store): the producer's
			// Detail is the title source the push service will
			// prefer for preview-off registrations anyway;
			// resolving it here keeps preview-on titles honest
			// instead of empty.
			if detailTitle, ok := producer.Detail(step.WorkflowID); ok {
				title = detailTitle
			}
		}
		notice, ok := PushWireNoticeFromStep(step, end, title, plain, deps.FallbackOutput, deps.FallbackApproval)
		if !ok {
			return
		}
		deps.Notifier.NotifyWorkflowFinished(ctx, producer, notice)
		if deps.Emitter != nil {
			deps.Emitter.EmitWorkflowFinished(ctx, notice)
		}
	}
	return hook
}

// PushWireNoticeFromStep maps one step end to the notice Bun's
// executor would emit, or reports false when the end is not a
// notifying one:
//
//   - kind "output", status "done" -> output notice (text:
//     end.Output, else the step's stored output, else its input);
//   - kind "approval", status "approval" (parked) -> approval
//     notice (text: end.Output — the coordinator passes the
//     node's question there — else the step input).
//
// Everything else is silent: failed/stopped/skipped ends never
// notify, and an approval settle (decide) must not re-notify
// what the park already announced. plain prepares Text;
// workflowTitle is the detail title (the push service prefers
// it when preview is off).
func PushWireNoticeFromStep(step StoredWorkflowStep, end WorkflowStepEnd, workflowTitle string, plain func(string) string, fallbackOutput, fallbackApproval string) (push.WorkflowFinishedNotice, bool) {
	if step.WorkflowID == "" {
		return push.WorkflowFinishedNotice{}, false
	}
	if plain == nil {
		plain = pushWirePlainText
	}
	switch {
	case step.Kind == "output" && end.Status == "done":
		return push.WorkflowFinishedNotice{
			Kind:          "output",
			WorkflowID:    step.WorkflowID,
			WorkflowTitle: workflowTitle,
			Text:          plain(pushWireEndText(end, step)),
			FallbackBody:  fallbackOutput,
		}, true
	case step.Kind == "approval" && end.Status == "approval":
		return push.WorkflowFinishedNotice{
			Kind:          "approval",
			WorkflowID:    step.WorkflowID,
			WorkflowTitle: workflowTitle,
			Text:          plain(pushWireEndText(end, step)),
			FallbackBody:  fallbackApproval,
		}, true
	}
	return push.WorkflowFinishedNotice{}, false
}

// pushWireEndText picks the notice text: the end's output wins
// (settleLocked already clipped it), then the step's stored
// output, then its input (Bun output notices carry step.input;
// approval notices carry the question the coordinator puts in
// end.Output, falling back to the step input here).
func pushWireEndText(end WorkflowStepEnd, step StoredWorkflowStep) string {
	if end.Output != nil && *end.Output != "" {
		return *end.Output
	}
	if step.Output != nil && *step.Output != "" {
		return *step.Output
	}
	if end.Output != nil {
		return *end.Output
	}
	return step.Input
}

// pushWirePlainText is the default Text preparation: whitespace
// collapsed and trimmed (the daemon's plainPreview without its
// length cap — the sealed fitting in the push service bounds
// the payload). No markdown stripping or redaction exists in
// this host; callers needing it pass Plain.
func pushWirePlainText(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// workflowHiddenSetHasAny reports whether any graph agent id is
// in the hidden set (the workflows.go hidden half, over a plain
// set instead of a request).
func workflowHiddenSetHasAny(agentIDs []string, hidden map[string]bool) bool {
	if len(hidden) == 0 {
		return false
	}
	for _, id := range agentIDs {
		if hidden[id] {
			return true
		}
	}
	return false
}
