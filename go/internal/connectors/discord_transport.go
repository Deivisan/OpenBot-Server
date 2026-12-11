package connectors

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Discord transport (Bun
// src/backend/messaging/discord/discord-transport.ts,
// src/backend/messaging/messaging-service.ts #receive/#activity/
// #approval/#action for Discord, and
// src/backend/messaging/discord/discord-driver.ts, fork pin
// e65d5921e7): a discord-delivery becomes a turn on the channel's
// link thread, an interaction resolves an approval or a stop, and
// `removed` marks the connection invalid.
//
// The ingress handler answers fast (404 unknown guild, 200
// disabled, 400 bad body, 200 delivered) and the turn runs in a
// goroutine off the read loop, like the Slack transport. The reply
// rides the working status post (edit, or delete-and-repost when
// the edit fails); reactions mark the origin message received,
// done, failed, or stopped.
//
// Go differences from Bun, all documented where they bite:
//   - The turn text carries no quote/history text: Bun puts the
//     quote in the turn origin (origin.replyTo) and the history
//     in the prompt context, not in the message text, so there is
//     nothing to prefix here either. The files do ride the turn
//     (see below).
//   - The stop interrupts the running turn only; a queued delivery
//     is not cancelled (Bun threads.stop cancels it too — the same
//     open question as Telegram/Slack).
//   - The working post is edited into the answer even when the
//     first chunk mentions a user; Bun posts a fresh message in
//     that case (Telegram lane mirrors Bun; the Slack lane edits
//     like here).

// discordNoAgentText is posted when a Discord message reaches a
// guild with no orchestrator agent (Bun discordNoAgent, verbatim).
const discordNoAgentText = "No agent can answer here yet. Add the Discord Orchestrator in OpenBot."

// discordOnlyRequesterFmt names the only user who may tap a
// button (Bun onlyRequester with adapter.mention(authorId) =
// <@id>).
const discordOnlyRequesterFmt = "Only <@%s> can do this. The OpenBot host can also answer."

// discordRecentEvents caps the dedup set of delivered Discord
// events (Bun DiscordTransport cap: 2_000).
const discordRecentEvents = 2000

// discordStopTTL is how long a stop token stays live (Bun's #stops
// map is memory-only; the turn timeout is 240s by default, 600s at
// most, so a token never outlives a turn that could still be
// interrupted).
const discordStopTTL = 600 * time.Second

// discordTurnOrigin tracks the turn a Discord message started (Bun
// MessagingThreads.runningOrigin): where to post an approval card
// and who may tap it.
type discordTurnOrigin struct {
	guildID   string
	channelID string
	threadKey string
	authorID  string
}

// discordPendingStop is one live Stop button (Bun #stops entry for
// Discord).
type discordPendingStop struct {
	agentID      string
	threadID     string
	connectionID string
	channelID    string
	authorID     string
	messageID    string
	createdAt    time.Time
}

// discordConnectionForAgent finds the enabled Discord connection
// whose orchestrator is this agent (Bun #orchestratorConnection).
func (r *Registry) discordConnectionForAgent(agentID string) *MessagingConnection {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, conn := range r.connections[PlatformDiscord] {
		if conn.Enabled && conn.OrchestratorAgentID != nil && *conn.OrchestratorAgentID == agentID {
			record := *conn
			return &record
		}
	}
	return nil
}

// recordDiscordTurnOrigin remembers where a Discord turn started.
// Callers hold no lock; the map is keyed by agent + thread, like
// the Slack origin, with the empty-thread fallback.
func (r *Registry) recordDiscordTurnOrigin(agentID, threadID, guildID, channelID, threadKey, authorID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.discordTurnOrigins == nil {
		r.discordTurnOrigins = map[string]discordTurnOrigin{}
	}
	r.discordTurnOrigins[agentID+"\x00"+threadID] = discordTurnOrigin{guildID: guildID, channelID: channelID, threadKey: threadKey, authorID: authorID}
}

// discordTurnOriginFor returns the recorded origin of a turn.
func (r *Registry) discordTurnOriginFor(agentID, threadID string) (discordTurnOrigin, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if origin, ok := r.discordTurnOrigins[agentID+"\x00"+threadID]; ok {
		return origin, true
	}
	if threadID != "" {
		if origin, ok := r.discordTurnOrigins[agentID+"\x00"]; ok {
			return origin, true
		}
	}
	return discordTurnOrigin{}, false
}

// discordDriverFor builds the send surface for one guild (Bun
// DiscordAdapter). The relay call is the registry's DiscordCall,
// wired by the daemon; the app id rides discordAppIDs, opened
// from the grant.
func (r *Registry) discordDriverFor(conn *MessagingConnection) *DiscordDriver {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.discordDriverForLocked(conn)
}

// discordDriverForLocked is discordDriverFor with the registry lock
// held (completeGrant registers the driver while holding it).
func (r *Registry) discordDriverForLocked(conn *MessagingConnection) *DiscordDriver {
	driver := NewDiscordDriver(conn.WorkspaceID, conn.WorkspaceName, r.discordAppIDs[conn.WorkspaceID], r.DiscordCall, r.Logf)
	driver.callFileAPI = r.DiscordCallWithFile
	driver.downloadClient = r.DiscordDownloadClient
	driver.downloadBaseURL = r.DiscordDownloadBaseURL
	return driver
}

// discordRememberEvent records a delivered Discord event id and
// reports whether it was already seen (Bun DiscordTransport dedup
// `message:<id>` / `interaction:<id>`, cap 2_000).
func (r *Registry) discordRememberEvent(guildID, eventID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.discordSeen == nil {
		r.discordSeen = map[string]struct{}{}
	}
	key := guildID + "\x00" + eventID
	if _, ok := r.discordSeen[key]; ok {
		return true
	}
	r.discordSeen[key] = struct{}{}
	r.discordSeenOrder = append(r.discordSeenOrder, key)
	if len(r.discordSeenOrder) > discordRecentEvents {
		oldest := r.discordSeenOrder[0]
		r.discordSeenOrder = r.discordSeenOrder[1:]
		delete(r.discordSeen, oldest)
	}
	return false
}

// discordGivenKey is one entry of the given set: the guild, the
// channel, and the message id, like Bun's
// `messaging:<connectionId>:<channelId>:<messageId>` received
// marker in MessagingThreads.
func discordGivenKey(guildID, channelID, messageID string) string {
	return guildID + "\x00" + channelID + "\x00" + messageID
}

// discordIsGiven reports whether a message's files already rode a
// turn (Bun threads.received). Callers hold no lock.
func (r *Registry) discordIsGiven(guildID, channelID, messageID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.discordGiven[discordGivenKey(guildID, channelID, messageID)]
	return ok
}

// discordMarkGiven records that the given messages are covered by
// a turn that started (Bun advances the link historyCursor to the
// message): their files are not given again by a later turn.
// Entries history() never returned stay ungiven in memory, but
// the persisted cursor already passed them, so they are not
// returned again either. Callers hold no lock.
func (r *Registry) discordMarkGiven(guildID, channelID string, ids ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.discordGiven == nil {
		r.discordGiven = map[string]struct{}{}
	}
	for _, id := range ids {
		key := discordGivenKey(guildID, channelID, id)
		if _, ok := r.discordGiven[key]; ok {
			continue
		}
		r.discordGiven[key] = struct{}{}
		r.discordGivenOrder = append(r.discordGivenOrder, key)
		if len(r.discordGivenOrder) > discordRecentEvents {
			oldest := r.discordGivenOrder[0]
			r.discordGivenOrder = r.discordGivenOrder[1:]
			delete(r.discordGiven, oldest)
		}
	}
}

// discordThreadFor resolves the link thread of a Discord channel,
// and the link behind it (Bun MessagingThreads.receive →
// ensureLink): the first link of an agent adopts its first live
// task thread, later links get fresh threads. It returns ("", nil)
// when there is no link store; the caller falls back to the legacy
// runner.
func (r *Registry) discordThreadFor(ctx context.Context, conn *MessagingConnection, agentID string, msg *discordInboundMessage) (string, *teamapi.MessagingLink) {
	if r.MessagingThreads == nil {
		return "", nil
	}
	link, err := r.MessagingThreads.EnsureMessagingLink(ctx, teamapi.MessagingLinkInput{
		AgentID:           agentID,
		ConnectionID:      messagingConnectionID(PlatformDiscord, conn.WorkspaceID),
		PlatformChannelID: msg.channelID,
		ThreadKey:         msg.threadKey,
		IsDirect:          false,
		Title:             r.discordLinkTitle(conn, msg),
	})
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: discord link for guild=%s failed: %v", conn.WorkspaceID, err)
		}
		return "", nil
	}
	return link.ThreadID, &link
}

