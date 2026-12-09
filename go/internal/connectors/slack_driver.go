package connectors

import (
	"context"
	"errors"
	"fmt"
)

// Slack live driver (Bun src/backend/messaging/slack/slack-driver.ts,
// fork pin e65d5921e7).
//
// The driver posts through the Slack Web API directly (chat.postMessage
// and friends, Bearer bot token — Bun SlackAdapter with SlackWebApi at
// the default origin https://slack.com; the relay only carries the
// inbound Events API deliveries, never the outbound calls). Answers
// are markdown rendered to mrkdwn (slackMrkdwn, user mentions as real
// pings) and chunked at 3_900 characters (slackChunks, fence-aware,
// Bun slackChunks). The first chunk may edit a working status post
// (Bun postAnswer with replaceMessageId); a failed edit deletes the
// status and posts fresh.
//
// Reactions mark the states (Bun REACTIONS): received "eyes", done
// "white_check_mark", failed "x", stopped "black_square_for_stop".
// already_reacted / no_reaction are swallowed, like Bun.

// slackAPICall is one Slack Web API call: the method plus the form
// params, answering the decoded envelope. It is the driver's seam:
// production binds it to SlackWebAPI.Call with the workspace bot
// token; tests inject a fake. The token never travels through the
// seam's error values.
type slackAPICall func(ctx context.Context, method string, params map[string]any) (map[string]any, error)

// slackReactions maps the Bun status reactions to their Slack names.
var slackReactions = map[string]string{
	"received": "eyes",
	"done":     "white_check_mark",
	"failed":   "x",
	"stopped":  "black_square_for_stop",
}

// slackButton is one button on a Slack card (Bun MessageBody buttons):
// the action names the registry it resolves against, the label is
// the button text, and the token travels in the action value.
type slackButton struct {
	action string // "accept" | "decline" | "stop"
	label  string
	token  string
	style  string // "" | "primary" | "danger"
}

// SlackDriver posts to one Slack workspace.
type SlackDriver struct {
	workspaceID   string
	workspaceName string
	botUserID     string
	botID         string
	appID         string
	missingScopes []string // learned by identify; Connection reports them
	call          slackAPICall
	// uploadBytes POSTs file bytes to a Slack external upload
	// URL (SlackWebAPI.UploadBytes when the API is wired); nil
	// means no Slack Web API and answer files are skipped.
	uploadBytes func(ctx context.Context, url string, bytes []byte, mimeType string) error
	// nameOf resolves a Slack user id to its display name
	// (Registry.slackUserName when the API is wired); nil means
	// the id stands in.
	nameOf func(ctx context.Context, userID string) string
	logf   func(format string, args ...any)
}

// NewSlackDriver builds the driver for a workspace. A nil call means
// no Slack Web API is wired: every post fails honestly.
func NewSlackDriver(workspaceID, workspaceName, botUserID, botID, appID string, call slackAPICall, logf func(format string, args ...any)) *SlackDriver {
	return &SlackDriver{workspaceID: workspaceID, workspaceName: workspaceName, botUserID: botUserID, botID: botID, appID: appID, call: call, logf: logf}
}

// Platform reports the driver platform for the registry.
func (d *SlackDriver) Platform() Platform { return PlatformSlack }

// Connection returns the driver's connection shape for the overview.
// The missing scopes ride with the driver: RegisterDriver replaces
// the registry connection with this shape, so a driver built without
// them would silently drop what identify learned.
func (d *SlackDriver) Connection() MessagingConnection {
	missing := d.missingScopes
	if missing == nil {
		missing = []string{}
	}
	return MessagingConnection{
		WorkspaceID:   d.workspaceID,
		Platform:      PlatformSlack,
		Enabled:       true,
		State:         "connected",
		WorkspaceName: d.workspaceName,
		BotUserID:     &d.botUserID,
		MissingScopes: missing,
		Credentials:   "bot",
	}
}

