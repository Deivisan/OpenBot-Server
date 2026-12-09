package daemon

// Hermetic integration test for lane agent_events_wire_final: a
// real daemon.New (temp userData/workDir, no account, no network)
// must announce the three agent-events capabilities through the
// real Router because the apply wiring is attached in New, with
// the analytics recorder registered on the turn driver and both
// snapshot feeds live. agent-error-link-v1 must stay unannounced
// (no producer on this host).

import (
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

func TestAgentEventsWireFinalDaemonAnnouncesThreeCaps(t *testing.T) {
	d, err := New(Config{Version: "0.0.1-test", UserData: t.TempDir(), WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer d.Close()

	router := d.Router()
	if router == nil {
		t.Fatal("Router() is nil")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	announced := map[string]bool{}
	for _, name := range router.Capabilities() {
		announced[name] = true
	}
	for _, name := range []string{
		teamapi.AgentRuntimeSnapshotsCapability,
		teamapi.AgentExtBackgroundWorkCapability,
		teamapi.AgentExtPlanStepsCapability,
	} {
		if !announced[name] {
			t.Errorf("capabilities %v: %s not announced after daemon wiring", router.Capabilities(), name)
		}
	}
	if announced[teamapi.AgentExtErrorLinkCapability] {
		t.Errorf("capabilities %v: %s must stay unannounced (no producer on this host)", router.Capabilities(), teamapi.AgentExtErrorLinkCapability)
	}
	if d.turns == nil || !d.turns.AgentEventsApplyRecorderAttached() {
		t.Error("analytics usage recorder must be registered on the driver by the apply wiring")
	}
	if d.turns == nil || !d.turns.AgentEventsFinalBackgroundFeedLive() {
		t.Error("background feed must be live after daemon wiring")
	}
	if d.turns == nil || !d.turns.AgentEventsFinalPlanFeedLive() {
		t.Error("plan feed must be live after daemon wiring (snapshot hook armed)")
	}
}
