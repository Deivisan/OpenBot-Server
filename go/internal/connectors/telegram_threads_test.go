package connectors

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// fakeMessagingThreads is a hermetic threads store: one stable link
// per key, with an error mode to exercise the fallback.
type fakeMessagingThreads struct {
	links        map[string]teamapi.MessagingLink
	calls        []teamapi.MessagingLinkInput
	err          error
	turnMessages map[string][]teamapi.MessageRow
}

func (f *fakeMessagingThreads) EnsureMessagingLink(_ context.Context, in teamapi.MessagingLinkInput) (teamapi.MessagingLink, error) {
	f.calls = append(f.calls, in)
	if f.err != nil {
		return teamapi.MessagingLink{}, f.err
	}
	key := in.ConnectionID + "|" + in.PlatformChannelID + "|" + in.ThreadKey
	if link, ok := f.links[key]; ok {
		return link, nil
	}
	link := teamapi.MessagingLink{
		LinkID:       "messaging-link-" + fmt.Sprint(len(f.links)+1),
		ThreadID:     "openbot-thread-" + fmt.Sprint(len(f.links)+1),
		ConnectionID: in.ConnectionID, AgentID: in.AgentID,
		PlatformChannelID: in.PlatformChannelID, ThreadKey: in.ThreadKey,
		IsDirect: in.IsDirect, Title: in.Title,
	}
	if f.links == nil {
		f.links = map[string]teamapi.MessagingLink{}
	}
	f.links[key] = link
	return link, nil
}

// TouchMessagingLink records the cursor on the stored link (Bun
// MessagingStore.touch): a later Ensure for the same key returns
// the link with the cursor, like the real store. An unknown link
// is a no-op, like the Bun bare UPDATE.
func (f *fakeMessagingThreads) TouchMessagingLink(_ context.Context, linkID, historyCursor string) error {
	for key, link := range f.links {
		if link.LinkID == linkID {
			link.HistoryCursor = &historyCursor
			f.links[key] = link
			return nil
		}
	}
	return nil
}

// TurnMessages returns the scripted messages of a turn, if any
// were registered under threadID+"|"+turnID.
func (f *fakeMessagingThreads) TurnMessages(_ context.Context, threadID, turnID string) ([]teamapi.MessageRow, error) {
	if f.turnMessages == nil {
		return nil, nil
	}
	return f.turnMessages[threadID+"|"+turnID], nil
}

// fakeThreadRunner records per-thread turn calls and answers with a
// scripted reply/status/error. It stands in for the turn driver
// (Registry.TurnRunnerToThread), which the daemon wires to
// turns.Driver.SendMessageToThread.
type fakeThreadRunner struct {
	calls  []threadCall
	reply  string
	status string
	turnID string
	err    error
}

type threadCall struct {
	agentID  string
	threadID string
	text     string
	draftIDs []string
}

func (f *fakeThreadRunner) run(_ context.Context, agentID, threadID, text string, draftIDs []string) (string, string, string, error) {
	f.calls = append(f.calls, threadCall{agentID: agentID, threadID: threadID, text: text, draftIDs: draftIDs})
	return f.turnID, f.reply, f.status, f.err
}

// newThreadedTelegramRegistry builds a registry with a linked
// Telegram chat (agent-1) plus the threads store and the
// thread-aware runner wired. The legacy TurnRunner stays wired too,
// so the tests can tell which runner served a message.
func newThreadedTelegramRegistry(t *testing.T, chatID string) (*Registry, *fakeTelegramCall, *fakeTurnRunner, *fakeMessagingThreads, *fakeThreadRunner) {
	t.Helper()
	r, fake, turns := newLinkedTelegramRegistry(t, chatID)
	threads := &fakeMessagingThreads{}
	threadRunner := &fakeThreadRunner{reply: "ok", status: "completed"}
	r.MessagingThreads = threads
	r.TurnRunnerToThread = threadRunner.run
	return r, fake, turns, threads, threadRunner
}

