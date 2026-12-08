package voice

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Codex app-server client (live voice only, P3 addendum item 5, Server
// #23): JSON-RPC 2.0 over newline-delimited stdio to `codex app-server`,
// the same transport the ACP client uses for opencode, but a different
// protocol — the Codex app-server speaks `initialize`, `config/read`,
// `account/read`, `thread/start` and `thread/realtime/*`, not ACP.
//
// Reference (fork, pin e65d5921e7): src/backend/app-server-client.ts
// (CodexAppServerClient: spawn `codex app-server --listen stdio://`,
// 30s request timeout, integer request ids, server -> client
// notifications and requests) and src/backend/agent/codex-login.ts
// (initializeLoginClient: `initialize` with clientInfo
// {name: "openbot", title: "OpenBot", version: "0.1.0"} and
// capabilities {experimentalApi: true, mcpServerOpenaiFormElicitation:
// true}, then the `initialized` notification).
//
// Auth: the ChatGPT OAuth credential is owned by the Codex CLI itself —
// it lives in the CLI's auth file ($CODEX_HOME/auth.json, CODEX_LOGIN_FILE
// in src/backend/agent/codex-api-models.ts), created by the owner's
// "Entrar com o ChatGPT" sign-in on the device. This host never reads or
// writes that token: it only asks the app-server `account/read` whether a
// ChatGPT account is signed in (see LiveVoice.Ready). The obk1 store
// holds only the optional Codex *API key* (CodexKeyFile, same sealed
// {version: 1, key} shape as the other voice keys) for the `apiKey`
// login path — never the OAuth token.
//
// Scope: this client exists only for the live-voice relay. Codex is NOT
// an agent/chat provider in this host (agents stay opencode/Rodin); the
// client exposes no turn/prompt surface beyond what live voice needs
// plus the account/config reads the relay needs.

const (
	// CodexMinVersion is the minimum Codex CLI the desktop requires
	// (MINIMUM_CODEX_VERSION in src/backend/cli.ts).
	CodexMinVersion = "0.156.0"

	// CodexPathEnv overrides the Codex binary path, mirroring
	// OPENBOT_OPENCODE_PATH for opencode (internal/acp).
	CodexPathEnv = "OPENBOT_CODEX_PATH"

	// DefaultCodexPath is the device shim path when the env override
	// and PATH both miss, mirroring DefaultOpenCodePath.
	DefaultCodexPath = "/var/lib/openbot/bin/codex"

	// CodexHomeEnv is the Codex home override (CODEX_HOME in
	// src/backend/process-confinement.ts); the CLI's auth file lives
	// there, defaulting to ~/.codex.
	CodexHomeEnv = "CODEX_HOME"

	// codexRequestTimeout is the per-request timeout (30s, the
	// CodexAppServerClient default).
	codexRequestTimeout = 30 * time.Second

	// codexStopGrace is the grace between closing stdin and SIGKILL
	// (CODEX_STOP_GRACE_MS in app-server-client.ts).
	codexStopGrace = 10 * time.Second

	// codexMaxLine is the largest NDJSON line accepted from the
	// app-server (SDP is capped at 64 KiB by the contract; 4 MiB
	// leaves room for transcript batches without unbounded growth).
	codexMaxLine = 4 << 20

	// codexStderrCap bounds the retained stderr tail used for exit
	// diagnostics (the desktop keeps the last crash record).
	codexStderrCap = 64 << 10
)

// CodexKeyFile is the Codex API key file under userData (see keys.go).
// It is the `apiKey` login path only; the ChatGPT OAuth login never
// writes here (see the package note above).
const CodexKeyFile = "codex-api-key.json"

// AccountType is a Codex account type from `account/read`
// (isCodexLoginType in src/backend/protocol.ts).
type AccountType string

const (
	// AccountChatGPT is the "Entrar com o ChatGPT" OAuth account —
	// the only account live voice runs on.
	AccountChatGPT AccountType = "chatgpt"
	// AccountAPIKey is an API-key account.
	AccountAPIKey AccountType = "apiKey"
	// AccountModelProvider is a model-provider account.
	AccountModelProvider AccountType = "codex-model-provider"
)

// Account is one Codex account from `account/read`.
type Account struct {
	Type  AccountType `json:"type"`
	Email *string     `json:"email"`
}

// CodexClient is the app-server surface live voice needs. The production
// implementation spawns `codex app-server`; tests substitute a stub.
type CodexClient interface {
	Start() error
	Stop() error
	Running() bool
	Request(ctx context.Context, method string, params any) (json.RawMessage, error)
	Notify(method string, params any) error
	Respond(id json.RawMessage, result any) error
	RespondError(id json.RawMessage, code int, message string) error
	OnNotification(func(Notification))
	OnRequest(func(ServerRequest))
	OnExit(func(error))
}

// Notification is a server -> client JSON-RPC notification.
type Notification struct {
	Method string
	Params json.RawMessage
}

// ServerRequest is a server -> client JSON-RPC request.
type ServerRequest struct {
	ID     json.RawMessage
	Method string
	Params json.RawMessage
}

// codexWireMessage is one NDJSON frame on the app-server channel. Ids
// are kept raw: our requests use integer ids, server -> client requests
// may carry string ids, which must be echoed verbatim.
type codexWireMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *codexWireError `json:"error,omitempty"`
}

