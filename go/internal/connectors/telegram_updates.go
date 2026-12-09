package connectors

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Telegram update events — the Go mirror of telegram-updates.ts
// (fork pin e65d5921e7). The transport computes one event per
// delivery: a message for the orchestrator, a callback action, a
// removal (the bot left, was kicked, or the chat migrated), a
// rename, or nothing (my_chat_member changes, /start commands,
// edited messages, updates for another chat, bot messages).

// telegramEventKind is the kind of a computed Telegram update event.
type telegramEventKind string

const (
	telegramEventMessage telegramEventKind = "message"
	telegramEventAction  telegramEventKind = "action"
	telegramEventRemoved telegramEventKind = "removed"
	telegramEventRenamed telegramEventKind = "renamed"
)

// telegramEvent is one computed Telegram update event (Bun
// TelegramUpdateEvent).
type telegramEvent struct {
	kind            telegramEventKind
	message         *telegramInboundMessage
	callbackQueryID string
	action          *telegramInboundAction
	migratedTo      string
	title           string
}

// telegramInboundMessage is one message for the orchestrator (Bun
// InboundMessage, trimmed to what the Go turn needs).
type telegramInboundMessage struct {
	dedupKey     string
	threadKey    string
	messageID    string
	isDirect     bool
	authorID     string
	authorName   string
	text         string
	mentioned    bool
	requiresLink bool
	files        []telegramInboundFile
	replyTo      *telegramReplyRef
}

// telegramReplyRef is the quoted message a message replies to (Bun
// InboundMessage.replyTo, trimmed to author and text). sentAt is
// the quoted message's unix date, for the Bun replyTo context
// block ([sentAt] author: text).
type telegramReplyRef struct {
	authorName string
	text       string
	sentAt     int64
}

// telegramInboundFile is one file attached to a message (Bun
// InboundFile). The Go transport downloads the message's own files
// into attachment drafts for the turn (Bun #download); a file that
// does not arrive stays a name in the text, with the Bun note
// saying why. id is the file_id the getFile call resolves.
type telegramInboundFile struct {
	id       string
	name     string
	mimeType string
	size     int64
}

// telegramInboundAction is one callback-query action (Bun
// InboundAction): an approval decision or a stop, keyed by the
// token the adapter embedded in the callback data.
type telegramInboundAction struct {
	kind      string // "approval" or "stop"
	decision  string // "accept" or "decline", approvals only
	token     string
	actorID   string
	messageID string
}

// telegramCallbackPrefixes are the callback-data prefixes (Bun
// TELEGRAM_CALLBACK_PREFIXES).
var telegramCallbackPrefixes = map[string]string{
	"accept":  "a:",
	"decline": "d:",
	"stop":    "s:",
}

// telegramDirectThread is the thread key of a direct chat (Bun
// TELEGRAM_DIRECT_THREAD).
const telegramDirectThread = "dm"

// telegramStartCommand matches a /start command (Bun START_COMMAND
// in telegram-updates.ts).
var telegramStartCommand = regexp.MustCompile(`^/start(?:@[A-Za-z0-9_]{1,64})?(?:\s+(\S+))?\s*$`)

// telegramUpdateID returns the numeric update_id of an update.
func telegramUpdateID(update map[string]any) (int64, bool) {
	n, ok := dynNum(update["update_id"])
	if !ok {
		return 0, false
	}
	return int64(n), true
}

// telegramUpdateEvent computes the event of one update (Bun
// telegramUpdateEvent). The order matters: removal first, then
// my_chat_member (ignored), then callback queries, then messages.
func telegramUpdateEvent(update map[string]any, botID, chatID string, state *telegramChatState) *telegramEvent {
	if telegramRemoval(update, botID, chatID) {
		return &telegramEvent{kind: telegramEventRemoved, migratedTo: telegramMigration(update, chatID)}
	}
	if _, ok := dynMap(update["my_chat_member"]); ok {
		return nil
	}
	if query, ok := dynMap(update["callback_query"]); ok {
		return telegramCallbackEvent(query, chatID, state)
	}
	message, ok := dynMap(update["message"])
	if !ok {
		return nil
	}
	chat, ok := dynMap(message["chat"])
	if !ok || dynID(chat["id"]) != chatID {
		return nil
	}
	if title, ok := dynStr(message["new_chat_title"]); ok && strings.TrimSpace(title) != "" {
		state.title = strings.TrimSpace(title)
		return &telegramEvent{kind: telegramEventRenamed, title: state.title}
	}
	msg := telegramMessageEvent(message, botID, chatID, state)
	if msg == nil {
		return nil
	}
	return &telegramEvent{kind: telegramEventMessage, message: msg}
}

