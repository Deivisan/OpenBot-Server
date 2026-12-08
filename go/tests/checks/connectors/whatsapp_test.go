package connectorscheck

import (
	"context"
	"errors"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/connectors"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

func TestCheckWhatsAppOverviewEmpty(t *testing.T) {
	// A fresh service: empty overview, link idle, no runtime.
	svc := connectors.NewWhatsAppService()
	ov := svc.Overview()
	if ov.Connections == nil || ov.Accounts == nil {
		t.Errorf("Overview = %+v, want empty non-nil lists", ov)
	}
	if len(ov.Connections) != 0 || len(ov.Accounts) != 0 {
		t.Errorf("Overview = %+v, want empty", ov)
	}
	link := svc.LinkState()
	if link.Status != "idle" {
		t.Errorf("LinkState Status = %q, want idle", link.Status)
	}
	if link.QR != nil || link.Code != nil {
		t.Errorf("LinkState QR/Code set with no runtime")
	}
}

func TestCheckWhatsAppLinkHonest(t *testing.T) {
	svc := connectors.NewWhatsAppService()

	// No runtime: link/start cannot mint a QR or a code.
	if _, err := svc.LinkStart("qr", "", false); err == nil {
		t.Errorf("LinkStart(qr) succeeded, want an error")
	} else {
		var te *teamapi.Error
		if errors.As(err, &te) && (te.Code != "unsupported" || te.Status != 400) {
			t.Errorf("LinkStart(qr) error = %v (code %q status %d), want unsupported/400", err, te.Code, te.Status)
		}
	}
	if _, err := svc.LinkStart("code", "+5511999999999", true); err == nil {
		t.Errorf("LinkStart(code) succeeded, want an error")
	}
	// A bad method is a 400 of the other kind.
	if _, err := svc.LinkStart("smoke-signal", "", false); err == nil {
		t.Errorf("LinkStart with a bad method succeeded, want an error")
	} else {
		var te *teamapi.Error
		if errors.As(err, &te) && te.Code != "invalid_request" {
			t.Errorf("bad method error code = %q, want invalid_request", te.Code)
		}
	}
	// Cancel is a no-op with nothing in progress; reconnect and send
	// refuse honestly.
	svc.LinkCancel()
	if err := svc.Reconnect("ws-1"); err == nil {
		t.Errorf("Reconnect succeeded, want an error")
	}
	if _, err := svc.Send(context.Background(), "ws-1", connectors.OutgoingMessage{Text: "hi"}); err == nil {
		t.Errorf("Send succeeded, want an error")
	} else {
		var te *teamapi.Error
		if errors.As(err, &te) && te.Code != "unsupported" {
			t.Errorf("Send error code = %q, want unsupported", te.Code)
		}
	}
	if _, _, err := svc.Orchestrator(); err == nil {
		t.Errorf("Orchestrator succeeded, want an error")
	}
}

func TestCheckWhatsAppAccounts(t *testing.T) {
	svc := connectors.NewWhatsAppService()

	// Unknown workspaces answer 404 everywhere.
	if _, err := svc.Groups("ws-unknown"); err == nil {
		t.Errorf("Groups for an unknown workspace succeeded, want not_found")
	}
	if err := svc.Disconnect("ws-unknown"); err == nil {
		t.Errorf("Disconnect for an unknown workspace succeeded, want not_found")
	}
	if err := svc.SetEnabled("ws-unknown", true); err == nil {
		t.Errorf("SetEnabled for an unknown workspace succeeded, want not_found")
	}
	if err := svc.AddSender("ws-unknown", connectors.WhatsAppSender{ID: "s1", Kind: "contact", Name: "A"}); err == nil {
		t.Errorf("AddSender for an unknown workspace succeeded, want not_found")
	}

	// Register an account: groups are empty, senders round-trip.
	svc.AddAccount(&connectors.WhatsAppAccount{WorkspaceID: "ws-1"})
	groups, err := svc.Groups("ws-1")
	if err != nil || groups == nil || len(groups) != 0 {
		t.Errorf("Groups = (%v, %v), want an empty list", groups, err)
	}
	if err := svc.AddSender("ws-1", connectors.WhatsAppSender{ID: "s1", Kind: "contact", Name: "Alice"}); err != nil {
		t.Fatalf("AddSender: %v", err)
	}
	if err := svc.AddSender("ws-1", connectors.WhatsAppSender{ID: "s2", Kind: "carrier-pigeon", Name: "B"}); err == nil {
		t.Errorf("AddSender with a bad kind succeeded, want invalid_request")
	}
	if err := svc.RemoveSender("ws-1", "s1"); err != nil {
		t.Fatalf("RemoveSender: %v", err)
	}
	if err := svc.RemoveSender("ws-1", "s1"); err == nil {
		t.Errorf("second RemoveSender succeeded, want not_found")
	}
	if err := svc.SetOwnNumber("ws-1", true); err != nil {
		t.Fatalf("SetOwnNumber: %v", err)
	}
	if err := svc.Disconnect("ws-1"); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if _, err := svc.Groups("ws-1"); err == nil {
		t.Errorf("Groups after Disconnect succeeded, want not_found")
	}
}
