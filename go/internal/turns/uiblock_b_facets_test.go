package turns

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Hermetic tests for the ui-block answer consumers (lane
// uiblock_b): fake transport/store/timer plus one real-SQLite
// TempDir chain. Cards come from the real producer
// (uiBlockTestProducer) so the surfaced shapes are the
// producer's, not hand-built fixtures.

var uiblockBFairNow = time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)

type uiblockBCall struct {
	requestID string
	answers   map[string][]string
	preview   *string
}

type uiblockBTransport struct {
	mu          sync.Mutex
	calls       []uiblockBCall
	expires     []string
	err         error
	blockUntil  chan struct{}
	entered     chan struct{}
	enteredOnce sync.Once
}

func (f *uiblockBTransport) Answer(_ context.Context, requestID string, answers map[string][]string, preview *string) error {
	f.enteredOnce.Do(func() {
		if f.entered != nil {
			close(f.entered)
		}
	})
	if f.blockUntil != nil {
		<-f.blockUntil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	var previewCopy *string
	if preview != nil {
		v := *preview
		previewCopy = &v
	}
	f.calls = append(f.calls, uiblockBCall{requestID: requestID, answers: answers, preview: previewCopy})
	return nil
}

func (f *uiblockBTransport) Expire(_ context.Context, requestID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expires = append(f.expires, requestID)
	return nil
}

func (f *uiblockBTransport) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type uiblockBUpdate struct {
	threadID  string
	messageID string
	block     *teamapi.ConversationUiBlock
	text      *string
}

type uiblockBStore struct {
	mu      sync.Mutex
	updates []uiblockBUpdate
	err     error
}

func (f *uiblockBStore) UpdateMessageUiBlock(_ context.Context, threadID, messageID string, block *teamapi.ConversationUiBlock, text *string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	copied := *block
	f.updates = append(f.updates, uiblockBUpdate{threadID: threadID, messageID: messageID, block: &copied, text: text})
	return nil
}

func (f *uiblockBStore) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.updates)
}

type uiblockBFakeTimer struct {
	mu      sync.Mutex
	delay   time.Duration
	fn      func()
	stopped bool
}

func (t *uiblockBFakeTimer) Stop() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return false
	}
	t.stopped = true
	return true
}

func (t *uiblockBFakeTimer) fire() { t.fn() }

type uiblockBTimerCapture struct {
	mu     sync.Mutex
	timers []*uiblockBFakeTimer
}

func (c *uiblockBTimerCapture) afterFunc(d time.Duration, f func()) UiBlockBTimer {
	timer := &uiblockBFakeTimer{delay: d, fn: f}
	c.mu.Lock()
	c.timers = append(c.timers, timer)
	c.mu.Unlock()
	return timer
}

func (c *uiblockBTimerCapture) last(t *testing.T) *uiblockBFakeTimer {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.timers) == 0 {
		t.Fatal("no timer armed")
	}
	return c.timers[len(c.timers)-1]
}

func uiblockBConsumer(transport *uiblockBTransport, st UiBlockAnswerStore, capture *uiblockBTimerCapture) *UiBlockAnswerConsumer {
	opts := UiBlockAnswerConsumerOptions{
		Transport: transport,
		Store:     st,
		Now:       func() time.Time { return uiblockBFairNow },
	}
	if capture != nil {
		opts.AfterFunc = capture.afterFunc
	}
	return NewUiBlockAnswerConsumer(opts)
}

func uiblockBSurfaced(t *testing.T, p *UiBlockProducer, rec *uiBlockSinkRecorder, toolCallID, name, argsJSON string) UiBlockSurfaced {
	t.Helper()
	obs := uiBlockObs(name, uiBlockDecode(t, argsJSON))
	obs.ToolCallID = toolCallID
	out := p.ObserveToolCall(context.Background(), "agent1", "thread1", "turn1", obs)
	if out.Block == nil {
		t.Fatalf("producer refused %s: %q", name, out.Refusal)
	}
	if len(rec.surfaced) == 0 {
		t.Fatal("producer did not sink")
	}
	return rec.surfaced[len(rec.surfaced)-1]
}

const uiblockBConfirmPreviewArgs = `{"blockId":"send-card","block":{"type":"confirm","title":"Send this?","preview":"Hi Ann","fields":[{"label":"To","value":"ann@example.com"}],"actions":[{"id":"send","label":"Send"},{"id":"edit_preview","label":"Edit"},{"id":"cancel","label":"Cancel"}]}}`