type codexWireError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *codexWireError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("codex app-server error %d: %s", e.Code, e.Message)
}

// AppServerError is a failed app-server request (code + message), the
// Go form of AppServerError in app-server-client.ts.
type AppServerError struct {
	Code    int
	Message string
}

func (e *AppServerError) Error() string {
	return fmt.Sprintf("codex app-server error %d: %s", e.Code, e.Message)
}

// ResolveCodexPath finds the Codex CLI: $OPENBOT_CODEX_PATH, then
// `codex` on PATH, then the device shim. It mirrors acp.ResolvePath.
func ResolveCodexPath() (string, error) {
	if p := strings.TrimSpace(os.Getenv(CodexPathEnv)); p != "" {
		if _, err := os.Stat(p); err != nil {
			return "", &Error{Code: "codex-missing", Message: fmt.Sprintf("codex binary not found at %s", p), Status: 409}
		}
		return p, nil
	}
	if p, err := exec.LookPath("codex"); err == nil {
		return p, nil
	}
	if _, err := os.Stat(DefaultCodexPath); err == nil {
		return DefaultCodexPath, nil
	}
	return "", &Error{Code: "codex-missing", Message: "codex binary not found (set OPENBOT_CODEX_PATH)", Status: 409}
}

var codexVersionRe = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// CodexVersion runs `codex --version` and returns the parsed version.
// The desktop enforces a minimum (resolveCodexCli); this reports the
// version and lets the caller compare against CodexMinVersion.
func CodexVersion(path string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return "", &Error{Code: "codex-missing", Message: fmt.Sprintf("cannot run %s --version: %v", path, err), Status: 409}
	}
	m := codexVersionRe.FindStringSubmatch(string(out))
	if m == nil {
		return "", &Error{Code: "codex-missing", Message: fmt.Sprintf("cannot parse codex version from %q", strings.TrimSpace(string(out))), Status: 409}
	}
	return m[0], nil
}

// CodexVersionAtLeast reports whether version is >= minimum (both
// dotted triples). Unparseable versions are not "at least".
func CodexVersionAtLeast(version, minimum string) bool {
	parse := func(v string) ([3]int, bool) {
		var out [3]int
		parts := strings.Split(v, ".")
		if len(parts) != 3 {
			return out, false
		}
		for i, p := range parts {
			n, err := strconv.Atoi(p)
			if err != nil || n < 0 {
				return out, false
			}
			out[i] = n
		}
		return out, true
	}
	v, ok1 := parse(version)
	m, ok2 := parse(minimum)
	if !ok1 || !ok2 {
		return false
	}
	for i := 0; i < 3; i++ {
		if v[i] != m[i] {
			return v[i] > m[i]
		}
	}
	return true
}