// telegramRemoval reports whether an update removes the bot from the
// chat (Bun telegramRemoval): my_chat_member left/kicked, a
// migrate_to_chat_id, or left_chat_member being the bot.
func telegramRemoval(update map[string]any, botID, chatID string) bool {
	if member, ok := dynMap(update["my_chat_member"]); ok {
		newMember, _ := dynMap(member["new_chat_member"])
		user, _ := dynMap(newMember["user"])
		status, _ := dynStr(newMember["status"])
		return dynID(user["id"]) == botID && (status == "left" || status == "kicked")
	}
	message, ok := dynMap(update["message"])
	if !ok {
		return false
	}
	chat, ok := dynMap(message["chat"])
	if !ok || dynID(chat["id"]) != chatID {
		return false
	}
	if _, ok := message["migrate_to_chat_id"]; ok {
		return true
	}
	left, _ := dynMap(message["left_chat_member"])
	return dynID(left["id"]) == botID
}

// telegramMigration returns the new chat id a group migrated to, if
// the update carries one (Bun telegramMigration).
func telegramMigration(update map[string]any, chatID string) string {
	message, ok := dynMap(update["message"])
	if !ok {
		return ""
	}
	chat, ok := dynMap(message["chat"])
	if !ok || dynID(chat["id"]) != chatID {
		return ""
	}
	target := message["migrate_to_chat_id"]
	if n, ok := dynNum(target); ok {
		return strconv.FormatInt(int64(n), 10)
	}
	if s := dynID(target); s != "" {
		return s
	}
	return ""
}

// telegramCallbackEvent computes the action event of a callback
// query (Bun callbackEvent). A query without an id is not an event;
// a query that fails the shape checks still answers with a null
// action (the spinner stops, nothing is resolved).
func telegramCallbackEvent(query map[string]any, chatID string, state *telegramChatState) *telegramEvent {
	id, ok := dynStr(query["id"])
	if !ok || id == "" {
		return nil
	}
	from, fromOK := dynMap(query["from"])
	message, messageOK := dynMap(query["message"])
	chat, chatOK := dynMap(message["chat"])
	data, dataOK := dynStr(query["data"])
	messageID, messageIDOK := dynNum(message["message_id"])
	if !fromOK || !messageOK || !chatOK || !dataOK || !messageIDOK || dynID(chat["id"]) != chatID {
		return &telegramEvent{kind: telegramEventAction, callbackQueryID: id}
	}
	actorID := dynID(from["id"])
	state.rememberName(actorID, telegramPersonName(from))
	event := &telegramEvent{
		kind:            telegramEventAction,
		callbackQueryID: id,
	}
	common := &telegramInboundAction{actorID: actorID, messageID: strconv.FormatInt(int64(messageID), 10)}
	if token, ok := strings.CutPrefix(data, telegramCallbackPrefixes["accept"]); ok {
		action := *common
		action.kind, action.decision, action.token = "approval", "accept", token
		event.action = &action
		return event
	}
	if token, ok := strings.CutPrefix(data, telegramCallbackPrefixes["decline"]); ok {
		action := *common
		action.kind, action.decision, action.token = "approval", "decline", token
		event.action = &action
		return event
	}
	if token, ok := strings.CutPrefix(data, telegramCallbackPrefixes["stop"]); ok {
		action := *common
		action.kind, action.token = "stop", token
		event.action = &action
		return event
	}
	return event
}