// discordLinkTitle is the link title of a Discord channel (Bun
// linkTitle): `<place> · <text[0:80]>`, where place is the guild
// name; a message with no text falls back to the author name.
func (r *Registry) discordLinkTitle(conn *MessagingConnection, msg *discordInboundMessage) string {
	var title string
	place := conn.WorkspaceName
	snippet := truncateUTF16(strings.TrimSpace(msg.text), 80)
	if place != "" && snippet != "" {
		title = place + " · " + snippet
	} else if place != "" {
		title = place
	} else {
		title = msg.authorName
	}
	if title == "" {
		title = msg.authorName
	}
	return truncateUTF16(title, 256)
}

// receiveDiscordMessage runs one inbound Discord message through
// the orchestrator agent (Bun #receive for Discord). It runs in a
// goroutine off the ingress read loop: the turn blocks for the
// agent, and the working post, the reactions and the answer all go
// through DiscordCall.
func (r *Registry) receiveDiscordMessage(ctx context.Context, conn *MessagingConnection, msg *discordInboundMessage) {
	driver := r.discordDriverFor(conn)
	react := func(reaction string, on bool) {
		if msg.messageID == "" {
			return
		}
		if err := driver.React(ctx, msg.channelID, msg.messageID, reaction, on); err != nil && r.Logf != nil {
			r.Logf("connectors: discord react %s failed: %v", reaction, err)
		}
	}
	if conn.OrchestratorAgentID == nil || *conn.OrchestratorAgentID == "" {
		_, _ = driver.Post(ctx, msg.channelID, msg.threadKey, discordNoAgentText)
		return
	}
	agentID := *conn.OrchestratorAgentID
	if r.TurnRunner == nil && r.TurnRunnerToThread == nil {
		if r.Logf != nil {
			r.Logf("connectors: discord message for guild=%s dropped: no turn runner wired", conn.WorkspaceID)
		}
		return
	}
	text := msg.text
	if text == "" && len(msg.files) > 0 {
		// No text: the file names ride as the message text (Bun's
		// fileNames fallback); the files themselves are
		// downloaded below, so the agent gets them as drafts.
		names := make([]string, 0, len(msg.files))
		for _, f := range msg.files {
			names = append(names, strings.ReplaceAll(strings.TrimSpace(f.name), "\n", " "))
		}
		text = "(Attached files: " + strings.Join(names, ", ") + ")"
	}
	// Accept first (the received reaction), then resolve the
	// thread: the link lookup is local SQLite, but the reaction
	// should not wait on it.
	react("received", true)
	// Download the three groups of files (Bun #download before
	// threads.receive): the message's own files — the quote's
	// attachments already merged into them by the parser — and,
	// when the message itself has none, the files of earlier
	// messages in the channel that have not been given yet (Bun
	// hasOwnFiles suppresses the earlier group; the quoted group
	// of #receive is dead for Discord, like for Telegram, because
	// InboundMessage.replyTo carries no messageId/files). The
	// earlier group comes from the live channel history through
	// the relay's listMessages op (Bun adapter.history), not
	// from remembered deliveries. The caps — 10 files, 100 MiB
	// per file, 250 MiB total — are enforced across the groups
	// together by one shared budget, and the three Bun notes ride
	// in order: given, not given, did not arrive.
	type discordEarlierFile struct {
		file  discordInboundFile
		label string // "author: name" for the Bun given/not-given notes
	}
	var earlier []discordEarlierFile
	var historyIDs []string
	// Resolve the link before the history fetch: its stored
	// cursor is the lower bound (Bun #receive passes
	// existing?.historyCursor to adapter.history), and its
	// thread runs the turn below. A nil link means the legacy
	// runner serves the message (or it is dropped when there
	// is none).
	threadID, link := r.discordThreadFor(ctx, conn, agentID, msg)
	cursor := messagingHistoryCursor(link)
	// contextEntries is the earlier-messages block of the Bun
	// prompt context (messagingPromptText): the live channel
	// history after the link cursor and before this message. Bun
	// #promptContext fetches it for every turn, while the
	// earlier FILES only ride when the message has none
	// (hasOwnFiles) — so the history is fetched here for the
	// context even with own files, and only reused for files
	// below when there are none.
	var contextEntries []discordHistoryEntry
	budget := &discordDownloadBudget{}
	var draftIDs []string
	var notes []string
	if !msg.isDirect {
		histCtx, cancel := context.WithTimeout(ctx, discordReceiveHistoryTimeout)
		entries, err := driver.History(histCtx, msg.channelID, msg.threadKey, cursor, msg.messageID)
		cancel()
		if err != nil {
			if r.Logf != nil {
				r.Logf("connectors: discord history for guild=%s failed: %v", conn.WorkspaceID, err)
			}
		} else {
			contextEntries = entries
			for _, entry := range entries {
				historyIDs = append(historyIDs, entry.id)
			}
		}
	}
	if len(msg.files) > 0 {
		ownDrafts, ownSkipped := r.discordDownloadFiles(ctx, conn, msg.files, budget)
		draftIDs = append(draftIDs, ownDrafts...)
		if note := missingFilesNote(ownSkipped); note != "" {
			notes = append(notes, note)
		}
	} else if len(contextEntries) > 0 {
		// Newest first (Bun toReversed on the history entries).
		for i := len(contextEntries) - 1; i >= 0; i-- {
			entry := contextEntries[i]
			if r.discordIsGiven(conn.WorkspaceID, msg.channelID, entry.id) {
				continue
			}
			for _, f := range entry.files {
				earlier = append(earlier, discordEarlierFile{file: f, label: entry.authorName + ": " + f.name})
			}
		}
		if len(earlier) > 0 {
			earlierFiles := make([]discordInboundFile, 0, len(earlier))
			for _, e := range earlier {
				earlierFiles = append(earlierFiles, e.file)
			}
			earlierDrafts, earlierSkipped := r.discordDownloadFiles(ctx, conn, earlierFiles, budget)
			draftIDs = append(draftIDs, earlierDrafts...)
			skippedEarlier := make(map[int]struct{}, len(earlierSkipped))
			for _, s := range earlierSkipped {
				skippedEarlier[s.index] = struct{}{}
			}
			var given, notGiven []string
			for i, e := range earlier {
				if _, ok := skippedEarlier[i]; ok {
					notGiven = append(notGiven, e.label)
				} else {
					given = append(given, e.label)
				}
			}
			if len(given) > 0 {
				notes = append(notes, "(Files of earlier messages, given with this one: "+strings.Join(given, ", ")+")")
			}
			if len(notGiven) > 0 {
				notes = append(notes, "(Files of earlier messages that were not given: "+strings.Join(notGiven, ", ")+")")
			}
		}
	}
	if len(notes) > 0 {
		text = text + "\n\n" + strings.Join(notes, "\n")
	}
	// The prompt context rides the turn (Bun messagingPromptText
	// via MessagingThreads.prepare): the earlier messages of the
	// channel, then the message this one replies to, then the
	// message itself. With neither section the text is unchanged.
	var contextMessages []turnContextMessage
	for _, entry := range contextEntries {
		contextMessages = append(contextMessages, turnContextMessage{
			id: entry.id, authorName: entry.authorName,
			text: entry.text, sentAt: entry.sentAt,
		})
	}
	var replyTo *turnContextMessage
	if msg.replyTo != nil {
		replyTo = &turnContextMessage{
			authorName: msg.replyTo.authorName, text: msg.replyTo.text,
			sentAt: msg.replyTo.sentAt,
		}
	}
	text = turnContextText(contextMessages, replyTo, text)
	// Remember where this turn started, so a permission request it
	// raises can find its approval card target and allowed user
	// (Bun MessagingThreads.runningOrigin).
	r.recordDiscordTurnOrigin(agentID, threadID, conn.WorkspaceID, msg.channelID, msg.threadKey, msg.authorID)
	var run func(ctx context.Context) (turnID, reply string, err error)
	if threadID != "" {
		run = func(ctx context.Context) (string, string, error) {
			turnID, reply, _, err := r.TurnRunnerToThread(ctx, agentID, threadID, text, draftIDs)
			return turnID, reply, err
		}
	} else if r.TurnRunner != nil {
		run = func(ctx context.Context) (string, string, error) {
			turnID, reply, _, err := r.TurnRunner(ctx, agentID, text, draftIDs)
			return turnID, reply, err
		}
	} else {
		// The link lookup failed and there is no legacy runner
		// to fall back to: nothing to run the turn on.
		if r.Logf != nil {
			r.Logf("connectors: discord message for guild=%s dropped: no thread and no turn runner", conn.WorkspaceID)
		}
		react("failed", true)
		return
	}
	// Post the working status message before the turn starts: its
	// Stop button is the only way to stop the turn from Discord
	// (Bun "started" activity). A failed post leaves no status
	// message; the turn still runs.
	workingID, stopToken := r.postDiscordWorking(ctx, driver, conn, agentID, threadID, msg.channelID, msg.threadKey, msg.authorID)
	// The turn's link rides the ambient memory-turn slot while it
	// runs, so messaging_remember / messaging_forget_memory save
	// to this guild's connection (Bun MessagingThreads.tool
	// receives the link; the Go bridge has no turn identity).
	r.beginMessagingMemoryTurnFor(ctx, PlatformDiscord, conn, agentID, threadID, link, msg.isDirect)
	turnID, reply, err := run(ctx)
	r.endMessagingMemoryTurn(agentID, threadID)
	if !errTelegramTurnBusy(err) {
		// The turn started (anything but busy): the earlier
		// messages are covered from here on, like Bun
		// advancing the link historyCursor to this message —
		// their files are not given again. The cursor is
		// persisted on the link, so a restart never re-gives
		// them either; the in-memory given set still guards
		// this process, and a file history() never returned
		// is skipped forever now, like in Bun (its id is
		// below the cursor). A busy turn never started, so
		// its files stay available for a later turn.
		r.discordMarkGiven(conn.WorkspaceID, msg.channelID, append(historyIDs, msg.messageID)...)
		r.advanceMessagingCursor(ctx, link, msg.messageID)
	}
	if err != nil {
		if errTelegramTurnBusy(err) {
			// The turn never started: drop the status post and
			// post the busy text as a fresh message, as before.
			r.removeDiscordWorking(ctx, driver, msg.channelID, workingID, stopToken)
			_, _ = driver.Post(ctx, msg.channelID, msg.threadKey, telegramBusyText)
		} else if errTelegramTurnInterrupted(err) {
			// The turn was stopped: the status post becomes
			// "Stopped." and the origin message gets the stopped
			// reaction (Bun finalPost for a cancelled turn).
			r.settleDiscordWorkingStopped(ctx, driver, msg.channelID, workingID, stopToken)
			react("stopped", true)
			return
		} else {
			r.removeDiscordWorking(ctx, driver, msg.channelID, workingID, stopToken)
			if r.Logf != nil {
				r.Logf("connectors: discord turn for guild=%s failed: %v", conn.WorkspaceID, err)
			}
		}
		react("failed", true)
		return
	}
	// The turn completed: collect its answer files (Bun #finished)
	// from the turn's persisted assistant messages. Only the
	// per-thread runner has a thread to read them from; the legacy
	// runner has none, so its answers stay text-only.
	var answerFiles []discordUploadFile
	if threadID != "" {
		answerFiles = r.discordAnswerFiles(ctx, threadID, turnID)
	}
	if strings.TrimSpace(reply) == "" && len(answerFiles) == 0 {
		// An empty reply deletes the status post and posts
		// nothing, as before.
		r.removeDiscordWorking(ctx, driver, msg.channelID, workingID, stopToken)
		return
	}
	if strings.TrimSpace(reply) == "" {
		// No answer text, but files: Bun finalPost sends no
		// noAnswer text when files exist (sendsFiles) — the
		// working post is removed and the files still ride.
		r.removeDiscordWorking(ctx, driver, msg.channelID, workingID, stopToken)
	} else if err := r.settleDiscordWorking(ctx, driver, workingID, stopToken, msg.channelID, msg.threadKey, reply); err != nil {
		// The reply rides the working status message: it is edited into
		// the answer, or posted as a new message with the status post
		// deleted when the edit fails (Bun postAnswer). When the
		// text post fails the files are dropped with it: a channel
		// the answer could not reach would not take the files
		// either (Bun retries the final post instead — no retry
		// here, the failure is terminal for this turn).
		react("failed", true)
		return
	}
	// The files ride after the text (Bun #activity, after
	// #deliverFinal), as their own messages.
	r.uploadDiscordAnswerFiles(ctx, driver, msg.channelID, msg.threadKey, answerFiles)
	react("done", true)
}

