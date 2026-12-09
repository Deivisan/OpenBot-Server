// Thread notice producer: turn-completed events from the turn driver
// become push notices (Bun push-notifications.ts #deliver for
// thread-turn-completed), handed to the push service pre-built — the
// service seals and sends them, it does not build titles or bodies.
//
// Wiring (coordinator, in daemon.New — daemon.go is not touched by this
// lane): build the producer next to the push service and call it from
// the turn driver's Emit, before the glue branch, so notices go out
// whether or not the bridge exists:
//
//	d.notices = NewNoticeProducer(d.push, d.sqlStore, d.logf)
//	Emit: func(ev turns.Event) {
//		if d.notices != nil {
//			d.notices.OnTurnEvent(d.ctx, ev)
//		}
//		if d.remoteGlue != nil {
//			d.remoteGlue.EmitTurnEvent(ev)
//			return
//		}
//		d.logf("daemon: turn event: %+v", ev.Map())
//	},
//
// That needs a `notices *NoticeProducer` field on the Daemon struct.
package daemon

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
)

// replyPreviewLimit caps the reply preview in runes (Bun
// REPLY_READ_LIMIT = 2000 in agent-notifications.ts).
const replyPreviewLimit = 2000

// noticeStore is the store surface the producer reads: the agent record
// (name + notifications flag), the thread's latest message (the reply
// preview) and the thread's read state (the badge count).
// *teamapi.SQLStore implements it.
type noticeStore interface {
	Agent(ctx context.Context, agentID string) (json.RawMessage, bool, error)
	ListMessages(ctx context.Context, threadID string, before *teamapi.OrderKey, limit int) ([]teamapi.MessageRow, error)
	CanonicalTaskID(ctx context.Context, threadID, fallback string) (string, error)
	ReadState(ctx context.Context, taskID, threadID string) (teamapi.ReadState, error)
}

// NoticeProducer builds push notices from turn-completed events. It is
// the only production caller of push.Notify: every turn in this host
// runs in a thread, so every notice it builds is a thread notice
// (Notice.Thread) subject to the thread gate, unless the turn ran for a
// routine (Notice.Routine).
type NoticeProducer struct {
	push  *push.Service
	store noticeStore
	logf  func(format string, args ...any)
}

// NewNoticeProducer builds a producer. A nil push service or store
// makes OnTurnEvent a no-op, so the daemon can wire it before either
// exists; a nil logf is replaced with a discarding one.
func NewNoticeProducer(svc *push.Service, store noticeStore, logf func(format string, args ...any)) *NoticeProducer {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &NoticeProducer{push: svc, store: store, logf: logf}
}

// OnTurnEvent turns one driver event into a push notice when Bun would
// notify for it, and hands it to the push service. It never blocks the
// Emit path on a missing producer, agent or reply: anything it cannot
// build is skipped with a log line, never a crash.
func (p *NoticeProducer) OnTurnEvent(ctx context.Context, ev turns.Event) {
	if p == nil || p.push == nil || p.store == nil {
		return
	}
	notice, ok := p.buildNotice(ctx, ev)
	if !ok {
		return
	}
	p.push.Notify(ctx, notice)
}

// buildNotice renders the notice for one turn-completed event, or
// reports false when Bun would not notify for it. The rules mirror
// agentEventCanNotify + notificationSubject + notificationForAgentEvent
// (team-client/agent-notifications.ts) and the agent-tasks announce
// rule (announced = !event.quiet && !event.continues):
//
//   - only turn-completed events; turn-started, chunks and the error
//     retry frame never notify (the failed turn already emits its own
//     turn-completed);
//   - quiet scheduled routine runs never announce;
//   - teammate turns never announce, unless they answer the user
//     (origin "agent" without answersUser — Bun teammateTurnCompleted);
//   - only completed (reply) and failed turns notify — interrupted
//     turns do not (the user stopped the turn in front of the app);
//   - the agent must exist and have notifications enabled.
func (p *NoticeProducer) buildNotice(ctx context.Context, ev turns.Event) (push.Notice, bool) {
	if ev.Type != "turn-completed" {
		return push.Notice{}, false
	}
	if ev.Quiet {
		return push.Notice{}, false
	}
	// Teammate turns stay quiet (Bun teammateTurnCompleted,
	// team-client/agent-notifications.ts): a completed turn started
	// by another agent notifies only when it answers the user — the
	// final turn of a teammate chain (origin "agent" with
	// answersUser). Failed teammate turns still notify: the Bun
	// predicate requires status completed, and a failed turn is a
	// reply the user is waiting for.
	if ev.Status == turns.StatusCompleted && ev.Origin == turns.OriginAgent && !ev.AnswersUser {
		return push.Notice{}, false
	}
	var kind push.Kind
	switch ev.Status {
	case turns.StatusCompleted:
		kind = push.KindReply
	case turns.StatusFailed:
		kind = push.KindFailed
	default:
		return push.Notice{}, false
	}
	name, notify := p.agentName(ctx, ev.AgentID)
	if !notify {
		return push.Notice{}, false
	}
	body := ""
	if kind == push.KindReply {
		body = p.replyPreview(ctx, ev.ThreadID)
	}
	if body == "" {
		// Fallbacks are the PT-BR i18n strings the Bun host seals
		// when there is no reply text (notification.finished /
		// notification.failed).
		if kind == push.KindReply {
			body = "Terminou o trabalho."
		} else {
			body = "Parou com um erro."
		}
	}
	return push.Notice{
		AgentID:     ev.AgentID,
		ThreadID:    ev.ThreadID,
		Thread:      true,
		Routine:     ev.Routine,
		Kind:        kind,
		Title:       name,
		Body:        body,
		UnreadCount: p.unreadCount(ctx, ev.ThreadID),
	}, true
}

