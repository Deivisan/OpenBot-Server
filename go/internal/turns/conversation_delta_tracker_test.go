package turns

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Hermetic tests for conversation_delta_tracker.go: a recording sink
// and a fake revision source whose counter starts at a realistic
// thread revision (100) — never at 1, which is the fabricated case
// the tracker exists to refuse. No ACP, no network, no real store.

type conversationDeltaFakeSink struct {
	ready bool
	conv  []conversationDeltaFakeEmit
	task  []conversationDeltaFakeEmit
	err   error
}

type conversationDeltaFakeEmit struct {
	source   map[string]any
	delta    string
	revision int64
	taskID   string
}

func (f *conversationDeltaFakeSink) Ready() bool { return f.ready }

func (f *conversationDeltaFakeSink) EmitConversationDelta(source map[string]any, delta string, revision int64) error {
	if f.err != nil {
		return f.err
	}
	cp := make(map[string]any, len(source))
	for k, v := range source {
		cp[k] = v
	}
	f.conv = append(f.conv, conversationDeltaFakeEmit{source: cp, delta: delta, revision: revision})
	return nil
}

func (f *conversationDeltaFakeSink) EmitAgentTaskConversationDelta(source map[string]any, delta string, revision int64, taskID string) error {
	if f.err != nil {
		return f.err
	}
	cp := make(map[string]any, len(source))
	for k, v := range source {
		cp[k] = v
	}
	f.task = append(f.task, conversationDeltaFakeEmit{source: cp, delta: delta, revision: revision, taskID: taskID})
	return nil
}

// conversationDeltaFakeRevisions mimics the SQLStore reserve: the
// first call returns start+1. Tests can force errors and stale values.
type conversationDeltaFakeRevisions struct {
	next  int64
	calls int
	err   error
	force *int64
}

func (f *conversationDeltaFakeRevisions) ReserveConversationDeltaRevision(_ context.Context, _ string) (int64, error) {
	f.calls++
	if f.err != nil {
		return 0, f.err
	}
	if f.force != nil {
		return *f.force, nil
	}
	f.next++
	return f.next, nil
}

func conversationDeltaTestTracker(sink *conversationDeltaFakeSink, revs *conversationDeltaFakeRevisions) *ConversationDeltaTracker {
	sink.ready = true
	tr := NewConversationDeltaTracker(sink, revs)
	tr.SetClock(func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) })
	return tr
}

func TestConversationDeltaTrackerObserveEvent(t *testing.T) {
	sink := &conversationDeltaFakeSink{}
	revs := &conversationDeltaFakeRevisions{next: 100}
	tr := conversationDeltaTestTracker(sink, revs)
	if !tr.Ready() {
		t.Fatal("tracker with sink + revision source is not ready")
	}
	ctx := context.Background()
	chunk := func(text string) Event {
		return Event{Type: "agent_message_chunk", AgentID: "a1", ThreadID: "th-1", TurnID: "tu-1", Text: text}
	}
	if err := tr.ObserveEvent(ctx, chunk("hel")); err != nil {
		t.Fatalf("chunk 1: %v", err)
	}
	if err := tr.ObserveEvent(ctx, chunk("lo")); err != nil {
		t.Fatalf("chunk 2: %v", err)
	}
	if len(sink.conv) != 2 || len(sink.task) != 0 {
		t.Fatalf("emits conv=%d task=%d, want 2/0", len(sink.conv), len(sink.task))
	}
	first, second := sink.conv[0], sink.conv[1]
	if first.source["messageId"] != "tu-1:assistant" {
		t.Fatalf("messageId=%v, want tu-1:assistant (the persisted row id)", first.source["messageId"])
	}
	if first.source["itemType"] != "final_answer" {
		t.Fatalf("itemType=%v, want final_answer", first.source["itemType"])
	}
	if first.source["createdAt"] != "2026-12-09T12:00:00.000Z" {
		t.Fatalf("createdAt=%v, want tracker-stamped first-chunk time", first.source["createdAt"])
	}
	if second.source["createdAt"] != first.source["createdAt"] {
		t.Fatalf("createdAt restamped mid-turn: %v vs %v", second.source["createdAt"], first.source["createdAt"])
	}
	if first.revision != 101 || second.revision != 102 {
		t.Fatalf("revisions=%d,%d, want 101,102 from the source", first.revision, second.revision)
	}
	if first.delta != "hel" || second.delta != "lo" {
		t.Fatalf("deltas=%q,%q, want hel/lo", first.delta, second.delta)
	}
	if got := tr.ActiveSources(); got != 1 {
		t.Fatalf("active sources=%d, want 1", got)
	}

	// turn-completed forgets the turn; the high-water mark survives.
	if err := tr.ObserveEvent(ctx, Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th-1", TurnID: "tu-1"}); err != nil {
		t.Fatalf("turn-completed: %v", err)
	}
	if got := tr.ActiveSources(); got != 0 {
		t.Fatalf("active sources after completion=%d, want 0", got)
	}
	if err := tr.ObserveEvent(ctx, chunk("again")); err != nil {
		t.Fatalf("next turn chunk: %v", err)
	}
	if sink.conv[2].revision != 103 {
		t.Fatalf("post-forget revision=%d, want 103 (source continues)", sink.conv[2].revision)
	}
}