// Send delivers an outgoing message (registry Driver interface):
// To is the channel id, ReplyTo the thread ts, Text markdown.
func (d *SlackDriver) Send(ctx context.Context, msg OutgoingMessage) (string, error) {
	return d.Post(ctx, msg.To, msg.ReplyTo, msg.Text)
}

// Post sends one mrkdwn message to a channel (Bun SlackAdapter.post):
// chat.postMessage with the thread ts, link unfurls off. The text is
// markdown, rendered to mrkdwn here. It returns the message ts.
func (d *SlackDriver) Post(ctx context.Context, channelID, threadTS, markdown string) (string, error) {
	return d.postText(ctx, channelID, threadTS, slackMrkdwn(markdown, false))
}

// postText sends already-rendered mrkdwn.
func (d *SlackDriver) postText(ctx context.Context, channelID, threadTS, text string) (string, error) {
	if d.call == nil {
		return "", fmt.Errorf("slack: no Slack Web API wired for workspace %s", d.workspaceID)
	}
	params := map[string]any{
		"channel":      channelID,
		"text":         text,
		"unfurl_links": false,
		"unfurl_media": false,
	}
	if threadTS != "" {
		params["thread_ts"] = threadTS
	}
	resp, err := d.call(ctx, "chat.postMessage", params)
	if err != nil {
		return "", err
	}
	ts, _ := resp["ts"].(string)
	if ts == "" {
		return "", &SlackAPIError{Method: "chat.postMessage", Code: "no_ts"}
	}
	return ts, nil
}

// slackBlocks builds the Block Kit body for a message with buttons
// (Bun SlackAdapter.#content): a section with the mrkdwn text plus
// an actions block; without buttons the blocks are empty.
func slackBlocks(text string, buttons []slackButton) []any {
	if len(buttons) == 0 {
		return []any{}
	}
	elements := make([]any, 0, len(buttons))
	for _, b := range buttons {
		element := map[string]any{
			"type":      "button",
			"action_id": slackActionIDs[b.action],
			"text":      map[string]any{"type": "plain_text", "text": b.label},
			"value":     b.token,
		}
		if b.style != "" {
			element["style"] = b.style
		}
		elements = append(elements, element)
	}
	return []any{
		map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": text}},
		map[string]any{"type": "actions", "elements": elements},
	}
}

// PostButtons sends a message with buttons (Bun post with
// MessageBody.buttons): the text is markdown rendered to mrkdwn,
// the buttons carry the registry tokens in their values.
func (d *SlackDriver) PostButtons(ctx context.Context, channelID, threadTS, markdown string, buttons []slackButton) (string, error) {
	if d.call == nil {
		return "", fmt.Errorf("slack: no Slack Web API wired for workspace %s", d.workspaceID)
	}
	text := slackMrkdwn(markdown, false)
	params := map[string]any{
		"channel":      channelID,
		"text":         text,
		"blocks":       slackBlocks(text, buttons),
		"unfurl_links": false,
		"unfurl_media": false,
	}
	if threadTS != "" {
		params["thread_ts"] = threadTS
	}
	resp, err := d.call(ctx, "chat.postMessage", params)
	if err != nil {
		return "", err
	}
	ts, _ := resp["ts"].(string)
	if ts == "" {
		return "", &SlackAPIError{Method: "chat.postMessage", Code: "no_ts"}
	}
	return ts, nil
}

// Edit replaces a message's text (Bun SlackAdapter.edit): chat.update
// with the rendered text and empty blocks.
func (d *SlackDriver) Edit(ctx context.Context, channelID, ts, markdown string) error {
	return d.editContent(ctx, channelID, ts, slackMrkdwn(markdown, false), nil)
}

// EditButtons replaces a message's text and buttons (Bun edit with
// MessageBody.buttons): chat.update with the rendered text and the
// blocks; a nil buttons list clears the buttons.
func (d *SlackDriver) EditButtons(ctx context.Context, channelID, ts, markdown string, buttons []slackButton) error {
	return d.editContent(ctx, channelID, ts, slackMrkdwn(markdown, false), buttons)
}

