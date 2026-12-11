package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Slack live transport — receiving Events API deliveries from a
// linked workspace and answering them through the orchestrator agent
// (Bun src/backend/messaging/slack/slack-driver.ts,
// slack-events-transport.ts, slack-events.ts and the #receive /
// #action paths of messaging-service.ts, fork pin e65d5921e7).
//
// Bun's flow, in order:
//  1. The transport delivers the ingress slack-delivery: the body is
//     the Events API payload (events) or a url-encoded interactivity
//     payload. event_callback bodies with another api_app_id answer
//     404; url-encoded interactivity with another api_app_id answers
//     404 too. Events dedup by event_id (last 2_000).
//  2. A message becomes a turn of the connection's orchestrator agent
//     (#receive → #threads.receive): an app_mention, a message that
//     addresses the bot, or any DM reaches the agent; a message
//     inside a thread reaches it only when the thread already exists
//     (requiresLink). With no agent the adapter posts the noAgent
//     status text. The turn runs on the agent's thread and its reply
//     is posted back through the adapter.
//  3. The adapter posts with chat.postMessage: channel, thread_ts,
//     mrkdwn text (slackMrkdwn), link unfurls off. Answers are
//     chunked at 3_900 characters (slackChunks, fence-aware) and the
//     first chunk may edit the working status post. Reactions mark
//     the states: received "eyes", done "white_check_mark", failed
//     "x", stopped "black_square_for_stop".
//  4. An interactivity tap resolves a pending approval
//     (openbot_accept / openbot_decline) or stops the running turn
//     (openbot_stop), like the Telegram a:/d:/s: callbacks.
//
// Go differences, all documented where they bite:
//   - The ingress handler answers synchronously in the read loop, so
//     it only parses, routes and records: a message turn runs in a
//     goroutine, and so does a stop tap (TurnInterrupt can wait up
//     to 10s for the turn to unwind). An approval tap answers the
//     held ACP request synchronously (a small stdin write, fast) and
//     edits its card in a goroutine, so the read loop never waits
//     on a Slack HTTP call.
//   - The turn text carries the Bun prompt context
//     (messagingPromptText): the earlier messages of the thread,
//     in the Bun section, before the message itself. Slack has
//     no replyTo in Bun (the parser never fills it), so there is
//     no reply section here. The file names ride as the message
//     text when there is no text; the files themselves are
//     downloaded into attachment drafts first (slackDownloadFiles)
//     and ride the turn, with the Bun missing-files note for the
//     ones that did not arrive. Own files only is Bun parity for
//     Slack: #receive never gives Slack quoted or earlier files
//     (the parser never fills replyTo, and the history call is
//     gated to discord/telegram), so there is no three-group
//     download to mirror here — unlike Telegram and Discord.
//   - Slack workflow mentions (slackWorkflowMention) are not run:
//     the Go host has no workflows producer.
//   - Pinged users in the answer are rendered as real <@U...> pings
//     (slackMrkdwn with userMentions), but the pings are not
//     recorded: the Go host has no recordPings.

// Slack status texts (Bun English source text,
// packages/i18n/src/messages/en/status/messaging.ts, verbatim).
const (
	slackNoAgentText      = "No agent can answer here yet. Add the Slack Orchestrator in OpenBot."
	slackWorkingText      = "Working on it…"
	slackStopText         = "Stop"
	slackStoppedText      = "Stopped."
	slackOnlyRequesterFmt = "Only <@%s> can do this. The OpenBot host can also answer."
)

// slackStopTTL is how long a minted stop token stays resolvable
// (the Telegram working lane's mirror: the turn timeout is 240s by
// default, 600s at most, so a token that outlives the turn is dead
// weight).
const slackStopTTL = 600 * time.Second

// slackRecentEvents is the dedup window for Slack event ids (Bun
// RECENT_EVENTS = 2_000 in slack-events-transport.ts).
const slackRecentEvents = 2000

// slackTurnOrigin is where a Slack turn started: the workspace and
// channel it runs on, and the user whose message started it. The
// transport records it when a turn starts, so a pending approval
// for that turn can find its card target and its allowed user (Bun
// MessagingThreads.runningOrigin, like telegramTurnOrigin).
type slackTurnOrigin struct {
	workspaceID string
	channelID   string
	threadKey   string
	authorID    string
}

