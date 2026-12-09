package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

// Discord driver (Bun src/backend/messaging/discord/discord-driver.ts,
// fork pin e65d5921e7): one Discord guild's send surface over the
// relay's DiscordCall. Every call is a JSON DiscordApiRequest
// (packages/contracts/src/signal-protocol/discord-api.ts) with the
// op, guildId and channelId; the relay answers the created message
// id, or an error body `{error: {code, retryAfterMs?}}`.
//
// Discord renders markdown natively, so the driver posts the reply
// markdown as-is — no mrkdwn/HTML render, unlike Slack/Telegram.
// Chunking is Bun's chunkMarkdown at CHUNK_CHARACTERS =
// DISCORD_MESSAGE_TEXT_LIMIT - 40 = 1_960 UTF-16 units, reused from
// the Telegram fence-aware chunker; a single message clips at 2_000
// units with "…" (Bun clip).

// discordChunkLimit is the per-chunk size for a Discord answer
// (Bun CHUNK_CHARACTERS = 2_000 - 40).
const discordChunkLimit = 1960

// discordMessageTextLimit is the Discord message cap (Bun
// DISCORD_MESSAGE_TEXT_LIMIT); a longer single message clips with
// "…" instead of erroring.
const discordMessageTextLimit = 2000

// discordRateLimitRetries is how many times a rate-limited call is
// retried (Bun DiscordAdapter.#call: up to 3 retries).
const discordRateLimitRetries = 3

// discordReactions map the transport's reaction names to the emoji
// the Bun driver posts (Bun REACTION_*).
var discordReactions = map[string]string{
	"received": "👀",
	"done":     "✅",
	"failed":   "❌",
	"stopped":  "⏹️",
}

// discordAPICall is the relay call seam: the request is one JSON
// DiscordApiRequest, the answer is the relay's raw body. It is the
// Registry.DiscordCall shape so the daemon wires it straight
// through.
type discordAPICall func(ctx context.Context, request json.RawMessage) (json.RawMessage, error)

// discordButton is one button on a Discord message (Bun
// DiscordButton): the action is the host-side kind, the token is
// the registry token, the style is the Discord button style.
type discordButton struct {
	action string // "accept" | "decline" | "stop"
	token  string
	label  string
	style  string // "primary" | "danger" | "secondary"
}

// discordButtonStyle maps the host button style to the Discord
// button style number (Bun: primary 1, secondary 2, danger 4).
// A stop button carries no style in Bun and lands on secondary.
func discordButtonStyle(style string) int {
	switch style {
	case "primary":
		return 1
	case "danger":
		return 4
	default:
		return 2
	}
}

// DiscordDriver is one guild's send surface (Bun DiscordAdapter).
type DiscordDriver struct {
	guildID   string
	guildName string
	appID     string
	callAPI   discordAPICall
	logf      func(format string, args ...any)
	sleep     func(ctx context.Context, d time.Duration) error
}

// NewDiscordDriver builds the driver for one guild. A nil sleep
// waits with telegramSleepDefault, like the other transports.
func NewDiscordDriver(guildID, guildName, appID string, call discordAPICall, logf func(format string, args ...any)) *DiscordDriver {
	return &DiscordDriver{guildID: guildID, guildName: guildName, appID: appID, callAPI: call, logf: logf, sleep: telegramSleepDefault}
}

// Platform reports the driver platform for the registry.
func (d *DiscordDriver) Platform() Platform { return PlatformDiscord }

// Connection returns the driver as a MessagingConnection (Bun
// DiscordAdapter#identify: botUserId is the app id). A driver
// without a known app id reports no bot user id.
func (d *DiscordDriver) Connection() MessagingConnection {
	conn := MessagingConnection{
		WorkspaceID:   d.guildID,
		Platform:      PlatformDiscord,
		Enabled:       true,
		State:         "connected",
		WorkspaceName: d.guildName,
		MissingScopes: []string{},
		Credentials:   "grant",
	}
	if d.appID != "" {
		conn.BotUserID = &d.appID
	}
	return conn
}

// Send delivers an outgoing message (registry Driver interface):
// To is the channel id, ReplyTo the thread root message id, Text
// markdown.
func (d *DiscordDriver) Send(ctx context.Context, msg OutgoingMessage) (string, error) {
	return d.Post(ctx, msg.To, msg.ReplyTo, msg.Text)
}

