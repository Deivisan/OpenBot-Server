package connectors

import (
	"context"
	"fmt"
)

// Slack identify (Bun SlackAdapter.identify in
// src/backend/messaging/slack/slack-driver.ts, fork pin
// e65d5921e7): the grant carries the bot token, the bot user id and
// the app id, but NOT the bot id (B...) — the host learns it at
// connection start from auth.test, then asks bots.info for the app
// id. The bot id is what lets a message address the bot without an
// app_mention (slackAddressesBotID); the app id is what the
// transport checks interactivity and event bodies against.
//
// Bun runs identify when a connection starts (#startConnection):
// on a transient failure it retries after 30s and reports
// "reconnecting" (IDENTIFY_RETRY_MS); an auth error reports
// "invalid_token" with no retry. The Go host mirrors that in
// slack_identify_retry.go: IdentifySlack is best-effort at the two
// moments a connection starts here — completeGrant and the daemon's
// post-Load IdentifySlackAll — and a failure arms the retry (or the
// terminal state) instead of only logging.

// SlackIdentity is the Bun ConnectionIdentity: what identify
// learned about one workspace.
type SlackIdentity struct {
	WorkspaceID   string
	WorkspaceName string
	BotUserID     string
	BotID         string
	AppID         string
	MissingScopes []string
}

// slackBotScopes is the Bun SLACK_BOT_SCOPES list
// (packages/contracts/src/slack-app.ts): the scopes a bot token is
// expected to carry; identify reports the missing ones.
var slackBotScopes = []string{
	"app_mentions:read",
	"channels:history",
	"channels:join",
	"channels:read",
	"chat:write",
	"files:read",
	"files:write",
	"groups:history",
	"groups:read",
	"im:history",
	"im:read",
	"im:write",
	"mpim:history",
	"reactions:write",
	"users:read",
}

// slackBotID returns the bot id (B...) identify learned for a
// workspace, "" when it was never learned.
func (r *Registry) slackBotID(workspaceID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.slackBotIDs[workspaceID]
}

// IdentifySlack learns one workspace's bot id and app id from Slack
// (Bun identify): auth.test gives team_id, user_id (bot user id)
// and bot_id, then bots.info gives bot.app_id. The learned ids
// overwrite the stored ones — Bun's #startConnection stores the
// identified workspaceName, botUserId and appId over the grant's —
// and the driver is re-registered so the new bot id reaches the
// parser. A missing or non-string team_id/user_id/bot_id is the Bun
// not_a_bot_token error. With no Slack API wired or no token for
// the workspace there is nothing to identify with.
func (r *Registry) IdentifySlack(ctx context.Context, workspaceID string) (SlackIdentity, error) {
	r.mu.Lock()
	api := r.SlackAPI
	token := r.tokens[PlatformSlack][workspaceID]
	r.mu.Unlock()
	if api == nil || token == "" {
		return SlackIdentity{}, fmt.Errorf("slack identify for workspace %s: no Slack API or token", workspaceID)
	}
	payload, scopes, err := api.AuthTest(ctx, token)
	if err != nil {
		return SlackIdentity{}, err
	}
	identity := SlackIdentity{WorkspaceID: workspaceID}
	var ok bool
	if identity.WorkspaceName, ok = payload["team"].(string); !ok {
		identity.WorkspaceName = ""
	}
	workspaceIDFromAuth, _ := payload["team_id"].(string)
	botUserID, _ := payload["user_id"].(string)
	botID, _ := payload["bot_id"].(string)
	if workspaceIDFromAuth == "" || botUserID == "" || botID == "" {
		return SlackIdentity{}, &SlackAPIError{Method: "auth.test", Code: "not_a_bot_token"}
	}
	// The record key stays the connection's workspace: Bun stores
	// the identified botUserId/appId on the record, never a new
	// workspace id from auth.test.
	identity.BotUserID = botUserID
	identity.BotID = botID
	bot, err := api.Call(ctx, token, "bots.info", map[string]any{"bot": botID})
	if err != nil {
		return SlackIdentity{}, err
	}
	if record, ok := bot["bot"].(map[string]any); ok {
		identity.AppID, _ = record["app_id"].(string)
	}
	granted := map[string]struct{}{}
	for _, scope := range scopes {
		granted[scope] = struct{}{}
	}
	for _, scope := range slackBotScopes {
		if _, ok := granted[scope]; !ok {
			identity.MissingScopes = append(identity.MissingScopes, scope)
		}
	}
	if identity.MissingScopes == nil {
		identity.MissingScopes = []string{}
	}
	r.mu.Lock()
	if r.slackBotIDs == nil {
		r.slackBotIDs = map[string]string{}
	}
	r.slackBotIDs[identity.WorkspaceID] = identity.BotID
	if identity.AppID != "" {
		if r.slackAppIDs == nil {
			r.slackAppIDs = map[string]string{}
		}
		r.slackAppIDs[identity.WorkspaceID] = identity.AppID
	}
	conn := r.connections[PlatformSlack][identity.WorkspaceID]
	var driver *SlackDriver
	if conn != nil {
		conn.WorkspaceName = identity.WorkspaceName
		conn.BotUserID = &identity.BotUserID
		conn.MissingScopes = identity.MissingScopes
		// A retry that just succeeded restores the live state (Bun
		// #startConnection reports "connected" after identify).
		// Only the retry's own "reconnecting" is restored, never
		// another state like "rate_limited".
		if conn.State == "reconnecting" {
			conn.State = "connected"
		}
		driver = r.slackDriverForLocked(conn)
	}
	r.mu.Unlock()
	if driver != nil {
		r.RegisterDriver(driver.workspaceID, driver)
	}
	// A fresh identify that succeeds supersedes any pending retry
	// for the workspace (a new grant, or the retry loop's own
	// attempt): the waiting goroutine exits on cancellation.
	r.cancelSlackIdentifyRetry(identity.WorkspaceID)
	return identity, nil
}

// IdentifySlackAll identifies every connected Slack workspace,
// best-effort: one workspace's failure is logged and never aborts
// the others. A transient failure arms the 30s retry for that
// workspace (Bun #startConnection); a terminal auth error reports
// "invalid_token" with no retry. The daemon runs it once after Load
// restores the connections (Bun identifies at connection start; the
// Go host has no per-connection start hook, so startup is the
// moment).
func (r *Registry) IdentifySlackAll(ctx context.Context) {
	r.mu.Lock()
	workspaces := make([]string, 0, len(r.connections[PlatformSlack]))
	for workspaceID := range r.connections[PlatformSlack] {
		workspaces = append(workspaces, workspaceID)
	}
	r.mu.Unlock()
	for _, workspaceID := range workspaces {
		if _, err := r.IdentifySlack(ctx, workspaceID); err != nil {
			if r.Logf != nil {
				r.Logf("slack identify for workspace=%s failed: %v", workspaceID, err)
			}
			r.handleSlackIdentifyFailure(workspaceID, err)
		}
	}
}
