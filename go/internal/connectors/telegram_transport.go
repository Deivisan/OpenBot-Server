package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
)

// Telegram live transport — receiving messages from a linked chat and
// answering them through the orchestrator agent (Bun
// src/backend/messaging/telegram/telegram-driver.ts,
// telegram-transport.ts, telegram-updates.ts and the #receive path of
// messaging-service.ts, fork pin e65d5921e7).
//
// Bun's flow, in order:
//  1. The transport delivers the ingress update: parse it, dedup by
//     update_id (last 2_000), and compute the event with
//     telegramUpdateEvent: a message, a callback action, a removal
//     (the bot left/was kicked, or the chat migrated), a rename
//     (new_chat_title), or nothing (my_chat_member, /start commands,
//     edited messages, anything for another chat).
//  2. A message becomes a turn of the connection's orchestrator agent
//     (#receive → #threads.receive): the agent is the record's
//     orchestrator, else the platform's shared one; with no agent the
//     adapter posts the telegramNoAgent status text. In a group only
//     a mention of the bot, a reply to the bot, or a message in an
//     ongoing reply chain reaches the agent; a direct message always
//     does. The turn runs on the agent's thread and its reply is
//     posted back through the adapter.
//  3. The adapter posts with sendMessage: chat_id, HTML text,
//     parse_mode HTML, link previews disabled, and telegramPlacement
//     (message_thread_id for forum topics, reply_parameters for a
//     reply). Answers are chunked at 3_800 characters
//     (telegramChunks/chunkMarkdown, fence-aware) and the first
//     chunk's message id is the answer's id. Reactions mark the
//     states: received 👀, done 👌, failed 💔, stopped 🫡.
//  4. A callback query is answered first (answerCallbackQuery, so
//     the spinner stops) and then resolves a pending approval
//     (a:/d:) or stop (s:) action.
//
// Go differences, all documented where they bite:
//   - Per-chat threads live in the threads store
//     (teamapi.EnsureMessagingLink over
//     projection_messaging_threads, wired by the daemon): the turn
//     runs on the chat's own thread (Registry.TurnRunnerToThread,
//     wired by the daemon to the turn driver), and every telegram
//     chat of that agent has its own conversation. Without the
//     store wired, the turn falls back to the orchestrator agent's
//     first task thread (Registry.TurnRunner) and every telegram
//     chat of that agent shares it. The reply still goes to
//     Telegram; the conversation is visible in the agent's chat.
//   - The turn text carries the Bun prompt context
//     (messagingPromptText): the earlier messages of the thread
//     and the message this one replies to, in the Bun sections,
//     before the message itself. The full Bun prompt header
//     (platform, place, author, guidance, saved memories) is
//     not built: those producers do not exist in the Go host.
//   - The adapter posts markdown rendered to HTML (parse_mode
//     HTML), one chunk at a time (Bun TelegramAdapter.#answerPart):
//     a chunk whose rendered HTML is over the Telegram text limit,
//     or whose HTML Telegram rejects as unparsable, goes out as
//     plain text instead (telegramPlainText, no parse_mode). Link
//     previews stay disabled, like Bun.
//   - Inbound files are not downloaded into the turn: the file
//     names ride as the message text when there is no text (Bun's
//     fileNames fallback), and downloading them needs the
//     file-transfer store wired to the transport (follow-up).
//   - Callback approval/stop actions are answered (the spinner
//     stops) but not resolved: resolving them needs a
//     pending-approval registry between the turn driver and the
//     connectors (follow-up); the transport logs the action.
//   - A 429 from Telegram retries like Bun's TelegramAdapter.#call:
//     up to 3 retries after the first attempt, waiting
//     min(max(retryAfter, 1), 60) seconds; a wait over 5s is logged
//     with the retry time (Bun dispatches a rate_limited connection
//     state with retryAt; the Go host has no live connection-state
//     dispatch, so the wait is logged instead).
//   - Group messages that are only in a reply chain (no mention, no
//     reply to the bot) still get a turn: Bun drops them when the
//     thread does not exist yet and no ping matches, but the Go
//     host has no threads store to know whether the thread exists.

// telegramChunkLimit is the per-message chunk size (Bun
// TELEGRAM_CHUNK_CHARACTERS = 3_800 in telegram-render.ts).
const telegramChunkLimit = 3800

// telegramRecentUpdates is the dedup window for update ids (Bun
// RECENT_UPDATES = 2_000 in telegram-transport.ts).
const telegramRecentUpdates = 2000

// telegramMaxRememberedMessages bounds the per-chat reply-chain map
// (message id -> thread key); the oldest entry is evicted past it.
const telegramMaxRememberedMessages = 1000

// telegramNoAgentText is the Bun user-facing text posted when no
// agent can answer a Telegram chat yet
// (status.messaging.telegramNoAgent, English source text
// byte-for-byte).
const telegramNoAgentText = "No agent can answer here yet. In OpenBot, open Marketplace > Apps > Telegram and click Add agent."

// telegramBusyText is the Bun user-facing text posted when the
// orchestrator agent already has a turn in flight
// (status.messaging.busy, English source text byte-for-byte).
const telegramBusyText = "Too many requests are waiting. Try again later."

// telegramReactions maps the Bun status reactions (telegram-driver.ts
// REACTIONS) to their emoji.
var telegramReactions = map[string]string{
	"received": "👀",
	"done":     "👌",
	"failed":   "💔",
	"stopped":  "🫡",
}

// telegramCall is one Telegram Bot API call through the ingress relay
// (Bun ingress.telegram.call). It is Registry.TelegramCall's type, so
// the driver and the transport share the same seam.
type telegramCall func(ctx context.Context, botID, method string, params json.RawMessage) (json.RawMessage, error)

// telegramChatState is the in-memory per-chat state the transport
// needs (Bun TelegramChats, telegram-chats.ts): the chat title, the
// bot username (for @mention stripping), remembered author names,
// the reply-chain map (message id -> thread key), and the recent
// update ids for dedup. Memory-only, like Bun without a history
// store: a restart drops it and it is rebuilt from new deliveries.
// Guarded by Registry.mu.
type telegramChatState struct {
	title       string
	botUsername string
	names       map[string]string
	threads     map[string]string
	threadOrder []string
	seen        map[int64]struct{}
	seenOrder   []int64
	// recent is the remembered inbound messages (Bun
	// TelegramChatState.#recent, RECENT_MESSAGES = 200), sorted by
	// numeric id: the history the earlier-files download reads.
	recent []telegramRememberedMessage
}

func newTelegramChatState(title, botUsername string) *telegramChatState {
	return &telegramChatState{
		title:       title,
		botUsername: botUsername,
		names:       map[string]string{},
		threads:     map[string]string{},
		seen:        map[int64]struct{}{},
	}
}

// name returns the remembered display name of a user id, or ""
// when unknown (Bun TelegramChats.name).
func (s *telegramChatState) name(userID string) string {
	return s.names[userID]
}

// rememberName records a user's display name (Bun
// TelegramChats.rememberName).
func (s *telegramChatState) rememberName(userID, name string) {
	if userID == "" || name == "" {
		return
	}
	s.names[userID] = name
}

// threadOf returns the thread key a message id belongs to, if the
// transport remembers it (Bun TelegramChats.threadOf).
func (s *telegramChatState) threadOf(messageID string) (string, bool) {
	key, ok := s.threads[messageID]
	return key, ok
}

