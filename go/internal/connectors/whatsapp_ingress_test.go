package connectors

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// whatsappDM builds an incoming DM from a contact.
func whatsappDM(chatNumber, authorNumber, messageID, text string) WhatsAppInboundMessage {
	return WhatsAppInboundMessage{
		MessageID:     messageID,
		ChatJID:       whatsappUserJID(chatNumber),
		AuthorNumber:  authorNumber,
		ContactNumber: chatNumber,
		AuthorName:    "Ana",
		Text:          text,
		Timestamp:     1700000000,
	}
}

// whatsappGroupMsg builds an incoming group message.
func whatsappGroupMsg(messageID, authorNumber, text string, mentionedMe bool) WhatsAppInboundMessage {
	return WhatsAppInboundMessage{
		MessageID:    messageID,
		ChatJID:      testWhatsAppGroupJID,
		IsGroup:      true,
		AuthorNumber: authorNumber,
		AuthorName:   "Ana",
		ChatSubject:  "Team group",
		Text:         text,
		Timestamp:    1700000000,
		MentionedMe:  mentionedMe,
	}
}

// whatsappFakeThreads is a mutex-guarded MessagingThreads: engine
// goroutines call it while the test reads the recorded inputs.
type whatsappFakeThreads struct {
	mu    sync.Mutex
	links map[string]teamapi.MessagingLink
	calls []teamapi.MessagingLinkInput
}

func (f *whatsappFakeThreads) EnsureMessagingLink(_ context.Context, in teamapi.MessagingLinkInput) (teamapi.MessagingLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, in)
	key := in.ConnectionID + "|" + in.PlatformChannelID + "|" + in.ThreadKey
	if link, ok := f.links[key]; ok {
		return link, nil
	}
	link := teamapi.MessagingLink{
		LinkID:            "messaging-link-" + in.ThreadKey,
		ThreadID:          "openbot-thread-" + in.ThreadKey,
		ConnectionID:      in.ConnectionID,
		AgentID:           in.AgentID,
		PlatformChannelID: in.PlatformChannelID,
		ThreadKey:         in.ThreadKey,
		IsDirect:          in.IsDirect,
		Title:             in.Title,
	}
	if f.links == nil {
		f.links = map[string]teamapi.MessagingLink{}
	}
	f.links[key] = link
	return link, nil
}

func (f *whatsappFakeThreads) TouchMessagingLink(_ context.Context, linkID, historyCursor string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for key, link := range f.links {
		if link.LinkID == linkID {
			link.HistoryCursor = &historyCursor
			f.links[key] = link
		}
	}
	return nil
}

func (f *whatsappFakeThreads) TurnMessages(_ context.Context, _, _ string) ([]teamapi.MessageRow, error) {
	return nil, nil
}

func (f *whatsappFakeThreads) snapshot() []teamapi.MessagingLinkInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]teamapi.MessagingLinkInput(nil), f.calls...)
}

// whatsappFakeThreadRunner records per-thread turns under a mutex
// (the Telegram lane's fakeThreadRunner is synchronous-only).
type whatsappFakeThreadRunner struct {
	mu     sync.Mutex
	calls  []threadCall
	reply  string
	turnID string
	err    error
}

func (f *whatsappFakeThreadRunner) run(_ context.Context, agentID, threadID, text string, draftIDs []string) (string, string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, threadCall{agentID: agentID, threadID: threadID, text: text, draftIDs: draftIDs})
	return f.turnID, f.reply, "completed", f.err
}

func (f *whatsappFakeThreadRunner) snapshot() []threadCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]threadCall(nil), f.calls...)
}

// whatsappFakeTurnRunner records legacy turns under a mutex.
type whatsappFakeTurnRunner struct {
	mu     sync.Mutex
	calls  []turnCall
	reply  string
	turnID string
	err    error
}

func (f *whatsappFakeTurnRunner) run(_ context.Context, agentID, text string, draftIDs []string) (string, string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, turnCall{agentID: agentID, text: text, draftIDs: draftIDs})
	return f.turnID, f.reply, "completed", f.err
}