// slackPendingStop is one stop token minted for a working status
// post (Bun MessagingService.#stops): one token per running turn.
type slackPendingStop struct {
	agentID      string
	threadID     string
	connectionID string // Slack workspace id the working post went to
	channelID    string
	authorID     string // only this user may tap Stop
	messageID    string // posted working message id, "" until posted
	createdAt    time.Time
}

// slackConnectionForAgent finds the enabled Slack connection whose
// orchestrator is the agent, or nil when the agent has no Slack
// workspace (the approval belongs to the app UI then).
func (r *Registry) slackConnectionForAgent(agentID string) *MessagingConnection {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, conn := range r.connections[PlatformSlack] {
		if conn.Enabled && conn.OrchestratorAgentID != nil && *conn.OrchestratorAgentID == agentID {
			record := *conn
			return &record
		}
	}
	return nil
}

// recordSlackTurnOrigin remembers where a Slack turn started.
// threadID is "" for the legacy runner (first task thread): the
// origin is keyed by agent alone then. The transport calls it just
// before running the turn.
func (r *Registry) recordSlackTurnOrigin(agentID, threadID, workspaceID, channelID, threadKey, authorID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.slackTurnOrigins == nil {
		r.slackTurnOrigins = map[string]slackTurnOrigin{}
	}
	r.slackTurnOrigins[agentID+"\x00"+threadID] = slackTurnOrigin{workspaceID: workspaceID, channelID: channelID, threadKey: threadKey, authorID: authorID}
}

// slackTurnOriginFor finds the origin of the running turn of an
// agent: the exact (agent, thread) origin first, then the legacy
// agent-only origin. It returns false when the turn was not started
// from Slack (the approval belongs to the app UI then).
func (r *Registry) slackTurnOriginFor(agentID, threadID string) (slackTurnOrigin, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if origin, ok := r.slackTurnOrigins[agentID+"\x00"+threadID]; ok {
		return origin, true
	}
	if threadID != "" {
		if origin, ok := r.slackTurnOrigins[agentID+"\x00"]; ok {
			return origin, true
		}
	}
	return slackTurnOrigin{}, false
}

// slackDriverFor builds the driver for a Slack connection: the bot
// token comes from the registry's token map (opened from the grant,
// sealed in the credential store), the bot id from the bot-id map
// (learned by IdentifySlack), the app id from the app-id map.
// A nil SlackAPI means the driver has no call seam and every post
// fails honestly.
func (r *Registry) slackDriverFor(conn *MessagingConnection) *SlackDriver {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.slackDriverForLocked(conn)
}

// slackDriverForLocked is slackDriverFor with the registry lock held
// (Load restores drivers while holding it).
func (r *Registry) slackDriverForLocked(conn *MessagingConnection) *SlackDriver {
	var call slackAPICall
	var api *SlackWebAPI
	if r.SlackAPI != nil {
		if r.tokens[PlatformSlack] == nil {
			r.tokens[PlatformSlack] = map[string]string{}
		}
		token := r.tokens[PlatformSlack][conn.WorkspaceID]
		api = r.SlackAPI
		call = func(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
			return api.Call(ctx, token, method, params)
		}
	}
	driver := NewSlackDriver(conn.WorkspaceID, conn.WorkspaceName, slackBotUserID(conn), r.slackBotIDs[conn.WorkspaceID], r.slackAppIDs[conn.WorkspaceID], call, r.Logf)
	if api != nil {
		// The byte-upload seam rides the driver: answer files
		// need it, and the API client owns it (SlackWebAPI
		// UploadBytes). Nil means no Slack Web API and the files
		// are skipped honestly.
		driver.uploadBytes = api.UploadBytes
		// The display-name seam rides the driver too: history
		// entries resolve their authors through it (Bun
		// SlackAdapter.authorName, cached on the registry).
		driver.nameOf = func(ctx context.Context, userID string) string {
			return r.slackUserName(ctx, conn.WorkspaceID, userID)
		}
	}
	// The driver carries the connection's missing scopes, or
	// RegisterDriver's Connection rebuild drops what identify
	// learned (the identify test caught this: the connection came
	// back with MissingScopes [] after re-registration).
	driver.missingScopes = conn.MissingScopes
	return driver
}

