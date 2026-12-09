package connectors

import (
	"context"
	"strings"
)

// Slack place names (Bun SlackAdapter.placeName, slack-driver.ts,
// fork pin e65d5921e7): conversations.info resolves a channel id to
// its name, cached in memory for the adapter lifetime — no TTL. The
// name carries the Bun "#" prefix ("#general"); with no usable name
// the channel id stands in. A temporary failure is not cached (the
// next lookup retries); any other answer is cached, including the
// id fallback of a permanent failure. placeName is only resolved
// for channels: in a DM the link title is the author name (Bun
// #receive passes null for direct messages, and #promptContext uses
// the literal "direct message"), so no lookup runs there.
//
// The Go turn text carries no place header yet (the full Bun prompt
// header is not built); the place reaches the turn through the link
// title, the same surface the author name uses. One deviation from
// Bun: on a failed lookup the title falls back to the workspace
// name, as before — Bun would title the link with the channel id
// (its placeName fallback).

// slackPlaceName returns the display name of a Slack channel in a
// workspace (Bun placeName): the cached name, or a
// conversations.info lookup. It never fails: without an API, a
// token, or a usable answer, the channel id stands in.
func (r *Registry) slackPlaceName(ctx context.Context, workspaceID, channelID string) string {
	key := workspaceID + "\x00" + channelID
	r.mu.Lock()
	if name, ok := r.slackPlaceNames[key]; ok {
		r.mu.Unlock()
		return name
	}
	api := r.SlackAPI
	token := r.tokens[PlatformSlack][workspaceID]
	r.mu.Unlock()
	if api == nil || token == "" {
		return channelID
	}
	resp, err := api.Call(ctx, token, "conversations.info", map[string]any{"channel": channelID})
	if err != nil {
		// A temporary failure is not cached (Bun
		// isTemporaryLookupFailure deletes the entry, so the
		// next lookup retries); a permanent one caches the
		// id, like Bun's fallback completing the Deferred.
		if !slackTemporaryLookupError(err) {
			r.mu.Lock()
			if r.slackPlaceNames == nil {
				r.slackPlaceNames = map[string]string{}
			}
			r.slackPlaceNames[key] = channelID
			r.mu.Unlock()
		}
		return channelID
	}
	name := slackPlaceNameFromInfo(resp, channelID)
	r.mu.Lock()
	if r.slackPlaceNames == nil {
		r.slackPlaceNames = map[string]string{}
	}
	r.slackPlaceNames[key] = name
	r.mu.Unlock()
	return name
}

// slackPlaceNameFromInfo extracts the channel name from a
// conversations.info envelope (Bun placeName): "#"+channel.name
// when it is a non-empty string; with none, the channel id stands
// in.
func slackPlaceNameFromInfo(resp map[string]any, channelID string) string {
	channel, _ := resp["channel"].(map[string]any)
	if name, ok := channel["name"].(string); ok {
		if name = strings.TrimSpace(name); name != "" {
			return "#" + name
		}
	}
	return channelID
}
