package teamapi

import (
	"encoding/json"
	"os"
	"testing"
)

// TestProjectSnapshotCapturedPayload replays the exact runtime-snapshot
// captured from the device log (21:08, consol8): the projector must
// yield botId on every agentId row, or the client drops the peer as a
// malformed event right after auth.
func TestProjectSnapshotCapturedPayload(t *testing.T) {
	raw, err := os.ReadFile("testdata/snapshot-captured.json")
	if err != nil {
		t.Fatalf("captured payload: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("captured payload: %v", err)
	}
	peer := PeerContext{Capabilities: []string{AgentRuntimeSnapshotsCapability}}
	out := AgentEventsFinalProjectSnapshotForPeer(payload, peer)
	if out == nil {
		t.Fatal("projection dropped the claimed peer")
	}
	encoded, _ := json.Marshal(out["snapshot"])
	var snapshot map[string]any
	_ = json.Unmarshal(encoded, &snapshot)
	row := snapshot["latestMessages"].([]any)[0].(map[string]any)
	if row["botId"] != row["agentId"] {
		t.Fatalf("latestMessages row = %v, want botId == agentId", row)
	}
}