func slackBotUserID(conn *MessagingConnection) string {
	if conn.BotUserID != nil {
		return *conn.BotUserID
	}
	return ""
}

// slackThreadFor resolves the per-channel link thread for a Slack
// message, and the link behind it (Bun MessagingThreads.ensureLink
// over projection_messaging_threads, shared with Telegram): the
// turn runs on the channel's own thread. It returns ("", nil) when
// the store or the per-thread runner is not wired, and the
// transport falls back to the legacy runner.
func (r *Registry) slackThreadFor(ctx context.Context, conn *MessagingConnection, agentID string, msg *slackInboundMessage) (string, *teamapi.MessagingLink) {
	if r.MessagingThreads == nil || r.TurnRunnerToThread == nil {
		return "", nil
	}
	link, err := r.MessagingThreads.EnsureMessagingLink(ctx, teamapi.MessagingLinkInput{
		ConnectionID:      messagingConnectionID(PlatformSlack, conn.WorkspaceID),
		AgentID:           agentID,
		PlatformChannelID: msg.channelID,
		ThreadKey:         msg.threadKey,
		IsDirect:          msg.isDirect,
		Title:             r.slackLinkTitle(conn, msg),
	})
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: slack link for workspace=%s channel=%s failed, using the first task thread: %v", conn.WorkspaceID, msg.channelID, err)
		}
		return "", nil
	}
	return link.ThreadID, &link
}

// slackLinkTitle builds the thread title for a Slack link (Bun
// MessagingStore link titles, like telegramLinkTitle): the author
// in a DM, "<place> · <first 80 chars>" in a channel, capped at 256
// UTF-16 units. The place is the conversations.info channel name
// resolved by receiveSlackMessage ("#general"); when it never ran
// (no Web API, a failed lookup, or a direct call) the workspace
// name stands in, as before.
func (r *Registry) slackLinkTitle(conn *MessagingConnection, msg *slackInboundMessage) string {
	var title string
	if msg.isDirect {
		title = slackAuthorName(msg)
	} else {
		place := msg.placeName
		if place == "" {
			place = conn.WorkspaceName
		}
		snippet := truncateUTF16(strings.TrimSpace(msg.text), 80)
		if place != "" && snippet != "" {
			title = place + " · " + snippet
		} else if place != "" {
			title = place
		} else {
			title = slackAuthorName(msg)
		}
	}
	if title == "" {
		title = slackAuthorName(msg)
	}
	return truncateUTF16(title, 256)
}

// slackAuthorName is the display name of a Slack message author:
// the users.info name resolved by receiveSlackMessage, else the
// author id (Bun authorName with the same fallback).
func slackAuthorName(msg *slackInboundMessage) string {
	if msg.authorName != "" {
		return msg.authorName
	}
	return msg.authorID
}

// slackRememberEvent records a Slack event id for dedup (Bun
// SlackEventsTransport.#remember): true when the event was already
// seen. Callers hold no lock; the registry lock is taken here.
func (r *Registry) slackRememberEvent(teamID, eventID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.slackSeen == nil {
		r.slackSeen = map[string]struct{}{}
	}
	key := teamID + "\x00" + eventID
	if _, ok := r.slackSeen[key]; ok {
		return true
	}
	r.slackSeen[key] = struct{}{}
	r.slackSeenOrder = append(r.slackSeenOrder, key)
	if len(r.slackSeenOrder) > slackRecentEvents {
		oldest := r.slackSeenOrder[0]
		r.slackSeenOrder = r.slackSeenOrder[1:]
		delete(r.slackSeen, oldest)
	}
	return false
}

