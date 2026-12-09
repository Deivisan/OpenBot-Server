package connectors

import (
	"context"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Ingress/daemon wiring surface for whatsapp-working-message-v1 —
// the apply half of the producer in whatsapp_working_producer.go
// (lane whatsapp_working, which deliberately left ingress and
// daemon untouched).
//
// The producer already owns the hard parts (preference/group gate,
// editor capability, 14-minute edit window, WithoutCancel settle).
// What the ingress needs is a single variable it can hold for the
// whole receive flow:
//
//	working := e.StartWhatsAppWorkingIngress(ctx, workspaceID, msg)
//	defer working.Clear(ctx)
//	// ... turn runs ...
//	// interrupted branch: working.FinishStopped(ctx)
//
// That is WhatsAppWorkingIngress below: a thin, nil-safe wrapper
// over WhatsAppWorkingProducer + WhatsAppWorkingHandle. It stores
// no context (every method takes the caller's ctx, per Go context
// hygiene — a stored ctx would outlive its turn), and every method
// is a no-op when the turn got no post (preference off, group chat,
// no editor-capable session, cancelled start, nil engine), so the
// coordinator's ingress lines stay unconditional and the no-post
// turn behaves exactly as it did before this capability existed.
//
// Success settle today is the deferred Clear: the answer is posted
// fresh by postWhatsAppAnswer (as before) and the placeholder is
// removed. ReplaceFirstChunk is exposed for the optional later
// step of editing the placeholder into the first answer chunk
// (Bun postAnswer parity); it is not wired by the coordinator
// lines in docs/lanes/whatsapp_working_apply.md.
//
// Announcement is the daemon-facing WithWhatsAppWorkingApply at
// the bottom: it delegates to the existing
// WithWhatsAppWorkingProducer attach (unchanged) and announces
// whatsapp-working-message-v1 only when the producer is Live.
// The coordinator must land it in the same batch as the ingress
// Start lines and nothing else — announcing without the ingress
// posting would advertise a producer that never posts, and posting
// without announcing would leave the capability hidden; neither
// half is honest alone.

// WhatsAppWorkingIngress is one inbound turn's working-post
// lifecycle: Start it at turn start, Clear it on the way out
// (deferred), FinishStopped it when the turn was interrupted.
// The zero/nil-safe contract: a nil receiver, a nil producer, or
// a nil handle all behave as "no post" — every method is a no-op
// (Live/Started false, MessageID "", ReplaceFirstChunk false).
type WhatsAppWorkingIngress struct {
	producer *WhatsAppWorkingProducer
	handle   *WhatsAppWorkingHandle
}

// StartWhatsAppWorkingIngress posts the working message for one
// inbound turn and returns its ingress lifecycle wrapper. It
// always returns a non-nil wrapper (even for a nil engine or a
// gated-out turn), so ingress can defer Clear unconditionally;
// Started distinguishes "a post is showing" from "nothing was
// posted". The post itself is gated by the producer (preference,
// group, editor-capable session, live ctx) — see
// WhatsAppWorkingProducer.Start.
func (e *WhatsAppEngine) StartWhatsAppWorkingIngress(ctx context.Context, workspaceID string, msg WhatsAppInboundMessage) *WhatsAppWorkingIngress {
	if e == nil {
		return &WhatsAppWorkingIngress{}
	}
	producer := e.WhatsAppWorkingProducer()
	return &WhatsAppWorkingIngress{
		producer: producer,
		handle:   producer.Start(ctx, workspaceID, msg.ChatJID, msg.IsGroup),
	}
}

// Live reports whether the underlying producer can post at all
// (engine + transport + editor-capable session, per
// WhatsAppWorkingProducer.Live). It is a capability statement,
// not a per-turn one: a live producer still posts nothing for a
// group chat or with the preference off — that is Started.
func (w *WhatsAppWorkingIngress) Live() bool {
	if w == nil {
		return false
	}
	return w.producer.Live()
}

// Started reports whether this turn actually posted a working
// message that still needs settling/clearing.
func (w *WhatsAppWorkingIngress) Started() bool {
	return w != nil && w.handle != nil && w.handle.MessageID() != ""
}

// MessageID returns the id currently showing the working post
// ("" when nothing was posted).
func (w *WhatsAppWorkingIngress) MessageID() string {
	if w == nil {
		return ""
	}
	return w.handle.MessageID()
}

// Handle returns the underlying producer handle (nil when no post
// was made), for callers that need the producer API directly.
// Ingress normally stays on the wrapper methods.
func (w *WhatsAppWorkingIngress) Handle() *WhatsAppWorkingHandle {
	if w == nil {
		return nil
	}
	return w.handle
}

// Clear deletes the working post (the deferred ingress settle for
// every non-interrupted outcome: the answer was posted fresh, or
// the turn ended with nothing to say). Idempotent; a no-op after
// FinishStopped or a successful ReplaceFirstChunk.
func (w *WhatsAppWorkingIngress) Clear(ctx context.Context) {
	if w == nil {
		return
	}
	w.handle.Clear(ctx)
}

// FinishStopped settles the post as the stopped text — the
// ingress interrupted branch, before the stopped reaction. The
// deferred Clear afterwards is a no-op (settle is idempotent).
func (w *WhatsAppWorkingIngress) FinishStopped(ctx context.Context) {
	if w == nil {
		return
	}
	w.handle.FinishStopped(ctx)
}

// Update edits the working post to progress text (the producer's
// progress seam; no progress source exists in the Go runner yet,
// so ingress does not call this today). Advisory only: a
// cancelled context or a settled handle drops the update.
func (w *WhatsAppWorkingIngress) Update(ctx context.Context, text string) {
	if w == nil {
		return
	}
	w.handle.Update(ctx, text)
}

// ReplaceFirstChunk edits the working post into the first answer
// chunk and reports whether it did (false = caller posts fresh
// and the deferred Clear removes the placeholder). Exposed for
// the optional answer-edit wiring; the coordinator lines for this
// lane keep the post-fresh-then-Clear flow.
func (w *WhatsAppWorkingIngress) ReplaceFirstChunk(ctx context.Context, chunk string) bool {
	if w == nil {
		return false
	}
	return w.handle.ReplaceFirstChunk(ctx, chunk)
}

// WithWhatsAppWorkingApply announces whatsapp-working-message-v1
// through the existing teamapi attach, only when the producer is
// Live. It never announces status-reactions (that half stays the
// daemon's WithWhatsAppStatusCapabilities call). Returns the
// announced names for the daemon log (nil when the router is nil
// or nothing was announced).
//
// This is the daemon-apply entry point the coordinator calls in
// the same batch as the ingress Start lines — see the file
// header. Calling it without the ingress wiring would announce a
// capability whose posts never happen, so the two halves land
// together or not at all.
func WithWhatsAppWorkingApply(router *teamapi.Router, producer *WhatsAppWorkingProducer) []string {
	if router == nil {
		return nil
	}
	return WithWhatsAppWorkingProducer(router, producer)
}