// CodexHomeDir is the Codex home directory: $CODEX_HOME or ~/.codex
// (codexHomeDirectory in src/backend/process-confinement.ts). The CLI's
// auth.json lives here; this host only reads the directory to report
// where sign-in state lives, never the token itself.
func CodexHomeDir() string {
	if h := strings.TrimSpace(os.Getenv(CodexHomeEnv)); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join("~", ".codex")
	}
	return filepath.Join(home, ".codex")
}

// appServerClient is the production CodexClient: one `codex app-server`
// child process speaking NDJSON JSON-RPC 2.0 over stdio.
type appServerClient struct {
	path string
	env  []string

	mu       sync.Mutex
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	nextID   int64
	pending  map[string]chan codexRPCResult
	notify   []func(Notification)
	requests []func(ServerRequest)
	exits    []func(error)
	exitOnce sync.Once
	done     chan struct{}
	stderr   *cappedBuffer
	running  bool
	stopOnce sync.Once
}

type codexRPCResult struct {
	value json.RawMessage
	err   error
}

// cappedBuffer keeps the last n bytes written (stderr tail).
type cappedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	cap int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Write(p)
	if b.buf.Len() > b.cap {
		extra := b.buf.Len() - b.cap
		b.buf.Next(extra)
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// NewAppServerClient builds the client for the Codex binary at path.
// env, when non-nil, replaces the child environment (tests use it to
// point the stub at fixture state); nil inherits the process env.
func NewAppServerClient(path string, env []string) CodexClient {
	return &appServerClient{
		path:    path,
		env:     env,
		pending: make(map[string]chan codexRPCResult),
		done:    make(chan struct{}),
		stderr:  &cappedBuffer{cap: codexStderrCap},
	}
}

// NewDefaultAppServerClient resolves the Codex binary and builds a
// client for it — the constructor LiveVoice uses by default.
func NewDefaultAppServerClient() (CodexClient, error) {
	path, err := ResolveCodexPath()
	if err != nil {
		return nil, err
	}
	return NewAppServerClient(path, nil), nil
}

func (c *appServerClient) Running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.running
}

func (c *appServerClient) Start() error {
	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return nil
	}
	// Single-use: stopOnce/exitOnce are spent after the first run,
	// so a second Start on the same instance would silently lose
	// its stop/exit handling. LiveVoice always builds a fresh
	// client per session/probe.
	if c.cmd != nil {
		c.mu.Unlock()
		return errors.New("codex app-server client is single-use")
	}
	cmd := exec.Command(c.path, "app-server", "--listen", "stdio://")
	if c.env != nil {
		cmd.Env = c.env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		c.mu.Unlock()
		return fmt.Errorf("codex stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		c.mu.Unlock()
		return fmt.Errorf("codex stdout: %w", err)
	}
	cmd.Stderr = c.stderr
	if err := cmd.Start(); err != nil {
		c.mu.Unlock()
		return fmt.Errorf("codex app-server: %w", err)
	}
	c.cmd = cmd
	c.stdin = stdin
	c.running = true
	c.done = make(chan struct{})
	c.mu.Unlock()
	go c.readLoop(cmd, stdout)
	return nil
}

func (c *appServerClient) readLoop(cmd *exec.Cmd, stdout io.Reader) {
	reader := bufio.NewReader(stdout)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if len(line) > codexMaxLine {
				// Protocol error: stop the child (non-blocking) and
				// let the wait below fail the pending requests and
				// emit the exit once.
				c.Stop()
				break
			}
			c.dispatch(line)
		}
		if err != nil {
			break
		}
	}
	waitErr := cmd.Wait()
	c.mu.Lock()
	c.running = false
	c.mu.Unlock()
	close(c.done)
	err := waitErr
	if err == nil {
		err = errors.New("codex app-server exited")
	}
	c.failPending(err)
	c.emitExit(err)
}

