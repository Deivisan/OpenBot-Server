package push

import (
	"context"
	"strings"
)

// Workflow push notices (push-notification-workflows-v1.ts has no
// routes of its own: the capability only gates delivery). This file
// is the Go producer seam for the Bun desktop
// PushNotificationService.#deliverWorkflowNotice
// (src/main/push-notifications.ts): when a workflow finishes, the
// host hands the finished notice here and every phone registration
// that announced push-notification-workflows-v1 receives a sealed
// kind:"workflow" push through the existing relay sender.
//
// The Bun headless host does not wire this producer (it passes no
// workflowNotices/workflowDetail/workflowAllows and announces the
// capability only when both push notifications and workflows exist,
// team-api-server.ts:3881). The Go host has the workflow engine
// (teamapi workflows) and the push service, but the finish event
// seam between them lives in the daemon, so this producer is inert
// until the coordinator calls NotifyWorkflowFinished from the
// workflow-finish site. Delivery mirrors the desktop gates:
// capability on the registration, a detail lookup and an allows
// check present (both absent = no delivery, exactly the Bun
// `if (!detail || !allows) return`), muted/token/member-active
// checks from #reaches, the saved-rules verdict or the level gate,
// and send-while-open (a workflow notice is never held for a
// connected phone).

// WorkflowPushCapability is the capability a registration must
// announce for workflow notices to reach it
// (push-notification-workflows-v1.ts).
const WorkflowPushCapability = "push-notification-workflows-v1"

// WorkflowPushNeed is the access a workflow notice needs from the
// registration's member (Bun WorkflowPushNeed).
type WorkflowPushNeed string

const (
	// WorkflowPushNeedView gates an output notice.
	WorkflowPushNeedView WorkflowPushNeed = "view"
	// WorkflowPushNeedChat gates an approval notice.
	WorkflowPushNeedChat WorkflowPushNeed = "chat"
)

// WorkflowFinishedNotice is one finished workflow handed to the push
// service (Bun WorkflowNotice in src/backend/workflows/workflows.ts).
// Text must already be the plain preview text (the daemon strips
// markdown and redacts, as its turn notices do); FallbackBody is the
// localized body used when the registration has previews off (Bun
// notification.workflowOutput / notification.workflowApproval).
type WorkflowFinishedNotice struct {
	Kind          string // "output" | "approval"
	WorkflowID    string
	WorkflowTitle string
	Text          string
	FallbackBody  string
}

// WorkflowPushProducer is the detail/allows seam the daemon wires
// (Bun workflowDetail + workflowAllows). Detail resolves the detail
// title for a workflow (the graph itself stays in teamapi: push
// cannot import it). Allows decides per registration whether the
// member may see the workflow at the needed access level. Either
// hook nil disables delivery entirely.
type WorkflowPushProducer struct {
	Detail func(workflowID string) (title string, ok bool)
	Allows func(memberID string, protocol int, capabilities map[string]bool, need WorkflowPushNeed) bool
}

// NotifyWorkflowFinished delivers a finished-workflow notice to
// every registration that reaches it (see the file header). It is
// the only production caller for workflow kinds; delivery is
// asynchronous like Notify (Wait observes completion).
func (s *Service) NotifyWorkflowFinished(ctx context.Context, producer *WorkflowPushProducer, n WorkflowFinishedNotice) {
	if s == nil || producer == nil || producer.Detail == nil || producer.Allows == nil {
		return
	}
	if n.WorkflowID == "" || (n.Kind != "output" && n.Kind != "approval") {
		return
	}
	detailTitle, ok := producer.Detail(n.WorkflowID)
	if !ok {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	approval := n.Kind == "approval"
	need := WorkflowPushNeedView
	if approval {
		need = WorkflowPushNeedChat
	}

	type target struct {
		reg    *registration
		notice Notice
	}
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	now := s.now()
	var targets []target
	for _, reg := range s.registrations {
		if !reg.capabilities[WorkflowPushCapability] {
			continue
		}
		// iOS with no device token cannot receive a push;
		// Android always has one (validated at register).
		if !reg.value.android && reg.value.token == nil {
			continue
		}
		if reg.value.mutedUntil != nil && *reg.value.mutedUntil*1000 > now {
			continue
		}
		if s.opts.MemberActive != nil && !s.opts.MemberActive(reg.stored.MemberID) {
			s.removeLocked(reg)
			continue
		}
		caps := make(map[string]bool, len(reg.capabilities))
		for cap, on := range reg.capabilities {
			caps[cap] = on
		}
		if !producer.Allows(reg.stored.MemberID, reg.stored.Protocol, caps, need) {
			continue
		}
		notice := workflowNoticeContent(n, detailTitle, reg.value.preview)
		if !s.workflowNoticeAllowed(reg, notice, approval, now) {
			continue
		}
		targets = append(targets, target{reg: reg, notice: notice})
	}
	s.mu.Unlock()

	for _, t := range targets {
		s.wg.Add(1)
		go func(reg *registration, notice Notice) {
			defer s.wg.Done()
			s.sendWithRetry(ctx, reg, notice)
		}(t.reg, t.notice)
	}
}

// workflowNoticeAllowed applies the Bun level/rules gate: saved
// notification rules decide when present; otherwise an output
// notice requires level "all" and an approval notice passes every
// level this host stores (the Bun "nothing" server level has no Go
// counterpart in the registration value).
func (s *Service) workflowNoticeAllowed(reg *registration, n Notice, approval bool, now int64) bool {
	if verdict := rulesVerdictOf(s.opts.Rules, reg.stored.MemberID, n, now, false); verdict.Present {
		return verdict.Allowed
	}
	if approval {
		return true
	}
	return reg.value.level == LevelAll
}

// workflowNoticeContent builds the sealed notice for one
// registration (Bun #deliverWorkflowNotice content): the phone's
// preview opt-in chooses between the notice text and the localized
// fallback, and the title is trimmed. AgentID carries the workflow
// id and the sealed kind is always "workflow", approval included.
func workflowNoticeContent(n WorkflowFinishedNotice, detailTitle string, preview bool) Notice {
	title := strings.TrimSpace(detailTitle)
	if preview {
		title = strings.TrimSpace(n.WorkflowTitle)
	}
	body := strings.TrimSpace(n.FallbackBody)
	if preview {
		if text := strings.TrimSpace(n.Text); text != "" {
			body = text
		}
	}
	if body == "" {
		body = strings.TrimSpace(n.Text)
	}
	return Notice{
		AgentID: n.WorkflowID,
		Kind:    KindWorkflow,
		Title:   title,
		Body:    body,
	}
}