func (f *whatsappFakeTurnRunner) snapshot() []turnCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]turnCall(nil), f.calls...)
}

// linkedWhatsAppEngine builds an engine with a linked dedicated
// number (ownNumber=false), an allowed contact + group, an
// orchestrator, and the fake threads/runner wired.
func linkedWhatsAppEngine(t *testing.T) (*WhatsAppEngine, *fakeWhatsAppTransport, *fakeWhatsAppSession, *whatsappFakeThreads, *whatsappFakeThreadRunner, *whatsappFakeTurnRunner) {
	t.Helper()
	threads := &whatsappFakeThreads{}
	threadRunner := &whatsappFakeThreadRunner{reply: "pong", turnID: "turn-1"}
	legacy := &whatsappFakeTurnRunner{reply: "pong", turnID: "turn-1"}
	engine, transport, _ := newFakeWhatsAppEngine(t, func(opts *WhatsAppEngineOptions, _ *fakeWhatsAppTransport) {
		opts.Threads = threads
		opts.TurnRunnerToThread = threadRunner.run
		opts.TurnRunner = legacy.run
	})
	session := linkWhatsApp(t, engine, transport, false)
	// The typed AddSender canonicalization asks the number registry;
	// the fake transport knows the test contact.
	transport.mu.Lock()
	transport.registered = append(transport.registered, testWhatsAppContact)
	transport.mu.Unlock()
	ctx := context.Background()
	if err := engine.AddSender(ctx, testWhatsAppNumber, WhatsAppSender{ID: testWhatsAppContact, Kind: "contact", Name: "Ana"}); err != nil {
		t.Fatalf("AddSender contact: %v", err)
	}
	if err := engine.AddSender(ctx, testWhatsAppNumber, WhatsAppSender{ID: testWhatsAppGroupJID, Kind: "group", Name: "Team group"}); err != nil {
		t.Fatalf("AddSender group: %v", err)
	}
	if err := engine.SetOrchestrator(testWhatsAppNumber, "agent-1"); err != nil {
		t.Fatalf("SetOrchestrator: %v", err)
	}
	return engine, transport, session, threads, threadRunner, legacy
}

func TestWhatsAppIngressDMToTurn(t *testing.T) {
	_, _, session, threads, threadRunner, legacy := linkedWhatsAppEngine(t)
	session.emitMessage(whatsappDM(testWhatsAppContact, testWhatsAppContact, "m1", "hello"))
	waitForWhatsApp(t, "thread turn", func() bool { return len(threadRunner.snapshot()) == 1 })
	call := threadRunner.snapshot()[0]
	if call.agentID != "agent-1" || call.text != "hello" {
		t.Fatalf("turn call = %+v, want agent-1 / hello", call)
	}
	if len(legacy.snapshot()) != 0 {
		t.Fatalf("legacy turns = %d, want 0 (thread runner serves)", len(legacy.snapshot()))
	}
	if len(threads.snapshot()) != 1 {
		t.Fatalf("link lookups = %d, want 1", len(threads.snapshot()))
	}
	link := threads.snapshot()[0]
	if link.ConnectionID != "whatsapp:"+testWhatsAppNumber ||
		link.AgentID != "agent-1" ||
		link.PlatformChannelID != whatsappUserJID(testWhatsAppContact) ||
		link.ThreadKey != "dm" || !link.IsDirect || link.Title != "Ana" {
		t.Fatalf("link input = %+v", link)
	}
	if call.threadID == "" {
		t.Fatal("turn ran without a thread id")
	}
	// The answer goes back to the chat; reactions mark the outcome.
	waitForWhatsApp(t, "answer posted", func() bool {
		for _, s := range session.sentSnapshot() {
			if s.text == "pong" {
				return true
			}
		}
		return false
	})
	for _, s := range session.sentSnapshot() {
		if s.text == "pong" && s.jid != whatsappUserJID(testWhatsAppContact) {
			t.Fatalf("answer jid = %q, want the contact chat", s.jid)
		}
	}
	waitForWhatsApp(t, "done reaction", func() bool {
		reactions := session.reactionSnapshot()
		return len(reactions) >= 2 && reactions[0].emoji == "👀" && reactions[len(reactions)-1].emoji == "✅"
	})
}

