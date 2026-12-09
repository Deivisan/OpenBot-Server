package turns

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// Hermetic tests for turns_ext.go: the quiet-answer item-type stamp
// choice, the model-switch-error hook forwarding, and the
// routine-thread-turn observer decision against the real SQLStore
// fixture (testStore: agent a1 on registry thread th1). No ACP, no
// network.

func TestTurnsExtAssistantItemType(t *testing.T) {
	tests := []struct {
		name    string
		quiet   bool
		routine bool
		want    string
	}{
		{name: "quiet routine stamps the quiet answer marker", quiet: true, routine: true, want: RoutineQuietAnswerItemType},
		{name: "manual routine keeps final answer", quiet: false, routine: true, want: "final_answer"},
		{name: "quiet non-routine keeps final answer", quiet: true, routine: false, want: "final_answer"},
		{name: "user turn keeps final answer", quiet: false, routine: false, want: "final_answer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := turnsExtAssistantItemType(tt.quiet, tt.routine); got != tt.want {
				t.Fatalf("turnsExtAssistantItemType(quiet=%v, routine=%v) = %q, want %q", tt.quiet, tt.routine, got, tt.want)
			}
		})
	}
	if RoutineQuietAnswerItemType != "routine_quiet_answer" {
		t.Fatalf("marker = %q, want routine_quiet_answer (contracts ROUTINE_QUIET_ANSWER_ITEM_TYPE)", RoutineQuietAnswerItemType)
	}
}

func TestTurnsExtModelSwitchErrorHook(t *testing.T) {
	d := &Driver{store: testStore(t)}
	// No hook attached: forwarding is a no-op, never a panic, and a
	// nil error never reaches a hook that exists.
	d.emitTurnsExtModelSwitchError("a1", "model-1", errors.New("boom"))

	var calls [][3]string
	d.AttachModelSwitchErrorHook(func(agentID, model, reason string) {
		calls = append(calls, [3]string{agentID, model, reason})
	})
	d.emitTurnsExtModelSwitchError("a1", "model-1", nil)
	if len(calls) != 0 {
		t.Fatalf("nil error forwarded: %v", calls)
	}
	d.emitTurnsExtModelSwitchError("a1", "model-1", errors.New("boom"))
	if len(calls) != 1 || calls[0] != [3]string{"a1", "model-1", "boom"} {
		t.Fatalf("calls = %v, want one (a1, model-1, boom)", calls)
	}
	// Nil detaches.
	d.AttachModelSwitchErrorHook(nil)
	d.emitTurnsExtModelSwitchError("a1", "model-1", errors.New("again"))
	if len(calls) != 1 {
		t.Fatalf("detached hook still called: %v", calls)
	}
}

func TestTurnsExtObserveRoutineThreadTurn(t *testing.T) {
	d := &Driver{store: testStore(t)}
	var observed []Event
	var taskIDs []string
	d.AttachRoutineThreadTurnHook(func(ev Event, taskID string) {
		observed = append(observed, ev)
		taskIDs = append(taskIDs, taskID)
	})
	routine := Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", TurnID: "tu1", Status: StatusCompleted, Routine: true, Origin: OriginRoutine}

	// Non-quiet routine completion on the registry thread th1:
	// observed, with the strict task id (legacy NULL → thread id).
	d.observeTurnsExtRoutineThreadTurn(routine)
	if len(observed) != 1 || taskIDs[0] != "th1" {
		t.Fatalf("observed = %v taskIDs = %v, want one call with th1", observed, taskIDs)
	}
	// Quiet (scheduled) routine: silent, Bun announced=false.
	quiet := routine
	quiet.Quiet = true
	d.observeTurnsExtRoutineThreadTurn(quiet)
	// Non-routine completion: no wrapper.
	plain := routine
	plain.Routine = false
	d.observeTurnsExtRoutineThreadTurn(plain)
	// Routine completion on a thread with no registry row: the
	// strict lookup must not invent a task from the thread id.
	ghost := routine
	ghost.ThreadID = "ghost-thread"
	d.observeTurnsExtRoutineThreadTurn(ghost)
	// Wrong event type: ignored.
	started := routine
	started.Type = "turn-started"
	d.observeTurnsExtRoutineThreadTurn(started)
	if len(observed) != 1 {
		t.Fatalf("observed = %v, want exactly the one routine completion", observed)
	}
	// Detached hook observes-and-drops.
	d.AttachRoutineThreadTurnHook(nil)
	d.observeTurnsExtRoutineThreadTurn(routine)
	if len(observed) != 1 {
		t.Fatalf("detached hook still called: %v", observed)
	}
}

// TestTurnsExtQuietAnswerPersisted proves the stamp lands in the
// stored row end to end: InsertMessage with the helper's item type
// stores both the item_type column and the message_json key (the
// wire projection source), through the real SQLStore.
func TestTurnsExtQuietAnswerPersisted(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	itemType := turnsExtAssistantItemType(true, true)
	if err := s.InsertMessage(ctx, "th1", "tu9:assistant", "tu9", "assistant", "completed", itemType, "quiet answer"); err != nil {
		t.Fatalf("insert: %v", err)
	}
	rows, err := s.ListMessages(ctx, "th1", nil, 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	found := false
	for _, row := range rows {
		if row.MessageID == "tu9:assistant" {
			found = true
			var parsed struct {
				ItemType string `json:"itemType"`
			}
			if err := json.Unmarshal([]byte(row.MessageJSON), &parsed); err != nil {
				t.Fatalf("message_json: %v", err)
			}
			if parsed.ItemType != "routine_quiet_answer" {
				t.Fatalf("message_json itemType = %q, want routine_quiet_answer", parsed.ItemType)
			}
		}
	}
	if !found {
		t.Fatal("assistant row not persisted")
	}
	// The strict resolver finds the registry row and rejects ghosts.
	taskID, foundOK, err := s.TurnsExtTaskIDForThread(ctx, "th1")
	if err != nil || !foundOK || taskID != "th1" {
		t.Fatalf("resolver th1 = %q found=%v err=%v, want th1/true/nil", taskID, foundOK, err)
	}
	if _, foundOK, err := s.TurnsExtTaskIDForThread(ctx, "ghost"); err != nil || foundOK {
		t.Fatalf("resolver ghost found=%v err=%v, want false/nil", foundOK, err)
	}
}
