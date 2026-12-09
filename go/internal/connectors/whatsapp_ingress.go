package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// WhatsApp ingress + outbound — messages arriving on a linked
// session become turns of the number's orchestrator agent and their
// answers go back out the same session (Bun whatsapp-transport.ts +
// whatsapp-events.ts whatsAppInbound + the #receive/#activity paths
// of messaging-service.ts + WhatsAppAdapter in whatsapp-driver.ts,
// fork pin e65d5921e7).
//
// The adapter (whatsapp_transport.go) normalizes each Baileys
// WAMessage into a WhatsAppInboundMessage; the policy lives here:
// dedup (last 2_000 per number), own-echo drop, the sender rules
// (whatsapp-senders.ts senderDecision, ported below), the group
// addressing gate (mention of us, reply to our post, an
// every-message group, or a reply on a known thread), pairing
// requests for unknown contacts on a dedicated number, then the
// turn on the chat's link thread (MessagingThreads) with the usual
// Registry fallbacks (first task thread, busy text, reactions).
//
// Go differences, all documented where they bite:
//   - No saved-history archive (Bun WhatsAppArchive, 90 days): the
//     "save"/history-only decisions drop the message instead of
//     archiving it, and the turn carries no earlier-messages prompt
//     context (the quoted message still rides as the reply section).
//     Bun also debounces rapid text-only messages into one turn
//     (1.5s); the engine delivers each message as its own turn.
//   - No working status post: Bun posts/edits a status message per
//     turn (subject to the account's workingMessage flag and the
//     14-minute edit window). The engine reacts 👀 on accept and
//     posts the answer as fresh messages; the edit-existing lane is
//     a follow-up adapter surface.
//   - Text-menu actions (Bun: reply 1/2 to approve, "stop" to stop,
//     resolved against the menu the adapter remembers) are not
//     resolved here: approval cards over WhatsApp need the menu
//     registry the Telegram/Slack/Discord lanes share, wired by the
//     coordinator. A "1"/"stop" text is an ordinary message today.
//   - The ambient messaging-memory turn slot (Registry) is not
//     entered: the engine has no Registry. Coordinator wiring note.
//   - Inbound files download through the session seam into drafts
//     (caps: 10 files, 100 MiB/file, 250 MiB total — the shared Bun
//     attachment limits the Telegram lane enforces). Without a file
//     store they stay names in the text.

// whatsappRecentMessages is the transport dedup window (Bun
// RECENT_MESSAGES = 2_000 in whatsapp-transport.ts).
const whatsappRecentMessages = 2000

// whatsappDirectThread is the DM thread key (Bun
// WHATSAPP_DIRECT_THREAD).
const whatsappDirectThread = "dm"

// whatsappReactions are the driver status reactions (Bun REACTIONS
// in whatsapp-driver.ts).
var whatsappReactions = map[string]string{
	"received": "👀",
	"done":     "✅",
	"failed":   "❌",
	"stopped":  "🫡",
}

// whatsappMediaBytesLimit is the outbound file cap (Bun
// WHATSAPP_FILE_BYTES_LIMIT = 64 MiB); the caption limit is
// WHATSAPP_CAPTION_LIMIT = 1_024.
const (
	whatsappMediaBytesLimit = 64 * 1024 * 1024
	whatsappCaptionLimit    = 1024
)

// whatsappTextLimit is the per-message chunk size in UTF-16 units
// (Bun WHATSAPP_TEXT_LIMIT = 4_000 in whatsapp-render.ts).
const whatsappTextLimit = 4000

