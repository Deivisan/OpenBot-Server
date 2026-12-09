package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Discord channel history (Bun src/backend/messaging/discord/
// discord-driver.ts, fork pin e65d5921e7): the earlier-messages
// lookup #receive uses to give a turn the files of messages that
// came before the one that started it. The adapter reads the live
// channel history through the relay's listMessages op — unlike
// Telegram, whose history comes from remembered deliveries, the
// Discord history is a real Discord API read, so it also covers
// messages that arrived before this host booted (or that the relay
// never delivered because they did not mention the bot).
//
// The two branches are Bun's DiscordAdapter.history: a standalone
// message (threadKey == its own id) reads the 15-minute window
// before it, last 10 (#preceding); a message in a reply thread
// walks the reply chain from the thread root (#chain). Both page
// listMessages at DISCORD_LIST_MESSAGES_LIMIT = 100, at most
// HISTORY_PAGES = 3 pages, and keep only entries that are not from
// the bot, have content, and are after the link's historyCursor
// (#entries). Go never writes HistoryCursor, so callers pass ""
// and the given set (discordMarkGiven) does the cursor's job
// instead, like the Telegram lane.

// discordEpochMS is the Discord snowflake epoch (Bun
// DISCORD_EPOCH_MS in discord-driver.ts).
const discordEpochMS = 1420070400000

// discordListMessagesLimit is the page size of the relay's
// listMessages op (Bun DISCORD_LIST_MESSAGES_LIMIT in
// packages/contracts/src/signal-protocol/discord-api.ts).
const discordListMessagesLimit = 100

// discordHistoryPages is how many listMessages pages one history
// lookup walks (Bun HISTORY_PAGES in discord-driver.ts).
const discordHistoryPages = 3

// discordPrecedingMessages is how many preceding messages a
// standalone message may give files from (Bun PRECEDING_MESSAGES
// in discord-driver.ts).
const discordPrecedingMessages = 10

// discordPrecedingWindow is how far back a standalone message's
// window reaches (Bun PRECEDING_WINDOW_MS in discord-driver.ts).
const discordPrecedingWindow = 15 * time.Minute

// discordReceiveHistoryTimeout bounds one history lookup (Bun
// RECEIVE_CONTEXT_DEADLINE_MS in messaging-service.ts): on timeout
// the lookup yields no earlier files and the turn still runs.
const discordReceiveHistoryTimeout = 5 * time.Second

// discordSnowflakeNum parses a Discord snowflake the way Bun does
// (BigInt(id)): digits only, fitting in an int64. Snowflakes grow
// with time, so the numeric order is the chronological order.
func discordSnowflakeNum(id string) (int64, bool) {
	if id == "" {
		return 0, false
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// discordSnowflakeAt is the snowflake at a Unix millisecond
// timestamp (Bun snowflakeAt: (ms - epoch) << 22).
func discordSnowflakeAt(ms int64) int64 {
	return (ms - discordEpochMS) << 22
}

// discordSnowflakeTime is the Unix millisecond timestamp of a
// snowflake (Bun snowflakeTime: (id >> 22) + epoch).
func discordSnowflakeTime(id int64) int64 {
	return (id >> 22) + discordEpochMS
}

// discordHistoryMessage is one message of the relay's listMessages
// answer (Bun DiscordHistoryMessage in
// packages/contracts/src/signal-protocol/discord-api.ts).
type discordHistoryMessage struct {
	id          string
	authorID    string
	authorName  string
	authorIsBot bool
	content     string
	replyToID   string // "" when the message is not a reply
	sentAt      string
	attachments []discordInboundFile
	embeds      []string
	forwarded   bool
}

// discordHistoryEntry is one history entry a turn may give files
// from (Bun ContextEntry in messaging-types.ts, files only): the
// message id, its author name for the given/not-given labels, and
// its attachments.
type discordHistoryEntry struct {
	id         string
	authorName string
	// text and sentAt ride the Bun prompt context (Bun #entries
	// renders discordContextText with the message sentAt); files
	// ride the earlier-files download.
	text   string
	sentAt string
	files  []discordInboundFile
}

// decodeDiscordHistory decodes one relay listMessages answer (Bun
// decodeDiscordHistory in
// packages/contracts/src/signal-protocol/discord-api.ts): a record
// with a `messages` array of at most DISCORD_LIST_MESSAGES_LIMIT
// entries, each with the strict field shapes. Anything else is an
// error: the relay answer is untrusted input, like every other
// relay decode.
func decodeDiscordHistory(body json.RawMessage) ([]discordHistoryMessage, error) {
	invalid := errors.New("connectors: discord listMessages answer is invalid")
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, invalid
	}
	rawList, ok := decoded["messages"].([]any)
	if !ok || len(rawList) > discordListMessagesLimit {
		return nil, invalid
	}
	out := make([]discordHistoryMessage, 0, len(rawList))
	for _, rawEntry := range rawList {
		entry, ok := dynMap(rawEntry)
		if !ok {
			return nil, invalid
		}
		msg := discordHistoryMessage{}
		if msg.id, ok = dynSnowflake(entry["id"]); !ok {
			return nil, invalid
		}
		if msg.authorID, ok = dynSnowflake(entry["authorId"]); !ok {
			return nil, invalid
		}
		if msg.authorName, ok = dynStr(entry["authorName"]); !ok {
			return nil, invalid
		}
		if msg.authorIsBot, ok = entry["authorIsBot"].(bool); !ok {
			return nil, invalid
		}
		if msg.content, ok = dynStr(entry["content"]); !ok {
			return nil, invalid
		}
		if rawReply, present := entry["replyToId"]; present && rawReply != nil {
			if msg.replyToID, ok = dynSnowflake(rawReply); !ok {
				return nil, invalid
			}
		}
		if msg.sentAt, ok = dynStr(entry["sentAt"]); !ok {
			return nil, invalid
		}
		if rawAttachments, present := entry["attachments"]; present {
			list, ok := rawAttachments.([]any)
			if !ok || len(list) > discordAttachmentsLimit {
				return nil, invalid
			}
			for _, rawAttachment := range list {
				attachment, ok := dynMap(rawAttachment)
				if !ok {
					return nil, invalid
				}
				file, err := discordStrictAttachment(attachment)
				if err != nil {
					return nil, invalid
				}
				msg.attachments = append(msg.attachments, file)
			}
		}
		if rawEmbeds, present := entry["embeds"]; present {
			list, ok := rawEmbeds.([]any)
			if !ok || len(list) > discordEmbedsLimit {
				return nil, invalid
			}
			for _, rawEmbed := range list {
				embed, ok := rawEmbed.(string)
				if !ok {
					return nil, invalid
				}
				msg.embeds = append(msg.embeds, embed)
			}
		}
		if msg.forwarded, ok = entry["forwarded"].(bool); !ok {
			return nil, invalid
		}
		out = append(out, msg)
	}
	return out, nil
}

// discordAttachmentsLimit is the most attachments one history
// message may carry (Bun DISCORD_ATTACHMENTS_LIMIT in
// packages/contracts/src/signal-protocol/discord-api.ts).
const discordAttachmentsLimit = 10

// discordEmbedsLimit is the most embeds one history message may
// carry (Bun DISCORD_EMBEDS_LIMIT in
// packages/contracts/src/signal-protocol/discord-api.ts).
const discordEmbedsLimit = 10

// dynSnowflake reads a Discord snowflake from a decoded JSON value:
// a string of digits. Numbers are rejected: the relay answers
// snowflakes as strings (Bun snowflake()), and a float64 would lose
// the low bits.
func dynSnowflake(value any) (string, bool) {
	s, ok := dynStr(value)
	if !ok || s == "" {
		return "", false
	}
	if _, ok := discordSnowflakeNum(s); !ok {
		return "", false
	}
	return s, true
}

// discordStrictAttachment decodes one history attachment with the
// contract's strict shapes (Bun attachment() in
// packages/contracts/src/signal-protocol/discord-api.ts): id,
// filename, size and url are required; contentType may be null.
func discordStrictAttachment(attachment map[string]any) (discordInboundFile, error) {
	invalid := errors.New("connectors: discord attachment is invalid")
	file := discordInboundFile{}
	var ok bool
	if file.id, ok = dynSnowflake(attachment["id"]); !ok {
		return file, invalid
	}
	if file.name, ok = dynStr(attachment["filename"]); !ok || file.name == "" {
		return file, invalid
	}
	if rawType, present := attachment["contentType"]; present && rawType != nil {
		if file.mimeType, ok = dynStr(rawType); !ok {
			return file, invalid
		}
	}
	if file.mimeType == "" {
		file.mimeType = "application/octet-stream"
	}
	if file.size, ok = attachment["size"].(float64); !ok {
		return file, invalid
	}
	if file.url, ok = dynStr(attachment["url"]); !ok || file.url == "" {
		return file, invalid
	}
	return file, nil
}

// ListMessages reads one page of channel history after a cursor
// (Bun DiscordAdapter.#listMessages): the relay's listMessages op
// with limit DISCORD_LIST_MESSAGES_LIMIT. The rate-limit retry of
// d.call applies, like every other adapter call.
func (d *DiscordDriver) ListMessages(ctx context.Context, channelID, after string) ([]discordHistoryMessage, error) {
	raw, err := d.call(ctx, map[string]any{
		"op": "listMessages", "guildId": d.guildID, "channelId": channelID,
		"after": after, "limit": discordListMessagesLimit,
	})
	if err != nil {
		return nil, err
	}
	return decodeDiscordHistory(raw)
}

// discordRecentWindows mirrors Bun RECENT_WINDOWS_MS
// (discord-driver.ts): the channel read tries the last hour, then
// the last day, then the last week.
var discordRecentWindows = []time.Duration{time.Hour, 24 * time.Hour, 7 * 24 * time.Hour}

// discordRecentCalls mirrors Bun RECENT_CALLS (discord-driver.ts):
// at most 6 listMessages calls across all windows.
const discordRecentCalls = 6

// discordNoRecentMessages is the Bun note for a channel with no
// messages in the last 7 days (discord-driver.ts).
const discordNoRecentMessages = "This Discord channel has no messages from the last 7 days. OpenBot reads only the last 7 days of a Discord channel."

// discordLeftOutNote is the Bun note for the messages a channel
// read could not decode (discord-driver.ts).
func discordLeftOutNote(leftOut int) string {
	return fmt.Sprintf("OpenBot could not read %d of this channel's messages.", leftOut)
}

// Recent returns the newest messages of a channel (Bun
// DiscordAdapter.recent with a null thread key, discord-driver.ts):
// windowed listMessages reads (1h, then 24h, then 7d), at most 6
// calls, keeping the messages with content; bot posts stay, named
// "<name> (bot)". The note names the empty case (no messages in
// the last 7 days) or the messages left out. The entries are
// oldest first, newest `limit` kept. A lookup failure is an error.
func (d *DiscordDriver) Recent(ctx context.Context, channelID string, limit int) ([]discordHistoryEntry, string, error) {
	now := time.Now().UnixMilli()
	var visible []discordHistoryMessage
	leftOut := 0
	none := false
	calls := 0
	for wi, window := range discordRecentWindows {
		read := []discordHistoryMessage{}
		cursor := strconv.FormatInt(discordSnowflakeAt(now-int64(window/time.Millisecond))-1, 10)
		complete := false
		for calls < discordRecentCalls && !complete {
			calls++
			batch, err := d.ListMessages(ctx, channelID, cursor)
			if err != nil {
				return nil, "", err
			}
			read = append(read, batch...)
			complete = len(batch) == 0 || len(batch) < discordListMessagesLimit
			if len(batch) > 0 {
				cursor = batch[len(batch)-1].id
			}
		}
		if !complete && visible != nil {
			break
		}
		visible = filterDiscordHistoryVisible(read)
		leftOut = len(read) - len(visible)
		none = complete && len(read) == 0 && wi == len(discordRecentWindows)-1
		if !complete || len(visible) >= limit || calls >= discordRecentCalls {
			break
		}
	}
	if visible == nil {
		return []discordHistoryEntry{}, "", nil
	}
	sort.Slice(visible, func(i, j int) bool {
		left, _ := discordSnowflakeNum(visible[i].id)
		right, _ := discordSnowflakeNum(visible[j].id)
		return left < right
	})
	entries := discordRecentEntries(visible)
	if len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	switch {
	case none:
		return entries, discordNoRecentMessages, nil
	case leftOut > 0 && len(entries) < limit:
		return entries, discordLeftOutNote(leftOut), nil
	default:
		return entries, "", nil
	}
}

// filterDiscordHistoryVisible keeps the messages with content (Bun
// hasContent in discord-driver.ts).
func filterDiscordHistoryVisible(messages []discordHistoryMessage) []discordHistoryMessage {
	visible := make([]discordHistoryMessage, 0, len(messages))
	for _, msg := range messages {
		if discordHistoryHasContent(msg) {
			visible = append(visible, msg)
		}
	}
	return visible
}

// discordRecentEntries maps relay history messages to tool entries
// (Bun DiscordAdapter.#entries, discord-driver.ts): messages with
// content stay, bot posts are named "<name> (bot)", files ride as
// names (paths only after a download, which the tool never does).
func discordRecentEntries(messages []discordHistoryMessage) []discordHistoryEntry {
	out := make([]discordHistoryEntry, 0, len(messages))
	for _, msg := range messages {
		if !discordHistoryHasContent(msg) {
			continue
		}
		name := msg.authorName
		if msg.authorIsBot {
			name += " (bot)"
		}
		out = append(out, discordHistoryEntry{
			id:         msg.id,
			authorName: name,
			files:      msg.attachments,
			text:       discordContextText(discordPlainText(msg.content), msg.attachments, msg.embeds, msg.forwarded),
			sentAt:     msg.sentAt,
		})
	}
	return out
}

// History returns the messages before beforeID that a turn may
// still give files from (Bun DiscordAdapter.history), in
// ascending id order: the 15-minute window, last 10, for a
// standalone message (threadKey == beforeID), or the reply chain
// for a message in a thread. afterID, when set, is the lower bound
// (Bun link historyCursor); Go never writes HistoryCursor, so
// callers pass "" and the given set does the cursor's job. A
// lookup failure is an error: the caller logs it and runs the
// turn without earlier files (Bun's catch yields []).
func (d *DiscordDriver) History(ctx context.Context, channelID, threadKey, afterID, beforeID string) ([]discordHistoryEntry, error) {
	var messages []discordHistoryMessage
	var err error
	if threadKey == beforeID {
		messages, err = d.discordPreceding(ctx, channelID, beforeID)
	} else {
		messages, err = d.discordChain(ctx, channelID, threadKey, beforeID)
	}
	if err != nil {
		return nil, err
	}
	return discordHistoryEntries(messages, afterID), nil
}

// discordPreceding reads the messages in the window before a
// standalone message (Bun DiscordAdapter.#preceding): pages of
// listMessages from 15 minutes before the message, stopping at
// the first page that reaches the message, then the messages
// before it, oldest first, last 10.
func (d *DiscordDriver) discordPreceding(ctx context.Context, channelID, beforeID string) ([]discordHistoryMessage, error) {
	before, ok := discordSnowflakeNum(beforeID)
	if !ok {
		return nil, fmt.Errorf("connectors: discord history before id %q is not a snowflake", beforeID)
	}
	cursor := strconv.FormatInt(discordSnowflakeAt(discordSnowflakeTime(before)-int64(discordPrecedingWindow/time.Millisecond))-1, 10)
	var messages []discordHistoryMessage
	for page := 0; page < discordHistoryPages; page++ {
		batch, err := d.ListMessages(ctx, channelID, cursor)
		if err != nil {
			return nil, err
		}
		messages = append(messages, batch...)
		if len(batch) == 0 || len(batch) < discordListMessagesLimit {
			break
		}
		last := batch[len(batch)-1]
		lastID, ok := discordSnowflakeNum(last.id)
		if !ok || lastID >= before {
			break
		}
		cursor = last.id
	}
	var out []discordHistoryMessage
	for _, msg := range messages {
		id, ok := discordSnowflakeNum(msg.id)
		if !ok || id >= before {
			continue
		}
		out = append(out, msg)
	}
	sort.Slice(out, func(i, j int) bool {
		left, _ := discordSnowflakeNum(out[i].id)
		right, _ := discordSnowflakeNum(out[j].id)
		return left < right
	})
	if len(out) > discordPrecedingMessages {
		out = out[len(out)-discordPrecedingMessages:]
	}
	return out, nil
}

// discordChain reads the reply chain of a thread (Bun
// DiscordAdapter.#chain): pages of listMessages from just before
// the thread root, stopping at the first page that reaches the
// message that started the turn, then the messages of the chain —
// the root, its replies, and replies to the bot's own posts in
// the chain — oldest first.
func (d *DiscordDriver) discordChain(ctx context.Context, channelID, threadKey, beforeID string) ([]discordHistoryMessage, error) {
	root, ok := discordSnowflakeNum(threadKey)
	if !ok {
		return nil, fmt.Errorf("connectors: discord history thread key %q is not a snowflake", threadKey)
	}
	before, ok := discordSnowflakeNum(beforeID)
	if !ok {
		return nil, fmt.Errorf("connectors: discord history before id %q is not a snowflake", beforeID)
	}
	cursor := strconv.FormatInt(root-1, 10)
	var messages []discordHistoryMessage
	for page := 0; page < discordHistoryPages; page++ {
		batch, err := d.ListMessages(ctx, channelID, cursor)
		if err != nil {
			return nil, err
		}
		messages = append(messages, batch...)
		if len(batch) == 0 || len(batch) < discordListMessagesLimit {
			break
		}
		last := batch[len(batch)-1]
		lastID, ok := discordSnowflakeNum(last.id)
		if !ok || lastID >= before {
			break
		}
		cursor = last.id
	}
	sort.Slice(messages, func(i, j int) bool {
		left, _ := discordSnowflakeNum(messages[i].id)
		right, _ := discordSnowflakeNum(messages[j].id)
		return left < right
	})
	botPosts := map[string]struct{}{}
	var chain []discordHistoryMessage
	for _, msg := range messages {
		id, ok := discordSnowflakeNum(msg.id)
		if !ok || id >= before {
			break
		}
		if msg.authorIsBot {
			if msg.replyToID != threadKey {
				continue
			}
			botPosts[msg.id] = struct{}{}
			chain = append(chain, msg)
			continue
		}
		if msg.id == threadKey || msg.replyToID == threadKey {
			chain = append(chain, msg)
			continue
		}
		if msg.replyToID != "" {
			if _, ok := botPosts[msg.replyToID]; ok {
				chain = append(chain, msg)
			}
		}
	}
	return chain, nil
}

// discordHistoryEntries maps history messages to the entries a
// turn may give files from (Bun DiscordAdapter.#entries): only
// messages that are not from the bot, have content, and are after
// the lower bound. The author name of a bot post never reaches
// here (bots are filtered), so no " (bot)" suffix is needed.
func discordHistoryEntries(messages []discordHistoryMessage, afterID string) []discordHistoryEntry {
	after, afterOK := discordSnowflakeNum(afterID)
	var out []discordHistoryEntry
	for _, msg := range messages {
		if msg.authorIsBot || !discordHistoryHasContent(msg) {
			continue
		}
		if afterID != "" {
			id, ok := discordSnowflakeNum(msg.id)
			if !ok || !afterOK || id <= after {
				continue
			}
		}
		entry := discordHistoryEntry{
			id: msg.id, authorName: msg.authorName, files: msg.attachments,
			text:   discordContextText(discordPlainText(msg.content), msg.attachments, msg.embeds, msg.forwarded),
			sentAt: msg.sentAt,
		}
		out = append(out, entry)
	}
	return out
}

// discordHistoryHasContent reports whether a history message
// carries anything the agent can read (Bun hasContent in
// discord-driver.ts): text, attachments, embeds, or a forward.
func discordHistoryHasContent(msg discordHistoryMessage) bool {
	return strings.TrimSpace(discordPlainText(msg.content)) != "" ||
		len(msg.attachments) > 0 || len(msg.embeds) > 0 || msg.forwarded
}
