// Package acp is a JSON-RPC 2.0 ACP v1 client over newline-delimited stdio
// with the opencode agent process.
//
// It mirrors the archived Rust client (rust/openbot-headlessd,
// crates/openbot-core/src/acp.rs) and the wire shapes the Bun host uses:
// initialize, session/new, session/prompt, session/cancel and
// session/set_config_option, plus the agent -> client session/update
// notifications and session/request_permission calls. One turn at a time.
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultVersion is the clientInfo version when the daemon does not
	// pass its own (matches the P0 OPENBOT_HEADLESS_VERSION default).
	DefaultVersion = "0.0.1-go-headless"

	// DefaultOpenCodePath is the shim on the device when OPENBOT_OPENCODE_PATH
	// is unset (see ResolvePath).
	DefaultOpenCodePath = "/var/lib/openbot/bin/opencode-rodin"

	initializeTimeout   = 60 * time.Second
	sessionNewTimeout   = 120 * time.Second
	configOptionTimeout = 60 * time.Second
)

type rpcResult struct {
	value json.RawMessage
	err   error
}

// wireMessage is one NDJSON frame on the ACP stdio channel. The id is kept
// raw: our own requests use integer ids, but agent -> client requests may
// carry string ids, which must be echoed verbatim.
type wireMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *wireError      `json:"error,omitempty"`
}

type wireError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *wireError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("acp error %d: %s", e.Code, e.Message)
}

// Client is one ACP agent process (opencode acp) plus its session state.
// A zero Client is not usable; use New or NewFromEnv.
type Client struct {
	command string
	version string

	// Env holds extra environment variables for the child (on top of
	// os.Environ). Tests use it to drive the stub; the daemon may pass
	// provider configuration through it.
	Env []string
	// Stderr receives the agent's stderr. Nil means os.Stderr (the Rust
	// client inherited it); tests set it to io.Discard.
	Stderr io.Writer

	// OnPending, when set, is called with every held permission
	// request (in a goroutine, so the read loop never waits on it).
	// The daemon sets it to post an approval card to the chat that
	// started the turn; nil means approvals are only visible to the
	// app UI. Set before the client runs.
	OnPending func(*PendingRequest)

	mu      sync.Mutex
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	dead    bool
	writeMu sync.Mutex // serialises stdin writes (read loop answers agent requests from a goroutine)
	pending map[int64]chan rpcResult
	nextID  atomic.Int64
	session string
	chunks  []string
	// finalText tracks the text after the last tool call (the final
	// answer without provider narration; quiet routine settlement).
	finalText    finalTextTracker
	models       any
	configOp     any
	lastErr      *string
	sink         func(string)
	thoughtSink  func(string)
	planSink     func([]PlanEntry)
	toolCallSink func(ToolCallUpdate)
	// lastPromptUsage is the decoded session/prompt answer map of
	// the last prompt (usage/cost/stopReason), cleared at the start
	// of every promptBlocksOnce attempt (lane agent_events_wire_final).
	lastPromptUsage map[string]any

	// mcpServers are the host's own MCP servers, registered at
	// session/new (see WithMCPServers). Empty means the host
	// contributes none.
	mcpServers []MCPServer

	// sessionMu serializes session establishment (initialize + session/new).
	// Cancel reads the session with TryLock so a deadline handler never
	// blocks behind a warm-up.
	sessionMu sync.Mutex

	heldMu  sync.Mutex
	held    map[string]*PendingRequest
	heldSeq atomic.Uint64

	turnMu  sync.Mutex
	turnCtx *TurnContext

	capMu        sync.Mutex
	approvalSeen *time.Time
	promptsSeen  *time.Time
}

// New returns a client for the given opencode binary path. ResolvePath
// (or NewFromEnv) picks the path the way the Bun host does.
func New(command, version string) *Client {
	if version == "" {
		version = DefaultVersion
	}
	return &Client{
		command: command,
		version: version,
		pending: make(map[int64]chan rpcResult),
		held:    make(map[string]*PendingRequest),
	}
}

