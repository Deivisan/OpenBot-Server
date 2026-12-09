// Messaging connect through CentralAuth: the authorize calls the
// Slack/Discord connect pages ride on, the Telegram link creation,
// and the linked-route issuance the Signal ingress needs to receive
// platform events.
//
// Bun evidence (fork pin e65d5921e7):
//   - Slack/Discord connect pages: the host generates a P-256 grant
//     keypair and a 24-byte nonce, then POSTs /v2/slack/authorize (or
//     /v2/discord/authorize) with {hostId, hostNonce, hostPublicKey}
//     under the session bearer (accountSession.requestAuthorized in
//     application-services.ts:1012-1075); the answer carries
//     {authorizeUrl}. No host id (signed out) fails with
//     error.messaging.relayUnavailable before any request.
//   - Telegram has no authorize endpoint: the host POSTs
//     /v2/remote/hosts/{id}/telegram-link with {machineToken} and gets
//     {botUsername, code} (central-auth-manager.ts createTelegramLink);
//     the page URL is https://t.me/<bot>?start=<code> (group:
//     startgroup), built by telegramLinkUrl.
//   - Route issuance is a separate, machine-token call the Signal
//     ingress makes when it connects (signal-ingress.ts:812,
//     application-services.ts:966-969): POST
//     /v2/remote/hosts/{id}/slack-route (or discord-route,
//     telegram-route) with {machineToken}; Slack/Telegram answer
//     {ticket, teams|chats}, Discord answers {ticket}. The tickets
//     let the relay deliver platform events to the host; nothing in
//     this host consumes them yet (ingress drivers are a follow-up).
//
// No token is ever logged: bearer, machine token and ticket stay out
// of errors and logs (errors carry a status and at most a 200-char
// truncated response prefix, via doJSON).
package account

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// LinkedRoute is one issued ingress route: the relay ticket plus the
// already-linked team/chat ids (nil when CentralAuth reports none).
type LinkedRoute struct {
	Ticket string
	IDs    []string
}