func (c *appServerClient) emitExit(err error) {
	c.exitOnce.Do(func() {
		c.mu.Lock()
		exits := append([]func(error) nil, c.exits...)
		c.mu.Unlock()
		for _, fn := range exits {
			fn(err)
		}
	})
}

func (c *appServerClient) failPending(err error) {
	c.mu.Lock()
	pending := c.pending
	c.pending = make(map[string]chan codexRPCResult)
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- codexRPCResult{err: err}
	}
}

func (c *appServerClient) dispatch(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	var msg codexWireMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		// Unparseable frames are ignored: the desktop fails the whole
		// client on a protocol error, but a single bad line must not
		// kill a live voice session mid-call; the pending request
		// times out instead.
		return
	}
	if len(msg.ID) > 0 && msg.Method == "" {
		// Response to one of our requests.
		c.mu.Lock()
		ch, ok := c.pending[string(msg.ID)]
		if ok {
			delete(c.pending, string(msg.ID))
		}
		c.mu.Unlock()
		if !ok {
			return
		}
		if msg.Error != nil {
			ch <- codexRPCResult{err: &AppServerError{Code: msg.Error.Code, Message: msg.Error.Message}}
			return
		}
		ch <- codexRPCResult{value: msg.Result}
		return
	}
	if msg.Method == "" {
		return
	}
	if len(msg.ID) > 0 {
		// Server -> client request.
		c.mu.Lock()
		handlers := append([]func(ServerRequest) nil, c.requests...)
		c.mu.Unlock()
		req := ServerRequest{ID: msg.ID, Method: msg.Method, Params: msg.Params}
		for _, fn := range handlers {
			fn(req)
		}
		return
	}
	// Notification.
	c.mu.Lock()
	handlers := append([]func(Notification) nil, c.notify...)
	c.mu.Unlock()
	n := Notification{Method: msg.Method, Params: msg.Params}
	for _, fn := range handlers {
		fn(n)
	}
}

func (c *appServerClient) writeMessage(msg any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.running || c.stdin == nil {
		return errors.New("codex app-server is not running")
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = c.stdin.Write(data)
	return err
}

// Request sends one JSON-RPC request and waits for its response (or
// the context deadline, capped at the 30s client default).
func (c *appServerClient) Request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, codexRequestTimeout)
	defer cancel()
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan codexRPCResult, 1)
	c.pending[strconv.FormatInt(id, 10)] = ch
	c.mu.Unlock()
	msg := codexWireMessage{JSONRPC: "2.0", ID: json.RawMessage(strconv.FormatInt(id, 10)), Method: method}
	if params != nil {
		raw, err := json.Marshal(params)
		if err != nil {
			c.mu.Lock()
			delete(c.pending, strconv.FormatInt(id, 10))
			c.mu.Unlock()
			return nil, err
		}
		msg.Params = raw
	}
	if err := c.writeMessage(msg); err != nil {
		c.mu.Lock()
		delete(c.pending, strconv.FormatInt(id, 10))
		c.mu.Unlock()
		return nil, err
	}
	select {
	case res := <-ch:
		return res.value, res.err
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, strconv.FormatInt(id, 10))
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

// Notify sends one JSON-RPC notification (no response).
func (c *appServerClient) Notify(method string, params any) error {
	msg := codexWireMessage{JSONRPC: "2.0", Method: method}
	if params != nil {
		raw, err := json.Marshal(params)
		if err != nil {
			return err
		}
		msg.Params = raw
	}
	return c.writeMessage(msg)
}

// Respond answers a server -> client request.
func (c *appServerClient) Respond(id json.RawMessage, result any) error {
	msg := codexWireMessage{JSONRPC: "2.0", ID: id}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	msg.Result = raw
	return c.writeMessage(msg)
}

// RespondError answers a server -> client request with an error.
func (c *appServerClient) RespondError(id json.RawMessage, code int, message string) error {
	msg := codexWireMessage{JSONRPC: "2.0", ID: id, Error: &codexWireError{Code: code, Message: message}}
	return c.writeMessage(msg)
}

