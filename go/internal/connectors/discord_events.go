package connectors

import (
	"regexp"
	"strings"
)

// Discord inbound events (Bun
// src/backend/messaging/discord/discord-events.ts and the
// DiscordDelivery decode in
// packages/contracts/src/signal-protocol/discord-api.ts, fork pin
// e65d5921e7).
//
// The relay delivers only messages the bot can read (Discord gives
// the text only when the message mentions the bot, or for system
// messages), so the transport takes every delivered message: there
// is no mention gate here, like Bun's DiscordTransport. A message
// becomes a turn on the channel's link thread; an interaction
// resolves an approval or a stop; `removed` marks the connection
// invalid.
//
// Go differences, all documented where they bite:
//   - The turn text carries the Bun prompt context
//     (messagingPromptText): the earlier messages of the channel
//     and the message this one replies to, in the Bun sections,
//     before the message itself. The quote's attachments ride
//     the turn too: Bun merges them into message.files
//     (discord-events.ts), and so does the parser below. Bun's
//     quoted group in #receive is dead for Discord too —
//     InboundMessage.replyTo carries no messageId/files, like
//     Telegram — so the reply's files arrive as own files,
//     never as a separate quoted group.
//   - Attachments travel as file names in the text when there is
//     no text (Bun's fileNames fallback in discordContextText);
//     the files themselves are downloaded by the transport, so
//     the agent gets them as drafts.

// discordCustomIDPrefix is the prefix of every button the host
// mints (Bun DISCORD_CUSTOM_ID_PREFIX).
const discordCustomIDPrefix = "openbot:"

// discordButtonActions are the button actions a custom id can
// carry (Bun DISCORD_BUTTON_ACTIONS).
var discordButtonActions = map[string]bool{
	"accept":  true,
	"decline": true,
	"stop":    true,
}

// discordInboundFile is one file attached to a Discord message
// (Bun DiscordInboundAttachment).
type discordInboundFile struct {
	id       string
	name     string
	mimeType string
	size     float64
	url      string
}

// discordInboundMessage is one Discord message that reaches an
// agent (Bun InboundMessage for Discord).
type discordInboundMessage struct {
	dedupKey         string // channelId:id (Bun: `${channelId}:${id}`)
	channelID        string
	messageID        string // id
	authorID         string
	authorName       string
	authorRoleIDs    []string
	text             string // discordPlainText: Discord markup stripped
	mentionedUserIDs []string
	files            []discordInboundFile
	threadKey        string // reply root when replying to the bot, else the message id
	isDirect         bool   // always false, like Bun: Discord has no DM flag here
	requiresLink     bool   // always false, like Bun
	replyTo          *discordReplyRef
}

// discordReplyRef is the quoted message a message replies to (Bun
// InboundMessage.replyTo: authorName, text, sentAt). text is the
// Bun discordContextText of the quote: forward marker, plain text,
// attached file names, embeds.
type discordReplyRef struct {
	authorName string
	text       string
	sentAt     string
}

// discordContextText renders one message for the prompt context
// (Bun discord-events.ts discordContextText): a forwarded marker,
// the text, the attached file names, and the embeds, joined with
// newlines, dropping the empty parts.
func discordContextText(text string, attachments []discordInboundFile, embeds []string, forwarded bool) string {
	var parts []string
	if forwarded {
		if text != "" || len(attachments) > 0 || len(embeds) > 0 {
			parts = append(parts, "(Forwarded message)")
		} else {
			parts = append(parts, "(Forwarded message: Discord did not give its text or files)")
		}
	}
	if text != "" {
		parts = append(parts, text)
	}
	if len(attachments) > 0 {
		names := make([]string, 0, len(attachments))
		for _, file := range attachments {
			names = append(names, file.name)
		}
		parts = append(parts, "(Attached files: "+strings.Join(names, ", ")+")")
	}
	for _, embed := range embeds {
		parts = append(parts, "(Embed)\n"+discordPlainText(embed))
	}
	return strings.Join(parts, "\n")
}

