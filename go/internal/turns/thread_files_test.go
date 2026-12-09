package turns

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Hermetic tests for the agent-thread-files-v1 driver producer
// (thread_files.go): temp-dir team store + file store fixtures like
// the sibling SendMessageWithFiles tests, the stub ACP server in
// reply/hang mode, and an in-memory queue runtime with no hooks (no
// drain worker) for the busy paths.

// threadFilesUserMessage returns the first persisted user message JSON
// of a thread (a started task lives on a fresh thread, so the th1-only
// persistedUserMessage helper cannot read it).
func threadFilesUserMessage(t *testing.T, s *teamapi.SQLStore, threadID string) map[string]any {
	t.Helper()
	rows, err := s.ListMessages(context.Background(), threadID, nil, 10)
	if err != nil {
		t.Fatalf("ListMessages(%s): %v", threadID, err)
	}
	for _, row := range rows {
		if row.Author != "user" {
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal([]byte(row.MessageJSON), &msg); err != nil {
			t.Fatalf("message JSON: %v", err)
		}
		return msg
	}
	t.Fatalf("no user message persisted on thread %s", threadID)
	return nil
}

func threadFilesTaskCount(t *testing.T, s *teamapi.SQLStore) int {
	t.Helper()
	tasks, err := s.ListTasks(context.Background(), "a1")
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	return len(tasks)
}

func TestThreadFilesDriverAnnouncesCapability(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	router := teamapi.NewRouter(s, "test")
	got := router.WithThreadFiles(d)
	if len(got) != 1 || got[0] != teamapi.AgentThreadFilesCapability {
		t.Fatalf("WithThreadFiles(driver) = %v, want [agent-thread-files-v1]", got)
	}
}

func TestThreadFilesStartTaskWithFiles(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()

	id := stageDraft(t, f, "tf1", "nota.txt", "text/plain", []byte("hello attachment"))
	task, err := d.StartTaskWithFiles(ctx, "a1", "look at this", []string{id}, "cm-start-1")
	if err != nil {
		t.Fatalf("StartTaskWithFiles: %v", err)
	}
	if task.ID == "" || task.ThreadID == "" || task.AgentID != "a1" {
		t.Fatalf("task = %+v, want a started task for a1", task)
	}
	msg := threadFilesUserMessage(t, s, task.ThreadID)
	if msg["text"] != "look at this" {
		t.Fatalf("persisted text = %v, want the opening text", msg["text"])
	}
	atts, _ := msg["attachments"].([]any)
	if len(atts) != 1 {
		t.Fatalf("persisted attachments = %v, want 1", msg["attachments"])
	}
	if name, _ := atts[0].(map[string]any)["name"].(string); name != "nota.txt" {
		t.Fatalf("persisted attachment name = %q, want nota.txt (%v)", name, atts[0])
	}
}

func TestThreadFilesStartTaskEmptyTextWithDraft(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()

	id := stageDraft(t, f, "tf1", "nota.txt", "text/plain", []byte("hello attachment"))
	task, err := d.StartTaskWithFiles(ctx, "a1", "", []string{id}, "")
	if err != nil {
		t.Fatalf("StartTaskWithFiles empty text: %v", err)
	}
	msg := threadFilesUserMessage(t, s, task.ThreadID)
	if msg["text"] != "" {
		t.Fatalf("persisted text = %v, want empty", msg["text"])
	}
	if atts, _ := msg["attachments"].([]any); len(atts) != 1 {
		t.Fatalf("persisted attachments = %v, want 1", msg["attachments"])
	}
}

func TestThreadFilesStartTaskUnknownDraftCreatesNoTask(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()

	before := threadFilesTaskCount(t, s)
	if _, err := d.StartTaskWithFiles(ctx, "a1", "hi", []string{"nope"}, ""); !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("unknown draft err = %v, want ErrAttachmentNotFound", err)
	}
	if got := threadFilesTaskCount(t, s); got != before {
		t.Fatalf("task count = %d after unknown draft, want %d (no task created)", got, before)
	}
	// Agent check runs before draft resolution (Bun route order).
	if _, err := d.StartTaskWithFiles(ctx, "nope", "hi", []string{"nope"}, ""); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("unknown agent err = %v, want ErrAgentNotFound", err)
	}
}

func TestThreadFilesStartTaskNoStoreAndTextOnly(t *testing.T) {
	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply") // no file store wired
	ctx := context.Background()

	before := threadFilesTaskCount(t, s)
	if _, err := d.StartTaskWithFiles(ctx, "a1", "hi", []string{"x"}, ""); !errors.Is(err, ErrAttachmentsUnavailable) {
		t.Fatalf("no store err = %v, want ErrAttachmentsUnavailable", err)
	}
	if got := threadFilesTaskCount(t, s); got != before {
		t.Fatalf("task count = %d after no-store refusal, want %d", got, before)
	}
	// Text-only with empty drafts needs no file store (plain start).
	task, err := d.StartTaskWithFiles(ctx, "a1", "plain start", nil, "")
	if err != nil {
		t.Fatalf("StartTaskWithFiles text-only without store: %v", err)
	}
	if task.ID == "" {
		t.Fatalf("text-only task = %+v, want a started task", task)
	}
}