func TestConversationDeltaTrackerSkipsQuietAndNonChunks(t *testing.T) {
	sink := &conversationDeltaFakeSink{}
	revs := &conversationDeltaFakeRevisions{next: 7}
	tr := conversationDeltaTestTracker(sink, revs)
	ctx := context.Background()

	cases := []Event{
		{Type: "agent_message_chunk", AgentID: "a1", ThreadID: "th-1", TurnID: "tu-1", Text: "x", Quiet: true},
		{Type: "agent_message_chunk", AgentID: "a1", ThreadID: "th-1", TurnID: "tu-1", Text: ""},
		{Type: "turn-started", AgentID: "a1", ThreadID: "th-1", TurnID: "tu-1"},
		{Type: "turn-completed", AgentID: "a1", ThreadID: "th-1", TurnID: "tu-1", Status: StatusCompleted},
		{Type: "error", AgentID: "a1", ThreadID: "th-1", TurnID: "tu-1", Text: "boom"},
		{Type: "agent_message_chunk", AgentID: "a1", Text: "no thread/turn"},
	}
	for i, ev := range cases {
		if err := tr.ObserveEvent(ctx, ev); err != nil {
			t.Fatalf("case %d (%s): %v", i, ev.Type, err)
		}
	}
	if len(sink.conv) != 0 || revs.calls != 0 {
		t.Fatalf("skipped events emitted conv=%d reserves=%d, want 0/0", len(sink.conv), revs.calls)
	}

	// SourceForEvent still reports the quiet-routine stamp honestly —
	// it is ObserveEvent/Observe that refuse to emit it.
	src, ok := ConversationDeltaSourceForEvent(Event{
		Type: "agent_message_chunk", AgentID: "a1", ThreadID: "th-1", TurnID: "tu-1",
		Text: "x", Quiet: true, Routine: true,
	})
	if ok || src.ItemType != "" {
		t.Fatalf("quiet source = (%v, ok=%v), want no source", src, ok)
	}
	src, ok = ConversationDeltaSourceForEvent(Event{
		Type: "agent_message_chunk", AgentID: "a1", ThreadID: "th-1", TurnID: "tu-1",
		Text: "x", Routine: true,
	})
	if !ok || src.ItemType != "final_answer" {
		t.Fatalf("manual-routine source = %+v ok=%v, want final_answer", src, ok)
	}
}

