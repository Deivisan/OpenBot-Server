package connectors

import (
	"context"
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
// MessagingService.deliver for Slack): it routes the delivery to
// the Slack connection for the team and returns the IngressAnswer
// the ingress sends back as a slack-delivery-result. There is no
// Slack transport yet, so a delivery for a known, enabled
// connection answers 503 (Bun: no transport delivers); an
// unknown team answers 404 and a disabled connection 200, like
// Bun. The daemon wires this as the ingress OnSlackDelivery
// handler; it runs synchronously in the ingress read loop, so it
// only looks the connection up and records — a future transport
// must keep the answer path fast or move the turn off the loop.
func (r *Registry) HandleSlackDelivery(ctx context.Context, d ingress.SlackDelivery) ingress.SlackAnswer {
	status := r.slackDeliveryStatus(d.TeamID)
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

func (r *Registry) slackDeliveryStatus(teamID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	conn, ok := r.connections[PlatformSlack][teamID]
	if !ok {
		return 404
	}
	if !conn.Enabled {
		return 200
	}
	// No Slack transport yet: nothing delivers the event to a
	// turn (Bun: !transport?.deliver → 503).
	return 503
}

// HandleDiscordDelivery records one discord-delivery (Bun
// MessagingService.deliver for Discord): it routes the delivery
// to the Discord connection for the guild. There is no Discord
// transport yet, so a delivery for a known, enabled connection
// is only recorded (Bun would hand it to the transport);
// deliveries for unknown or disabled guilds are dropped. Unlike
// Slack there is no result to send back. The daemon wires this
// as the ingress OnDiscordDelivery handler, on a goroutine off
// the read loop like the Telegram delivery handler.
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
	if r.Logf != nil {
		if !ok {
			r.Logf("discord delivery guild=%s kind=%s dropped: unknown guild", d.GuildID, d.Kind)
		} else if !enabled {
			r.Logf("discord delivery guild=%s kind=%s dropped: connection disabled", d.GuildID, d.Kind)
		} else {
			r.Logf("discord delivery guild=%s kind=%s recorded: no discord transport yet", d.GuildID, d.Kind)
		}
	}
}