func TestWhatsAppIngressGroupAddressedAndQuoted(t *testing.T) {
	_, _, session, threads, threadRunner, _ := linkedWhatsAppEngine(t)

	// An unaddressed message in an allowed group gets no turn.
	session.emitMessage(whatsappGroupMsg("g1", testWhatsAppContact, "chat chat chat", false))
	time.Sleep(50 * time.Millisecond)
	if len(threadRunner.snapshot()) != 0 {
		t.Fatalf("unaddressed group message ran a turn: %+v", threadRunner.snapshot())
	}

	// A mention of us runs a turn on its own thread (thread key =
	// the message id) and the answer quotes the origin.
	session.emitMessage(whatsappGroupMsg("g2", testWhatsAppContact, "ping", true))
	waitForWhatsApp(t, "group turn", func() bool { return len(threadRunner.snapshot()) == 1 })
	if len(threads.snapshot()) != 1 || threads.snapshot()[0].ThreadKey != "g2" || threads.snapshot()[0].IsDirect {
		t.Fatalf("link keys = %+v, want one standalone group key g2", threads.snapshot())
	}
	waitForWhatsApp(t, "group answer", func() bool {
		for _, s := range session.sentSnapshot() {
			if s.text == "pong" {
				return true
			}
		}
		return false
	})
	for _, s := range session.sentSnapshot() {
		if s.text == "pong" && s.opts.QuoteMessageID != "g2" {
			t.Fatalf("group answer quote = %q, want g2", s.opts.QuoteMessageID)
		}
	}

	// A message in a non-allowed group never reaches an agent.
	other := whatsappGroupMsg("g3", testWhatsAppContact, "ping", true)
	other.ChatJID = "120363999999999999@g.us"
	session.emitMessage(other)
	time.Sleep(50 * time.Millisecond)
	if len(threadRunner.snapshot()) != 1 {
		t.Fatalf("non-allowed group ran a turn: %+v", threadRunner.snapshot())
	}
}

func TestWhatsAppIngressOwnNumberSelfChatOnly(t *testing.T) {
	threads := &whatsappFakeThreads{}
	threadRunner := &whatsappFakeThreadRunner{reply: "pong", turnID: "turn-1"}
	engine, transport, _ := newFakeWhatsAppEngine(t, func(opts *WhatsAppEngineOptions, _ *fakeWhatsAppTransport) {
		opts.Threads = threads
		opts.TurnRunnerToThread = threadRunner.run
	})
	session := linkWhatsApp(t, engine, transport, true)
	if err := engine.SetOrchestrator(testWhatsAppNumber, "agent-1"); err != nil {
		t.Fatalf("SetOrchestrator: %v", err)
	}
	// A stranger on an own-number account: ignored, no pairing code.
	session.emitMessage(whatsappDM(testWhatsAppStranger, testWhatsAppStranger, "s1", "hi"))
	time.Sleep(50 * time.Millisecond)
	if len(threadRunner.snapshot()) != 0 {
		t.Fatalf("own-number stranger ran a turn: %+v", threadRunner.snapshot())
	}
	for _, s := range session.sentSnapshot() {
		if strings.Contains(s.text, "Give the owner this code") {
			t.Fatalf("own-number stranger got a pairing code: %+v", s)
		}
	}
	// The self-chat reaches the agent.
	self := whatsappDM(testWhatsAppNumber, testWhatsAppNumber, "self1", "note to self")
	session.emitMessage(self)
	waitForWhatsApp(t, "self-chat turn", func() bool { return len(threadRunner.snapshot()) == 1 })
	if threadRunner.snapshot()[0].text != "note to self" {
		t.Fatalf("self-chat turn text = %q", threadRunner.snapshot()[0].text)
	}
}