// rememberThread records that a message id belongs to a thread key
// (Bun TelegramChats.rememberThread), evicting the oldest entry past
// the cap.
func (s *telegramChatState) rememberThread(messageID, threadKey string) {
	if _, ok := s.threads[messageID]; !ok {
		s.threadOrder = append(s.threadOrder, messageID)
		if len(s.threadOrder) > telegramMaxRememberedMessages {
			delete(s.threads, s.threadOrder[0])
			s.threadOrder = s.threadOrder[1:]
		}
	}
	s.threads[messageID] = threadKey
}

// rememberUpdate reports whether an update id was already delivered
// (Bun TelegramTransport.#remember): true means a duplicate to drop.
// The first sighting is recorded, evicting the oldest past the cap.
func (s *telegramChatState) rememberUpdate(updateID int64) bool {
	if _, ok := s.seen[updateID]; ok {
		return true
	}
	s.seen[updateID] = struct{}{}
	s.seenOrder = append(s.seenOrder, updateID)
	if len(s.seenOrder) > telegramRecentUpdates {
		delete(s.seen, s.seenOrder[0])
		s.seenOrder = s.seenOrder[1:]
	}
	return false
}

// telegramRememberedMessage is one inbound message the transport
// remembers for the thread history (Bun TelegramMessage in
// telegram-chats.ts): id, thread, author and files, plus whether
// its files already rode a turn (given). The link historyCursor
// is the persisted form of that coverage — the cursor is advanced
// to the current message when its turn starts, and history()
// filters by it — while the flag guards this process when the
// link store is not wired.
type telegramRememberedMessage struct {
	id         string
	threadKey  string
	authorID   string
	authorName string
	// text is the message text as the turn sees it (the
	// mention-stripped text, or the file names when there is no
	// text): the Bun prompt context renders it in the earlier
	// messages block.
	text   string
	sentAt int64 // unix seconds (Bun sentAt, ISO)
	files  []telegramInboundFile
	given  bool
}

// telegramRecentMessages is the Bun RECENT_MESSAGES cap
// (telegram-chats.ts): at most 200 remembered messages per chat.
const telegramRecentMessages = 200

// telegramPrecedingMessages is the Bun PRECEDING_MESSAGES cap
// (telegram-chats.ts): at most 10 preceding messages from the
// 15-minute window of a standalone group message.
const telegramPrecedingMessages = 10

// telegramPrecedingWindow is the Bun PRECEDING_WINDOW_MS
// (telegram-chats.ts): 15 minutes before a standalone group
// message.
const telegramPrecedingWindow = 15 * time.Minute

