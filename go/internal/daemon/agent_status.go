package daemon

// AgentStatus derives the /v1/status agent fields from the turn
// driver's ACP probe (Rust semantics, see turns.AgentStatusProbe):
// agent_state is "ready" once any turn client established a
// session, "failed" when a turn ran but never did, "starting"
// before the first turn; config_loaded mirrors ready; models /
// model come from the last live session's catalog.
func (d *Daemon) AgentStatus() (state string, models int, configLoaded bool, model string) {
	if d == nil || d.turns == nil {
		return "starting", 0, false, ""
	}
	ready, failed, models, current := d.turns.AgentStatusProbe()
	switch {
	case ready:
		return "ready", models, true, current
	case failed:
		return "failed", models, false, current
	default:
		return "starting", models, false, current
	}
}
