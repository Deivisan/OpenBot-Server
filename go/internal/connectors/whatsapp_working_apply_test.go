package connectors

import (
	"context"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
)

// Hermetic coverage for the ingress/daemon apply surface
// (whatsapp_working_apply.go): the WhatsAppWorkingIngress wrapper
// driven the way the coordinator's ingress lines drive it — start
// at turn start, deferred Clear on exit, FinishStopped on the
// interrupted branch — over the fake editor session and a fake
// turn. Zero network, zero real userData. The producer mechanics
// themselves are covered by whatsapp_working_producer_test.go;
// these tests pin the wrapper contract and the apply attach.

func whatsappWorkingApplyInboundDM() WhatsAppInboundMessage {
	return WhatsAppInboundMessage{
		MessageID: "apply-m1",
		ChatJID:   whatsappWorkingTestDM,
		Text:      "hello",
	}
}

// whatsappWorkingApplySentWorking reports whether the fake session
// was asked to post the working text on the DM chat.
func whatsappWorkingApplySentWorking(session *whatsappWorkingFakeSession) bool {
	for _, s := range session.sentSnapshot() {
		if s.jid == whatsappWorkingTestDM && s.text == whatsappWorkingText {
			return true
		}
	}
	return false
}

func TestWhatsAppWorkingApplyIngressLifecycle(t *testing.T) {
	engine, session, _ := whatsappWorkingLinkedEngine(t, nil)
	ctx := context.Background()
	msg := whatsappWorkingApplyInboundDM()

	turnCalls := 0
	postedAtTurnStart := false
	deletedAtTurnStart := false
	runTurn := func(context.Context) (string, error) {
		turnCalls++
		// The working post must already be showing when the turn
		// starts, and nothing may have been deleted yet.
		postedAtTurnStart = whatsappWorkingApplySentWorking(session)
		deletedAtTurnStart = len(session.deletesSnapshot()) > 0
		return "pong", nil
	}

	// The ingress-shaped flow the coordinator wires: start, defer
	// Clear, run the turn, post the answer fresh.
	var reply, startedID string
	func() {
		working := engine.StartWhatsAppWorkingIngress(ctx, testWhatsAppNumber, msg)
		defer working.Clear(ctx)
		if working == nil {
			t.Fatal("StartWhatsAppWorkingIngress returned a nil wrapper")
		}
		if !working.Live() {
			t.Fatal("wrapper over an editor session is not Live")
		}
		if !working.Started() || working.MessageID() == "" || working.Handle() == nil {
			t.Fatalf("wrapper did not start a post: started=%v id=%q handle=%v",
				working.Started(), working.MessageID(), working.Handle())
		}
		startedID = working.MessageID()
		r, err := runTurn(ctx)
		if err != nil {
			t.Fatalf("fake turn: %v", err)
		}
		reply = r
	}()

	if reply != "pong" || turnCalls != 1 {
		t.Fatalf("fake turn reply=%q calls=%d, want pong/1", reply, turnCalls)
	}
	if !postedAtTurnStart {
		t.Fatal("working post was not sent before the turn started")
	}
	if deletedAtTurnStart {
		t.Fatal("working post was deleted before the turn ran")
	}
	// Deferred Clear removed the placeholder exactly once, and the
	// success path never edited it.
	deletes := session.deletesSnapshot()
	if len(deletes) != 1 || !strings.HasSuffix(deletes[0], startedID) {
		t.Fatalf("deferred Clear deletes = %v, want the started post %q removed once", deletes, startedID)
	}
	if edits := session.editsSnapshot(); len(edits) != 0 {
		t.Fatalf("success settle edited the post: %+v, want post-fresh-then-clear", edits)
	}
}

