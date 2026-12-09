package daemon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
)

// fakeNoticeStore is a noticeStore backed by maps: one agent record, one
// latest message per thread, one task id and one read state per thread.
type fakeNoticeStore struct {
	agents   map[string]json.RawMessage
	messages map[string][]teamapi.MessageRow
	taskIDs  map[string]string
	states   map[string]teamapi.ReadState
	agentErr error
}

func (f *fakeNoticeStore) Agent(_ context.Context, agentID string) (json.RawMessage, bool, error) {
	if f.agentErr != nil {
		return nil, false, f.agentErr
	}
	raw, ok := f.agents[agentID]
	return raw, ok, nil
}

func (f *fakeNoticeStore) ListMessages(_ context.Context, threadID string, _ *teamapi.OrderKey, limit int) ([]teamapi.MessageRow, error) {
	rows := f.messages[threadID]
	if limit > 0 && len(rows) > limit {
		return rows[:limit], nil
	}
	return rows, nil
}

func (f *fakeNoticeStore) CanonicalTaskID(_ context.Context, threadID, fallback string) (string, error) {
	if id, ok := f.taskIDs[threadID]; ok {
		return id, nil
	}
	return fallback, nil
}

func (f *fakeNoticeStore) ReadState(_ context.Context, _, threadID string) (teamapi.ReadState, error) {
	if st, ok := f.states[threadID]; ok {
		return st, nil
	}
	return teamapi.ReadState{}, nil
}

func assistantMessageRow(text string) teamapi.MessageRow {
	raw, _ := json.Marshal(map[string]any{"id": "m1", "author": "assistant", "text": text})
	return teamapi.MessageRow{MessageJSON: string(raw)}
}

func agentJSON(t *testing.T, name string, notifications *bool) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"id": "a1", "name": name, "notifications": notifications})
	if err != nil {
		t.Fatalf("marshal agent: %v", err)
	}
	return raw
}

// recordingRelaySender counts sealed relay sends without a relay.
type recordingRelaySender struct {
	mu    sync.Mutex
	calls int
}

func (s *recordingRelaySender) Send(_ context.Context, _ string, _ push.RelayRequest) (push.SendResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return push.SendSent, nil
}

