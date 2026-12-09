package connectors

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Hermetic coverage for the whatsapp-working-message-v1 producer:
// post/update/settle lifecycle over a fake editor session (no
// network, no real userData), the preference/group gates, the
// no-editor honest absence, cancelled-context behavior, the
// 14-minute edit window, and the announcement attach. The base
// fake session comes from whatsapp_engine_test.go; the wrapper
// adds the WhatsAppWorkingEditor surface the producer requires.

type whatsappWorkingEdit struct {
	jid       string
	messageID string
	text      string
	// ctxErr records whether the edit arrived on a live context
	// (settle after cancellation must ride WithoutCancel).
	ctxErr error
}

type whatsappWorkingFakeSession struct {
	*fakeWhatsAppSession

	mu        sync.Mutex
	edits     []whatsappWorkingEdit
	deletes   []string
	editErr   error
	deleteErr error
}

func (s *whatsappWorkingFakeSession) EditText(ctx context.Context, jid, messageID, text string, _ WhatsAppSendOptions) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.editErr != nil {
		return "", s.editErr
	}
	s.edits = append(s.edits, whatsappWorkingEdit{jid: jid, messageID: messageID, text: text, ctxErr: ctx.Err()})
	return messageID, nil
}

func (s *whatsappWorkingFakeSession) DeleteText(_ context.Context, jid, messageID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleteErr != nil {
		return s.deleteErr
	}
	s.deletes = append(s.deletes, jid+"\x00"+messageID)
	return nil
}

func (s *whatsappWorkingFakeSession) editsSnapshot() []whatsappWorkingEdit {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]whatsappWorkingEdit(nil), s.edits...)
}

func (s *whatsappWorkingFakeSession) deletesSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.deletes...)
}

// whatsappWorkingLinkedEngine links one account and swaps its
// session for the editor-capable fake. nowFn (optional) drives the
// engine clock the edit window reads.
func whatsappWorkingLinkedEngine(t *testing.T, nowFn func() time.Time) (*WhatsAppEngine, *whatsappWorkingFakeSession, *MemoryMessagingCredentialStore) {
	t.Helper()
	engine, transport, store := newFakeWhatsAppEngine(t, func(opts *WhatsAppEngineOptions, _ *fakeWhatsAppTransport) {
		if nowFn != nil {
			opts.Now = nowFn
		}
	})
	base := linkWhatsApp(t, engine, transport, true)
	wrapped := &whatsappWorkingFakeSession{fakeWhatsAppSession: base}
	engine.mu.Lock()
	engine.accounts[testWhatsAppNumber].session = wrapped
	engine.mu.Unlock()
	return engine, wrapped, store
}

const whatsappWorkingTestDM = "5511900000000@s.whatsapp.net"
const whatsappWorkingTestGroup = "120363000000000000@g.us"

func TestWhatsAppWorkingPostUpdateClear(t *testing.T) {
	engine, session, _ := whatsappWorkingLinkedEngine(t, nil)
	ctx := context.Background()
	producer := engine.WhatsAppWorkingProducer()
	if !producer.Live() {
		t.Fatal("producer with editor session is not Live")
	}

	h := producer.Start(ctx, testWhatsAppNumber, whatsappWorkingTestDM, false)
	if h == nil {
		t.Fatal("Start returned nil handle for a DM turn with pref on")
	}
	if h.MessageID() == "" {
		t.Fatal("handle has no message id after post")
	}
	sent := session.sentSnapshot()
	found := false
	for _, s := range sent {
		if s.jid == whatsappWorkingTestDM && s.text == whatsappWorkingText {
			found = true
		}
	}
	if !found {
		t.Fatalf("working post not sent; sent = %+v", sent)
	}

	h.Update(ctx, "still working…")
	edits := session.editsSnapshot()
	if len(edits) != 1 || edits[0].text != "still working…" || edits[0].messageID != h.MessageID() {
		t.Fatalf("progress update edits = %+v, want one edit of the working post", edits)
	}

	h.Clear(ctx)
	deletes := session.deletesSnapshot()
	if len(deletes) != 1 || !strings.HasSuffix(deletes[0], h.MessageID()) {
		t.Fatalf("clear deletes = %v, want the working post removed", deletes)
	}
	// Idempotent: a second Clear (e.g. a deferred one) deletes nothing more.
	h.Clear(ctx)
	if got := len(session.deletesSnapshot()); got != 1 {
		t.Fatalf("second Clear deleted again: %d deletes", got)
	}
}

