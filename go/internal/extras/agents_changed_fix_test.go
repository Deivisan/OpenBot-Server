package extras

import (
	"context"
	"encoding/json"
	"testing"
)

// Issue #29: an install or import that creates an agent must fire
// OnAgentsChanged (the daemon broadcasts `agents-changed` with the
// fresh roster); a failed install/import must not.

func agentsChangedService(t *testing.T) (*Service, *[]int) {
	t.Helper()
	svc, _ := LoadService(t.TempDir())
	calls := new([]int)
	svc.OnAgentsChanged = func() { *calls = append(*calls, 1) }
	return svc, calls
}

func TestAgentsChangedOnInstallTemplate(t *testing.T) {
	ctx := context.Background()
	svc, calls := agentsChangedService(t)
	svc.Gate = Gate{MarketplaceAgents: true, AgentTemplates: true}
	svc.Installer = &fakeInstaller{}

	res := svc.Dispatch(ctx, "POST", "/v1/admin/agents/install-template",
		json.RawMessage(`{"templateId":"t1","timezone":"America/Bahia"}`))
	if res.Status != 200 {
		t.Fatalf("install-template status = %d, want 200", res.Status)
	}
	if len(*calls) != 1 {
		t.Fatalf("OnAgentsChanged calls = %d, want 1", len(*calls))
	}
}

func TestAgentsChangedOnInstallMarketplace(t *testing.T) {
	ctx := context.Background()
	svc, calls := agentsChangedService(t)
	svc.Gate = Gate{MarketplaceAgents: true, AgentTemplates: true}
	svc.Installer = &fakeInstaller{}

	res := svc.Dispatch(ctx, "POST", "/v1/admin/agents/install-marketplace",
		json.RawMessage(`{"listingId":"l1","timezone":"America/Bahia","receiptId":"r1"}`))
	if res.Status != 200 {
		t.Fatalf("install-marketplace status = %d, want 200", res.Status)
	}
	if len(*calls) != 1 {
		t.Fatalf("OnAgentsChanged calls = %d, want 1", len(*calls))
	}
}

func TestAgentsChangedNotFiredOnFailedInstall(t *testing.T) {
	ctx := context.Background()
	svc, calls := agentsChangedService(t)
	svc.Installer = &fakeInstaller{}

	// Gate closed: honest 400, no agent created, no broadcast.
	res := svc.Dispatch(ctx, "POST", "/v1/admin/agents/install-template",
		json.RawMessage(`{"templateId":"t1","timezone":"America/Bahia"}`))
	if res.Status != 400 {
		t.Fatalf("closed-gate install status = %d, want 400", res.Status)
	}
	if len(*calls) != 0 {
		t.Fatalf("OnAgentsChanged calls = %d, want 0 on failure", len(*calls))
	}

	// Gate open but no installer producer: unsupported, still silent.
	svc.Gate = Gate{MarketplaceAgents: true, AgentTemplates: true}
	svc.Installer = nil
	res = svc.Dispatch(ctx, "POST", "/v1/admin/agents/install-template",
		json.RawMessage(`{"templateId":"t1","timezone":"America/Bahia"}`))
	if res.Status != 400 {
		t.Fatalf("no-installer install status = %d, want 400", res.Status)
	}
	if len(*calls) != 0 {
		t.Fatalf("OnAgentsChanged calls = %d, want 0 on failure", len(*calls))
	}
}

func TestAgentsChangedOnImportApply(t *testing.T) {
	ctx := context.Background()
	svc, calls := agentsChangedService(t)
	svc.Creator = &fakeCreator{}

	preview, err := StageArchive(buildImportZip(t), nil)
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if err := svc.Staged.Put(preview.Token, "agent", preview); err != nil {
		t.Fatalf("put staged: %v", err)
	}
	body, err := json.Marshal(map[string]any{
		"token": preview.Token, "keys": []string{"helper"}, "timezone": "America/Bahia",
	})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	res := svc.Dispatch(ctx, "POST", "/v1/agent-import/apply", json.RawMessage(body))
	if res.Status != 200 {
		t.Fatalf("import apply status = %d, want 200", res.Status)
	}
	if len(*calls) != 1 {
		t.Fatalf("OnAgentsChanged calls = %d, want 1", len(*calls))
	}
}