// telegramMessageIDNum parses a Telegram message id the way Bun
// does (Number(id)); unparsable ids sort as 0.
func telegramMessageIDNum(id string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// rememberMessage records an inbound message for the thread
// history (Bun TelegramChatState.rememberMessage): deduped by id,
// sorted by numeric id, oldest evicted past the cap. The first
// sighting wins, like Bun (it returns early when the id exists).
func (s *telegramChatState) rememberMessage(entry telegramRememberedMessage) {
	for _, existing := range s.recent {
		if existing.id == entry.id {
			return
		}
	}
	s.recent = append(s.recent, entry)
	sort.Slice(s.recent, func(i, j int) bool {
		return telegramMessageIDNum(s.recent[i].id) < telegramMessageIDNum(s.recent[j].id)
	})
	if len(s.recent) > telegramRecentMessages {
		s.recent = s.recent[len(s.recent)-telegramRecentMessages:]
	}
}

// history returns the messages before beforeID that a turn may
// still give files from (Bun TelegramChatState.history), in
// ascending id order. When the thread key is the message itself
// (a standalone group message keys its own thread by its id),
// it is the messages in the 15-minute window before it, newest
// 10; otherwise it is the messages of the thread before it.
// afterID, when set, is the lower bound (Bun link historyCursor,
// read from the link row and advanced to the current message when
// its turn starts). The given flag (markGiven) does the same job
// in memory for links the store never saw.
func (s *telegramChatState) history(threadKey, afterID, beforeID string) []telegramRememberedMessage {
	before := telegramMessageIDNum(beforeID)
	after := telegramMessageIDNum(afterID)
	if threadKey == beforeID {
		var since int64
		for _, entry := range s.recent {
			if entry.id == beforeID {
				since = entry.sentAt
				break
			}
		}
		if since == 0 {
			since = time.Now().Unix()
		}
		since -= int64(telegramPrecedingWindow / time.Second)
		var out []telegramRememberedMessage
		for _, entry := range s.recent {
			id := telegramMessageIDNum(entry.id)
			if id < before && entry.sentAt >= since && (afterID == "" || id > after) {
				out = append(out, entry)
			}
		}
		if len(out) > telegramPrecedingMessages {
			out = out[len(out)-telegramPrecedingMessages:]
		}
		return out
	}
	var out []telegramRememberedMessage
	for _, entry := range s.recent {
		id := telegramMessageIDNum(entry.id)
		if entry.threadKey == threadKey && id < before && (afterID == "" || id > after) {
			out = append(out, entry)
		}
	}
	return out
}

// markGiven records that the given remembered messages are covered
// by a turn that started (Bun advances the link historyCursor to
// the message): their files are not given again by a later turn.
// Entries history() did not return stay ungiven in memory, but
// the persisted cursor already passed them, so they are not
// returned again either.
func (s *telegramChatState) markGiven(ids ...string) {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	for i := range s.recent {
		if _, ok := set[s.recent[i].id]; ok {
			s.recent[i].given = true
		}
	}
}

// TelegramDriver is the Telegram adapter (Bun TelegramAdapter,
// telegram-driver.ts): it posts, reacts and answers callbacks for
// one linked chat through the ingress relay. It implements the
// connectors Driver interface, so Registry.Send delivers through it.
// The driver is stateless: the connection record stays the source of
// truth in the registry, and the driver snapshot is only what
// RegisterDriver stores at link/load time.
type TelegramDriver struct {
	chatID       string
	botID        string
	title        string
	botUsername  string
	orchestrator *string
	names        map[string]string
	call         telegramCall
	// sleep waits out a Telegram 429 retry-after; it is the
	// Registry.TelegramSleep hook when set, else the real wait.
	sleep func(ctx context.Context, d time.Duration) error
	// uploadFile hands file bytes to the relay upload (the
	// Registry.TelegramFileUpload seam when set); nil means the
	// host has no relay upload and answer files are skipped.
	uploadFile func(ctx context.Context, token, path string) (int64, error)
	logf       func(format string, args ...any)
}

// telegramRateLimitRetries is the Bun RATE_LIMIT_RETRIES
// (telegram-driver.ts): a 429 retries at most 3 times after the
// first attempt, for 4 calls total.
const telegramRateLimitRetries = 3

// telegramRateLimitWaitLimitS caps the 429 wait at 60s (Bun
// RATE_LIMIT_WAIT_LIMIT_S).
const telegramRateLimitWaitLimitS = 60

// telegramRateLimitNoticeAfterS is the Bun RATE_LIMIT_NOTICE_S: a
// wait over 5s reports the rate limit (Bun dispatches a
// rate_limited connection state; the Go host has no live
// connection-state dispatch, so the wait is logged).
const telegramRateLimitNoticeAfterS = 5

// NewTelegramDriver builds the driver for a linked chat. A nil call
// means the host has no telegram ingress: Send answers an honest
// error instead of pretending the message went out. names is a
// snapshot of the remembered display names for @mention rendering
// (nil means no names are known); the driver copies it. A nil sleep
// means the real wait for 429 retries.
func NewTelegramDriver(chatID, botID, title, botUsername string, orchestrator *string, names map[string]string, call telegramCall, sleep func(ctx context.Context, d time.Duration) error, logf func(format string, args ...any)) *TelegramDriver {
	var snapshot map[string]string
	if len(names) > 0 {
		snapshot = make(map[string]string, len(names))
		for id, name := range names {
			snapshot[id] = name
		}
	}
	if sleep == nil {
		sleep = telegramSleepDefault
	}
	return &TelegramDriver{
		chatID:       chatID,
		botID:        botID,
		title:        title,
		botUsername:  botUsername,
		orchestrator: orchestrator,
		names:        snapshot,
		call:         call,
		sleep:        sleep,
		logf:         logf,
	}
}

// telegramSleepDefault waits the full duration unless ctx ends
// first (Bun Effect.sleep is interruptible the same way).
func telegramSleepDefault(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// callTelegram performs one Telegram Bot API call with the Bun 429
// retry (TelegramAdapter.#call): a 429 CallError retries up to
// telegramRateLimitRetries times, waiting
// min(max(retryAfter, 1), 60) seconds — retryAfter absent counts
// as 1, like Bun's retryAfter ?? 1. A wait over
// telegramRateLimitNoticeAfterS seconds is logged with the retry
// time. Any other error, or a 429 past the retry budget, returns
// at once. Every driver call goes through here so send, react and
// callback answers all retry; link-time getMe and disconnect
// leaveChat call Registry.TelegramCall directly, as in Bun (the
// gateway, not the adapter's #call), and do not retry.
func (d *TelegramDriver) callTelegram(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	for attempt := 0; ; attempt++ {
		result, err := d.call(ctx, d.botID, method, params)
		if err == nil {
			return result, nil
		}
		var ce *ingress.CallError
		if !errors.As(err, &ce) || ce.Code != 429 || attempt >= telegramRateLimitRetries {
			return nil, err
		}
		waitS := ce.RetryAfter
		if waitS < 1 {
			waitS = 1
		}
		if waitS > telegramRateLimitWaitLimitS {
			waitS = telegramRateLimitWaitLimitS
		}
		wait := time.Duration(waitS) * time.Second
		if waitS > telegramRateLimitNoticeAfterS && d.logf != nil {
			d.logf("connectors: telegram rate limited, retrying %s after %s", method, wait)
		}
		if err := d.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// mentionName resolves a numeric user id to its remembered display
// name for a tg://user link (Bun telegramHtml mentionName: the chat
// state's name, falling back to the id itself).
func (d *TelegramDriver) mentionName(userID string) string {
	if d.names != nil {
		if name, ok := d.names[userID]; ok {
			return name
		}
	}
	return userID
}

func (d *TelegramDriver) Platform() Platform { return PlatformTelegram }

// Connection returns the connection shape this driver reports: the
// link-time snapshot. The registry record is the live shape; the
// driver snapshot is only stored by RegisterDriver at link/load.
func (d *TelegramDriver) Connection() MessagingConnection {
	return MessagingConnection{
		WorkspaceID:         d.chatID,
		Platform:            PlatformTelegram,
		Enabled:             true,
		State:               "connected",
		WorkspaceName:       d.title,
		BotUserID:           &d.botID,
		MissingScopes:       []string{},
		Credentials:         "saved",
		OrchestratorAgentID: d.orchestrator,
	}
}

// Send delivers msg to the chat: msg.To is the chat id (the driver's
// own chat when empty), msg.ReplyTo is the message id to reply to.
// The text is chunked at 3_800 UTF-16 units and each chunk is a
// separate sendMessage; the first chunk's message id is returned (Bun
// postAnswer returns firstId).
func (d *TelegramDriver) Send(ctx context.Context, msg OutgoingMessage) (string, error) {
	to := msg.To
	if to == "" {
		to = d.chatID
	}
	return d.Post(ctx, to, "", msg.ReplyTo, msg.Text)
}

// Post sends markdown text to a chat with placement: threadKey is
// the telegram thread ("dm" for a direct chat, "t<N>" for a forum
// topic, anything else is ignored for placement) and replyTo is the
// message id to reply to. Each markdown chunk is rendered to HTML
// and sent with parse_mode HTML (Bun TelegramAdapter.#answerPart);
// a chunk whose HTML is over the Telegram text limit, or whose HTML
// Telegram rejects as unparsable, goes out as plain text instead.
// It returns the first chunk's message id.
func (d *TelegramDriver) Post(ctx context.Context, chatID, threadKey, replyTo, markdown string) (string, error) {
	if d.call == nil {
		return "", errUnsupported("telegram driver is not configured on this host")
	}
	if strings.TrimSpace(markdown) == "" {
		return "", errInvalid("message text must not be empty")
	}
	chatNum, err := telegramChatNumber(chatID)
	if err != nil {
		return "", err
	}
	var firstID string
	for i, chunk := range telegramChunks(markdown, telegramChunkLimit) {
		id, err := d.postTelegramChunk(ctx, chatNum, threadKey, replyTo, chunk)
		if err != nil {
			return "", err
		}
		if i == 0 {
			firstID = id
		}
	}
	return firstID, nil
}

// postTelegramChunk sends one markdown chunk (Bun #answerPart): the
// chunk is rendered to HTML and sent with parse_mode HTML, unless
// the HTML is over the Telegram text limit (32_000 bytes), in which
// case the plain text goes out without parse_mode. When Telegram
// rejects the HTML as unparsable (400 "can't parse entities"), the
// same chunk is retried once as plain text; any other failure is
// returned as-is.
func (d *TelegramDriver) postTelegramChunk(ctx context.Context, chatNum int64, threadKey, replyTo, markdown string) (string, error) {
	return d.postTelegramChunkWithMarkup(ctx, chatNum, threadKey, replyTo, markdown, nil)
}

// TelegramInlineButton is one button of an inline keyboard (Bun
// MessageButton: action + label + token, rendered as callback_data
// "<prefix><token>" by the caller).
type TelegramInlineButton struct {
	Text         string
	CallbackData string
}

// PostButtons sends markdown text with an inline keyboard (Bun
// TelegramAdapter.#content: reply_markup with one row of buttons).
// The buttons ride the first chunk only — approval cards are short
// and never chunk — and the reply_markup survives the plain-text
// fallback of an unparsable chunk. It returns the first chunk's
// message id.
func (d *TelegramDriver) PostButtons(ctx context.Context, chatID, threadKey, replyTo, markdown string, buttons []TelegramInlineButton) (string, error) {
	if d.call == nil {
		return "", errUnsupported("telegram driver is not configured on this host")
	}
	if strings.TrimSpace(markdown) == "" {
		return "", errInvalid("message text must not be empty")
	}
	chatNum, err := telegramChatNumber(chatID)
	if err != nil {
		return "", err
	}
	var markup map[string]any
	if len(buttons) > 0 {
		row := make([]map[string]any, 0, len(buttons))
		for _, b := range buttons {
			row = append(row, map[string]any{"text": b.Text, "callback_data": b.CallbackData})
		}
		markup = map[string]any{"inline_keyboard": []any{row}}
	}
	var firstID string
	for i, chunk := range telegramChunks(markdown, telegramChunkLimit) {
		// The buttons ride the first chunk only: an approval card is
		// capped at ~2_500 units and never chunks, but a longer text
		// must not re-mint the keyboard on every chunk.
		markupForChunk := markup
		if i > 0 {
			markupForChunk = nil
		}
		id, err := d.postTelegramChunkWithMarkup(ctx, chatNum, threadKey, replyTo, chunk, markupForChunk)
		if err != nil {
			return "", err
		}
		if i == 0 {
			firstID = id
		}
	}
	return firstID, nil
}

// postTelegramChunkWithMarkup is postTelegramChunk with an optional
// reply_markup on the send (Bun #answerPart + #content: the markup
// belongs to the post, so it is attached to the first send and kept
// on the plain-text retry).
func (d *TelegramDriver) postTelegramChunkWithMarkup(ctx context.Context, chatNum int64, threadKey, replyTo, markdown string, markup map[string]any) (string, error) {
	html := telegramHTML(markdown, d.mentionName)
	if len(html) > telegramTextLimit {
		return d.sendTelegramTextWithMarkup(ctx, chatNum, threadKey, replyTo, telegramPlainText(markdown), false, markup)
	}
	id, err := d.sendTelegramTextWithMarkup(ctx, chatNum, threadKey, replyTo, html, true, markup)
	if err != nil && telegramUnparsable(err) {
		if d.logf != nil {
			d.logf("connectors: telegram HTML rejected as unparsable, retrying as plain text: %v", err)
		}
		return d.sendTelegramTextWithMarkup(ctx, chatNum, threadKey, replyTo, telegramPlainText(markdown), false, markup)
	}
	return id, err
}

// sendTelegramTextWithMarkup is sendTelegramText with an optional
// reply_markup (nil means none).
func (d *TelegramDriver) sendTelegramTextWithMarkup(ctx context.Context, chatNum int64, threadKey, replyTo, text string, html bool, markup map[string]any) (string, error) {
	params := map[string]any{
		"chat_id":              chatNum,
		"text":                 text,
		"link_preview_options": map[string]any{"is_disabled": true},
	}
	if html {
		params["parse_mode"] = "HTML"
	}
	if markup != nil {
		params["reply_markup"] = markup
	}
	for key, value := range telegramPlacement(threadKey, replyTo) {
		params[key] = value
	}
	return d.sendMessage(ctx, params)
}

// Edit rewrites a posted message (Bun TelegramAdapter.edit /
// editMessageText): the markdown is rendered to HTML like a post,
// with the same plain-text fallback on unparsable HTML. The buttons
// of the edited message are dropped — an answered card keeps no
// live buttons.
func (d *TelegramDriver) Edit(ctx context.Context, chatID, messageID, markdown string) error {
	if d.call == nil {
		return errUnsupported("telegram driver is not configured on this host")
	}
	if strings.TrimSpace(markdown) == "" {
		return errInvalid("message text must not be empty")
	}
	chatNum, err := telegramChatNumber(chatID)
	if err != nil {
		return err
	}
	msgNum, err := strconv.ParseInt(strings.TrimSpace(messageID), 10, 64)
	if err != nil || msgNum <= 0 {
		return errInvalid("message id must be a positive number")
	}
	html := telegramHTML(markdown, d.mentionName)
	text, isHTML := html, true
	if len(html) > telegramTextLimit {
		text, isHTML = telegramPlainText(markdown), false
	}
	if err := d.editTelegramText(ctx, chatNum, msgNum, text, isHTML); err != nil && telegramUnparsable(err) {
		if d.logf != nil {
			d.logf("connectors: telegram HTML edit rejected as unparsable, retrying as plain text: %v", err)
		}
		return d.editTelegramText(ctx, chatNum, msgNum, telegramPlainText(markdown), false)
	} else {
		return err
	}
}

// Remove deletes a posted message (Bun TelegramAdapter.remove /
// deleteMessage): the working status post goes away when the turn
// ends without an answer to edit into it.
func (d *TelegramDriver) Remove(ctx context.Context, chatID, messageID string) error {
	if d.call == nil {
		return errUnsupported("telegram driver is not configured on this host")
	}
	chatNum, err := telegramChatNumber(chatID)
	if err != nil {
		return err
	}
	msgNum, err := strconv.ParseInt(strings.TrimSpace(messageID), 10, 64)
	if err != nil || msgNum <= 0 {
		return errInvalid("message id must be a positive number")
	}
	params, err := json.Marshal(map[string]any{
		"chat_id":    chatNum,
		"message_id": msgNum,
	})
	if err != nil {
		return err
	}
	if _, err := d.callTelegram(ctx, "deleteMessage", params); err != nil {
		return err
	}
	return nil
}

// editTelegramText sends one editMessageText (Bun #editText).
func (d *TelegramDriver) editTelegramText(ctx context.Context, chatNum, messageID int64, text string, html bool) error {
	params := map[string]any{
		"chat_id":              chatNum,
		"message_id":           messageID,
		"text":                 text,
		"link_preview_options": map[string]any{"is_disabled": true},
	}
	if html {
		params["parse_mode"] = "HTML"
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	if _, err := d.callTelegram(ctx, "editMessageText", raw); err != nil {
		return err
	}
	return nil
}

// sendTelegramText sends one sendMessage with the given text and
// parse_mode (Bun #postText): HTML posts carry parse_mode HTML,
// plain posts carry none. Link previews stay disabled either way.
func (d *TelegramDriver) sendTelegramText(ctx context.Context, chatNum int64, threadKey, replyTo, text string, html bool) (string, error) {
	return d.sendTelegramTextWithMarkup(ctx, chatNum, threadKey, replyTo, text, html, nil)
}

// sendMessage performs one sendMessage call and returns the posted
// message id (Bun TelegramAdapter.#posted: no message id is an
// adapter error).
func (d *TelegramDriver) sendMessage(ctx context.Context, params map[string]any) (string, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return "", err
	}
	result, err := d.callTelegram(ctx, "sendMessage", raw)
	if err != nil {
		return "", err
	}
	var answered struct {
		MessageID *int64 `json:"messageId"`
		Result    *struct {
			MessageID *int64 `json:"message_id"`
		} `json:"result"`
	}
	if err := json.Unmarshal(result, &answered); err != nil {
		return "", errHost("telegram sendMessage returned an unreadable result")
	}
	var id *int64
	switch {
	case answered.MessageID != nil:
		id = answered.MessageID
	case answered.Result != nil && answered.Result.MessageID != nil:
		id = answered.Result.MessageID
	}
	if id == nil {
		return "", errHost("telegram sendMessage returned no message id")
	}
	return strconv.FormatInt(*id, 10), nil
}

// React sets or clears a status reaction on a message (Bun
// TelegramAdapter.react/addEmoji: setMessageReaction with one emoji
// or an empty list). A failure is returned to the caller; the
// transport treats it as best-effort.
func (d *TelegramDriver) React(ctx context.Context, messageID, reaction string, on bool) error {
	if d.call == nil {
		return errUnsupported("telegram driver is not configured on this host")
	}
	chatNum, err := telegramChatNumber(d.chatID)
	if err != nil {
		return err
	}
	msgNum, err := strconv.ParseInt(strings.TrimSpace(messageID), 10, 64)
	if err != nil {
		return errInvalid("telegram message id must be numeric")
	}
	emoji, ok := telegramReactions[reaction]
	if !ok {
		return errInvalid("unknown telegram reaction")
	}
	var reactionList []any
	if on {
		reactionList = []any{map[string]any{"type": "emoji", "emoji": emoji}}
	} else {
		reactionList = []any{}
	}
	params, err := json.Marshal(map[string]any{
		"chat_id":    chatNum,
		"message_id": msgNum,
		"reaction":   reactionList,
	})
	if err != nil {
		return err
	}
	_, err = d.callTelegram(ctx, "setMessageReaction", params)
	return err
}

// AnswerCallback answers a callback query so the client's spinner
// stops (Bun TelegramTransport.deliver: answerCallbackQuery before
// the action reaches the sink).
func (d *TelegramDriver) AnswerCallback(ctx context.Context, callbackQueryID string) error {
	if d.call == nil {
		return errUnsupported("telegram driver is not configured on this host")
	}
	params, err := json.Marshal(map[string]any{"callback_query_id": callbackQueryID})
	if err != nil {
		return err
	}
	_, err = d.callTelegram(ctx, "answerCallbackQuery", params)
	return err
}

// telegramChatNumber parses a chat id into the JSON number
// sendMessage needs (Bun #chatNumber: Number(platformChannelId)).
// Telegram chat ids are decimal strings, negative for groups.
func telegramChatNumber(chatID string) (int64, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(chatID), 10, 64)
	if err != nil {
		return 0, errInvalid("telegram chat id must be numeric")
	}
	return n, nil
}

// telegramPlacement builds the send placement for a target (Bun
// telegramPlacement in telegram-updates.ts): message_thread_id for
// a forum topic ("t<N>", N > 0) and reply_parameters when the reply
// target is a numeric message id.
func telegramPlacement(threadKey, replyTo string) map[string]any {
	out := map[string]any{}
	topic := int64(0)
	if strings.HasPrefix(threadKey, "t") {
		if n, err := strconv.ParseInt(threadKey[1:], 10, 64); err == nil {
			topic = n
		}
	}
	if topic > 0 {
		out["message_thread_id"] = topic
	}
	replyID := int64(0)
	if n, err := strconv.ParseInt(strings.TrimSpace(replyTo), 10, 64); err == nil {
		replyID = n
	} else if n, err := strconv.ParseInt(strings.TrimSpace(threadKey), 10, 64); err == nil {
		replyID = n
	}
	if replyID > 0 {
		out["reply_parameters"] = map[string]any{
			"message_id":                  replyID,
			"allow_sending_without_reply": true,
		}
	}
	return out
}

// telegramChunks splits markdown into chunks of at most limit UTF-16
// units, mirroring Bun chunkMarkdown (messaging-chunks.ts) at the
// Telegram limit: lines accumulate, a line longer than the limit is
// hard-split (never splitting a rune — astral characters count two
// units), and code fences are closed at a chunk boundary and reopened
// in the next chunk. Lengths are UTF-16 units, the unit JS .length
// and the repo's wire rule count in.
func telegramChunks(text string, limit int) []string {
	const fence = "```"
	reserve := len(fence) + 1
	chunks := []string{}
	current := ""
	inFence := false
	flush := func() {
		if strings.TrimSpace(current) == "" {
			return
		}
		if inFence {
			chunks = append(chunks, current+"\n"+fence)
			current = fence
		} else {
			chunks = append(chunks, current)
			current = ""
		}
	}
	for _, line := range strings.Split(text, "\n") {
		pieces := []string{line}
		if telegramUTF16Len(line) > limit-reserve*2 {
			pieces = telegramHardSplit(line, limit-reserve*2)
		}
		for _, piece := range pieces {
			next := piece
			if current != "" {
				next = current + "\n" + piece
			}
			extra := 0
			if inFence {
				extra = reserve
			}
			if telegramUTF16Len(next)+extra > limit {
				flush()
				if current != "" {
					current = current + "\n" + piece
				} else {
					current = piece
				}
			} else {
				current = next
			}
		}
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), fence) {
			inFence = !inFence
		}
	}
	if strings.TrimSpace(current) != "" && current != fence {
		chunks = append(chunks, current)
	}
	if len(chunks) == 0 {
		return []string{""}
	}
	return chunks
}

// telegramHardSplit splits a long line into pieces of at most size
// runes.
func telegramHardSplit(line string, size int) []string {
	parts := []string{}
	start := 0
	units := 0
	for i, r := range line {
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if units+w > size {
			parts = append(parts, line[start:i])
			start = i
			units = 0
		}
		units += w
	}
	parts = append(parts, line[start:])
	return parts
}

// telegramUTF16Len is the length of s in UTF-16 code units — the
// unit JS .length and the Telegram/Bun chunk limits count in.
func telegramUTF16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// telegramEscapeHTML escapes text for an HTML parse_mode post (Bun
// escapeHtml in telegram-render.ts): & first, then < and >. It does
// not escape quotes — the renderer only uses it on text content,
// never on attribute values except the href it builds itself.
func telegramEscapeHTML(text string) string {
	replacer := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return replacer.Replace(text)
}

// errTelegramTurnBusy reports whether err is a turn-busy failure
// (teamapi turn_busy, surfaced by the turn driver when the agent
// already has a turn in flight).
func errTelegramTurnBusy(err error) bool {
	var te *teamapi.Error
	return errors.As(err, &te) && te.Code == "turn_busy"
}

// errTelegramTurnInterrupted reports whether err is a turn
// interrupted by a stop (turns.ErrInterrupted, surfaced by the turn
// driver when the agent's turn was cancelled mid-flight).
func errTelegramTurnInterrupted(err error) bool {
	return errors.Is(err, turns.ErrInterrupted)
}

// telegramDriverFor builds the transient driver for a connection
// record: the transport posts through it instead of depending on the
// registered driver, so a delivery is answered even when the record
// was restored without a driver registration.
func (r *Registry) telegramDriverFor(conn *MessagingConnection) *TelegramDriver {
	var botID string
	if conn.BotUserID != nil {
		botID = *conn.BotUserID
	}
	username := ""
	if state := r.telegramChats[conn.WorkspaceID]; state != nil {
		username = state.botUsername
	}
	driver := NewTelegramDriver(conn.WorkspaceID, botID, conn.WorkspaceName, username, conn.OrchestratorAgentID, r.telegramMentionNames(conn.WorkspaceID), r.TelegramCall, r.TelegramSleep, r.Logf)
	// The relay upload seam rides the driver: answer files need
	// it, and the daemon wires it to ingress.UploadTelegramFile
	// next to TelegramFileDownload. Nil means no relay upload
	// and the files are skipped honestly.
	driver.uploadFile = r.TelegramFileUpload
	return driver
}

// telegramMentionNames snapshots the remembered display names of a
// chat for the driver's @mention rendering (Bun TelegramChats.name).
// The copy is safe to read off the registry lock; the driver holds
// the snapshot for the life of the post.
func (r *Registry) telegramMentionNames(chatID string) map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.telegramChats[chatID]
	if state == nil || len(state.names) == 0 {
		return nil
	}
	names := make(map[string]string, len(state.names))
	for id, name := range state.names {
		names[id] = name
	}
	return names
}

