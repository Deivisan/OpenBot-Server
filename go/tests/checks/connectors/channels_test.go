package connectorscheck

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/connectors"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

func TestCheckChannelsEmpty(t *testing.T) {
	// A fresh router: an empty channel list, never null.
	router := connectors.NewChannelRouter(connectors.NewRegistry(), connectors.NewWhatsAppService())
	list := router.ListChannels()
	if list == nil {
		t.Errorf("ListChannels() = nil, want an empty list")
	}
	if len(list) != 0 {
		t.Errorf("ListChannels() = %d, want 0", len(list))
	}
}

func TestCheckChannelsRoute(t *testing.T) {
	ctx := context.Background()
	reg := connectors.NewRegistry()
	router := connectors.NewChannelRouter(reg, connectors.NewWhatsAppService())

	// Unknown channel: honest 404.
	if _, err := router.Route(ctx, "no-such-channel", connectors.OutgoingMessage{Text: "hi"}); err == nil {
		t.Errorf("Route to an unknown channel succeeded, want an error")
	} else {
		var te *teamapi.Error
		if errors.As(err, &te) && te.Code != "not_found" {
			t.Errorf("unknown channel error code = %q, want not_found", te.Code)
		}
	}

	// Bad channels are refused at registration.
	if err := router.AddChannel(connectors.Channel{ID: "c-bad", Platform: "irc", Target: "x"}); err == nil {
		t.Errorf("AddChannel with unknown platform succeeded, want an error")
	}
	if err := router.AddChannel(connectors.Channel{ID: "c-bad", Platform: "slack"}); err == nil {
		t.Errorf("AddChannel with empty target succeeded, want an error")
	}
	if err := router.AddChannel(connectors.Channel{Platform: "slack", Target: "x"}); err == nil {
		t.Errorf("AddChannel with empty id succeeded, want an error")
	}

	// A slack channel over a mock driver: Route rewrites the
	// destination to the channel target and delivers through it.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"srv-chan-1"}`))
	}))
	defer srv.Close()
	driver := connectors.NewWebhookDriver(connectors.PlatformSlack, srv.URL+"/hook",
		connectors.MessagingConnection{WorkspaceID: "ws-1", Enabled: true})
	reg.RegisterDriver("ws-1", driver)
	if err := router.AddChannel(connectors.Channel{ID: "chan-1", Name: "General", Platform: "slack", WorkspaceID: "ws-1", Target: "#general", Enabled: true}); err != nil {
		t.Fatalf("AddChannel: %v", err)
	}
	list := router.ListChannels()
	if len(list) != 1 || list[0].ID != "chan-1" {
		t.Fatalf("ListChannels = %+v, want the chan-1 channel", list)
	}
	id, err := router.Route(ctx, "chan-1", connectors.OutgoingMessage{Text: "hello"})
	if err != nil || id != "srv-chan-1" || hits.Load() != 1 {
		t.Errorf("Route = (%q, %v, hits %d), want (srv-chan-1, nil, 1)", id, err, hits.Load())
	}

	// FindChannel locates the channel by platform/workspace/target.
	found, err := router.FindChannel("slack", "ws-1", "#general")
	if err != nil || found == nil || found.ID != "chan-1" {
		t.Errorf("FindChannel = (%+v, %v), want chan-1", found, err)
	}
	if _, err := router.FindChannel("slack", "ws-1", "#other"); err == nil {
		t.Errorf("FindChannel with no match succeeded, want not_found")
	}

	// A disabled channel refuses honestly.
	disabled := connectors.Channel{ID: "chan-2", Platform: "slack", WorkspaceID: "ws-1", Target: "#off", Enabled: false}
	if err := router.AddChannel(disabled); err != nil {
		t.Fatalf("AddChannel disabled: %v", err)
	}
	if _, err := router.Route(ctx, "chan-2", connectors.OutgoingMessage{Text: "hi"}); err == nil {
		t.Errorf("Route to a disabled channel succeeded, want an error")
	} else {
		var te *teamapi.Error
		if errors.As(err, &te) && te.Code != "unsupported" {
			t.Errorf("disabled channel error code = %q, want unsupported", te.Code)
		}
	}

	// A channel whose driver is missing refuses honestly.
	if err := router.AddChannel(connectors.Channel{ID: "chan-3", Platform: "discord", WorkspaceID: "ws-9", Target: "d1", Enabled: true}); err != nil {
		t.Fatalf("AddChannel chan-3: %v", err)
	}
	if _, err := router.Route(ctx, "chan-3", connectors.OutgoingMessage{Text: "hi"}); err == nil {
		t.Errorf("Route with no driver succeeded, want an error")
	}

	// Remove drops the channel; a second remove is a 404.
	if err := router.RemoveChannel("chan-1"); err != nil {
		t.Fatalf("RemoveChannel: %v", err)
	}
	if err := router.RemoveChannel("chan-1"); err == nil {
		t.Errorf("second RemoveChannel succeeded, want not_found")
	}
	if got := router.ListChannels(); len(got) != 2 {
		t.Errorf("after remove ListChannels = %d, want 2", len(got))
	}
}

func TestCheckChannelsWhatsAppRoute(t *testing.T) {
	ctx := context.Background()

	// A whatsapp channel with no WhatsApp service refuses honestly.
	router := connectors.NewChannelRouter(connectors.NewRegistry(), nil)
	if err := router.AddChannel(connectors.Channel{ID: "wa-1", Platform: "whatsapp", WorkspaceID: "wa-ws", Target: "+5511999999999", Enabled: true}); err != nil {
		t.Fatalf("AddChannel whatsapp: %v", err)
	}
	if _, err := router.Route(ctx, "wa-1", connectors.OutgoingMessage{Text: "hi"}); err == nil {
		t.Errorf("whatsapp Route with no service succeeded, want an error")
	} else {
		var te *teamapi.Error
		if errors.As(err, &te) && te.Code != "unsupported" {
			t.Errorf("whatsapp no-service error code = %q, want unsupported", te.Code)
		}
	}

	// With the service but no runtime, sending is still refused.
	router2 := connectors.NewChannelRouter(connectors.NewRegistry(), connectors.NewWhatsAppService())
	if err := router2.AddChannel(connectors.Channel{ID: "wa-1", Platform: "whatsapp", WorkspaceID: "wa-ws", Target: "+5511999999999", Enabled: true}); err != nil {
		t.Fatalf("AddChannel whatsapp: %v", err)
	}
	if _, err := router2.Route(ctx, "wa-1", connectors.OutgoingMessage{Text: "hi"}); err == nil {
		t.Errorf("whatsapp Route with no runtime succeeded, want an error")
	}
}
