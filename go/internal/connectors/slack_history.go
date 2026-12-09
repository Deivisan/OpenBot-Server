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
// The entries feed the Bun earlier-messages block. The author name
// is the user id: Bun resolves display names via users.info, the
// Go host does not (the turn already uses the id as the Slack
// author name).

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
			text: strings.Join(parts, "\n"), sentAt: turnContextTimeFloat(tsNum),
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		left, _ := strconv.ParseFloat(entries[i].id, 64)
		right, _ := strconv.ParseFloat(entries[j].id, 64)
		return left < right
	})
	return entries, nil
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