// NewFromEnv returns a client for the opencode binary resolved from the
// environment (OPENBOT_OPENCODE_PATH, else the device shim, else the
// newest provider runtime, else "opencode" on PATH).
func NewFromEnv(version string) *Client {
	return New(ResolvePath(), version)
}

// Command is the opencode binary path this client spawns.
func (c *Client) Command() string { return c.command }

// SessionID returns the live session id, or "" when no session exists.
func (c *Client) SessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session
}

// SessionReady reports whether a session is live. Non-blocking: a warm-up
// holding the session lock reads as "not ready".
func (c *Client) SessionReady() bool {
	if !c.sessionMu.TryLock() {
		return false
	}
	defer c.sessionMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session != ""
}

// SetChunkSink installs (or clears, with nil) the live chunk sink. The sink
// gets the same text that goes into the final reply, one ACP chunk at a time.
func (c *Client) SetChunkSink(sink func(string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sink = sink
}

// SetThoughtSink installs (or clears, with nil) the thought-chunk sink:
// agent_thought_chunk text (the agent's visible reasoning stream, when
// the provider exposes one — Muse models keep theirs private and
// emit none). Thought text never enters the reply transcript; the
// driver forwards it as a separate thinking delta item.
func (c *Client) SetThoughtSink(sink func(string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.thoughtSink = sink
}

// PlanEntry is one step from an ACP session/update plan notification.
type PlanEntry struct {
	Content string `json:"content"`
	Status  string `json:"status"`
}

// SetPlanSink attaches the current turn's sink for native ACP plan updates.
func (c *Client) SetPlanSink(sink func([]PlanEntry)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.planSink = sink
}

// SetError records the last agent error (nil clears it).
func (c *Client) SetError(message *string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastErr = message
}

// LastError returns the last recorded agent error, if any.
func (c *Client) LastError() *string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastErr
}

// Models returns the model list of the live session (the raw `models` value
// of session/new, or the list normalised from the `model` config option).
// It is nil while no session exists. Callers must not mutate it.
func (c *Client) Models() any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.models
}

// ModelsJSON renders Models for the daemon, "[]" while no session exists.
func (c *Client) ModelsJSON() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.models == nil {
		return []byte("[]"), nil
	}
	return json.Marshal(c.models)
}

// ConfigOptions returns the raw `configOptions` array of the live session
// (nil while no session exists). Feed it to SessionSettingsSnapshot.
func (c *Client) ConfigOptions() any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.configOp
}

// NoteClientCapabilities records the capabilities a team-protocol frame
// announced: a permission request only pends while a client that serves the
// approval UI was seen recently.
func (c *Client) NoteClientCapabilities(caps []string) {
	now := time.Now()
	c.capMu.Lock()
	defer c.capMu.Unlock()
	for _, cap := range caps {
		switch cap {
		case "pending-approval-v1":
			c.approvalSeen = &now
		case "pending-prompts-v1":
			c.promptsSeen = &now
		}
	}
}

// SetTurnContext attributes the running turn's permission requests (called
// by the chat path before Prompt, cleared after it returns).
func (c *Client) SetTurnContext(ctx TurnContext) {
	c.turnMu.Lock()
	defer c.turnMu.Unlock()
	c.turnCtx = &ctx
}

// ClearTurnContext clears the running turn's attribution.
func (c *Client) ClearTurnContext() {
	c.turnMu.Lock()
	defer c.turnMu.Unlock()
	c.turnCtx = nil
}