// agentName reads the agent's display name and notifications flag from
// its stored JSON (projection_agents.agent_json, the Bun
// ClientAgentSummary shape: notifications is a required boolean there).
// An absent `notifications` field counts as enabled: the Go fixtures
// predate the field and the app default is on; a present false disables
// the notice, matching Bun's notificationForAgentEvent returning null.
// An unknown agent, an unreadable record or an empty name (with no id
// to fall back to — the caller always passes one) skips the notice.
func (p *NoticeProducer) agentName(ctx context.Context, agentID string) (string, bool) {
	raw, found, err := p.store.Agent(ctx, agentID)
	if err != nil {
		p.logf("daemon: push notice skipped for agent %s: %v", agentID, err)
		return "", false
	}
	if !found {
		p.logf("daemon: push notice skipped for unknown agent %s", agentID)
		return "", false
	}
	var agent struct {
		Name          string `json:"name"`
		Notifications *bool  `json:"notifications"`
	}
	if err := json.Unmarshal(raw, &agent); err != nil {
		p.logf("daemon: push notice skipped for agent %s: unreadable record", agentID)
		return "", false
	}
	if agent.Notifications != nil && !*agent.Notifications {
		return "", false
	}
	if agent.Name == "" {
		return agentID, true
	}
	return agent.Name, true
}

// replyPreview reads the turn's reply back from the thread: the driver
// persists the assistant reply before emitting turn-completed, so the
// newest visible message is the answer (Bun reads it the same way via
// latestTurnAnswer). It returns the plain preview (whitespace collapsed,
// trimmed, truncated to replyPreviewLimit runes) or "" when there is no
// usable reply.
func (p *NoticeProducer) replyPreview(ctx context.Context, threadID string) string {
	rows, err := p.store.ListMessages(ctx, threadID, nil, 1)
	if err != nil || len(rows) == 0 {
		return ""
	}
	var msg struct {
		Author string `json:"author"`
		Text   string `json:"text"`
	}
	if err := json.Unmarshal([]byte(rows[0].MessageJSON), &msg); err != nil {
		return ""
	}
	if msg.Author != "assistant" || strings.TrimSpace(msg.Text) == "" {
		return ""
	}
	return plainPreview(msg.Text)
}

// unreadCount is the thread's unread count for the badge
// (Notice.UnreadCount), best effort: any store error leaves it at 0.
// The badge lane's open question (member total vs thread count) is
// still unanswered; this fills the thread's count, the natural reading
// for a notice about that thread.
func (p *NoticeProducer) unreadCount(ctx context.Context, threadID string) int {
	if threadID == "" {
		return 0
	}
	taskID, err := p.store.CanonicalTaskID(ctx, threadID, "")
	if err != nil || taskID == "" {
		return 0
	}
	state, err := p.store.ReadState(ctx, taskID, threadID)
	if err != nil || state.UnreadCount < 0 {
		return 0
	}
	return state.UnreadCount
}

// plainPreview collapses whitespace, trims, and truncates to
// replyPreviewLimit runes with an ellipsis — the Go approximation of
// Bun's plainPreview (which also strips markdown; the Go host has no
// markdown renderer, so the raw text stands).
func plainPreview(text string) string {
	collapsed := strings.Join(strings.Fields(text), " ")
	if collapsed == "" {
		return ""
	}
	runes := []rune(collapsed)
	if len(runes) <= replyPreviewLimit {
		return collapsed
	}
	return strings.TrimRight(string(runes[:replyPreviewLimit-1]), " ") + "…"
}
