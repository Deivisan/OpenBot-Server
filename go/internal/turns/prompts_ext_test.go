package turns

import (
	"reflect"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Hermetic tests for the prompts2 user-answer emitter seam
// (prompts_ext.go): the driver Event -> user-answer-turn-completed
// builder and the per-peer fan-out projector. No store, no ACP client,
// no network — the driver carrier (Event.Map answersUser/origin) is
// covered in turns_test.go.

// promptsExtAnswerEvent is one teammate-chain final turn as finishTurn
// emits it: origin agent, answersUser set.
func promptsExtAnswerEvent() Event {
	return Event{
		Type: "turn-completed", AgentID: "a1", ThreadID: "th1", TurnID: "turn1",
		Status: StatusCompleted, Origin: OriginAgent, AnswersUser: true,
	}
}

func TestPromptsExtUserAnswerTurnMap(t *testing.T) {
	want := map[string]any{
		"type":     "user-answer-turn-completed",
		"agentId":  "a1",
		"threadId": "th1",
		"turnId":   "turn1",
		"status":   StatusCompleted,
	}
	got, ok := PromptsExtUserAnswerTurnMap(promptsExtAnswerEvent())
	if !ok {
		t.Fatal("answersUser turn-completed: ok=false, want true")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("map %v, want exactly %v (Bun shape, no botId/origin)", got, want)
	}

	cases := []struct {
		name string
		ev   Event
	}{
		{"quiet", Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", TurnID: "t", Status: StatusCompleted, Quiet: true, AnswersUser: true}},
		{"not answersUser", Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", TurnID: "t", Status: StatusCompleted}},
		{"wrong type", Event{Type: "turn-started", AgentID: "a1", ThreadID: "th1", TurnID: "t", AnswersUser: true}},
		{"missing thread", Event{Type: "turn-completed", AgentID: "a1", TurnID: "t", Status: StatusCompleted, AnswersUser: true}},
		{"missing status", Event{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", TurnID: "t", AnswersUser: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := PromptsExtUserAnswerTurnMap(tc.ev); ok || got != nil {
				t.Fatalf("map %v ok=%v, want nil/false", got, ok)
			}
		})
	}
}

func TestPromptsExtProjectTurnEventForPeer(t *testing.T) {
	// The wire payload the driver Map produces for an answersUser turn.
	payload := promptsExtAnswerEvent().Map()
	capable := teamapi.PeerContext{Capabilities: []string{PromptsExtUserAnswerTurnCapability}}
	plain := teamapi.PeerContext{Capabilities: []string{"pending-prompts-v1"}}

	t.Run("capable peer gets the dedicated event", func(t *testing.T) {
		got := PromptsExtProjectTurnEventForPeer(payload, capable)
		want := map[string]any{
			"type":     "user-answer-turn-completed",
			"agentId":  "a1",
			"threadId": "th1",
			"turnId":   "turn1",
			"status":   StatusCompleted,
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("projected %v, want %v", got, want)
		}
	})

	t.Run("peer without the capability keeps turn-completed", func(t *testing.T) {
		got := PromptsExtProjectTurnEventForPeer(payload, plain)
		if !reflect.DeepEqual(got, payload) {
			t.Fatalf("projected %v, want untouched %v", got, payload)
		}
		if got["type"] != "turn-completed" || got["answersUser"] != true || got["origin"] != "bot" {
			// Wire origin is "bot": the internal OriginAgent sender
			// kind maps to the transport enum {user,routine,bot,unknown}.
			t.Fatalf("untouched payload lost fields: %v", got)
		}
	})

	t.Run("quiet answersUser turn passes through", func(t *testing.T) {
		quiet := promptsExtAnswerEvent()
		quiet.Quiet = true
		out := PromptsExtProjectTurnEventForPeer(quiet.Map(), capable)
		if out["type"] != "turn-completed" {
			t.Fatalf("quiet projected to %v, want turn-completed passthrough", out)
		}
	})

	t.Run("other events pass through", func(t *testing.T) {
		for _, ev := range []Event{
			{Type: "turn-started", AgentID: "a1", ThreadID: "th1", TurnID: "t1", Origin: OriginAgent},
			{Type: "agent_message_chunk", AgentID: "a1", ThreadID: "th1", TurnID: "t1", Text: "hi"},
			{Type: "turn-completed", AgentID: "a1", ThreadID: "th1", TurnID: "t1", Status: StatusCompleted, Origin: OriginUser},
		} {
			p := ev.Map()
			if got := PromptsExtProjectTurnEventForPeer(p, capable); !reflect.DeepEqual(got, p) {
				t.Fatalf("%s projected to %v, want untouched %v", ev.Type, got, p)
			}
		}
	})

	t.Run("malformed identity passes through", func(t *testing.T) {
		broken := map[string]any{
			"type": "turn-completed", "agentId": "a1", "threadId": "th1",
			"turnId": "t1", "status": 42, "answersUser": true,
		}
		if got := PromptsExtProjectTurnEventForPeer(broken, capable); !reflect.DeepEqual(got, broken) {
			t.Fatalf("malformed projected to %v, want untouched", got)
		}
	})

	t.Run("nil payload stays nil", func(t *testing.T) {
		if got := PromptsExtProjectTurnEventForPeer(nil, capable); got != nil {
			t.Fatalf("nil projected to %v", got)
		}
	})
}

func TestPromptsExtCapabilityConstant(t *testing.T) {
	if PromptsExtUserAnswerTurnCapability != "user-answer-turn-v1" {
		t.Fatalf("capability %q, want user-answer-turn-v1", PromptsExtUserAnswerTurnCapability)
	}
	if PromptsExtUserAnswerTurnCapability != teamapi.ConvExtUserAnswerTurnCapability {
		t.Fatal("capability constant drifted from teamapi.ConvExtUserAnswerTurnCapability")
	}
}