const uiblockBAckArgs = `{"message":"On it.","steps":[{"label":"First","step":"Read logs"}],"startLabel":"Start","cancelLabel":"Cancel"}`

func TestUiBlockBManualAnswerAppliesPreviewEdit(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	surfaced := uiblockBSurfaced(t, p, rec, "tc-1", "ask_ui", uiblockBConfirmPreviewArgs)

	transport := &uiblockBTransport{}
	st := &uiblockBStore{}
	consumer := uiblockBConsumer(transport, st, nil)
	consumer.Observe(surfaced)

	result, err := consumer.Answer(context.Background(), UiBlockBAnswerRequest{
		RequestID: "tc-1", PeerID: "phone-1", PeerName: "Deivi",
		Answers: map[string][]string{"action": {"Send"}, "_preview": {"Hi Ann — edited"}},
	})
	if err != nil {
		t.Fatalf("Answer: %v", err)
	}
	if result.Status != teamapi.UiBlockStatusAnswered || !result.Persisted || result.Automatic {
		t.Fatalf("result: %+v", result)
	}
	if result.Preview == nil || *result.Preview != "Hi Ann — edited" {
		t.Fatalf("result preview: %v", result.Preview)
	}
	if len(transport.calls) != 1 {
		t.Fatalf("transport calls %d, want 1", len(transport.calls))
	}
	call := transport.calls[0]
	if call.requestID != "tc-1" || call.preview == nil || *call.preview != "Hi Ann — edited" {
		t.Fatalf("transport call: %+v", call)
	}
	if _, present := call.answers["_preview"]; present {
		t.Fatalf("transport answers must not carry _preview: %v", call.answers)
	}
	if got := call.answers[teamapi.UiConfirmActionQuestionID]; len(got) != 1 || got[0] != "Send" {
		t.Fatalf("transport action answer: %v", got)
	}
	if st.count() != 1 {
		t.Fatalf("store updates %d, want 1", st.count())
	}
	upd := st.updates[0]
	wantMessage := teamapi.QuestionPromptMessageID("turn1", "tc-1")
	if upd.messageID != wantMessage || upd.threadID != "thread1" {
		t.Fatalf("update identity thread=%s message=%s, want %s", upd.threadID, upd.messageID, wantMessage)
	}
	if upd.block.Spec.Confirm == nil || upd.block.Spec.Confirm.Preview == nil || *upd.block.Spec.Confirm.Preview != "Hi Ann — edited" {
		t.Fatalf("persisted preview not applied: %+v", upd.block.Spec.Confirm)
	}
	if upd.block.State.Status != teamapi.UiBlockStatusAnswered || upd.block.State.Response == nil || upd.block.State.Response.ActionID != "send" {
		t.Fatalf("persisted state: %+v", upd.block.State)
	}
	if upd.block.State.Outcome == nil || *upd.block.State.Outcome != "Send" {
		t.Fatalf("outcome: %v", upd.block.State.Outcome)
	}
	if upd.block.State.RespondedBy == nil || upd.block.State.RespondedBy.ID != "phone-1" {
		t.Fatalf("respondedBy: %+v", upd.block.State.RespondedBy)
	}
	if upd.block.State.AutoAnswer != nil {
		t.Fatalf("manual answer must not carry autoAnswer: %+v", upd.block.State.AutoAnswer)
	}
	if upd.text == nil || !strings.Contains(*upd.text, "Hi Ann — edited") {
		t.Fatalf("persisted text must carry the edited preview: %v", upd.text)
	}
}

func TestUiBlockBPreviewEditDiscardedWhenUnchanged(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	surfaced := uiblockBSurfaced(t, p, rec, "tc-1", "ask_ui", uiblockBConfirmPreviewArgs)
	transport := &uiblockBTransport{}
	st := &uiblockBStore{}
	consumer := uiblockBConsumer(transport, st, nil)
	consumer.Observe(surfaced)

	result, err := consumer.Answer(context.Background(), UiBlockBAnswerRequest{
		RequestID: "tc-1",
		Answers:   map[string][]string{"action": {"Send"}, "_preview": {"Hi Ann"}},
	})
	if err != nil {
		t.Fatalf("Answer: %v", err)
	}
	if result.Preview != nil {
		t.Fatalf("unchanged edit must be discarded, got %q", *result.Preview)
	}
	if len(transport.calls) != 1 || transport.calls[0].preview != nil {
		t.Fatalf("transport must see no preview: %+v", transport.calls)
	}
	if st.count() != 1 || st.updates[0].block.Spec.Confirm.Preview == nil || *st.updates[0].block.Spec.Confirm.Preview != "Hi Ann" {
		t.Fatalf("persisted preview must stay original: %+v", st.updates)
	}
}

