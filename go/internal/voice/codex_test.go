package voice

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestCodexVersionAtLeast(t *testing.T) {
	cases := []struct {
		version, minimum string
		want             bool
	}{
		{"0.156.0", "0.156.0", true},
		{"0.157.2", "0.156.0", true},
		{"1.0.0", "0.156.0", true},
		{"0.155.9", "0.156.0", false},
		{"0.156", "0.156.0", false},
		{"garbage", "0.156.0", false},
	}
	for _, c := range cases {
		if got := CodexVersionAtLeast(c.version, c.minimum); got != c.want {
			t.Fatalf("CodexVersionAtLeast(%q, %q) = %v, want %v", c.version, c.minimum, got, c.want)
		}
	}
}

func TestResolveCodexPath(t *testing.T) {
	t.Setenv(CodexPathEnv, "/nonexistent/codex-binary")
	if _, err := ResolveCodexPath(); err == nil {
		t.Fatal("ResolveCodexPath succeeded with a missing env path")
	} else if e, ok := err.(*Error); !ok || e.Code != "codex-missing" {
		t.Fatalf("err = %v", err)
	}
	t.Setenv(CodexPathEnv, os.Args[0])
	path, err := ResolveCodexPath()
	if err != nil {
		t.Fatalf("ResolveCodexPath: %v", err)
	}
	if path != os.Args[0] {
		t.Fatalf("path = %q", path)
	}
}

func TestCodexVersion(t *testing.T) {
	// The test binary is not codex: --version output is not a
	// codex version, so this must fail as codex-missing rather
	// than crash or misparse.
	if _, err := CodexVersion(os.Args[0]); err == nil {
		t.Fatal("CodexVersion succeeded on the test binary")
	} else if e, ok := err.(*Error); !ok || e.Code != "codex-missing" {
		t.Fatalf("err = %v", err)
	}
}

func TestAppServerRequestRoundTrip(t *testing.T) {
	capPath := t.TempDir() + "/capture.jsonl"
	client := NewAppServerClient(os.Args[0], stubEnv(t, "ok", capPath))
	if err := client.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer client.Stop()
	if !client.Running() {
		t.Fatal("client not running after Start")
	}
	raw, err := client.Request(context.Background(), "account/read", map[string]any{"refreshToken": false})
	if err != nil {
		t.Fatalf("account/read: %v", err)
	}
	var resp struct {
		Account *Account `json:"account"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Account == nil || resp.Account.Type != AccountChatGPT {
		t.Fatalf("account = %+v", resp.Account)
	}
	if err := client.Notify("initialized", nil); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	// Unknown methods answer -32601, surfaced as AppServerError.
	if _, err := client.Request(context.Background(), "nope/method", nil); err == nil {
		t.Fatal("unknown method succeeded")
	} else if _, ok := err.(*AppServerError); !ok {
		t.Fatalf("err type = %T (%v)", err, err)
	}
	if !waitStubCapture(t, capPath, func(m map[string]any) bool {
		return m["method"] == "account/read"
	}) {
		t.Fatalf("account/read not captured: %+v", readStubCapture(t, capPath))
	}
}

func TestAppServerClientExit(t *testing.T) {
	// /bin/true exits immediately: Start succeeds, then the exit
	// callback fires with an error.
	client := NewAppServerClient("/bin/true", nil)
	exited := make(chan error, 1)
	client.OnExit(func(err error) { exited <- err })
	if err := client.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case err := <-exited:
		if err == nil {
			t.Fatal("exit with nil error")
		}
		if !strings.Contains(err.Error(), "exited") {
			t.Fatalf("exit err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no exit callback after /bin/true")
	}
	if client.Running() {
		t.Fatal("client still running after exit")
	}
}

func TestInitializeCodexClient(t *testing.T) {
	capPath := t.TempDir() + "/capture.jsonl"
	client := NewAppServerClient(os.Args[0], stubEnv(t, "ok", capPath))
	defer client.Stop()
	if err := InitializeCodexClient(context.Background(), client); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if !waitStubCapture(t, capPath, func(m map[string]any) bool {
		if m["method"] != "initialize" {
			return false
		}
		params, _ := m["params"].(map[string]any)
		if params == nil {
			return false
		}
		info, _ := params["clientInfo"].(map[string]any)
		return info != nil && info["name"] == "openbot"
	}) {
		t.Fatalf("initialize not captured: %+v", readStubCapture(t, capPath))
	}
	if !waitStubCapture(t, capPath, func(m map[string]any) bool {
		return m["method"] == "initialized" && m["id"] == nil
	}) {
		t.Fatalf("initialized notification not captured: %+v", readStubCapture(t, capPath))
	}
}

func TestCodexHomeDir(t *testing.T) {
	t.Setenv(CodexHomeEnv, "/tmp/fake-codex-home")
	if got := CodexHomeDir(); got != "/tmp/fake-codex-home" {
		t.Fatalf("CodexHomeDir = %q", got)
	}
}
