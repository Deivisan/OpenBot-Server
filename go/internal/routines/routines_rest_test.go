package routines

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

func openRestTestStore(t *testing.T) *Store {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewStore(db, func(_ context.Context, id string) (bool, error) {
		switch id {
		case "a1", "a2", "a3":
			return true, nil
		default:
			return false, nil
		}
	})
}

func restTestRoutine(t *testing.T, s *Store, agentID string) Routine {
	t.Helper()
	name, instruction, timezone := "Daily", "do the thing", "UTC"
	active := true
	routine, err := s.SaveRoutine(context.Background(), agentID, "", RoutineInput{
		Name: &name, Instruction: &instruction, Active: &active, Timezone: &timezone,
		Schedule: []byte(`{"kind":"daily","time":"09:00"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine: %v", err)
	}
	return routine
}

func TestFlowConnectProblems(t *testing.T) {
	links := []FlowLink{
		{FromAgentID: "a1", ToAgentID: "a2"},
		{FromAgentID: "a2", ToAgentID: "a3"},
	}
	for _, tc := range []struct {
		name     string
		from, to string
		want     string
	}{
		{"same agent", "a2", "a2", "same-agent"},
		{"into owner", "a3", "a1", "into-owner"},
		{"not on path", "a9", "a3", "not-on-path"},
		{"duplicate", "a1", "a2", "duplicate"},
		{"cycle", "a3", "a2", "cycle"},
		{"legal branch", "a2", "a9", ""},
	} {
		if got := FlowConnectProblem("a1", links, tc.from, tc.to); got != tc.want {
			t.Errorf("%s: problem = %q, want %q", tc.name, got, tc.want)
		}
	}
	depths := FlowDepths("a1", links)
	if depths["a1"] != 0 || depths["a2"] != 1 || depths["a3"] != 2 {
		t.Errorf("depths = %v, want a1=0 a2=1 a3=2", depths)
	}
}

func TestFlowLinksCreateAndCascadeDelete(t *testing.T) {
	ctx := context.Background()
	s := openRestTestStore(t)
	routine := restTestRoutine(t, s, "a1")

	first, err := s.FlowCreateLink(ctx, "a1", routine.ID, "a1", "a2", nil)
	if err != nil {
		t.Fatalf("create first link: %v", err)
	}
	if first.Instruction != "" || first.FromAgentID != "a1" || first.ToAgentID != "a2" {
		t.Fatalf("first link = %+v", first)
	}
	if _, err := s.FlowCreateLink(ctx, "a1", routine.ID, "a1", "a2", nil); err == nil {
		t.Fatal("duplicate link must fail")
	}
	instruction := "  summarize  "
	second, err := s.FlowCreateLink(ctx, "a1", routine.ID, "a2", "a3", &instruction)
	if err != nil {
		t.Fatalf("create second link: %v", err)
	}
	if second.Instruction != "summarize" {
		t.Fatalf("instruction = %q, want trimmed %q", second.Instruction, "summarize")
	}
	touching, err := s.FlowRoutineIDsTouching(ctx, "a3")
	if err != nil || len(touching) != 1 || touching[0] != routine.ID {
		t.Fatalf("touching = %v, %v", touching, err)
	}
	removed, err := s.FlowDeleteLink(ctx, first.ID)
	if err != nil {
		t.Fatalf("delete first link: %v", err)
	}
	if len(removed) != 2 {
		t.Fatalf("removed = %d links, want cascade of 2 (stranded second)", len(removed))
	}
	remaining, err := s.FlowLinksForRoutines(ctx, []string{routine.ID})
	if err != nil || len(remaining) != 0 {
		t.Fatalf("remaining = %v, %v; want none", remaining, err)
	}
	if _, err := s.FlowDeleteLink(ctx, first.ID); err == nil {
		t.Fatal("deleting a gone link must fail")
	}
}

func TestFlowPositions(t *testing.T) {
	ctx := context.Background()
	s := openRestTestStore(t)
	if err := s.FlowSavePosition(ctx, "a1", "agent:a2", 10.5, -20); err != nil {
		t.Fatalf("save position: %v", err)
	}
	if err := s.FlowSavePosition(ctx, "a1", "agent:a2", 1, 2); err != nil {
		t.Fatalf("overwrite position: %v", err)
	}
	positions, err := s.FlowPositions(ctx, "a1")
	if err != nil || len(positions) != 1 || positions[0].X != 1 || positions[0].Y != 2 {
		t.Fatalf("positions = %+v, %v", positions, err)
	}
	if err := s.FlowRemovePosition(ctx, "a1", "agent:a2"); err != nil {
		t.Fatalf("remove position: %v", err)
	}
	positions, err = s.FlowPositions(ctx, "a1")
	if err != nil || len(positions) != 0 {
		t.Fatalf("positions after remove = %+v, %v", positions, err)
	}
}

func TestFlowStopStepsSettlesAndSkips(t *testing.T) {
	ctx := context.Background()
	s := openRestTestStore(t)
	routine := restTestRoutine(t, s, "a1")
	if _, err := s.FlowCreateLink(ctx, "a1", routine.ID, "a1", "a2", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FlowCreateLink(ctx, "a1", routine.ID, "a2", "a3", nil); err != nil {
		t.Fatal(err)
	}
	runID, err := s.InsertRun(ctx, routine, "manual", nil, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		t.Fatalf("InsertRun: %v", err)
	}
	run, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	step, created, err := s.FlowAddStep(ctx, runID, "a2", "handoff", "running", nil, nil)
	if err != nil || !created {
		t.Fatalf("FlowAddStep: %+v created=%v err=%v", step, created, err)
	}
	if _, created, err := s.FlowAddStep(ctx, runID, "a2", "again", "running", nil, nil); err != nil || created {
		t.Fatalf("duplicate step must be ignored: created=%v err=%v", created, err)
	}
	links, err := s.FlowLinksForRoutines(ctx, []string{routine.ID})
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := s.FlowStopSteps(ctx, run, "a1", links)
	if err != nil {
		t.Fatalf("FlowStopSteps: %v", err)
	}
	if len(cancelled) != 1 || cancelled[0].ID != step.ID {
		t.Fatalf("cancelled = %+v", cancelled)
	}
	steps, err := s.FlowStepsForRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	byAgent := map[string]string{}
	for _, s := range steps {
		byAgent[s.AgentID] = s.Status
	}
	if byAgent["a2"] != "cancelled" || byAgent["a3"] != "skipped" {
		t.Fatalf("steps by agent = %v, want a2 cancelled + a3 skipped", byAgent)
	}
	agents, found, err := s.FlowAgentsOfRun(ctx, runID)
	if err != nil || !found || len(agents) != 3 {
		t.Fatalf("agentsOfRun = %v found=%v err=%v", agents, found, err)
	}
}

func TestAutomationRunCommandShapes(t *testing.T) {
	posix := AutomationRunCommand("/data/automation", "a1", "r1", "linux")
	wantPosix := `curl -sS -X POST "$(cat '/data/automation/url')/v1/agents/a1/routines/r1/run" -H @'/data/automation/headers' -H 'Content-Type: application/json' -d '{"payload":""}'`
	if posix != wantPosix {
		t.Errorf("posix command =\n%s\nwant:\n%s", posix, wantPosix)
	}
	win := AutomationRunCommand(`C:\data\automation`, "a1", "r1", "win32")
	if !strings.HasPrefix(win, "Invoke-RestMethod -Method Post") || !strings.Contains(win, "/v1/agents/a1/routines/r1/run") {
		t.Errorf("win32 command = %s", win)
	}
	// An apostrophe in an id rides inside the double-quoted URL part
	// verbatim (encodeURIComponent leaves ' unescaped and it is safe
	// there), exactly like automation-command.ts; a double quote or $
	// in an id is percent-encoded instead.
	quoted := AutomationRunCommand("/data/automation", "a'b", "r1", "linux")
	if !strings.Contains(quoted, "/v1/agents/a'b/routines/r1/run") {
		t.Errorf("quoted command = %s, want verbatim apostrophe in path", quoted)
	}
	encoded := AutomationRunCommand("/data/automation", `a"b$c`, "r1", "linux")
	if !strings.Contains(encoded, "/v1/agents/a%22b%24c/routines/r1/run") {
		t.Errorf("encoded command = %s, want percent-encoded quote/dollar", encoded)
	}
}