func TestUiBlockBSkipDiscardsStagedEdit(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	surfaced := uiblockBSurfaced(t, p, rec, "tc-1", "ask_ui", uiblockBConfirmPreviewArgs)
	transport := &uiblockBTransport{}
	st := &uiblockBStore{}
	consumer := uiblockBConsumer(transport, st, nil)
	consumer.Observe(surfaced)

	result, err := consumer.Answer(context.Background(), UiBlockBAnswerRequest{
		RequestID: "tc-1",
		Answers:   map[string][]string{"_preview": {"edited but skipped"}},
	})
	if err != nil {
		t.Fatalf("Answer: %v", err)
	}
	if result.Status != teamapi.UiBlockStatusClosed || result.Preview != nil {
		t.Fatalf("skip result: %+v", result)
	}
	if len(transport.calls) != 1 || transport.calls[0].preview != nil || len(transport.calls[0].answers) != 0 {
		t.Fatalf("skip delivery: %+v", transport.calls)
	}
	if st.count() != 1 || st.updates[0].block.State.Status != teamapi.UiBlockStatusClosed {
		t.Fatalf("persisted skip state: %+v", st.updates)
	}
	if st.updates[0].block.Spec.Confirm.Preview == nil || *st.updates[0].block.Spec.Confirm.Preview != "Hi Ann" {
		t.Fatalf("skip must not apply the edit: %+v", st.updates[0].block.Spec.Confirm)
	}
}

