package teamapi

import "testing"

// TestProjectSnapshotInjectsBotIdOnTypedRows pins the wire conversion
// for the connect snapshot: typed latestMessages rows (agentId only)
// must gain botId, and the agents family a bots mirror, or the client
// rejects the event as malformed and drops the peer right after auth.
func TestProjectSnapshotInjectsBotIdOnTypedRows(t *testing.T) {
	payload := map[string]any{
		"type": "runtime-snapshot",
		"snapshot": map[string]any{
			"agents":            []AgentEventsFinalRosterEntry{{ID: "a1", Name: "One"}},
			"activeTurns":       []AgentEventsFinalActiveTurnRow{{AgentID: "a1", ThreadID: "th1", TurnID: "tu1"}},
			"latestMessages":    []AgentEventsFinalLatestMessage{{AgentID: "a1", ID: "m1", Text: "hi", CreatedAt: "2026-12-09T00:00:00Z"}},
			"failedTurns":       []AgentEventsFinalFailedTurnRow{{AgentID: "a1", TurnID: "tu1"}},
			"subagentTurns":     []AgentEventsFinalSubagentTurnRow{{AgentID: "a1", TurnID: "tu1"}},
			"attentionComplete": true,
		},
	}
	peer := PeerContext{Capabilities: []string{AgentRuntimeSnapshotsCapability}}
	out := AgentEventsFinalProjectSnapshotForPeer(payload, peer)
	if out == nil {
		t.Fatal("projection dropped the claimed peer")
	}
	snapshot := out["snapshot"].(map[string]any)
	if _, ok := snapshot["bots"]; !ok {
		t.Fatalf("snapshot has no bots mirror: %v", snapshot)
	}
	row := snapshot["latestMessages"].([]any)[0].(map[string]any)
	if row["botId"] != "a1" || row["agentId"] != "a1" {
		t.Fatalf("latestMessages row = %v, want dual-key a1", row)
	}
	for _, family := range []string{"activeTurns", "failedTurns", "subagentTurns"} {
		record := snapshot[family].([]any)[0].(map[string]any)
		if record["botId"] != "a1" {
			t.Fatalf("%s row = %v, want botId a1", family, record)
		}
	}
}