// onSessionMessage is the transport ingress entry point (Bun
// WhatsAppTransport.#read): dedup, sender decision, addressing
// gate, then pairing or a turn. It runs on the adapter's goroutine:
// it only locks and decides synchronously; sends and turns run on
// tracked engine goroutines.
func (e *WhatsAppEngine) onSessionMessage(link *whatsAppRunningLink, msg WhatsAppInboundMessage) {
	if msg.MessageID == "" || msg.ChatJID == "" {
		return
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	acc := e.accounts[link.boundWorkspaceID]
	if acc == nil || !acc.enabled {
		e.mu.Unlock()
		return
	}
	if acc.rememberMessageLocked(msg.ChatJID + ":" + msg.MessageID) {
		e.mu.Unlock()
		return
	}
	// Snapshot the decision inputs under the lock; the session calls
	// (IsOwnPost) and sends run unlocked.
	isOwnPost := false
	if msg.FromMe && acc.session != nil {
		isOwnPost = acc.session.IsOwnPost(msg.MessageID)
	}
	decision := e.senderDecisionLocked(acc, msg)
	var replyToOwnPost bool
	if msg.Quoted != nil && msg.Quoted.MessageID != "" && acc.session != nil {
		replyToOwnPost = acc.session.IsOwnPost(msg.Quoted.MessageID)
	}
	everyMessage := msg.IsGroup && acc.everyMessage[msg.ChatJID] && !acc.readOnly[msg.ChatJID]
	workspaceID := acc.workspaceID
	e.mu.Unlock()

	if isOwnPost {
		return
	}
	switch decision {
	case whatsappDecisionIgnore, whatsappDecisionSave:
		// Save-only is the archive lane (not built, see header).
		return
	case whatsappDecisionPair:
		e.dispatchWhatsApp(func() { e.sendPairingCode(acc, workspaceID, msg) })
		return
	}
	// allow: the group addressing gate (Bun requiresLink/addressed).
	if msg.IsGroup && !msg.MentionedMe && !replyToOwnPost && !everyMessage &&
		(msg.Quoted == nil || msg.Quoted.ThreadKey == "") {
		return
	}
	e.dispatchWhatsApp(func() { e.receiveWhatsAppMessage(workspaceID, msg) })
}

// rememberMessageLocked records one dedup key, reporting whether it
// was already seen. Call with e.mu held.
func (acc *whatsappAccountState) rememberMessageLocked(key string) bool {
	if acc.seen == nil {
		acc.seen = map[string]struct{}{}
	}
	if _, ok := acc.seen[key]; ok {
		return true
	}
	acc.seen[key] = struct{}{}
	acc.seenOrder = append(acc.seenOrder, key)
	if len(acc.seenOrder) > whatsappRecentMessages {
		delete(acc.seen, acc.seenOrder[0])
		acc.seenOrder = acc.seenOrder[1:]
	}
	return false
}

// whatsappSenderDecision is the engine's sender verdict (Bun
// SenderDecision).
type whatsappSenderDecision int

const (
	whatsappDecisionAllow whatsappSenderDecision = iota
	whatsappDecisionPair
	whatsappDecisionSave
	whatsappDecisionIgnore
)

// senderDecisionLocked applies the Bun sender rules
// (whatsapp-senders.ts senderDecision) to one inbound message.
// Call with e.mu held.
//
// Facts (Bun SenderFacts): a self-chat (the owner writing to their
// own number) always allows; fromMe in an allowed chat saves (the
// owner wrote from the phone — history only, never a turn); a
// group allows only when allowed (read-only groups save); a DM
// allows an allowed contact (read-only saves), pairs an unknown
// contact on a dedicated number, and ignores everything on an
// own-number account (nobody else is let in), as well as authors
// whose number never resolved.
func (e *WhatsAppEngine) senderDecisionLocked(acc *whatsappAccountState, msg WhatsAppInboundMessage) whatsappSenderDecision {
	own := acc.workspaceID
	isSelfChat := !msg.IsGroup && (whatsappNumberOfJID(msg.ChatJID) == own || msg.ChatJID == whatsappUserJID(own))
	if isSelfChat {
		return whatsappDecisionAllow
	}
	allowedGroup := msg.IsGroup && acc.allowedGroupLocked(msg.ChatJID)
	contactNumber := msg.ContactNumber
	if contactNumber == "" && !msg.IsGroup {
		contactNumber = msg.AuthorNumber
	}
	allowedContact := !msg.IsGroup && contactNumber != "" && e.allowsContactLocked(acc, contactNumber)
	if msg.FromMe {
		if allowedGroup || allowedContact {
			return whatsappDecisionSave
		}
		return whatsappDecisionIgnore
	}
	if msg.IsGroup {
		if !allowedGroup {
			return whatsappDecisionIgnore
		}
		if acc.readOnly[msg.ChatJID] {
			return whatsappDecisionSave
		}
		return whatsappDecisionAllow
	}
	if msg.AuthorNumber != "" && e.allowsContactLocked(acc, msg.AuthorNumber) {
		if e.readOnlyContactLocked(acc, msg.AuthorNumber) {
			return whatsappDecisionSave
		}
		return whatsappDecisionAllow
	}
	if acc.ownNumber || msg.AuthorNumber == "" {
		return whatsappDecisionIgnore
	}
	return whatsappDecisionPair
}

func (e *WhatsAppEngine) allowsContactLocked(acc *whatsappAccountState, number string) bool {
	for _, form := range whatsappNumberForms(number) {
		if _, ok := acc.allowedSenderNameLocked(form); ok {
			return true
		}
	}
	return false
}

func (e *WhatsAppEngine) readOnlyContactLocked(acc *whatsappAccountState, number string) bool {
	for _, form := range whatsappNumberForms(number) {
		if acc.readOnly[form] {
			return true
		}
	}
	return false
}

// allowedSenderNameLocked returns the saved sender with this id
// (any kind), for rule lookups. Call with e.mu held.
func (acc *whatsappAccountState) allowedSenderNameLocked(id string) (WhatsAppSender, bool) {
	for _, sender := range acc.allowedSenders {
		if sender.ID == id {
			return sender, true
		}
	}
	return WhatsAppSender{}, false
}

// sendPairingCode mints/reuses the sender's pairing request and
// texts the code once (Bun WhatsAppTransport.#pair: only a created
// request sends; a reused code stays silent).
func (e *WhatsAppEngine) sendPairingCode(acc *whatsappAccountState, workspaceID string, msg WhatsAppInboundMessage) {
	e.mu.Lock()
	if e.closed || e.accounts[workspaceID] != acc || acc.ownNumber || !acc.enabled || msg.AuthorNumber == "" {
		e.mu.Unlock()
		return
	}
	req, created := e.requestPairing(acc, msg.AuthorNumber, msg.AuthorName)
	if req == nil || !created {
		e.mu.Unlock()
		return
	}
	code := req.Code
	session := acc.session
	e.mu.Unlock()
	if session == nil {
		return
	}
	text := fmt.Sprintf(whatsappPairingCodeTextFmt, code)
	if _, err := session.SendText(e.ctx, msg.ChatJID, text, WhatsAppSendOptions{}); err != nil && e.logf != nil {
		e.logf("connectors: whatsapp pairing code send failed: %v", err)
	}
}

// receiveWhatsAppMessage runs one allowed inbound message through
// the orchestrator agent and posts the answer (Bun #receive for
// WhatsApp). It runs on a tracked engine goroutine: the turn blocks
// for the agent, and the reactions/answer go through the session.
func (e *WhatsAppEngine) receiveWhatsAppMessage(workspaceID string, msg WhatsAppInboundMessage) {
	ctx := e.ctx
	e.mu.Lock()
	acc := e.accounts[workspaceID]
	if acc == nil || !acc.enabled || e.closed {
		e.mu.Unlock()
		return
	}
	session := acc.session
	agentID := acc.orchestratorID
	everyMessage := msg.IsGroup && acc.everyMessage[msg.ChatJID] && !acc.readOnly[msg.ChatJID]
	linkThreadKey := whatsappThreadKey(msg, everyMessage)
	e.mu.Unlock()

	statusReactionsOn := e.whatsappStatusReactionsEnabled(ctx, workspaceID)
	react := func(reaction string, on bool) {
		if !statusReactionsOn || session == nil || msg.MessageID == "" {
			return
		}
		emoji := whatsappReactions[reaction]
		if !on {
			emoji = ""
		}
		if err := session.React(ctx, msg.ChatJID, msg.MessageID, emoji); err != nil && e.logf != nil {
			e.logf("connectors: whatsapp react %s failed: %v", reaction, err)
		}
	}
	if session == nil {
		e.logf2("connectors: whatsapp message for ws=%s dropped: no session", workspaceID)
		return
	}
	if agentID == "" {
		_, _ = session.SendText(ctx, msg.ChatJID, whatsappNoAgentText, WhatsAppSendOptions{})
		return
	}
	if e.turnRunner == nil && e.turnToThread == nil {
		e.logf2("connectors: whatsapp message for ws=%s dropped: no turn runner wired", workspaceID)
		return
	}

	text := strings.TrimSpace(msg.Text)
	if text == "" && len(msg.Files) > 0 {
		names := make([]string, 0, len(msg.Files))
		for _, f := range msg.Files {
			names = append(names, strings.ReplaceAll(strings.TrimSpace(f.Name), "\n", " "))
		}
		text = "(Attached files: " + strings.Join(names, ", ") + ")"
	}
	react("received", true)

	draftIDs, skipped := e.whatsappDownloadFiles(ctx, session, msg.Files)
	if note := missingFilesNote(skipped); note != "" {
		if text != "" {
			text = text + "\n\n" + note
		} else {
			text = note
		}
	}

	// The quoted message rides the reply section of the prompt
	// context (earlier messages need the archive lane, see header).
	var replyTo *turnContextMessage
	if msg.Quoted != nil && (msg.Quoted.Text != "" || len(msg.Files) > 0) {
		sentAt := ""
		if msg.Quoted.Timestamp != 0 {
			sentAt = turnContextTime(msg.Quoted.Timestamp)
		}
		replyTo = &turnContextMessage{
			id: msg.Quoted.MessageID, authorName: msg.Quoted.AuthorName,
			text: msg.Quoted.Text, sentAt: sentAt,
		}
	}
	text = turnContextText(nil, replyTo, text)

	threadID, link := e.whatsappThreadFor(ctx, workspaceID, agentID, msg, linkThreadKey)

	var run func(ctx context.Context) (string, string, error)
	if threadID != "" && e.turnToThread != nil {
		run = func(ctx context.Context) (string, string, error) {
			turnID, reply, _, err := e.turnToThread(ctx, agentID, threadID, text, draftIDs)
			return turnID, reply, err
		}
	} else if e.turnRunner != nil {
		run = func(ctx context.Context) (string, string, error) {
			turnID, reply, _, err := e.turnRunner(ctx, agentID, text, draftIDs)
			return turnID, reply, err
		}
	} else {
		e.logf2("connectors: whatsapp message for ws=%s dropped: no thread and no turn runner", workspaceID)
		react("failed", true)
		return
	}

	working := e.StartWhatsAppWorkingIngress(ctx, workspaceID, msg)
	defer working.Clear(ctx)
	turnID, reply, err := run(ctx)
	if !errTelegramTurnBusy(err) && link != nil {
		// The turn started (anything but busy): the cursor advances
		// to this message, like the other transports.
		e.advanceWhatsAppCursor(ctx, link, msg.MessageID)
	}
	if err != nil {
		if errTelegramTurnBusy(err) {
			_, _ = session.SendText(ctx, msg.ChatJID, telegramBusyText, WhatsAppSendOptions{})
		} else if errTelegramTurnInterrupted(err) {
			working.FinishStopped(ctx)
			react("stopped", true)
			return
		} else {
			e.logf2("connectors: whatsapp turn for ws=%s failed: %v", workspaceID, err)
		}
		react("failed", true)
		return
	}

	answerFiles := e.whatsappAnswerFiles(ctx, threadID, turnID)
	posted := false
	if strings.TrimSpace(reply) != "" {
		if err := e.postWhatsAppAnswer(ctx, session, msg, reply); err != nil {
			e.logf2("connectors: whatsapp answer for ws=%s failed: %v", workspaceID, err)
			react("failed", true)
			return
		}
		posted = true
	}
	if len(answerFiles) > 0 {
		var skippedNames []string
		for _, file := range answerFiles {
			if _, err := e.sendMediaFile(ctx, session, msg.ChatJID, file, ""); err != nil {
				skippedNames = append(skippedNames, file.Name)
			}
		}
		if len(skippedNames) > 0 {
			_, _ = session.SendText(ctx, msg.ChatJID, messagingFilesSkippedText(skippedNames), WhatsAppSendOptions{})
		}
		posted = true
	}
	if posted {
		react("done", true)
	}
}

// whatsappThreadKey computes the link thread of a message (Bun
// threadKey in whatsapp-events.ts): "dm" for DMs and every-message
// groups, the quoted message's thread for replies on a known
// thread, else the message id (a standalone group thread).
func whatsappThreadKey(msg WhatsAppInboundMessage, everyMessage bool) string {
	if !msg.IsGroup {
		return whatsappDirectThread
	}
	if msg.Quoted != nil && msg.Quoted.ThreadKey != "" {
		return msg.Quoted.ThreadKey
	}
	if everyMessage {
		return whatsappDirectThread
	}
	return msg.MessageID
}

// whatsappThreadFor resolves the chat's link thread (Bun
// MessagingThreads.ensureLink). It returns ("", nil) when the store
// or the per-thread runner is not wired, or the lookup fails — the
// caller falls back to the legacy runner.
func (e *WhatsAppEngine) whatsappThreadFor(ctx context.Context, workspaceID, agentID string, msg WhatsAppInboundMessage, threadKey string) (string, *teamapi.MessagingLink) {
	if e.threads == nil || e.turnToThread == nil {
		return "", nil
	}
	link, err := e.threads.EnsureMessagingLink(ctx, teamapi.MessagingLinkInput{
		ConnectionID:      messagingConnectionID(Platform("whatsapp"), workspaceID),
		AgentID:           agentID,
		PlatformChannelID: msg.ChatJID,
		ThreadKey:         threadKey,
		IsDirect:          !msg.IsGroup,
		Title:             whatsappLinkTitle(msg),
	})
	if err != nil {
		e.logf2("connectors: whatsapp link for ws=%s chat=%s failed, using the first task thread: %v", workspaceID, msg.ChatJID, err)
		return "", nil
	}
	return link.ThreadID, &link
}

// whatsappLinkTitle is the link thread title (Bun: the author in a
// DM, "<place> · <first 80 chars>" in a group, capped at 256 UTF-16
// units). The place is the group subject the adapter resolved.
func whatsappLinkTitle(msg WhatsAppInboundMessage) string {
	var title string
	if !msg.IsGroup {
		title = msg.AuthorName
	} else {
		snippet := truncateUTF16(strings.TrimSpace(msg.Text), 80)
		if msg.ChatSubject != "" && snippet != "" {
			title = msg.ChatSubject + " · " + snippet
		} else if msg.ChatSubject != "" {
			title = msg.ChatSubject
		} else {
			title = msg.AuthorName
		}
	}
	return truncateUTF16(title, 256)
}

// advanceWhatsAppCursor persists the link history cursor after a
// turn started (the engine's copy of Registry.advanceMessagingCursor,
// which is bound to the Registry).
func (e *WhatsAppEngine) advanceWhatsAppCursor(ctx context.Context, link *teamapi.MessagingLink, cursor string) {
	if e.threads == nil || link == nil || link.LinkID == "" || cursor == "" {
		return
	}
	if err := e.threads.TouchMessagingLink(ctx, link.LinkID, cursor); err != nil && e.logf != nil {
		e.logf("connectors: whatsapp history cursor for link=%s failed: %v", link.LinkID, err)
	}
}

// whatsappDownloadFiles downloads inbound files into attachment
// drafts (Bun #download, own files only — the WhatsApp lane has no
// quoted/earlier file groups beyond the quoted message's own files,
// which ride in msg.Files already when the adapter merges them).
// Caps match the shared Bun attachment limits. Without a file store
// the download is skipped entirely (names only, degraded mode).
func (e *WhatsAppEngine) whatsappDownloadFiles(ctx context.Context, session WhatsAppLinkSession, inbound []WhatsAppInboundFile) (draftIDs []string, skipped []missingFile) {
	if len(inbound) == 0 || e.files == nil || session == nil {
		return nil, nil
	}
	var total int64
	for i, file := range inbound {
		if len(draftIDs) >= telegramAttachmentMaxFiles {
			skipped = append(skipped, missingFile{file.Name, fmt.Sprintf("more than %d files", telegramAttachmentMaxFiles), i})
			continue
		}
		if file.Size > telegramAttachmentFileBytes || total+file.Size > telegramAttachmentTotalBytes {
			skipped = append(skipped, missingFile{file.Name, "too large", i})
			continue
		}
		maxBytes := int64(telegramAttachmentFileBytes)
		if remaining := telegramAttachmentTotalBytes - total; remaining < maxBytes {
			maxBytes = remaining
		}
		data, err := session.DownloadMedia(ctx, file.Ref, maxBytes)
		if err != nil || len(data) == 0 {
			if err == nil {
				err = errors.New("empty media payload")
			}
			e.logf2("connectors: whatsapp download for %s failed: %v", file.Name, err)
			skipped = append(skipped, missingFile{file.Name, "the download failed; the sender can send it again", i})
			continue
		}
		if int64(len(data)) > maxBytes {
			skipped = append(skipped, missingFile{file.Name, "too large", i})
			continue
		}
		id, reason := e.stageWhatsAppDownload(data, file)
		if reason != "" {
			skipped = append(skipped, missingFile{file.Name, reason, i})
			continue
		}
		draftIDs = append(draftIDs, id)
		total += int64(len(data))
	}
	return draftIDs, skipped
}

// stageWhatsAppDownload writes one downloaded payload to a temp file
// and stages it as a draft (the Telegram lane's staging shape: the
// untrusted file name never reaches a path).
func (e *WhatsAppEngine) stageWhatsAppDownload(data []byte, file WhatsAppInboundFile) (string, string) {
	const failed = "the download failed; the sender can send it again"
	tmp, err := os.CreateTemp("", "whatsapp-download-*")
	if err != nil {
		e.logf2("connectors: whatsapp staging for %s failed: %v", file.Name, err)
		return "", failed
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", failed
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", failed
	}
	summary, fault := e.files.SaveAttachment(files.Staged{
		Path: tmpPath, Name: file.Name, Mime: file.MimeType, Size: uint64(len(data)),
	}, file.Name, file.MimeType)
	if fault != nil {
		_ = os.Remove(tmpPath)
		e.logf2("connectors: whatsapp staging for %s failed: %v", file.Name, fault)
		return "", failed
	}
	id, _ := summary["id"].(string)
	if id == "" {
		return "", failed
	}
	return id, ""
}

// whatsappAnswerFiles collects the files the turn's assistant
// messages carry (Bun #finished), the engine's copy of
// Registry.answerFiles (bound to the Registry there).
func (e *WhatsAppEngine) whatsappAnswerFiles(ctx context.Context, threadID, turnID string) []messagingAnswerFile {
	if e.threads == nil || e.files == nil || threadID == "" || turnID == "" {
		return nil
	}
	rows, err := e.threads.TurnMessages(ctx, threadID, turnID)
	if err != nil {
		e.logf2("connectors: whatsapp answer files for thread=%s turn=%s: %v", threadID, turnID, err)
		return nil
	}
	var out []messagingAnswerFile
	for _, row := range rows {
		if row.Author == "user" || row.MessageJSON == "" {
			continue
		}
		var msg struct {
			Attachments []struct {
				ID string `json:"id"`
			} `json:"attachments"`
		}
		if err := json.Unmarshal([]byte(row.MessageJSON), &msg); err != nil {
			continue
		}
		for _, attachment := range msg.Attachments {
			if attachment.ID == "" {
				continue
			}
			draft, err := e.files.Resolve(attachment.ID)
			if err != nil {
				continue
			}
			out = append(out, messagingAnswerFile{Path: draft.Path, Name: draft.Name, MIMEType: draft.Mime})
		}
	}
	return out
}

// postWhatsAppAnswer sends the turn reply: rendered to WhatsApp
// text, chunked at the WhatsApp limit, quoting the origin message
// in groups and in the self-chat (Bun postAnswer with the target's
// replyThreadId quote).
func (e *WhatsAppEngine) postWhatsAppAnswer(ctx context.Context, session WhatsAppLinkSession, msg WhatsAppInboundMessage, reply string) error {
	chunks := whatsAppChunks(reply)
	quoteID := ""
	if msg.IsGroup {
		quoteID = msg.MessageID
	}
	for i, chunk := range chunks {
		opts := WhatsAppSendOptions{MentionJIDs: whatsappMentionJIDs(chunk)}
		if i == 0 {
			opts.QuoteMessageID = quoteID
		}
		if _, err := session.SendText(ctx, msg.ChatJID, chunk, opts); err != nil {
			return err
		}
	}
	return nil
}

// Send delivers a WhatsApp message for an account (the
// WhatsAppService.Send shape, so the coordinator can point
// channels/routes at it): the destination is msg.To (a JID, or a
// bare number normalized to the contact JID), the text is rendered
// and chunked, msg.ReplyTo quotes. Place rules apply (Bun
// #allowPlace): the group/contact must be allowed, read-only places
// refuse, and an unlinked number refuses with not_connected.
func (e *WhatsAppEngine) Send(ctx context.Context, workspaceID string, msg OutgoingMessage) (string, error) {
	if strings.TrimSpace(msg.Text) == "" {
		return "", errInvalid("message text must not be empty")
	}
	e.mu.Lock()
	acc, ok := e.accounts[workspaceID]
	e.mu.Unlock()
	if !ok {
		return "", errNotFound("whatsapp workspace not found")
	}
	to := whatsappNormalizeTarget(msg.To)
	if to == "" {
		return "", errInvalid("message target must not be empty")
	}
	session, err := e.whatsappPlaceSession(acc, workspaceID, to)
	if err != nil {
		return "", err
	}
	var firstID string
	for i, chunk := range whatsAppChunks(msg.Text) {
		opts := WhatsAppSendOptions{MentionJIDs: whatsappMentionJIDs(chunk)}
		if i == 0 {
			opts.QuoteMessageID = msg.ReplyTo
		}
		id, err := session.SendText(ctx, to, chunk, opts)
		if err != nil {
			return "", err
		}
		if i == 0 {
			firstID = id
		}
	}
	return firstID, nil
}

// WhatsAppOutgoingFile is one explicit outbound media post (Bun
// postFileWithText / upload input): a host-side path the engine
// reads under the size cap.
type WhatsAppOutgoingFile struct {
	Path     string
	Name     string
	MimeType string
	Caption  string
}

// SendMedia sends one media file to a place (Bun driver upload for
// one file): place rules apply, the file must be non-empty and at
// most 64 MiB, images are classified by extension, documents keep
// their name (capped at 255) and MIME type.
func (e *WhatsAppEngine) SendMedia(ctx context.Context, workspaceID, to string, file WhatsAppOutgoingFile) (string, error) {
	e.mu.Lock()
	acc, ok := e.accounts[workspaceID]
	e.mu.Unlock()
	if !ok {
		return "", errNotFound("whatsapp workspace not found")
	}
	to = whatsappNormalizeTarget(to)
	if to == "" {
		return "", errInvalid("message target must not be empty")
	}
	session, err := e.whatsappPlaceSession(acc, workspaceID, to)
	if err != nil {
		return "", err
	}
	if utf16Len(file.Caption) > whatsappCaptionLimit {
		return "", errInvalid("whatsapp media caption is too long")
	}
	return e.sendMediaFile(ctx, session, to, messagingAnswerFile{Path: file.Path, Name: file.Name, MIMEType: file.MimeType}, file.Caption)
}

// sendMediaFile reads, classifies and sends one file (Bun
// #fileContent + #send). An unreadable/oversized file is an error
// here; the answer-file loop above collects it as skipped.
func (e *WhatsAppEngine) sendMediaFile(ctx context.Context, session WhatsAppLinkSession, to string, file messagingAnswerFile, caption string) (string, error) {
	media, err := whatsappMediaFromFile(file, caption)
	if err != nil {
		return "", err
	}
	return session.SendMedia(ctx, to, media)
}

// whatsappMediaFromFile builds the seam payload for one file: stat
// cap first (never read an unbounded file), then a bounded read.
func whatsappMediaFromFile(file messagingAnswerFile, caption string) (WhatsAppMedia, error) {
	info, err := os.Stat(file.Path)
	if err != nil {
		return WhatsAppMedia{}, err
	}
	if info.Size() == 0 || info.Size() > whatsappMediaBytesLimit {
		return WhatsAppMedia{}, errInvalid("whatsapp media file is empty or too large")
	}
	f, err := os.Open(file.Path)
	if err != nil {
		return WhatsAppMedia{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, whatsappMediaBytesLimit+1))
	if err != nil {
		return WhatsAppMedia{}, err
	}
	if len(data) == 0 || len(data) > whatsappMediaBytesLimit {
		return WhatsAppMedia{}, errInvalid("whatsapp media file is empty or too large")
	}
	ext := strings.ToLower(filepath.Ext(file.Name))
	media := WhatsAppMedia{Name: file.Name, Caption: caption, Data: data}
	if mime, isImage := whatsappImageTypes[ext]; isImage {
		media.Kind = WhatsAppMediaImage
		media.MimeType = mime
	} else {
		media.Kind = WhatsAppMediaDocument
		media.Name = truncateUTF16(file.Name, 255)
		if media.Name == "" {
			media.Name = "file"
		}
		media.MimeType = file.MIMEType
		if ext == ".htm" || ext == ".html" {
			media.MimeType = "text/html"
		}
		if media.MimeType == "" {
			media.MimeType = "application/octet-stream"
		}
	}
	return media, nil
}

// whatsappImageTypes maps image extensions to MIME types (Bun
// IMAGE_TYPES in whatsapp-driver.ts).
var whatsappImageTypes = map[string]string{
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".webp": "image/webp",
}

// Groups lists the groups of a linked number, sorted by name and
// capped (Bun WhatsAppConnect.groups). Unknown workspaces answer
// 404; a linked number without a live session answers not-connected.
func (e *WhatsAppEngine) Groups(ctx context.Context, workspaceID string) ([]WhatsAppGroup, error) {
	e.mu.Lock()
	acc, ok := e.accounts[workspaceID]
	var session WhatsAppLinkSession
	if ok {
		session = acc.session
	}
	e.mu.Unlock()
	if !ok {
		return nil, errNotFound("whatsapp workspace not found")
	}
	if session == nil {
		return nil, errUnsupported(whatsappNotConnectedText)
	}
	groups, err := session.Groups(ctx)
	if err != nil {
		return nil, errUnsupported(whatsappNotConnectedText)
	}
	out := make([]WhatsAppGroup, 0, len(groups))
	for _, group := range groups {
		name := group.Name
		if strings.TrimSpace(name) == "" {
			name = group.ID
		}
		out = append(out, WhatsAppGroup{ID: group.ID, Name: truncateUTF16(name, 256)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if len(out) > 500 {
		out = out[:500]
	}
	return out, nil
}

// whatsappPlaceSession applies the Bun #allowPlace rules and returns
// the account session: the number must be linked, a group must be
// allowed, a contact must be the own number or an allowed contact,
// and read-only places refuse.
func (e *WhatsAppEngine) whatsappPlaceSession(acc *whatsappAccountState, workspaceID, to string) (WhatsAppLinkSession, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	current := e.accounts[workspaceID]
	if current == nil || current != acc {
		return nil, errNotFound("whatsapp workspace not found")
	}
	if !current.enabled || current.session == nil {
		return nil, errUnsupported(whatsappNotConnectedText)
	}
	if whatsappIsGroupJID(to) {
		if !current.allowedGroupLocked(to) {
			return nil, errUnsupported("place_not_allowed")
		}
		if current.readOnly[to] {
			return nil, errUnsupported("place_read_only")
		}
		return current.session, nil
	}
	number := whatsappNumberOfJID(to)
	if number == "" {
		number = whatsappJIDUser(to)
	}
	if number != current.workspaceID && !e.allowsContactLocked(current, number) {
		return nil, errUnsupported("place_not_allowed")
	}
	if e.readOnlyContactLocked(current, number) {
		return nil, errUnsupported("place_read_only")
	}
	return current.session, nil
}

// allowedGroupLocked reports whether a group JID is an allowed
// sender group. Call with e.mu held.
func (acc *whatsappAccountState) allowedGroupLocked(chatJID string) bool {
	for _, sender := range acc.allowedSenders {
		if sender.Kind == "group" && sender.ID == chatJID {
			return true
		}
	}
	return false
}

// whatsappNormalizeTarget accepts a full JID as-is, or a bare number
// (with an optional leading +) as the contact JID (the channels
// pass-through stores bare numbers as whatsapp targets).
func whatsappNormalizeTarget(to string) string {
	to = strings.TrimSpace(to)
	if to == "" {
		return ""
	}
	if strings.Contains(to, "@") {
		return to
	}
	return whatsappUserJID(strings.TrimPrefix(to, "+"))
}

// whatsAppChunks splits markdown at the WhatsApp limit and renders
// each chunk (Bun whatsAppChunks).
func whatsAppChunks(markdown string) []string {
	chunks := telegramChunks(markdown, whatsappTextLimit)
	out := make([]string, len(chunks))
	for i, chunk := range chunks {
		out[i] = whatsAppText(chunk)
	}
	return out
}

// whatsAppText renders markdown to WhatsApp's inline syntax (Bun
// whatsAppText in whatsapp-render.ts): inside code fences lines pass
// through; outside, headings become *bold*, **bold** becomes
// _italic_, links become "text (url)", images lose their bang, and
// "* " bullets become "• ". Code spans (backticks) are left alone.
func whatsAppText(markdown string) string {
	lines := strings.Split(markdown, "\n")
	inFence := false
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "```") {
			inFence = !inFence
			lines[i] = strings.TrimLeft(line, " \t")[:3]
			continue
		}
		if !inFence {
			lines[i] = whatsAppInlineLine(line)
		}
	}
	return strings.Join(lines, "\n")
}

func whatsAppInlineLine(line string) string {
	heading := ""
	body := line
	if n := whatsappHeadingPrefix(line); n > 0 {
		heading = strings.TrimSpace(line[n:])
		body = heading
	}
	converted := whatsAppInlineText(body)
	trimmed := strings.TrimLeft(converted, " \t")
	indent := converted[:len(converted)-len(trimmed)]
	if strings.HasPrefix(trimmed, "* ") {
		converted = indent + "• " + trimmed[2:]
	}
	if heading != "" {
		return "*" + strings.TrimSpace(converted) + "*"
	}
	return converted
}

// whatsappHeadingPrefix returns the length of a markdown heading
// prefix ("# " … "###### ") at line start, or 0.
func whatsappHeadingPrefix(line string) int {
	n := 0
	for n < len(line) && line[n] == '#' && n < 6 {
		n++
	}
	if n == 0 || n >= len(line) || line[n] != ' ' {
		return 0
	}
	return n + 1
}

// whatsAppInlineText converts links and emphasis outside code spans
// (Bun inlineText): ![alt](url) → alt (url), [text](url) → label
// (text (url) unless text == url), **bold** → _italic_, __bold__ →
// _italic_, ~~strike~~ passes through, *italic* single-star stays.
func whatsAppInlineText(text string) string {
	var b strings.Builder
	for i := 0; i < len(text); {
		if text[i] == '`' {
			end := strings.IndexByte(text[i+1:], '`')
			if end >= 0 {
				b.WriteString(text[i : i+1+end+1])
				i += 1 + end + 1
				continue
			}
		}
		if strings.HasPrefix(text[i:], "![") {
			if label, url, n, ok := whatsappParseLink(text[i+1:]); ok {
				b.WriteString(whatsappLinkText(label, url))
				i += 1 + n
				continue
			}
		}
		if text[i] == '[' {
			if label, url, n, ok := whatsappParseLink(text[i:]); ok {
				b.WriteString(whatsappLinkText(label, url))
				i += n
				continue
			}
		}
		if strings.HasPrefix(text[i:], "**") || strings.HasPrefix(text[i:], "__") {
			marker := text[i : i+2]
			end := strings.Index(text[i+2:], marker)
			if end > 0 {
				b.WriteString("_" + text[i+2:i+2+end] + "_")
				i += 2 + end + 2
				continue
			}
		}
		b.WriteByte(text[i])
		i++
	}
	return b.String()
}

func whatsappLinkText(label, url string) string {
	if label == url {
		return label
	}
	if label == "" {
		return url
	}
	if url == "" {
		return label
	}
	return label + " (" + url + ")"
}

// whatsappParseLink parses "[label](url)" at the start of s (no
// nested brackets, no title) and returns label, url and the
// consumed length.
func whatsappParseLink(s string) (string, string, int, bool) {
	if !strings.HasPrefix(s, "[") {
		return "", "", 0, false
	}
	closeBracket := strings.Index(s, "](")
	if closeBracket < 0 {
		return "", "", 0, false
	}
	rest := s[closeBracket+2:]
	closeParen := strings.Index(rest, ")")
	if closeParen < 0 {
		return "", "", 0, false
	}
	return s[1:closeBracket], rest[:closeParen], closeBracket + 2 + closeParen + 1, true
}