// receiveSlackMessage runs one inbound Slack message through the
// orchestrator agent (Bun #receive for Slack). It runs in a
// goroutine off the ingress read loop: the turn blocks for the
// agent, and the working post, the reactions and the answer all go
// through Slack HTTP calls.
func (r *Registry) receiveSlackMessage(ctx context.Context, conn *MessagingConnection, msg *slackInboundMessage) {
	driver := r.slackDriverFor(conn)
	react := func(reaction string, on bool) {
		if msg.messageID == "" {
			return
		}
		if err := driver.React(ctx, msg.channelID, msg.messageID, reaction, on); err != nil && r.Logf != nil {
			r.Logf("connectors: slack react %s failed: %v", reaction, err)
		}
	}
	if conn.OrchestratorAgentID == nil || *conn.OrchestratorAgentID == "" {
		_, _ = driver.Post(ctx, msg.channelID, msg.replyThreadID, slackNoAgentText)
		return
	}
	agentID := *conn.OrchestratorAgentID
	if r.TurnRunner == nil && r.TurnRunnerToThread == nil {
		if r.Logf != nil {
			r.Logf("connectors: slack message for workspace=%s dropped: no turn runner wired", conn.WorkspaceID)
		}
		return
	}
	text := msg.text
	if text == "" && len(msg.files) > 0 {
		// No text: the file names ride as the message text (the
		// Go host keeps the names line so a text-less message
		// still reads; Bun's Slack text has no such fallback).
		// The files themselves are downloaded below and ride
		// the turn as drafts.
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
	// Download the message's own files before the turn: the turn
	// carries their drafts (Bun #download before
	// threads.receive). A file that does not arrive stays a name
	// in the text, with the Bun note saying why, and the turn
	// still runs.
	draftIDs, skipped := r.slackDownloadFiles(ctx, conn, msg.files)
	if note := missingFilesNote(skipped); note != "" {
		text = text + "\n\n" + note
	}
	// Resolve the author's display name and the mentioned users
	// (Bun #receive: authorName with a 5s deadline, mentionNames
	// with 1.5s; both fall back to the id). The link title below
	// uses the author name, and the turn text carries @name.
	nameCtx, cancel := context.WithTimeout(ctx, slackReceiveNameTimeout)
	msg.authorName = r.slackUserName(nameCtx, conn.WorkspaceID, msg.authorID)
	cancel()
	if !msg.isDirect {
		// The channel name rides the link title (Bun #receive:
		// placeName with the same 5s deadline, falling back to
		// the channel id). A DM never looks it up — its title
		// is the author name. Only a resolved "#name" is kept:
		// a failed lookup answers the channel id, and the
		// title falls back to the workspace name instead, as
		// before (a deliberate deviation from Bun, whose title
		// would carry the channel id).
		placeCtx, cancel := context.WithTimeout(ctx, slackReceiveNameTimeout)
		if name := r.slackPlaceName(placeCtx, conn.WorkspaceID, msg.channelID); name != msg.channelID {
			msg.placeName = name
		}
		cancel()
	}
	if names := r.slackMentionNames(ctx, conn.WorkspaceID, msg.mentionedUserIDs); len(names) > 0 {
		msg.text = slackWithMentionNames(msg.text, names)
		text = slackWithMentionNames(text, names)
	}
	// The prompt context rides the turn (Bun messagingPromptText
	// via MessagingThreads.prepare): the earlier messages of the
	// thread, in the Bun section, before the message itself.
	// Slack has no replyTo in Bun (the parser never fills it), so
	// there is no reply section here. A failed lookup leaves the
	// turn without context instead of stalling it (Bun's 5s
	// context timeout); with no Web API wired there is no
	// history at all.
	// Resolve the link before the history fetch: its stored
	// cursor is the lower bound (Bun #promptContext passes
	// link.historyCursor to adapter.history), and its thread
	// runs the turn below. Slack downloads only its own files,
	// so the cursor bounds the context here, not a file group.
	threadID, link := r.slackThreadFor(ctx, conn, agentID, msg)
	cursor := messagingHistoryCursor(link)
	var contextMessages []turnContextMessage
	if r.SlackAPI != nil {
		histCtx, cancel := context.WithTimeout(ctx, slackReceiveHistoryTimeout)
		entries, err := driver.History(histCtx, msg.channelID, msg.threadKey, cursor, msg.messageID)
		cancel()
		if err != nil {
			if r.Logf != nil {
				r.Logf("connectors: slack history for workspace=%s failed: %v", conn.WorkspaceID, err)
			}
		} else {
			contextMessages = entries
		}
	}
	text = turnContextText(contextMessages, nil, text)
	// Remember where this turn started, so a permission request it
	// raises can find its approval card target and allowed user
	// (Bun MessagingThreads.runningOrigin).
	r.recordSlackTurnOrigin(agentID, threadID, conn.WorkspaceID, msg.channelID, msg.threadKey, msg.authorID)
	var run func(ctx context.Context) (string, string, error)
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
			r.Logf("connectors: slack message for workspace=%s dropped: no thread and no turn runner", conn.WorkspaceID)
		}
		react("failed", true)
		return
	}
	// Post the working status message before the turn starts: its
	// Stop button is the only way to stop the turn from Slack
	// (Bun "started" activity). A failed post leaves no status
	// message; the turn still runs.
	workingID, stopToken := r.postSlackWorking(ctx, driver, conn, agentID, threadID, msg.channelID, msg.replyThreadID, msg.authorID)
	// The turn's link rides the ambient memory-turn slot while it
	// runs, so messaging_remember / messaging_forget_memory save
	// to this workspace's connection (Bun MessagingThreads.tool
	// receives the link; the Go bridge has no turn identity).
	r.beginMessagingMemoryTurnFor(ctx, PlatformSlack, conn, agentID, threadID, link, msg.isDirect)
	turnID, reply, err := run(ctx)
	r.endMessagingMemoryTurn(agentID, threadID)
	if !errTelegramTurnBusy(err) {
		// The turn started (anything but busy): cover the
		// messages up to this one, like Bun advancing the link
		// historyCursor in prepare. A busy turn never started,
		// so the cursor stays.
		r.advanceMessagingCursor(ctx, link, msg.messageID)
	}
	if err != nil {
		if errTelegramTurnBusy(err) {
			// The turn never started: drop the status post and
			// post the busy text as a fresh message, as before.
			r.removeSlackWorking(ctx, driver, msg.channelID, workingID, stopToken)
			_, _ = driver.Post(ctx, msg.channelID, msg.replyThreadID, telegramBusyText)
		} else if errTelegramTurnInterrupted(err) {
			// The turn was stopped: the status post becomes
			// "Stopped." and the origin message gets the stopped
			// reaction (Bun finalPost for a cancelled turn).
			r.settleSlackWorkingStopped(ctx, driver, msg.channelID, workingID, stopToken)
			react("stopped", true)
			return
		} else {
			r.removeSlackWorking(ctx, driver, msg.channelID, workingID, stopToken)
			if r.Logf != nil {
				r.Logf("connectors: slack turn for workspace=%s failed: %v", conn.WorkspaceID, err)
			}
		}
		react("failed", true)
		return
	}
	// The answer's files ride after the text (Bun #deliverFinal):
	// collected from the turn's persisted assistant messages via
	// the file store. A busy or failed turn uploads nothing — the
	// error branch above already returned.
	answerFiles := r.answerFiles(ctx, threadID, turnID)
	if strings.TrimSpace(reply) == "" {
		// An empty reply deletes the status post and posts
		// nothing — unless the turn left files, which still
		// ride (Bun #deliverFinal with an empty answer).
		r.removeSlackWorking(ctx, driver, msg.channelID, workingID, stopToken)
		if len(answerFiles) > 0 {
			r.uploadSlackAnswerFiles(ctx, driver, conn, msg.channelID, msg.replyThreadID, answerFiles)
			react("done", true)
		}
		return
	}
	// The reply rides the working status message: it is edited into
	// the answer, or posted as a new message with the status post
	// deleted when the edit fails (Bun postAnswer).
	if err := r.settleSlackWorking(ctx, driver, workingID, stopToken, msg.channelID, msg.replyThreadID, reply); err != nil {
		react("failed", true)
		return
	}
	r.uploadSlackAnswerFiles(ctx, driver, conn, msg.channelID, msg.replyThreadID, answerFiles)
	react("done", true)
}