func TestThreadFilesStartTaskHashMismatchCreatesNoTask(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()

	id := stageDraft(t, f, "tf1", "x.bin", "application/octet-stream", []byte("abcd"))
	staged, ok := f.Attachment(id)
	if !ok {
		t.Fatal("attachment: draft not found")
	}
	if err := os.WriteFile(staged.Path, []byte("wxyz"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := threadFilesTaskCount(t, s)
	if _, err := d.StartTaskWithFiles(ctx, "a1", "hi", []string{id}, ""); !errors.Is(err, ErrAttachmentHashMismatch) {
		t.Fatalf("tampered draft err = %v, want ErrAttachmentHashMismatch", err)
	}
	if got := threadFilesTaskCount(t, s); got != before {
		t.Fatalf("task count = %d after hash mismatch, want %d", got, before)
	}
}

func TestThreadFilesSendTaskWithFilesIdle(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()

	id := stageDraft(t, f, "tf1", "nota.txt", "text/plain", []byte("hello attachment"))
	receipt, err := d.SendTaskWithFiles(ctx, "a1", "th1", "more files", []string{id}, "")
	if err != nil {
		t.Fatalf("SendTaskWithFiles: %v", err)
	}
	messageID, _ := receipt["messageId"].(string)
	deliveries, _ := receipt["deliveries"].([]any)
	if messageID == "" || len(deliveries) != 1 {
		t.Fatalf("receipt = %+v, want one delivery with a messageId", receipt)
	}
	delivery, _ := deliveries[0].(map[string]any)
	if delivery["status"] != StatusCompleted || delivery["position"] != 1 || delivery["id"] == "" {
		t.Fatalf("delivery = %+v, want completed at position 1 with an id", delivery)
	}
	msg := persistedUserMessage(t, s, messageID)
	if msg["text"] != "more files" {
		t.Fatalf("persisted text = %v, want the sent text", msg["text"])
	}
	if atts, _ := msg["attachments"].([]any); len(atts) != 1 {
		t.Fatalf("persisted attachments = %v, want 1", msg["attachments"])
	}
}

func TestThreadFilesSendTaskWithFilesBusyQueuesDrafts(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "hang")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, nil) // no hooks: the queued delivery stays put

	turnID, err := d.StartTurn(ctx, "a1", "th1", "busy work")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	taskID, threadID, err := s.CreateTask(ctx, "a1", "queued task")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	id := stageDraft(t, f, "tf1", "nota.txt", "text/plain", []byte("hello attachment"))
	receipt, err := d.SendTaskWithFiles(ctx, "a1", taskID, "behind", []string{id}, "client-m1")
	if err != nil {
		t.Fatalf("SendTaskWithFiles busy: %v", err)
	}
	if receipt["messageId"] != "client-m1" {
		t.Fatalf("receipt messageId = %v, want the client id client-m1", receipt["messageId"])
	}
	deliveries, _ := receipt["deliveries"].([]any)
	if len(deliveries) != 1 {
		t.Fatalf("receipt = %+v, want one delivery", receipt)
	}
	delivery, _ := deliveries[0].(map[string]any)
	if delivery["status"] != "queued" || delivery["position"] != 1 {
		t.Fatalf("delivery = %+v, want queued at position 1", delivery)
	}
	deliveryID, _ := delivery["id"].(string)
	entry, ok := rt.Get(ctx, "a1", deliveryID)
	if !ok {
		t.Fatal("queued entry not found")
	}
	if len(entry.AttachmentDraftIDs) != 1 || entry.AttachmentDraftIDs[0] != id {
		t.Fatalf("entry drafts = %v, want [%s]", entry.AttachmentDraftIDs, id)
	}
	if len(entry.Attachments) != 1 {
		t.Fatalf("entry attachments = %v, want 1 summary", entry.Attachments)
	}
	if entry.ClientMessageID == nil || *entry.ClientMessageID != "client-m1" {
		t.Fatalf("entry clientMessageId = %v, want client-m1", entry.ClientMessageID)
	}
	if entry.ThreadID != threadID {
		t.Fatalf("entry thread = %q, want the task thread %q", entry.ThreadID, threadID)
	}
	var body map[string]any
	if err := json.Unmarshal(entry.Body, &body); err != nil {
		t.Fatalf("entry body: %v", err)
	}
	if drafts, _ := body["attachmentDraftIds"].([]any); len(drafts) != 1 || drafts[0] != id {
		t.Fatalf("entry body drafts = %v, want [%s]", body["attachmentDraftIds"], id)
	}

	if !d.Interrupt("a1") {
		t.Fatal("Interrupt = false, want true")
	}
	if result, err := d.Wait(ctx, "a1", turnID); err != nil || result.Status != StatusInterrupted {
		t.Fatalf("busy turn = %+v, %v; want interrupted", result, err)
	}
}

