package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Outbound post (Bun MessagingService.#outboundPost,
// src/backend/messaging/messaging-service.ts:1751-1890, fork pin
// e65d5921e7): the explicit post an agent (or a workflow) asks the
// host to send to a place of a connected workspace/server/chat —
// text, files, and (Discord only) embeds. It is NOT the turn answer
// path: a finished turn posts its text first and uploads its files
// after (see answer_files.go); #outboundPost is the one the
// `messaging_post` tool calls, and the one the workflow send actions
// call through discordSend/telegramSend/slackSend.
//
// There is no Team API route or capability for it in the contracts
// pin — the app reaches it through the MCP tool `messaging_post`
// (and workflows, which have no producer in the Go host). The Go
// host contributes no MCP servers of its own (acp/client.go), so
// OutboundPost has no caller yet: it is the shared posting logic
// the future MCP-tool lane (and any workflow producer) will call.
// ParseMessagingPost validates the `messaging_post` tool arguments
// in the Bun shape for that lane.
//
// Bun branches, mirrored here:
//   - no live connection → {error: "This connection does not run now.", failure: "not-running"}
//   - embeds on a non-Discord platform → refused, verbatim
//   - Telegram posts only in its own chat → refused, verbatim
//   - text empty + files only → adapter.upload alone; nothing sent
//     is the verbatim "No file was sent: ..." error
//   - one file, no embeds, adapter with postFileWithText (Discord
//     only) → the captioned upload; a null answer falls through to
//     the general path, a failure is {error, failure: "unknown"}
//   - otherwise → post the text first (postAnswer, or postEmbeds
//     on Discord), then upload the files; skipped files ride the
//     answer; a failed text post carries the verbatim "A long text
//     goes in more than one post..." suffix
//   - Discord answers carry the message URL
//     https://discord.com/channels/{guildId}/{channelId}/{id}
//
// Deliberate deviations, all documented:
//   - Bun addresses a connection by its opaque id
//     (messaging-<uuid>); Go addresses it by (platform,
//     workspaceId) in memory, and the durable mapping between the
//     two is `projection_messaging_connections` (see
//     connection_ids.go). OutboundPost takes (platform,
//     workspaceId) directly; OutboundPostByConnection resolves
//     the opaque id first.
//   - The text is not redacted (Bun redactPostText masks
//     registered secrets): the Go host has no secret registry,
//     and the turn transports post agent text as-is too.
//   - rememberPost is not called: Go does not remember outbound
//     posts in chat state (pre-existing deviation, recorded for
//     the answer-file lanes).
//   - skippedReasons is never filled: Go's per-platform Upload
//     never fails as a whole (per-file skips only), so there is
//     no single upload failure reason to report.
//   - The ping is returned, never recorded: Go has no pings
//     store (Bun recordPings). Slack pinged users ride it; the
//     direct ping never fires (no adapter implements directChat).

// messagingNotRunning is the Bun MESSAGING_NOT_RUNNING text
// (messaging-threads.ts:257), verbatim.
const messagingNotRunning = "This connection does not run now."

// OutboundTarget is the destination of an outbound post (Bun
// MessageTarget): the platform channel id and, when set, the thread
// to reply in — a Slack thread ts, a Discord or Telegram message
// id, or t<topic id> for a Telegram forum topic.
type OutboundTarget struct {
	ChannelID string
	ReplyTo   string
}

// OutboundPing is the ping a posted answer carries (Bun
// #outboundPost ping): the users the text pinged and the text that
// pinged them. Only Slack produces one here (its <@U...> mentions,
// minus the bot); the direct ping never fires — no adapter
// implements directChat.
type OutboundPing struct {
	UserIDs []string
	Text    string
}

// OutboundPostResult is the answer of an outbound post (Bun
// #outboundPost return): posted with the message id (and the
// Discord URL), or an error with a failure kind. Failure is one of
// "not-running" | "refused" | "unknown".
type OutboundPostResult struct {
	Posted       bool
	MessageID    string
	URL          string
	SkippedFiles []string
	Error        string
	Failure      string
	Ping         *OutboundPing
}

func outboundNotRunning() OutboundPostResult {
	return OutboundPostResult{Error: messagingNotRunning, Failure: "not-running"}
}

func outboundRefused(message string) OutboundPostResult {
	return OutboundPostResult{Error: message, Failure: "refused"}
}

func outboundUnknown(err error) OutboundPostResult {
	return OutboundPostResult{Error: err.Error(), Failure: "unknown"}
}

// OutboundPost sends an explicit post to a place of a connected
// workspace/server/chat (Bun #outboundPost). text is the markdown;
// files are already-resolved answer files (Bun MessagingAnswerFile
// — resolving the agent's local paths into them is the caller's
// job, like Bun's openFiles); embeds ride Discord only.
func (r *Registry) OutboundPost(ctx context.Context, platform Platform, workspaceID string, target OutboundTarget, text string, files []messagingAnswerFile, embeds []DiscordEmbed) OutboundPostResult {
	conn := r.outboundConnection(platform, workspaceID)
	if conn == nil || !conn.Enabled {
		return outboundNotRunning()
	}
	if !r.outboundReady(platform, workspaceID, len(files) > 0) {
		return outboundNotRunning()
	}
	if len(embeds) > 0 && platform != PlatformDiscord {
		return outboundRefused("Only a Discord post can have embeds. Post the text alone.")
	}
	if platform == PlatformTelegram && target.ChannelID != workspaceID {
		return outboundRefused("A Telegram connection posts only in its own chat. Use the connection of that chat.")
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" && len(embeds) == 0 && len(files) > 0 {
		return r.outboundFilesOnly(ctx, platform, conn, target, files)
	}
	if len(files) == 1 && len(embeds) == 0 && platform == PlatformDiscord {
		driver := r.discordDriverFor(conn)
		id, err := driver.PostFileWithText(ctx, target.ChannelID, target.ReplyTo, text, discordUploadFile{Path: files[0].Path, Name: files[0].Name, MIMEType: files[0].MIMEType})
		if err != nil {
			return outboundUnknown(err)
		}
		if id != "" {
			return OutboundPostResult{
				Posted:    true,
				MessageID: id,
				URL:       discordMessageURL(workspaceID, target.ChannelID, id),
			}
		}
		// A null answer (blank caption, unreadable/empty/over-limit
		// file, refused before the post) falls through to the
		// general path: post the text, then upload the file.
	}
	return r.outboundPostTextFirst(ctx, platform, conn, target, text, files, embeds)
}

// OutboundPostByConnection sends an explicit post addressed by
// the Bun opaque connection id (Bun #outboundPost: the id is the
// connection — #live is keyed by it). An unknown id answers the
// Bun not-running result: #outboundPost returns
// MESSAGING_NOT_RUNNING when #live has no such connection, never
// a new error shape.
func (r *Registry) OutboundPostByConnection(ctx context.Context, connectionID string, target OutboundTarget, text string, files []messagingAnswerFile, embeds []DiscordEmbed) OutboundPostResult {
	platform, workspaceID, ok := r.resolveMessagingConnectionID(ctx, connectionID)
	if !ok {
		return outboundNotRunning()
	}
	return r.OutboundPost(ctx, platform, workspaceID, target, text, files, embeds)
}

// outboundConnection returns the enabled connection for a platform
// workspace, or nil (Bun #live.get(connectionId)).
func (r *Registry) outboundConnection(platform Platform, workspaceID string) *MessagingConnection {
	r.mu.Lock()
	defer r.mu.Unlock()
	if byWorkspace := r.connections[platform]; byWorkspace != nil {
		return byWorkspace[workspaceID]
	}
	return nil
}

// outboundReady reports whether the platform's call seams are wired
// (Bun live.identity): a connection without them cannot post. With
// files, the file seam must be wired too — otherwise every file
// would only ever be skipped.
func (r *Registry) outboundReady(platform Platform, workspaceID string, withFiles bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch platform {
	case PlatformDiscord:
		if r.DiscordCall == nil {
			return false
		}
		return !withFiles || r.DiscordCallWithFile != nil
	case PlatformTelegram:
		if r.TelegramCall == nil {
			return false
		}
		return !withFiles || r.TelegramFileUpload != nil
	case PlatformSlack:
		if r.SlackAPI == nil {
			return false
		}
		return r.tokens[PlatformSlack][workspaceID] != ""
	default:
		return false
	}
}

// outboundFilesOnly is the files-only branch (Bun #outboundPost:
// no text, no embeds, files): adapter.upload alone. Nothing sent
// is the verbatim "No file was sent: ..." error; a sent file that
// survives answers posted with the first message id the platform
// reports (Telegram only — Discord and Slack uploads report none)
// and the skipped names.
func (r *Registry) outboundFilesOnly(ctx context.Context, platform Platform, conn *MessagingConnection, target OutboundTarget, files []messagingAnswerFile) OutboundPostResult {
	skipped, firstID := r.outboundUpload(ctx, platform, conn, target, files)
	sent := len(files) - len(skipped)
	if sent <= 0 {
		return OutboundPostResult{
			Error:   "No file was sent: a file can be empty, too large for the platform or not readable, or its send failed on the way. A file can be in the place already. Do not post it again only because of this error.",
			Failure: "unknown",
		}
	}
	result := OutboundPostResult{Posted: true, MessageID: firstID}
	if len(skipped) > 0 {
		result.SkippedFiles = skipped
	}
	if platform == PlatformDiscord && firstID != "" {
		result.URL = discordMessageURL(conn.WorkspaceID, target.ChannelID, firstID)
	}
	return result
}

// outboundPostTextFirst is the general branch (Bun #outboundPost):
// post the text first (postAnswer, or postEmbeds on Discord), then
// upload the files. A failed text post carries the verbatim "A long
// text goes in more than one post..." suffix; skipped files ride
// the posted answer. A blank text with files and no embeds posts no
// text at all — Bun would post an empty message there, Go skips it
// (the turn path never posts empty text either).
func (r *Registry) outboundPostTextFirst(ctx context.Context, platform Platform, conn *MessagingConnection, target OutboundTarget, text string, files []messagingAnswerFile, embeds []DiscordEmbed) OutboundPostResult {
	var messageID string
	if strings.TrimSpace(text) != "" || len(embeds) > 0 {
		id, err := r.outboundPostText(ctx, platform, conn, target, text, embeds)
		if err != nil {
			return OutboundPostResult{
				Error:   fmt.Sprintf("%s A long text goes in more than one post, so a part of it can be posted already. Do not post it again only because of this error.", err.Error()),
				Failure: "unknown",
			}
		}
		messageID = id
	}
	result := OutboundPostResult{Posted: true, MessageID: messageID}
	if platform == PlatformDiscord && messageID != "" {
		result.URL = discordMessageURL(conn.WorkspaceID, target.ChannelID, messageID)
	}
	if len(files) > 0 {
		if skipped, _ := r.outboundUpload(ctx, platform, conn, target, files); len(skipped) > 0 {
			result.SkippedFiles = skipped
		}
	}
	if platform == PlatformSlack {
		if pinged := slackMentionIDs(text, slackBotUserID(conn), r.slackBotID(conn.WorkspaceID)); len(pinged) > 0 {
			result.Ping = &OutboundPing{UserIDs: pinged, Text: text}
		}
	}
	return result
}

// outboundPostText posts the text on a platform (Bun postAnswer,
// or postEmbeds on Discord): the first chunk carries the embeds,
// the rest post plain.
func (r *Registry) outboundPostText(ctx context.Context, platform Platform, conn *MessagingConnection, target OutboundTarget, text string, embeds []DiscordEmbed) (string, error) {
	switch platform {
	case PlatformDiscord:
		driver := r.discordDriverFor(conn)
		if len(embeds) > 0 {
			return driver.PostEmbeds(ctx, target.ChannelID, target.ReplyTo, text, embeds)
		}
		return driver.PostAnswer(ctx, target.ChannelID, target.ReplyTo, text, "")
	case PlatformTelegram:
		driver := r.telegramDriverFor(conn)
		threadKey, replyTo := outboundTelegramTarget(target.ReplyTo)
		return driver.Post(ctx, conn.WorkspaceID, threadKey, replyTo, text)
	case PlatformSlack:
		driver := r.slackDriverFor(conn)
		channel, err := driver.slackFileChannel(ctx, target.ChannelID)
		if err != nil {
			return "", err
		}
		return driver.PostAnswer(ctx, channel, target.ReplyTo, text, "")
	default:
		return "", fmt.Errorf("connectors: outbound post has no driver for platform %s", platform)
	}
}

// outboundUpload uploads files on a platform (Bun adapter.upload)
// and reports the skipped names and the first posted message id
// (Telegram only — Discord and Slack uploads report no id).
func (r *Registry) outboundUpload(ctx context.Context, platform Platform, conn *MessagingConnection, target OutboundTarget, files []messagingAnswerFile) (skipped []string, firstID string) {
	switch platform {
	case PlatformDiscord:
		driver := r.discordDriverFor(conn)
		discordFiles := make([]discordUploadFile, 0, len(files))
		for _, file := range files {
			discordFiles = append(discordFiles, discordUploadFile{Path: file.Path, Name: file.Name, MIMEType: file.MIMEType})
		}
		return driver.Upload(ctx, target.ChannelID, target.ReplyTo, discordFiles), ""
	case PlatformTelegram:
		driver := r.telegramDriverFor(conn)
		threadKey, replyTo := outboundTelegramTarget(target.ReplyTo)
		return driver.Upload(ctx, threadKey, replyTo, files)
	case PlatformSlack:
		driver := r.slackDriverFor(conn)
		return driver.Upload(ctx, target.ChannelID, target.ReplyTo, files), ""
	default:
		names := make([]string, 0, len(files))
		for _, file := range files {
			names = append(names, file.Name)
		}
		return names, ""
	}
}

// outboundTelegramTarget splits a Bun replyThreadId into the Go
// Telegram driver's threadKey + replyTo: t<topic id> is a forum
// topic (threadKey), anything else is the message id to reply to.
func outboundTelegramTarget(replyTo string) (threadKey, reply string) {
	if strings.HasPrefix(replyTo, "t") {
		return replyTo, ""
	}
	return "", replyTo
}

// discordMessageURL is the message URL #outboundPost answers on
// Discord (Bun): https://discord.com/channels/{guildId}/
// {channelId}/{messageId}.
func discordMessageURL(guildID, channelID, messageID string) string {
	return "https://discord.com/channels/" + guildID + "/" + channelID + "/" + messageID
}

// MessagingPostCall is one parsed `messaging_post` tool call (Bun
// parseMessagingOutboundTool, messaging-tools.ts): the connection
// id, the place, the optional reply target, the text, the local
// file paths, and the Discord embeds. Connection is the Bun
// connection id — OutboundPostByConnection resolves it to a Go
// (platform, workspace) through the durable connections table
// (see connection_ids.go).
type MessagingPostCall struct {
	Connection string
	Place      string
	ReplyTo    string
	Text       string
	Files      []string
	Embeds     []DiscordEmbed
}

// messagingPostTextLimit is the Bun POST_CHARACTERS cap
// (messaging-tools.ts: 8_000 characters, UTF-16 units).
const messagingPostTextLimit = 8000

// messagingPostIdentifierLimit is the Bun INPUT_LIMITS.identifier
// cap (128 characters, UTF-16 units) for connection/place/replyTo.
const messagingPostIdentifierLimit = 128

// messagingPostPathLimit is the Bun INPUT_LIMITS.path cap (4_096
// characters, UTF-16 units) for file paths.
const messagingPostPathLimit = 4096

// ParseMessagingPost validates `messaging_post` tool arguments (Bun
// parseMessagingOutboundTool + postSchema, messaging-tools.ts):
// strict keys (connection, place, replyTo, text, files, embeds),
// connection and place required, text trimmed to at most 8_000
// UTF-16 units, at most 10 file paths, embeds validated as Discord
// embeds, and at least one of text, files or embeds. Failures read
// like Bun's invalid(): "<path>: <reason> Correct the arguments
// and retry." with "Remove <keys>: unknown argument." for unknown
// keys.
func ParseMessagingPost(args map[string]any) (MessagingPostCall, error) {
	invalid := func(detail string) (MessagingPostCall, error) {
		return MessagingPostCall{}, fmt.Errorf("%s Correct the arguments and retry.", detail)
	}
	for key := range args {
		switch key {
		case "connection", "place", "replyTo", "text", "files", "embeds":
		default:
			return invalid(fmt.Sprintf("Remove %s: unknown argument", key))
		}
	}
	var call MessagingPostCall
	connection, err := messagingPostIdentifier(args, "connection", true)
	if err != nil {
		return invalid(err.Error())
	}
	call.Connection = connection
	place, err := messagingPostIdentifier(args, "place", true)
	if err != nil {
		return invalid(err.Error())
	}
	call.Place = place
	if raw, ok := args["replyTo"]; ok {
		replyTo, err := messagingPostIdentifierValue(raw, "replyTo")
		if err != nil {
			return invalid(err.Error())
		}
		call.ReplyTo = replyTo
	}
	if raw, ok := args["text"]; ok {
		text, isString := raw.(string)
		if !isString {
			return invalid("text: must be a string")
		}
		text = strings.TrimSpace(text)
		if text == "" {
			return invalid("text: must not be empty")
		}
		if utf16Len(text) > messagingPostTextLimit {
			return invalid(fmt.Sprintf("text: too long (at most %d characters)", messagingPostTextLimit))
		}
		call.Text = text
	}
	if raw, ok := args["files"]; ok {
		items, isArray := raw.([]any)
		if !isArray {
			return invalid("files: must be an array")
		}
		if len(items) > 10 {
			return invalid("files: at most 10 files")
		}
		for i, item := range items {
			path, isString := item.(string)
			if !isString {
				return invalid(fmt.Sprintf("files.%d: must be a string", i))
			}
			if utf16Len(path) > messagingPostPathLimit {
				return invalid(fmt.Sprintf("files.%d: too long (at most %d characters)", i, messagingPostPathLimit))
			}
			call.Files = append(call.Files, path)
		}
	}
	if raw, ok := args["embeds"]; ok {
		items, isArray := raw.([]any)
		if !isArray {
			return invalid("embeds: must be an array")
		}
		encoded := make([]json.RawMessage, 0, len(items))
		for i, item := range items {
			bytes, err := json.Marshal(item)
			if err != nil {
				return invalid(fmt.Sprintf("embeds.%d: must be an object", i))
			}
			encoded = append(encoded, bytes)
		}
		embeds, err := validateDiscordEmbeds(encoded)
		if err != nil {
			return invalid(err.Error())
		}
		call.Embeds = embeds
	}
	if call.Text == "" && len(call.Files) == 0 && len(call.Embeds) == 0 {
		return invalid("Give text, files, embeds, or more than one.")
	}
	return call, nil
}

// messagingPostIdentifier reads a required or optional identifier
// argument (Bun z.string().min(1).max(128)): a non-empty string,
// at most 128 UTF-16 units.
func messagingPostIdentifier(args map[string]any, key string, required bool) (string, error) {
	raw, ok := args[key]
	if !ok {
		if required {
			return "", fmt.Errorf("%s: required", key)
		}
		return "", nil
	}
	return messagingPostIdentifierValue(raw, key)
}

func messagingPostIdentifierValue(raw any, key string) (string, error) {
	value, isString := raw.(string)
	if !isString {
		return "", fmt.Errorf("%s: must be a string", key)
	}
	if value == "" {
		return "", fmt.Errorf("%s: must not be empty", key)
	}
	if utf16Len(value) > messagingPostIdentifierLimit {
		return "", fmt.Errorf("%s: too long (at most %d characters)", key, messagingPostIdentifierLimit)
	}
	return value, nil
}