func (d *SlackDriver) editContent(ctx context.Context, channelID, ts, text string, buttons []slackButton) error {
	if d.call == nil {
		return fmt.Errorf("slack: no Slack Web API wired for workspace %s", d.workspaceID)
	}
	params := map[string]any{
		"channel": channelID,
		"ts":      ts,
		"text":    text,
		"blocks":  slackBlocks(text, buttons),
	}
	_, err := d.call(ctx, "chat.update", params)
	return err
}

// Remove deletes a message (Bun SlackAdapter.remove).
func (d *SlackDriver) Remove(ctx context.Context, channelID, ts string) error {
	if d.call == nil {
		return fmt.Errorf("slack: no Slack Web API wired for workspace %s", d.workspaceID)
	}
	_, err := d.call(ctx, "chat.delete", map[string]any{"channel": channelID, "ts": ts})
	return err
}

// PostPrivate sends an ephemeral message visible only to one user
// (Bun SlackAdapter.postPrivate): chat.postEphemeral with the
// status text, used for the wrong-user note on a button tap.
func (d *SlackDriver) PostPrivate(ctx context.Context, channelID, threadTS, userID, text string) error {
	if d.call == nil {
		return fmt.Errorf("slack: no Slack Web API wired for workspace %s", d.workspaceID)
	}
	params := map[string]any{
		"channel": channelID,
		"user":    userID,
		"text":    slackMrkdwn(text, false),
	}
	if threadTS != "" {
		params["thread_ts"] = threadTS
	}
	_, err := d.call(ctx, "chat.postEphemeral", params)
	return err
}

// React adds or removes a status reaction (Bun SlackAdapter.react):
// reactions.add/remove with the mapped emoji name; already_reacted
// and no_reaction are swallowed.
func (d *SlackDriver) React(ctx context.Context, channelID, ts, reaction string, on bool) error {
	if d.call == nil {
		return fmt.Errorf("slack: no Slack Web API wired for workspace %s", d.workspaceID)
	}
	name, ok := slackReactions[reaction]
	if !ok {
		return fmt.Errorf("slack: unknown reaction %q", reaction)
	}
	method := "reactions.add"
	if !on {
		method = "reactions.remove"
	}
	_, err := d.call(ctx, method, map[string]any{"channel": channelID, "timestamp": ts, "name": name})
	if err != nil {
		var apiErr *SlackAPIError
		if errors.As(err, &apiErr) && (apiErr.Code == "already_reacted" || apiErr.Code == "no_reaction") {
			return nil
		}
		return err
	}
	return nil
}

// PostAnswer posts a turn answer (Bun SlackAdapter.postAnswer): the
// markdown is rendered to mrkdwn with real user pings and chunked at
// 3_900 characters. When replaceTS names a working status post, the
// first chunk edits it (chat.update, blocks cleared); a failed edit
// deletes the status and posts the first chunk fresh, like Bun.
// The remaining chunks post fresh. It returns the first chunk's ts.
func (d *SlackDriver) PostAnswer(ctx context.Context, channelID, threadTS, markdown, replaceTS string) (string, error) {
	chunks := slackChunks(slackMrkdwn(markdown, true))
	if len(chunks) == 0 {
		return "", fmt.Errorf("slack: empty answer")
	}
	first := chunks[0]
	var firstID string
	if replaceTS != "" {
		err := d.editContent(ctx, channelID, replaceTS, first, nil)
		if err != nil {
			// The status post is gone or uneditable: drop it
			// and post the first chunk fresh (Bun postAnswer).
			_ = d.Remove(ctx, channelID, replaceTS)
			id, err := d.postText(ctx, channelID, threadTS, first)
			if err != nil {
				return "", err
			}
			firstID = id
		} else {
			firstID = replaceTS
		}
	} else {
		id, err := d.postText(ctx, channelID, threadTS, first)
		if err != nil {
			return "", err
		}
		firstID = id
	}
	for _, chunk := range chunks[1:] {
		if _, err := d.postText(ctx, channelID, threadTS, chunk); err != nil {
			return firstID, err
		}
	}
	return firstID, nil
}