func TestConversationDeltaTrackerRefusals(t *testing.T) {
	ctx := context.Background()
	good := ConversationDeltaSource{
		AgentID: "a1", ThreadID: "th-1", TurnID: "tu-1", MessageID: "tu-1:assistant",
		CreatedAt: "2026-12-09T12:00:00.000Z", ItemType: "final_answer",
	}

	// Not ready: nil sink, nil revision source, or sink not ready.
	var nilTracker *ConversationDeltaTracker
	if nilTracker.Ready() {
		t.Fatal("nil tracker reports ready")
	}
	if err := nilTracker.Observe(ctx, good, "x"); !errors.Is(err, ErrConversationDeltaNotReady) {
		t.Fatalf("nil tracker Observe err=%v, want ErrConversationDeltaNotReady", err)
	}
	sink := &conversationDeltaFakeSink{}
	revs := &conversationDeltaFakeRevisions{next: 50}
	for name, tr := range map[string]*ConversationDeltaTracker{
		"nil sink":      NewConversationDeltaTracker(nil, revs),
		"nil revisions": NewConversationDeltaTracker(&conversationDeltaFakeSink{ready: true}, nil),
		"sink not ready": func() *ConversationDeltaTracker {
			return NewConversationDeltaTracker(sink, revs) // sink.ready=false
		}(),
	} {
		if tr.Ready() {
			t.Fatalf("%s: tracker reports ready", name)
		}
		if err := tr.Observe(ctx, good, "x"); !errors.Is(err, ErrConversationDeltaNotReady) {
			t.Fatalf("%s: Observe err=%v, want not ready", name, err)
		}
	}
	if len(sink.conv) != 0 {
		t.Fatal("not-ready trackers emitted")
	}

	// Incomplete sources error and emit nothing (no invented fields).
	tr := conversationDeltaTestTracker(sink, revs)
	bad := good
	bad.ThreadID = ""
	if err := tr.Observe(ctx, bad, "x"); !errors.Is(err, ErrConversationDeltaIncompleteSource) {
		t.Fatalf("missing thread err=%v, want ErrConversationDeltaIncompleteSource", err)
	}
	bad = good
	bad.ItemType = strings.Repeat("i", 129)
	if err := tr.Observe(ctx, bad, "x"); !errors.Is(err, ErrConversationDeltaIncompleteSource) {
		t.Fatalf("oversized itemType err=%v, want incomplete", err)
	}
	bad = good
	bad.MessageID = ""
	if err := tr.Observe(ctx, bad, "x"); !errors.Is(err, ErrConversationDeltaIncompleteSource) {
		t.Fatalf("missing messageId err=%v, want incomplete", err)
	}
	if len(sink.conv) != 0 || revs.calls != 0 {
		t.Fatalf("incomplete sources emitted conv=%d reserves=%d, want 0/0", len(sink.conv), revs.calls)
	}

	// Revision source failure drops the chunk (nothing emitted).
	revs.err = errors.New("db gone")
	if err := tr.Observe(ctx, good, "x"); err == nil {
		t.Fatal("revision failure emitted without error")
	}
	revs.err = nil
	if len(sink.conv) != 0 {
		t.Fatal("revision failure emitted a delta")
	}

	// A stale/non-monotonic revision from a misbehaving source is
	// refused after the first good emit.
	if err := tr.Observe(ctx, good, "one"); err != nil {
		t.Fatalf("good chunk: %v", err)
	}
	stale := int64(1)
	revs.force = &stale
	if err := tr.Observe(ctx, good, "two"); err == nil {
		t.Fatal("stale revision emitted without error")
	}
	revs.force = nil
	if len(sink.conv) != 1 {
		t.Fatalf("conv emits=%d, want 1 (stale dropped)", len(sink.conv))
	}

	// Sink failure surfaces; the reserved revision is spent (gaps are
	// legal — monotonicity, not consecutiveness, is the contract).
	sink.err = errors.New("bridge down")
	if err := tr.Observe(ctx, good, "three"); err == nil {
		t.Fatal("sink failure swallowed")
	}
	sink.err = nil
}