func TestUiBlockBInvalidAnswersKeepPending(t *testing.T) {
	cases := []struct {
		name    string
		args    string
		answers map[string][]string
	}{
		{
			name:    "blank edit",
			args:    uiblockBConfirmPreviewArgs,
			answers: map[string][]string{"action": {"Send"}, "_preview": {"   "}},
		},
		{
			name:    "two edit values",
			args:    uiblockBConfirmPreviewArgs,
			answers: map[string][]string{"action": {"Send"}, "_preview": {"a", "b"}},
		},
		{
			name:    "oversize edit",
			args:    uiblockBConfirmPreviewArgs,
			answers: map[string][]string{"action": {"Send"}, "_preview": {strings.Repeat("x", teamapi.UiBlockPreviewLimit+1)}},
		},
		{
			name:    "edit on non-editable card",
			args:    `{"blockId":"plain","block":{"type":"confirm","title":"Go?","actions":[{"id":"send","label":"Send"},{"id":"cancel","label":"Cancel"}]}}`,
			answers: map[string][]string{"action": {"Send"}, "_preview": {"edited"}},
		},
		{
			name:    "unknown action label",
			args:    uiblockBConfirmPreviewArgs,
			answers: map[string][]string{"action": {"Explode"}},
		},
		{
			name:    "unknown question",
			args:    uiblockBConfirmPreviewArgs,
			answers: map[string][]string{"action": {"Send"}, "bogus": {"x"}},
		},
		{
			name:    "edit_preview as final answer",
			args:    uiblockBConfirmPreviewArgs,
			answers: map[string][]string{"action": {"Edit"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &uiBlockSinkRecorder{}
			p := uiBlockTestProducer(rec)
			surfaced := uiblockBSurfaced(t, p, rec, "tc-1", "ask_ui", tc.args)
			transport := &uiblockBTransport{}
			st := &uiblockBStore{}
			consumer := uiblockBConsumer(transport, st, nil)
			consumer.Observe(surfaced)

			_, err := consumer.Answer(context.Background(), UiBlockBAnswerRequest{RequestID: "tc-1", Answers: tc.answers})
			if !errors.Is(err, ErrUiBlockBInvalidAnswer) {
				t.Fatalf("err = %v, want ErrUiBlockBInvalidAnswer", err)
			}
			if transport.callCount() != 0 || st.count() != 0 {
				t.Fatalf("invalid answer must not deliver or freeze (calls=%d updates=%d)", transport.callCount(), st.count())
			}
			if _, ok := consumer.Pending("tc-1"); !ok {
				t.Fatal("invalid answer must leave the card pending")
			}
		})
	}
}

func TestUiBlockBAutoAnswerTimerAndDirect(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	surfaced := uiblockBSurfaced(t, p, rec, "tc-ack", "acknowledge_request", uiblockBAckArgs)
	if surfaced.Block.State.AutoAnswer == nil {
		t.Fatal("producer must arm autoAnswer on acknowledge_request")
	}
	transport := &uiblockBTransport{}
	st := &uiblockBStore{}
	capture := &uiblockBTimerCapture{}
	consumer := uiblockBConsumer(transport, st, capture)
	consumer.Observe(surfaced)

	timer := capture.last(t)
	if timer.delay != 5*time.Minute {
		t.Fatalf("timer delay %v, want 5m (planStartAfterMs)", timer.delay)
	}
	timer.fire() // the timeout: nobody answered in time
	if transport.callCount() != 1 {
		t.Fatalf("transport calls %d, want 1 auto answer", transport.callCount())
	}
	call := transport.calls[0]
	if got := call.answers[teamapi.UiConfirmActionQuestionID]; len(got) != 1 || got[0] != "Start" {
		t.Fatalf("auto answers: %v", call.answers)
	}
	if st.count() != 1 {
		t.Fatalf("store updates %d, want 1", st.count())
	}
	state := st.updates[0].block.State
	if state.Status != teamapi.UiBlockStatusAnswered || state.Response == nil || state.Response.ActionID != "start" {
		t.Fatalf("auto state: %+v", state)
	}
	if state.AutoAnswer == nil || state.AutoAnswer.Done == nil || !*state.AutoAnswer.Done {
		t.Fatalf("auto state must carry done=true: %+v", state.AutoAnswer)
	}
	if state.RespondedBy != nil {
		t.Fatalf("automatic responder carries no sender: %+v", state.RespondedBy)
	}

	// Direct AutoAnswer on a fresh acknowledge card reports the
	// automatic result honestly.
	surfaced2 := uiblockBSurfaced(t, p, rec, "tc-ack2", "acknowledge_request", uiblockBAckArgs)
	st2 := &uiblockBStore{}
	transport2 := &uiblockBTransport{}
	consumer2 := uiblockBConsumer(transport2, st2, &uiblockBTimerCapture{})
	consumer2.Observe(surfaced2)
	result, err := consumer2.AutoAnswer(context.Background(), "tc-ack2")
	if err != nil {
		t.Fatalf("AutoAnswer: %v", err)
	}
	if !result.Automatic || result.Status != teamapi.UiBlockStatusAnswered {
		t.Fatalf("direct auto result: %+v", result)
	}
	// A card with no scheduled auto-answer refuses honestly.
	surfaced3 := uiblockBSurfaced(t, p, rec, "tc-1", "ask_ui", uiblockBConfirmPreviewArgs)
	consumer2.Observe(surfaced3)
	if _, err := consumer2.AutoAnswer(context.Background(), "tc-1"); !errors.Is(err, ErrUiBlockBNoAutoAnswer) {
		t.Fatalf("AutoAnswer without schedule err = %v, want ErrUiBlockBNoAutoAnswer", err)
	}
}

func TestUiBlockBManualAnswerBeatsTimer(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	surfaced := uiblockBSurfaced(t, p, rec, "tc-ack", "acknowledge_request", uiblockBAckArgs)
	transport := &uiblockBTransport{}
	st := &uiblockBStore{}
	capture := &uiblockBTimerCapture{}
	consumer := uiblockBConsumer(transport, st, capture)
	consumer.Observe(surfaced)

	if _, err := consumer.Answer(context.Background(), UiBlockBAnswerRequest{
		RequestID: "tc-ack", PeerID: "phone-1",
		Answers: map[string][]string{"action": {"Start"}},
	}); err != nil {
		t.Fatalf("manual Answer: %v", err)
	}
	// The timer was stopped by the claim resolution; firing the
	// captured callback anyway (stale callback race) must lose.
	capture.last(t).fire()
	if transport.callCount() != 1 || st.count() != 1 {
		t.Fatalf("stale timer must not deliver twice (calls=%d updates=%d)", transport.callCount(), st.count())
	}
	if st.updates[0].block.State.AutoAnswer != nil {
		t.Fatalf("manual win must drop the autoAnswer fragment: %+v", st.updates[0].block.State.AutoAnswer)
	}
}

func TestUiBlockBClaimedByOtherPeer(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	surfaced := uiblockBSurfaced(t, p, rec, "tc-1", "ask_ui", uiblockBConfirmPreviewArgs)
	transport := &uiblockBTransport{blockUntil: make(chan struct{}), entered: make(chan struct{})}
	st := &uiblockBStore{}
	consumer := uiblockBConsumer(transport, st, nil)
	consumer.Observe(surfaced)

	done := make(chan error, 1)
	go func() {
		_, err := consumer.Answer(context.Background(), UiBlockBAnswerRequest{
			RequestID: "tc-1", PeerID: "phone-A",
			Answers: map[string][]string{"action": {"Send"}},
		})
		done <- err
	}()
	<-transport.entered

	// Another peer answers while peer A's delivery is in flight.
	if _, err := consumer.Answer(context.Background(), UiBlockBAnswerRequest{
		RequestID: "tc-1", PeerID: "phone-B",
		Answers: map[string][]string{"action": {"Cancel"}},
	}); !errors.Is(err, ErrUiBlockBClaimed) {
		t.Fatalf("concurrent peer err = %v, want ErrUiBlockBClaimed", err)
	}
	close(transport.blockUntil)
	if err := <-done; err != nil {
		t.Fatalf("first peer Answer: %v", err)
	}
	// And after resolution the answer is single-consumption.
	if _, err := consumer.Answer(context.Background(), UiBlockBAnswerRequest{
		RequestID: "tc-1", PeerID: "phone-B",
		Answers: map[string][]string{"action": {"Cancel"}},
	}); !errors.Is(err, ErrUiBlockBClaimed) {
		t.Fatalf("late peer err = %v, want ErrUiBlockBClaimed", err)
	}
	if transport.callCount() != 1 || st.count() != 1 {
		t.Fatalf("exactly one delivery expected (calls=%d updates=%d)", transport.callCount(), st.count())
	}
	if st.updates[0].block.State.Response == nil || st.updates[0].block.State.Response.ActionID != "send" {
		t.Fatalf("first peer must win: %+v", st.updates[0].block.State.Response)
	}
}

func TestUiBlockBTransportFailureReleasesClaim(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	surfaced := uiblockBSurfaced(t, p, rec, "tc-1", "ask_ui", uiblockBConfirmPreviewArgs)
	transport := &uiblockBTransport{err: errors.New("hold gone")}
	st := &uiblockBStore{}
	consumer := uiblockBConsumer(transport, st, nil)
	consumer.Observe(surfaced)

	if _, err := consumer.Answer(context.Background(), UiBlockBAnswerRequest{
		RequestID: "tc-1", Answers: map[string][]string{"action": {"Send"}},
	}); err == nil {
		t.Fatal("transport failure must surface")
	}
	if _, ok := consumer.Pending("tc-1"); !ok {
		t.Fatal("failed delivery must release the claim back to pending")
	}
	transport.err = nil
	if _, err := consumer.Answer(context.Background(), UiBlockBAnswerRequest{
		RequestID: "tc-1", Answers: map[string][]string{"action": {"Send"}},
	}); err != nil {
		t.Fatalf("retry Answer: %v", err)
	}
}

func TestUiBlockBExpire(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	surfaced := uiblockBSurfaced(t, p, rec, "tc-1", "ask_ui", uiblockBConfirmPreviewArgs)
	transport := &uiblockBTransport{}
	st := &uiblockBStore{}
	consumer := uiblockBConsumer(transport, st, nil)
	consumer.Observe(surfaced)

	result, err := consumer.Expire(context.Background(), "tc-1")
	if err != nil {
		t.Fatalf("Expire: %v", err)
	}
	if result.Status != teamapi.UiBlockStatusExpired {
		t.Fatalf("expire result: %+v", result)
	}
	if len(transport.expires) != 1 || transport.expires[0] != "tc-1" {
		t.Fatalf("expire seam calls: %v", transport.expires)
	}
	if st.count() != 1 || st.updates[0].block.State.Status != teamapi.UiBlockStatusExpired {
		t.Fatalf("persisted expire state: %+v", st.updates)
	}
	if _, err := consumer.Expire(context.Background(), "tc-1"); !errors.Is(err, ErrUiBlockBClaimed) {
		t.Fatalf("second Expire err = %v, want claimed", err)
	}
	if _, err := consumer.Expire(context.Background(), "nope"); !errors.Is(err, ErrUiBlockBNotPending) {
		t.Fatalf("unknown Expire err = %v, want not-pending", err)
	}
}

func TestUiBlockBPrivilegedActionGate(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	surfaced := uiblockBSurfaced(t, p, rec, "tc-danger", "ask_ui",
		`{"blockId":"danger-card","block":{"type":"confirm","title":"Delete it?","danger":true,"actions":[{"id":"delete","label":"Delete","style":"primary"},{"id":"cancel","label":"Cancel"}]}}`)
	transport := &uiblockBTransport{}
	st := &uiblockBStore{}
	consumer := uiblockBConsumer(transport, st, nil)
	consumer.Observe(surfaced)

	if _, err := consumer.Answer(context.Background(), UiBlockBAnswerRequest{
		RequestID: "tc-danger", Answers: map[string][]string{"action": {"Delete"}},
	}); !errors.Is(err, ErrUiBlockBForbidden) {
		t.Fatalf("unprivileged danger err = %v, want ErrUiBlockBForbidden", err)
	}
	if _, ok := consumer.Pending("tc-danger"); !ok {
		t.Fatal("forbidden answer must leave the card pending")
	}
	if _, err := consumer.Answer(context.Background(), UiBlockBAnswerRequest{
		RequestID: "tc-danger", Privileged: true, Answers: map[string][]string{"action": {"Delete"}},
	}); err != nil {
		t.Fatalf("privileged Answer: %v", err)
	}
}

func TestUiBlockBUnsupportedFacetRefused(t *testing.T) {
	rec := &uiBlockSinkRecorder{}
	p := uiBlockTestProducer(rec)
	surfaced := uiblockBSurfaced(t, p, rec, "tc-loc", "request_location", `{"reason":"Weather where?"}`)
	transport := &uiblockBTransport{}
	st := &uiblockBStore{}
	consumer := uiblockBConsumer(transport, st, nil)
	consumer.Observe(surfaced)

	if _, err := consumer.Answer(context.Background(), UiBlockBAnswerRequest{
		RequestID: "tc-loc", Answers: map[string][]string{"location": {"Here"}},
	}); !errors.Is(err, ErrUiBlockBUnsupportedFacet) {
		t.Fatalf("location facet err = %v, want ErrUiBlockBUnsupportedFacet", err)
	}
	if _, ok := consumer.Pending("tc-loc"); !ok {
		t.Fatal("unsupported facet must stay pending for its own lane")
	}
	if transport.callCount() != 0 || st.count() != 0 {
		t.Fatal("unsupported facet must not deliver or freeze")
	}
}

func TestUiBlockBRealTimerSmoke(t *testing.T) {
	// Default AfterFunc (real time.AfterFunc) with a 30ms
	// plan-start wait: the auto-answer lands without any manual
	// answer. Bounded poll; the fake-timer tests cover the
	// deterministic path.
	transport := &uiblockBTransport{}
	st := &uiblockBStore{}
	consumer := NewUiBlockAnswerConsumer(UiBlockAnswerConsumerOptions{Transport: transport, Store: st})
	defer consumer.Close()
	wait := 30 * time.Millisecond
	p := NewUiBlockProducer(UiBlockProducerOptions{
		Sink: consumer.Sink(),
		PlanCard: func(agentID string) (bool, *time.Duration) {
			return true, &wait
		},
	})
	obs := uiBlockObs("acknowledge_request", uiBlockDecode(t, uiblockBAckArgs))
	obs.ToolCallID = "tc-real"
	out := p.ObserveToolCall(context.Background(), "agent1", "thread1", "turn1", obs)
	if out.Block == nil {
		t.Fatalf("producer refused: %q", out.Refusal)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if transport.callCount() == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if transport.callCount() != 1 {
		t.Fatalf("real timer never fired (calls=%d)", transport.callCount())
	}
	if st.count() != 1 || st.updates[0].block.State.AutoAnswer == nil || st.updates[0].block.State.AutoAnswer.Done == nil || !*st.updates[0].block.State.AutoAnswer.Done {
		t.Fatalf("real timer freeze: %+v", st.updates)
	}
}

// TestUiBlockBRealStoreChainTempDir is the producer -> consumer ->
// SQL store chain on real SQLite in a TempDir: the card persists
// as question_prompt, the consumer answers it with an edited
// preview, and the frozen block reads back edited + answered.
func TestUiBlockBRealStoreChainTempDir(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	schema := `
CREATE TABLE projection_threads (
	thread_id TEXT PRIMARY KEY, agent_id TEXT, title TEXT,
	active_turn_id TEXT, created_at TEXT, updated_at TEXT,
	last_event_sequence INTEGER
);
CREATE TABLE projection_thread_messages (
	message_id TEXT, thread_id TEXT, turn_id TEXT, author TEXT,
	status TEXT, created_at TEXT, ordinal INTEGER, group_start TEXT,
	group_first INTEGER, group_id TEXT, turn_rank INTEGER,
	message_json TEXT, item_type TEXT, last_event_sequence INTEGER,
	PRIMARY KEY (thread_id, message_id)
);`
	for _, stmt := range strings.Split(schema, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("schema: %v", err)
		}
	}
	if _, err := db.Exec(ctx,
		`INSERT INTO projection_threads (thread_id, agent_id, last_event_sequence) VALUES ('thread1', 'agent1', 0)`); err != nil {
		t.Fatalf("seed thread: %v", err)
	}
	sqlStore := teamapi.NewSQLStore(db)

	transport := &uiblockBTransport{}
	consumer := uiblockBConsumer(transport, sqlStore, nil)
	d := &Driver{}
	persist := d.uiBlockPersistSink(sqlStore, UiBlockPersistOptions{})
	producer := NewUiBlockProducer(UiBlockProducerOptions{
		Sink:  ChainUiBlockSinks(consumer.Sink(), persist),
		Now:   func() time.Time { return uiblockBFairNow },
		NewID: func() string { return "send-card" },
	})
	obs := uiBlockObs("ask_ui", uiBlockDecode(t, uiblockBConfirmPreviewArgs))
	obs.ToolCallID = "tc-1"
	out := producer.ObserveToolCall(ctx, "agent1", "thread1", "turn1", obs)
	if out.Block == nil {
		t.Fatalf("producer refused: %q", out.Refusal)
	}
	messageID := teamapi.QuestionPromptMessageID("turn1", "tc-1")
	row, err := sqlStore.MessageRow(ctx, "thread1", messageID)
	if err != nil || row == nil {
		t.Fatalf("persisted card row: %v %v", row, err)
	}
	pendingBlock := teamapi.UiBlockFromMessageJSON(row.MessageJSON)
	if pendingBlock == nil || pendingBlock.State.Status != teamapi.UiBlockStatusPending {
		t.Fatalf("persisted pending block: %+v", pendingBlock)
	}

	result, err := consumer.Answer(ctx, UiBlockBAnswerRequest{
		RequestID: "tc-1", PeerID: "phone-1", PeerName: "Deivi",
		Answers: map[string][]string{"action": {"Send"}, "_preview": {"Hi Ann — final"}},
	})
	if err != nil {
		t.Fatalf("Answer: %v", err)
	}
	if !result.Persisted {
		t.Fatalf("result must report the freeze: %+v", result)
	}
	row, err = sqlStore.MessageRow(ctx, "thread1", messageID)
	if err != nil || row == nil {
		t.Fatalf("re-read card row: %v %v", row, err)
	}
	frozen := teamapi.UiBlockFromMessageJSON(row.MessageJSON)
	if frozen == nil {
		t.Fatalf("frozen block missing (json %s)", row.MessageJSON)
	}
	if frozen.State.Status != teamapi.UiBlockStatusAnswered || frozen.State.Response == nil || frozen.State.Response.ActionID != "send" {
		t.Fatalf("frozen state: %+v", frozen.State)
	}
	if frozen.Spec.Confirm == nil || frozen.Spec.Confirm.Preview == nil || *frozen.Spec.Confirm.Preview != "Hi Ann — final" {
		t.Fatalf("frozen preview not applied: %+v", frozen.Spec.Confirm)
	}
}
