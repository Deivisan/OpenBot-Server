package teamapi

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

// queueHoldPeer builds a peer claiming exactly caps (a nil caps list
// is the local-socket shape).
func queueHoldPeer(caps []string) PeerContext {
	return PeerContext{SessionID: "s1", MemberID: "m1", Protocol: 10, Capabilities: caps}
}

func TestQueueHoldForPeer(t *testing.T) {
	restart := map[string]any{"reason": "provider-restart", "provider": "claude"}
	signIn := map[string]any{"reason": "sign-in", "provider": "opencode"}
	tests := []struct {
		name string
		hold any
		peer PeerContext
		want bool
	}{
		{"local peer keeps provider-restart", restart, queueHoldPeer(nil), true},
		{"queue-hold peer keeps provider-restart", restart, queueHoldPeer([]string{QueueHoldCapability}), true},
		{"peer without queue-hold drops provider-restart", restart, queueHoldPeer([]string{}), false},
		{"sign-in-only peer drops provider-restart", restart, queueHoldPeer([]string{QueueHoldSignInCapability}), false},
		{"both capabilities keep sign-in", signIn, queueHoldPeer([]string{QueueHoldCapability, QueueHoldSignInCapability}), true},
		{"queue-hold-only peer drops sign-in", signIn, queueHoldPeer([]string{QueueHoldCapability}), false},
		{"local peer keeps sign-in", signIn, queueHoldPeer(nil), true},
		{"channel-task hold never leaves the host", map[string]any{"reason": "channel-task", "channelId": "c1", "channelName": "Launch room", "agentId": "a1"}, queueHoldPeer([]string{QueueHoldCapability, QueueHoldSignInCapability}), false},
		{"unknown reason drops", map[string]any{"reason": "provider-limit", "provider": "claude"}, queueHoldPeer([]string{QueueHoldCapability, QueueHoldSignInCapability}), false},
		{"invalid provider drops", map[string]any{"reason": "provider-restart", "provider": "OpenCode"}, queueHoldPeer([]string{QueueHoldCapability}), false},
		{"empty provider drops", map[string]any{"reason": "provider-restart", "provider": ""}, queueHoldPeer([]string{QueueHoldCapability}), false},
		{"non-string provider drops", map[string]any{"reason": "provider-restart", "provider": 7}, queueHoldPeer([]string{QueueHoldCapability}), false},
		{"overlong provider drops", map[string]any{"reason": "provider-restart", "provider": "a12345678901234567890123456789012345678901234567890123456789012345"}, queueHoldPeer([]string{QueueHoldCapability}), false},
		{"nil hold drops", nil, queueHoldPeer(nil), false},
		{"non-map hold drops", "sign-in", queueHoldPeer(nil), false},
	}
	for _, tc := range tests {
		got, ok := QueueHoldForPeer(tc.hold, tc.peer)
		if ok != tc.want {
			t.Errorf("%s: ok = %v, want %v", tc.name, ok, tc.want)
			continue
		}
		if ok && tc.want {
			want, _ := tc.hold.(map[string]any)
			if got["reason"] != want["reason"] || got["provider"] != want["provider"] || len(got) != 2 {
				t.Errorf("%s: projected = %v, want exactly {reason, provider} of %v", tc.name, got, want)
			}
		}
		if !ok && got != nil {
			t.Errorf("%s: dropped hold projected %v, want nil", tc.name, got)
		}
	}
}

func TestWireTaskHoldForPeer(t *testing.T) {
	if got := WireTaskHoldForPeer("sign-in", queueHoldPeer([]string{})); got != "agent-busy" {
		t.Errorf("sign-in without the capability = %v, want agent-busy", got)
	}
	if got := WireTaskHoldForPeer("sign-in", queueHoldPeer([]string{QueueHoldSignInCapability})); got != "sign-in" {
		t.Errorf("sign-in with the capability = %v, want sign-in", got)
	}
	if got := WireTaskHoldForPeer("sign-in", queueHoldPeer(nil)); got != "sign-in" {
		t.Errorf("sign-in for the local peer = %v, want sign-in", got)
	}
	if got := WireTaskHoldForPeer("agent-busy", queueHoldPeer([]string{})); got != "agent-busy" {
		t.Errorf("agent-busy = %v, want agent-busy", got)
	}
	if got := WireTaskHoldForPeer(nil, queueHoldPeer([]string{})); got != nil {
		t.Errorf("nil hold = %v, want nil", got)
	}
}

// queueHoldSnapshotShape stands in for queue.Snapshot (the struct the
// queue/edit handler actually answers).
type queueHoldSnapshotShape struct {
	AgentID    string `json:"agentId"`
	Deliveries []any  `json:"deliveries"`
	Hold       any    `json:"hold,omitempty"`
}

func TestApplyQueueHoldForPeer(t *testing.T) {
	held := queueHoldSnapshotShape{
		AgentID:    "a1",
		Deliveries: []any{},
		Hold:       map[string]any{"reason": "provider-restart", "provider": "opencode"},
	}
	dropped := ApplyQueueHoldForPeer(held, queueHoldPeer([]string{}))
	m, ok := dropped.(map[string]any)
	if !ok {
		t.Fatalf("dropped body type = %T, want decoded map", dropped)
	}
	if _, present := m["hold"]; present {
		t.Errorf("hold present for a peer without queue-hold-v1: %v", m["hold"])
	}
	if m["agentId"] != "a1" {
		t.Errorf("agentId = %v, want a1", m["agentId"])
	}

	kept := ApplyQueueHoldForPeer(held, queueHoldPeer([]string{QueueHoldCapability}))
	m, ok = kept.(map[string]any)
	if !ok {
		t.Fatalf("kept body type = %T, want decoded map", kept)
	}
	hold, _ := m["hold"].(map[string]any)
	if hold["reason"] != "provider-restart" || hold["provider"] != "opencode" {
		t.Errorf("kept hold = %v, want provider-restart/opencode", m["hold"])
	}

	plain := queueHoldSnapshotShape{AgentID: "a1", Deliveries: []any{}}
	if got := ApplyQueueHoldForPeer(plain, queueHoldPeer([]string{})); !reflect.DeepEqual(got, any(plain)) {
		t.Errorf("hold-less body changed type/value: %T %v", got, got)
	}
	if got := ApplyQueueHoldForPeer(nil, queueHoldPeer(nil)); got != nil {
		t.Errorf("nil body = %v, want nil", got)
	}
}

