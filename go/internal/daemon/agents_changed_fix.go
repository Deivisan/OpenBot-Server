package daemon

import (
	"context"
	"encoding/json"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// agents-changed emitter (issue #29, agent-surface audit batch 2).
//
// Bun AgentService emits `{type: "agents-changed", agents: [...]}` with
// the FULL agent list (`this.listAgents()`) on agent create (profile
// create + install paths), profile update (the `changed` callback),
// delete, marketplace-source set, and — together with
// `hidden-agents-changed`, in that order — from setAgentHidden
// (agent-service.ts:4305-4306). The contract decoder
// (ipc-agent-events.ts:242) requires `agents` to be an array of
// ClientAgentSummary (cap INPUT_LIMITS.hostAgents = 500), so the event
// carries the whole list, never a bare `{agentId, botId}` signal (that
// shape is skills/memories/routines-changed). The Rust host mirrors
// this: notify_agents_changed emits the `bot` rows under `agents`.
//
// The list is the unfiltered roster: Bun's listAgents() includes
// user-hidden agents (visibleAgents only drops duplication-pending
// ones) and the app filters hidden ids locally from the
// hidden-agents-changed snapshot. The Bun team-api server additionally
// filters the broadcast per viewer (provider-hidden/access-blocked);
// this host has no such sources, so the roster goes out as-is — the
// same documented deviation as emitHiddenAgentsChanged.
//
// Wiring (coordinator, daemon/admin.go AttachAdmin — this file only
// defines the methods):
//   - `svc.OnAgentsChanged = d.emitAgentsChanged` next to the other
//     svc producer wiring (AgentExists/KnownAgentIDs), so extras
//     installs/imports broadcast after creating an agent.
//   - `store.OnChanged = d.emitHiddenAgentsChanged` becomes
//     `store.OnChanged = d.emitHiddenAgentsChangedAgents`, so a
//     hide/unhide emits hidden-agents-changed AND agents-changed
//     (Bun order).
//
// Method-value hooks read d.remoteGlue at call time, so wiring before
// the glue exists is safe. Without a bridge the event goes to the log
// like the other changed events; a roster that cannot be read (no
// store, query error, over the 500 cap) is logged and dropped, never
// sent as a partial or empty list — except a genuinely empty roster,
// which sends `agents: []` so the app clears its list after the last
// agent is deleted.

// maxAgentsChangedAgents is the contract cap on the agents-changed
// list (INPUT_LIMITS.hostAgents). SQLStore.ListAgents already LIMITs
// at 500; the guard keeps any other roster source from emitting a
// list the app decoder would reject wholesale.
const maxAgentsChangedAgents = 500

// emitAgentsChanged broadcasts one `agents-changed` event
// (`{type, agents}` — the fresh full roster as wire values) after an
// agent create/update/delete or a hide/unhide. Roster entries that
// are not summary objects (no non-empty string `id`) are skipped:
// the app decoder validates every entry, so one malformed row must
// not sink the whole event (SQLStore already drops invalid JSON).
func (d *Daemon) emitAgentsChanged() {
	if d.sqlStore == nil {
		d.logf("daemon: agents changed: roster unavailable")
		return
	}
	raws, err := d.sqlStore.ListAgents(context.Background())
	if err != nil {
		d.logf("daemon: agents changed: list agents: %v", err)
		return
	}
	if len(raws) > maxAgentsChangedAgents {
		d.logf("daemon: agents changed: roster exceeds %d agents", maxAgentsChangedAgents)
		return
	}
	agents := make([]any, 0, len(raws))
	for _, raw := range raws {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			continue
		}
		obj, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if id, _ := obj["id"].(string); id == "" {
			continue
		}
		agents = append(agents, v)
	}
	d.syncChanged("agents.v1", nil)
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMapForPeers(map[string]any{
			"type":   "agents-changed",
			"agents": agents,
		}, teamapi.NewReasoningApply(true).ProjectEventMap)
		return
	}
	d.logf("daemon: agents changed agents=%d", len(agents))
}

// emitHiddenAgentsChangedAgents is the hidden-store hook: it emits
// `hidden-agents-changed` with the new snapshot and then
// `agents-changed` with the fresh roster, mirroring Bun
// setAgentHidden (agent-service.ts:4305-4306). The hidden store
// fires the hook only when the membership actually changed, so a
// no-op set emits neither event (Bun parity).
func (d *Daemon) emitHiddenAgentsChangedAgents(snapshot []hidden.Entry) {
	d.emitHiddenAgentsChanged(snapshot)
	d.emitAgentsChanged()
}
