package acp

import "testing"

func TestFinalTextTracker(t *testing.T) {
	for _, tt := range []struct {
		name  string
		steps func(*finalTextTracker)
		want  string
	}{
		{
			name: "no tool call keeps the full reply",
			steps: func(tracker *finalTextTracker) {
				tracker.message("only answer")
			},
			want: "only answer",
		},
		{
			name: "narration before the last tool is dropped",
			steps: func(tracker *finalTextTracker) {
				tracker.message("I'll start by checking the workspace.")
				tracker.toolCall(ToolCallSessionUpdate, "pending")
				tracker.message("The report.")
			},
			want: "The report.",
		},
		{
			name: "the last tool call wins",
			steps: func(tracker *finalTextTracker) {
				tracker.message("narration one")
				tracker.toolCall(ToolCallSessionUpdate, "pending")
				tracker.message("partial work")
				tracker.toolCall(ToolCallSessionUpdate, "pending")
				tracker.message("final report")
			},
			want: "final report",
		},
		{
			name: "a tool call without an answer falls back to the last segment",
			steps: func(tracker *finalTextTracker) {
				tracker.message("done")
				tracker.toolCall(ToolCallSessionUpdate, "pending")
			},
			want: "done",
		},
		{
			name: "a late completion update never erases the answer",
			steps: func(tracker *finalTextTracker) {
				tracker.message("I'll start by checking the helper script.")
				tracker.toolCall(ToolCallSessionUpdate, "pending")
				tracker.message("The report.")
				tracker.toolCall(ToolCallUpdateSessionUpdate, "completed")
			},
			want: "The report.",
		},
		{
			name: "in-progress updates open a segment like a start",
			steps: func(tracker *finalTextTracker) {
				tracker.message("narration")
				tracker.toolCall(ToolCallUpdateSessionUpdate, "in_progress")
				tracker.message("answer")
				tracker.toolCall(ToolCallUpdateSessionUpdate, "failed")
			},
			want: "answer",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var tracker finalTextTracker
			tt.steps(&tracker)
			if got := tracker.finalText(); got != tt.want {
				t.Fatalf("finalText() = %q, want %q", got, tt.want)
			}
		})
	}
	var tracker finalTextTracker
	tracker.message("first")
	tracker.toolCall(ToolCallSessionUpdate, "pending")
	tracker.message("second")
	tracker.reset()
	if got := tracker.finalText(); got != "" {
		t.Fatalf("reset left %q", got)
	}
}