func (s *recordingRelaySender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// newTestNoticeProducer builds a producer over a real push service with
// one away Android registration announcing the threads capability, so a
// thread notice reaches it immediately (no held flush, no relay).
func newTestNoticeProducer(t *testing.T, store noticeStore) (*NoticeProducer, *recordingRelaySender, *push.Service) {
	t.Helper()
	sender := &recordingRelaySender{}
	svc, err := push.New(push.Options{
		Store:        push.NewFileStore(t.TempDir() + "/push.json"),
		Send:         sender,
		HostID:       func() string { return "host-1" },
		ResendDelays: []time.Duration{time.Millisecond},
		FlushDelay:   time.Millisecond,
	})
	if err != nil {
		t.Fatalf("push.New: %v", err)
	}
	svc.Start()
	t.Cleanup(svc.Stop)

	secret := make([]byte, push.SecretBytes)
	for i := range secret {
		secret[i] = byte(i + 1)
	}
	raw, _ := json.Marshal(push.AndroidRegistration{
		ServerID: "host-1", Token: "android-token-0123456789abcdef0123456789",
		Secret: base64.RawURLEncoding.EncodeToString(secret),
		Locale: "en", Away: true, Level: push.LevelAll, Preview: true, Sound: push.SoundDefault,
	})
	stored := push.StoredRegistration{
		SessionID: "s1", MemberID: "member-1", Protocol: 10,
		Capabilities: []string{"push-notifications-v1", push.ThreadsCapability},
		Platform:     "android", Value: raw,
	}
	viewer := push.Viewer{MemberID: "member-1", Protocol: 10, Capabilities: map[string]bool{
		"push-notifications-v1": true, push.ThreadsCapability: true,
	}}
	if err := svc.Register("s1", viewer, stored); err != nil {
		t.Fatalf("Register: %v", err)
	}
	return NewNoticeProducer(svc, store, t.Logf), sender, svc
}

func TestNoticeProducerCompletedTurn(t *testing.T) {
	notify := true
	store := &fakeNoticeStore{
		agents:   map[string]json.RawMessage{"a1": agentJSON(t, "Deivi", &notify)},
		messages: map[string][]teamapi.MessageRow{"th1": {assistantMessageRow("hello world")}},
		taskIDs:  map[string]string{"th1": "task-1"},
		states:   map[string]teamapi.ReadState{"th1": {TaskID: "task-1", UnreadCount: 3}},
	}
	prod, sender, svc := newTestNoticeProducer(t, store)
	ctx := context.Background()
	ev := turns.Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", Status: turns.StatusCompleted}

	notice, ok := prod.buildNotice(ctx, ev)
	if !ok {
		t.Fatal("buildNotice = false, want a notice for a completed turn")
	}
	if notice.Kind != push.KindReply || notice.Title != "Deivi" || notice.Body != "hello world" {
		t.Fatalf("notice = %+v, want reply/Deivi/hello world", notice)
	}
	if !notice.Thread || notice.Routine {
		t.Fatalf("notice Thread=%v Routine=%v, want Thread=true Routine=false", notice.Thread, notice.Routine)
	}
	if notice.UnreadCount != 3 {
		t.Fatalf("UnreadCount = %d, want 3", notice.UnreadCount)
	}

	prod.OnTurnEvent(ctx, ev)
	svc.Wait()
	if sender.count() != 1 {
		t.Fatalf("sends = %d, want 1", sender.count())
	}
}

func TestNoticeProducerQuietRoutineSkipped(t *testing.T) {
	notify := true
	store := &fakeNoticeStore{
		agents:   map[string]json.RawMessage{"a1": agentJSON(t, "Deivi", &notify)},
		messages: map[string][]teamapi.MessageRow{"th1": {assistantMessageRow("done")}},
	}
	prod, sender, svc := newTestNoticeProducer(t, store)
	ctx := context.Background()
	// A scheduled routine run is quiet: Bun never announces it.
	ev := turns.Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", Status: turns.StatusCompleted, Quiet: true, Routine: true}

	if _, ok := prod.buildNotice(ctx, ev); ok {
		t.Fatal("buildNotice = true, want no notice for a quiet routine turn")
	}
	prod.OnTurnEvent(ctx, ev)
	svc.Wait()
	if sender.count() != 0 {
		t.Fatalf("sends = %d, want 0", sender.count())
	}
}

func TestNoticeProducerFailedTurn(t *testing.T) {
	notify := true
	store := &fakeNoticeStore{
		agents: map[string]json.RawMessage{"a1": agentJSON(t, "Deivi", &notify)},
	}
	prod, sender, svc := newTestNoticeProducer(t, store)
	ctx := context.Background()
	ev := turns.Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", Status: turns.StatusFailed}

	notice, ok := prod.buildNotice(ctx, ev)
	if !ok {
		t.Fatal("buildNotice = false, want a notice for a failed turn")
	}
	if notice.Kind != push.KindFailed || notice.Body != "Parou com um erro." {
		t.Fatalf("notice = %+v, want failed/Parou com um erro.", notice)
	}
	prod.OnTurnEvent(ctx, ev)
	svc.Wait()
	if sender.count() != 1 {
		t.Fatalf("sends = %d, want 1", sender.count())
	}
}

func TestNoticeProducerInterruptedSkipped(t *testing.T) {
	notify := true
	store := &fakeNoticeStore{
		agents:   map[string]json.RawMessage{"a1": agentJSON(t, "Deivi", &notify)},
		messages: map[string][]teamapi.MessageRow{"th1": {assistantMessageRow("half an answer")}},
	}
	prod, sender, svc := newTestNoticeProducer(t, store)
	ctx := context.Background()
	ev := turns.Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", Status: turns.StatusInterrupted}

	if _, ok := prod.buildNotice(ctx, ev); ok {
		t.Fatal("buildNotice = true, want no notice for an interrupted turn")
	}
	prod.OnTurnEvent(ctx, ev)
	svc.Wait()
	if sender.count() != 0 {
		t.Fatalf("sends = %d, want 0", sender.count())
	}
}

func TestNoticeProducerRoutineManualPassesGate(t *testing.T) {
	notify := true
	store := &fakeNoticeStore{
		agents:   map[string]json.RawMessage{"a1": agentJSON(t, "Deivi", &notify)},
		messages: map[string][]teamapi.MessageRow{"th1": {assistantMessageRow("done")}},
	}
	prod, sender, svc := newTestNoticeProducer(t, store)
	ctx := context.Background()
	svc.SetThreadReplies("s1", false)

	// A manual routine test is not quiet, and its notice is marked
	// routine: it bypasses the threadReplies gate.
	routine := turns.Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", Status: turns.StatusCompleted, Routine: true}
	notice, ok := prod.buildNotice(ctx, routine)
	if !ok || !notice.Routine {
		t.Fatalf("buildNotice = %v %+v, want a routine notice", ok, notice)
	}
	prod.OnTurnEvent(ctx, routine)
	svc.Wait()
	if sender.count() != 1 {
		t.Fatalf("sends = %d, want 1 for the routine notice", sender.count())
	}
	// The same turn without the routine flag is gated out.
	plain := turns.Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", Status: turns.StatusCompleted}
	prod.OnTurnEvent(ctx, plain)
	svc.Wait()
	if sender.count() != 1 {
		t.Fatalf("sends = %d, want still 1 after the gated notice", sender.count())
	}
}

func TestNoticeProducerTeammateTurnSkipped(t *testing.T) {
	notify := true
	store := &fakeNoticeStore{
		agents:   map[string]json.RawMessage{"a1": agentJSON(t, "Deivi", &notify)},
		messages: map[string][]teamapi.MessageRow{"th1": {assistantMessageRow("done")}},
	}
	prod, sender, svc := newTestNoticeProducer(t, store)
	ctx := context.Background()

	// A teammate turn (origin "agent", no answersUser) stays quiet
	// (Bun teammateTurnCompleted): no notice, no send.
	teammate := turns.Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", Status: turns.StatusCompleted, Origin: turns.OriginAgent}
	if _, ok := prod.buildNotice(ctx, teammate); ok {
		t.Fatal("buildNotice = true, want no notice for a teammate turn")
	}
	prod.OnTurnEvent(ctx, teammate)
	svc.Wait()
	if sender.count() != 0 {
		t.Fatalf("sends = %d, want 0 for a teammate turn", sender.count())
	}

	// The final turn of a teammate chain answers the user: it
	// notifies (origin "agent" with answersUser).
	answer := turns.Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", Status: turns.StatusCompleted, Origin: turns.OriginAgent, AnswersUser: true}
	notice, ok := prod.buildNotice(ctx, answer)
	if !ok {
		t.Fatal("buildNotice = false, want a notice for the answering turn")
	}
	if notice.Kind != push.KindReply {
		t.Fatalf("notice = %+v, want a reply notice", notice)
	}
	prod.OnTurnEvent(ctx, answer)
	svc.Wait()
	if sender.count() != 1 {
		t.Fatalf("sends = %d, want 1 for the answering turn", sender.count())
	}

	// A failed teammate turn still notifies: the Bun predicate
	// requires status completed, and a failed turn is a reply the
	// user is waiting for.
	failed := turns.Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", Status: turns.StatusFailed, Origin: turns.OriginAgent}
	notice, ok = prod.buildNotice(ctx, failed)
	if !ok || notice.Kind != push.KindFailed {
		t.Fatalf("buildNotice = %v %+v, want a failed notice for a failed teammate turn", ok, notice)
	}
	prod.OnTurnEvent(ctx, failed)
	svc.Wait()
	if sender.count() != 2 {
		t.Fatalf("sends = %d, want 2 after the failed teammate turn", sender.count())
	}
}

func TestNoticeProducerNotificationsDisabled(t *testing.T) {
	notify := false
	store := &fakeNoticeStore{
		agents:   map[string]json.RawMessage{"a1": agentJSON(t, "Deivi", &notify)},
		messages: map[string][]teamapi.MessageRow{"th1": {assistantMessageRow("hello")}},
	}
	prod, sender, svc := newTestNoticeProducer(t, store)
	ctx := context.Background()
	ev := turns.Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", Status: turns.StatusCompleted}

	if _, ok := prod.buildNotice(ctx, ev); ok {
		t.Fatal("buildNotice = true, want no notice when agent notifications are off")
	}
	prod.OnTurnEvent(ctx, ev)
	svc.Wait()
	if sender.count() != 0 {
		t.Fatalf("sends = %d, want 0", sender.count())
	}
}

func TestNoticeProducerUnknownAgentAndNoReply(t *testing.T) {
	notify := true
	store := &fakeNoticeStore{
		agents: map[string]json.RawMessage{"a1": agentJSON(t, "Deivi", &notify)},
	}
	prod, sender, svc := newTestNoticeProducer(t, store)
	ctx := context.Background()

	// Unknown agent: skipped, no crash.
	prod.OnTurnEvent(ctx, turns.Event{Type: "turn-completed", AgentID: "ghost", ThreadID: "th1", Status: turns.StatusCompleted})
	svc.Wait()
	if sender.count() != 0 {
		t.Fatalf("sends = %d, want 0 for an unknown agent", sender.count())
	}

	// Known agent, no reply text in the thread: still sends, with the
	// finished fallback body.
	ev := turns.Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", Status: turns.StatusCompleted}
	notice, ok := prod.buildNotice(ctx, ev)
	if !ok || notice.Body != "Terminou o trabalho." {
		t.Fatalf("buildNotice = %v %+v, want the finished fallback body", ok, notice)
	}
	prod.OnTurnEvent(ctx, ev)
	svc.Wait()
	if sender.count() != 1 {
		t.Fatalf("sends = %d, want 1", sender.count())
	}
}

func TestNoticeProducerNilPushAndNonTurnEvents(t *testing.T) {
	notify := true
	store := &fakeNoticeStore{
		agents:   map[string]json.RawMessage{"a1": agentJSON(t, "Deivi", &notify)},
		messages: map[string][]teamapi.MessageRow{"th1": {assistantMessageRow("hello")}},
	}
	ctx := context.Background()

	// Nil push service: no-op, no crash.
	nilProd := NewNoticeProducer(nil, store, nil)
	nilProd.OnTurnEvent(ctx, turns.Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", Status: turns.StatusCompleted})

	// turn-started and chunks never notify.
	prod, sender, svc := newTestNoticeProducer(t, store)
	for _, typ := range []string{"turn-started", "agent_message_chunk", "error"} {
		prod.OnTurnEvent(ctx, turns.Event{Type: typ, AgentID: "a1", ThreadID: "th1", Status: turns.StatusCompleted, Text: "hello"})
	}
	svc.Wait()
	if sender.count() != 0 {
		t.Fatalf("sends = %d, want 0 for non-turn-completed events", sender.count())
	}
}

func TestPlainPreview(t *testing.T) {
	if got := plainPreview("  hello\n\n  world  "); got != "hello world" {
		t.Fatalf("plainPreview = %q, want %q", got, "hello world")
	}
	if got := plainPreview(""); got != "" {
		t.Fatalf("plainPreview empty = %q, want empty", got)
	}
	long := strings.Repeat("a", 3000)
	got := plainPreview(long)
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("plainPreview long does not end with an ellipsis: %q", got[len(got)-10:])
	}
	if utf8.RuneCountInString(got) != replyPreviewLimit {
		t.Fatalf("plainPreview long = %d runes, want %d", utf8.RuneCountInString(got), replyPreviewLimit)
	}
}
