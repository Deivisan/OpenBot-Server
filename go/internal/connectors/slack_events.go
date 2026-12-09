package connectors

import (
	"regexp"
	"strings"
)

// Slack inbound events (Bun src/backend/messaging/slack/slack-events.ts,
// fork pin e65d5921e7).
//
// The transport parses the decoded Events API body into a
// slackInboundMessage (a message that reaches an agent) or a
// slackInboundAction (a button tap). The rules are Bun's:
//   - the team must be the connected workspace, the event must carry
//     a channel, a ts and a user, and bot messages (bot_id set, or
//     the user is the bot itself) never reach an agent;
//   - only message events and app_mentions count, and only the
//     file_share subtype passes through besides plain messages;
//   - an app_mention, or a message that addresses the bot by its
//     bot id, reaches the agent in the channel; a DM always does; a
//     message inside a thread reaches the agent only when the thread
//     already exists (requiresLink) — unless it mentions the bot,
//     which makes it a fresh mention instead;
//   - interactivity payloads are block_actions with one action:
//     openbot_accept / openbot_decline resolve a pending approval,
//     openbot_stop stops the running turn.

// slackActionIDs are the block action_ids the host mints on its own
// buttons (Bun SLACK_ACTION_IDS). The token travels in the action
// value; the action_id only says which button was tapped.
var slackActionIDs = map[string]string{
	"accept":  "openbot_accept",
	"decline": "openbot_decline",
	"stop":    "openbot_stop",
}

// slackInboundFile is one file attached to a Slack message (Bun
// InboundFile): only the id, the name, the mime type, the declared
// size and the private download URL. Files are downloaded into
// attachment drafts before the turn (slackDownloadFiles); when
// there is no text the names ride as the message text (Bun's
// fileNames fallback on Telegram — Slack's Bun text has no such
// fallback, but the Go host keeps the names line so a text-less
// message still reads).
type slackInboundFile struct {
	id       string
	name     string
	mimeType string
	size     float64
	url      string
}

// slackInboundMessage is one Slack message that reaches an agent
// (Bun InboundMessage for Slack).
type slackInboundMessage struct {
	dedupKey         string // channel:ts (Bun: `${channel}:${ts}`)
	channelID        string
	messageID        string // ts
	authorID         string
	authorName       string // "" — Slack events carry no name; the turn uses the id
	placeName        string // "" — resolved by receiveSlackMessage for channels; the title uses the workspace
	text             string // plainText: Slack markup stripped
	mentionedUserIDs []string
	files            []slackInboundFile
	threadKey        string // thread_ts, else the message ts
	replyThreadID    string // thread_ts for a reply, else ""
	isDirect         bool
	requiresLink     bool // thread reply: only when the thread already exists
	mentioned        bool
}

// slackInboundAction is one Slack button tap (Bun InboundAction).
type slackInboundAction struct {
	kind      string // "approval" | "stop"
	decision  string // "accept" | "decline" for approvals, "" for stop
	token     string // the action value: the pending token
	actorID   string
	channelID string
	threadID  string // message.thread_ts, "" when the card is not in a thread
	messageID string // ts of the message carrying the buttons
}