// discordInboundAction is one Discord button tap (Bun
// InboundAction).
type discordInboundAction struct {
	kind        string // "approval" | "stop"
	decision    string // "accept" | "decline" for approvals, "" for stop
	token       string // the action token after the openbot: prefix
	actorID     string
	channelID   string
	messageID   string // id of the message carrying the buttons
	replyHandle string // interaction id, for the interactionReply answer
}

// parseDiscordInboundMessage parses one decoded discord-delivery
// body (Bun discordInboundMessage). A nil return means the delivery
// is not a message for an agent. The delivery is the decoded
// `{kind: "message", message: {...}}` object.
func parseDiscordInboundMessage(delivery map[string]any) *discordInboundMessage {
	message, ok := dynMap(delivery["message"])
	if !ok {
		return nil
	}
	id, ok := dynStr(message["id"])
	if !ok || id == "" {
		return nil
	}
	channelID, ok := dynStr(message["channelId"])
	if !ok || channelID == "" {
		return nil
	}
	authorID, ok := dynStr(message["authorId"])
	if !ok || authorID == "" {
		return nil
	}
	content, _ := dynStr(message["content"])
	authorName, _ := dynStr(message["authorName"])
	msg := &discordInboundMessage{
		dedupKey:         channelID + ":" + id,
		channelID:        channelID,
		messageID:        id,
		authorID:         authorID,
		authorName:       authorName,
		text:             discordPlainText(content),
		mentionedUserIDs: discordMentionIDs(content),
		files:            discordInboundFiles(message["attachments"]),
		threadKey:        id,
	}
	// A reply's quoted message rides with it: Bun merges the
	// quote's attachments into the message's own files
	// (discord-events.ts: `[...message.attachments,
	// ...(quote?.attachments ?? [])]`), so the reply's files are
	// downloaded as own files. The quote itself carries no
	// messageId/files in InboundMessage, so there is no separate
	// quoted group to keep — see the doc comment above.
	if reply, ok := dynMap(message["replyTo"]); ok {
		if quote, ok := dynMap(reply["quote"]); ok {
			msg.files = append(msg.files, discordInboundFiles(quote["attachments"])...)
			// The quote rides the Bun prompt context as
			// origin.replyTo (authorName, text, sentAt): the
			// reply's files already merged into msg.files
			// above, so only the context triple is kept here.
			authorName, _ := dynStr(quote["authorName"])
			content, _ := dynStr(quote["content"])
			sentAt, _ := dynStr(quote["sentAt"])
			embeds := make([]string, 0)
			if rawEmbeds, ok := quote["embeds"].([]any); ok {
				for _, raw := range rawEmbeds {
					if s, ok := raw.(string); ok {
						embeds = append(embeds, s)
					}
				}
			}
			forwarded, _ := quote["forwarded"].(bool)
			msg.replyTo = &discordReplyRef{
				authorName: authorName,
				text: discordContextText(
					discordPlainText(content),
					discordInboundFiles(quote["attachments"]),
					embeds, forwarded,
				),
				sentAt: sentAt,
			}
		}
	}
	if roles, ok := message["authorRoleIds"].([]any); ok {
		for _, role := range roles {
			if s, ok := role.(string); ok && s != "" {
				msg.authorRoleIDs = append(msg.authorRoleIDs, s)
			}
		}
	}
	// A reply to the bot's own message continues that message's
	// thread (Bun: reply?.authorIsBot ? reply.rootId ??
	// reply.messageId : message.id); any other reply starts a
	// thread of its own.
	if reply, ok := dynMap(message["replyTo"]); ok {
		if authorIsBot, _ := reply["authorIsBot"].(bool); authorIsBot {
			if rootID, ok := dynStr(reply["rootId"]); ok && rootID != "" {
				msg.threadKey = rootID
			} else if replyID, ok := dynStr(reply["messageId"]); ok && replyID != "" {
				msg.threadKey = replyID
			}
		}
	}
	return msg
}