// Stop closes stdin and, after the grace period, kills the child. It
// never blocks on the read loop: cmd.Wait runs in the read loop, and
// Stop only signals.
func (c *appServerClient) Stop() error {
	var stdin io.WriteCloser
	var cmd *exec.Cmd
	c.stopOnce.Do(func() {
		c.mu.Lock()
		stdin, cmd = c.stdin, c.cmd
		c.mu.Unlock()
		if stdin != nil {
			_ = stdin.Close()
		}
		if cmd != nil {
			go func() {
				select {
				case <-c.done:
				case <-time.After(codexStopGrace):
					_ = cmd.Process.Kill()
				}
			}()
		}
	})
	return nil
}

func (c *appServerClient) OnNotification(fn func(Notification)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.notify = append(c.notify, fn)
}

func (c *appServerClient) OnRequest(fn func(ServerRequest)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, fn)
}

func (c *appServerClient) OnExit(fn func(error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.exits = append(c.exits, fn)
}

// Initialize runs the app-server handshake: `initialize` with the
// OpenBot clientInfo, then the `initialized` notification
// (initializeLoginClient in codex-login.ts).
func InitializeCodexClient(ctx context.Context, client CodexClient) error {
	if err := client.Start(); err != nil {
		return err
	}
	_, err := client.Request(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "openbot", "title": "OpenBot", "version": "0.1.0"},
		"capabilities": map[string]any{"experimentalApi": true, "mcpServerOpenaiFormElicitation": true},
	})
	if err != nil {
		return err
	}
	return client.Notify("initialized", nil)
}

// readAccount asks the app-server for the signed-in account
// (`account/read` with refreshToken false, codex-login.ts).
func readAccount(ctx context.Context, client CodexClient) (*Account, error) {
	raw, err := client.Request(ctx, "account/read", map[string]any{"refreshToken": false})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Account *struct {
			Type  string  `json:"type"`
			Email *string `json:"email"`
		} `json:"account"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	if resp.Account == nil {
		return nil, nil
	}
	return &Account{Type: AccountType(resp.Account.Type), Email: resp.Account.Email}, nil
}

// readToollessConfig reads the Codex config and disables everything a
// voice relay must not touch: every configured MCP server off, web
// search off, all tool features off (toollessConfig in
// profile-generation.ts), with the code_mode override the live voice
// thread needs (live-voice.ts: only the `openbot` ask_agent namespace).
func readToollessConfig(ctx context.Context, client CodexClient) (map[string]any, error) {
	raw, err := client.Request(ctx, "config/read", map[string]any{"includeLayers": false})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Config map[string]any `json:"config"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	config := resp.Config
	if config == nil {
		config = map[string]any{}
	}
	servers := map[string]any{}
	if rawServers, ok := config["mcp_servers"].(map[string]any); ok {
		for name := range rawServers {
			servers[name] = map[string]any{"enabled": false}
		}
	}
	config["mcp_servers"] = servers
	config["web_search"] = "disabled"
	features := map[string]any{}
	for _, name := range []string{
		"shell_tool", "unified_exec", "apply_patch_freeform", "apps",
		"plugins", "hooks", "codex_hooks", "multi_agent", "js_repl",
		"browser_use", "computer_use", "image_generation", "memories",
		"memory_tool", "view_image", "code_mode_host",
		"in_app_browser", "in_app_local_automation", "remote_plugin",
		"collab", "multi_agent_v2", "goals", "tool_search",
		"tool_suggest", "search_tool", "sleep_tool", "web_search",
		"standalone_web_search",
	} {
		features[name] = false
	}
	features["code_mode"] = map[string]any{
		"enabled":                     false,
		"direct_only_tool_namespaces": []string{"openbot"},
	}
	config["features"] = features
	config["agents"] = map[string]any{"enabled": false}
	config["include_environment_context"] = false
	return config, nil
}
