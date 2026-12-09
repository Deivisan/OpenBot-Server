package connectors

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// newMCPPostRegistry builds a Discord registry whose connection id
// resolves through the fake connection store, for the
// messaging_post tool tests.
func newMCPPostRegistry(t *testing.T) (*Registry, *fakeDiscordCall, *fakeDiscordFileCall, string) {
	t.Helper()
	r, calls, fileCalls := newOutboundDiscordRegistry(t)
	store := &fakeMessagingConnectionStore{byID: map[string]teamapi.MessagingConnectionRecord{}}
	rec, err := store.EnsureMessagingConnection(context.Background(), string(PlatformDiscord), "g1", "Guild")
	if err != nil {
		t.Fatalf("ensure connection: %v", err)
	}
	r.MessagingConnections = store
	return r, calls, fileCalls, rec.ConnectionID
}

// mcpToolByName finds one tool in the registry catalog by name:
// the catalog order is not part of the contract (list_places was
// added before messaging_post), so tests must not index it.
func mcpToolByName(t *testing.T, r *Registry, name string) mcp.Tool {
	t.Helper()
	for _, tool := range r.MessagingMCPTools() {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("no tool named %q in the catalog", name)
	return mcp.Tool{}
}

func TestMessagingMCPToolsCatalog(t *testing.T) {
	r := NewRegistry()
	tools := r.MessagingMCPTools()
	if len(tools) != 5 {
		t.Fatalf("tools = %d, want 5 (messaging_list_places, messaging_history, messaging_post, messaging_remember, and messaging_forget_memory have producers)", len(tools))
	}
	tool := tools[0]
	if tool.Name != "messaging_list_places" {
		t.Fatalf("tool = %q, want messaging_list_places", tool.Name)
	}
	if tool.Description == "" || !strings.Contains(tool.Description, "List the connected Slack workspaces") {
		t.Fatalf("description = %q, want the Bun text", tool.Description)
	}
	schema := tool.InputSchema
	if schema["type"] != "object" {
		t.Fatalf("schema type = %v, want object", schema["type"])
	}
	if _, ok := schema["required"]; ok {
		t.Fatalf("required = %v, want none (connection is optional)", schema["required"])
	}
	if schema["additionalProperties"] != false {
		t.Fatalf("additionalProperties = %v, want false", schema["additionalProperties"])
	}
	tool = tools[1]
	if tool.Name != "messaging_history" {
		t.Fatalf("tool = %q, want messaging_history", tool.Name)
	}
	if tool.Description == "" || !strings.Contains(tool.Description, "Read the newest messages of this external chat's place") {
		t.Fatalf("description = %q, want the Bun text", tool.Description)
	}
	schema = tool.InputSchema
	if schema["type"] != "object" {
		t.Fatalf("schema type = %v, want object", schema["type"])
	}
	required, _ := schema["required"].([]any)
	if len(required) != 2 || required[0] != "connection" || required[1] != "place" {
		t.Fatalf("required = %v, want [connection place]", required)
	}
	if schema["additionalProperties"] != false {
		t.Fatalf("additionalProperties = %v, want false", schema["additionalProperties"])
	}
	tool = tools[2]
	if tool.Name != "messaging_post" {
		t.Fatalf("tool = %q, want messaging_post", tool.Name)
	}
	if tool.Description == "" || !strings.Contains(tool.Description, "Post markdown as OpenBot") {
		t.Fatalf("description = %q, want the Bun text", tool.Description)
	}
	schema = tool.InputSchema
	if schema["type"] != "object" {
		t.Fatalf("schema type = %v, want object", schema["type"])
	}
	required, _ = schema["required"].([]any)
	if len(required) != 2 || required[0] != "connection" || required[1] != "place" {
		t.Fatalf("required = %v, want [connection place]", required)
	}
	if schema["additionalProperties"] != false {
		t.Fatalf("additionalProperties = %v, want false", schema["additionalProperties"])
	}
	tool = tools[3]
	if tool.Name != "messaging_remember" {
		t.Fatalf("tool = %q, want messaging_remember", tool.Name)
	}
	if tool.Description == "" || !strings.Contains(tool.Description, "Save one short, durable fact about this Slack workspace") {
		t.Fatalf("description = %q, want the Bun text", tool.Description)
	}
	schema = tool.InputSchema
	if schema["type"] != "object" {
		t.Fatalf("schema type = %v, want object", schema["type"])
	}
	required, _ = schema["required"].([]any)
	if len(required) != 1 || required[0] != "text" {
		t.Fatalf("required = %v, want [text]", required)
	}
	if schema["additionalProperties"] != false {
		t.Fatalf("additionalProperties = %v, want false", schema["additionalProperties"])
	}
	tool = tools[4]
	if tool.Name != "messaging_forget_memory" {
		t.Fatalf("tool = %q, want messaging_forget_memory", tool.Name)
	}
	if tool.Description == "" || !strings.Contains(tool.Description, "Delete one saved fact of this Slack workspace") {
		t.Fatalf("description = %q, want the Bun text", tool.Description)
	}
	schema = tool.InputSchema
	if schema["type"] != "object" {
		t.Fatalf("schema type = %v, want object", schema["type"])
	}
	required, _ = schema["required"].([]any)
	if len(required) != 1 || required[0] != "memoryId" {
		t.Fatalf("required = %v, want [memoryId]", required)
	}
	if schema["additionalProperties"] != false {
		t.Fatalf("additionalProperties = %v, want false", schema["additionalProperties"])
	}
}

func TestMessagingPostToolDiscordText(t *testing.T) {
	r, calls, _, connectionID := newMCPPostRegistry(t)
	tool := mcpToolByName(t, r, "messaging_post")
	value, err := tool.Call(context.Background(), map[string]any{
		"connection": connectionID,
		"place":      "c1",
		"text":       "hello **world**",
	})
	if err != nil {
		t.Fatalf("tool call: %v", err)
	}
	result, _ := value.(map[string]any)
	if result["posted"] != true || result["messageId"] != "msg-1" {
		t.Fatalf("result = %v, want posted msg-1", result)
	}
	if result["url"] != "https://discord.com/channels/g1/c1/msg-1" {
		t.Fatalf("url = %v, want the discord message url", result["url"])
	}
	posts := calls.callsFor("createMessage")
	if len(posts) != 1 || posts[0]["content"] != "hello **world**" {
		t.Fatalf("createMessage calls = %v, want one hello post", posts)
	}
}

func TestMessagingPostToolUnknownConnection(t *testing.T) {
	r, _, _, _ := newMCPPostRegistry(t)
	tool := mcpToolByName(t, r, "messaging_post")
	value, err := tool.Call(context.Background(), map[string]any{
		"connection": "messaging-nope",
		"place":      "c1",
		"text":       "hello",
	})
	if err != nil {
		t.Fatalf("tool call: %v (an unknown id is a result, not a tool error)", err)
	}
	result, _ := value.(map[string]any)
	if result["posted"] != false || result["failure"] != "not-running" {
		t.Fatalf("result = %v, want not-running", result)
	}
	if result["error"] != "This connection does not run now." {
		t.Fatalf("error = %v, want the Bun not-running text", result["error"])
	}
}

func TestMessagingPostToolBadArgs(t *testing.T) {
	r, _, _, _ := newMCPPostRegistry(t)
	tool := mcpToolByName(t, r, "messaging_post")
	for _, args := range []map[string]any{
		{"place": "c1", "text": "hello"},                                      // no connection
		{"connection": "messaging-x", "text": "hello"},                        // no place
		{"connection": "messaging-x", "place": "c1"},                          // nothing to send
		{"connection": "messaging-x", "place": "c1", "text": "hi", "nope": 1}, // unknown key
	} {
		if _, err := tool.Call(context.Background(), args); err == nil {
			t.Fatalf("args = %v: want a tool error", args)
		}
	}
}

func TestMessagingPostToolFiles(t *testing.T) {
	r, _, fileCalls, connectionID := newMCPPostRegistry(t)
	workDir := t.TempDir()
	r.WorkDir = workDir
	shared := filepath.Join(workDir, "Shared")
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatalf("mkdir shared: %v", err)
	}
	report := filepath.Join(shared, "report.txt")
	if err := os.WriteFile(report, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write report: %v", err)
	}
	tool := mcpToolByName(t, r, "messaging_post")
	value, err := tool.Call(context.Background(), map[string]any{
		"connection": connectionID,
		"place":      "c1",
		"text":       "the report",
		"files":      []any{"Shared/report.txt"},
	})
	if err != nil {
		t.Fatalf("tool call: %v", err)
	}
	result, _ := value.(map[string]any)
	if result["posted"] != true {
		t.Fatalf("result = %v, want posted", result)
	}
	uploads := fileCalls.recorded()
	if len(uploads) != 1 || uploads[0].request["filename"] != "report.txt" {
		t.Fatalf("uploads = %v, want one captioned upload", uploads)
	}
}