// uploadSlackAnswerFiles sends the turn's answer files after the
// answer text and posts the Bun filesSkipped note for the files
// that did not arrive.
func (r *Registry) uploadSlackAnswerFiles(ctx context.Context, driver *SlackDriver, conn *MessagingConnection, channelID, threadTS string, files []messagingAnswerFile) {
	if len(files) == 0 {
		return
	}
	skipped := driver.Upload(ctx, channelID, threadTS, files)
	if len(skipped) > 0 {
		if _, err := driver.Post(ctx, channelID, threadTS, messagingFilesSkippedText(skipped)); err != nil && r.Logf != nil {
			r.Logf("connectors: slack filesSkipped note for workspace=%s failed: %v", conn.WorkspaceID, err)
		}
	}
}

// postSlackApprovalCard posts the approval card to the Slack
// channel that started the turn (Bun #approval for Slack): the
// same text as the Telegram card, rendered to mrkdwn by the
// driver, with Approve/Deny buttons carrying the shared registry
// tokens in their values. A failed post deletes the tokens, so
// the tap finds nothing instead of a dead card.
func (r *Registry) postSlackApprovalCard(req *acp.PendingRequest, conn *MessagingConnection, origin slackTurnOrigin) {
	text := telegramApprovalText(req)
	r.mu.Lock()
	entry, accept, decline, err := r.registerPendingApproval(req, conn.WorkspaceID, origin.threadKey, origin.channelID, origin.authorID, PlatformSlack, text)
	r.mu.Unlock()
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: slack approval token failed: %v", err)
		}
		return
	}
	driver := r.slackDriverFor(conn)
	buttons := []slackButton{
		{action: "accept", label: telegramApproveText, token: accept},
		{action: "decline", label: telegramDenyText, token: decline},
	}
	messageID, err := driver.PostButtons(context.Background(), origin.channelID, origin.threadKey, text, buttons)
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: slack approval card for workspace=%s failed: %v", conn.WorkspaceID, err)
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