// telegramMessageEvent computes the inbound message of a message
// update (Bun messageEvent). It returns nil for bot messages, for
// /start commands, and for group messages that neither mention the
// bot, reply to it, nor continue a reply chain.
func telegramMessageEvent(message map[string]any, botID, chatID string, state *telegramChatState) *telegramInboundMessage {
	from, ok := dynMap(message["from"])
	if !ok {
		return nil
	}
	messageID, ok := dynNum(message["message_id"])
	if !ok {
		return nil
	}
	if isBot, _ := from["is_bot"].(bool); isBot {
		return nil
	}
	authorID := dynID(from["id"])
	state.rememberName(authorID, telegramPersonName(from))
	rawText := telegramMessageText(message)
	entities := telegramMessageEntities(message)
	chat, _ := dynMap(message["chat"])
	chatType, _ := dynStr(chat["type"])
	isDirect := chatType == "private"
	if telegramStartCommand.MatchString(strings.TrimSpace(rawText)) {
		return nil
	}
	messageIDStr := strconv.FormatInt(int64(messageID), 10)
	threadKey := telegramThreadKeyOf(message, state)
	state.rememberThread(messageIDStr, threadKey)
	reply, _ := dynMap(message["reply_to_message"])
	var replyFrom map[string]any
	if reply != nil {
		replyFrom, _ = dynMap(reply["from"])
	}
	replyToBot := replyFrom != nil && dynID(replyFrom["id"]) == botID
	replyFiles := telegramInboundFiles(reply)
	replyText := ""
	if reply != nil {
		replyText = telegramMessageText(reply)
		if replyText == "" {
			replyText = telegramFileNames(replyFiles)
		}
	}
	var replyTo *telegramReplyRef
	if reply != nil && replyFrom != nil {
		quotedText := ""
		if quote, ok := dynMap(message["quote"]); ok {
			quotedText, _ = dynStr(quote["text"])
		}
		if quotedText != "" || replyText != "" {
			replyDate, _ := dynNum(reply["date"])
			replyTo = &telegramReplyRef{
				authorName: state.name(dynID(replyFrom["id"])),
				text:       firstNonEmpty(quotedText, replyText),
				sentAt:     int64(replyDate),
			}
			if replyTo.authorName == "" {
				replyTo.authorName = telegramPersonName(replyFrom)
			}
		}
	}
	text, mentioned := telegramWithoutMention(rawText, entities, botID, state.botUsername)
	files := telegramInboundFiles(message)
	if text == "" {
		text = telegramFileNames(files)
	}
	// Remember the message and the message it replies to for the
	// thread history (Bun TelegramChats.rememberMessage, called
	// before the null gate — even a group message with no mention
	// is remembered, so its files can ride the next turn that does
	// run). The quoted message's files reach the turn through this
	// history: Bun's quote path is dead for Telegram (the parser
	// never sets replyTo.messageId/files), so the reply is
	// remembered here with its files.
	sentAt, _ := dynNum(message["date"])
	authorName := state.name(authorID)
	if authorName == "" {
		authorName = authorID
	}
	if reply != nil && replyFrom != nil && !replyToBot {
		if replyID, ok := dynNum(reply["message_id"]); ok {
			replyAuthorID := dynID(replyFrom["id"])
			state.rememberName(replyAuthorID, telegramPersonName(replyFrom))
			replyAuthorName := state.name(replyAuthorID)
			if replyAuthorName == "" {
				replyAuthorName = replyAuthorID
			}
			replySentAt, _ := dynNum(reply["date"])
			state.rememberMessage(telegramRememberedMessage{
				id:         strconv.FormatInt(int64(replyID), 10),
				threadKey:  threadKey,
				authorID:   replyAuthorID,
				authorName: replyAuthorName,
				text:       replyText,
				sentAt:     int64(replySentAt),
				files:      replyFiles,
			})
		}
	}
	state.rememberMessage(telegramRememberedMessage{
		id:         messageIDStr,
		threadKey:  threadKey,
		authorID:   authorID,
		authorName: authorName,
		text:       text,
		sentAt:     int64(sentAt),
		files:      files,
	})
	inChain := reply != nil || telegramHasThreadID(message)
	if !isDirect && !mentioned && !replyToBot && !inChain {
		return nil
	}
	return &telegramInboundMessage{
		dedupKey:     chatID + ":" + messageIDStr,
		threadKey:    threadKey,
		messageID:    messageIDStr,
		isDirect:     isDirect,
		authorID:     authorID,
		authorName:   state.name(authorID),
		text:         text,
		mentioned:    mentioned,
		requiresLink: !isDirect && !mentioned && !replyToBot,
		files:        files,
		replyTo:      replyTo,
	}
}