// telegramChatStateFor returns the per-chat state, creating it when
// the chat is first seen. Call with r.mu held.
func (r *Registry) telegramChatStateFor(chatID, title string) *telegramChatState {
	if r.telegramChats == nil {
		r.telegramChats = map[string]*telegramChatState{}
	}
	state, ok := r.telegramChats[chatID]
	if !ok {
		state = newTelegramChatState(title, "")
		r.telegramChats[chatID] = state
	}
	if title != "" {
		state.title = title
	}
	return state
}

// deliverTelegramUpdate is the transport entry point for a non-link
// Telegram delivery (Bun MessagingService.#deliverTelegram after the
// link short-circuit, plus TelegramTransport.deliver). It finds the
// connection for the chat, drops deliveries for unknown chats, for a
// bot id that does not match the record, and for disabled or removed
// connections, then parses the update, dedups by update_id, computes
// the event and dispatches it. A delivery that is not a link and not
// a message, action, removal or rename is ignored without an error,
// like Bun returning OK for it. The turn runs synchronously and can
// take minutes; the daemon already runs HandleTelegramDelivery on a
// goroutine off the ingress read loop.
func (r *Registry) deliverTelegramUpdate(ctx context.Context, d ingress.Delivery) {
	r.mu.Lock()
	conn, ok := r.connections[PlatformTelegram][d.ChatID]
	if !ok {
		r.mu.Unlock()
		return
	}
	record := *conn
	if record.BotUserID != nil && *record.BotUserID != "" && *record.BotUserID != d.BotID {
		r.mu.Unlock()
		return
	}
	if !record.Enabled || record.State == "removed" {
		r.mu.Unlock()
		return
	}
	state := r.telegramChatStateFor(d.ChatID, d.Title)
	update, ok := ingress.ParseTelegramUpdate(d.Body)
	if !ok {
		r.mu.Unlock()
		return
	}
	if updateID, ok := telegramUpdateID(update); ok && state.rememberUpdate(updateID) {
		r.mu.Unlock()
		return
	}
	// The event computation only touches the in-memory chat state
	// (names, reply chains), so it runs under the lock; the turn
	// below runs unlocked.
	event := telegramUpdateEvent(update, d.BotID, d.ChatID, state)
	r.mu.Unlock()
	if event == nil {
		return
	}
	switch event.kind {
	case telegramEventMessage:
		r.receiveTelegramMessage(ctx, &record, event.message)
	case telegramEventAction:
		r.handleTelegramAction(ctx, &record, event.callbackQueryID, event.action)
	case telegramEventRemoved:
		r.handleTelegramRemoved(ctx, &record, event.migratedTo)
	case telegramEventRenamed:
		r.handleTelegramRenamed(ctx, &record, event.title)
	}
}