// slackSweepStops drops expired stop tokens. Callers hold r.mu.
func (r *Registry) slackSweepStops(now time.Time) {
	for token, entry := range r.slackStops {
		if now.Sub(entry.createdAt) > slackStopTTL {
			delete(r.slackStops, token)
		}
	}
}

// slackRegisterStop stores one pending stop under its token.
// Callers hold r.mu.
func (r *Registry) slackRegisterStop(agentID, threadID, connectionID, channelID, authorID string) (string, *slackPendingStop, error) {
	token, err := telegramCallbackToken()
	if err != nil {
		return "", nil, err
	}
	if r.slackStops == nil {
		r.slackStops = map[string]*slackPendingStop{}
	}
	r.slackSweepStops(r.now())
	entry := &slackPendingStop{
		agentID:      agentID,
		threadID:     threadID,
		connectionID: connectionID,
		channelID:    channelID,
		authorID:     authorID,
		createdAt:    r.now(),
	}
	r.slackStops[token] = entry
	return token, entry, nil
}

// slackForgetStop drops one stop token. Callers hold r.mu.
func (r *Registry) slackForgetStop(token string) {
	if token == "" {
		return
	}
	delete(r.slackStops, token)
}

// slackResolveStop claims one pending stop by token (Bun #action's
// #stops lookup): the entry must exist and be fresh, belong to this
// connection, and the actor must be the author. A claimed entry is
// deleted, so a second tap finds nothing.
func (r *Registry) slackResolveStop(token, connectionID, actorID string) (*slackPendingStop, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.slackSweepStops(r.now())
	entry, ok := r.slackStops[token]
	if !ok {
		return nil, errTelegramStopUnknown
	}
	if entry.connectionID != connectionID {
		return nil, errTelegramStopWrongConnection
	}
	if actorID != entry.authorID {
		return nil, errTelegramStopWrongUser
	}
	delete(r.slackStops, token)
	return entry, nil
}