func TestWhatsAppIngressPairingRequestFlow(t *testing.T) {
	engine, _, session, _, threadRunner, _ := linkedWhatsAppEngine(t)
	ctx := context.Background()
	stranger := whatsappDM(testWhatsAppStranger, testWhatsAppStranger, "p1", "hello?")
	stranger.AuthorName = "Bob"
	session.emitMessage(stranger)
	waitForWhatsApp(t, "pairing code sent", func() bool {
		for _, s := range session.sentSnapshot() {
			if strings.Contains(s.text, "Give the owner this code:") {
				return true
			}
		}
		return false
	})
	if len(threadRunner.snapshot()) != 0 {
		t.Fatalf("pairing stranger ran a turn: %+v", threadRunner.snapshot())
	}
	account := engine.Overview().Accounts[0]
	if len(account.PendingRequests) != 1 {
		t.Fatalf("pending requests = %+v, want 1", account.PendingRequests)
	}
	req := account.PendingRequests[0]
	if req.SenderID != testWhatsAppStranger || req.Name != "Bob" || len(req.Code) != 6 {
		t.Fatalf("pairing request = %+v", req)
	}
	codeText := ""
	for _, s := range session.sentSnapshot() {
		if strings.Contains(s.text, req.Code) {
			codeText = s.text
		}
	}
	if codeText == "" {
		t.Fatalf("no sent text carries the code %q: %+v", req.Code, session.sentSnapshot())
	}

	// A second message from the same stranger reuses the request
	// silently (no second code text).
	session.emitMessage(whatsappDM(testWhatsAppStranger, testWhatsAppStranger, "p2", "anyone there?"))
	time.Sleep(50 * time.Millisecond)
	codeSends := 0
	for _, s := range session.sentSnapshot() {
		if strings.Contains(s.text, "Give the owner this code:") {
			codeSends++
		}
	}
	if codeSends != 1 {
		t.Fatalf("pairing code sends = %d, want 1 (reuse stays silent)", codeSends)
	}

	// A wrong code answers 404 (the Bun whatsappRequestEnded shape).
	if err := engine.AnswerRequest(ctx, testWhatsAppNumber, "ZZZZZZ", true); err == nil {
		t.Fatal("wrong pairing code accepted")
	} else {
		var te *teamapi.Error
		if !errors.As(err, &te) || te.Code != "not_found" {
			t.Fatalf("wrong-code error = %v, want not_found", err)
		}
	}
	// Approving allows the sender and tells them so.
	if err := engine.AnswerRequest(ctx, testWhatsAppNumber, req.Code, true); err != nil {
		t.Fatalf("AnswerRequest approve: %v", err)
	}
	waitForWhatsApp(t, "pairing approved text", func() bool {
		for _, s := range session.sentSnapshot() {
			if s.text == "You can now send requests to this number." && s.jid == whatsappUserJID(testWhatsAppStranger) {
				return true
			}
		}
		return false
	})
	if got := engine.Overview().Accounts[0].PendingRequests; len(got) != 0 {
		t.Fatalf("pending after approve = %+v, want none", got)
	}
	// Now the sender's messages reach the agent.
	session.emitMessage(whatsappDM(testWhatsAppStranger, testWhatsAppStranger, "p3", "me again"))
	waitForWhatsApp(t, "approved sender turn", func() bool { return len(threadRunner.snapshot()) == 1 })
}

