package remote

import "testing"

func TestWireTraceUsesOnlyKnownLabels(t *testing.T) {
	for _, tt := range []struct {
		name, frame, want string
	}{
		{"authentication without values", `{"type":"auth-init","ticket":"private-ticket"}`, "auth-init"},
		{"sync without the collection key", `{"type":"event-control","control":{"type":"sync-barrier","id":"private-id"}}`, "sync-barrier"},
		{"untrusted type", `{"type":"private-ticket"}`, "unknown"},
		{"untrusted control type", `{"type":"event-control","control":{"type":"private-id"}}`, "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, size := traceInboundFrame(tt.frame)
			if got != tt.want || size != len(tt.frame) {
				t.Fatalf("trace type=%q size=%d, want %q size=%d", got, size, tt.want, len(tt.frame))
			}
		})
	}
	g, _ := bridgeBinaryTestGlue(t)
	if method, route := g.rpcTraceRoute("POST", "/v1/agents/private-agent/messages"); method != "POST" || route != "/v1/agents/{id}/messages" {
		t.Fatalf("registered RPC trace: method=%q route=%q", method, route)
	}
	if method, route := g.rpcTraceRoute("private-method", "/private/path"); method != "other" || route != "unmatched" {
		t.Fatalf("unmatched RPC trace: method=%q route=%q", method, route)
	}
}