// telegramHasThreadID reports whether a message carries a
// message_thread_id (a forum topic or a reply-chain message).
func telegramHasThreadID(message map[string]any) bool {
	_, ok := message["message_thread_id"]
	return ok
}

// telegramThreadKeyOf computes the thread key of a message (Bun
// threadKeyOf): "dm" for a direct chat, "t<N>" for a forum topic, a
// message_thread_id, the thread of the replied-to message, else the
// message id itself.
func telegramThreadKeyOf(message map[string]any, state *telegramChatState) string {
	chat, _ := dynMap(message["chat"])
	if chatType, _ := dynStr(chat["type"]); chatType == "private" {
		return telegramDirectThread
	}
	threadID, hasThreadID := dynNum(message["message_thread_id"])
	if isForum, _ := chat["is_forum"].(bool); isForum {
		topic := int64(0)
		if isTopic, _ := message["is_topic_message"].(bool); isTopic && hasThreadID {
			topic = int64(threadID)
		}
		return "t" + strconv.FormatInt(topic, 10)
	}
	if hasThreadID {
		return strconv.FormatInt(int64(threadID), 10)
	}
	if reply, ok := dynMap(message["reply_to_message"]); ok {
		if replyID, ok := dynNum(reply["message_id"]); ok {
			replyIDStr := strconv.FormatInt(int64(replyID), 10)
			if key, ok := state.threadOf(replyIDStr); ok {
				return key
			}
			return replyIDStr
		}
	}
	if messageID, ok := dynNum(message["message_id"]); ok {
		return strconv.FormatInt(int64(messageID), 10)
	}
	return telegramDirectThread
}

// telegramMessageText returns the text of a message: text, else
// caption (Bun messageEvent).
func telegramMessageText(message map[string]any) string {
	if message == nil {
		return ""
	}
	if text, ok := dynStr(message["text"]); ok {
		return text
	}
	if caption, ok := dynStr(message["caption"]); ok {
		return caption
	}
	return ""
}

// telegramMessageEntities returns the entities of a message: entities,
// else caption_entities (Bun messageEvent).
func telegramMessageEntities(message map[string]any) []any {
	if entities, ok := dynArr(message["entities"]); ok {
		return entities
	}
	if entities, ok := dynArr(message["caption_entities"]); ok {
		return entities
	}
	return nil
}

// telegramWithoutMention strips the bot mention from a message text
// (Bun withoutMention): a @username mention matching the bot's
// username, a text_mention of the bot's id, or a bot_command ending
// in @username. Offsets and lengths are Telegram UTF-16 units, so
// they are converted to byte ranges before cutting. It returns the
// stripped text and whether the bot was mentioned.
func telegramWithoutMention(text string, entities []any, botID, botUsername string) (string, bool) {
	handle := ""
	if botUsername != "" {
		handle = "@" + strings.ToLower(botUsername)
	}
	type cut struct{ start, end int }
	cuts := []cut{}
	for _, entity := range entities {
		record, ok := dynMap(entity)
		if !ok {
			continue
		}
		offset, okOffset := dynNum(record["offset"])
		length, okLength := dynNum(record["length"])
		if !okOffset || !okLength {
			continue
		}
		typ, _ := dynStr(record["type"])
		start, end, ok := telegramUTF16Range(text, int(offset), int(length))
		if !ok {
			continue
		}
		part := strings.ToLower(text[start:end])
		switch typ {
		case "mention":
			if handle != "" && part == handle {
				cuts = append(cuts, cut{start, end})
			}
		case "text_mention":
			if user, ok := dynMap(record["user"]); ok && dynID(user["id"]) == botID {
				cuts = append(cuts, cut{start, end})
			}
		case "bot_command":
			if handle != "" && strings.HasSuffix(part, handle) {
				cuts = append(cuts, cut{end - len(handle), end})
			}
		}
	}
	if len(cuts) == 0 {
		return strings.TrimSpace(text), false
	}
	// Cut right to left so earlier offsets stay valid.
	sort.Slice(cuts, func(i, j int) bool { return cuts[i].start > cuts[j].start })
	result := text
	for _, c := range cuts {
		result = result[:c.start] + result[c.end:]
	}
	return strings.TrimSpace(result), true
}