// postDiscordApprovalCard posts the approval card to the Discord
// channel that started the turn (Bun #approval for Discord): the
// same text as the Telegram card, posted as Discord markdown, with
// Approve/Deny buttons carrying the shared registry tokens in
// their custom ids. A failed post deletes the tokens, so the tap
// finds nothing instead of a dead card.
func (r *Registry) postDiscordApprovalCard(req *acp.PendingRequest, conn *MessagingConnection, origin discordTurnOrigin) {
	text := telegramApprovalText(req)
	r.mu.Lock()
	entry, accept, decline, err := r.registerPendingApproval(req, conn.WorkspaceID, origin.threadKey, origin.channelID, origin.authorID, PlatformDiscord, text)
	r.mu.Unlock()
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: discord approval token failed: %v", err)
		}
		return
	}
	driver := r.discordDriverFor(conn)
	buttons := []discordButton{
		{action: "accept", label: telegramApproveText, token: accept, style: "primary"},
		{action: "decline", label: telegramDenyText, token: decline, style: "danger"},
	}
	messageID, err := driver.PostButtons(context.Background(), origin.channelID, origin.threadKey, text, buttons)
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: discord approval card for guild=%s failed: %v", conn.WorkspaceID, err)
		}
		r.mu.Lock()
		delete(r.telegramApprovals, accept)
		delete(r.telegramApprovals, decline)
		r.mu.Unlock()
		return
	}
	r.mu.Lock()
	entry.messageID = messageID
	r.mu.Unlock()
}