func TestThreadFilesSendErrors(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, s, f, "reply")
	ctx := context.Background()

	id := stageDraft(t, f, "tf1", "nota.txt", "text/plain", []byte("hello attachment"))
	if _, err := d.SendTaskWithFiles(ctx, "a1", "no-such-task", "hi", []string{id}, ""); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("unknown task err = %v, want ErrTaskNotFound", err)
	}
	if _, err := d.SendTaskWithFiles(ctx, "a1", "th1", "hi", []string{"nope"}, ""); !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("unknown draft err = %v, want ErrAttachmentNotFound", err)
	}
	// The refused sends started no turn: the agent is still idle.
	if _, _, _, err := d.SendMessage(ctx, "a1", "hi", 0); err != nil {
		t.Fatalf("agent should still be idle: %v", err)
	}
	if _, err := d.StartTaskWithFiles(ctx, "a1", "  ", nil, ""); !errors.Is(err, ErrInvalidText) {
		t.Fatalf("empty start text err = %v, want ErrInvalidText", err)
	}
	if _, err := d.SendTaskWithFiles(ctx, "a1", "th1", "  ", nil, ""); !errors.Is(err, ErrInvalidText) {
		t.Fatalf("empty send text err = %v, want ErrInvalidText", err)
	}
}

// threadFilesReplyFakeStore is the SQLStore plus the narrow reply
// seam: it records the reply-aware insert and delegates the persist
// to InsertMessageWithAttachments (the replyToMessageId JSON key is
// the coordinator store change; here the recording is the assertion).
type threadFilesReplyFakeStore struct {
	*teamapi.SQLStore
	mu          sync.Mutex
	calls       int
	replyTo     string
	text        string
	attachments []map[string]any
}

func (f *threadFilesReplyFakeStore) InsertMessageWithAttachmentsAndReplyTo(ctx context.Context, threadID, messageID, turnID, author, status, itemType, text string, attachments []map[string]any, replyToMessageID string) error {
	f.mu.Lock()
	f.calls++
	f.replyTo = replyToMessageID
	f.text = text
	f.attachments = attachments
	f.mu.Unlock()
	return f.SQLStore.InsertMessageWithAttachments(ctx, threadID, messageID, turnID, author, status, itemType, text, attachments)
}

func (f *threadFilesReplyFakeStore) snapshot() (calls int, replyTo, text string, attachments int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.replyTo, f.text, len(f.attachments)
}

// newThreadFilesReplyDriver is newTestDriverFiles over the reply fake.
func newThreadFilesReplyDriver(t *testing.T, store *threadFilesReplyFakeStore, f *files.Store, mode string) *Driver {
	t.Helper()
	log := &eventLog{}
	d := New(Options{
		Version: "test",
		WorkDir: t.TempDir(),
		Store:   store,
		Files:   f,
		Emit:    log.add,
		Logf:    t.Logf,
		NewClient: func() *acp.Client {
			c := acp.New(os.Args[0], "test")
			c.Stderr = io.Discard
			c.Env = []string{"GO_TURNS_ACP_STUB=1", "GO_TURNS_STUB_MODE=" + mode}
			return c
		},
	})
	t.Cleanup(d.Close)
	return d
}

// plainTurnStore exposes only the TurnStore surface (no optional
// seams such as the reply-aware insert): the unsupported-path tests
// use it to model a store without the seam.
type plainTurnStore struct{ TurnStore }

func TestThreadFilesSendTaskReplyUnsupportedWithoutSeam(t *testing.T) {
	s := testStore(t)
	f := files.New(t.TempDir())
	d, _ := newTestDriverFiles(t, plainTurnStore{TurnStore: s}, f, "reply") // TurnStore only: no reply seam
	ctx := context.Background()

	id := stageDraft(t, f, "tf1", "nota.txt", "text/plain", []byte("hello attachment"))
	_, err := d.SendTaskReply(ctx, "a1", "th1", "re", []string{id}, "m1", "")
	if !errors.Is(err, errThreadFilesReplyUnsupported) {
		t.Fatalf("reply err = %v, want the unsupported seam refusal", err)
	}
	var apiErr *teamapi.Error
	if !errors.As(err, &apiErr) || apiErr.Code != "unsupported" || apiErr.Status != 400 {
		t.Fatalf("reply err = %+v, want 400 unsupported", apiErr)
	}
	// The refusal started no turn and persisted nothing.
	if _, _, _, err := d.SendMessage(ctx, "a1", "hi", 0); err != nil {
		t.Fatalf("agent should still be idle: %v", err)
	}
}

