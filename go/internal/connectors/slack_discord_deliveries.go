package connectors

import (
	"context"
	"encoding/json"
	"net/url"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

// SlackDeliveryRecord is one Slack delivery received on the
// ingress socket: the team, the kind and the answer status, never
// the delivery body.
type SlackDeliveryRecord struct {
	TeamID     string    `json:"teamId"`
	Kind       string    `json:"kind"`
	Status     int       `json:"status"`
	ReceivedAt time.Time `json:"receivedAt"`
}

// DiscordDeliveryRecord is one Discord delivery received on the
// ingress socket: the guild and the delivery kind, never the
// delivery body.
type DiscordDeliveryRecord struct {
	GuildID    string    `json:"guildId"`
	Kind       string    `json:"kind"`
	ReceivedAt time.Time `json:"receivedAt"`
}

// SlackDeliveries returns the recorded Slack deliveries, oldest
// first.
func (r *Registry) SlackDeliveries() []SlackDeliveryRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]SlackDeliveryRecord, len(r.slackDeliveries))
	copy(out, r.slackDeliveries)
	return out
}

// DiscordDeliveries returns the recorded Discord deliveries,
// oldest first.
func (r *Registry) DiscordDeliveries() []DiscordDeliveryRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]DiscordDeliveryRecord, len(r.discordDeliveries))
	copy(out, r.discordDeliveries)
	return out
}

// HandleSlackDelivery answers one slack-delivery (Bun
// SlackEventsTransport.deliver + MessagingService.deliver for
// Slack): it routes the delivery to the Slack connection for the
// team and returns the IngressAnswer the ingress sends back as a
// slack-delivery-result. An unknown team answers 404 and a disabled
// connection 200, like Bun. The handler runs synchronously in the
// ingress read loop, so it only parses, routes and records: a
// message turn runs in a goroutine, and so does a stop tap
// (TurnInterrupt can wait up to 10s); an approval tap answers the
// held ACP request here and edits its card in a goroutine. The
// daemon wires this as the ingress OnSlackDelivery handler.
func (r *Registry) HandleSlackDelivery(ctx context.Context, d ingress.SlackDelivery) ingress.SlackAnswer {
	status := r.deliverSlack(ctx, d)
	r.mu.Lock()
	r.slackDeliveries = append(r.slackDeliveries, SlackDeliveryRecord{
		TeamID:     d.TeamID,
		Kind:       d.Kind,
		Status:     status,
		ReceivedAt: r.now(),
	})
	if len(r.slackDeliveries) > 10 {
		r.slackDeliveries = append([]SlackDeliveryRecord(nil), r.slackDeliveries[len(r.slackDeliveries)-10:]...)
	}
	r.mu.Unlock()
	if r.Logf != nil {
		r.Logf("slack delivery team=%s kind=%s status=%d", d.TeamID, d.Kind, status)
	}
	return ingress.SlackAnswer{Status: status}
}

// deliverSlack routes one slack-delivery to its connection and
// returns the answer status. Unknown team → 404, disabled
// connection → 200, bad payload → 400, wrong app → 404, everything
// else → 200 (Bun SlackEventsTransport.deliver + the service
// deliver: no transport delivers → 503, but the Go transport
// exists now, so a known enabled connection answers 200).
func (r *Registry) deliverSlack(ctx context.Context, d ingress.SlackDelivery) int {
	r.mu.Lock()
	conn, ok := r.connections[PlatformSlack][d.TeamID]
	r.mu.Unlock()
	if !ok {
		return 404
	}
	if !conn.Enabled {
		return 200
	}
	switch d.Kind {
	case "interactivity":
		return r.deliverSlackInteractivity(ctx, conn, d.Body)
	default:
		return r.deliverSlackEvents(ctx, conn, d)
	}
}

