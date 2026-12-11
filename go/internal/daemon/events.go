package daemon

import (
	"context"
	"encoding/json"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Changed-event emitters for the remote bridge.
//
// The producers (the skills marketplace, the routines-once routes, the
// routines scheduler) call a `func(agentID string)` hook. These two
// methods are the daemon side of those hooks: they build the event
// payload and broadcast it to every authenticated peer through the
// bridge. Without a bridge (control-socket-only host) the event goes
// to the log instead, exactly like turn events do — the event is a
// signal for the app to refetch, so dropping it when nobody is
// connected loses nothing.
//
// Wiring (coordinator, in daemon.go / admin.go — this file only defines
// the methods):
//   - admin.go AttachAdmin: replace the log-only OnSkillsChanged
//     closure with `d.emitSkillsChanged`.
//   - daemon.go New: `d.router.WithRoutinesOnce(d.routines)` becomes
//     `d.router.WithRoutinesOnce(d.routines, d.emitRoutinesChanged)`.
//   - daemon.go New: after `d.scheduler = routines.NewScheduler(...)`
//     add `d.scheduler.OnChanged = d.emitRoutinesChanged`.
//   - daemon.go New (this lane): the OnQueueChanged closure in the
//     AttachQueue call becomes `d.emitQueueChanged(agentID, snap)`.
//     The turn driver already feeds the same hook after every queue
//     mutation (enqueue, reorder, update, edit begin/save/cancel,
//     promote) and the drain worker after each finished entry, so the
//     one closure covers all producers — including the edit-hold
//     expiry, which the runtime emits through the retained hooks.
//   - admin.go AttachAdmin: capture the hidden store, set
//     `store.OnChanged = d.emitHiddenAgentsChanged`, then
//     `d.router.WithHiddenAgents(store)`. The hook fires from
//     Store.Set after the persist, so the set route needs no change.
//
// The hooks are method values bound to the daemon, so they read
// d.remoteGlue at call time: attaching them before the glue exists is
// safe.

// emitSkillsChanged broadcasts one `skills-changed` event
// (`skills-events-v1`: `{type, agentId}`) after an install, uninstall
// or set-enabled. An invalid agent id is logged and dropped, never
// sent.
func (d *Daemon) emitSkillsChanged(agentID string) {
	ev, err := skills.NewChangedEvent(agentID)
	if err != nil {
		d.logf("daemon: skills changed: invalid agent id: %v", err)
		return
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(ev.Map())
		return
	}
	d.logf("daemon: skills changed agent=%s", agentID)
}

// emitRoutinesChanged broadcasts one `routines-changed` event
// (`{type, agentId, botId}`) after a one-shot create/update or a
// scheduler fire. An invalid agent id is logged and dropped, never
// sent.
func (d *Daemon) emitRoutinesChanged(agentID string) {
	d.syncChanged("routines.v1:"+agentID, nil)
	ev, err := routines.NewChangedEvent(agentID)
	if err != nil {
		d.logf("daemon: routines changed: invalid agent id: %v", err)
		return
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(ev.Map())
		return
	}
	d.logf("daemon: routines changed agent=%s", agentID)
}

// emitMemoriesChanged broadcasts one `memories-changed` event
// (`{type, agentId, botId}`) after an agent-memory mutation (the
// memories surface hook, mirroring emitSkillsChanged). An invalid
// agent id (empty or over 128 UTF-16 units, the skills-events bound)
// is logged and dropped, never sent. Without a bridge the event goes
// to the log.
func (d *Daemon) emitMemoriesChanged(agentID string) {
	units := 0
	for _, r := range agentID {
		if r > 0xFFFF {
			units += 2
		} else {
			units++
		}
	}
	if agentID == "" || units > 128 {
		d.logf("daemon: memories changed: invalid agent id")
		return
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{
			"type": "memories-changed", "agentId": agentID, "botId": agentID,
		})
		return
	}
	d.logf("daemon: memories changed agent=%s", agentID)
}

