package teamapi

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// promptsFinalHold builds a question hold whose RawInput is the
// decoded ask_user argument object (what registerPending stores for
// a toolCall with an object rawInput).
func promptsFinalHold() *acp.PendingRequest {
	raw := map[string]any{
		"questions": []any{
			map[string]any{
				"question":    "Which package manager?",
				"detail":      "Pick for the new service.",
				"multiSelect": true,
				"options":     []any{map[string]any{"label": "npm"}, map[string]any{"label": "bun"}},
			},
		},
	}
	hold := questionHold("42", "a1")
	hold.RawInput = raw
	return hold
}

func promptsFinalPeers() (none, detailOnly, multiOnly, both PeerContext) {
	return PeerContext{Capabilities: []string{"something-else-v1"}},
		PeerContext{Capabilities: []string{PromptsFinalPromptDetailCapability}},
		PeerContext{Capabilities: []string{PromptsFinalPromptMultiSelectCapability}},
		PeerContext{Capabilities: []string{PromptsFinalPromptDetailCapability, PromptsFinalPromptMultiSelectCapability}}
}

func promptsFinalWireQuestion(t *testing.T, wire map[string]any) map[string]any {
	t.Helper()
	questions, ok := wire["questions"].([]map[string]any)
	if !ok || len(questions) != 1 {
		t.Fatalf("wire questions = %#v, want one", wire["questions"])
	}
	return questions[0]
}

func TestPromptsFinalWirePendingPromptForPeer(t *testing.T) {
	none, detailOnly, multiOnly, both := promptsFinalPeers()
	hold := promptsFinalHold()

	t.Run("capability matrix", func(t *testing.T) {
		cases := []struct {
			name       string
			peer       PeerContext
			wantDetail string
			wantMulti  bool
		}{
			{"neither", none, "", false},
			{"detail only", detailOnly, "Pick for the new service.", false},
			{"multi only", multiOnly, "", true},
			{"both", both, "Pick for the new service.", true},
			{"zero peer", PeerContext{}, "", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				question := promptsFinalWireQuestion(t, PromptsFinalWirePendingPromptForPeer(hold, tc.peer))
				detail, present := question["detail"]
				if tc.wantDetail == "" && present {
					t.Errorf("detail = %v, want absent", detail)
				}
				if tc.wantDetail != "" && detail != tc.wantDetail {
					t.Errorf("detail = %v, want %q", detail, tc.wantDetail)
				}
				if question["multiSelect"] != tc.wantMulti {
					t.Errorf("multiSelect = %v, want %v", question["multiSelect"], tc.wantMulti)
				}
			})
		}
	})

	t.Run("no parsed question stays stripped for capable peers", func(t *testing.T) {
		plain := questionHold("43", "a1")
		question := promptsFinalWireQuestion(t, PromptsFinalWirePendingPromptForPeer(plain, both))
		if _, present := question["detail"]; present || question["multiSelect"] != false {
			t.Errorf("plain question = %#v, want stripped (no fabricated producer)", question)
		}
	})

	t.Run("single-select parsed question never gains multiSelect", func(t *testing.T) {
		single := questionHold("44", "a1")
		single.RawInput = map[string]any{"questions": []any{map[string]any{"question": "One?", "detail": "ctx"}}}
		question := promptsFinalWireQuestion(t, PromptsFinalWirePendingPromptForPeer(single, both))
		if question["detail"] != "ctx" || question["multiSelect"] != false {
			t.Errorf("single question = %#v, want detail ctx + multi false", question)
		}
	})

	t.Run("long detail is sliced to the contract bound", func(t *testing.T) {
		long := questionHold("45", "a1")
		long.RawInput = map[string]any{"questions": []any{map[string]any{"question": "One?", "detail": strings.Repeat("x", convExtPromptDetailMaxUTF16+50)}}}
		question := promptsFinalWireQuestion(t, PromptsFinalWirePendingPromptForPeer(long, both))
		detail, _ := question["detail"].(string)
		if utf16Len(detail) != convExtPromptDetailMaxUTF16 {
			t.Errorf("detail units = %d, want %d", utf16Len(detail), convExtPromptDetailMaxUTF16)
		}
	})

	t.Run("nil hold", func(t *testing.T) {
		if got := PromptsFinalWirePendingPromptForPeer(nil, both); got != nil {
			t.Errorf("nil hold wire = %v, want nil", got)
		}
	})
}

