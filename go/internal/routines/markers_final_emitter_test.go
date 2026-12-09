package routines

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Hermetic tests for the markers_final producer seam
// (markers_final_emitter.go): a recording fake sink stands in for
// the teamapi SQLStore adapter. No store writes beyond the temp
// DB of openTestStore, no network.

// markersFinalFakeSink records every AppendMarker call.
type markersFinalFakeSink struct {
	calls []markersFinalSinkCall
	err   error
	// honorCtx makes the sink fail with ctx.Err() when the caller
	// context is already done, proving ctx propagation.
	honorCtx bool
}

type markersFinalSinkCall struct {
	agentID string
	msg     MarkerMessage
}

func (f *markersFinalFakeSink) AppendMarker(ctx context.Context, agentID string, msg MarkerMessage) error {
	if f.honorCtx {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	f.calls = append(f.calls, markersFinalSinkCall{agentID: agentID, msg: msg})
	return f.err
}

func TestMarkersFinalEmitRoutine(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		action     string
		routine    Routine
		agentID    string
		wantPosted bool
		wantItem   string
		wantErr    bool
	}{
		{name: "created", action: "created", routine: Routine{ID: "r-1", Name: "Nightly"}, agentID: "a-1", wantPosted: true, wantItem: "routine-event:created:r-1"},
		{name: "updated", action: "updated", routine: Routine{ID: "r-1", Name: "Nightly"}, agentID: "a-1", wantPosted: true, wantItem: "routine-event:updated:r-1"},
		{name: "deleted", action: "deleted", routine: Routine{ID: "r-1", Name: "Nightly"}, agentID: "a-1", wantPosted: true, wantItem: "routine-event:deleted:r-1"},
		{name: "unknown action is a silent no-op", action: "paused", routine: Routine{ID: "r-1", Name: "Nightly"}, agentID: "a-1"},
		{name: "overlong id is a silent no-op", action: "created", routine: Routine{ID: strings.Repeat("a", 129), Name: "Nightly"}, agentID: "a-1"},
		{name: "empty agent is an error", action: "created", routine: Routine{ID: "r-1", Name: "Nightly"}, agentID: "", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sink := &markersFinalFakeSink{}
			posted, err := MarkerEmitter{Sink: sink}.EmitRoutine(context.Background(), tt.agentID, tt.action, tt.routine)
			if tt.wantErr && err == nil {
				t.Fatalf("err = nil, want an error")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if posted != tt.wantPosted {
				t.Fatalf("posted = %v, want %v", posted, tt.wantPosted)
			}
			if !tt.wantPosted {
				if len(sink.calls) != 0 {
					t.Fatalf("sink calls = %d, want 0", len(sink.calls))
				}
				return
			}
			if len(sink.calls) != 1 {
				t.Fatalf("sink calls = %d, want 1", len(sink.calls))
			}
			call := sink.calls[0]
			if call.agentID != tt.agentID {
				t.Fatalf("sink agentID = %q, want %q", call.agentID, tt.agentID)
			}
			msg := call.msg
			if msg.ItemType != tt.wantItem || msg.Text != tt.routine.Name ||
				msg.Author != "system" || msg.Source != "system" || msg.Status != "completed" {
				t.Fatalf("marker = %+v, want itemType %q text %q system/completed", msg, tt.wantItem, tt.routine.Name)
			}
		})
	}
}

func TestMarkersFinalEmitRun(t *testing.T) {
	t.Parallel()
	agent := "a-1"
	routine := Routine{ID: "r-9", Name: "Hourly", AgentID: &agent, BotID: &agent}
	tests := []struct {
		name       string
		status     string
		wantPosted bool
		wantItem   string
	}{
		{name: "running", status: "running", wantPosted: true, wantItem: "routine-run-event:running:r-9:run-7"},
		{name: "succeeded", status: "succeeded", wantPosted: true, wantItem: "routine-run-event:succeeded:r-9:run-7"},
		{name: "failed", status: "failed", wantPosted: true, wantItem: "routine-run-event:failed:r-9:run-7"},
		{name: "cancelled", status: "cancelled", wantPosted: true, wantItem: "routine-run-event:cancelled:r-9:run-7"},
		{name: "needs-attention", status: "needs-attention", wantPosted: true, wantItem: "routine-run-event:needs-attention:r-9:run-7"},
		{name: "interrupted", status: "interrupted", wantPosted: true, wantItem: "routine-run-event:interrupted:r-9:run-7"},
		{name: "queued never stamps", status: "queued"},
		{name: "unknown status never stamps", status: "exploded"},
		{name: "empty status never stamps", status: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sink := &markersFinalFakeSink{}
			posted, err := MarkerEmitter{Sink: sink}.EmitRun(context.Background(), routine, "run-7", tt.status)
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if posted != tt.wantPosted {
				t.Fatalf("posted = %v, want %v", posted, tt.wantPosted)
			}
			if !tt.wantPosted {
				if len(sink.calls) != 0 {
					t.Fatalf("sink calls = %d, want 0", len(sink.calls))
				}
				return
			}
			if len(sink.calls) != 1 {
				t.Fatalf("sink calls = %d, want 1", len(sink.calls))
			}
			call := sink.calls[0]
			if call.agentID != "a-1" {
				t.Fatalf("sink agentID = %q, want a-1 (from the routine)", call.agentID)
			}
			if call.msg.ItemType != tt.wantItem || call.msg.Text != "Hourly" {
				t.Fatalf("marker = %+v, want itemType %q text Hourly", call.msg, tt.wantItem)
			}
		})
	}
}