// discordInboundFiles parses the attachments of a Discord message
// (Bun inboundFile over the attachment list).
func discordInboundFiles(value any) []discordInboundFile {
	list, ok := value.([]any)
	if !ok {
		return nil
	}
	files := make([]discordInboundFile, 0, len(list))
	for _, item := range list {
		attachment, ok := dynMap(item)
		if !ok {
			continue
		}
		id, _ := dynStr(attachment["id"])
		name, _ := dynStr(attachment["filename"])
		if id == "" && name == "" {
			continue
		}
		mimeType, _ := dynStr(attachment["contentType"])
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		size, _ := attachment["size"].(float64)
		url, _ := dynStr(attachment["url"])
		files = append(files, discordInboundFile{id: id, name: name, mimeType: mimeType, size: size, url: url})
	}
	return files
}

// parseDiscordInboundAction parses one decoded discord-delivery
// body (Bun discordInboundAction). A nil return means the tap is
// not one of the host's buttons: the custom id must start with
// `openbot:` and carry exactly `<action>:<token>`.
func parseDiscordInboundAction(delivery map[string]any) *discordInboundAction {
	interaction, ok := dynMap(delivery["interaction"])
	if !ok {
		return nil
	}
	customID, ok := dynStr(interaction["customId"])
	if !ok || !strings.HasPrefix(customID, discordCustomIDPrefix) {
		return nil
	}
	rest := strings.Split(strings.TrimPrefix(customID, discordCustomIDPrefix), ":")
	if len(rest) != 2 || rest[1] == "" || !discordButtonActions[rest[0]] {
		return nil
	}
	userID, ok := dynStr(interaction["userId"])
	if !ok || userID == "" {
		return nil
	}
	channelID, ok := dynStr(interaction["channelId"])
	if !ok || channelID == "" {
		return nil
	}
	messageID, _ := dynStr(interaction["messageId"])
	interactionID, _ := dynStr(interaction["id"])
	action := &discordInboundAction{
		token:       rest[1],
		actorID:     userID,
		channelID:   channelID,
		messageID:   messageID,
		replyHandle: interactionID,
	}
	if rest[0] == "stop" {
		action.kind = "stop"
		return action
	}
	action.kind = "approval"
	action.decision = rest[0]
	return action
}

// discordCustomID builds the custom id of a button (Bun
// discordCustomId): `openbot:<action>:<token>`.
func discordCustomID(action, token string) string {
	return discordCustomIDPrefix + action + ":" + token
}

var (
	discordUserMentionPattern    = regexp.MustCompile(`<@!?([0-9]+)>`)
	discordRoleMentionPattern    = regexp.MustCompile(`<@&([0-9]+)>`)
	discordChannelMentionPattern = regexp.MustCompile(`<#([0-9]+)>`)
	discordEmojiPattern          = regexp.MustCompile(`<a?:([A-Za-z0-9_]+):[0-9]+>`)
)

// discordMentionIDs lists the user ids a Discord message mentions
// (Bun discordMentionIds): `<@id>` and `<@!id>`, deduped, in order.
// Role mentions (`<@&id>`) are not user mentions.
func discordMentionIDs(text string) []string {
	seen := map[string]bool{}
	ids := []string{}
	for _, match := range discordUserMentionPattern.FindAllStringSubmatch(text, -1) {
		if id := match[1]; id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}

// discordPlainText strips Discord markup to plain text (Bun
// discordPlainText): user mentions become @id, role mentions
// @role:id, channel mentions #id, custom emoji :name:.
func discordPlainText(text string) string {
	text = discordUserMentionPattern.ReplaceAllString(text, "@$1")
	text = discordRoleMentionPattern.ReplaceAllString(text, "@role:$1")
	text = discordChannelMentionPattern.ReplaceAllString(text, "#$1")
	text = discordEmojiPattern.ReplaceAllString(text, ":$1:")
	return strings.TrimSpace(text)
}