func TestWhatsAppWorkingGatesGroupPrefAndNoEditor(t *testing.T) {
	ctx := context.Background()

	t.Run("group chat gets no post", func(t *testing.T) {
		engine, session, _ := whatsappWorkingLinkedEngine(t, nil)
		h := engine.WhatsAppWorkingProducer().Start(ctx, testWhatsAppNumber, whatsappWorkingTestGroup, true)
		if h != nil {
			t.Fatal("group Start posted a working message")
		}
		for _, s := range session.sentSnapshot() {
			if s.text == whatsappWorkingText {
				t.Fatalf("working text sent to group: %+v", s)
			}
		}
	})

	t.Run("preference off gets no post", func(t *testing.T) {
		engine, session, _ := whatsappWorkingLinkedEngine(t, nil)
		if err := engine.SetWhatsAppWorkingMessage(ctx, testWhatsAppNumber, false); err != nil {
			t.Fatalf("SetWhatsAppWorkingMessage: %v", err)
		}
		h := engine.WhatsAppWorkingProducer().Start(ctx, testWhatsAppNumber, whatsappWorkingTestDM, false)
		if h != nil {
			t.Fatal("Start posted despite workingMessage=false")
		}
		for _, s := range session.sentSnapshot() {
			if s.text == whatsappWorkingText {
				t.Fatalf("working text sent with pref off: %+v", s)
			}
		}
	})

	t.Run("session without editor gets no post and is not Live", func(t *testing.T) {
		engine, transport, _ := newFakeWhatsAppEngine(t, nil)
		base := linkWhatsApp(t, engine, transport, true)
		producer := engine.WhatsAppWorkingProducer()
		if producer.Live() {
			t.Fatal("producer over a no-editor session reports Live")
		}
		h := producer.Start(ctx, testWhatsAppNumber, whatsappWorkingTestDM, false)
		if h != nil {
			t.Fatal("Start posted over a session that cannot edit/delete")
		}
		for _, s := range base.sentSnapshot() {
			if s.text == whatsappWorkingText {
				t.Fatalf("working text sent without editor: %+v", s)
			}
		}
	})
}

func TestWhatsAppWorkingCancellation(t *testing.T) {
	engine, session, _ := whatsappWorkingLinkedEngine(t, nil)
	ctx := context.Background()
	producer := engine.WhatsAppWorkingProducer()

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if h := producer.Start(cancelled, testWhatsAppNumber, whatsappWorkingTestDM, false); h != nil {
		t.Fatal("Start posted into a cancelled context")
	}

	h := producer.Start(ctx, testWhatsAppNumber, whatsappWorkingTestDM, false)
	if h == nil {
		t.Fatal("Start returned nil")
	}
	h.Update(cancelled, "dropped progress")
	if edits := session.editsSnapshot(); len(edits) != 0 {
		t.Fatalf("update into cancelled context edited: %+v", edits)
	}

	// Settle outlives the cancelled turn context (WithoutCancel):
	// FinishStopped still edits, on a live context.
	h.FinishStopped(cancelled)
	edits := session.editsSnapshot()
	if len(edits) != 1 || edits[0].text != whatsappWorkingStoppedText {
		t.Fatalf("FinishStopped edits = %+v, want the stopped text", edits)
	}
	if edits[0].ctxErr != nil {
		t.Fatalf("FinishStopped rode a cancelled context: %v", edits[0].ctxErr)
	}
	// Settled: Clear is a no-op (no delete after the stopped edit).
	h.Clear(ctx)
	if deletes := session.deletesSnapshot(); len(deletes) != 0 {
		t.Fatalf("Clear after FinishStopped deleted: %v", deletes)
	}
}