// slackInboundMessage parses one decoded Events API body (Bun
// slackInboundMessage). A nil return means the event never reaches
// an agent. The botUserID is the bot's user id (U...), the botID is
// the bot id (B...) the app may mention instead.
func parseSlackInboundMessage(body map[string]any, workspaceID, botUserID, botID string) *slackInboundMessage {
	if body["team_id"] != workspaceID {
		return nil
	}
	event, ok := dynMap(body["event"])
	if !ok {
		return nil
	}
	channel, ok := dynStr(event["channel"])
	if !ok || channel == "" {
		return nil
	}
	ts, ok := dynStr(event["ts"])
	if !ok || ts == "" {
		return nil
	}
	user, ok := dynStr(event["user"])
	if !ok || user == "" {
		return nil
	}
	// Bot messages never reach an agent.
	if event["bot_id"] != nil || user == botUserID {
		return nil
	}
	if subtype, ok := dynStr(event["subtype"]); ok && subtype != "" && subtype != "file_share" {
		return nil
	}
	threadTS, _ := dynStr(event["thread_ts"])
	text, _ := dynStr(event["text"])
	eventType, _ := dynStr(event["type"])
	base := &slackInboundMessage{
		dedupKey:         channel + ":" + ts,
		channelID:        channel,
		messageID:        ts,
		authorID:         user,
		text:             slackPlainText(text, botUserID, botID),
		mentionedUserIDs: slackMentionIDs(text, botUserID, botID),
		files:            slackInboundFiles(event["files"]),
	}
	// An app_mention, or a message that addresses the bot by its bot
	// id, reaches the agent in the channel (thread key: the thread
	// it is in, else its own ts).
	if eventType == "app_mention" || (eventType == "message" && slackAddressesBotID(event, text, botUserID, botID)) {
		threadKey := ts
		if threadTS != "" {
			threadKey = threadTS
		}
		base.threadKey = threadKey
		base.replyThreadID = threadTS
		base.mentioned = true
		return base
	}
	if eventType != "message" {
		return nil
	}
	// A DM always reaches the agent.
	if channelType, _ := dynStr(event["channel_type"]); channelType == "im" {
		threadKey := ts
		if threadTS != "" {
			threadKey = threadTS
		}
		base.threadKey = threadKey
		base.replyThreadID = threadTS
		base.isDirect = true
		return base
	}
	// A message inside a thread reaches the agent only when the
	// thread already exists (requiresLink). A message that mentions
	// the bot is a fresh mention, not a thread reply — but that case
	// was handled above, so mentioning the bot here means the thread
	// reply is dropped.
	if threadTS == "" || threadTS == ts {
		return nil
	}
	if strings.Contains(text, "<@"+botUserID+">") {
		return nil
	}
	if m := slackLeadingMention.FindStringSubmatch(text); m != nil && m[1] != botUserID {
		return nil
	}
	base.threadKey = threadTS
	base.replyThreadID = threadTS
	base.requiresLink = true
	return base
}

// slackInboundAction parses one decoded interactivity payload (Bun
// slackInboundAction). A nil return means the tap is not one of the
// host's buttons.
func parseSlackInboundAction(payload map[string]any, workspaceID string) *slackInboundAction {
	typ, _ := dynStr(payload["type"])
	if typ != "block_actions" {
		return nil
	}
	team, ok := dynMap(payload["team"])
	if !ok {
		return nil
	}
	teamID, _ := dynStr(team["id"])
	if teamID != workspaceID {
		return nil
	}
	user, ok := dynMap(payload["user"])
	if !ok {
		return nil
	}
	userID, ok := dynStr(user["id"])
	if !ok || userID == "" {
		return nil
	}
	channel, ok := dynMap(payload["channel"])
	if !ok {
		return nil
	}
	channelID, ok := dynStr(channel["id"])
	if !ok || channelID == "" {
		return nil
	}
	message, ok := dynMap(payload["message"])
	if !ok {
		return nil
	}
	messageTS, ok := dynStr(message["ts"])
	if !ok || messageTS == "" {
		return nil
	}
	actions, ok := payload["actions"].([]any)
	if !ok || len(actions) == 0 {
		return nil
	}
	action, ok := dynMap(actions[0])
	if !ok {
		return nil
	}
	value, ok := dynStr(action["value"])
	if !ok || value == "" {
		return nil
	}
	actionID, _ := dynStr(action["action_id"])
	threadTS, _ := dynStr(message["thread_ts"])
	common := slackInboundAction{
		token:     value,
		actorID:   userID,
		channelID: channelID,
		threadID:  threadTS,
		messageID: messageTS,
	}
	switch actionID {
	case slackActionIDs["accept"]:
		common.kind = "approval"
		common.decision = "accept"
		return &common
	case slackActionIDs["decline"]:
		common.kind = "approval"
		common.decision = "decline"
		return &common
	case slackActionIDs["stop"]:
		common.kind = "stop"
		return &common
	default:
		return nil
	}
}

// slackInboundFiles extracts the attached files of a message event
// (Bun inboundFiles): only records with an id and a private
// download URL count.
func slackInboundFiles(value any) []slackInboundFile {
	list, ok := value.([]any)
	if !ok {
		return nil
	}
	var out []slackInboundFile
	for _, item := range list {
		file, ok := dynMap(item)
		if !ok {
			continue
		}
		id, ok := dynStr(file["id"])
		if !ok || id == "" {
			continue
		}
		url, ok := dynStr(file["url_private_download"])
		if !ok || url == "" {
			continue
		}
		name, _ := dynStr(file["name"])
		if name == "" {
			name = id
		}
		mimeType, _ := dynStr(file["mimetype"])
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		size, _ := dynNum(file["size"])
		out = append(out, slackInboundFile{id: id, name: name, mimeType: mimeType, size: size, url: url})
	}
	return out
}