// emitPendingInput broadcasts an `approval` or `prompt` event when an
// ACP permission hold appears (pending-approval-v1 / pending-prompts-v1
// producers in the Bun attention registry). Question holds emit the
// prompt map flattened with the type; approval holds nest under
// `approval`, both mirroring the Bun wire shapes.
func (d *Daemon) emitPendingInput(req *acp.PendingRequest) {
	if req == nil {
		return
	}
	if req.IsQuestion() {
		ev := teamapi.WirePendingPrompt(req)
		ev["type"] = "prompt"
		if d.remoteGlue != nil {
			d.remoteGlue.EmitMapForPeers(ev, teamapi.PromptsFinalProjectPendingPromptEventForPeer(req))
			return
		}
		d.logf("daemon: pending prompt agent=%s", req.AgentID)
		return
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{
			"type":     "approval",
			"approval": teamapi.WirePendingApproval(req),
		})
		return
	}
	d.logf("daemon: pending approval agent=%s", req.AgentID)
}

// emitAgentInputResolved broadcasts `agent-input-resolved` after a
// prompt/approval answer resolves its hold. The request id rides the
// wire verbatim (number stays number, string stays string); the v1
// projection carries both agentId and botId.
func (d *Daemon) emitAgentInputResolved(kind string, id json.RawMessage, agentID string) {
	if agentID == "" {
		d.logf("daemon: agent input resolved: invalid agent id")
		return
	}
	var rawVal any
	if err := json.Unmarshal(id, &rawVal); err != nil {
		d.logf("daemon: agent input resolved: invalid request id: %v", err)
		return
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{
			"type":      "agent-input-resolved",
			"kind":      kind,
			"requestId": rawVal,
			"agentId":   agentID,
			"botId":     agentID,
		})
		return
	}
	d.logf("daemon: agent input resolved kind=%s agent=%s", kind, agentID)
}

// emitAgentNotificationLevelsChanged broadcasts one
// `agent-notification-levels-changed` event after a member changes
// notification levels. Without a bridge the event goes to the log.
func (d *Daemon) emitAgentNotificationLevelsChanged(snapshot teamapi.AgentNotificationLevelsSnapshot) {
	d.syncChanged("notification-levels.v1", nil)
	agents := make([]map[string]any, 0, len(snapshot.Agents))
	for _, e := range snapshot.Agents {
		agents = append(agents, map[string]any{"agentId": e.AgentID, "level": e.Level})
	}
	var server any
	if snapshot.Server != nil {
		server = *snapshot.Server
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{
			"type":   "agent-notification-levels-changed",
			"server": server,
			"agents": agents,
		})
		return
	}
	d.logf("daemon: agent notification levels changed")
}

// emitHostTurnLimitsChanged broadcasts `host-turn-limits-changed`
// after a successful turn-limits update (no payload beyond the type,
// mirroring Bun PreferenceStore.onChange). Log-only without a bridge.
func (d *Daemon) emitHostTurnLimitsChanged() {
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{"type": "host-turn-limits-changed"})
		return
	}
	d.logf("daemon: host turn limits changed")
}

func (d *Daemon) emitCrmChanged() {
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{"type": "crm-changed"})
		return
	}
	d.logf("daemon: crm changed")
}

func (d *Daemon) emitEmailChanged() {
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{"type": "email-changed"})
		return
	}
	d.logf("daemon: email changed")
}

func (d *Daemon) emitEmailTemplatesChanged() {
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{"type": "email-templates-changed"})
		return
	}
	d.logf("daemon: email templates changed")
}

func (d *Daemon) emitEmailSyncChanged(event teamapi.EmailIMAPSyncEvent) {
	payload, ok := teamapi.EmailIMAPSyncChangedWireMap(event)
	if !ok {
		return
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(payload)
		return
	}
	d.logf("daemon: email sync changed: %d account(s)", len(payload["accounts"].([]any)))
}