// discordSweepStops drops expired stop tokens. Callers hold r.mu.
func (r *Registry) discordSweepStops(now time.Time) {
	for token, entry := range r.discordStops {
		if now.Sub(entry.createdAt) > discordStopTTL {
			delete(r.discordStops, token)
		}
	}
}

// discordRegisterStop stores one pending stop under its token.
// Callers hold r.mu.
func (r *Registry) discordRegisterStop(agentID, threadID, connectionID, channelID, authorID string) (string, *discordPendingStop, error) {
	token, err := telegramCallbackToken()
	if err != nil {
		return "", nil, err
	}
	if r.discordStops == nil {
		r.discordStops = map[string]*discordPendingStop{}
	}
	r.discordSweepStops(r.now())
	entry := &discordPendingStop{
		agentID:      agentID,
		threadID:     threadID,
		connectionID: connectionID,
		channelID:    channelID,
		authorID:     authorID,
		createdAt:    r.now(),
	}
	r.discordStops[token] = entry
	return token, entry, nil
}

// discordForgetStop drops one stop token. Callers hold r.mu.
func (r *Registry) discordForgetStop(token string) {
	if token == "" {
		return
	}
	delete(r.discordStops, token)
}

// discordResolveStop claims one pending stop by token (Bun #action's
// #stops lookup): the entry must exist and be fresh, belong to this
// connection, and the actor must be the author. A claimed entry is
// deleted, so a second tap finds nothing.
func (r *Registry) discordResolveStop(token, connectionID, actorID string) (*discordPendingStop, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.discordSweepStops(r.now())
	entry, ok := r.discordStops[token]
	if !ok {
		return nil, errTelegramStopUnknown
	}
	if entry.connectionID != connectionID {
		return nil, errTelegramStopWrongConnection
	}
	if actorID != entry.authorID {
		return nil, errTelegramStopWrongUser
	}
	delete(r.discordStops, token)
	return entry, nil
}