// PendingRequests returns the held requests, oldest first.
func (c *Client) PendingRequests() []*PendingRequest {
	c.heldMu.Lock()
	defer c.heldMu.Unlock()
	out := make([]*PendingRequest, 0, len(c.held))
	for _, entry := range c.held {
		out = append(out, entry)
	}
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].Seq < out[i].Seq {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// PendingApproval returns one held approval for the read route: the entry
// must exist, belong to the agent, and be an approval (a question is not one).
func (c *Client) PendingApproval(agentID string, requestID json.RawMessage) *PendingRequest {
	key := pendingKey(requestID)
	c.heldMu.Lock()
	defer c.heldMu.Unlock()
	entry, ok := c.held[key]
	if !ok || entry.AgentID != agentID || entry.IsQuestion() {
		return nil
	}
	return entry
}

// RespondToApproval answers a held approval: accept picks the first
// allow_once (else allow_always), decline the first reject_once (else
// reject_always); no matching option cancels. Unknown ids and question
// entries are not approvals.
func (c *Client) RespondToApproval(requestID json.RawMessage, decision string) error {
	key := pendingKey(requestID)
	entry, err := c.takeHeld(key, false)
	if err != nil {
		return err
	}
	reply := approvalReply(entry, decision)
	if err := c.writeMessage(reply); err != nil {
		fmt.Fprintf(os.Stderr, "acp: pending approval reply failed: %v\n", err)
	}
	return nil
}

// RespondToPrompt answers a held question: the first selected label names
// the option. Unknown ids and approval entries are not prompts.
func (c *Client) RespondToPrompt(requestID json.RawMessage, answers map[string][]string) error {
	key := pendingKey(requestID)
	entry, err := c.takeHeld(key, true)
	if err != nil {
		return err
	}
	reply := promptReply(entry, answers)
	if err := c.writeMessage(reply); err != nil {
		fmt.Fprintf(os.Stderr, "acp: pending prompt reply failed: %v\n", err)
	}
	return nil
}

// takeHeld removes one held request of the expected kind, or reports
// ErrUnknownHeld. The expiry timer is stopped so it cannot fire later.
func (c *Client) takeHeld(key string, wantQuestion bool) (*PendingRequest, error) {
	c.heldMu.Lock()
	defer c.heldMu.Unlock()
	entry, ok := c.held[key]
	if !ok || entry.IsQuestion() != wantQuestion {
		return nil, ErrUnknownHeld
	}
	delete(c.held, key)
	entry.stopTimer()
	return entry, nil
}

// CancelAllPending releases every held request as `cancelled` (turn end).
func (c *Client) CancelAllPending() {
	c.heldMu.Lock()
	entries := make([]*PendingRequest, 0, len(c.held))
	for key, entry := range c.held {
		entries = append(entries, entry)
		delete(c.held, key)
		entry.stopTimer()
	}
	c.heldMu.Unlock()
	for _, entry := range entries {
		if err := c.writeMessage(pendingReply(entry.ID, nil)); err != nil {
			fmt.Fprintf(os.Stderr, "acp: pending cancel reply failed: %v\n", err)
		}
	}
}

// ErrUnknownHeld is returned when a respond call names no live entry of the
// expected kind.
var ErrUnknownHeld = errors.New("acp: unknown held request")

// EnsureStarted spawns `opencode acp` unless one is already running. A dead
// child is respawned: the next call after a transport failure restarts.
func (c *Client) EnsureStarted(ctx context.Context) error {
	c.mu.Lock()
	if c.stdin != nil && !c.dead {
		c.mu.Unlock()
		return nil
	}
	// A previous child died: drop it before starting a new one.
	c.resetLocked()
	stderr := c.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	cmd := exec.Command(c.command, "acp")
	cmd.Env = append(os.Environ(), c.Env...)
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		c.mu.Unlock()
		return fmt.Errorf("acp: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		c.mu.Unlock()
		return fmt.Errorf("acp: stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		c.mu.Unlock()
		return fmt.Errorf("acp: spawn %s: %w", c.command, err)
	}
	c.cmd = cmd
	c.stdin = stdin
	c.dead = false
	c.mu.Unlock()

	go c.readLoop(cmd, stdout)
	return nil
}

// readLoop consumes NDJSON frames from the agent until stdout closes, then
// fails every pending request so no caller waits on a dead agent.
func (c *Client) readLoop(cmd *exec.Cmd, stdout io.Reader) {
	reader := bufio.NewReader(stdout)
	for {
		line, err := reader.ReadString('\n')
		if err != nil && line == "" {
			break
		}
		line = strings.TrimSpace(line)
		if line != "" {
			var msg wireMessage
			if err := json.Unmarshal([]byte(line), &msg); err == nil {
				c.dispatch(msg)
			}
		}
		if err != nil {
			break
		}
	}
	c.mu.Lock()
	current := c.cmd == cmd
	if current {
		c.dead = true
		c.cmd = nil
		c.stdin = nil
	}
	c.mu.Unlock()
	if current {
		// A stale loop (a restart already replaced this child) must not
		// touch state; it only reaps its own child.
		c.failPending(errors.New("agent closed the connection"))
	}
	_ = cmd.Wait()
}

// failPending resolves every in-flight request with err.
func (c *Client) failPending(err error) {
	c.mu.Lock()
	pending := c.pending
	c.pending = make(map[int64]chan rpcResult)
	c.mu.Unlock()
	for _, ch := range pending {
		select {
		case ch <- rpcResult{err: err}:
		default:
		}
	}
}

// dispatch routes one decoded frame: agent -> client requests, agent
// notifications, and replies to our own requests.
func (c *Client) dispatch(msg wireMessage) {
	// Agent -> client request: answer it. The JSON-RPC id spaces are
	// independent, so an id that also exists in `pending` (a `session/prompt`
	// in flight) must never be resolved here.
	if msg.Method != "" && msg.ID != nil {
		if msg.Method == "session/request_permission" && c.registerPending(msg.Params, msg.ID) {
			return
		}
		reply := agentRequestReply(msg.Method, msg.Params, msg.ID)
		go func() {
			if err := c.writeMessage(reply); err != nil {
				fmt.Fprintf(os.Stderr, "acp: cannot answer %s: %v\n", msg.Method, err)
			}
		}()
		return
	}
	if msg.Method != "" {
		if strings.TrimPrefix(msg.Method, "_") == ChildSessionUpdateKind {
			if upd, ok := ParseChildSessionUpdate(msg.Params); ok {
				c.forwardToolCallUpdate(upd)
			}
			return
		}
		if msg.Method == "session/update" {
			c.handleSessionUpdate(msg.Params)
		}
		return
	}
	if msg.ID != nil {
		var id int64
		if err := json.Unmarshal(msg.ID, &id); err != nil {
			return
		}
		c.mu.Lock()
		ch, ok := c.pending[id]
		if ok {
			delete(c.pending, id)
		}
		c.mu.Unlock()
		if !ok {
			return
		}
		if msg.Error != nil {
			ch <- rpcResult{err: msg.Error}
			return
		}
		result := msg.Result
		if result == nil {
			result = json.RawMessage("null")
		}
		ch <- rpcResult{value: result}
	}
}

// handleSessionUpdate collects the assistant's own message text. Thoughts
// and user echoes share the `content.text` shape; only the assistant's own
// message belongs in the reply.
func (c *Client) handleSessionUpdate(params json.RawMessage) {
	var update struct {
		Update struct {
			SessionUpdate string          `json:"sessionUpdate"`
			Entries       json.RawMessage `json:"entries"`
			Content       struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"update"`
	}
	if err := json.Unmarshal(params, &update); err != nil {
		return
	}
	kind := update.Update.SessionUpdate
	if kind == "plan" {
		c.mu.Lock()
		sink := c.planSink
		c.mu.Unlock()
		if sink != nil {
			var rawEntries []json.RawMessage
			if err := json.Unmarshal(update.Update.Entries, &rawEntries); err != nil {
				return
			}
			entries := make([]PlanEntry, 0, len(rawEntries))
			for _, raw := range rawEntries {
				var entry PlanEntry
				if json.Unmarshal(raw, &entry) == nil && entry.Content != "" {
					entries = append(entries, entry)
				}
			}
			sink(entries)
		}
		return
	}
	if upd, ok := ParseToolCallUpdate(params); ok {
		c.mu.Lock()
		c.finalText.toolCall(upd.UpdateKind, upd.Status, upd.ToolCallID)
		c.mu.Unlock()
		c.forwardToolCallUpdate(upd)
	}
	if kind == "agent_thought_chunk" {
		text := update.Update.Content.Text
		if text != "" {
			c.mu.Lock()
			thoughtSink := c.thoughtSink
			c.mu.Unlock()
			if thoughtSink != nil {
				thoughtSink(text)
			}
		}
		return
	}
	if kind != "" && kind != "agent_message_chunk" {
		return
	}
	text := update.Update.Content.Text
	if text == "" {
		return
	}
	c.mu.Lock()
	c.chunks = append(c.chunks, text)
	c.finalText.message(text)
	sink := c.sink
	c.mu.Unlock()
	if sink != nil {
		sink(text)
	}
}

// writeMessage writes one NDJSON frame to the agent, serialised so two
// writers can never interleave a line.
func (c *Client) writeMessage(msg any) error {
	line, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	c.mu.Lock()
	stdin := c.stdin
	c.mu.Unlock()
	if stdin == nil {
		return errors.New("agent not running")
	}
	// Serialise writers: the read loop answers agent requests from a
	// goroutine while Request writes from the caller.
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := stdin.Write(line); err != nil {
		return fmt.Errorf("acp: write: %w", err)
	}
	return nil
}

// Request sends one JSON-RPC request and waits for its reply (or the
// context deadline). The id is an integer starting at 1.
func (c *Client) Request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan rpcResult, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	msg := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	if err := c.writeMessage(msg); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, err
	}
	select {
	case res := <-ch:
		return res.value, res.err
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

// initializeParams advertises no client capabilities on purpose: the host
// answers session/request_permission (auto-allow) but implements no fs /
// terminal client methods, so advertising them would make the agent call
// methods that answer -32601 (method not found).
func initializeParams(version string) map[string]any {
	return map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"_meta": map[string]any{ChildSessionUpdatesCapabilityMeta: true},
		},
		"clientInfo": map[string]any{"name": "openbot-go-hostd", "version": version},
	}
}

// sessionNewParams for session/new. The host's own MCP servers ride
// the list when registered with WithMCPServers; the agent's MCPs
// still come from the user's opencode config, so the list is honestly
// empty without them.
func (c *Client) sessionNewParams(cwd string) map[string]any {
	return map[string]any{"cwd": cwd, "mcpServers": c.mcpServersParam()}
}

// EnsureSession returns the live session id, creating it (initialize +
// session/new) when there is none. It holds the session lock across both
// calls so two callers never create two sessions.
func (c *Client) EnsureSession(ctx context.Context, cwd string) (string, error) {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	c.mu.Lock()
	if c.session != "" {
		id := c.session
		c.mu.Unlock()
		return id, nil
	}
	c.mu.Unlock()
	if err := c.EnsureStarted(ctx); err != nil {
		return "", err
	}
	initCtx, cancel := context.WithTimeout(ctx, initializeTimeout)
	defer cancel()
	if _, err := c.Request(initCtx, "initialize", initializeParams(c.version)); err != nil {
		return "", fmt.Errorf("initialize failed: %w", err)
	}
	newCtx, cancel2 := context.WithTimeout(ctx, sessionNewTimeout)
	defer cancel2()
	created, err := c.Request(newCtx, "session/new", c.sessionNewParams(cwd))
	if err != nil {
		return "", fmt.Errorf("session/new failed: %w", err)
	}
	var createdMap map[string]any
	if err := json.Unmarshal(created, &createdMap); err != nil {
		return "", fmt.Errorf("session/new returned bad result: %w", err)
	}
	id, _ := createdMap["sessionId"].(string)
	if id == "" {
		return "", fmt.Errorf("session/new returned no sessionId: %s", string(created))
	}
	c.storeConfigOptions(createdMap)
	c.mu.Lock()
	c.models = normalizeModels(createdMap)
	c.session = id
	c.mu.Unlock()
	c.SetError(nil)
	return id, nil
}

func (c *Client) storeConfigOptions(created map[string]any) {
	opts, ok := created["configOptions"].([]any)
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.configOp = opts
}

// normalizeModels mirrors the Rust host: the ACP agent reports the model
// list as the `models` field of session/new, or as the `model` config
// option. Both shapes become {availableModels, currentModelId}. The
// config option may group options by provider ({name, options:[...]});
// groups are flattened (settings.go parity) and ids deduplicated. An
// empty legacy `models` list falls back to the config options (Bun
// acp-configuration parity) instead of an empty catalog.
func normalizeModels(created map[string]any) any {
	if models, ok := created["models"].(map[string]any); ok {
		if available, ok := models["availableModels"].([]any); ok && len(available) > 0 {
			return dedupeAvailableModels(models, available)
		}
	}
	opts, ok := created["configOptions"].([]any)
	if !ok {
		return nil
	}
	for _, opt := range opts {
		option, ok := opt.(map[string]any)
		if !ok || option["id"] != "model" {
			continue
		}
		available := []any{}
		seen := map[string]bool{}
		if list, ok := option["options"].([]any); ok {
			for _, entry := range list {
				item, ok := entry.(map[string]any)
				if !ok {
					continue
				}
				leaves := []any{item}
				if group, hasGroup := item["options"].([]any); hasGroup {
					leaves = group
				}
				for _, leaf := range leaves {
					leafMap, ok := leaf.(map[string]any)
					if !ok {
						continue
					}
					value, _ := leafMap["value"].(string)
					if value == "" || seen[value] {
						continue
					}
					seen[value] = true
					name, _ := leafMap["name"].(string)
					if name == "" {
						name = value
					}
					available = append(available, map[string]any{"modelId": value, "name": name})
				}
			}
		}
		return map[string]any{
			"availableModels": available,
			"currentModelId":  option["currentValue"],
		}
	}
	return nil
}

// dedupeAvailableModels drops repeated modelIds from a legacy
// `models.availableModels` list (first wins), preserving order.
func dedupeAvailableModels(models map[string]any, available []any) any {
	seen := map[string]bool{}
	out := make([]any, 0, len(available))
	for _, entry := range available {
		item, ok := entry.(map[string]any)
		if !ok {
			out = append(out, entry)
			continue
		}
		id, _ := item["modelId"].(string)
		if id != "" {
			if seen[id] {
				continue
			}
			seen[id] = true
		}
		out = append(out, entry)
	}
	models["availableModels"] = out
	return models
}

// SetModel applies the `model` session config option.
func (c *Client) SetModel(ctx context.Context, value, cwd string) (json.RawMessage, error) {
	result, err := c.SetConfigOption(ctx, "model", value, cwd)
	if err != nil {
		return nil, fmt.Errorf("set model failed: %w", err)
	}
	c.mu.Lock()
	if models, ok := c.models.(map[string]any); ok {
		models["currentModelId"] = value
	}
	c.mu.Unlock()
	return result, nil
}

// SetConfigOption applies one session config option and refreshes the
// cached raw list from the reply. Boolean options carry an explicit
// "type": "boolean" marker, mirroring the Bun host.
func (c *Client) SetConfigOption(ctx context.Context, configID string, value any, cwd string) (json.RawMessage, error) {
	session, err := c.EnsureSession(ctx, cwd)
	if err != nil {
		return nil, err
	}
	params := map[string]any{
		"sessionId": session,
		"configId":  configID,
		"value":     value,
	}
	if _, isBool := value.(bool); isBool {
		params["type"] = "boolean"
	}
	setCtx, cancel := context.WithTimeout(ctx, configOptionTimeout)
	defer cancel()
	result, err := c.Request(setCtx, "session/set_config_option", params)
	if err != nil {
		return nil, fmt.Errorf("set_config_option %s failed: %w", configID, err)
	}
	var resultMap map[string]any
	if err := json.Unmarshal(result, &resultMap); err == nil {
		c.storeConfigOptions(resultMap)
	}
	return result, nil
}

// ResetSession drops the ACP session so the next prompt starts a fresh
// context (the app's "new chat"). Held permission requests are released as
// `cancelled` first: dropping the session ends every turn on it, so no turn
// may stay blocked on an answer that will never come.
func (c *Client) ResetSession() {
	c.CancelAllPending()
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.session = ""
}

// Cancel asks the agent to stop the running turn (session/cancel
// notification, ACP v1). It returns false when no session is known yet or
// the notice could not be written — the caller must not treat that as
// "turn stopped".
//
// It never queues behind a session being established: EnsureSession holds
// the session lock while it may be waiting on the agent to start, and a
// deadline handler that blocks here could never reach its kill path.
func (c *Client) Cancel() bool {
	if !c.sessionMu.TryLock() {
		return false
	}
	c.mu.Lock()
	session := c.session
	c.mu.Unlock()
	c.sessionMu.Unlock()
	if session == "" {
		return false
	}
	notice := map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/cancel",
		"params":  map[string]any{"sessionId": session},
	}
	sent := c.writeMessage(notice) == nil
	// A stopped turn must not leave a permission request hanging: the
	// agent's blocked tool call gets `cancelled` so it can finish stopping.
	c.CancelAllPending()
	return sent
}

// ContentBlock is one ACP session/prompt content block: text, an
// inline image (base64 data + mimeType + the local uri it came from)
// or inline audio. The Bun promptBlocks shape
// (acp-client.ts promptBlocksEffect): images ride as image blocks,
// everything else as text references to the local path.
type ContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	URI      string `json:"uri,omitempty"`
}

// Prompt runs one prompt turn, with one restart-and-retry when the agent
// transport died (a killed `opencode` leaves a broken pipe behind).
func (c *Client) Prompt(ctx context.Context, text, cwd string, timeout time.Duration) (reply, stopReason string, err error) {
	return c.PromptBlocks(ctx, []ContentBlock{{Type: "text", Text: text}}, cwd, timeout)
}

// PromptBlocks runs one prompt turn with explicit content blocks (text
// plus inline image/audio blocks), with the same restart-and-retry as
// Prompt.
func (c *Client) PromptBlocks(ctx context.Context, blocks []ContentBlock, cwd string, timeout time.Duration) (reply, stopReason string, err error) {
	reply, stopReason, err = c.promptBlocksOnce(ctx, blocks, cwd, timeout)
	if err == nil {
		return reply, stopReason, nil
	}
	if !isTransportError(err) {
		return "", "", err
	}
	fmt.Fprintf(os.Stderr, "acp: agent transport failed (%v); restarting the agent and retrying once\n", err)
	c.resetState()
	reply, stopReason, err = c.promptBlocksOnce(ctx, blocks, cwd, timeout)
	if err != nil {
		return "", "", fmt.Errorf("prompt failed after restart: %w", err)
	}
	return reply, stopReason, nil
}

// setLastPromptUsage records the decoded session/prompt answer
// map (usage/cost) for LastPromptUsage. A nil map clears any
// previous record, so a failed or retried prompt never surfaces a
// stale usage from an earlier turn.
func (c *Client) setLastPromptUsage(resultMap map[string]any) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.lastPromptUsage = resultMap
	c.mu.Unlock()
}

// LastPromptUsage returns the usage record of the last prompt
// answer (nil before the first). The analytics recorder parses it
// (turns.AgentEventsFinalParsePromptUsage).
// LastFinalAnswer returns the reply text after the last tool call and
// whether it is a real answer (false = narration only, so a quiet turn
// must persist nothing). A turn with no tool call keeps the full reply.
func (c *Client) LastFinalAnswer() (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.finalText.answer()
}

func (c *Client) LastPromptUsage() map[string]any {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastPromptUsage
}

func (c *Client) promptBlocksOnce(ctx context.Context, blocks []ContentBlock, cwd string, timeout time.Duration) (string, string, error) {
	session, err := c.EnsureSession(ctx, cwd)
	if err != nil {
		return "", "", err
	}
	c.mu.Lock()
	c.chunks = nil
	c.finalText.reset()
	c.mu.Unlock()
	c.setLastPromptUsage(nil)
	started := time.Now()
	promptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := c.Request(promptCtx, "session/prompt", map[string]any{
		"sessionId": session,
		"prompt":    blocks,
	})
	c.mu.Lock()
	reply := strings.Join(c.chunks, "")
	c.mu.Unlock()
	if err != nil {
		return "", "", fmt.Errorf("prompt failed after %.1fs: %w", time.Since(started).Seconds(), err)
	}
	var resultMap map[string]any
	stop := "end_turn"
	if json.Unmarshal(result, &resultMap) == nil {
		if reason, _ := resultMap["stopReason"].(string); reason != "" {
			stop = reason
		}
		c.setLastPromptUsage(resultMap)
	}
	return reply, stop, nil
}

func isTransportError(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"broken pipe",
		"closed the connection",
		"agent not running",
		"initialize failed",
		"session/new failed",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// Shutdown kills the agent process. Deliberately synchronous: awaiting a
// lock here could sit behind a warm-up request for up to a minute and turn
// a SIGTERM into a 20 s stop. It only signals; the OS reaps the child.
func (c *Client) Shutdown() {
	c.mu.Lock()
	cmd := c.cmd
	c.cmd = nil
	c.stdin = nil
	c.session = ""
	pending := c.pending
	c.pending = make(map[int64]chan rpcResult)
	c.heldMu.Lock()
	held := c.held
	c.held = make(map[string]*PendingRequest)
	c.heldMu.Unlock()
	c.mu.Unlock()
	for _, entry := range held {
		entry.stopTimer()
	}
	for _, ch := range pending {
		select {
		case ch <- rpcResult{err: errors.New("agent closed the connection")}:
		default:
		}
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// resetState drops the dead agent so the next call respawns it (the
// restart half of Prompt's retry).
func (c *Client) resetState() {
	c.Shutdown()
}

// resetLocked drops the child references while mu is held (EnsureStarted).
// The held map is swapped under heldMu: PendingRequests/takeHeld read it
// under heldMu, so replacing it under mu alone is a data race. The turn
// context is caller-owned (set/cleared by the chat path around a turn) and
// survives a process restart inside the same turn, so a retried turn can
// still hold permission requests.
func (c *Client) resetLocked() {
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	c.cmd = nil
	c.stdin = nil
	c.session = ""
	c.pending = make(map[int64]chan rpcResult)
	c.heldMu.Lock()
	held := c.held
	c.held = make(map[string]*PendingRequest)
	c.heldMu.Unlock()
	for _, entry := range held {
		entry.stopTimer()
	}
}

// agentRequestReply answers an agent -> client request. We advertise no
// client capabilities, so session/request_permission is the only call we
// answer: pick the first "allow" option (or the first option at all) so a
// tool never blocks until the turn timeout. Everything else is a proper
// JSON-RPC "method not found", which the agent can log.
func agentRequestReply(method string, params json.RawMessage, id json.RawMessage) map[string]any {
	if method != "session/request_permission" {
		return map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"error":   map[string]any{"code": -32601, "message": fmt.Sprintf("method not found: %s", method)},
		}
	}
	var parsed struct {
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	_ = json.Unmarshal(params, &parsed)
	var selected string
	for _, option := range parsed.Options {
		if strings.HasPrefix(option.Kind, "allow") {
			selected = option.OptionID
			break
		}
	}
	if selected == "" && len(parsed.Options) > 0 {
		selected = parsed.Options[0].OptionID
	}
	if selected != "" {
		return map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result":  map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": selected}},
		}
	}
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  map[string]any{"outcome": map[string]any{"outcome": "cancelled"}},
	}
}
