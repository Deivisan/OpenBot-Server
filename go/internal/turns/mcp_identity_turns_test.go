package turns

import (
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// The hook seam only touches the driver's hook fields, so a bare
// Driver exercises Attach/apply hermetically (production drivers
// come from New; the begin* wiring anchors are coordinator lines —
// see mcp_identity_turns.go).

func TestAttachMCPIdentityHookApplyAndRevoke(t *testing.T) {
	d := &Driver{}
	client := acp.New("test", "test")

	// No hook attached: nothing prepared, no revoke.
	if got := d.applyMCPIdentity(client, "agent-a"); got != nil {
		t.Fatalf("apply without hook non-nil, want nil")
	}

	calls := 0
	var gotAgent string
	var gotClient *acp.Client
	revoked := false
	d.AttachMCPIdentityHook(func(agentID string, c *acp.Client) func() {
		calls++
		gotAgent = agentID
		gotClient = c
		return func() { revoked = true }
	})

	revoke := d.applyMCPIdentity(client, "agent-a")
	if revoke == nil {
		t.Fatal("apply with hook returned nil revoke")
	}
	if calls != 1 || gotAgent != "agent-a" || gotClient != client {
		t.Fatalf("hook calls/agent/client = %d/%q/%p, want 1/agent-a/the client", calls, gotAgent, gotClient)
	}
	revoke()
	if !revoked {
		t.Fatal("revoke did not run the hook's cleanup")
	}

	// Empty agent and nil client never reach the hook (fail closed:
	// no identity invented, client's servers untouched).
	if got := d.applyMCPIdentity(client, ""); got != nil {
		t.Fatalf("apply with empty agent non-nil, want nil")
	}
	if got := d.applyMCPIdentity(nil, "agent-a"); got != nil {
		t.Fatalf("apply with nil client non-nil, want nil")
	}
	if calls != 1 {
		t.Fatalf("hook calls = %d, want still 1", calls)
	}

	// Nil detaches (reads-events precedent).
	d.AttachMCPIdentityHook(nil)
	if got := d.applyMCPIdentity(client, "agent-a"); got != nil {
		t.Fatalf("apply after detach non-nil, want nil")
	}
	if calls != 1 {
		t.Fatalf("hook calls after detach = %d, want still 1", calls)
	}
}

func TestAttachMCPIdentityHookNilDriver(t *testing.T) {
	var d *Driver
	client := acp.New("test", "test")
	d.AttachMCPIdentityHook(func(string, *acp.Client) func() { return func() {} }) // must not panic
	if got := d.applyMCPIdentity(client, "agent-a"); got != nil {
		t.Fatalf("nil driver apply non-nil, want nil")
	}
	if got := d.currentMCPIdentityHook(); got != nil {
		t.Fatalf("nil driver hook non-nil, want nil")
	}
}
