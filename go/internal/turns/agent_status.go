package turns

// Agent-status probe for the control-socket /v1/status answer
// (bug E4 in docs/bugs-current.md: agent_state/models/
// config_loaded were static "starting"/0/0 forever). Semantics
// mirror the archived Rust host (crates/openbot-headlessd
// main.rs): ready = an ACP session was established
// (session_ready), failed = never ready but the agent errored
// (last_error), starting otherwise; config_loaded mirrors
// ready. models/currentModel come from the live session's
// normalized model list (acp.Client.Models).
//
// The Go driver spawns one ACP client per turn, so readiness is
// a latch fed from runTurn after promptTurn: a non-empty session
// id proves the agent initialized (config loaded, models
// listed); an empty one after a turn attempt proves the spawn/
// init path failed. Ready is sticky — a later mid-turn failure
// does not un-ready a working agent (Rust: session_ready stays
// true once the session exists).

// noteAgentProbeFrom latches one turn's probe evidence. models
// is the acp.Client.Models() value (nil before any session).
func (d *Driver) noteAgentProbeFrom(sessionID string, models any) {
	if d == nil {
		return
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	if sessionID != "" {
		st.agentReady = true
		st.agentFailed = false
		if n, current := countACPModels(models); n > 0 {
			st.agentModels = n
			st.agentModel = current
		}
		return
	}
	if !st.agentReady {
		st.agentFailed = true
	}
}

// AgentStatusProbe reports the latched probe: ready (a session
// was established at least once), failed (a turn ran but never
// established one), the last seen model count and current model
// id. Zero Driver / no turn yet reports all-zero (starting).
func (d *Driver) AgentStatusProbe() (ready, failed bool, models int, current string) {
	if d == nil {
		return false, false, 0, ""
	}
	st := d.agentEventsFinalState()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.agentReady, st.agentFailed, st.agentModels, st.agentModel
}

// countACPModels extracts (count, currentModelId) from an
// acp.Client.Models() value: the normalized
// {availableModels, currentModelId} map, a bare list, or nil.
func countACPModels(models any) (int, string) {
	switch v := models.(type) {
	case map[string]any:
		count := 0
		if available, ok := v["availableModels"].([]any); ok {
			count = len(available)
		}
		current, _ := v["currentModelId"].(string)
		return count, current
	case []any:
		return len(v), ""
	default:
		return 0, ""
	}
}