// postDiscordWorking posts the working status message for a turn
// that is about to start (Bun "started" activity): the text plus a
// Stop button carrying the minted token. It returns the posted
// message id and the token; on a post failure it returns "" and
// forgets the token.
func (r *Registry) postDiscordWorking(ctx context.Context, driver *DiscordDriver, conn *MessagingConnection, agentID, threadID, channelID, threadKey, authorID string) (string, string) {
	r.mu.Lock()
	token, entry, err := r.discordRegisterStop(agentID, threadID, conn.WorkspaceID, channelID, authorID)
	r.mu.Unlock()
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: discord stop token failed: %v", err)
		}
		return "", ""
	}
	buttons := []discordButton{{action: "stop", label: telegramStopText, token: token}}
	messageID, err := driver.PostButtons(ctx, channelID, threadKey, telegramWorkingText, buttons)
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: discord working post for guild=%s failed: %v", conn.WorkspaceID, err)
		}
		r.mu.Lock()
		r.discordForgetStop(token)
		r.mu.Unlock()
		return "", ""
	}
	r.mu.Lock()
	entry.messageID = messageID
	r.mu.Unlock()
	return messageID, token
}

// removeDiscordWorking deletes the working status post and forgets
// its stop token.
func (r *Registry) removeDiscordWorking(ctx context.Context, driver *DiscordDriver, channelID, workingID, token string) {
	if workingID != "" {
		_ = driver.Remove(ctx, channelID, workingID)
	}
	r.mu.Lock()
	r.discordForgetStop(token)
	r.mu.Unlock()
}