func TestMarkersFinalEmitRunWithoutAgent(t *testing.T) {
	t.Parallel()
	sink := &markersFinalFakeSink{}
	routine := Routine{ID: "r-9", Name: "Hourly"}
	posted, err := MarkerEmitter{Sink: sink}.EmitRun(context.Background(), routine, "run-7", "running")
	if err == nil {
		t.Fatalf("err = nil, want an error for a routine with no agent id")
	}
	if posted || len(sink.calls) != 0 {
		t.Fatalf("posted=%v calls=%d, want false/0", posted, len(sink.calls))
	}
}

func TestMarkersFinalEmitterNilSinkIsInert(t *testing.T) {
	t.Parallel()
	agent := "a-1"
	routine := Routine{ID: "r-9", Name: "Hourly", AgentID: &agent}
	var e MarkerEmitter // zero value
	if posted, err := e.EmitRoutine(context.Background(), "a-1", "created", routine); posted || err != nil {
		t.Fatalf("EmitRoutine nil sink = (%v, %v), want (false, nil)", posted, err)
	}
	if posted, err := e.EmitRun(context.Background(), routine, "run-1", "succeeded"); posted || err != nil {
		t.Fatalf("EmitRun nil sink = (%v, %v), want (false, nil)", posted, err)
	}
}

func TestMarkersFinalEmitterPropagatesSinkErrorAndContext(t *testing.T) {
	t.Parallel()
	agent := "a-1"
	routine := Routine{ID: "r-9", Name: "Hourly", AgentID: &agent}

	sinkErr := errors.New("sink down")
	sink := &markersFinalFakeSink{err: sinkErr}
	failingEmitter := MarkerEmitter{Sink: sink}
	if _, err := failingEmitter.EmitRun(context.Background(), routine, "run-1", "failed"); !errors.Is(err, sinkErr) {
		t.Fatalf("err = %v, want the sink error", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	honoring := &markersFinalFakeSink{honorCtx: true}
	honoringEmitter := MarkerEmitter{Sink: honoring}
	if _, err := honoringEmitter.EmitRoutine(ctx, "a-1", "created", routine); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled (ctx must reach the sink)", err)
	}
	if len(honoring.calls) != 0 {
		t.Fatalf("sink calls = %d, want 0 on a cancelled context", len(honoring.calls))
	}
}

func TestMarkersFinalStampHelpers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := openTestStore(t)
	sch := NewScheduler(store, &fakeExecutor{})
	agent := "a-1"
	routine := Routine{ID: "r-9", Name: "Hourly", AgentID: &agent, BotID: &agent}

	sink := &markersFinalFakeSink{}
	emitter := MarkerEmitter{Sink: sink}
	sch.markersFinalStampRun(ctx, emitter, routine, "run-1", "running")
	sch.markersFinalStampRun(ctx, emitter, routine, "run-1", "succeeded")
	store.markersFinalStampRoutine(ctx, emitter, "a-1", "created", routine)
	if len(sink.calls) != 3 {
		t.Fatalf("sink calls = %d, want 3 (run, run, routine)", len(sink.calls))
	}
	wantItems := []string{
		"routine-run-event:running:r-9:run-1",
		"routine-run-event:succeeded:r-9:run-1",
		"routine-event:created:r-9",
	}
	for i, want := range wantItems {
		if sink.calls[i].msg.ItemType != want {
			t.Fatalf("call %d itemType = %q, want %q", i, sink.calls[i].msg.ItemType, want)
		}
	}

	// Best-effort: a failing sink and a nil sink never panic and
	// never record a partial stamp beyond the sink's own behavior.
	failing := &markersFinalFakeSink{err: errors.New("down")}
	sch.markersFinalStampRun(ctx, MarkerEmitter{Sink: failing}, routine, "run-2", "failed")
	store.markersFinalStampRoutine(ctx, MarkerEmitter{Sink: failing}, "a-1", "deleted", routine)
	sch.markersFinalStampRun(ctx, MarkerEmitter{}, routine, "run-2", "failed")
	store.markersFinalStampRoutine(ctx, MarkerEmitter{}, "a-1", "deleted", routine)
}
