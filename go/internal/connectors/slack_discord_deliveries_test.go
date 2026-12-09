package connectors

import (
	"context"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

func testSlackDiscordRegistry() *Registry {
	r := NewRegistry()
	r.connections[PlatformSlack] = map[string]*MessagingConnection{
		"T123":  {WorkspaceID: "T123", Platform: PlatformSlack, Enabled: true, State: "connected"},
		"T-off": {WorkspaceID: "T-off", Platform: PlatformSlack, Enabled: false, State: "connected"},
	}
	r.connections[PlatformDiscord] = map[string]*MessagingConnection{
		"G1":    {WorkspaceID: "G1", Platform: PlatformDiscord, Enabled: true, State: "connected"},
		"G-off": {WorkspaceID: "G-off", Platform: PlatformDiscord, Enabled: false, State: "connected"},
	}
	return r
}

// TestHandleSlackDeliveryStatuses mirrors Bun deliver for Slack:
// unknown team 404, disabled connection 200, known + enabled 200
// (the transport delivers now), bad body 400.
func TestHandleSlackDeliveryStatuses(t *testing.T) {
	r := testSlackDiscordRegistry()
	ctx := context.Background()

	if ans := r.HandleSlackDelivery(ctx, ingress.SlackDelivery{TeamID: "T-unknown", Kind: "events"}); ans.Status != 404 {
		t.Fatalf("unknown team status = %d, want 404", ans.Status)
	}
	if ans := r.HandleSlackDelivery(ctx, ingress.SlackDelivery{TeamID: "T-off", Kind: "events"}); ans.Status != 200 {
		t.Fatalf("disabled connection status = %d, want 200", ans.Status)
	}
	// A known, enabled workspace with an undecodable body answers
	// 400; with a non-event_callback body it answers 200.
	if ans := r.HandleSlackDelivery(ctx, ingress.SlackDelivery{TeamID: "T123", Kind: "events", Body: []byte("not json")}); ans.Status != 400 {
		t.Fatalf("bad body status = %d, want 400", ans.Status)
	}
	if ans := r.HandleSlackDelivery(ctx, ingress.SlackDelivery{TeamID: "T123", Kind: "events", Body: []byte(`{"type":"url_verification"}`)}); ans.Status != 200 {
		t.Fatalf("non-event_callback status = %d, want 200", ans.Status)
	}

	records := r.SlackDeliveries()
	if len(records) != 4 {
		t.Fatalf("SlackDeliveries = %d records, want 4", len(records))
	}
	if records[0].TeamID != "T-unknown" || records[0].Status != 404 {
		t.Fatalf("first record = %+v, want T-unknown/404", records[0])
	}
	if records[3].TeamID != "T123" || records[3].Kind != "events" || records[3].Status != 200 {
		t.Fatalf("last record = %+v, want T123/events/200", records[3])
	}
}

// TestHandleSlackDeliveryBounded keeps only the last 10 records,
// like the Telegram delivery record.
func TestHandleSlackDeliveryBounded(t *testing.T) {
	r := testSlackDiscordRegistry()
	for i := 0; i < 12; i++ {
		r.HandleSlackDelivery(context.Background(), ingress.SlackDelivery{TeamID: "T123", Kind: "events"})
	}
	if got := len(r.SlackDeliveries()); got != 10 {
		t.Fatalf("SlackDeliveries = %d, want 10", got)
	}
}

// TestHandleDiscordDeliveryRecords: every delivery is recorded;
// unknown or disabled guilds are only recorded and dropped, and
// a known guild is recorded with no transport to hand it to.
func TestHandleDiscordDeliveryRecords(t *testing.T) {
	r := testSlackDiscordRegistry()
	ctx := context.Background()

	r.HandleDiscordDelivery(ctx, ingress.DiscordDelivery{GuildID: "G-unknown", Kind: "message"})
	r.HandleDiscordDelivery(ctx, ingress.DiscordDelivery{GuildID: "G-off", Kind: "message"})
	r.HandleDiscordDelivery(ctx, ingress.DiscordDelivery{GuildID: "G1", Kind: "interaction"})

	records := r.DiscordDeliveries()
	if len(records) != 3 {
		t.Fatalf("DiscordDeliveries = %d records, want 3", len(records))
	}
	if records[0].GuildID != "G-unknown" || records[0].Kind != "message" {
		t.Fatalf("first record = %+v, want G-unknown/message", records[0])
	}
	if records[2].GuildID != "G1" || records[2].Kind != "interaction" {
		t.Fatalf("last record = %+v, want G1/interaction", records[2])
	}
}
