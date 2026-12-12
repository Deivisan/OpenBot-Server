package acp

import "testing"

func TestFinalTextTracker(t *testing.T) {
	for _, tt := range []struct {
		name  string
		steps func(*finalTextTracker)
		want  string
		ok    bool
	}{
		{
			name: "no tool call keeps the full reply",
			steps: func(tracker *finalTextTracker) {
				tracker.message("only answer")
			},
			want: "only answer", ok: true,
		},
		{
			name: "narration before the last tool is dropped",
			steps: func(tracker *finalTextTracker) {
				tracker.message("I'll start by checking the workspace.")
				tracker.toolCall(ToolCallSessionUpdate, "pending", "sh-1")
				tracker.message("The report.")
			},
			want: "The report.", ok: true,
		},
		{
			name: "the last tool call wins",
			steps: func(tracker *finalTextTracker) {
				tracker.message("narration one")
				tracker.toolCall(ToolCallSessionUpdate, "pending", "sh-1")
				tracker.message("partial work")
				tracker.toolCall(ToolCallSessionUpdate, "pending", "sh-2")
				tracker.message("final report")
			},
			want: "final report", ok: true,
		},
		{
			name: "a repeated update for the same tool never truncates the answer",
			steps: func(tracker *finalTextTracker) {
				tracker.message("narration")
				tracker.toolCall(ToolCallSessionUpdate, "pending", "sh-1")
				tracker.message("The report is ")
				tracker.toolCall(ToolCallUpdateSessionUpdate, "in_progress", "sh-1")
				tracker.message("complete.")
			},
			want: "The report is complete.", ok: true,
		},
		{
			name: "a tool call without an answer reports nothing",
			steps: func(tracker *finalTextTracker) {
				tracker.message("Checking the calendar.")
				tracker.toolCall(ToolCallSessionUpdate, "pending", "sh-1")
			},
			want: "", ok: false,
		},
		{
			name: "narration and no text at all reports nothing",
			steps: func(tracker *finalTextTracker) {
				tracker.toolCall(ToolCallSessionUpdate, "pending", "sh-1")
			},
			want: "", ok: false,
		},
		{
			name: "an answer after a tool survives a trailing tool call",
			steps: func(tracker *finalTextTracker) {
				tracker.toolCall(ToolCallSessionUpdate, "pending", "sh-1")
				tracker.message("The report.")
				tracker.toolCall(ToolCallSessionUpdate, "pending", "sh-2")
			},
			want: "The report.", ok: true,
		},
		{
			name: "a late completion never erases the answer",
			steps: func(tracker *finalTextTracker) {
				tracker.message("I'll start by checking the helper script.")
				tracker.toolCall(ToolCallSessionUpdate, "pending", "sh-1")
				tracker.message("The report.")
				tracker.toolCall(ToolCallUpdateSessionUpdate, "completed", "sh-1")
			},
			want: "The report.", ok: true,
		},
		{
			name: "in-progress updates open a segment like a start",
			steps: func(tracker *finalTextTracker) {
				tracker.message("narration")
				tracker.toolCall(ToolCallUpdateSessionUpdate, "in_progress", "sh-1")
				tracker.message("answer")
				tracker.toolCall(ToolCallUpdateSessionUpdate, "failed", "sh-1")
			},
			want: "answer", ok: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var tracker finalTextTracker
			tt.steps(&tracker)
			got, ok := tracker.answer()
			if got != tt.want || ok != tt.ok {
				t.Fatalf("answer() = %q, %v; want %q, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
	var tracker finalTextTracker
	tracker.message("first")
	tracker.toolCall(ToolCallSessionUpdate, "pending", "sh-1")
	tracker.message("second")
	tracker.reset()
	if got, ok := tracker.answer(); got != "" || ok {
		t.Fatalf("reset left %q, %v", got, ok)
	}
}