// telegramUTF16Range converts a Telegram UTF-16 offset/length pair
// into a byte range of s. It reports false when either boundary
// falls inside a rune.
func telegramUTF16Range(s string, offset, length int) (int, int, bool) {
	start, ok := telegramUTF16Index(s, offset)
	if !ok {
		return 0, 0, false
	}
	end, ok := telegramUTF16Index(s, offset+length)
	if !ok {
		return 0, 0, false
	}
	return start, end, true
}

// telegramUTF16Index returns the byte index of the rune starting at
// UTF-16 unit offset, or false when the offset falls inside a rune
// or past the end.
func telegramUTF16Index(s string, unit int) (int, bool) {
	u := 0
	for i, r := range s {
		if u == unit {
			return i, true
		}
		if r > 0xFFFF {
			u += 2
		} else {
			u++
		}
	}
	if u == unit {
		return len(s), true
	}
	return 0, false
}

// telegramInboundFiles extracts the files of a message (Bun
// inboundFiles): the largest photo, document, video, audio, voice,
// animation, or video note. The file id doubles as the download
// url, like Bun.
func telegramInboundFiles(message map[string]any) []telegramInboundFile {
	if message == nil {
		return nil
	}
	files := []telegramInboundFile{}
	add := func(value any, fallbackName, fallbackType string) {
		record, ok := dynMap(value)
		if !ok {
			return
		}
		fileID, ok := dynStr(record["file_id"])
		if !ok || fileID == "" {
			return
		}
		for _, file := range files {
			if file.id == fileID {
				return
			}
		}
		name, _ := dynStr(record["file_name"])
		if name == "" {
			name = fallbackName
		}
		mimeType, _ := dynStr(record["mime_type"])
		if mimeType == "" {
			mimeType = fallbackType
		}
		size, _ := dynNum(record["file_size"])
		files = append(files, telegramInboundFile{
			id:       fileID,
			name:     name,
			mimeType: mimeType,
			size:     int64(size),
		})
	}
	if photos, ok := dynArr(message["photo"]); ok && len(photos) > 0 {
		add(photos[len(photos)-1], "photo.jpg", "image/jpeg")
	}
	add(message["document"], "document", "application/octet-stream")
	add(message["video"], "video.mp4", "video/mp4")
	add(message["audio"], "audio.mp3", "audio/mpeg")
	add(message["voice"], "voice.ogg", "audio/ogg")
	add(message["animation"], "animation.mp4", "video/mp4")
	add(message["video_note"], "video-note.mp4", "video/mp4")
	return files
}

// telegramFileNames joins file names the way Bun falls back to them
// when a message has files but no text (fileNames).
func telegramFileNames(files []telegramInboundFile) string {
	names := make([]string, 0, len(files))
	for _, file := range files {
		names = append(names, file.name)
	}
	return strings.Join(names, ", ")
}

// telegramPersonName renders a Telegram user's display name (Bun
// personName): first + last name, else the username.
func telegramPersonName(user map[string]any) string {
	first, _ := dynStr(user["first_name"])
	last, _ := dynStr(user["last_name"])
	name := strings.TrimSpace(strings.TrimSpace(first) + " " + strings.TrimSpace(last))
	if name != "" {
		return name
	}
	username, _ := dynStr(user["username"])
	return username
}

// dynMap, dynStr, dynID, dynNum and dynArr read untrusted decoded
// JSON the way Bun's runtime-values helpers do (isDynamicRecord,
// isString, isNumber): numbers are float64, and ids render decimal
// (Bun String(id)).
func dynMap(value any) (map[string]any, bool) {
	record, ok := value.(map[string]any)
	return record, ok
}

func dynStr(value any) (string, bool) {
	s, ok := value.(string)
	return s, ok
}

// dynID renders an id field: a string as-is, a JSON number decimal.
func dynID(value any) string {
	if s, ok := value.(string); ok {
		return s
	}
	if n, ok := dynNum(value); ok {
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	return ""
}

func dynNum(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case int64:
		return float64(v), true
	default:
		return 0, false
	}
}

func dynArr(value any) ([]any, bool) {
	list, ok := value.([]any)
	return list, ok
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