func TestTelegramThreadsTwoChatsTwoThreads(t *testing.T) {
	r, fake, turns, _, threadRunner := newThreadedTelegramRegistry(t, testTelegramChatID)
	ctx := context.Background()
	// A second chat on the same registry, same orchestrator.
	if err := r.LinkTelegramChat(ctx, testTelegramBotID, "111222333", "Chat B"); err != nil {
		t.Fatalf("LinkTelegramChat B: %v", err)
	}
	if err := r.SetOrchestrator(PlatformTelegram, "111222333", "agent-1"); err != nil {
		t.Fatalf("SetOrchestrator B: %v", err)
	}
	r.HandleTelegramDelivery(ctx, telegramDelivery(testTelegramChatID,
		telegramUpdateJSON(t, 1, map[string]any{
			"message": telegramMessage(testTelegramChatID, "private", 11, 555, "Deivi", "hello A"),
		})))
	r.HandleTelegramDelivery(ctx, telegramDelivery("111222333",
		telegramUpdateJSON(t, 2, map[string]any{
			"message": telegramMessage("111222333", "private", 12, 555, "Deivi", "hello B"),
		})))

	if len(threadRunner.calls) != 2 {
		t.Fatalf("thread turns = %d, want 2", len(threadRunner.calls))
	}
	if threadRunner.calls[0].threadID == threadRunner.calls[1].threadID {
		t.Fatalf("both chats ran on %q, want two different threads", threadRunner.calls[0].threadID)
	}
	if threadRunner.calls[0].text != "hello A" || threadRunner.calls[1].text != "hello B" {
		t.Fatalf("thread turns = %+v, want hello A / hello B", threadRunner.calls)
	}
	if len(turns.calls) != 0 {
		t.Fatalf("legacy turns = %d, want 0 (the thread runner serves everything)", len(turns.calls))
	}
	// Each reply went back to its own chat: a working post per chat,
	// each edited into its answer.
	sends := fake.callsFor("sendMessage")
	if len(sends) != 2 {
		t.Fatalf("sendMessage calls = %d, want 2 (working posts)", len(sends))
	}
	if len(fake.callsFor("editMessageText")) != 2 {
		t.Fatalf("editMessageText calls = %d, want 2 (replies edit the working posts)", len(fake.callsFor("editMessageText")))
	}
	for i, wantChat := range []string{testTelegramChatID, "111222333"} {
		params := sendMessageParams(t, sends[i])
		chatID, ok := params["chat_id"].(float64)
		if !ok || fmt.Sprint(int64(chatID)) != wantChat {
			t.Fatalf("send %d chat_id = %v, want %s", i, params["chat_id"], wantChat)
		}
	}
}

func TestTelegramThreadsSameChatSameThread(t *testing.T) {
	r, _, turns, _, threadRunner := newThreadedTelegramRegistry(t, testTelegramChatID)
	ctx := context.Background()
	for i, text := range []string{"first", "second"} {
		r.HandleTelegramDelivery(ctx, telegramDelivery(testTelegramChatID,
			telegramUpdateJSON(t, 10+i, map[string]any{
				"message": telegramMessage(testTelegramChatID, "private", 20+i, 555, "Deivi", text),
			})))
	}
	if len(threadRunner.calls) != 2 {
		t.Fatalf("thread turns = %d, want 2", len(threadRunner.calls))
	}
	if threadRunner.calls[0].threadID != threadRunner.calls[1].threadID {
		t.Fatalf("threads = %q vs %q, want the same thread for one chat",
			threadRunner.calls[0].threadID, threadRunner.calls[1].threadID)
	}
	if len(turns.calls) != 0 {
		t.Fatalf("legacy turns = %d, want 0", len(turns.calls))
	}
}

func TestTelegramThreadsForumTopicSeparateThread(t *testing.T) {
	r, _, _, threads, threadRunner := newThreadedTelegramRegistry(t, testTelegramGroup)
	ctx := context.Background()
	// A direct message and a forum-topic message in the same group
	// are different threads: "dm" vs "t<N>".
	r.HandleTelegramDelivery(ctx, telegramDelivery(testTelegramGroup,
		telegramUpdateJSON(t, 1, map[string]any{
			"message": telegramMessage(testTelegramGroup, "private", 31, 555, "Deivi", "hello dm"),
		})))
	topic := telegramMessage(testTelegramGroup, "group", 32, 555, "Deivi", "@testbot hello topic")
	topic["entities"] = []any{map[string]any{"type": "mention", "offset": 0, "length": 8}}
	topic["message_thread_id"] = 5
	topic["is_topic_message"] = true
	topic["chat"].(map[string]any)["is_forum"] = true
	r.HandleTelegramDelivery(ctx, telegramDelivery(testTelegramGroup,
		telegramUpdateJSON(t, 2, map[string]any{"message": topic})))
	if len(threadRunner.calls) != 2 {
		t.Fatalf("thread turns = %d, want 2 (dm + topic)", len(threadRunner.calls))
	}
	if threadRunner.calls[0].threadID == threadRunner.calls[1].threadID {
		t.Fatalf("dm and topic ran on %q, want two different threads", threadRunner.calls[0].threadID)
	}
	if len(threads.calls) != 2 || threads.calls[0].ThreadKey != "dm" || threads.calls[1].ThreadKey != "t5" {
		t.Fatalf("link keys = %+v, want dm then t5", threads.calls)
	}
	if threadRunner.calls[1].text != "hello topic" {
		t.Fatalf("topic turn text = %q, want %q", threadRunner.calls[1].text, "hello topic")
	}
}