func TestWhatsAppWorkingSettleReplaceAndMentionDecline(t *testing.T) {
	engine, session, _ := whatsappWorkingLinkedEngine(t, nil)
	ctx := context.Background()
	producer := engine.WhatsAppWorkingProducer()

	h := producer.Start(ctx, testWhatsAppNumber, whatsappWorkingTestDM, false)
	if !h.ReplaceFirstChunk(ctx, "the answer") {
		t.Fatal("ReplaceFirstChunk declined a clean in-window chunk")
	}
	edits := session.editsSnapshot()
	if len(edits) != 1 || edits[0].text != "the answer" {
		t.Fatalf("settle edits = %+v, want the answer chunk", edits)
	}
	h.Clear(ctx)
	if deletes := session.deletesSnapshot(); len(deletes) != 0 {
		t.Fatalf("Clear after successful replace deleted the answer: %v", deletes)
	}

	// A chunk mentioning a user declines the edit (Bun postAnswer);
	// the caller posts fresh and Clear removes the placeholder.
	h2 := producer.Start(ctx, testWhatsAppNumber, whatsappWorkingTestDM, false)
	if h2.ReplaceFirstChunk(ctx, "@5511900000000 look") {
		t.Fatal("ReplaceFirstChunk edited a mentioning chunk")
	}
	h2.Clear(ctx)
	if deletes := session.deletesSnapshot(); len(deletes) != 1 {
		t.Fatalf("declined settle + Clear deletes = %v, want placeholder removed", deletes)
	}
}

func TestWhatsAppWorkingEditWindowExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	engine, session, _ := whatsappWorkingLinkedEngine(t, func() time.Time { return now })
	ctx := context.Background()
	producer := engine.WhatsAppWorkingProducer()

	h := producer.Start(ctx, testWhatsAppNumber, whatsappWorkingTestDM, false)
	if h == nil {
		t.Fatal("Start returned nil")
	}
	oldID := h.MessageID()

	// Past the 14-minute window edits are refused by construction:
	// ReplaceFirstChunk declines, Update reposts + deletes the old.
	now = now.Add(whatsappWorkingEditWindow + time.Minute)
	if h.ReplaceFirstChunk(ctx, "late answer") {
		t.Fatal("ReplaceFirstChunk edited past the window")
	}
	h.Update(ctx, "still going")
	if h.MessageID() == oldID || h.MessageID() == "" {
		t.Fatalf("expired Update kept id %q, want a fresh post", h.MessageID())
	}
	if deletes := session.deletesSnapshot(); len(deletes) != 1 || !strings.HasSuffix(deletes[0], oldID) {
		t.Fatalf("expired update deletes = %v, want the stale post revoked", deletes)
	}

	// FinishStopped past the window posts Stopped. fresh and
	// revokes the (already reposted) placeholder.
	now = now.Add(whatsappWorkingEditWindow + time.Minute)
	h.FinishStopped(ctx)
	foundStopped := false
	for _, s := range session.sentSnapshot() {
		if s.text == whatsappWorkingStoppedText {
			foundStopped = true
		}
	}
	if !foundStopped {
		t.Fatal("expired FinishStopped did not post the stopped text")
	}
}