// receiveTelegramMessage runs one inbound message through the
// orchestrator agent and posts the reply (Bun #receive). The agent
// is the connection's orchestrator; with none assigned the adapter
// posts the telegramNoAgent text. The message's own files, the
// quoted message's files, and the files of earlier messages in
// the thread that have not been given yet are downloaded first
// and ride the turn as attachment drafts (Bun #download); a file
// that does not arrive stays a name in the text, with the Bun
// note saying why. With the threads store wired the
// turn runs on the chat's own thread (Bun MessagingThreads.receive
// over the link store); without it, or when the link lookup fails,
// it falls back to the agent's first task thread through
// TurnRunner. With neither runner wired the message is dropped
// with a warning. A busy agent posts the busy text; a failed turn
// reacts failed and posts nothing; an empty reply posts nothing.
// Reactions mark the outcome (received on accept, done on post,
// failed on error); a reaction failure is best-effort and never
// blocks the answer.
func (r *Registry) receiveTelegramMessage(ctx context.Context, conn *MessagingConnection, msg *telegramInboundMessage) {
	driver := r.telegramDriverFor(conn)
	react := func(reaction string, on bool) {
		if msg.messageID == "" {
			return
		}
		if err := driver.React(ctx, msg.messageID, reaction, on); err != nil && r.Logf != nil {
			r.Logf("connectors: telegram react %s failed: %v", reaction, err)
		}
	}
	if conn.OrchestratorAgentID == nil || *conn.OrchestratorAgentID == "" {
		_, _ = driver.Post(ctx, conn.WorkspaceID, msg.threadKey, msg.messageID, telegramNoAgentText)
		return
	}
	agentID := *conn.OrchestratorAgentID
	if r.TurnRunner == nil && r.TurnRunnerToThread == nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram message for chat=%s dropped: no turn runner wired", conn.WorkspaceID)
		}
		return
	}
	text := msg.text
	// Accept first (the received reaction), then resolve the
	// thread: the link lookup is local SQLite, but the reaction
	// should not wait on it.
	react("received", true)
	// Download the three groups of files (Bun #download before
	// threads.receive): the message's own files, the quoted
	// message's files, and the files of earlier messages in the
	// thread that have not been given yet. The quoted files
	// arrive through the remembered history — Bun's quote path
	// is dead for Telegram (the parser never sets
	// replyTo.messageId/files), so the reply was remembered in
	// chat state and its files come through history() below.
	// Earlier files only ride when the message itself has none
	// (Bun hasOwnFiles), only in non-direct chats (Bun history
	// is only for non-direct), and only once (Bun advances the
	// link historyCursor past the message when its turn starts;
	// Go persists the same cursor on the link, and the
	// in-memory given flag still guards this process). The caps
	// — 10 files, 100 MiB per file, 250 MiB total — are enforced
	// across the groups together by one shared budget.
	type telegramEarlierFile struct {
		file  telegramInboundFile
		label string // "author: name" for the Bun given/not-given notes
	}
	var earlier []telegramEarlierFile
	var historyIDs []string
	// Resolve the link before the history fetch: its stored
	// cursor is the lower bound (Bun #receive passes
	// existing?.historyCursor to adapter.history), and its
	// thread runs the turn below. A nil link means the legacy
	// runner serves the message (or it is dropped when there
	// is none).
	threadID, link := r.telegramThreadFor(ctx, conn, agentID, msg)
	cursor := messagingHistoryCursor(link)
	// contextMessages is the earlier-messages block of the Bun
	// prompt context (messagingPromptText): the remembered
	// messages after the link cursor and before this one, oldest
	// first — unlike the files above, the context rides whether
	// or not the message has its own files. Messages the cursor
	// already passed are out of the context too (Bun
	// #promptContext passes link.historyCursor to history, and
	// the agent already saw them on the link thread).
	var contextMessages []turnContextMessage
	if !msg.isDirect {
		r.mu.Lock()
		state := r.telegramChatStateFor(conn.WorkspaceID, conn.WorkspaceName)
		entries := state.history(msg.threadKey, cursor, msg.messageID)
		r.mu.Unlock()
		for _, entry := range entries {
			historyIDs = append(historyIDs, entry.id)
			sentAt := ""
			if entry.sentAt != 0 {
				sentAt = turnContextTime(entry.sentAt)
			}
			contextMessages = append(contextMessages, turnContextMessage{
				id: entry.id, authorName: entry.authorName,
				text: entry.text, sentAt: sentAt,
			})
		}
		// Newest first (Bun toReversed on the history entries).
		for i := len(entries) - 1; i >= 0; i-- {
			entry := entries[i]
			if entry.given {
				continue
			}
			for _, f := range entry.files {
				earlier = append(earlier, telegramEarlierFile{file: f, label: entry.authorName + ": " + f.name})
			}
		}
	}
	budget := &telegramDownloadBudget{}
	var draftIDs []string
	var notes []string
	if len(msg.files) > 0 {
		ownDrafts, ownSkipped := r.telegramDownloadFiles(ctx, conn, msg.files, budget)
		draftIDs = append(draftIDs, ownDrafts...)
		if note := missingFilesNote(ownSkipped); note != "" {
			notes = append(notes, note)
		}
	} else if len(earlier) > 0 {
		earlierFiles := make([]telegramInboundFile, 0, len(earlier))
		for _, e := range earlier {
			earlierFiles = append(earlierFiles, e.file)
		}
		earlierDrafts, earlierSkipped := r.telegramDownloadFiles(ctx, conn, earlierFiles, budget)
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
	if len(notes) > 0 {
		text = text + "\n\n" + strings.Join(notes, "\n")
	}
	// The prompt context rides the turn (Bun messagingPromptText
	// via MessagingThreads.prepare): the earlier messages of the
	// thread, then the message this one replies to, then the
	// message itself — replacing the old "> author: text" quote
	// prefix, which was not the Bun shape. With neither section
	// the text is unchanged.
	var replyTo *turnContextMessage
	if msg.replyTo != nil {
		sentAt := ""
		if msg.replyTo.sentAt != 0 {
			sentAt = turnContextTime(msg.replyTo.sentAt)
		}
		replyTo = &turnContextMessage{
			authorName: msg.replyTo.authorName, text: msg.replyTo.text,
			sentAt: sentAt,
		}
	}
	text = turnContextText(contextMessages, replyTo, text)
	// Remember where this turn started, so a permission request it
	// raises can find its approval card target and allowed user
	// (Bun MessagingThreads.runningOrigin).
	r.recordTelegramTurnOrigin(agentID, threadID, conn.WorkspaceID, msg.threadKey, msg.authorID)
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
			r.Logf("connectors: telegram message for chat=%s dropped: no thread and no turn runner", conn.WorkspaceID)
		}
		react("failed", true)
		return
	}
	// Post the working status message before the turn starts: its
	// Stop button is the only way to stop the turn from Telegram
	// (Bun "started" activity). A failed post leaves no status
	// message; the turn still runs.
	workingID, stopToken := r.postTelegramWorking(ctx, driver, conn, agentID, threadID, msg.threadKey, msg.authorID)
	// The turn's link rides the ambient memory-turn slot while it
	// runs, so messaging_remember / messaging_forget_memory save
	// to this chat's connection (Bun MessagingThreads.tool
	// receives the link; the Go bridge has no turn identity).
	r.beginMessagingMemoryTurnFor(ctx, PlatformTelegram, conn, agentID, threadID, link, msg.isDirect)
	turnID, reply, err := run(ctx)
	r.endMessagingMemoryTurn(agentID, threadID)
	if !errTelegramTurnBusy(err) {
		// The turn started (anything but busy): the earlier
		// messages are covered from here on, like Bun
		// advancing the link historyCursor to this message —
		// their files are not given again. The cursor is
		// persisted on the link, so a restart never re-gives
		// them either; the in-memory given flag still guards
		// this process, and a file history() never returned
		// is skipped forever now, like in Bun (its id is
		// below the cursor). A busy turn never started, so
		// its files stay available for a later turn.
		r.mu.Lock()
		state := r.telegramChatStateFor(conn.WorkspaceID, conn.WorkspaceName)
		state.markGiven(append(historyIDs, msg.messageID)...)
		r.mu.Unlock()
		r.advanceMessagingCursor(ctx, link, msg.messageID)
	}
	if err != nil {
		if errTelegramTurnBusy(err) {
			// The turn never started: drop the status post and
			// post the busy text as a fresh message, as before.
			r.removeTelegramWorking(ctx, driver, conn, workingID, stopToken)
			_, _ = driver.Post(ctx, conn.WorkspaceID, msg.threadKey, msg.messageID, telegramBusyText)
		} else if errTelegramTurnInterrupted(err) {
			// The turn was stopped: the status post becomes
			// "Stopped." and the origin message gets the stopped
			// reaction (Bun finalPost for a cancelled turn).
			r.settleTelegramWorkingStopped(ctx, driver, conn, workingID, stopToken)
			react("stopped", true)
			return
		} else {
			r.removeTelegramWorking(ctx, driver, conn, workingID, stopToken)
			if r.Logf != nil {
				r.Logf("connectors: telegram turn for chat=%s failed: %v", conn.WorkspaceID, err)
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
		r.removeTelegramWorking(ctx, driver, conn, workingID, stopToken)
		if len(answerFiles) > 0 {
			r.uploadTelegramAnswerFiles(ctx, driver, conn, msg.threadKey, msg.messageID, answerFiles)
			react("done", true)
		}
		return
	}
	// The reply rides the working status message: it is edited into
	// the answer, or posted as a new message with the status post
	// deleted when the reply mentions a user or the edit fails.
	if err := r.settleTelegramWorking(ctx, driver, conn, workingID, stopToken, msg.threadKey, msg.messageID, reply); err != nil {
		react("failed", true)
		return
	}
	r.uploadTelegramAnswerFiles(ctx, driver, conn, msg.threadKey, msg.messageID, answerFiles)
	react("done", true)
}

// uploadTelegramAnswerFiles sends the turn's answer files after
// the answer text and posts the Bun filesSkipped note for the
// files that did not arrive.
func (r *Registry) uploadTelegramAnswerFiles(ctx context.Context, driver *TelegramDriver, conn *MessagingConnection, threadKey, replyTo string, files []messagingAnswerFile) {
	if len(files) == 0 {
		return
	}
	skipped, _ := driver.Upload(ctx, threadKey, replyTo, files)
	if len(skipped) > 0 {
		if _, err := driver.Post(ctx, conn.WorkspaceID, threadKey, replyTo, messagingFilesSkippedText(skipped)); err != nil && r.Logf != nil {
			r.Logf("connectors: telegram filesSkipped note for chat=%s failed: %v", conn.WorkspaceID, err)
		}
	}
}

// handleTelegramAction answers a callback query and resolves the
// action (Bun TelegramTransport.deliver answers the query, then the
// sink resolves the pending approval or stop). Answering stops the
// client's spinner; resolving needs the pending-approval registry
// (telegram_approvals.go) or the pending-stop registry
// (telegram_working.go). An approval tap with no live token edits
// the card with the "no longer active" text; a stop tap with no
// live token is answered and dropped (Bun returns silently for a
// stop with no live token). A tap by anyone but the allowed user is
// answered and dropped (Bun posts a private "only the requester"
// note — this host has no private-message path yet).
func (r *Registry) handleTelegramAction(ctx context.Context, conn *MessagingConnection, callbackQueryID string, action *telegramInboundAction) {
	driver := r.telegramDriverFor(conn)
	if err := driver.AnswerCallback(ctx, callbackQueryID); err != nil && r.Logf != nil {
		r.Logf("connectors: telegram answerCallbackQuery failed: %v", err)
	}
	if action == nil {
		return
	}
	switch action.kind {
	case "stop":
		r.resolveTelegramStop(ctx, conn, action)
		return
	case "approval":
		r.resolveTelegramCallback(ctx, conn, driver, action)
		return
	default:
		if r.Logf != nil {
			r.Logf("connectors: telegram callback action %s for chat=%s dropped: unknown kind", action.kind, conn.WorkspaceID)
		}
	}
}

// resolveTelegramCallback resolves one approval tap against the
// pending-approval registry (Bun MessagingService.#action): the
// entry must exist, belong to this chat, and the actor must be the
// allowed user. A resolved tap answers the held ACP request and
// edits the card with the outcome; a stale or foreign tap edits
// the card with the inactive text instead. Both edits are
// best-effort: the spinner is already stopped and the ACP answer
// is what releases the turn.
func (r *Registry) resolveTelegramCallback(ctx context.Context, conn *MessagingConnection, driver *TelegramDriver, action *telegramInboundAction) {
	entry, err := r.telegramResolveApproval(action.token, conn.WorkspaceID, action.actorID)
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram approval tap for chat=%s ignored: %v", conn.WorkspaceID, err)
		}
		if err == errTelegramApprovalUnknown || err == errTelegramApprovalWrongConnection {
			_ = driver.Edit(ctx, conn.WorkspaceID, action.messageID, telegramRequestInactiveText)
		}
		return
	}
	messageID := entry.messageID
	if messageID == "" {
		messageID = action.messageID
	}
	ok := true
	if r.ApprovalResponder != nil {
		if err := r.ApprovalResponder(ctx, entry.requestID, action.decision); err != nil {
			ok = false
			if r.Logf != nil {
				r.Logf("connectors: telegram approval answer for chat=%s failed: %v", conn.WorkspaceID, err)
			}
		}
	} else if entry.request != nil {
		// No explicit responder: answer through the client that
		// holds the request (the turn driver's per-turn client —
		// never the daemon's long-lived d.acp, which holds no
		// turn requests at all).
		if err := entry.request.Respond(action.decision); err != nil {
			ok = false
			if r.Logf != nil {
				r.Logf("connectors: telegram approval answer for chat=%s failed: %v", conn.WorkspaceID, err)
			}
		}
	} else {
		ok = false
	}
	outcome := telegramApprovalOutcome(action.decision, action.actorID, ok)
	_ = driver.Edit(ctx, conn.WorkspaceID, messageID, entry.text+"\n"+outcome)
}

