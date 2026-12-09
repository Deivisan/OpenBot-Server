package turns

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// Per-turn MCP identity hook for the turns driver (agent-tables
// lane): the daemon's per-turn client factory (Options.NewClient)
// receives no agent id, so the shared bridge entry it installs
// carries no caller identity and the agent-tables resolver refuses
// execute_data/delete_table. This hook closes that gap at the one
// place the driver knows both the client and the agent: client
// creation in the begin* turn copies (beginTurn, beginThreadFilesReplyTurn,
// beginWelcomeTurn) and the title ask (askThreadTitleACP) — always
// before the client's session/new, which is when mcpServers are
// snapshotted (acp Client.EnsureSession).
//
// The hook replaces the client's MCP server entries with
// host-minted per-turn ones (see mcp.Server.ServersForAgent: the
// token maps to the agent only in the host's registry; the agent
// process never supplies an agent id) and returns a revoke to run
// when the turn ends. With no hook attached the driver is unchanged:
// the client's shared-token entry still serves reads and the
// identity-gated tools refuse honestly.
//
// Coordinator anchors (logic lives here; the driver struct fields
// must exist for this file to compile):
//
//   - Driver struct (turns.go, next to readsMu/readsChangedHook):
//     `mcpIdentityMu sync.Mutex` and `mcpIdentityHook MCPIdentityHook`.
//   - Each begin* copy, after the client caps are noted and BEFORE
//     the turnRecord literal (the literal already stores `cancel`),
//     wrap the turn cancel so revocation rides every existing cancel
//     path — runTurn's deferred rec.cancel() first line, Interrupt,
//     and driver Close all call it:
//
//     if revoke := d.applyMCPIdentity(client, agentID); revoke != nil {
//         turnCancel := cancel
//         cancel = func() { turnCancel(); revoke() }
//     }
//
//   - askThreadTitleACP (no turnRecord/cancel to wrap), after the
//     client caps are noted:
//
//     if revoke := d.applyMCPIdentity(client, agentID); revoke != nil {
//         defer revoke()
//     }
//
// Revoke is idempotent (registry delete), so a cancel that fires
// twice revokes once effectively. The daemon attaches the hook via
// AttachMCPIdentityHook (bridge.TurnMCPIdentityHook) — see the lane
// report for the exact daemon lines.

// MCPIdentityHook prepares one turn's ACP client to call host MCP
// tools as agentID: it announces host-minted per-turn MCP servers on
// the client (before session/new) and returns the revoke to run when
// the turn (or ask) ends, or nil when nothing was prepared — the
// client then keeps whatever entries it already had, which carry no
// identity. The hook receives only host-known values (agentID from
// the driver, the client): identity is minted host-side, never
// supplied by the agent process.
type MCPIdentityHook func(agentID string, client *acp.Client) func()

// AttachMCPIdentityHook attaches the per-turn MCP identity hook the
// daemon supplies (reads-events precedent: a nil hook detaches). It
// is normally called once at startup, before any turn runs.
func (d *Driver) AttachMCPIdentityHook(hook MCPIdentityHook) {
	if d == nil {
		return
	}
	d.mcpIdentityMu.Lock()
	defer d.mcpIdentityMu.Unlock()
	d.mcpIdentityHook = hook
}

// currentMCPIdentityHook snapshots the attached hook under the lock.
func (d *Driver) currentMCPIdentityHook() MCPIdentityHook {
	if d == nil {
		return nil
	}
	d.mcpIdentityMu.Lock()
	defer d.mcpIdentityMu.Unlock()
	return d.mcpIdentityHook
}

// applyMCPIdentity runs the attached hook for a freshly created
// client, before its session exists. It returns the revoke to wire
// into the turn's cancel (begin* copies) or a defer (title ask).
// No hook, a nil client, or an empty agent id prepares nothing and
// returns nil — fail closed: no identity is ever invented here.
func (d *Driver) applyMCPIdentity(client *acp.Client, agentID string) func() {
	if d == nil || client == nil || agentID == "" {
		return nil
	}
	hook := d.currentMCPIdentityHook()
	if hook == nil {
		return nil
	}
	return hook(agentID, client)
}
