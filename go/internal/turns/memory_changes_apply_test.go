package turns

import (
	"context"
	"errors"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Hermetic tests for the per-turn memory-changes seam (lane
// memory_changes_apply): finishTurn flushes the turn collector
// through the attached writer on completed turns only (Bun
// AgentMemories.finishTurn parity). No store, no ACP: a bare
// Driver with one registered turnRecord and a fake writer.

type memoryChangesApplyFakeWriter struct {
	calls []memoryChangesApplyWrite
	err   error
}

type memoryChangesApplyWrite struct {
	threadID string
	turnID   string
	changes  []teamapi.RoutExtConversationMemoryChange
}

func (f *memoryChangesApplyFakeWriter) WriteMemoryChangesMessage(_ context.Context, threadID, turnID string, changes []teamapi.RoutExtConversationMemoryChange) error {
	cp := make([]teamapi.RoutExtConversationMemoryChange, len(changes))
	copy(cp, changes)
	f.calls = append(f.calls, memoryChangesApplyWrite{threadID: threadID, turnID: turnID, changes: cp})
	return f.err
}

func memoryChangesApplyDriver(writer teamapi.FeedbackFinalMemoryChangesWriter, rec *turnRecord) *Driver {
	d := &Driver{turns: map[string]*turnRecord{rec.id: rec}}
	if writer != nil {
		d.AttachMemoryChangesWriter(writer)
	}
	return d
}

func memoryChangesApplyRec(record bool) *turnRecord {
	rec := &turnRecord{
		id: "turn-1", agentID: "a1", threadID: "th1",
		done:          make(chan struct{}),
		memoryChanges: &teamapi.FeedbackFinalMemoryChangesCollector{},
	}
	if record {
		rec.memoryChanges.Record(teamapi.RoutExtConversationMemoryChange{
			MemoryID: "mem-1", Action: "saved", Text: "The user likes tea",
		})
	}
	return rec
}

// TestMemoryChangesApplyFinishTurnFlush: completed turns stamp
// once through the writer and clear the collector; failed and
// interrupted turns drop pending outcomes; no/typed-nil writer
// and empty collectors never call or panic; a writer error keeps
// the outcomes pending and never fails the turn.
func TestMemoryChangesApplyFinishTurnFlush(t *testing.T) {
	writerErr := errors.New("boom write")
	tests := []struct {
		name        string
		attach      func(w *memoryChangesApplyFakeWriter) teamapi.FeedbackFinalMemoryChangesWriter
		record      bool
		status      string
		writerErr   error
		wantCalls   int
		wantPending int
	}{
		{
			name:        "completed stamps once",
			attach:      func(w *memoryChangesApplyFakeWriter) teamapi.FeedbackFinalMemoryChangesWriter { return w },
			record:      true,
			status:      StatusCompleted,
			wantCalls:   1,
			wantPending: 0,
		},
		{
			name:        "failed drops pending",
			attach:      func(w *memoryChangesApplyFakeWriter) teamapi.FeedbackFinalMemoryChangesWriter { return w },
			record:      true,
			status:      StatusFailed,
			wantPending: 1,
		},
		{
			name:        "interrupted drops pending",
			attach:      func(w *memoryChangesApplyFakeWriter) teamapi.FeedbackFinalMemoryChangesWriter { return w },
			record:      true,
			status:      "interrupted",
			wantPending: 1,
		},
		{
			name:        "no writer drops without panic",
			attach:      func(w *memoryChangesApplyFakeWriter) teamapi.FeedbackFinalMemoryChangesWriter { return nil },
			record:      true,
			status:      StatusCompleted,
			wantPending: 1,
		},
		{
			name: "typed-nil writer detaches",
			attach: func(w *memoryChangesApplyFakeWriter) teamapi.FeedbackFinalMemoryChangesWriter {
				var typedNil *memoryChangesApplyFakeWriter
				return typedNil
			},
			record:      true,
			status:      StatusCompleted,
			wantPending: 1,
		},
		{
			name:        "empty collector never calls",
			attach:      func(w *memoryChangesApplyFakeWriter) teamapi.FeedbackFinalMemoryChangesWriter { return w },
			record:      false,
			status:      StatusCompleted,
			wantPending: 0,
		},
		{
			name:        "writer error keeps pending",
			attach:      func(w *memoryChangesApplyFakeWriter) teamapi.FeedbackFinalMemoryChangesWriter { return w },
			record:      true,
			status:      StatusCompleted,
			writerErr:   writerErr,
			wantCalls:   1,
			wantPending: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &memoryChangesApplyFakeWriter{err: tt.writerErr}
			rec := memoryChangesApplyRec(tt.record)
			d := memoryChangesApplyDriver(tt.attach(fake), rec)

			d.finishTurn(rec, TurnResult{Status: tt.status})

			if len(fake.calls) != tt.wantCalls {
				t.Fatalf("writer calls = %d, want %d", len(fake.calls), tt.wantCalls)
			}
			if tt.wantCalls == 1 {
				call := fake.calls[0]
				if call.threadID != "th1" || call.turnID != "turn-1" || len(call.changes) != 1 ||
					call.changes[0].MemoryID != "mem-1" || call.changes[0].Action != "saved" {
					t.Fatalf("stamp call = %+v", call)
				}
			}
			if got := rec.memoryChanges.Len(); got != tt.wantPending {
				t.Fatalf("pending after finish = %d, want %d", got, tt.wantPending)
			}
		})
	}
}

// TestMemoryChangesApplyRecordAndOptions: RecordTurnMemoryChange
// stages into the live turn's collector (unknown turns refuse),
// and the Options writer lands on the driver.
func TestMemoryChangesApplyRecordAndOptions(t *testing.T) {
	fake := &memoryChangesApplyFakeWriter{}
	rec := memoryChangesApplyRec(false)
	d := memoryChangesApplyDriver(fake, rec)

	change := teamapi.RoutExtConversationMemoryChange{MemoryID: "mem-2", Action: "forgotten", Text: "old fact"}
	if !d.RecordTurnMemoryChange("turn-1", change) {
		t.Fatal("record into live turn refused")
	}
	if d.RecordTurnMemoryChange("turn-unknown", change) {
		t.Fatal("record into unknown turn accepted")
	}
	if got := rec.memoryChanges.Len(); got != 1 {
		t.Fatalf("collector len = %d, want 1", got)
	}

	d2 := New(Options{MemoryChangesWriter: fake})
	if d2.memoryChangesWriterNow() != teamapi.FeedbackFinalMemoryChangesWriter(fake) {
		t.Fatal("Options.MemoryChangesWriter not wired")
	}
	var nilDriver *Driver
	if nilDriver.RecordTurnMemoryChange("turn-1", change) {
		t.Fatal("record on nil driver accepted")
	}
	nilDriver.AttachMemoryChangesWriter(fake) // must not panic
}
