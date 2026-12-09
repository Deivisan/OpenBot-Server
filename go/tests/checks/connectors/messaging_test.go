package connectorscheck

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/connectors"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

func TestCheckMessagingOverviewEmpty(t *testing.T) {
	// A fresh registry: empty connection lists, never null.
	reg := connectors.NewRegistry()
	for _, p := range []connectors.Platform{connectors.PlatformSlack, connectors.PlatformDiscord, connectors.PlatformTelegram} {
		list := reg.Overview(p)
		if list == nil {
			t.Errorf("Overview(%s) = nil, want an empty list", p)
		}
		if len(list) != 0 {
			t.Errorf("Overview(%s) = %d connections, want 0", p, len(list))
		}
	}
}

func TestCheckMessagingDriverSend(t *testing.T) {
	ctx := context.Background()

	// Mock endpoint: echoes the message back with an id.
	var gotBody atomic.Value
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		gotBody.Store(string(raw))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"srv-msg-1"}`))
	}))
	defer srv.Close()

	ws := connectors.MessagingConnection{WorkspaceID: "ws-1", WorkspaceName: "Check WS", Enabled: true}
	driver := connectors.NewWebhookDriver(connectors.PlatformSlack, srv.URL+"/hook", ws)
	if driver.Platform() != connectors.PlatformSlack {
		t.Errorf("Platform() = %q, want slack", driver.Platform())
	}
	id, err := driver.Send(ctx, connectors.OutgoingMessage{To: "#general", Text: "hello"})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if id != "srv-msg-1" {
		t.Errorf("Send id = %q, want srv-msg-1", id)
	}
	if hits.Load() != 1 {
		t.Errorf("endpoint hit %d times, want 1", hits.Load())
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(gotBody.Load().(string)), &payload); err != nil {
		t.Fatalf("request body is not JSON: %v", err)
	}
	if payload["text"] != "hello" || payload["channel"] != "#general" {
		t.Errorf("request payload = %v, want text=hello channel=#general", payload)
	}

	// No id in the answer: a generated id with the msg- prefix.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv2.Close()
	driver2 := connectors.NewWebhookDriver(connectors.PlatformDiscord, srv2.URL+"/hook", connectors.MessagingConnection{WorkspaceID: "ws-2"})
	id, err = driver2.Send(ctx, connectors.OutgoingMessage{To: "chan", Text: "hi"})
	if err != nil || !strings.HasPrefix(id, "msg-") {
		t.Errorf("Send without answer id = %q, %v — want a generated msg- id", id, err)
	}

	// Empty text is an honest 400.
	if _, err := driver.Send(ctx, connectors.OutgoingMessage{To: "#general", Text: "  "}); err == nil {
		t.Errorf("Send with empty text succeeded, want an error")
	} else if te := asTeamAPIError(t, err); te.Code != "invalid_request" || te.Status != 400 {
		t.Errorf("empty text error = %v (code %q status %d), want invalid_request/400", err, te.Code, te.Status)
	}

	// No endpoint: the driver is unconfigured and refuses honestly.
	bare := connectors.NewWebhookDriver(connectors.PlatformTelegram, "", connectors.MessagingConnection{WorkspaceID: "ws-3"})
	conn := bare.Connection()
	if conn.State != "disconnected" || conn.Credentials != "none" {
		t.Errorf("unconfigured Connection() = state %q credentials %q, want disconnected/none", conn.State, conn.Credentials)
	}
	if _, err := bare.Send(ctx, connectors.OutgoingMessage{To: "x", Text: "hi"}); err == nil {
		t.Errorf("Send with no endpoint succeeded, want an error")
	} else if te := asTeamAPIError(t, err); te.Code != "unsupported" || te.Status != 400 {
		t.Errorf("no-endpoint error = %v (code %q status %d), want unsupported/400", err, te.Code, te.Status)
	}
}

func TestCheckMessagingConnectPage(t *testing.T) {
	ctx := context.Background()
	reg := connectors.NewRegistry()

	// No relay configured: Connect cannot mint a URL and refuses honestly.
	if _, err := reg.Connect(ctx, connectors.PlatformSlack, "group"); err == nil {
		t.Errorf("Connect with no relay succeeded, want an error")
	} else if te := asTeamAPIError(t, err); te.Code != "unsupported" || te.Status != 400 {
		t.Errorf("no-relay error = %v (code %q status %d), want unsupported/400", err, te.Code, te.Status)
	}

	// With a relay: a page URL + nonce, usable once.
	reg.RelayBaseURL = "https://relay.example.invalid"
	page, err := reg.Connect(ctx, connectors.PlatformSlack, "group")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if page.URL == nil || !strings.HasPrefix(*page.URL, "https://relay.example.invalid/connect/slack?nonce=") {
		t.Errorf("page URL = %v, want the relay connect URL for slack", page.URL)
	}
	if page.Nonce == nil || *page.Nonce == "" {
		t.Errorf("page Nonce empty, want a nonce")
	}
	if !strings.Contains(*page.URL, "place=group") {
		t.Errorf("page URL = %v, want place=group", *page.URL)
	}

	// Unknown platform and bad place are honest 400s.
	if _, err := reg.Connect(ctx, "whatsapp", ""); err == nil {
		t.Errorf("Connect with unknown platform succeeded, want an error")
	} else if te := asTeamAPIError(t, err); te.Code != "invalid_request" {
		t.Errorf("unknown platform error code = %q, want invalid_request", te.Code)
	}
	if _, err := reg.Connect(ctx, connectors.PlatformSlack, "nowhere"); err == nil {
		t.Errorf("Connect with bad place succeeded, want an error")
	}

	// Complete with a wrong nonce, then with the right one; the nonce
	// is consumed after one use. An unknown or spent nonce is not
	// accepted, but it is not an error either (Bun: 200
	// {accepted:false}).
	if ok, err := reg.Complete(context.Background(), connectors.PlatformSlack, "no-such-nonce", "grant-1"); err != nil || ok {
		t.Errorf("Complete with wrong nonce = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := reg.Complete(context.Background(), connectors.PlatformSlack, *page.Nonce, ""); err == nil || ok {
		t.Errorf("Complete with empty grant = (%v, %v), want an error", ok, err)
	}
	ok, err := reg.Complete(context.Background(), connectors.PlatformSlack, *page.Nonce, "grant-1")
	if err != nil || !ok {
		t.Errorf("Complete = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := reg.Complete(context.Background(), connectors.PlatformSlack, *page.Nonce, "grant-1"); err != nil || ok {
		t.Errorf("second Complete with the same nonce = (%v, %v), want (false, nil) (consumed)", ok, err)
	}
}

func TestCheckMessagingRegistrySend(t *testing.T) {
	ctx := context.Background()
	reg := connectors.NewRegistry()

	// No driver for the workspace: honest refusal, never a ghost send.
	if _, err := reg.Send(ctx, connectors.PlatformSlack, "ws-1", connectors.OutgoingMessage{To: "#g", Text: "hi"}); err == nil {
		t.Errorf("Send with no driver succeeded, want an error")
	} else if te := asTeamAPIError(t, err); te.Code != "unsupported" {
		t.Errorf("no-driver error code = %q, want unsupported", te.Code)
	}

	// Register a driver: overview shows it and Send routes to it.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"srv-9"}`))
	}))
	defer srv.Close()
	driver := connectors.NewWebhookDriver(connectors.PlatformSlack, srv.URL+"/hook",
		connectors.MessagingConnection{WorkspaceID: "ws-1", WorkspaceName: "WS One", Enabled: true})
	reg.RegisterDriver("ws-1", driver)

	list := reg.Overview(connectors.PlatformSlack)
	if len(list) != 1 || list[0].WorkspaceID != "ws-1" {
		t.Fatalf("Overview after register = %+v, want the ws-1 connection", list)
	}
	id, err := reg.Send(ctx, connectors.PlatformSlack, "ws-1", connectors.OutgoingMessage{To: "#g", Text: "hi"})
	if err != nil || id != "srv-9" || hits.Load() != 1 {
		t.Errorf("registry Send = (%q, %v, hits %d), want (srv-9, nil, 1)", id, err, hits.Load())
	}

	// Orchestrator: none assigned is an honest refusal; assigning one
	// round-trips.
	if _, _, err := reg.Orchestrator(connectors.PlatformSlack, "ws-1"); err == nil {
		t.Errorf("Orchestrator with none assigned succeeded, want an error")
	} else if te := asTeamAPIError(t, err); te.Code != "unsupported" {
		t.Errorf("no-orchestrator error code = %q, want unsupported", te.Code)
	}
	if err := reg.SetOrchestrator(connectors.PlatformSlack, "ws-1", "agent-1"); err != nil {
		t.Fatalf("SetOrchestrator: %v", err)
	}
	agentID, _, err := reg.Orchestrator(connectors.PlatformSlack, "ws-1")
	if err != nil || agentID != "agent-1" {
		t.Errorf("Orchestrator = (%q, %v), want (agent-1, nil)", agentID, err)
	}

	// Enabled flips, disconnect removes.
	if err := reg.SetEnabled(connectors.PlatformSlack, "ws-1", false); err != nil {
		t.Fatalf("SetEnabled: %v", err)
	}
	if got := reg.Overview(connectors.PlatformSlack); len(got) != 1 || got[0].Enabled {
		t.Errorf("after SetEnabled(false) Enabled = %v, want false", got[0].Enabled)
	}
	if err := reg.Disconnect(ctx, connectors.PlatformSlack, "ws-1"); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if got := reg.Overview(connectors.PlatformSlack); len(got) != 0 {
		t.Errorf("after Disconnect Overview = %d, want 0", len(got))
	}
	if err := reg.Disconnect(ctx, connectors.PlatformSlack, "ws-1"); err == nil {
		t.Errorf("second Disconnect succeeded, want not_found")
	} else {
		var te *teamapi.Error
		if errors.As(err, &te) && te.Code != "not_found" {
			t.Errorf("second Disconnect code = %q, want not_found", te.Code)
		}
	}
}

func TestCheckMessagingValidPlatform(t *testing.T) {
	for _, p := range []string{"slack", "discord", "telegram"} {
		if !connectors.ValidPlatform(p) {
			t.Errorf("ValidPlatform(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"whatsapp", "", "irc"} {
		if connectors.ValidPlatform(p) {
			t.Errorf("ValidPlatform(%q) = true, want false", p)
		}
	}
}