// postSlackWorking posts the working status message for a turn that
// is about to start (Bun "started" activity): the text plus a Stop
// button carrying the minted token. It returns the posted message
// id and the token; on a post failure it returns "" and forgets the
// token, so the turn still runs without a status post. The post is
// a plain message in the thread, not a reply to the origin.
func (r *Registry) postSlackWorking(ctx context.Context, driver *SlackDriver, conn *MessagingConnection, agentID, threadID, channelID, threadTS, authorID string) (string, string) {
	r.mu.Lock()
	token, entry, err := r.slackRegisterStop(agentID, threadID, conn.WorkspaceID, channelID, authorID)
	r.mu.Unlock()
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: slack stop token failed: %v", err)
		}
		return "", ""
	}
	buttons := []slackButton{{action: "stop", label: slackStopText, token: token}}
	messageID, err := driver.PostButtons(ctx, channelID, threadTS, slackWorkingText, buttons)
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: slack working post for workspace=%s failed: %v", conn.WorkspaceID, err)
		}
		r.mu.Lock()
		r.slackForgetStop(token)
		r.mu.Unlock()
		return "", ""
	}
	r.mu.Lock()
	entry.messageID = messageID
	r.mu.Unlock()
	return messageID, token
}

// removeSlackWorking deletes a working status post and forgets its
// stop token (Bun #deliverFinal without an answer).
func (r *Registry) removeSlackWorking(ctx context.Context, driver *SlackDriver, channelID, workingID, token string) {
	if workingID != "" {
		_ = driver.Remove(ctx, channelID, workingID)
	}
	r.mu.Lock()
	r.slackForgetStop(token)
	r.mu.Unlock()
}

// settleSlackWorking posts the turn answer over the working status
// post (Bun postAnswer with replaceMessageId): the first chunk
// edits the status, the rest post fresh. A failed settle is an
// error: the caller reacts failed. The stop token is forgotten
// either way.
func (r *Registry) settleSlackWorking(ctx context.Context, driver *SlackDriver, workingID, token, channelID, threadTS, reply string) error {
	defer func() {
		r.mu.Lock()
		r.slackForgetStop(token)
		r.mu.Unlock()
	}()
	if workingID == "" {
		_, err := driver.PostAnswer(ctx, channelID, threadTS, reply, "")
		return err
	}
	_, err := driver.PostAnswer(ctx, channelID, threadTS, reply, workingID)
	return err
}

// settleSlackWorkingStopped turns a working status post into
// "Stopped." (Bun finalPost for a cancelled turn); when the edit
// fails the post is removed instead. The stop token is forgotten
// either way.
func (r *Registry) settleSlackWorkingStopped(ctx context.Context, driver *SlackDriver, channelID, workingID, token string) {
	defer func() {
		r.mu.Lock()
		r.slackForgetStop(token)
		r.mu.Unlock()
	}()
	if workingID == "" {
		return
	}
	if err := driver.Edit(ctx, channelID, workingID, slackStoppedText); err != nil {
		_ = driver.Remove(ctx, channelID, workingID)
	}
}

// handleSlackAction resolves one Slack button tap (Bun
// SlackEventsTransport.deliver for interactivity, then the service
// #action): an approval tap answers the held ACP request, a stop
// tap interrupts the running turn. The ACP answer happens here —
// synchronously, a small stdin write — while the card edit runs in
// a goroutine, so the ingress read loop never waits on a Slack HTTP
// call. A stop tap runs in a goroutine instead: TurnInterrupt can
// wait up to 10s for the turn to unwind.
func (r *Registry) handleSlackAction(ctx context.Context, conn *MessagingConnection, action *slackInboundAction) {
	if action == nil {
		return
	}
	switch action.kind {
	case "stop":
		go r.resolveSlackStop(ctx, conn, action)
		return
	case "approval":
		r.resolveSlackApproval(ctx, conn, action)
		return
	default:
		if r.Logf != nil {
			r.Logf("connectors: slack action %s for workspace=%s dropped: unknown kind", action.kind, conn.WorkspaceID)
		}
	}
}