func TestMessagingPostToolFileFailures(t *testing.T) {
	r, _, _, connectionID := newMCPPostRegistry(t)
	workDir := t.TempDir()
	r.WorkDir = workDir
	shared := filepath.Join(workDir, "Shared")
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatalf("mkdir shared: %v", err)
	}
	real := filepath.Join(shared, "real.txt")
	if err := os.WriteFile(real, []byte("x"), 0o600); err != nil {
		t.Fatalf("write real: %v", err)
	}
	link := filepath.Join(shared, "link.txt")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	big := filepath.Join(shared, "big.bin")
	f, err := os.Create(big)
	if err != nil {
		t.Fatalf("create big: %v", err)
	}
	if err := f.Truncate(101 * 1024 * 1024); err != nil {
		t.Fatalf("truncate big: %v", err)
	}
	_ = f.Close()
	tool := mcpToolByName(t, r, "messaging_post")
	for name, files := range map[string][]any{
		"missing":      {"Shared/nope.txt"},
		"outside":      {"/etc/hostname"},
		"symlink":      {"Shared/link.txt"},
		"over the cap": {"Shared/big.bin"},
		"no work dir":  nil, // set below
	} {
		args := map[string]any{"connection": connectionID, "place": "c1", "text": "hi", "files": files}
		if name == "no work dir" {
			r.WorkDir = ""
			args["files"] = []any{"Shared/real.txt"}
		} else {
			r.WorkDir = workDir
		}
		if _, err := tool.Call(context.Background(), args); err == nil {
			t.Fatalf("%s: want a tool error", name)
		}
	}
}