// settleDiscordWorking posts the turn answer over the working
// status post (Bun postAnswer with replaceMessageId): the first
// chunk edits the status, the rest post fresh. A failed settle is
// an error: the caller reacts failed. The stop token is forgotten
// either way.
func (r *Registry) settleDiscordWorking(ctx context.Context, driver *DiscordDriver, workingID, token, channelID, threadKey, reply string) error {
	defer func() {
		r.mu.Lock()
		r.discordForgetStop(token)
		r.mu.Unlock()
	}()
	if workingID == "" {
		_, err := driver.PostAnswer(ctx, channelID, threadKey, reply, "")
		return err
	}
	_, err := driver.PostAnswer(ctx, channelID, threadKey, reply, workingID)
	return err
}

// settleDiscordWorkingStopped turns a working status post into
// "Stopped." (Bun finalPost for a cancelled turn); when the edit
// fails the post is removed instead. The stop token is forgotten
// either way.
func (r *Registry) settleDiscordWorkingStopped(ctx context.Context, driver *DiscordDriver, channelID, workingID, token string) {
	defer func() {
		r.mu.Lock()
		r.discordForgetStop(token)
		r.mu.Unlock()
	}()
	if workingID == "" {
		return
	}
	if err := driver.Edit(ctx, channelID, workingID, telegramStoppedText); err != nil {
		_ = driver.Remove(ctx, channelID, workingID)
	}
}

