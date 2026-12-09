package connectors

import (
	"context"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Working status producer for whatsapp-working-message-v1 — the
// producer half the whatsapp_status lane left gated off ("no status
// post producer for working-message yet"). Bun semantics mirrored
// (fork Deivisan/openbot @ 5221b9a222):
//
//   - Gate: postsStatus (whatsapp-connect.ts:427-430) — the
//     account's sealed workingMessage flag on (default true) AND the
//     chat is not a group. The Go helper whatsappPostsStatus
//     (whatsapp_status_prefs.go) is that gate; Start consults it.
//   - Post: on turn start the service posts {text:
//     status.messaging.working} (messaging-service.ts:2153-2164) —
//     "Working on it…" (packages/i18n en/status/messaging.ts:4). The
//     Bun body also carries a Stop button, which the WhatsApp driver
//     renders as a "Reply stop to stop." menu line
//     (whatsapp-driver.ts #statusText). The Go ingress does not
//     resolve text-menu actions yet ("stop" is an ordinary message,
//     whatsapp_ingress.go header), so the post here is the working
//     text alone — advertising a stop reply that does nothing would
//     be the dishonest shape. Adding the menu line is a one-line
//     change once the menu registry lands.
//   - Update: progress activity edits the post (messaging-service
//     #activity "progress", text capped at PROGRESS_TEXT_LIMIT =
//     1_000). The Go turn runners return no progress stream today,
//     so Update is the seam a future progress source calls; it is
//     exercised by tests, not yet by ingress.
//   - Settle: on finish, Bun's postAnswer edits the placeholder into
//     the first answer chunk when that chunk mentions nobody and the
//     placeholder is inside the 14-minute edit window
//     (whatsapp-driver.ts EDIT_WINDOW_MS), otherwise posts the
//     answer fresh and removes the placeholder; with no final text
//     it removes the placeholder; a stopped turn edits it to
//     "Stopped." (status.messaging.stopped). ReplaceFirstChunk /
//     FinishStopped / Clear below are those three outcomes.
//   - Cancellation: Start never posts into a cancelled context. A
//     progress Update into a cancelled context is dropped. The
//     settle/clear path (FinishStopped, Clear) is final delivery:
//     when the turn context is already cancelled it runs on
//     context.WithoutCancel bounded by whatsappWorkingCleanupTimeout
//     — the same reason Bun settles posts uninterruptibly — so a
//     shutdown cannot strand a "Working on it…" placeholder. Every
//     settle is best-effort and idempotent: failures log (no chat
//     text, no secrets) and never fail the turn.
//
// Why the editor gate: posting a working message the host cannot
// later edit or delete would strand it forever. The base session
// seam (whatsapp_transport.go) has no edit/delete, so Start only
// posts when the account session also implements
// WhatsAppWorkingEditor. The real whatsmeow session does, via
// EditText/DeleteText in whatsapp_working_whatsmeow.go (new file,
// same package — coordinators must not re-add those methods to
// whatsapp_whatsmeow.go). A session without the editor answers no
// working post at all: the turn then behaves exactly as today
// (honest absence, never a fabricated post).
//
// Announcement: WithWhatsAppWorkingProducer below delegates to
// teamapi.WithWhatsAppStatusCapabilities(false, producer.Live()) —
// it only ever announces working-message, and only when Live.
// Live means: an engine with a transport exists and no live session
// contradicts the editor capability (with no linked session yet the
// transport's sessions are the capability; with sessions, at least
// one must implement the editor). The daemon wiring (exact lines in
// docs/lanes/whatsapp_working.md) swaps the hardcoded false at
// daemon.go:905 for this attach once the ingress starts posts.

// Working/status texts (Bun English source text, verbatim).
const (
	whatsappWorkingText        = "Working on it…"
	whatsappWorkingStoppedText = "Stopped."
)

// whatsappWorkingEditWindow is Bun EDIT_WINDOW_MS (14 minutes): past
// it WhatsApp refuses edits, so settle paths post fresh + remove.
const whatsappWorkingEditWindow = 14 * time.Minute

// whatsappWorkingProgressLimit is Bun PROGRESS_TEXT_LIMIT.
const whatsappWorkingProgressLimit = 1000

// whatsappWorkingCleanupTimeout bounds a settle that outlives its
// (cancelled) turn context.
const whatsappWorkingCleanupTimeout = 15 * time.Second

// WhatsAppWorkingEditor is the optional session capability the
// working producer needs (Bun adapter edit/remove). EditText edits
// the own message messageID in jid to text and returns the id now
// showing the text (the same id on a true edit; a fresh id when the
// adapter fell back to posting). DeleteText revokes the own message
// (Bun remove). Errors are logged by the producer, never surfaced
// to the turn.
type WhatsAppWorkingEditor interface {
	EditText(ctx context.Context, jid, messageID, text string, opts WhatsAppSendOptions) (string, error)
	DeleteText(ctx context.Context, jid, messageID string) error
}

// WhatsAppWorkingProducer posts/updates/settles working status
// messages for one engine's turns. It holds no per-turn state (the
// handle does); nil-receiver methods are safe no-ops so coordinator
// wiring can call it unconditionally.
type WhatsAppWorkingProducer struct {
	engine *WhatsAppEngine
	now    func() time.Time
}

// NewWhatsAppWorkingProducer binds a producer to an engine. A nil
// engine yields a nil producer (Live false, Start nil).
func NewWhatsAppWorkingProducer(engine *WhatsAppEngine) *WhatsAppWorkingProducer {
	if engine == nil {
		return nil
	}
	return &WhatsAppWorkingProducer{engine: engine, now: engine.now}
}

// WhatsAppWorkingProducer returns the engine's working producer
// (nil-safe: a nil engine returns nil).
func (e *WhatsAppEngine) WhatsAppWorkingProducer() *WhatsAppWorkingProducer {
	if e == nil {
		return nil
	}
	return &WhatsAppWorkingProducer{engine: e, now: e.now}
}

// Live reports whether the producer can actually post: an engine
// with a transport whose sessions carry the editor capability (see
// the file header for the no-session-yet rule).
func (p *WhatsAppWorkingProducer) Live() bool {
	if p == nil || p.engine == nil || p.engine.transport == nil {
		return false
	}
	p.engine.mu.Lock()
	defer p.engine.mu.Unlock()
	sawSession, sawEditor := false, false
	for _, acc := range p.engine.accounts {
		if acc == nil || acc.session == nil {
			continue
		}
		sawSession = true
		if editor, ok := acc.session.(WhatsAppWorkingEditor); ok && editor != nil {
			sawEditor = true
		}
	}
	if !sawSession {
		return true
	}
	return sawEditor
}

// Start posts the working message for one turn and returns its
// handle, or nil when the turn gets none: cancelled context, engine
// closed, preference off or group chat (whatsappPostsStatus), no
// enabled account/session, a session without the editor capability,
// or a failed post (logged). A nil handle's methods are no-ops, so
// ingress can defer Clear unconditionally.
func (p *WhatsAppWorkingProducer) Start(ctx context.Context, workspaceID, chatJID string, isGroup bool) *WhatsAppWorkingHandle {
	if p == nil || p.engine == nil || ctx == nil || chatJID == "" {
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	e := p.engine
	if !e.whatsappPostsStatus(ctx, workspaceID, isGroup) {
		return nil
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	acc := e.accounts[workspaceID]
	var session WhatsAppLinkSession
	if acc != nil && acc.enabled {
		session = acc.session
	}
	e.mu.Unlock()
	if session == nil {
		return nil
	}
	editor, ok := session.(WhatsAppWorkingEditor)
	if !ok || editor == nil {
		// No edit/delete on this session: posting would strand
		// the placeholder. Honest absence (see header).
		return nil
	}
	id, err := session.SendText(ctx, chatJID, whatsappWorkingText, WhatsAppSendOptions{})
	if err != nil || id == "" {
		if err != nil {
			e.logf2("connectors: whatsapp working post for ws=%s failed: %v", workspaceID, err)
		}
		return nil
	}
	return &WhatsAppWorkingHandle{
		producer:    p,
		workspaceID: workspaceID,
		chatJID:     chatJID,
		session:     session,
		editor:      editor,
		messageID:   id,
		postedAt:    p.now(),
	}
}

// startWhatsAppWorking is Start over an inbound message (the
// ingress convenience the coordinator calls).
func (e *WhatsAppEngine) startWhatsAppWorking(ctx context.Context, workspaceID string, msg WhatsAppInboundMessage) *WhatsAppWorkingHandle {
	if e == nil {
		return nil
	}
	return e.WhatsAppWorkingProducer().Start(ctx, workspaceID, msg.ChatJID, msg.IsGroup)
}

// Run is the decorator form: post the working message, run fn, let
// settle decide the final disposition of the post (edit into the
// answer, "Stopped.", ...), then Clear whatever remains. fn's
// reply/error pass through untouched. Ingress may equally drive
// Start/handles inline (the coordinator lines in the lane report do
// the latter around the existing answer-posting flow).
func (p *WhatsAppWorkingProducer) Run(ctx context.Context, workspaceID, chatJID string, isGroup bool,
	run func(context.Context) (string, error),
	settle func(context.Context, *WhatsAppWorkingHandle, string, error)) (string, error) {
	h := p.Start(ctx, workspaceID, chatJID, isGroup)
	reply, err := run(ctx)
	if settle != nil {
		settle(ctx, h, reply, err)
	}
	h.Clear(ctx)
	return reply, err
}

// WhatsAppWorkingHandle is one posted working message and its
// settle lifecycle. All methods are nil-safe and idempotent; the
// first settle (ReplaceFirstChunk success, FinishStopped, Clear)
// wins and later ones no-op.
type WhatsAppWorkingHandle struct {
	producer    *WhatsAppWorkingProducer
	workspaceID string
	chatJID     string
	session     WhatsAppLinkSession
	editor      WhatsAppWorkingEditor

	mu        sync.Mutex
	messageID string
	postedAt  time.Time
	done      bool
}

// MessageID returns the id currently showing the status ("" on a
// nil handle).
func (h *WhatsAppWorkingHandle) MessageID() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.messageID
}

// Update edits the working post to progress text (Bun "progress"
// activity), capped at the Bun progress limit. Past the edit
// window it posts a fresh status and deletes the old one (Bun
// driver.edit fallback + #replaceStatus remove). A cancelled
// context, a settled handle, or a failure drops the update —
// progress is advisory and must never fail or spam the turn.
func (h *WhatsAppWorkingHandle) Update(ctx context.Context, text string) {
	if h == nil || ctx == nil || ctx.Err() != nil {
		return
	}
	text = truncateUTF16(text, whatsappWorkingProgressLimit)
	if text == "" {
		return
	}
	h.mu.Lock()
	if h.done || h.messageID == "" {
		h.mu.Unlock()
		return
	}
	messageID, postedAt := h.messageID, h.postedAt
	h.mu.Unlock()

	if h.withinEditWindow(postedAt) {
		shown, err := h.editor.EditText(ctx, h.chatJID, messageID, text, WhatsAppSendOptions{})
		if err != nil {
			h.logf("whatsapp working update edit failed: %v", err)
			return
		}
		h.mu.Lock()
		if !h.done && h.messageID == messageID {
			if shown != "" && shown != messageID {
				// Adapter fell back to a fresh post: the old
				// placeholder is replaced by the new id.
				h.messageID = shown
				h.postedAt = h.producer.now()
			}
		}
		h.mu.Unlock()
		return
	}
	// Expired: fresh post, then remove the old placeholder.
	shown, err := h.session.SendText(ctx, h.chatJID, text, WhatsAppSendOptions{})
	if err != nil || shown == "" {
		if err != nil {
			h.logf("whatsapp working update repost failed: %v", err)
		}
		return
	}
	h.mu.Lock()
	stale := !h.done && h.messageID == messageID
	if stale {
		h.messageID = shown
		h.postedAt = h.producer.now()
	}
	h.mu.Unlock()
	if stale {
		if err := h.editor.DeleteText(ctx, h.chatJID, messageID); err != nil {
			h.logf("whatsapp working update stale delete failed: %v", err)
		}
	}
}

// ReplaceFirstChunk edits the working post into the first (already
// rendered) answer chunk and reports whether it did. It declines —
// without settling, so the caller posts the answer fresh and then
// Clear — when the post is past the edit window, when the chunk
// mentions a user (Bun postAnswer skips the edit then), or on edit
// failure.
func (h *WhatsAppWorkingHandle) ReplaceFirstChunk(ctx context.Context, chunk string) bool {
	if h == nil || chunk == "" {
		return false
	}
	if len(whatsappMentionJIDs(chunk)) > 0 {
		return false
	}
	h.mu.Lock()
	if h.done || h.messageID == "" {
		h.mu.Unlock()
		return false
	}
	messageID, postedAt := h.messageID, h.postedAt
	h.mu.Unlock()
	if !h.withinEditWindow(postedAt) {
		return false
	}
	cleanupCtx, cancel := whatsappWorkingCleanupCtx(ctx)
	defer cancel()
	shown, err := h.editor.EditText(cleanupCtx, h.chatJID, messageID, chunk, WhatsAppSendOptions{MentionJIDs: whatsappMentionJIDs(chunk)})
	if err != nil || shown == "" {
		if err != nil {
			h.logf("whatsapp working settle edit failed: %v", err)
		}
		return false
	}
	h.mu.Lock()
	h.done = true
	if shown != messageID {
		h.messageID = shown
	}
	h.mu.Unlock()
	return true
}

// FinishStopped settles the post as the stopped text (Bun
// finalPost for an interrupted turn): edit within the window; past
// it, post the stopped text fresh and delete the placeholder (the
// driver.edit fallback); on edit failure delete the placeholder
// rather than strand it. Idempotent; nil-safe.
func (h *WhatsAppWorkingHandle) FinishStopped(ctx context.Context) {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.done || h.messageID == "" {
		h.mu.Unlock()
		return
	}
	h.done = true
	messageID, postedAt := h.messageID, h.postedAt
	h.mu.Unlock()

	cleanupCtx, cancel := whatsappWorkingCleanupCtx(ctx)
	defer cancel()
	if h.withinEditWindow(postedAt) {
		if _, err := h.editor.EditText(cleanupCtx, h.chatJID, messageID, whatsappWorkingStoppedText, WhatsAppSendOptions{}); err == nil {
			return
		} else {
			h.logf("whatsapp working stopped edit failed: %v", err)
		}
		h.deleteMessage(cleanupCtx, messageID)
		return
	}
	shown, err := h.session.SendText(cleanupCtx, h.chatJID, whatsappWorkingStoppedText, WhatsAppSendOptions{})
	if err != nil || shown == "" {
		if err != nil {
			h.logf("whatsapp working stopped repost failed: %v", err)
		}
		h.deleteMessage(cleanupCtx, messageID)
		return
	}
	h.deleteMessage(cleanupCtx, messageID)
}

// Clear deletes the working post (Bun remove: the placeholder goes
// away once the answer has been posted separately, or the turn
// ended with nothing to say). Idempotent and nil-safe; after a
// successful ReplaceFirstChunk/FinishStopped it is a no-op.
func (h *WhatsAppWorkingHandle) Clear(ctx context.Context) {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.done || h.messageID == "" {
		h.mu.Unlock()
		return
	}
	h.done = true
	messageID := h.messageID
	h.mu.Unlock()
	cleanupCtx, cancel := whatsappWorkingCleanupCtx(ctx)
	defer cancel()
	h.deleteMessage(cleanupCtx, messageID)
}

func (h *WhatsAppWorkingHandle) deleteMessage(ctx context.Context, messageID string) {
	if err := h.editor.DeleteText(ctx, h.chatJID, messageID); err != nil {
		h.logf("whatsapp working delete failed: %v", err)
	}
}

// withinEditWindow reports whether a post made at postedAt may
// still be edited (Bun: Date.now() - sentAt <= EDIT_WINDOW_MS).
func (h *WhatsAppWorkingHandle) withinEditWindow(postedAt time.Time) bool {
	return h.producer.now().Sub(postedAt) <= whatsappWorkingEditWindow
}

func (h *WhatsAppWorkingHandle) logf(format string, args ...any) {
	if h == nil || h.producer == nil || h.producer.engine == nil {
		return
	}
	h.producer.engine.logf2("connectors: "+format, args...)
}

// whatsappWorkingCleanupCtx returns ctx unchanged while it is live;
// once the turn context is cancelled, settle work continues on
// context.WithoutCancel bounded by the cleanup timeout, so final
// delivery is not stranded by shutdown (and never unbounded).
func whatsappWorkingCleanupCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		return context.WithTimeout(context.Background(), whatsappWorkingCleanupTimeout)
	}
	if ctx.Err() == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(context.WithoutCancel(ctx), whatsappWorkingCleanupTimeout)
}

// WithWhatsAppWorkingProducer announces whatsapp-working-message-v1
// through the existing teamapi attach, only when the producer is
// live (see Live). It never announces status-reactions — that half
// of WithWhatsAppStatusCapabilities stays the daemon's existing
// call. Returns the announced names for the daemon log (nil when
// nothing was announced). The four routes themselves are already
// served by WhatsAppStatusRoutes (whatsapp_status_routes.go), which
// the coordinator appends per docs/lanes/whatsapp_status.md.
func WithWhatsAppWorkingProducer(router *teamapi.Router, producer *WhatsAppWorkingProducer) []string {
	if router == nil {
		return nil
	}
	return router.WithWhatsAppStatusCapabilities(false, producer.Live())
}