// telegramUsernamePattern and telegramLinkCodePattern mirror the Bun
// validation in createTelegramLink (central-auth-manager.ts:1065):
// bot usernames are 5-32 alphanumerics/underscores, link codes are
// 32-64 URL-safe characters.
var (
	telegramUsernamePattern = regexp.MustCompile(`^[A-Za-z0-9_]{5,32}$`)
	telegramLinkCodePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{32,64}$`)
)

// authorize posts {hostId, hostNonce, hostPublicKey} to a
// /v2/<platform>/authorize endpoint under the session bearer and
// returns the authorizeUrl. Signed out (no session token or no host
// identity) is ErrSignedOut, never a request.
func (c *Client) authorize(ctx context.Context, platform, hostNonce, hostPublicKey string) (string, error) {
	c.mu.Lock()
	if c.sessionToken == "" || c.identity == nil {
		c.mu.Unlock()
		return "", ErrSignedOut
	}
	hostID := c.identity.hostID
	c.mu.Unlock()

	bearer := c.fetchBearer(ctx)
	body := map[string]any{
		"hostId":        hostID,
		"hostNonce":     hostNonce,
		"hostPublicKey": hostPublicKey,
	}
	var out struct {
		AuthorizeURL string `json:"authorizeUrl"`
	}
	endpoint := c.apiURL + "/v2/" + platform + "/authorize"
	if err := c.doJSON(ctx, "POST", endpoint, bearer, body, &out); err != nil {
		return "", fmt.Errorf("account: %s authorize failed: %w", platform, err)
	}
	if strings.TrimSpace(out.AuthorizeURL) == "" {
		return "", fmt.Errorf("account: %s authorize response has no authorizeUrl", platform)
	}
	return out.AuthorizeURL, nil
}

// AuthorizeSlack returns the Slack connect-page URL for a fresh grant
// nonce and host P-256 public key (base64url, uncompressed).
func (c *Client) AuthorizeSlack(ctx context.Context, hostNonce, hostPublicKey string) (string, error) {
	return c.authorize(ctx, "slack", hostNonce, hostPublicKey)
}

// AuthorizeDiscord returns the Discord connect-page URL for a fresh
// grant nonce and host P-256 public key (base64url, uncompressed).
func (c *Client) AuthorizeDiscord(ctx context.Context, hostNonce, hostPublicKey string) (string, error) {
	return c.authorize(ctx, "discord", hostNonce, hostPublicKey)
}

// machineTokenRequest POSTs {machineToken} to a host-scoped CentralAuth
// endpoint under the session bearer and decodes the JSON answer into
// out. It registers first when no machine token is stored.
func (c *Client) machineTokenRequest(ctx context.Context, suffix string, out any) error {
	c.mu.Lock()
	if c.sessionToken == "" || c.identity == nil {
		c.mu.Unlock()
		return ErrSignedOut
	}
	hostID := c.identity.hostID
	c.mu.Unlock()

	machineToken, err := c.MachineToken(ctx)
	if err != nil {
		return err
	}
	bearer := c.fetchBearer(ctx)
	body := map[string]any{"machineToken": machineToken}
	endpoint := c.apiURL + "/v2/remote/hosts/" + urlenc(hostID) + suffix
	return c.doJSON(ctx, "POST", endpoint, bearer, body, out)
}

// CreateTelegramLink asks CentralAuth for a Telegram link: the bot
// username and the one-time link code the t.me URL carries. The bot
// username and code are validated exactly like the Bun decode.
func (c *Client) CreateTelegramLink(ctx context.Context) (botUsername, code string, err error) {
	var out struct {
		BotUsername string `json:"botUsername"`
		Code        string `json:"code"`
	}
	if err := c.machineTokenRequest(ctx, "/telegram-link", &out); err != nil {
		return "", "", fmt.Errorf("account: telegram link failed: %w", err)
	}
	if !telegramUsernamePattern.MatchString(out.BotUsername) || !telegramLinkCodePattern.MatchString(out.Code) {
		return "", "", errors.New("account: telegram link is invalid")
	}
	return out.BotUsername, out.Code, nil
}

// linkedRoute decodes a {ticket, <field>} answer: the ticket is
// required, the id list is nil when absent or not a string list.
func linkedRoute(raw map[string]any, field string) (LinkedRoute, error) {
	ticket, _ := raw["ticket"].(string)
	if strings.TrimSpace(ticket) == "" {
		return LinkedRoute{}, errors.New("account: route response has no ticket")
	}
	var ids []string
	if list, ok := raw[field].([]any); ok {
		ids = []string{}
		for _, v := range list {
			s, ok := v.(string)
			if !ok {
				return LinkedRoute{}, errors.New("account: route response has a non-string id")
			}
			ids = append(ids, s)
		}
	}
	return LinkedRoute{Ticket: ticket, IDs: ids}, nil
}

// issueLinkedRoute posts {machineToken} to a host-scoped *-route
// endpoint and decodes the linked route.
func (c *Client) issueLinkedRoute(ctx context.Context, suffix, field string) (LinkedRoute, error) {
	var raw map[string]any
	if err := c.machineTokenRequest(ctx, suffix, &raw); err != nil {
		return LinkedRoute{}, fmt.Errorf("account: %s failed: %w", strings.TrimPrefix(suffix, "/"), err)
	}
	route, err := linkedRoute(raw, field)
	if err != nil {
		return LinkedRoute{}, err
	}
	return route, nil
}

// IssueSlackRoute issues the Slack ingress route: the relay ticket
// plus the already-linked team ids (nil when none).
func (c *Client) IssueSlackRoute(ctx context.Context) (LinkedRoute, error) {
	return c.issueLinkedRoute(ctx, "/slack-route", "teams")
}

// IssueTelegramRoute issues the Telegram ingress route: the relay
// ticket plus the already-linked chat ids (nil when none).
func (c *Client) IssueTelegramRoute(ctx context.Context) (LinkedRoute, error) {
	return c.issueLinkedRoute(ctx, "/telegram-route", "chats")
}

// IssueDiscordRoute issues the Discord ingress route: only a relay
// ticket, no id list.
func (c *Client) IssueDiscordRoute(ctx context.Context) (string, error) {
	var out struct {
		Ticket string `json:"ticket"`
	}
	if err := c.machineTokenRequest(ctx, "/discord-route", &out); err != nil {
		return "", fmt.Errorf("account: discord-route failed: %w", err)
	}
	if strings.TrimSpace(out.Ticket) == "" {
		return "", errors.New("account: discord route response has no ticket")
	}
	return out.Ticket, nil
}