func TestWhatsAppIngressNoAgentAndLegacyFallback(t *testing.T) {
	legacy := &whatsappFakeTurnRunner{reply: "pong", turnID: "turn-1"}
	engine, transport, _ := newFakeWhatsAppEngine(t, func(opts *WhatsAppEngineOptions, _ *fakeWhatsAppTransport) {
		opts.TurnRunner = legacy.run // no threads store, no thread runner
	})
	session := linkWhatsApp(t, engine, transport, false)
	transport.mu.Lock()
	transport.registered = append(transport.registered, testWhatsAppContact)
	transport.mu.Unlock()
	ctx := context.Background()
	if err := engine.AddSender(ctx, testWhatsAppNumber, WhatsAppSender{ID: testWhatsAppContact, Kind: "contact", Name: "Ana"}); err != nil {
		t.Fatalf("AddSender: %v", err)
	}
	// No orchestrator: the no-agent text is posted, no turn runs.
	session.emitMessage(whatsappDM(testWhatsAppContact, testWhatsAppContact, "n1", "hi"))
	waitForWhatsApp(t, "no-agent text", func() bool {
		for _, s := range session.sentSnapshot() {
			if s.text == whatsappNoAgentText {
				return true
			}
		}
		return false
	})
	if len(legacy.snapshot()) != 0 {
		t.Fatalf("no-agent message ran a turn: %+v", legacy.snapshot())
	}
	// With an orchestrator but no threads wiring, the legacy runner
	// serves the message.
	if err := engine.SetOrchestrator(testWhatsAppNumber, "agent-1"); err != nil {
		t.Fatalf("SetOrchestrator: %v", err)
	}
	session.emitMessage(whatsappDM(testWhatsAppContact, testWhatsAppContact, "n2", "hi again"))
	waitForWhatsApp(t, "legacy turn", func() bool { return len(legacy.snapshot()) == 1 })
	if legacy.snapshot()[0].text != "hi again" {
		t.Fatalf("legacy turn text = %q", legacy.snapshot()[0].text)
	}
}

func TestWhatsAppIngressDedupAndOwnEcho(t *testing.T) {
	_, _, session, _, threadRunner, _ := linkedWhatsAppEngine(t)
	msg := whatsappDM(testWhatsAppContact, testWhatsAppContact, "d1", "once")
	session.emitMessage(msg)
	session.emitMessage(msg)
	waitForWhatsApp(t, "one turn", func() bool { return len(threadRunner.snapshot()) == 1 })
	time.Sleep(50 * time.Millisecond)
	if len(threadRunner.snapshot()) != 1 {
		t.Fatalf("duplicate delivery ran %d turns, want 1", len(threadRunner.snapshot()))
	}
	// An echo of our own post never turns.
	session.mu.Lock()
	session.ownPosts["echo1"] = true
	session.mu.Unlock()
	echo := whatsappDM(testWhatsAppContact, testWhatsAppContact, "echo1", "my own words")
	echo.FromMe = true
	session.emitMessage(echo)
	time.Sleep(50 * time.Millisecond)
	if len(threadRunner.snapshot()) != 1 {
		t.Fatalf("own echo ran a turn: %+v", threadRunner.snapshot())
	}
}

func TestWhatsAppIngressInboundFileRidesTurn(t *testing.T) {
	store := files.New(t.TempDir())
	threads := &whatsappFakeThreads{}
	threadRunner := &whatsappFakeThreadRunner{reply: "pong", turnID: "turn-1"}
	engine, transport, _ := newFakeWhatsAppEngine(t, func(opts *WhatsAppEngineOptions, tr *fakeWhatsAppTransport) {
		opts.Threads = threads
		opts.TurnRunnerToThread = threadRunner.run
		opts.Files = store
		tr.media["chat-ref"] = []byte("hello file")
	})
	session := linkWhatsApp(t, engine, transport, false)
	transport.mu.Lock()
	transport.registered = append(transport.registered, testWhatsAppContact)
	transport.mu.Unlock()
	ctx := context.Background()
	if err := engine.AddSender(ctx, testWhatsAppNumber, WhatsAppSender{ID: testWhatsAppContact, Kind: "contact", Name: "Ana"}); err != nil {
		t.Fatalf("AddSender: %v", err)
	}
	if err := engine.SetOrchestrator(testWhatsAppNumber, "agent-1"); err != nil {
		t.Fatalf("SetOrchestrator: %v", err)
	}
	msg := whatsappDM(testWhatsAppContact, testWhatsAppContact, "f1", "see attached")
	msg.Files = []WhatsAppInboundFile{{Ref: "chat-ref", Name: "note.txt", MimeType: "text/plain", Size: 10}}
	session.emitMessage(msg)
	waitForWhatsApp(t, "file turn", func() bool { return len(threadRunner.snapshot()) == 1 })
	call := threadRunner.snapshot()[0]
	if len(call.draftIDs) != 1 {
		t.Fatalf("draftIDs = %v, want one staged draft", call.draftIDs)
	}
	if call.text != "see attached" {
		t.Fatalf("turn text = %q, want the caption text", call.text)
	}
	draft, err := store.Resolve(call.draftIDs[0])
	if err != nil {
		t.Fatalf("staged draft does not resolve: %v", err)
	}
	data, err := os.ReadFile(draft.Path)
	if err != nil || string(data) != "hello file" {
		t.Fatalf("staged bytes = %q (%v), want hello file", data, err)
	}

	// A missing file stays a name and the turn still runs.
	msg2 := whatsappDM(testWhatsAppContact, testWhatsAppContact, "f2", "")
	msg2.Files = []WhatsAppInboundFile{{Ref: "missing-ref", Name: "gone.pdf", MimeType: "application/pdf", Size: 10}}
	session.emitMessage(msg2)
	waitForWhatsApp(t, "missing-file turn", func() bool { return len(threadRunner.snapshot()) == 2 })
	text2 := threadRunner.snapshot()[1].text
	if !strings.Contains(text2, "gone.pdf") || !strings.Contains(text2, "did not arrive") {
		t.Fatalf("missing-file turn text = %q, want the name + missing note", text2)
	}
	if len(threadRunner.snapshot()[1].draftIDs) != 0 {
		t.Fatalf("missing file produced drafts: %v", threadRunner.snapshot()[1].draftIDs)
	}
}