func TestWhatsAppWorkingApplyIngressStoppedSettle(t *testing.T) {
	engine, session, _ := whatsappWorkingLinkedEngine(t, nil)
	ctx := context.Background()
	msg := whatsappWorkingApplyInboundDM()

	// Fake turn interrupted mid-flight, exactly like the driver
	// surfaces a stop (turns.ErrInterrupted).
	runTurn := func(context.Context) (string, error) {
		return "", turns.ErrInterrupted
	}

	func() {
		working := engine.StartWhatsAppWorkingIngress(ctx, testWhatsAppNumber, msg)
		defer working.Clear(ctx)
		if !working.Started() {
			t.Fatal("wrapper did not start a post for the interrupted turn")
		}
		_, err := runTurn(ctx)
		// The coordinator's interrupted branch: settle stopped
		// before the stopped reaction, then return (deferred
		// Clear runs as a no-op).
		if errTelegramTurnInterrupted(err) {
			working.FinishStopped(ctx)
			return
		}
		t.Fatalf("fake turn err = %v, want interrupted", err)
	}()

	edits := session.editsSnapshot()
	if len(edits) != 1 || edits[0].text != whatsappWorkingStoppedText {
		t.Fatalf("stopped settle edits = %+v, want the stopped text", edits)
	}
	if deletes := session.deletesSnapshot(); len(deletes) != 0 {
		t.Fatalf("deferred Clear after FinishStopped deleted: %v, want no-op", deletes)
	}
}

func TestWhatsAppWorkingApplyIngressProgressAndReplace(t *testing.T) {
	engine, session, _ := whatsappWorkingLinkedEngine(t, nil)
	ctx := context.Background()

	working := engine.StartWhatsAppWorkingIngress(ctx, testWhatsAppNumber, whatsappWorkingApplyInboundDM())
	if !working.Started() {
		t.Fatal("wrapper did not start a post")
	}
	working.Update(ctx, "still working…")
	edits := session.editsSnapshot()
	if len(edits) != 1 || edits[0].text != "still working…" {
		t.Fatalf("wrapper Update edits = %+v, want one progress edit", edits)
	}
	// Optional answer-edit seam: the placeholder becomes the
	// answer chunk, and Clear afterwards deletes nothing.
	if !working.ReplaceFirstChunk(ctx, "the answer") {
		t.Fatal("wrapper ReplaceFirstChunk declined a clean chunk")
	}
	working.Clear(ctx)
	if deletes := session.deletesSnapshot(); len(deletes) != 0 {
		t.Fatalf("Clear after wrapper replace deleted the answer: %v", deletes)
	}
}

func TestWhatsAppWorkingApplyIngressGates(t *testing.T) {
	ctx := context.Background()

	t.Run("group chat posts nothing", func(t *testing.T) {
		engine, session, _ := whatsappWorkingLinkedEngine(t, nil)
		msg := whatsappWorkingApplyInboundDM()
		msg.ChatJID = whatsappWorkingTestGroup
		msg.IsGroup = true
		working := engine.StartWhatsAppWorkingIngress(ctx, testWhatsAppNumber, msg)
		if !working.Live() {
			t.Fatal("group wrapper producer is not Live (Live is capability, not per-turn)")
		}
		if working.Started() || working.MessageID() != "" {
			t.Fatal("group turn started a working post")
		}
		working.Clear(ctx)
		working.FinishStopped(ctx)
		if whatsappWorkingApplySentWorking(session) {
			t.Fatal("working text sent to a group")
		}
		if edits := session.editsSnapshot(); len(edits) != 0 {
			t.Fatalf("group settle edited: %+v", edits)
		}
	})

	t.Run("preference off posts nothing", func(t *testing.T) {
		engine, session, _ := whatsappWorkingLinkedEngine(t, nil)
		if err := engine.SetWhatsAppWorkingMessage(ctx, testWhatsAppNumber, false); err != nil {
			t.Fatalf("SetWhatsAppWorkingMessage: %v", err)
		}
		working := engine.StartWhatsAppWorkingIngress(ctx, testWhatsAppNumber, whatsappWorkingApplyInboundDM())
		if working.Started() {
			t.Fatal("preference-off turn started a working post")
		}
		working.Clear(ctx)
		if whatsappWorkingApplySentWorking(session) {
			t.Fatal("working text sent with the preference off")
		}
	})

	t.Run("cancelled context posts nothing", func(t *testing.T) {
		engine, session, _ := whatsappWorkingLinkedEngine(t, nil)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		working := engine.StartWhatsAppWorkingIngress(cancelled, testWhatsAppNumber, whatsappWorkingApplyInboundDM())
		if working.Started() {
			t.Fatal("cancelled-context turn started a working post")
		}
		if whatsappWorkingApplySentWorking(session) {
			t.Fatal("working text sent into a cancelled context")
		}
	})

	t.Run("session without editor posts nothing and is not live", func(t *testing.T) {
		engine, transport, _ := newFakeWhatsAppEngine(t, nil)
		base := linkWhatsApp(t, engine, transport, true)
		working := engine.StartWhatsAppWorkingIngress(ctx, testWhatsAppNumber, whatsappWorkingApplyInboundDM())
		if working.Live() {
			t.Fatal("wrapper over a no-editor session reports Live")
		}
		if working.Started() {
			t.Fatal("no-editor turn started a working post")
		}
		for _, s := range base.sentSnapshot() {
			if s.text == whatsappWorkingText {
				t.Fatalf("working text sent without an editor: %+v", s)
			}
		}
	})
}