// call sends one DiscordApiRequest, retrying a rate-limited refusal
// up to 3 times (Bun DiscordAdapter.#call): the wait is
// retryAfterMs, at least 1_000 ms and at most 60_000 ms, and a wait
// over 5_000 ms is logged. The error type comes from
// ingress.DiscordCall, which decodes the relay error body.
func (d *DiscordDriver) call(ctx context.Context, request map[string]any) (json.RawMessage, error) {
	if d.callAPI == nil {
		return nil, fmt.Errorf("discord: no Discord call wired for guild %s", d.guildID)
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for attempt := 0; attempt <= discordRateLimitRetries; attempt++ {
		res, err := d.callAPI(ctx, raw)
		if err == nil {
			return res, nil
		}
		lastErr = err
		var apiErr *ingress.DiscordAPIError
		if !errors.As(err, &apiErr) || apiErr.Code != "rate_limited" || attempt == discordRateLimitRetries {
			return nil, err
		}
		wait := time.Duration(min(max(apiErr.RetryAfterMs, 1000), 60000)) * time.Millisecond
		if wait > 5*time.Second && d.logf != nil {
			d.logf("discord: rate limited, waiting %s before retry", wait)
		}
		if err := d.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

// discordButtons renders the buttons of a message (Bun
// DiscordAdapter#buttons): one action row, each button carrying the
// custom id `openbot:<action>:<token>`. An empty list sends no
// components at all, which clears the buttons on an edit (an
// action row with zero buttons is rejected by Discord).
func discordButtons(buttons []discordButton) []any {
	if len(buttons) == 0 {
		return []any{}
	}
	elements := make([]any, 0, len(buttons))
	for _, b := range buttons {
		elements = append(elements, map[string]any{
			"type":      2,
			"style":     discordButtonStyle(b.style),
			"label":     b.label,
			"custom_id": discordCustomID(b.action, b.token),
		})
	}
	return []any{map[string]any{"type": 1, "components": elements}}
}

// discordClip clips one message to the Discord text limit (Bun
// clip): over 2_000 UTF-16 units it cuts to 1_999 and appends "…".
func discordClip(text string) string {
	if utf16Len(text) > discordMessageTextLimit {
		return truncateUTF16(text, discordMessageTextLimit-1) + "…"
	}
	return text
}

// Post sends a message (Bun DiscordAdapter.post): createMessage
// with the markdown content, the reply target, and no buttons. It
// returns the created message id.
func (d *DiscordDriver) Post(ctx context.Context, channelID, replyTo, markdown string) (string, error) {
	res, err := d.call(ctx, map[string]any{
		"op":        "createMessage",
		"guildId":   d.guildID,
		"channelId": channelID,
		"content":   discordClip(markdown),
		"replyTo":   nullableString(replyTo),
		"buttons":   []any{},
	})
	if err != nil {
		return "", err
	}
	id, _ := discordResponseID(res)
	if id == "" {
		return "", errors.New("discord: createMessage returned no message id")
	}
	return id, nil
}

// PostButtons sends a message with buttons (Bun post with
// MessageBody.buttons): the markdown content plus the action row.
func (d *DiscordDriver) PostButtons(ctx context.Context, channelID, replyTo, markdown string, buttons []discordButton) (string, error) {
	res, err := d.call(ctx, map[string]any{
		"op":        "createMessage",
		"guildId":   d.guildID,
		"channelId": channelID,
		"content":   discordClip(markdown),
		"replyTo":   nullableString(replyTo),
		"buttons":   discordButtons(buttons),
	})
	if err != nil {
		return "", err
	}
	id, _ := discordResponseID(res)
	if id == "" {
		return "", errors.New("discord: createMessage returned no message id")
	}
	return id, nil
}

// Edit replaces a message's text (Bun DiscordAdapter.edit):
// editMessage with the content and no buttons.
func (d *DiscordDriver) Edit(ctx context.Context, channelID, messageID, markdown string) error {
	return d.editContent(ctx, channelID, messageID, markdown, nil)
}

// EditButtons replaces a message's text and buttons (Bun edit with
// MessageBody.buttons): a nil list clears the buttons.
func (d *DiscordDriver) EditButtons(ctx context.Context, channelID, messageID, markdown string, buttons []discordButton) error {
	return d.editContent(ctx, channelID, messageID, markdown, buttons)
}

func (d *DiscordDriver) editContent(ctx context.Context, channelID, messageID, markdown string, buttons []discordButton) error {
	_, err := d.call(ctx, map[string]any{
		"op":        "editMessage",
		"guildId":   d.guildID,
		"channelId": channelID,
		"messageId": messageID,
		"content":   discordClip(markdown),
		"buttons":   discordButtons(buttons),
	})
	return err
}

// Remove deletes a message (Bun DiscordAdapter.remove).
func (d *DiscordDriver) Remove(ctx context.Context, channelID, messageID string) error {
	_, err := d.call(ctx, map[string]any{
		"op":        "deleteMessage",
		"guildId":   d.guildID,
		"channelId": channelID,
		"messageId": messageID,
	})
	return err
}

// React adds or removes a status reaction (Bun DiscordAdapter.react)
// with the mapped emoji.
func (d *DiscordDriver) React(ctx context.Context, channelID, messageID, reaction string, on bool) error {
	emoji, ok := discordReactions[reaction]
	if !ok {
		return fmt.Errorf("discord: unknown reaction %q", reaction)
	}
	_, err := d.call(ctx, map[string]any{
		"op":        "react",
		"guildId":   d.guildID,
		"channelId": channelID,
		"messageId": messageID,
		"emoji":     emoji,
		"on":        on,
	})
	return err
}

// PostPrivate answers an interaction with a message only the
// tapping user sees (Bun DiscordAdapter.postPrivate): the
// interactionReply op, only when the interaction id is present.
func (d *DiscordDriver) PostPrivate(ctx context.Context, interactionID, text string) error {
	if interactionID == "" {
		return nil
	}
	_, err := d.call(ctx, map[string]any{
		"op":            "interactionReply",
		"guildId":       d.guildID,
		"interactionId": interactionID,
		"content":       discordClip(text),
	})
	return err
}

// PostAnswer posts a turn answer (Bun DiscordAdapter.postAnswer):
// the markdown is chunked at 1_960 units. When replaceMessageID
// names a working status post, the first chunk edits it (buttons
// cleared); a failed edit deletes the status and posts the first
// chunk fresh, like Bun. The remaining chunks post fresh, replying
// to the thread root. It returns the first chunk's message id.
func (d *DiscordDriver) PostAnswer(ctx context.Context, channelID, replyTo, markdown, replaceMessageID string) (string, error) {
	chunks := telegramChunks(markdown, discordChunkLimit)
	if len(chunks) == 0 {
		return "", fmt.Errorf("discord: empty answer")
	}
	first := chunks[0]
	var firstID string
	if replaceMessageID != "" {
		if err := d.editContent(ctx, channelID, replaceMessageID, first, nil); err != nil {
			// The status post is gone or uneditable: drop it
			// and post the first chunk fresh (Bun postAnswer).
			_ = d.Remove(ctx, channelID, replaceMessageID)
			id, err := d.Post(ctx, channelID, replyTo, first)
			if err != nil {
				return "", err
			}
			firstID = id
		} else {
			firstID = replaceMessageID
		}
	} else {
		id, err := d.Post(ctx, channelID, replyTo, first)
		if err != nil {
			return "", err
		}
		firstID = id
	}
	for _, chunk := range chunks[1:] {
		if _, err := d.Post(ctx, channelID, replyTo, chunk); err != nil {
			return firstID, err
		}
	}
	return firstID, nil
}

// discordResponseID reads the created message id out of a relay
// answer (`{message: {id}}` or a bare `{id}`).
func discordResponseID(res json.RawMessage) (string, bool) {
	var body map[string]any
	if err := json.Unmarshal(res, &body); err != nil {
		return "", false
	}
	if message, ok := dynMap(body["message"]); ok {
		if id, ok := dynStr(message["id"]); ok && id != "" {
			return id, true
		}
	}
	if id, ok := dynStr(body["id"]); ok && id != "" {
		return id, true
	}
	return "", false
}

// nullableString renders an empty string as a JSON null (Bun
// replyTo: string | null).
func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