func TestWhatsAppOutboundSend(t *testing.T) {
	engine, _, session, _, _, _ := linkedWhatsAppEngine(t)
	ctx := context.Background()

	id, err := engine.Send(ctx, testWhatsAppNumber, OutgoingMessage{To: "+" + testWhatsAppContact, Text: "**hello** @5511911111111"})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if id == "" {
		t.Fatal("Send returned no id")
	}
	sent := session.sentSnapshot()
	last := sent[len(sent)-1]
	if last.jid != whatsappUserJID(testWhatsAppContact) {
		t.Fatalf("send jid = %q, want the normalized contact JID", last.jid)
	}
	if last.text != "_hello_ @5511911111111" {
		t.Fatalf("send text = %q, want the rendered text", last.text)
	}
	if len(last.opts.MentionJIDs) != 1 || last.opts.MentionJIDs[0] != whatsappUserJID(testWhatsAppContact) {
		t.Fatalf("mention jids = %v", last.opts.MentionJIDs)
	}

	if _, err := engine.Send(ctx, testWhatsAppNumber, OutgoingMessage{To: testWhatsAppGroupJID, Text: "group hi"}); err != nil {
		t.Fatalf("Send group: %v", err)
	}
	if _, err := engine.Send(ctx, testWhatsAppNumber, OutgoingMessage{To: "+" + testWhatsAppStranger, Text: "hi"}); err == nil {
		t.Fatal("send to a stranger accepted")
	} else {
		var te *teamapi.Error
		if !errors.As(err, &te) || te.Code != "unsupported" || te.Message != "place_not_allowed" {
			t.Fatalf("stranger send error = %v, want place_not_allowed", err)
		}
	}
	if _, err := engine.Send(ctx, "unknown-ws", OutgoingMessage{To: testWhatsAppContact, Text: "hi"}); err == nil {
		t.Fatal("send for an unknown workspace accepted")
	}
	if _, err := engine.Send(ctx, testWhatsAppNumber, OutgoingMessage{To: testWhatsAppContact, Text: "  "}); err == nil {
		t.Fatal("empty text accepted")
	}
	// A read-only group refuses sends.
	if err := engine.SetSenderReadOnly(testWhatsAppNumber, testWhatsAppGroupJID, true); err != nil {
		t.Fatalf("SetSenderReadOnly: %v", err)
	}
	if _, err := engine.Send(ctx, testWhatsAppNumber, OutgoingMessage{To: testWhatsAppGroupJID, Text: "hi"}); err == nil {
		t.Fatal("send to a read-only group accepted")
	} else {
		var te *teamapi.Error
		if !errors.As(err, &te) || te.Message != "place_read_only" {
			t.Fatalf("read-only send error = %v, want place_read_only", err)
		}
	}
}