// resolveSlackApproval resolves one approval tap against the
// pending-approval registry (Bun #action for Slack, shared with
// Telegram: both tokens of one card name the same entry). The entry
// must exist, belong to this workspace, and the actor must be the
// allowed user. A resolved tap answers the held ACP request and
// edits the card with the outcome (the edit runs in a goroutine, so
// the read loop never waits on Slack); a stale or foreign tap is
// dropped, and a tap by anyone but the allowed user gets the
// private "only the requester" note (Bun postPrivate).
func (r *Registry) resolveSlackApproval(ctx context.Context, conn *MessagingConnection, action *slackInboundAction) {
	driver := r.slackDriverFor(conn)
	entry, err := r.telegramResolveApproval(action.token, conn.WorkspaceID, action.actorID)
	if err != nil {
		if err == errTelegramApprovalWrongUser {
			// The claim failed, so the entry is not returned:
			// peek at the allowed user for the private note.
			allowed, _ := r.telegramApprovalAllowedUser(action.token, conn.WorkspaceID)
			note := fmt.Sprintf(slackOnlyRequesterFmt, allowed)
			go func() {
				// Detached context: the parent request may return
				// (cancelling ctx) before the best-effort note
				// sends; give it its own short timeout instead of
				// silently never sending.
				noteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				defer cancel()
				_ = driver.PostPrivate(noteCtx, action.channelID, action.threadID, action.actorID, note)
			}()
		}
		if r.Logf != nil {
			r.Logf("connectors: slack approval tap for workspace=%s ignored: %v", conn.WorkspaceID, err)
		}
		return
	}
	ok := true
	if r.ApprovalResponder != nil {
		if err := r.ApprovalResponder(ctx, entry.requestID, action.decision); err != nil {
			ok = false
			if r.Logf != nil {
				r.Logf("connectors: slack approval answer for workspace=%s failed: %v", conn.WorkspaceID, err)
			}
		}
	} else if entry.request != nil {
		// No explicit responder: answer through the client that
		// holds the request (the turn driver's per-turn client).
		if err := entry.request.Respond(action.decision); err != nil {
			ok = false
			if r.Logf != nil {
				r.Logf("connectors: slack approval answer for workspace=%s failed: %v", conn.WorkspaceID, err)
			}
		}
	} else {
		ok = false
	}
	outcome := telegramApprovalOutcome(action.decision, action.actorID, ok)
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

// resolveSlackStop resolves one stop tap against the pending-stop
// registry (Bun #action's #stops lookup for Slack): the entry must
// exist, belong to this workspace, and the actor must be the
// author. A resolved tap interrupts the running turn. A stale or
// foreign tap is dropped; a tap by anyone but the author gets the
// private "only the requester" note.
func (r *Registry) resolveSlackStop(ctx context.Context, conn *MessagingConnection, action *slackInboundAction) {
	driver := r.slackDriverFor(conn)
	entry, err := r.slackResolveStop(action.token, conn.WorkspaceID, action.actorID)
	if err != nil {
		if err == errTelegramStopWrongUser {
			// The claim failed, so the entry is not returned:
			// peek at the author for the private note.
			author, _ := r.slackStopAuthor(action.token, conn.WorkspaceID)
			note := fmt.Sprintf(slackOnlyRequesterFmt, author)
			_ = driver.PostPrivate(ctx, action.channelID, action.threadID, action.actorID, note)
		}
		if r.Logf != nil {
			r.Logf("connectors: slack stop tap for workspace=%s ignored: %v", conn.WorkspaceID, err)
		}
		return
	}
	if r.TurnInterrupt == nil {
		if r.Logf != nil {
			r.Logf("connectors: slack stop tap for workspace=%s dropped: no turn interrupt wired", conn.WorkspaceID)
		}
		return
	}
	if !r.TurnInterrupt(ctx, entry.agentID) && r.Logf != nil {
		r.Logf("connectors: slack stop tap for workspace=%s: no turn running for agent %s", conn.WorkspaceID, entry.agentID)
	}
}

// slackStopAuthor peeks at the author of a pending stop without
// claiming it (the wrong-user note needs the author, and the claim
// returns nil on a wrong user — dereferencing the entry there
// panics). Mirrors discordStopAuthor.
func (r *Registry) slackStopAuthor(token, connectionID string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.slackStops[token]
	if !ok || entry.connectionID != connectionID {
		return "", false
	}
	return entry.authorID, true
}

// slackDecodeBody decodes one slack-delivery body (Bun
// SlackEventsTransport.deliver): the raw body bytes are the JSON
// Events API payload.
func slackDecodeBody(body []byte) (map[string]any, bool) {
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, false
	}
	return decoded, true
}
