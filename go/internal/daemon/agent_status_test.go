package daemon

import "testing"

func TestDaemonAgentStatusDefaults(t *testing.T) {
	var nilDaemon *Daemon
	if state, models, loaded, model := nilDaemon.AgentStatus(); state != "starting" || models != 0 || loaded || model != "" {
		t.Fatalf("nil daemon AgentStatus = %q/%d/%v/%q, want starting/0/false/\"\"", state, models, loaded, model)
	}
	d := &Daemon{}
	if state, models, loaded, model := d.AgentStatus(); state != "starting" || models != 0 || loaded || model != "" {
		t.Fatalf("turnless daemon AgentStatus = %q/%d/%v/%q, want starting/0/false/\"\"", state, models, loaded, model)
	}
}