func TestWhatsAppOutboundMedia(t *testing.T) {
	engine, _, session, _, _, _ := linkedWhatsAppEngine(t)
	ctx := context.Background()
	dir := t.TempDir()

	imagePath := filepath.Join(dir, "photo.png")
	if err := os.WriteFile(imagePath, []byte("\x89PNG fake"), 0o600); err != nil {
		t.Fatalf("write image: %v", err)
	}
	id, err := engine.SendMedia(ctx, testWhatsAppNumber, testWhatsAppContact, WhatsAppOutgoingFile{
		Path: imagePath, Name: "photo.png", Caption: "look",
	})
	if err != nil {
		t.Fatalf("SendMedia image: %v", err)
	}
	if id == "" {
		t.Fatal("SendMedia returned no id")
	}
	media := session.mediaSnapshot()
	if len(media) != 1 {
		t.Fatalf("media sends = %d, want 1", len(media))
	}
	sent := media[0]
	if sent.media.Kind != WhatsAppMediaImage || sent.media.MimeType != "image/png" || sent.media.Caption != "look" {
		t.Fatalf("image media = %+v", sent.media)
	}
	if string(sent.media.Data) != "\x89PNG fake" {
		t.Fatalf("image bytes = %q", sent.media.Data)
	}

	docPath := filepath.Join(dir, "report.pdf")
	if err := os.WriteFile(docPath, []byte("%PDF-fake"), 0o600); err != nil {
		t.Fatalf("write doc: %v", err)
	}
	if _, err := engine.SendMedia(ctx, testWhatsAppNumber, testWhatsAppContact, WhatsAppOutgoingFile{
		Path: docPath, Name: "report.pdf", MimeType: "application/pdf",
	}); err != nil {
		t.Fatalf("SendMedia document: %v", err)
	}
	sent = session.mediaSnapshot()[1]
	if sent.media.Kind != WhatsAppMediaDocument || sent.media.Name != "report.pdf" || sent.media.MimeType != "application/pdf" {
		t.Fatalf("document media = %+v", sent.media)
	}

	emptyPath := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatalf("write empty: %v", err)
	}
	if _, err := engine.SendMedia(ctx, testWhatsAppNumber, testWhatsAppContact, WhatsAppOutgoingFile{Path: emptyPath, Name: "empty.txt"}); err == nil {
		t.Fatal("empty media file accepted")
	}
	if _, err := engine.SendMedia(ctx, testWhatsAppNumber, testWhatsAppContact, WhatsAppOutgoingFile{
		Path: imagePath, Name: "photo.png", Caption: strings.Repeat("x", 1025),
	}); err == nil {
		t.Fatal("over-long caption accepted")
	}
}

func TestWhatsAppGroups(t *testing.T) {
	engine, transport, _, _, _, _ := linkedWhatsAppEngine(t)
	transport.mu.Lock()
	transport.groups = []WhatsAppGroup{
		{ID: "222@g.us", Name: "Zeta"},
		{ID: "111@g.us", Name: ""},
		{ID: "333@g.us", Name: "Alpha"},
	}
	transport.mu.Unlock()
	groups, err := engine.Groups(context.Background(), testWhatsAppNumber)
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if len(groups) != 3 {
		t.Fatalf("groups = %+v, want 3", groups)
	}
	// Sorted by name; the nameless group falls back to its id,
	// which sorts before letters in byte order.
	if groups[0].Name != "111@g.us" || groups[1].Name != "Alpha" || groups[2].Name != "Zeta" {
		t.Fatalf("groups order = %+v", groups)
	}
	if _, err := engine.Groups(context.Background(), "unknown-ws"); err == nil {
		t.Fatal("groups for an unknown workspace accepted")
	} else {
		var te *teamapi.Error
		if !errors.As(err, &te) || te.Code != "not_found" {
			t.Fatalf("unknown groups error = %v, want not_found", err)
		}
	}
}