func TestThreadFilesSendTaskReplyWithSeam(t *testing.T) {
	s := testStore(t)
	fake := &threadFilesReplyFakeStore{SQLStore: s}
	f := files.New(t.TempDir())
	d := newThreadFilesReplyDriver(t, fake, f, "reply")
	ctx := context.Background()

	id := stageDraft(t, f, "tf1", "nota.txt", "text/plain", []byte("hello attachment"))
	receipt, err := d.SendTaskReply(ctx, "a1", "th1", "replying", []string{id}, "m1", "")
	if err != nil {
		t.Fatalf("SendTaskReply: %v", err)
	}
	messageID, _ := receipt["messageId"].(string)
	deliveries, _ := receipt["deliveries"].([]any)
	if messageID == "" || len(deliveries) != 1 {
		t.Fatalf("receipt = %+v, want one completed delivery", receipt)
	}
	if delivery, _ := deliveries[0].(map[string]any); delivery["status"] != StatusCompleted {
		t.Fatalf("delivery = %+v, want completed", delivery)
	}
	calls, replyTo, text, atts := fake.snapshot()
	if calls != 1 || replyTo != "m1" || text != "replying" || atts != 1 {
		t.Fatalf("reply insert = calls %d to %q text %q atts %d, want 1/m1/replying/1", calls, replyTo, text, atts)
	}
	msg := persistedUserMessage(t, s, messageID)
	if msg["text"] != "replying" {
		t.Fatalf("persisted text = %v, want replying", msg["text"])
	}
	if got, _ := msg["attachments"].([]any); len(got) != 1 {
		t.Fatalf("persisted attachments = %v, want 1", msg["attachments"])
	}

	// Empty text is allowed when drafts are present, reply included.
	if _, err := d.SendTaskReply(ctx, "a1", "th1", "", []string{id}, "m2", ""); err != nil {
		t.Fatalf("SendTaskReply empty text with draft: %v", err)
	}
	if calls, replyTo, _, _ := fake.snapshot(); calls != 2 || replyTo != "m2" {
		t.Fatalf("second reply insert = calls %d to %q, want 2/m2", calls, replyTo)
	}
}

func TestThreadFilesSendTaskReplyBusyCarriesReplyTo(t *testing.T) {
	s := testStore(t)
	fake := &threadFilesReplyFakeStore{SQLStore: s}
	f := files.New(t.TempDir())
	d := newThreadFilesReplyDriver(t, fake, f, "hang")
	ctx := context.Background()
	rt := queue.NewRuntime(queue.NewMirror(nil))
	d.AttachQueue(rt, nil)

	turnID, err := d.StartTurn(ctx, "a1", "th1", "busy work")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	taskID, threadID, err := s.CreateTask(ctx, "a1", "queued task")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	id := stageDraft(t, f, "tf1", "nota.txt", "text/plain", []byte("hello attachment"))
	receipt, err := d.SendTaskReply(ctx, "a1", taskID, "behind reply", []string{id}, "m9", "cm-9")
	if err != nil {
		t.Fatalf("SendTaskReply busy: %v", err)
	}
	deliveries, _ := receipt["deliveries"].([]any)
	if len(deliveries) != 1 {
		t.Fatalf("receipt = %+v, want one delivery", receipt)
	}
	delivery, _ := deliveries[0].(map[string]any)
	if delivery["status"] != "queued" {
		t.Fatalf("delivery = %+v, want queued", delivery)
	}
	entry, ok := rt.Get(ctx, "a1", delivery["id"].(string))
	if !ok {
		t.Fatal("queued reply entry not found")
	}
	if entry.ReplyToMessageID == nil || *entry.ReplyToMessageID != "m9" {
		t.Fatalf("entry replyTo = %v, want m9", entry.ReplyToMessageID)
	}
	if len(entry.AttachmentDraftIDs) != 1 || entry.AttachmentDraftIDs[0] != id {
		t.Fatalf("entry drafts = %v, want [%s]", entry.AttachmentDraftIDs, id)
	}
	if entry.ThreadID != threadID {
		t.Fatalf("entry thread = %q, want %q", entry.ThreadID, threadID)
	}
	if calls, _, _, _ := fake.snapshot(); calls != 0 {
		t.Fatalf("reply inserts = %d while queued, want 0 (persist happens at replay)", calls)
	}

	if !d.Interrupt("a1") {
		t.Fatal("Interrupt = false, want true")
	}
	if result, err := d.Wait(ctx, "a1", turnID); err != nil || result.Status != StatusInterrupted {
		t.Fatalf("busy turn = %+v, %v; want interrupted", result, err)
	}
}
