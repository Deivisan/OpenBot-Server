package connectors

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Slack history for the prompt context (Bun SlackAdapter.history,
// slack-driver.ts, fork pin e65d5921e7): conversations.replies on
// the thread, limit 100, keeping the messages before beforeId and
// after afterId, skipping the bot's own posts and bot messages.
// The entries feed the Bun earlier-messages block. The author
// names resolve through users.info (Bun #entries calls #author
// per message, and mentionNames for the @ids in the texts); a
// lookup that fails leaves the id, never the history.

// slackHistoryLimit is the Bun HISTORY_LIMIT for one history read.
const slackHistoryLimit = 100

// slackReceiveHistoryTimeout bounds one history lookup (Bun
// CONTEXT_TIMEOUT_MS = 5_000 in messaging-threads.ts): a slow
// lookup leaves the turn without context instead of stalling it.
const slackReceiveHistoryTimeout = 5 * time.Second

// History returns the earlier messages of a thread that the turn
// prompt may quote (Bun SlackAdapter.history), oldest first: the
// replies of threadKey before beforeId (and after afterId, when
// set). A lookup failure is an error: the caller logs it and runs
// the turn without context (Bun's catch yields []).
func (d *SlackDriver) History(ctx context.Context, channelID, threadKey, afterID, beforeID string) ([]turnContextMessage, error) {
	if d.call == nil {
		return nil, fmt.Errorf("slack: no Slack Web API wired for workspace %s", d.workspaceID)
	}
	before, err := strconv.ParseFloat(beforeID, 64)
	if err != nil {
		return nil, fmt.Errorf("slack: history before id %q is not a ts: %w", beforeID, err)
	}
	var after float64
	if afterID != "" {
		after, err = strconv.ParseFloat(afterID, 64)
		if err != nil {
			return nil, fmt.Errorf("slack: history after id %q is not a ts: %w", afterID, err)
		}
	}
	params := map[string]any{
		"channel": channelID, "ts": threadKey, "latest": beforeID,
		"inclusive": false, "limit": slackHistoryLimit,
	}
	if afterID != "" {
		params["oldest"] = afterID
	}
	resp, err := d.call(ctx, "conversations.replies", params)
	if err != nil {
		return nil, err
	}
	rawMessages, _ := resp["messages"].([]any)
	entries := make([]turnContextMessage, 0, len(rawMessages))
	for _, raw := range rawMessages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		ts, _ := message["ts"].(string)
		tsNum, err := strconv.ParseFloat(ts, 64)
		if err != nil {
			continue
		}
		user, _ := message["user"].(string)
		if user == "" || user == d.botUserID {
			continue
		}
		if _, isBot := message["bot_id"]; isBot {
			continue
		}
		if tsNum >= before || (afterID != "" && tsNum <= after) {
			continue
		}
		text, _ := message["text"].(string)
		plain := slackPlainText(text, d.botUserID, d.botID)
		var parts []string
		if plain != "" {
			parts = append(parts, plain)
		}
		if files := slackHistoryFileNames(message["files"]); files != "" {
			parts = append(parts, files)
		}
		entries = append(entries, turnContextMessage{
			id: ts, authorName: user,
			text: strings.Join(parts, "\n"), sentAt: turnContextTimeSlackTS(ts),
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		left, _ := strconv.ParseFloat(entries[i].id, 64)
		right, _ := strconv.ParseFloat(entries[j].id, 64)
		return left < right
	})
	d.resolveSlackEntryNames(ctx, entries)
	return entries, nil
}

// resolveSlackEntryNames resolves the author ids and the mentioned
// user ids of the entries to display names via users.info (Bun
// SlackAdapter.#entries: #author per message, mentionNames over the
// thread's texts). An author that is already a name (a bot post) is
// left alone; a lookup that fails leaves the id.
func (d *SlackDriver) resolveSlackEntryNames(ctx context.Context, entries []turnContextMessage) {
	if d.nameOf == nil || len(entries) == 0 {
		return
	}
	seen := map[string]bool{}
	var ids []string
	for i := range entries {
		if slackUserID.MatchString(entries[i].authorName) && !seen[entries[i].authorName] {
			seen[entries[i].authorName] = true
			ids = append(ids, entries[i].authorName)
		}
		for _, id := range slackPlainMentionIDs(entries[i].text) {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	names := map[string]string{}
	for _, id := range ids {
		if name := d.nameOf(ctx, id); name != "" && name != id {
			names[id] = name
		}
	}
	for i := range entries {
		if name, ok := names[entries[i].authorName]; ok {
			entries[i].authorName = name
		}
		entries[i].text = slackWithMentionNames(entries[i].text, names)
	}
}

// slackRecentSubtypes is the set of subtypes Bun keeps in a channel
// read (SlackAdapter.recent, slack-driver.ts): subtype undefined or
// one of these. Other subtypes (channel_join, message_changed, ...)
// are dropped.
var slackRecentSubtypes = map[string]bool{
	"file_share": true, "bot_message": true, "thread_broadcast": true, "me_message": true,
}

// Recent returns the newest messages of a channel (Bun
// SlackAdapter.recent with a null thread key, slack-driver.ts):
// conversations.history, keeping messages with a ts and (a user or
// a bot id) whose subtype is absent or one of file_share,
// bot_message, thread_broadcast, me_message. Bot posts stay, named
// "<name> (bot)" like Bun #author; the bot's own posts are
// "OpenBot". A thread reply count appends " (thread with N
// replies)". The entries are oldest first, newest `limit` kept. A
// lookup failure is an error.
func (d *SlackDriver) Recent(ctx context.Context, channelID string, limit int) ([]turnContextMessage, error) {
	if d.call == nil {
		return nil, fmt.Errorf("slack: no Slack Web API wired for workspace %s", d.workspaceID)
	}
	resp, err := d.call(ctx, "conversations.history", map[string]any{"channel": channelID, "limit": limit})
	if err != nil {
		return nil, err
	}
	rawMessages, _ := resp["messages"].([]any)
	entries := make([]turnContextMessage, 0, len(rawMessages))
	for _, raw := range rawMessages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		ts, _ := message["ts"].(string)
		if ts == "" {
			continue
		}
		if subtype, isString := message["subtype"].(string); isString && !slackRecentSubtypes[subtype] {
			continue
		}
		user, _ := message["user"].(string)
		_, isBot := message["bot_id"]
		if user == "" && !isBot {
			continue
		}
		text, _ := message["text"].(string)
		if replies, ok := message["reply_count"].(float64); ok && replies > 0 {
			text += fmt.Sprintf(" (thread with %d replies)", int(replies))
		}
		plain := slackPlainText(text, d.botUserID, d.botID)
		var parts []string
		if plain != "" {
			parts = append(parts, plain)
		}
		if files := slackHistoryFileNames(message["files"]); files != "" {
			parts = append(parts, files)
		}
		entries = append(entries, turnContextMessage{
			id:         ts,
			authorName: slackRecentAuthorName(message, d.botUserID, user),
			text:       strings.Join(parts, "\n"),
			sentAt:     turnContextTimeSlackTS(ts),
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		left, _ := strconv.ParseFloat(entries[i].id, 64)
		right, _ := strconv.ParseFloat(entries[j].id, 64)
		return left < right
	})
	if len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	d.resolveSlackEntryNames(ctx, entries)
	return entries, nil
}

// slackRecentAuthorName mirrors Bun SlackAdapter.#author
// (slack-driver.ts): the bot's own posts are "OpenBot"; a bot post
// (bot_id, or no user) is "<username | bot_profile.name | "a bot">
// (bot)"; anything else is the user id, resolved to a name by
// resolveSlackEntryNames.
func slackRecentAuthorName(message map[string]any, botUserID, user string) string {
	if user == botUserID {
		return "OpenBot"
	}
	if _, isBot := message["bot_id"]; isBot || user == "" {
		name := "a bot"
		if username, ok := message["username"].(string); ok && username != "" {
			name = username
		} else if profile, ok := message["bot_profile"].(map[string]any); ok {
			if profileName, ok := profile["name"].(string); ok && profileName != "" {
				name = profileName
			}
		}
		return name + " (bot)"
	}
	return user
}

// slackHistoryFileNames renders the attached file names of one
// history message (Bun attachedFilesText in slack-events.ts).
func slackHistoryFileNames(value any) string {
	list, ok := value.([]any)
	if !ok {
		return ""
	}
	var names []string
	for _, item := range list {
		file, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if name, _ := file["name"].(string); name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "(Attached files: " + strings.Join(names, ", ") + ")"
}