func TestWhatsAppSenderAdmin(t *testing.T) {
	engine, _, session, _, threadRunner, _ := linkedWhatsAppEngine(t)
	ctx := context.Background()

	if err := engine.AddSender(ctx, testWhatsAppNumber, WhatsAppSender{ID: "x", Kind: "carrier-pigeon"}); err == nil {
		t.Fatal("bad sender kind accepted")
	}
	if err := engine.AddSender(ctx, testWhatsAppNumber, WhatsAppSender{ID: "011911111111", Kind: "contact", Name: "NoCC"}); err == nil {
		t.Fatal("number without country code accepted")
	}
	if err := engine.RemoveSender(testWhatsAppNumber, "nobody"); err == nil {
		t.Fatal("removing an unknown sender accepted")
	}
	if err := engine.SetSenderReadOnly(testWhatsAppNumber, "nobody", true); err == nil {
		t.Fatal("read-only on an unknown sender accepted")
	}

	// A read-only contact saves but never turns.
	if err := engine.SetSenderReadOnly(testWhatsAppNumber, testWhatsAppContact, true); err != nil {
		t.Fatalf("SetSenderReadOnly: %v", err)
	}
	session.emitMessage(whatsappDM(testWhatsAppContact, testWhatsAppContact, "ro1", "hi"))
	time.Sleep(50 * time.Millisecond)
	if len(threadRunner.snapshot()) != 0 {
		t.Fatalf("read-only contact ran a turn: %+v", threadRunner.snapshot())
	}
	if err := engine.SetSenderReadOnly(testWhatsAppNumber, testWhatsAppContact, false); err != nil {
		t.Fatalf("clear read-only: %v", err)
	}

	// Every-message group: an unaddressed message turns anyway.
	if err := engine.SetGroupEveryMessage(testWhatsAppNumber, testWhatsAppGroupJID, true); err != nil {
		t.Fatalf("SetGroupEveryMessage: %v", err)
	}
	session.emitMessage(whatsappGroupMsg("em1", testWhatsAppContact, "anyone?", false))
	waitForWhatsApp(t, "every-message turn", func() bool { return len(threadRunner.snapshot()) == 1 })
}

func TestWhatsAppRenderAndChunks(t *testing.T) {
	got := whatsAppText("**bold** and [link](https://example.com) and ![alt](https://img.example.com/x.png)")
	want := "_bold_ and link (https://example.com) and alt (https://img.example.com/x.png)"
	if got != want {
		t.Fatalf("rendered = %q, want %q", got, want)
	}
	got = whatsAppText("# Title\n\n* one\n`code **not bold**`")
	if got != "*Title*\n\n• one\n`code **not bold**`" {
		t.Fatalf("rendered block = %q", got)
	}
	long := strings.Repeat("word ", 1200)
	chunks := whatsAppChunks(long)
	if len(chunks) < 2 {
		t.Fatalf("long text chunks = %d, want >=2", len(chunks))
	}
	for i, chunk := range chunks {
		if utf16Len(chunk) > whatsappTextLimit {
			t.Fatalf("chunk %d = %d units, want <= %d", i, utf16Len(chunk), whatsappTextLimit)
		}
	}
	// Mentions are extracted outside code spans only.
	mentions := whatsappMentionJIDs("hi @5511911111111 and `@5511922222222`")
	if len(mentions) != 1 || mentions[0] != whatsappUserJID(testWhatsAppContact) {
		t.Fatalf("mentions = %v", mentions)
	}
}

func TestWhatsAppNumberFormsAndMasking(t *testing.T) {
	forms := whatsappNumberForms("5511987654321")
	if len(forms) != 2 || forms[0] != "5511987654321" || forms[1] != "551187654321" {
		t.Fatalf("brazil forms = %v", forms)
	}
	forms = whatsappNumberForms("5215512345678")
	if len(forms) != 2 || forms[1] != "525512345678" {
		t.Fatalf("mexico forms = %v", forms)
	}
	if got := whatsappMaskedNumber("5511987654321"); got != "+•••••••••4321" {
		t.Fatalf("masked = %q", got)
	}
	if !whatsappLacksCountryCode("0119") || whatsappLacksCountryCode("55119") {
		t.Fatal("lacksCountryCode wrong")
	}
}