func TestConversationDeltaTrackerTaskTwin(t *testing.T) {
	sink := &conversationDeltaFakeSink{}
	revs := &conversationDeltaFakeRevisions{next: 200}
	tr := conversationDeltaTestTracker(sink, revs)
	ctx := context.Background()

	resolves := 0
	tr.SetTaskResolver(func(_ context.Context, threadID string) (string, bool, error) {
		resolves++
		if threadID == "th-task" {
			return "task-9", true, nil
		}
		return "", false, nil
	})

	ev := func(threadID, text string) Event {
		return Event{Type: "agent_message_chunk", AgentID: "a1", ThreadID: threadID, TurnID: "tu-1", Text: text}
	}
	// Main thread: no registry row -> no twin, plain delta only.
	if err := tr.ObserveEvent(ctx, ev("th-main", "a")); err != nil {
		t.Fatalf("main chunk: %v", err)
	}
	// Task thread: twin emitted with the same revision.
	if err := tr.ObserveEvent(ctx, ev("th-task", "b")); err != nil {
		t.Fatalf("task chunk: %v", err)
	}
	if err := tr.ObserveEvent(ctx, ev("th-task", "c")); err != nil {
		t.Fatalf("task chunk 2: %v", err)
	}
	if len(sink.conv) != 3 || len(sink.task) != 2 {
		t.Fatalf("conv=%d task=%d, want 3/2", len(sink.conv), len(sink.task))
	}
	if sink.task[0].taskID != "task-9" || sink.task[0].revision != sink.conv[1].revision {
		t.Fatalf("twin = %+v, want task-9 at the conv revision", sink.task[0])
	}
	// Resolver consulted once per source (first chunk), not per chunk.
	if resolves != 2 {
		t.Fatalf("resolver calls=%d, want 2 (one per thread)", resolves)
	}

	// Resolver error drops the chunk with the error.
	tr.SetTaskResolver(func(context.Context, string) (string, bool, error) {
		return "", false, errors.New("registry gone")
	})
	err := tr.ObserveEvent(ctx, Event{Type: "agent_message_chunk", AgentID: "a1", ThreadID: "th-new", TurnID: "tu-2", Text: "z"})
	if err == nil {
		t.Fatal("resolver error chunk emitted without error")
	}
	if len(sink.conv) != 3 {
		t.Fatalf("conv emits=%d after resolver error, want 3", len(sink.conv))
	}
}

func TestConversationDeltaTrackerExplicitSourceRules(t *testing.T) {
	sink := &conversationDeltaFakeSink{}
	revs := &conversationDeltaFakeRevisions{next: 300}
	tr := conversationDeltaTestTracker(sink, revs)
	ctx := context.Background()

	src := ConversationDeltaSource{
		AgentID: "a1", ThreadID: "th-1", TurnID: "tu-1", MessageID: "custom-msg",
		CreatedAt: "2026-12-09T11:59:00.000Z", ItemType: "commentary", TaskID: "task-1",
	}
	if err := tr.Observe(ctx, src, "x"); err != nil {
		t.Fatalf("explicit chunk: %v", err)
	}
	// A later observation for the same key: empty itemType keeps the
	// tracked one; a fresh one updates it (Bun buffer parity); the
	// caller-supplied createdAt and messageId never restamp.
	src.ItemType = ""
	if err := tr.Observe(ctx, src, "y"); err != nil {
		t.Fatalf("chunk 2: %v", err)
	}
	src.ItemType = "final_answer"
	src.CreatedAt = "2026-12-09T13:00:00.000Z"
	if err := tr.Observe(ctx, src, "z"); err != nil {
		t.Fatalf("chunk 3: %v", err)
	}
	wantTypes := []string{"commentary", "commentary", "final_answer"}
	for i, want := range wantTypes {
		got := sink.conv[i]
		if got.source["itemType"] != want {
			t.Fatalf("chunk %d itemType=%v, want %v", i, got.source["itemType"], want)
		}
		if got.source["createdAt"] != "2026-12-09T11:59:00.000Z" {
			t.Fatalf("chunk %d createdAt=%v, want first source's", i, got.source["createdAt"])
		}
		if got.source["messageId"] != "custom-msg" {
			t.Fatalf("chunk %d messageId=%v, want custom-msg", i, got.source["messageId"])
		}
	}
	if len(sink.task) != 3 {
		t.Fatalf("explicit TaskID twins=%d, want 3", len(sink.task))
	}
	if got := ConversationDeltaAssistantMessageID("tu-9"); got != "tu-9:assistant" {
		t.Fatalf("derived message id=%q, want tu-9:assistant", got)
	}
}