func TestWhatsAppWorkingSendFailureAndEditFailureDegrade(t *testing.T) {
	engine, session, _ := whatsappWorkingLinkedEngine(t, nil)
	ctx := context.Background()
	producer := engine.WhatsAppWorkingProducer()

	session.sendErr = errors.New("socket gone")
	if h := producer.Start(ctx, testWhatsAppNumber, whatsappWorkingTestDM, false); h != nil {
		t.Fatal("Start returned a handle for a failed post")
	}
	session.sendErr = nil

	h := producer.Start(ctx, testWhatsAppNumber, whatsappWorkingTestDM, false)
	if h == nil {
		t.Fatal("Start returned nil after send recovered")
	}
	session.editErr = errors.New("edit refused")
	h.Update(ctx, "progress")
	if h.ReplaceFirstChunk(ctx, "answer") {
		t.Fatal("ReplaceFirstChunk claimed success on a failed edit")
	}
	// Failed settle leaves the handle live for Clear (placeholder
	// removal), which is the ingress fallback path.
	h.Clear(ctx)
	if deletes := session.deletesSnapshot(); len(deletes) != 1 {
		t.Fatalf("Clear after failed edits deletes = %v, want placeholder removed", deletes)
	}
}

func TestWhatsAppWorkingRunDecorator(t *testing.T) {
	engine, session, _ := whatsappWorkingLinkedEngine(t, nil)
	ctx := context.Background()
	producer := engine.WhatsAppWorkingProducer()

	reply, err := producer.Run(ctx, testWhatsAppNumber, whatsappWorkingTestDM, false,
		func(context.Context) (string, error) { return "done reply", nil },
		func(ctx context.Context, h *WhatsAppWorkingHandle, reply string, err error) {
			if err != nil || h == nil {
				t.Fatalf("settle got reply=%q err=%v handle=%v", reply, err, h)
			}
			if !h.ReplaceFirstChunk(ctx, reply) {
				t.Fatal("settle could not edit the working post into the reply")
			}
		})
	if err != nil || reply != "done reply" {
		t.Fatalf("Run = %q, %v, want the turn reply untouched", reply, err)
	}
	if deletes := session.deletesSnapshot(); len(deletes) != 0 {
		t.Fatalf("Run deleted after settle replaced the post: %v", deletes)
	}
}

func TestWhatsAppWorkingNilSafetyAndAttach(t *testing.T) {
	var producer *WhatsAppWorkingProducer
	if producer.Live() {
		t.Fatal("nil producer is Live")
	}
	if h := producer.Start(context.Background(), testWhatsAppNumber, whatsappWorkingTestDM, false); h != nil {
		t.Fatal("nil producer started a post")
	}
	var h *WhatsAppWorkingHandle
	h.Update(context.Background(), "x")
	h.FinishStopped(context.Background())
	h.Clear(context.Background())
	if h.ReplaceFirstChunk(context.Background(), "x") {
		t.Fatal("nil handle replaced a chunk")
	}
	if h.MessageID() != "" {
		t.Fatal("nil handle reports a message id")
	}
	var engine *WhatsAppEngine
	if p := engine.WhatsAppWorkingProducer(); p != nil {
		t.Fatal("nil engine produced a producer")
	}
	if announced := WithWhatsAppWorkingProducer(nil, producer); announced != nil {
		t.Fatalf("nil router announced %v", announced)
	}

	// Attach announces working-message only with a live producer.
	router := teamapi.NewRouter(nil, "test")
	if announced := WithWhatsAppWorkingProducer(router, nil); len(announced) != 0 {
		t.Fatalf("nil producer announced %v", announced)
	}
	engine2, _, _ := whatsappWorkingLinkedEngine(t, nil)
	announced := WithWhatsAppWorkingProducer(router, engine2.WhatsAppWorkingProducer())
	found := false
	for _, name := range announced {
		if name == CapabilityWhatsAppWorkingMessage {
			found = true
		}
		if name == CapabilityWhatsAppStatusReactions {
			t.Fatal("working attach announced status-reactions too")
		}
	}
	if !found {
		t.Fatalf("live producer attach announced %v, want %s", announced, CapabilityWhatsAppWorkingMessage)
	}
}