func TestWhatsAppWorkingApplyAttachOnlyLive(t *testing.T) {
	// Nil router announces nothing (and must not panic).
	var nilProducer *WhatsAppWorkingProducer
	if announced := WithWhatsAppWorkingApply(nil, nilProducer); announced != nil {
		t.Fatalf("nil router announced %v", announced)
	}

	router := teamapi.NewRouter(nil, "test")
	if announced := WithWhatsAppWorkingApply(router, nilProducer); len(announced) != 0 {
		t.Fatalf("nil producer announced %v", announced)
	}

	// A producer whose sessions cannot edit/delete is not Live:
	// the apply attach must stay silent.
	noEditorEngine, transport, _ := newFakeWhatsAppEngine(t, nil)
	linkWhatsApp(t, noEditorEngine, transport, true)
	if announced := WithWhatsAppWorkingApply(router, noEditorEngine.WhatsAppWorkingProducer()); len(announced) != 0 {
		t.Fatalf("non-live producer announced %v", announced)
	}

	// Live producer: announces working-message only, never
	// status-reactions (that half is the daemon's existing call).
	engine, _, _ := whatsappWorkingLinkedEngine(t, nil)
	announced := WithWhatsAppWorkingApply(router, engine.WhatsAppWorkingProducer())
	found := false
	for _, name := range announced {
		if name == CapabilityWhatsAppWorkingMessage {
			found = true
		}
		if name == CapabilityWhatsAppStatusReactions {
			t.Fatal("apply attach announced status-reactions too")
		}
	}
	if !found {
		t.Fatalf("live apply attach announced %v, want %s", announced, CapabilityWhatsAppWorkingMessage)
	}
}

func TestWhatsAppWorkingApplyNilSafety(t *testing.T) {
	ctx := context.Background()

	// Nil engine: wrapper is still usable and inert.
	var engine *WhatsAppEngine
	working := engine.StartWhatsAppWorkingIngress(ctx, testWhatsAppNumber, whatsappWorkingApplyInboundDM())
	if working == nil {
		t.Fatal("nil engine returned a nil wrapper")
	}
	if working.Live() || working.Started() || working.MessageID() != "" || working.Handle() != nil {
		t.Fatalf("nil-engine wrapper is live/started: live=%v started=%v id=%q",
			working.Live(), working.Started(), working.MessageID())
	}
	working.Clear(ctx)
	working.FinishStopped(ctx)
	working.Update(ctx, "x")
	if working.ReplaceFirstChunk(ctx, "x") {
		t.Fatal("nil-engine wrapper replaced a chunk")
	}

	// Nil wrapper receiver: every method no-ops.
	var w *WhatsAppWorkingIngress
	if w.Live() || w.Started() || w.MessageID() != "" || w.Handle() != nil {
		t.Fatal("nil wrapper reports live/started state")
	}
	w.Clear(ctx)
	w.FinishStopped(ctx)
	w.Update(ctx, "x")
	if w.ReplaceFirstChunk(ctx, "x") {
		t.Fatal("nil wrapper replaced a chunk")
	}
}