func TestWireQueueChangedForPeer(t *testing.T) {
	event := map[string]any{
		"type": "queue-changed",
		"snapshot": map[string]any{
			"agentId": "a1",
			"hold":    map[string]any{"reason": "sign-in", "provider": "codex"},
		},
	}
	gated := WireQueueChangedForPeer(event, queueHoldPeer([]string{QueueHoldCapability}))
	m, ok := gated.(map[string]any)
	if !ok {
		t.Fatalf("gated event type = %T, want decoded map", gated)
	}
	snapshot, _ := m["snapshot"].(map[string]any)
	if _, present := snapshot["hold"]; present {
		t.Error("sign-in hold present for a peer without queue-hold-sign-in-v1")
	}

	kept := WireQueueChangedForPeer(event, queueHoldPeer([]string{QueueHoldCapability, QueueHoldSignInCapability}))
	m, _ = kept.(map[string]any)
	snapshot, _ = m["snapshot"].(map[string]any)
	if _, present := snapshot["hold"]; !present {
		t.Error("sign-in hold dropped for a peer with both capabilities")
	}

	other := map[string]any{"type": "skills-changed", "snapshot": map[string]any{"hold": map[string]any{"reason": "sign-in", "provider": "codex"}}}
	if got := WireQueueChangedForPeer(other, queueHoldPeer([]string{})); !reflect.DeepEqual(got, any(other)) {
		t.Errorf("non-queue event changed: %v", got)
	}
}

// TestWithQueueHoldGateWrapsQueueEdit installs a stub queue/edit
// handler (the shape WithTurnDriver would set), attaches the gate,
// and checks the wire answers: hold stripped for a peer without
// queue-hold-v1, kept for one with it, errors untouched, and both
// capabilities unannounced with the router still valid.
func TestWithQueueHoldGateWrapsQueueEdit(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")

	var stubHold any
	var stubErr error
	stub := func(ctx context.Context, req Request) (Result, error) {
		if stubErr != nil {
			return Result{}, stubErr
		}
		return Result{Status: 200, Body: map[string]any{
			"agentId":    "a1",
			"deliveries": []any{},
			"hold":       stubHold,
		}}, nil
	}
	router.mu.Lock()
	for i := range router.routes {
		if router.routes[i].Pattern == queueHoldEditPattern {
			router.routes[i].Handler = stub
		}
	}
	router.mu.Unlock()

	router.WithQueueHoldGate()
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithQueueHoldGate: %v", err)
	}
	for _, name := range []string{QueueHoldCapability, QueueHoldSignInCapability} {
		for _, announced := range router.Capabilities() {
			if announced == name {
				t.Errorf("capability %q announced without a producer", name)
			}
		}
		found := false
		for _, def := range router.defs {
			if def.Name == name {
				found = true
				if def.Announced {
					t.Errorf("def %q marked announced", name)
				}
			}
		}
		if !found {
			t.Errorf("manifest def %q missing after attach", name)
		}
	}

	restart := map[string]any{"reason": "provider-restart", "provider": "opencode"}
	dispatch := func(peer PeerContext) Result {
		return router.DispatchPeer(context.Background(), "POST", "/v1/agents/a1/queue/edit", peer, json.RawMessage(`{}`))
	}
	bodyMap := func(res Result) map[string]any {
		t.Helper()
		encoded, err := json.Marshal(res.Body)
		if err != nil {
			t.Fatalf("marshal result body: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(encoded, &m); err != nil {
			t.Fatalf("unmarshal result body: %v", err)
		}
		return m
	}

	stubHold = restart
	res := dispatch(queueHoldPeer([]string{"queue-edit-v1"}))
	if res.Status != 200 {
		t.Fatalf("status without queue-hold-v1 = %d, want 200", res.Status)
	}
	if _, present := bodyMap(res)["hold"]; present {
		t.Error("hold leaked to a peer without queue-hold-v1")
	}

	res = dispatch(queueHoldPeer([]string{"queue-edit-v1", QueueHoldCapability}))
	if res.Status != 200 {
		t.Fatalf("status with queue-hold-v1 = %d, want 200", res.Status)
	}
	hold, _ := bodyMap(res)["hold"].(map[string]any)
	if hold["reason"] != "provider-restart" || hold["provider"] != "opencode" {
		t.Errorf("hold with capability = %v, want provider-restart/opencode", bodyMap(res)["hold"])
	}

	stubHold = map[string]any{"reason": "sign-in", "provider": "opencode"}
	res = dispatch(queueHoldPeer([]string{"queue-edit-v1", QueueHoldCapability}))
	if _, present := bodyMap(res)["hold"]; present {
		t.Error("sign-in hold leaked to a peer without queue-hold-sign-in-v1")
	}

	stubErr = errAgentNotFound()
	res = dispatch(queueHoldPeer([]string{"queue-edit-v1", QueueHoldCapability}))
	if res.Status != 404 {
		t.Errorf("handler error status = %d, want 404 (gate must not touch errors)", res.Status)
	}
}