// handleTelegramRemoved marks a connection removed (Bun
// #deliverTelegram: no live transport, stop the connection, mark
// lastErrorCode "removed", unlink the chat). The record is kept with
// state "removed" and the driver is dropped, so sends fail honestly
// until the chat re-links; the credentials stay sealed for the
// re-link. When the chat migrated, the record, driver, chat state
// and sealed credential move to the new chat id instead (Bun
// #rememberTelegramMove).
func (r *Registry) handleTelegramRemoved(ctx context.Context, conn *MessagingConnection, migratedTo string) {
	if migratedTo != "" && migratedTo != conn.WorkspaceID {
		r.mu.Lock()
		oldID := conn.WorkspaceID
		moved := *conn
		moved.WorkspaceID = migratedTo
		delete(r.connections[PlatformTelegram], oldID)
		var driver *TelegramDriver
		if d, ok := r.drivers[PlatformTelegram][oldID]; ok {
			delete(r.drivers[PlatformTelegram], oldID)
			if telegramDriver, ok := d.(*TelegramDriver); ok {
				driver = telegramDriver
				driver.chatID = migratedTo
			}
		}
		if r.connections[PlatformTelegram] == nil {
			r.connections[PlatformTelegram] = map[string]*MessagingConnection{}
		}
		r.connections[PlatformTelegram][migratedTo] = &moved
		if driver != nil {
			if r.drivers[PlatformTelegram] == nil {
				r.drivers[PlatformTelegram] = map[string]Driver{}
			}
			r.drivers[PlatformTelegram][migratedTo] = driver
		}
		if state, ok := r.telegramChats[oldID]; ok {
			delete(r.telegramChats, oldID)
			r.telegramChats[migratedTo] = state
		}
		r.mu.Unlock()
		r.moveTelegramCredential(ctx, oldID, migratedTo)
		if r.Logf != nil {
			r.Logf("connectors: telegram chat %s migrated to %s", oldID, migratedTo)
		}
		return
	}
	r.mu.Lock()
	record, ok := r.connections[PlatformTelegram][conn.WorkspaceID]
	if ok {
		record.State = "removed"
	}
	delete(r.drivers[PlatformTelegram], conn.WorkspaceID)
	r.mu.Unlock()
	if r.Logf != nil {
		r.Logf("connectors: telegram chat %s removed", conn.WorkspaceID)
	}
}

