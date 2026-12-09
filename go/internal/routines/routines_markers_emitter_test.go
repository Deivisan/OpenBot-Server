package routines

import (
	"strings"
	"testing"
)

// Hermetic tests for the marker builders (routines_markers_emitter.go):
// pure value builders, no store, no network.

func strPtr(value string) *string { return &value }

func TestRoutineMarkerMessage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		action   string
		routine  Routine
		wantItem string
		wantText string
		wantOK   bool
	}{
		{name: "created", action: "created", routine: Routine{ID: "r-1", Name: "Morning run"}, wantItem: "routine-event:created:r-1", wantText: "Morning run", wantOK: true},
		{name: "updated", action: "updated", routine: Routine{ID: "r-1", Name: "Morning run"}, wantItem: "routine-event:updated:r-1", wantText: "Morning run", wantOK: true},
		{name: "deleted", action: "deleted", routine: Routine{ID: "r-1", Name: "Morning run"}, wantItem: "routine-event:deleted:r-1", wantText: "Morning run", wantOK: true},
		{name: "unknown action", action: "paused", routine: Routine{ID: "r-1", Name: "x"}, wantOK: false},
		{name: "empty action", action: "", routine: Routine{ID: "r-1", Name: "x"}, wantOK: false},
		{name: "empty id", action: "created", routine: Routine{ID: "", Name: "x"}, wantOK: false},
		{name: "id over identifier limit", action: "created", routine: Routine{ID: strings.Repeat("a", 129), Name: "x"}, wantOK: false},
		{name: "id at limit but itemType over", action: "created", routine: Routine{ID: strings.Repeat("a", 128), Name: "x"}, wantOK: false},
		{name: "astral id counts utf16 twice", action: "created", routine: Routine{ID: strings.Repeat("😀", 65), Name: "x"}, wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := RoutineMarkerMessage(tt.action, tt.routine)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v (msg %+v)", ok, tt.wantOK, got)
			}
			if !ok {
				return
			}
			if got.ItemType != tt.wantItem || got.Text != tt.wantText {
				t.Errorf("msg = %+v, want itemType %q text %q", got, tt.wantItem, tt.wantText)
			}
			if got.Author != "system" || got.Source != "system" || got.Status != "completed" {
				t.Errorf("envelope = %q/%q/%q, want system/system/completed", got.Author, got.Source, got.Status)
			}
		})
	}
}

func TestRoutineRunMarkerMessage(t *testing.T) {
	t.Parallel()
	runWith := func(status *string) RoutineRun {
		return RoutineRun{
			ID:          "run-9",
			RoutineID:   strPtr("r-1"),
			RoutineName: strPtr("Morning run"),
			Status:      status,
		}
	}
	tests := []struct {
		name     string
		run      RoutineRun
		wantItem string
		wantOK   bool
	}{
		{"running", runWith(strPtr("running")), "routine-run-event:running:r-1:run-9", true},
		{"needs-attention", runWith(strPtr("needs-attention")), "routine-run-event:needs-attention:r-1:run-9", true},
		{"succeeded", runWith(strPtr("succeeded")), "routine-run-event:succeeded:r-1:run-9", true},
		{"failed", runWith(strPtr("failed")), "routine-run-event:failed:r-1:run-9", true},
		{"interrupted", runWith(strPtr("interrupted")), "routine-run-event:interrupted:r-1:run-9", true},
		{"cancelled", runWith(strPtr("cancelled")), "routine-run-event:cancelled:r-1:run-9", true},
		{"queued never stamps", runWith(strPtr("queued")), "", false},
		{"unknown status", runWith(strPtr("exploded")), "", false},
		{"nil status", runWith(nil), "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := RoutineRunMarkerMessage(tt.run)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v (msg %+v)", ok, tt.wantOK, got)
			}
			if !ok {
				return
			}
			if got.ItemType != tt.wantItem {
				t.Errorf("itemType = %q, want %q", got.ItemType, tt.wantItem)
			}
			if got.Text != "Morning run" || got.Author != "system" || got.Source != "system" || got.Status != "completed" {
				t.Errorf("msg = %+v, want text/envelope of a system completed marker", got)
			}
			if !IsMarkerRunStatus(*tt.run.Status) {
				t.Errorf("IsMarkerRunStatus(%q) = false, want true", *tt.run.Status)
			}
		})
	}

	// Missing routine id / run id / name never stamp.
	mutations := []struct {
		name string
		run  RoutineRun
	}{
		{"nil routine id", RoutineRun{ID: "run-9", RoutineName: strPtr("x"), Status: strPtr("running")}},
		{"nil routine name", RoutineRun{ID: "run-9", RoutineID: strPtr("r-1"), Status: strPtr("running")}},
		{"empty run id", RoutineRun{ID: "", RoutineID: strPtr("r-1"), RoutineName: strPtr("x"), Status: strPtr("running")}},
		{"empty routine id", RoutineRun{ID: "run-9", RoutineID: strPtr(""), RoutineName: strPtr("x"), Status: strPtr("running")}},
	}
	for _, tt := range mutations {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got, ok := RoutineRunMarkerMessage(tt.run); ok {
				t.Errorf("ok = true (%+v), want false", got)
			}
		})
	}
	if IsMarkerRunStatus("queued") || IsMarkerRunStatus("") {
		t.Error("IsMarkerRunStatus must reject queued and empty")
	}
}