// emitWorkflowsChanged broadcasts one `workflows-changed` event
// (`workflows-v1`: `{type, workflowId}`) after a workflow mutation.
func (d *Daemon) emitWorkflowsChanged(workflowID string) {
	d.syncChanged("workflows.v1", nil)
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{
			"type":       "workflows-changed",
			"workflowId": workflowID,
		})
		return
	}
	d.logf("daemon: workflows changed workflow=%s", workflowID)
}

// emitWorkflowFoldersChanged broadcasts `workflow-folders-changed`.
func (d *Daemon) emitWorkflowFoldersChanged() {
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{"type": "workflow-folders-changed"})
		return
	}
	d.logf("daemon: workflow folders changed")
}

// emitAgentColorsChanged broadcasts `agent-colors-changed` with the
// fresh hidden-filtered snapshot (memories-changed pattern).
func (d *Daemon) emitAgentColorsChanged(snapshot teamapi.AgentColorsSnapshot) {
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{
			"type":   "agent-colors-changed",
			"agents": snapshot.Agents,
		})
		return
	}
	d.logf("daemon: agent colors changed")
}

// emitChatColorsChanged broadcasts `chat-colors-changed` likewise.
func (d *Daemon) emitChatColorsChanged(snapshot teamapi.ChatColorsSnapshot) {
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{
			"type":    "chat-colors-changed",
			"agents":  snapshot.Agents,
			"members": snapshot.Members,
		})
		return
	}
	d.logf("daemon: chat colors changed")
}

// emitAgentAccessChanged broadcasts `agent-access-changed {revision}`.
func (d *Daemon) emitAgentAccessChanged(revision int) {
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{
			"type":     "agent-access-changed",
			"revision": revision,
		})
		return
	}
	d.logf("daemon: agent access changed revision=%d", revision)
}

// emitChannelMemoriesChanged broadcasts `channel-memories-changed`.
func (d *Daemon) emitChannelMemoriesChanged(channelID string) {
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{"type": "channel-memories-changed", "channelId": channelID})
		return
	}
	d.logf("daemon: channel memories changed channel=%s", channelID)
}

// emitChannelRoutinesChanged broadcasts `channel-routines-changed`.
func (d *Daemon) emitChannelRoutinesChanged(channelID string) {
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{"type": "channel-routines-changed", "channelId": channelID})
		return
	}
	d.logf("daemon: channel routines changed channel=%s", channelID)
}

// emitRoutineFlowsChanged broadcasts `routine-flows-changed` per
// owning agent after a flow mutation. No bridge: log-only.
func (d *Daemon) emitRoutineFlowsChanged(agentIDs []string) {
	teamapi.RoutinesWireEmitRoutineFlowsChangedFromResolver(func() teamapi.RoutinesWireEmitter {
		if d.remoteGlue == nil {
			return nil
		}
		return d.remoteGlue
	}, agentIDs, d.logf)
}

// emitHostAppearance broadcasts `host-appearance`
// {type, serverId, appearance} after an appearance update.
func (d *Daemon) emitHostAppearance(appearance *teamapi.ServerAppearance) {
	var wire any
	if appearance != nil {
		var color any
		if appearance.Color != nil {
			color = *appearance.Color
		}
		wire = map[string]any{"shape": appearance.Shape, "color": color}
	}
	serverID := ""
	if d.cfg.Account != nil {
		serverID = d.cfg.Account.HostID()
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{"type": "host-appearance", "serverId": serverID, "appearance": wire})
		return
	}
	d.logf("daemon: host-appearance (no bridge): serverId=%s", serverID)
}

// emitRemoteChatContent broadcasts `remote-chat-content` when the
// preference flips (browser_tail). No bridge: log-only.
func (d *Daemon) emitRemoteChatContent(enabled bool) {
	serverID := ""
	if d.cfg.Account != nil {
		serverID = d.cfg.Account.HostID()
	}
	event, err := teamapi.BrowserTailRemoteChatContentEvent(serverID, enabled)
	if err != nil {
		d.logf("daemon: remote-chat-content event invalid: %v", err)
		return
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(event)
		return
	}
	d.logf("daemon: remote-chat-content changed: enabled=%v", enabled)
}