// deliverSlackInteractivity handles a url-encoded interactivity
// payload (Bun deliver for kind "interactivity"): the payload
// param is the block_actions JSON, checked against the workspace
// app id, and the first action resolves an approval or a stop.
func (r *Registry) deliverSlackInteractivity(ctx context.Context, conn *MessagingConnection, body []byte) int {
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return 400
	}
	payload, ok := slackDecodeBody([]byte(values.Get("payload")))
	if !ok {
		return 400
	}
	if appID, _ := payload["api_app_id"].(string); appID != "" && !r.slackAppIDMatches(conn.WorkspaceID, appID) {
		return 404
	}
	action := parseSlackInboundAction(payload, conn.WorkspaceID)
	if action == nil {
		return 200
	}
	r.handleSlackAction(ctx, conn, action)
	return 200
}

// deliverSlackEvents handles an Events API payload (Bun deliver for
// kind "events"): only event_callback bodies reach the transport,
// the app id is checked, events dedup by event_id, token revocation
// marks the connection invalid, and a message runs its turn in a
// goroutine.
func (r *Registry) deliverSlackEvents(ctx context.Context, conn *MessagingConnection, d ingress.SlackDelivery) int {
	body, ok := slackDecodeBody(d.Body)
	if !ok {
		return 400
	}
	typ, _ := body["type"].(string)
	if typ != "event_callback" {
		return 200
	}
	// Bun SlackEventsTransport.deliver checks event bodies
	// unconditionally against the identified app id (a body
	// without api_app_id is 404 too); interactivity only checks
	// when the payload carries one. A workspace with no known
	// app id skips the check either way — the documented gap.
	if known, ok := r.slackKnownAppID(conn.WorkspaceID); ok {
		if appID, _ := body["api_app_id"].(string); appID != known {
			return 404
		}
	}
	eventID, _ := body["event_id"].(string)
	if eventID != "" && r.slackRememberEvent(d.TeamID, eventID) {
		return 200
	}
	event, ok := dynMap(body["event"])
	if !ok {
		return 400
	}
	eventType, _ := event["type"].(string)
	switch eventType {
	case "app_uninstalled", "tokens_revoked":
		// The bot token is dead: the connection stops delivering
		// (Bun sink.state("invalid_token")).
		r.mu.Lock()
		conn.State = "invalid_token"
		r.mu.Unlock()
		if r.Logf != nil {
			r.Logf("slack workspace=%s token invalid (%s)", conn.WorkspaceID, eventType)
		}
		return 200
	case "channel_created":
		// A place the app may join (Bun sink.placeCreated): the
		// Go host has no places producer, so it is only logged.
		if r.Logf != nil {
			if channel, ok := dynMap(event["channel"]); ok {
				if id, _ := channel["id"].(string); id != "" {
					r.Logf("slack workspace=%s channel created: %s", conn.WorkspaceID, id)
				}
			}
		}
		return 200
	}
	msg := parseSlackInboundMessage(body, conn.WorkspaceID, slackBotUserID(conn), r.slackBotID(conn.WorkspaceID))
	if msg == nil {
		return 200
	}
	go r.receiveSlackMessage(ctx, conn, msg)
	return 200
}

// slackAppIDMatches reports whether an api_app_id belongs to the
// workspace. A workspace with no known app id (grants opened before
// the id was recorded, or a restored record without one) skips the
// check — documented gap, not a silent pass for a known id.
func (r *Registry) slackAppIDMatches(workspaceID, appID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	known, ok := r.slackAppIDs[workspaceID]
	return !ok || known == "" || known == appID
}

// slackKnownAppID returns the workspace's known app id, if any
// (Bun identity.appId, learned from the grant or identify).
func (r *Registry) slackKnownAppID(workspaceID string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	known, ok := r.slackAppIDs[workspaceID]
	return known, ok && known != ""
}

