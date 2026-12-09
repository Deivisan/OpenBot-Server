package acp

// Hermetic tests for lane agent_events_wire_final point 5: the
// decoded session/prompt answer map is retained by
// LastPromptUsage (used by the turns analytics recorder), cleared
// at the start of every prompt attempt, and nil-safe. The stub
// agent returns only stopReason (no usage key), so the stub test
// proves the resultMap plumbing; the setter test covers the
// usage-carrying shape with a synthetic map.

import (
	"context"
	"testing"
	"time"
)

func TestAgentEventsWireFinalLastPromptUsageFromStubPrompt(t *testing.T) {
	c, _ := newStubClient(t, "basic")
	if got := c.LastPromptUsage(); got != nil {
		t.Fatalf("LastPromptUsage before first prompt = %+v, want nil", got)
	}
	reply, stop, err := c.Prompt(context.Background(), "hello", "/tmp", 10*time.Second)
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if reply != "Hello world" || stop != "end_turn" {
		t.Fatalf("Prompt = (%q, %q), want (Hello world, end_turn)", reply, stop)
	}
	got := c.LastPromptUsage()
	if got == nil {
		t.Fatal("LastPromptUsage after prompt = nil, want the decoded answer map")
	}
	if got["stopReason"] != "end_turn" {
		t.Fatalf("LastPromptUsage = %+v, want stopReason end_turn retained", got)
	}
}

func TestAgentEventsWireFinalLastPromptUsageSetter(t *testing.T) {
	t.Parallel()
	c := &Client{}
	usage := map[string]any{
		"stopReason": "end_turn",
		"usage":      map[string]any{"inputTokens": float64(3), "outputTokens": float64(5)},
		"cost":       float64(0.25),
	}
	c.setLastPromptUsage(usage)
	got := c.LastPromptUsage()
	if got["stopReason"] != "end_turn" {
		t.Fatalf("getter = %+v, want the stored map", got)
	}
	if inner, _ := got["usage"].(map[string]any); inner["inputTokens"] != float64(3) {
		t.Fatalf("getter usage = %+v, want inputTokens 3", got["usage"])
	}
	// Clearing (start of every promptBlocksOnce attempt) drops
	// the previous record so retries never reuse stale usage.
	c.setLastPromptUsage(nil)
	if got := c.LastPromptUsage(); got != nil {
		t.Fatalf("getter after clear = %+v, want nil", got)
	}
	// Nil client safety (turns recorder may see a nil client in
	// hermetic driver tests).
	var nilClient *Client
	if nilClient.LastPromptUsage() != nil {
		t.Fatal("nil client LastPromptUsage must be nil")
	}
	nilClient.setLastPromptUsage(usage) // must not panic
}