// handleDiscordAction resolves one Discord button tap (Bun
// DiscordTransport.deliver for interaction, then the service
// #action): an approval tap answers the held ACP request, a stop
// tap interrupts the running turn. The ACP answer happens here —
// synchronously, a small stdin write — while the card edit runs in
// a goroutine, so the ingress read loop never waits on a Discord
// call. A stop tap runs in a goroutine instead: TurnInterrupt can
// wait up to 10s for the turn to unwind.
func (r *Registry) handleDiscordAction(ctx context.Context, conn *MessagingConnection, action *discordInboundAction) {
	if action == nil {
		return
	}
	switch action.kind {
	case "stop":
		go r.resolveDiscordStop(ctx, conn, action)
		return
	case "approval":
		r.resolveDiscordApproval(ctx, conn, action)
		return
	default:
		if r.Logf != nil {
			r.Logf("connectors: discord action %s for guild=%s dropped: unknown kind", action.kind, conn.WorkspaceID)
		}
	}
}

// resolveDiscordApproval resolves one approval tap against the
// pending-approval registry (Bun #action for accept/decline,
// shared with Telegram/Slack: both tokens of one card name the
// same entry). The entry must exist, belong to this guild, and the
// actor must be the allowed user. A resolved tap answers the held
// ACP request and edits the card with the outcome (the edit runs in
// a goroutine, so the read loop never waits on Discord); an
// unknown or foreign token edits the card with the inactive text
// (Bun #action), and a tap by anyone but the allowed user gets
// the private "only the requester" note (Bun postPrivate).
func (r *Registry) resolveDiscordApproval(ctx context.Context, conn *MessagingConnection, action *discordInboundAction) {
	driver := r.discordDriverFor(conn)
	entry, err := r.telegramResolveApproval(action.token, conn.WorkspaceID, action.actorID)
	if err != nil {
		if err == errTelegramApprovalWrongUser {
			// The claim failed, so the entry is not returned:
			// peek at the allowed user for the private note.
			allowed, _ := r.telegramApprovalAllowedUser(action.token, conn.WorkspaceID)
			note := fmt.Sprintf(discordOnlyRequesterFmt, allowed)
			go func() {
				noteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				defer cancel()
				_ = driver.PostPrivate(noteCtx, action.replyHandle, note)
			}()
		} else if action.messageID != "" {
			// Unknown, spent, or foreign token: the card is no
			// longer active (Bun #action edits the card with
			// requestInactive).
			_ = driver.Edit(ctx, action.channelID, action.messageID, telegramRequestInactiveText)
		}
		if r.Logf != nil {
			r.Logf("connectors: discord approval tap for guild=%s ignored: %v", conn.WorkspaceID, err)
		}
		return
	}
	ok := true
	if r.ApprovalResponder != nil {
		if err := r.ApprovalResponder(ctx, entry.requestID, action.decision); err != nil {
			ok = false
			if r.Logf != nil {
				r.Logf("connectors: discord approval answer for guild=%s failed: %v", conn.WorkspaceID, err)
			}
		}
	} else if entry.request != nil {
		// No explicit responder: answer through the client that
		// holds the request (the turn driver's per-turn client).
		if err := entry.request.Respond(action.decision); err != nil {
			ok = false
			if r.Logf != nil {
				r.Logf("connectors: discord approval answer for guild=%s failed: %v", conn.WorkspaceID, err)
			}
		}
	} else {
		ok = false
	}
	outcome := discordApprovalOutcome(action.decision, action.actorID, ok)
	messageID := entry.messageID
	if messageID == "" {
		messageID = action.messageID
	}
	text := entry.text + "\n" + outcome
	channelID := entry.channelID
	if channelID == "" {
		channelID = action.channelID
	}
	go func() {
		noteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_ = driver.Edit(noteCtx, channelID, messageID, text)
	}()
}