// HandleDiscordDelivery routes one discord-delivery (Bun
// DiscordTransport.deliver + MessagingService.deliver for
// Discord): a message runs its turn in a goroutine, an
// interaction resolves an approval or a stop, and `removed`
// marks the connection invalid. Deliveries for unknown or
// disabled guilds are dropped. Unlike Slack there is no result
// to send back. The daemon wires this as the ingress
// OnDiscordDelivery handler, on a goroutine off the read loop
// like the Telegram delivery handler.
func (r *Registry) HandleDiscordDelivery(ctx context.Context, d ingress.DiscordDelivery) {
	r.mu.Lock()
	conn, ok := r.connections[PlatformDiscord][d.GuildID]
	enabled := ok && conn.Enabled
	r.discordDeliveries = append(r.discordDeliveries, DiscordDeliveryRecord{
		GuildID:    d.GuildID,
		Kind:       d.Kind,
		ReceivedAt: r.now(),
	})
	if len(r.discordDeliveries) > 10 {
		r.discordDeliveries = append([]DiscordDeliveryRecord(nil), r.discordDeliveries[len(r.discordDeliveries)-10:]...)
	}
	r.mu.Unlock()
	if !ok {
		if r.Logf != nil {
			r.Logf("discord delivery guild=%s kind=%s dropped: unknown guild", d.GuildID, d.Kind)
		}
		return
	}
	if !enabled {
		if r.Logf != nil {
			r.Logf("discord delivery guild=%s kind=%s dropped: connection disabled", d.GuildID, d.Kind)
		}
		return
	}
	switch d.Kind {
	case "message":
		r.deliverDiscordMessage(ctx, conn, d.Delivery)
	case "interaction":
		r.deliverDiscordInteraction(ctx, conn, d.Delivery)
	case "removed":
		r.deliverDiscordRemoved(ctx, conn)
	default:
		if r.Logf != nil {
			r.Logf("discord delivery guild=%s kind=%s dropped: unknown kind", d.GuildID, d.Kind)
		}
	}
}

// deliverDiscordMessage handles a discord-delivery of kind
// "message" (Bun DiscordTransport.deliver): the message is
// deduped by id and runs its turn in a goroutine.
func (r *Registry) deliverDiscordMessage(ctx context.Context, conn *MessagingConnection, delivery json.RawMessage) {
	var body map[string]any
	if err := json.Unmarshal(delivery, &body); err != nil {
		if r.Logf != nil {
			r.Logf("discord delivery guild=%s kind=message dropped: bad body", conn.WorkspaceID)
		}
		return
	}
	msg := parseDiscordInboundMessage(body)
	if msg == nil {
		if r.Logf != nil {
			r.Logf("discord delivery guild=%s kind=message dropped: unparsable message", conn.WorkspaceID)
		}
		return
	}
	if r.discordRememberEvent(conn.WorkspaceID, "message:"+msg.messageID) {
		return
	}
	go r.receiveDiscordMessage(ctx, conn, msg)
}

// deliverDiscordInteraction handles a discord-delivery of kind
// "interaction" (Bun DiscordTransport.deliver): the tap is
// deduped by interaction id and resolves an approval or a stop.
// A tap that is not one of the host's buttons is dropped.
func (r *Registry) deliverDiscordInteraction(ctx context.Context, conn *MessagingConnection, delivery json.RawMessage) {
	var body map[string]any
	if err := json.Unmarshal(delivery, &body); err != nil {
		if r.Logf != nil {
			r.Logf("discord delivery guild=%s kind=interaction dropped: bad body", conn.WorkspaceID)
		}
		return
	}
	action := parseDiscordInboundAction(body)
	if action == nil {
		return
	}
	if action.replyHandle != "" && r.discordRememberEvent(conn.WorkspaceID, "interaction:"+action.replyHandle) {
		return
	}
	r.handleDiscordAction(ctx, conn, action)
}

// deliverDiscordRemoved handles a discord-delivery of kind
// "removed" (Bun DiscordTransport.deliver): the bot left the
// guild, so the connection stops delivering.
func (r *Registry) deliverDiscordRemoved(ctx context.Context, conn *MessagingConnection) {
	r.mu.Lock()
	conn.State = "invalid_token"
	r.mu.Unlock()
	if r.Logf != nil {
		r.Logf("discord guild=%s token invalid (removed)", conn.WorkspaceID)
	}
}
