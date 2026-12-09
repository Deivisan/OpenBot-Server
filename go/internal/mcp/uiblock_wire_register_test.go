package mcp

import (
	"context"
	"testing"
)

// Hermetic tests for pre-Listen tool registration (lane
// uiblock_wire): append, dedup, and the post-Listen /
// post-Close refusals the wiring gate relies on.

func TestRegisterToolsAppendsAndDeduplicates(t *testing.T) {
	server := New("openbot", "test", []Tool{
		{Name: "existing", Call: func(context.Context, map[string]any) (any, error) { return "old", nil }},
	}, nil)

	added := server.RegisterTools([]Tool{
		{Name: "ask_ui", Call: func(context.Context, map[string]any) (any, error) { return "ui", nil }},
		{Name: "existing", Call: func(context.Context, map[string]any) (any, error) { return "new", nil }},
		{Name: "", Call: func(context.Context, map[string]any) (any, error) { return "anon", nil }},
		{Name: "request_location", Call: func(context.Context, map[string]any) (any, error) { return "loc", nil }},
	})
	if len(added) != 2 || added[0] != "ask_ui" || added[1] != "request_location" {
		t.Fatalf("added=%v", added)
	}
	// First registration wins: the pre-existing tool kept
	// its original Call.
	if tool := server.byName["existing"]; tool.Call == nil {
		t.Fatal("existing tool lost")
	}
	if got := server.byName["existing"]; got.Name != "existing" {
		t.Fatalf("existing=%+v", got)
	}
	if len(server.toolList()) != 3 {
		t.Fatalf("toolList=%v", server.toolList())
	}

	// Second registration of the same names is a no-op.
	if again := server.RegisterTools([]Tool{{Name: "ask_ui"}}); again != nil {
		t.Fatalf("re-register added=%v want nil", again)
	}
	if len(server.toolList()) != 3 {
		t.Fatalf("toolList after re-register=%v", server.toolList())
	}
}

func TestRegisterToolsRefusesAfterListenAndClose(t *testing.T) {
	server := New("openbot", "test", nil, nil)
	if err := server.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = server.Close() }()
	if added := server.RegisterTools([]Tool{{Name: "ask_ui"}}); added != nil {
		t.Fatalf("post-Listen added=%v want nil", added)
	}
	if _, ok := server.byName["ask_ui"]; ok {
		t.Fatal("post-Listen tool registered anyway")
	}

	closed := New("openbot", "test", nil, nil)
	_ = closed.Close()
	if added := closed.RegisterTools([]Tool{{Name: "ask_ui"}}); added != nil {
		t.Fatalf("post-Close added=%v want nil", added)
	}

	var nilServer *Server
	if added := nilServer.RegisterTools([]Tool{{Name: "ask_ui"}}); added != nil {
		t.Fatalf("nil server added=%v", added)
	}
}
