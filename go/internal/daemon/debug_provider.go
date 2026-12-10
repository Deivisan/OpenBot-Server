package daemon

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/host"
)

// debugProvider is the daemon's live host.DebugProvider for the
// Camada 1 control-socket debug gateway (docs/next-session.md). It
// reads only already-live sources: the router's announced set, the
// remote bridge probe (nil-safe when the bridge is disabled) and the
// turn driver's active/last turn state. Nothing is invented: with no
// bridge the peer dump is zero and events are empty.
type debugProvider struct {
	d *Daemon
}

var _ host.DebugProvider = (*debugProvider)(nil)

func (p *debugProvider) PeerDebug() host.PeerInfo {
	if p == nil || p.d == nil {
		return host.PeerInfo{}
	}
	probe := p.d.DebugProbe()
	if probe == nil {
		return host.PeerInfo{}
	}
	snap := probe.Peer()
	return host.PeerInfo{
		PeerID:       snap.PeerID,
		SessionID:    snap.SessionID,
		Protocol:     snap.Protocol,
		CapsRaw:      snap.CapsRaw,
		CapsExpanded: snap.CapsExpanded,
	}
}

func (p *debugProvider) CapabilitiesDebug() []string {
	if p == nil || p.d == nil || p.d.router == nil {
		return []string{}
	}
	return p.d.router.Capabilities()
}

func (p *debugProvider) EventsDebug(since, limit int) []host.EventEntry {
	if p == nil || p.d == nil {
		return []host.EventEntry{}
	}
	probe := p.d.DebugProbe()
	if probe == nil {
		return []host.EventEntry{}
	}
	rows := probe.EventsSince(since, limit)
	out := make([]host.EventEntry, 0, len(rows))
	for _, row := range rows {
		out = append(out, host.EventEntry{
			Seq:      row.Seq,
			Type:     row.Type,
			Bytes:    row.Bytes,
			ItemType: row.ItemType,
		})
	}
	return out
}

func (p *debugProvider) TurnsDebug() host.TurnsInfo {
	info := host.TurnsInfo{Active: []host.ActiveTurn{}}
	if p == nil || p.d == nil || p.d.turns == nil {
		return info
	}
	for _, row := range p.d.turns.AgentEventsFinalActiveTurns() {
		info.Active = append(info.Active, host.ActiveTurn{
			AgentID:  row.AgentID,
			ThreadID: row.ThreadID,
			TurnID:   row.TurnID,
		})
	}
	status, turnID := p.d.turns.LastAgentEventsFinalTurn()
	info.LastStatus = status
	info.LastTurnID = turnID
	return info
}