// slackAddressesBotID reports whether the message addresses the bot
// by its bot id (Bun addressesBotId): the text mentions the bot id
// and not the bot user id, outside a DM.
func slackAddressesBotID(event map[string]any, text, botUserID, botID string) bool {
	if botID == "" {
		return false
	}
	if channelType, _ := dynStr(event["channel_type"]); channelType == "im" {
		return false
	}
	ids := slackMentionedIDs(text)
	for _, id := range ids {
		if id == botID {
			for _, other := range ids {
				if other == botUserID {
					return false
				}
			}
			return true
		}
	}
	return false
}

var slackMentionPattern = regexp.MustCompile(`<@([A-Z0-9]+)(?:\|[^>]*)?>`)
var slackLeadingMention = regexp.MustCompile(`^\s*<@([A-Z0-9]+)(?:\|[^>]*)?>`)

// slackMentionedIDs lists the user ids mentioned in Slack markup
// (Bun mentionedIds), in order of appearance.
func slackMentionedIDs(text string) []string {
	var out []string
	for _, m := range slackMentionPattern.FindAllStringSubmatch(text, -1) {
		if m[1] != "" {
			out = append(out, m[1])
		}
	}
	return out
}

// slackMentionIDs lists the mentioned user ids except the bot itself
// (Bun slackMentionIds), deduplicated.
func slackMentionIDs(text, botUserID, botID string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range slackMentionedIDs(text) {
		if id == "" || id == botUserID || id == botID || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

var (
	slackSubteamPattern = regexp.MustCompile(`<!subteam\^([A-Z0-9]+)(?:\|([^>]+))?>`)
	slackChannelPattern = regexp.MustCompile(`<#[A-Z0-9]+\|([^>]*)>`)
	slackSpecialPattern = regexp.MustCompile(`<!(here|channel|everyone)>`)
	slackMailtoLabel    = regexp.MustCompile(`<mailto:([^|>]+)\|([^>]+)>`)
	slackMailtoBare     = regexp.MustCompile(`<mailto:([^>]+)>`)
	slackLinkLabel      = regexp.MustCompile(`<(https?:[^|>]+)\|([^>]+)>`)
	slackLinkBare       = regexp.MustCompile(`<(https?:[^|>]+)>`)
	slackUserMention    = regexp.MustCompile(`<@([A-Z0-9]+)(?:\|[^>]*)?>`)
)

// slackPlainText strips Slack markup to plain text (Bun plainText):
// the bot mention disappears, other user mentions become @id, group
// mentions keep their label, channel links become #name, mailto and
// http links keep label and address, and the HTML escapes are
// undone.
func slackPlainText(text, botUserID, botID string) string {
	out := strings.ReplaceAll(text, "<@"+botUserID+">", "")
	out = slackUserMention.ReplaceAllStringFunc(out, func(m string) string {
		id := slackUserMention.FindStringSubmatch(m)[1]
		if botID != "" && id == botID {
			return ""
		}
		return "@" + id
	})
	out = slackSubteamPattern.ReplaceAllStringFunc(out, func(m string) string {
		parts := slackSubteamPattern.FindStringSubmatch(m)
		if parts[2] != "" {
			return parts[2]
		}
		return "@group:" + parts[1]
	})
	out = slackChannelPattern.ReplaceAllString(out, "#$1")
	out = slackSpecialPattern.ReplaceAllString(out, "@$1")
	out = slackMailtoLabel.ReplaceAllStringFunc(out, func(m string) string {
		parts := slackMailtoLabel.FindStringSubmatch(m)
		if parts[1] == parts[2] {
			return parts[1]
		}
		return parts[2] + " (" + parts[1] + ")"
	})
	out = slackMailtoBare.ReplaceAllString(out, "$1")
	out = slackLinkLabel.ReplaceAllString(out, "$2 ($1)")
	out = slackLinkBare.ReplaceAllString(out, "$1")
	out = strings.ReplaceAll(out, "&lt;", "<")
	out = strings.ReplaceAll(out, "&gt;", ">")
	out = strings.ReplaceAll(out, "&amp;", "&")
	return strings.TrimSpace(out)
}