func TestTelegramThreadsFallbackWithoutSeams(t *testing.T) {
	r, _, turns, _, _ := newThreadedTelegramRegistry(t, testTelegramChatID)
	ctx := context.Background()
	// No threads store: the legacy runner serves the message even
	// though a thread runner is wired.
	r.MessagingThreads = nil
	r.HandleTelegramDelivery(ctx, telegramDelivery(testTelegramChatID,
		telegramUpdateJSON(t, 1, map[string]any{
			"message": telegramMessage(testTelegramChatID, "private", 11, 555, "Deivi", "hello"),
		})))
	if len(turns.calls) != 1 || turns.calls[0].text != "hello" {
		t.Fatalf("legacy turns = %+v, want one turn with %q", turns.calls, "hello")
	}
}

func TestTelegramThreadsLinkFailureFallsBack(t *testing.T) {
	r, _, turns, threads, threadRunner := newThreadedTelegramRegistry(t, testTelegramChatID)
	threads.err = errors.New("store down")
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID,
		telegramUpdateJSON(t, 1, map[string]any{
			"message": telegramMessage(testTelegramChatID, "private", 11, 555, "Deivi", "hello"),
		})))
	// The lookup failed, but the message is still answered on the
	// legacy first-task-thread runner instead of being dropped.
	if len(turns.calls) != 1 {
		t.Fatalf("legacy turns = %d, want 1 (fallback)", len(turns.calls))
	}
	if len(threadRunner.calls) != 0 {
		t.Fatalf("thread turns = %d, want 0", len(threadRunner.calls))
	}
}

func TestTelegramThreadsOnlyThreadRunnerDropsWithoutLink(t *testing.T) {
	r, fake, _, threads, threadRunner := newThreadedTelegramRegistry(t, testTelegramChatID)
	threads.err = errors.New("store down")
	r.TurnRunner = nil // no legacy runner to fall back to
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID,
		telegramUpdateJSON(t, 1, map[string]any{
			"message": telegramMessage(testTelegramChatID, "private", 11, 555, "Deivi", "hello"),
		})))
	if len(threadRunner.calls) != 0 {
		t.Fatalf("thread turns = %d, want 0", len(threadRunner.calls))
	}
	if len(fake.callsFor("sendMessage")) != 0 {
		t.Fatalf("sendMessage calls = %d, want 0 (dropped, no reply)", len(fake.callsFor("sendMessage")))
	}
}

func TestTelegramLinkTitle(t *testing.T) {
	r := NewRegistry()
	conn := &MessagingConnection{WorkspaceID: testTelegramChatID, WorkspaceName: "Chat"}
	direct := &telegramInboundMessage{isDirect: true, authorName: "Deivi", text: "hi"}
	if got := r.telegramLinkTitle(conn, direct); got != "Deivi" {
		t.Fatalf("direct title = %q, want the author name", got)
	}
	group := &telegramInboundMessage{isDirect: false, authorName: "Deivi", text: "hello group"}
	if got := r.telegramLinkTitle(conn, group); got != "Chat · hello group" {
		t.Fatalf("group title = %q, want %q", got, "Chat · hello group")
	}
	long := &telegramInboundMessage{isDirect: false, authorName: "Deivi", text: strings.Repeat("x", 200)}
	if got := r.telegramLinkTitle(conn, long); got != "Chat · "+strings.Repeat("x", 80) {
		t.Fatalf("long title = %q, want the snippet cut at 80", got)
	}
	astral := &telegramInboundMessage{isDirect: false, authorName: "Deivi", text: strings.Repeat("😀", 100)}
	// 80 UTF-16 units = 40 astral chars, not 80 runes.
	if got := r.telegramLinkTitle(conn, astral); got != "Chat · "+strings.Repeat("😀", 40) {
		t.Fatalf("astral title = %q, want 40 emojis (80 UTF-16 units)", got)
	}
	nameless := &telegramInboundMessage{isDirect: false, authorName: "", text: ""}
	connNoName := &MessagingConnection{WorkspaceID: testTelegramChatID}
	if got := r.telegramLinkTitle(connNoName, nameless); got != "" {
		t.Fatalf("empty title = %q, want empty", got)
	}
}