// moveTelegramCredential moves a sealed Telegram credential record
// to a migrated chat id, updating the chatId inside the values.
// Best-effort: a store failure only warns and the in-memory move
// above still stands; the next link re-seals the record.
func (r *Registry) moveTelegramCredential(ctx context.Context, oldChatID, newChatID string) {
	if r.CredentialStore == nil {
		return
	}
	stored, err := r.CredentialStore.LoadCredentials(ctx)
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram migration %s -> %s: credential load failed: %v", oldChatID, newChatID, err)
		}
		return
	}
	oldKey := messagingConnectionID(PlatformTelegram, oldChatID)
	values, ok := stored[oldKey]
	if !ok {
		return
	}
	values["chatId"] = newChatID
	newKey := messagingConnectionID(PlatformTelegram, newChatID)
	if err := r.CredentialStore.SaveCredentials(ctx, newKey, values); err != nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram migration %s -> %s: credential save failed: %v", oldChatID, newChatID, err)
		}
		return
	}
	if err := r.CredentialStore.DeleteCredentials(ctx, oldKey); err != nil && r.Logf != nil {
		r.Logf("connectors: telegram migration %s -> %s: credential delete failed: %v", oldChatID, newChatID, err)
	}
}

// handleTelegramRenamed updates the chat title (Bun
// MessagingService.#renamed: the record and the sealed credential
// record). The sealed chatTitle is re-written best-effort; a store
// failure only warns and the in-memory name still moves.
func (r *Registry) handleTelegramRenamed(ctx context.Context, conn *MessagingConnection, title string) {
	name := strings.TrimSpace(title)
	if len(name) > 256 {
		name = name[:256]
	}
	if name == "" {
		return
	}
	r.mu.Lock()
	record, ok := r.connections[PlatformTelegram][conn.WorkspaceID]
	if ok {
		record.WorkspaceName = name
	}
	if state, ok := r.telegramChats[conn.WorkspaceID]; ok {
		state.title = name
	}
	r.mu.Unlock()
	if !ok || r.CredentialStore == nil {
		return
	}
	stored, err := r.CredentialStore.LoadCredentials(ctx)
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram rename for chat=%s: credential load failed: %v", conn.WorkspaceID, err)
		}
		return
	}
	key := messagingConnectionID(PlatformTelegram, conn.WorkspaceID)
	values, ok := stored[key]
	if !ok {
		return
	}
	values["chatTitle"] = name
	if err := r.CredentialStore.SaveCredentials(ctx, key, values); err != nil && r.Logf != nil {
		r.Logf("connectors: telegram rename for chat=%s: credential save failed: %v", conn.WorkspaceID, err)
	}
}