func TestPromptsFinalPromptSourceFeedsExistingProjectors(t *testing.T) {
	hold := promptsFinalHold()
	source, ok := PromptsFinalPromptSource(hold)
	if !ok {
		t.Fatalf("source ok = false, want producer found")
	}
	if source["agentId"] != "a1" || source["threadId"] != "th1" || source["turnId"] != "turn1" {
		t.Errorf("source identity = %#v", source)
	}
	if source["requestId"] != float64(42) {
		t.Errorf("source requestId = %#v, want numeric 42 (decoded hold id)", source["requestId"])
	}
	questions, _ := source["questions"].([]any)
	if len(questions) != 1 {
		t.Fatalf("source questions = %#v, want 1", source["questions"])
	}
	first, _ := questions[0].(map[string]any)
	if first["id"] != hold.QuestionID || first["detail"] != "Pick for the new service." || first["multiSelect"] != true {
		t.Errorf("source question = %#v, want wire id + detail + multi", first)
	}

	// The stripped wire + this source through the prompts2 combined
	// projector lands both fields for a capable peer.
	_, detailOnly, _, both := promptsFinalPeers()
	ev := WirePendingPrompt(hold)
	ev["type"] = "prompt"
	encoded, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal stripped wire: %v", err)
	}
	out, err := PromptsExtWithPromptProjectionsForPeer(string(encoded), source, both)
	if err != nil {
		t.Fatalf("combined projector: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("decode projected: %v", err)
	}
	projected, _ := decoded["questions"].([]any)[0].(map[string]any)
	if projected["detail"] != "Pick for the new service." || projected["multiSelect"] != true {
		t.Errorf("projected question = %#v, want detail + multi", projected)
	}

	// Detail-only peer through the same path: detail lands, multi
	// stays stripped.
	out, err = PromptsExtWithPromptProjectionsForPeer(string(encoded), source, detailOnly)
	if err != nil {
		t.Fatalf("detail-only projector: %v", err)
	}
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("decode detail-only: %v", err)
	}
	projected, _ = decoded["questions"].([]any)[0].(map[string]any)
	if projected["detail"] != "Pick for the new service." {
		t.Errorf("detail-only question = %#v, want detail", projected)
	}
	if _, present := projected["multiSelect"]; present && projected["multiSelect"] == true {
		t.Errorf("detail-only question = %#v, want multiSelect not true", projected)
	}

	if src, ok := PromptsFinalPromptSource(nil); ok || src != nil {
		t.Errorf("nil source = %v,%v, want nil,false", src, ok)
	}
	plain := questionHold("46", "a1")
	if src, ok := PromptsFinalPromptSource(plain); ok || src != nil {
		t.Errorf("plain source = %v,%v, want nil,false", src, ok)
	}
}

func TestPromptsFinalProjectPendingPromptEventForPeer(t *testing.T) {
	none, _, _, both := promptsFinalPeers()
	hold := promptsFinalHold()
	project := PromptsFinalProjectPendingPromptEventForPeer(hold)

	payload := WirePendingPrompt(hold)
	payload["type"] = "prompt"
	// Simulate a payload that arrived carrying the fields: incapable
	// peers must be normalized back to the stripped shape.
	payload["questions"].([]map[string]any)[0]["detail"] = "stale"
	payload["questions"].([]map[string]any)[0]["multiSelect"] = true
	// The event projector expects the decoded-tree shape ([]any).
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode payload: %v", err)
	}

	capable := project(decoded, both)
	capQuestion := capable["questions"].([]any)[0].(map[string]any)
	if capQuestion["detail"] != "Pick for the new service." || capQuestion["multiSelect"] != true {
		t.Errorf("capable question = %#v, want parsed detail+multi", capQuestion)
	}

	stripped := project(decoded, none)
	strQuestion := stripped["questions"].([]any)[0].(map[string]any)
	if _, present := strQuestion["detail"]; present || strQuestion["multiSelect"] != false {
		t.Errorf("incapable question = %#v, want stripped", strQuestion)
	}

	// Input untouched by either projection.
	origQuestion := decoded["questions"].([]any)[0].(map[string]any)
	if origQuestion["detail"] != "stale" || origQuestion["multiSelect"] != true {
		t.Errorf("input mutated: %#v", origQuestion)
	}

	if got := project(nil, both); got != nil {
		t.Errorf("nil payload = %v, want nil", got)
	}
	other := map[string]any{"type": "turn-completed"}
	if got := project(other, both); !reflect.DeepEqual(got, other) {
		t.Errorf("questionless payload = %#v, want untouched", got)
	}
}

func TestPromptsFinalCapabilitiesMatrix(t *testing.T) {
	newRouter := func() *Router { return NewRouter(newFakeStore(), "test") }
	announcedState := func(router *Router) map[string]bool {
		state := map[string]bool{}
		for _, def := range router.defs {
			state[def.Name] = def.Announced
		}
		return state
	}

	t.Run("no flags announces nothing but ensures defs", func(t *testing.T) {
		router := newRouter()
		got := router.WithPromptsFinalCapabilities(PromptsFinalDeps{})
		if len(got) != 0 {
			t.Fatalf("announced = %v, want none", got)
		}
		state := announcedState(router)
		if state[PromptsFinalPromptDetailCapability] || state[PromptsFinalPromptMultiSelectCapability] {
			t.Errorf("state = %v, want both unannounced", state)
		}
		if err := router.Validate(); err != nil {
			t.Errorf("Validate: %v", err)
		}
	})

	t.Run("detail only", func(t *testing.T) {
		router := newRouter()
		got := router.WithPromptsFinalCapabilities(PromptsFinalDeps{DetailProjector: true})
		if !reflect.DeepEqual(got, []string{PromptsFinalPromptDetailCapability}) {
			t.Fatalf("announced = %v, want [prompt-detail-v1]", got)
		}
		caps := router.Capabilities()
		if !promptsFinalContains(caps, PromptsFinalPromptDetailCapability) || promptsFinalContains(caps, PromptsFinalPromptMultiSelectCapability) {
			t.Errorf("Capabilities = %v, want only detail announced", caps)
		}
	})

	t.Run("both flags announced and idempotent", func(t *testing.T) {
		router := newRouter()
		deps := PromptsFinalDeps{DetailProjector: true, MultiSelectProjector: true}
		want := []string{PromptsFinalPromptDetailCapability, PromptsFinalPromptMultiSelectCapability}
		if got := router.WithPromptsFinalCapabilities(deps); !reflect.DeepEqual(got, want) {
			t.Fatalf("announced = %v, want %v", got, want)
		}
		if got := router.WithPromptsFinalCapabilities(deps); !reflect.DeepEqual(got, want) {
			t.Errorf("second call announced = %v, want %v again", got, want)
		}
		if err := router.Validate(); err != nil {
			t.Errorf("Validate: %v", err)
		}
	})
}

func promptsFinalContains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}