// discordApprovalOutcome renders the outcome line of a resolved
// card (Bun #action: approvedBy/deniedBy with the actor's mention,
// requestInactive when the ACP answer failed). The mention is
// `<@id>`, the Discord mention shape (Bun adapter.mention).
func discordApprovalOutcome(decision, actorID string, ok bool) string {
	if !ok {
		return telegramRequestInactiveText
	}
	if decision == "accept" {
		return fmt.Sprintf("Approved by <@%s>.", actorID)
	}
	return fmt.Sprintf("Denied by <@%s>.", actorID)
}

// discordStopAuthor peeks at the author of a pending stop without
// claiming it, for the wrong-user note. The resolve functions
// return a nil entry on error, so the author cannot come from
// them — dereferencing it there would panic (the Slack lane has
// exactly that latent bug in resolveSlackStop; do not copy it).
func (r *Registry) discordStopAuthor(token, connectionID string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.discordStops[token]
	if !ok || entry.connectionID != connectionID {
		return "", false
	}
	return entry.authorID, true
}

// resolveDiscordStop resolves one stop tap against the pending-stop
// registry (Bun #action's #stops lookup for Discord): the entry
// must exist, belong to this guild, and the actor must be the
// author. A resolved tap interrupts the running turn. A stale or
// foreign tap is dropped; a tap by anyone but the author gets the
// private "only the requester" note.
func (r *Registry) resolveDiscordStop(ctx context.Context, conn *MessagingConnection, action *discordInboundAction) {
	driver := r.discordDriverFor(conn)
	entry, err := r.discordResolveStop(action.token, conn.WorkspaceID, action.actorID)
	if err != nil {
		if err == errTelegramStopWrongUser {
			author, _ := r.discordStopAuthor(action.token, conn.WorkspaceID)
			note := fmt.Sprintf(discordOnlyRequesterFmt, author)
			_ = driver.PostPrivate(ctx, action.replyHandle, note)
		}
		if r.Logf != nil {
			r.Logf("connectors: discord stop tap for guild=%s ignored: %v", conn.WorkspaceID, err)
		}
		return
	}
	if r.TurnInterrupt == nil {
		if r.Logf != nil {
			r.Logf("connectors: discord stop tap for guild=%s dropped: no turn interrupt wired", conn.WorkspaceID)
		}
		return
	}
	if !r.TurnInterrupt(ctx, entry.agentID) && r.Logf != nil {
		r.Logf("connectors: discord stop tap for guild=%s: no turn running for agent %s", conn.WorkspaceID, entry.agentID)
	}
}
