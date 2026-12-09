package remote

import (
	"maps"
	"reflect"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
)

// TestFeedbackWireProjectorSignature pins the compositor to the
// EmitMapForPeers project signature so the coordinator wiring is a
// one-line swap with no adapter left to write.
func TestFeedbackWireProjectorSignature(t *testing.T) {
	t.Parallel()
	var project func(map[string]any, teamapi.PeerContext) map[string]any = FeedbackWireProjectTurnEventForPeer
	if project == nil {
		t.Fatal("FeedbackWireProjectTurnEventForPeer does not have the EmitMapForPeers signature")
	}
}

// TestFeedbackWireProjectTurnEventForPeer exercises the composition
// order decided from the Bun broadcast (team-api-server.ts:2359
// quiet arm first, :2394 user-answer arm requiring !quiet):
// quiet-capable peers get quiet-turn-completed (quiet wins over
// user-answer when both flags and caps are present), quiet drops
// are terminal (never a passthrough leak), loud answersUser turns
// become user-answer-turn-completed for capable peers, and
// everything else passes through unchanged.
func TestFeedbackWireProjectTurnEventForPeer(t *testing.T) {
	t.Parallel()

	quietPeer := teamapi.PeerContext{SessionID: "s1", Capabilities: []string{teamapi.QuietTurnCapability}}
	answerPeer := teamapi.PeerContext{SessionID: "s2", Capabilities: []string{turns.PromptsExtUserAnswerTurnCapability}}
	bothPeer := teamapi.PeerContext{SessionID: "s3", Capabilities: []string{
		teamapi.QuietTurnCapability, turns.PromptsExtUserAnswerTurnCapability,
	}}
	plainPeer := teamapi.PeerContext{SessionID: "s4"}

	quietTurn := func() map[string]any {
		return map[string]any{
			"type": "turn-completed", "agentId": "a1", "threadId": "th1",
			"turnId": "tu1", "status": "completed", "quiet": true, "origin": "routine",
		}
	}
	quietAnswers := func() map[string]any {
		m := quietTurn()
		m["answersUser"] = true
		return m
	}
	loudAnswers := func() map[string]any {
		return map[string]any{
			"type": "turn-completed", "agentId": "a1", "threadId": "th1",
			"turnId": "tu1", "status": "completed", "answersUser": true, "origin": "agent",
		}
	}
	loudPlain := func() map[string]any {
		return map[string]any{
			"type": "turn-completed", "agentId": "a1", "threadId": "th1",
			"turnId": "tu1", "status": "completed",
		}
	}

	tests := []struct {
		name    string
		payload map[string]any
		peer    teamapi.PeerContext
		want    map[string]any // nil means drop
	}{
		{
			name:    "quiet to capable peer becomes quiet-turn-completed",
			payload: quietTurn(),
			peer:    quietPeer,
			want: map[string]any{
				"type": "quiet-turn-completed", "agentId": "a1", "threadId": "th1",
				"turnId": "tu1", "status": "completed", "origin": "routine",
			},
		},
		{
			name:    "quiet+answersUser with both caps: quiet arm wins (Bun order)",
			payload: quietAnswers(),
			peer:    bothPeer,
			want: map[string]any{
				"type": "quiet-turn-completed", "agentId": "a1", "threadId": "th1",
				"turnId": "tu1", "status": "completed", "origin": "routine",
			},
		},
		{
			name:    "quiet to plain peer drops",
			payload: quietTurn(),
			peer:    plainPeer,
			want:    nil,
		},
		{
			name:    "quiet to user-answer-only peer drops (no passthrough leak, no user-answer event)",
			payload: quietAnswers(),
			peer:    answerPeer,
			want:    nil,
		},
		{
			name:    "incomplete quiet drops even for both-caps peer",
			payload: map[string]any{"type": "turn-completed", "agentId": "a1", "quiet": true, "answersUser": true},
			peer:    bothPeer,
			want:    nil,
		},
		{
			name:    "loud answersUser to capable peer becomes user-answer-turn-completed",
			payload: loudAnswers(),
			peer:    answerPeer,
			want: map[string]any{
				"type": "user-answer-turn-completed", "agentId": "a1",
				"threadId": "th1", "turnId": "tu1", "status": "completed",
			},
		},
		{
			name:    "loud answersUser to plain peer passes through unchanged",
			payload: loudAnswers(),
			peer:    plainPeer,
			want:    loudAnswers(),
		},
		{
			name:    "loud answersUser to quiet-only peer passes through unchanged",
			payload: loudAnswers(),
			peer:    quietPeer,
			want:    loudAnswers(),
		},
		{
			name:    "loud plain turn passes through for both-caps peer",
			payload: loudPlain(),
			peer:    bothPeer,
			want:    loudPlain(),
		},
		{
			name:    "other event type passes through untouched",
			payload: map[string]any{"type": "turn-started", "agentId": "a1", "quiet": true},
			peer:    bothPeer,
			want:    map[string]any{"type": "turn-started", "agentId": "a1", "quiet": true},
		},
		{
			name:    "nil payload drops for capable peer",
			payload: nil,
			peer:    bothPeer,
			want:    nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// Snapshot the input: projection must never mutate the
			// caller's payload in place (EmitMapForPeers already
			// deep-copies per peer; this pins it for direct callers).
			before := maps.Clone(tt.payload)
			got := FeedbackWireProjectTurnEventForPeer(tt.payload, tt.peer)
			if tt.payload != nil && !reflect.DeepEqual(tt.payload, before) {
				t.Fatalf("input payload mutated: before %v, after %v", before, tt.payload)
			}
			if tt.want == nil {
				if got != nil {
					t.Fatalf("projected = %v, want nil (drop)", got)
				}
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("projected = %v, want %v", got, tt.want)
			}
		})
	}
}
