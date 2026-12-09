package connectors

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
)

// Slack display names (Bun SlackAdapter.authorName + mentionNames,
// slack-driver.ts and messaging-mentions.ts, fork pin e65d5921e7):
// users.info resolves a user id to its display name, cached in
// memory for the adapter lifetime — no TTL. The candidates, in
// order, are profile.display_name, profile.real_name,
// user.real_name and user.name; the first non-empty trimmed one
// wins, else the id itself. A temporary failure is not cached (the
// next lookup retries); any other answer is cached, including the
// id fallback of a permanent failure. Mentioned users resolve the
// same way, at most 20, within a 1.5s deadline (Bun NAME_LOOKUPS /
// NAME_DEADLINE_MS), and @id becomes @name in the text only when
// the name differs from the id.

// slackReceiveNameTimeout bounds the author-name lookup of one
// inbound message (Bun RECEIVE_NAME_DEADLINE_MS in
// messaging-service.ts): a slow lookup leaves the turn with the
// id instead of stalling it.
const slackReceiveNameTimeout = 5 * time.Second

// slackMentionNameTimeout bounds one mention-name resolution (Bun
// NAME_DEADLINE_MS in messaging-mentions.ts).
const slackMentionNameTimeout = 1500 * time.Millisecond

// slackMentionNameLimit caps the distinct mentioned users resolved
// for one message (Bun NAME_LOOKUPS).
const slackMentionNameLimit = 20

// slackTemporaryLookupErrors is the Bun TEMPORARY_SLACK_ERRORS set
// (slack-driver.ts): a users.info failure with one of these codes
// is retried on the next lookup instead of cached.
var slackTemporaryLookupErrors = map[string]struct{}{
	"ratelimited":         {},
	"internal_error":      {},
	"fatal_error":         {},
	"service_unavailable": {},
	"request_timeout":     {},
}

// slackUserName returns the display name of a Slack user in a
// workspace (Bun authorName): the cached name, or a users.info
// lookup. It never fails: without an API, a token, or a usable
// answer, the id stands in.
func (r *Registry) slackUserName(ctx context.Context, workspaceID, userID string) string {
	key := workspaceID + "\x00" + userID
	r.mu.Lock()
	if name, ok := r.slackUserNames[key]; ok {
		r.mu.Unlock()
		return name
	}
	api := r.SlackAPI
	token := r.tokens[PlatformSlack][workspaceID]
	r.mu.Unlock()
	if api == nil || token == "" {
		return userID
	}
	resp, err := api.Call(ctx, token, "users.info", map[string]any{"user": userID})
	if err != nil {
		// A temporary failure is not cached (Bun
		// isTemporaryLookupFailure deletes the entry, so the
		// next lookup retries); a permanent one caches the
		// id, like Bun's fallback completing the Deferred.
		if !slackTemporaryLookupError(err) {
			r.mu.Lock()
			if r.slackUserNames == nil {
				r.slackUserNames = map[string]string{}
			}
			r.slackUserNames[key] = userID
			r.mu.Unlock()
		}
		return userID
	}
	name := slackUserNameFromInfo(resp, userID)
	r.mu.Lock()
	if r.slackUserNames == nil {
		r.slackUserNames = map[string]string{}
	}
	r.slackUserNames[key] = name
	r.mu.Unlock()
	return name
}

// slackUserNameFromInfo extracts the display name from a users.info
// envelope (Bun authorName candidates, in order):
// profile.display_name, profile.real_name, user.real_name,
// user.name. The first non-empty trimmed candidate wins; with
// none, the id stands in.
func slackUserNameFromInfo(resp map[string]any, userID string) string {
	user, _ := resp["user"].(map[string]any)
	profile, _ := user["profile"].(map[string]any)
	for _, candidate := range []string{
		dynStrOr(profile["display_name"]),
		dynStrOr(profile["real_name"]),
		dynStrOr(user["real_name"]),
		dynStrOr(user["name"]),
	} {
		if candidate = strings.TrimSpace(candidate); candidate != "" {
			return candidate
		}
	}
	return userID
}

// dynStrOr is dynStr without the ok: "" when the value is not a
// string.
func dynStrOr(value any) string {
	s, _ := dynStr(value)
	return s
}

// slackTemporaryLookupError reports whether a users.info failure is
// temporary (Bun isTemporaryLookupFailure in slack-driver.ts): a
// non-API error counts as temporary; a SlackAPIError is temporary
// when its code starts with "http_" or is in the temporary set.
// Anything else (e.g. user_not_found) is permanent.
func slackTemporaryLookupError(err error) bool {
	var apiErr *SlackAPIError
	if !errors.As(err, &apiErr) {
		return true
	}
	if strings.HasPrefix(apiErr.Code, "http_") {
		return true
	}
	_, ok := slackTemporaryLookupErrors[apiErr.Code]
	return ok
}

// slackMentionNames resolves the display names of the mentioned
// users (Bun mentionNames): at most 20 distinct ids, within a 1.5s
// deadline; entries whose name equals the id are dropped, so the
// caller only rewrites mentions it knows a name for. Lookups run
// one after another in Go (Bun resolves with concurrency 4) — the
// deadline bounds the total wait either way.
func (r *Registry) slackMentionNames(ctx context.Context, workspaceID string, ids []string) map[string]string {
	deadline, cancel := context.WithTimeout(ctx, slackMentionNameTimeout)
	defer cancel()
	names := map[string]string{}
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] || len(names) >= slackMentionNameLimit {
			continue
		}
		seen[id] = true
		if deadline.Err() != nil {
			break
		}
		if name := r.slackUserName(deadline, workspaceID, id); name != "" && name != id {
			names[id] = name
		}
	}
	return names
}

// slackMentionNamePattern matches a plain-text @id mention (Bun
// withMentionNames: /@([A-Za-z0-9]+)/g over the plain text).
var slackMentionNamePattern = regexp.MustCompile(`@([A-Za-z0-9]+)`)

// slackWithMentionNames rewrites @id as @name in plain text (Bun
// withMentionNames): only ids with a resolved name change, and
// the name keeps its @.
func slackWithMentionNames(text string, names map[string]string) string {
	if len(names) == 0 {
		return text
	}
	return slackMentionNamePattern.ReplaceAllStringFunc(text, func(m string) string {
		id := slackMentionNamePattern.FindStringSubmatch(m)[1]
		if name, ok := names[id]; ok {
			return "@" + name
		}
		return m
	})
}

// slackPlainMentionIDs lists the distinct user ids mentioned in
// plain text (@id), in order.
func slackPlainMentionIDs(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range slackMentionNamePattern.FindAllStringSubmatch(text, -1) {
		if m[1] == "" || seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		out = append(out, m[1])
	}
	return out
}