// emitChannelsChanged broadcasts one `channels-changed` event
// (`{type, channelId, revision}`) after a channel mutation. Without
// a bridge the event goes to the log (same pattern as skills).
func (d *Daemon) emitChannelsChanged(channelID string, revision int64) {
	d.syncChanged("channels.v1", nil)
	d.syncChanged("channel-meta.v1:"+channelID, nil)
	// The messages log must be marked dirty too (Bun
	// team-api-server.ts channels-changed mapping): without it
	// subscribed channel logs stay stale until resubscribe.
	d.syncChangedLog("channel-messages.v1:" + channelID)
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(map[string]any{
			"type":      "channels-changed",
			"channelId": channelID,
			"revision":  revision,
		})
		return
	}
	d.logf("daemon: channels changed channel=%s revision=%d", channelID, revision)
}

// syncChanged flushes one sync-v1 collection through the hub to
// subscribed peers (no-op without hub/bridge).
func (d *Daemon) syncChanged(name string, keys []string) {
	if d.syncHub == nil || d.remoteGlue == nil {
		return
	}
	if frames := d.syncHub.Changed(context.Background(), name, keys); len(frames) > 0 {
		d.remoteGlue.EmitSyncMap(frames)
	}
}

func (d *Daemon) syncChangedLog(name string) {
	if d.syncHub == nil || d.remoteGlue == nil {
		return
	}
	if frames := d.syncHub.ChangedLog(context.Background(), name); len(frames) > 0 {
		d.remoteGlue.EmitSyncMap(frames)
	}
}

// emitQueueChanged broadcasts one `queue-changed` event
// (`{type, snapshot}`) after a queue mutation. Unlike the two
// changed events above, the payload carries the full fresh
// QueueSnapshot (Bun emitQueue parity) — the app replaces its queue
// view instead of refetching. An invalid agent id is logged and
// dropped, never sent. Without a bridge the event goes to the log
// with the same text the old log-only closure used.
func (d *Daemon) emitQueueChanged(agentID string, snap queue.Snapshot) {
	ev, err := queue.NewChangedEvent(snap)
	if err != nil {
		d.logf("daemon: queue changed: invalid agent id: %v", err)
		return
	}
	if d.remoteGlue != nil {
		welcomePending := d.turns != nil && d.turns.IsWelcomePending(agentID)
		d.remoteGlue.EmitMapForPeers(ev.Map(), func(fresh map[string]any, peer teamapi.PeerContext) map[string]any {
			wired := teamapi.WireQueueChangedForPeer(fresh, peer)
			wired = teamapi.WireQueueEventWelcomeForPeer(wired, welcomePending, peer)
			if m, ok := wired.(map[string]any); ok {
				return m
			}
			return fresh
		})
		return
	}
	d.logf("daemon: queue changed agent=%s deliveries=%d", agentID, len(snap.Deliveries))
}

// emitHiddenAgentsChanged broadcasts one `hidden-agents-changed`
// event (`agent-hidden-v1`: `{type, agents}` — the full new snapshot,
// not just a signal) after the hidden list changes. The app replaces
// its hidden-agents view from the payload. An invalid snapshot is
// logged and dropped, never sent. Without a bridge the event goes to
// the log. The hook fires from Store.Set only when the membership
// actually changed, so a no-op set emits nothing (Bun parity).
func (d *Daemon) emitHiddenAgentsChanged(snapshot []hidden.Entry) {
	d.syncChanged("hidden-agents.v1", nil)
	ev, err := hidden.NewChangedEvent(snapshot)
	if err != nil {
		d.logf("daemon: hidden agents changed: invalid snapshot: %v", err)
		return
	}
	if d.remoteGlue != nil {
		d.remoteGlue.EmitMap(ev.Map())
		return
	}
	d.logf("daemon: hidden agents changed agents=%d", len(snapshot))
}
