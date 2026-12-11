package acp

import (
	"encoding/json"
	"strings"
)

// Subagent producer seam: surface ACP tool-call session updates to the
// turns driver so it can fold subagents (subagents-v1; Bun
// acp-subagent-updates.ts foldAcpSubagentTool/foldOpenCodeChildUpdate).
//
// Today handleSessionUpdate (client.go) only collects
// agent_message_chunk text and drops every other sessionUpdate kind —
// tool calls included — so an opencode subagent (its task tool) never
// reaches any folding state. There is no existing generic hook to
// reuse: OnPending carries permission requests only and SetChunkSink
// carries reply text only. A Client field is therefore unavoidable;
// the coordinator owns the three lines in client.go that this file
// cannot land itself (this lane adds new files only):
//
//  1. Client struct, right after the `sink func(string)` field
//     (client.go, the field block ending at line ~102):
//
//         toolCallSink func(ToolCallUpdate)
//
//  2. handleSessionUpdate, immediately before the early return
//     `if kind != "" && kind != "agent_message_chunk" { return }`
//     (client.go lines 503-506) so tool calls are forwarded instead
//     of dropped, in a goroutine exactly like OnPending — the read
//     loop never waits on the sink:
//
//         if upd, ok := ParseToolCallUpdate(params); ok {
//             c.forwardToolCallUpdate(upd)
//         }
//
//  3. dispatch, inside the `if msg.Method != ""` notification branch
//     (client.go lines 456-461), beside the session/update check, so
//     opencode child-session updates (the Bun
//     opencode/session/child_update extension method, optionally
//     "_" prefixed) reach the same sink:
//
//         if strings.TrimPrefix(msg.Method, "_") == ChildSessionUpdateKind {
//             if upd, ok := ParseChildSessionUpdate(msg.Params); ok {
//                 c.forwardToolCallUpdate(upd)
//             }
//             return
//         }
//
//  4. initializeParams (client.go lines 579-585): advertise the
//     child-session-updates meta, or opencode never sends the child
//     updates at all (Bun OPENCODE_CHILD_SESSION_UPDATES). This keeps
//     the "no fs/terminal capabilities" posture — only the _meta
//     extension flag is added:
//
//         "clientCapabilities": map[string]any{
//             "_meta": map[string]any{ChildSessionUpdatesCapabilityMeta: true},
//         },
//
// Until (1)-(4) land, turns never registers a sink and nothing on
// the wire changes: the capability stays unannounced (see
// teamapi.DeclareSubagentsCapability).

// Session update kinds this seam forwards.
const (
	// ToolCallSessionUpdate is the initial tool_call kind.
	ToolCallSessionUpdate = "tool_call"
	// ToolCallUpdateSessionUpdate is the later tool_call_update kind.
	ToolCallUpdateSessionUpdate = "tool_call_update"
	// ChildSessionUpdateKind is the opencode extension notification
	// method carrying child-session updates (Bun
	// OPENCODE_CHILD_UPDATE_METHOD, without the optional "_" prefix).
	ChildSessionUpdateKind = "opencode/session/child_update"
	// ChildSessionUpdatesCapabilityMeta is the initialize
	// clientCapabilities._meta key asking opencode for child-session
	// updates (Bun OPENCODE_CHILD_SESSION_UPDATES).
	ChildSessionUpdatesCapabilityMeta = "opencode/child-session-updates"
)

// ToolCallUpdate is one tool-call observation off the ACP stream:
// a session/update of kind tool_call/tool_call_update, or one
// opencode child-session update. Raw always carries the originating
// JSON object (the inner `update` for session updates, the params
// object for child updates) so the turns folder can re-derive every
// field the Bun folders read; the typed fields are the convenience
// view other lanes (ui-blocks) consume.
type ToolCallUpdate struct {
	// UpdateKind is "tool_call", "tool_call_update" or
	// ChildSessionUpdateKind.
	UpdateKind string
	// ToolCallID is update.toolCallId ("" on child updates, whose
	// identity rides Raw).
	ToolCallID string
	// Name is update.name ?? update.title: ACP has no separate name
	// field, so the title carries the tool name (or "name: …").
	Name string
	// Title is update.title verbatim.
	Title string
	// Kind is the ACP tool kind (read, execute, other, …; "" when
	// the agent omits it, e.g. on updates).
	Kind string
	// Status is pending/in_progress/completed/failed when the agent
	// sends it ("" when omitted).
	Status string
	// SessionID is params.sessionId when present.
	SessionID string
	// RawInput / RawOutput / Content are the decoded JSON values of
	// rawInput / rawOutput / content (nil when absent or null). For
	// child updates they stay nil; Raw carries the params.
	RawInput  any
	RawOutput any
	Content   any
	// Raw is a copy of the originating update/params object.
	Raw json.RawMessage
}

// SetToolCallSink installs (or clears, with nil) the tool-call sink.
// The sink runs in its own goroutine (forwardToolCallUpdate spawns
// it, like OnPending), so it may fold and emit without ever stalling
// the ACP read loop; ordering between consecutive updates is
// therefore best-effort — the turns folder tolerates a terminal
// update arriving before its spawn by dropping it, exactly like the
// Bun foldAcpSubagentTool.
func (c *Client) SetToolCallSink(sink func(ToolCallUpdate)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.toolCallSink = sink
}

// forwardToolCallUpdate dispatches one parsed update to the
// installed sink. Other tool updates may invoke independent work.
// A todowrite update is a replacement of the entire plan and must
// finish before the next update or the prompt reply is handled.
func (c *Client) forwardToolCallUpdate(upd ToolCallUpdate) {
	c.mu.Lock()
	sink := c.toolCallSink
	c.mu.Unlock()
	if sink == nil {
		return
	}
	if strings.EqualFold(strings.TrimSpace(upd.Name), "todowrite") {
		sink(upd)
		return
	}
	go sink(upd)
}

// ParseToolCallUpdate parses one session/update params value (or a
// bare update object) into a ToolCallUpdate. It reports false for
// every non-tool-call kind and for tool calls without a toolCallId —
// the chunk path in handleSessionUpdate stays responsible for text.
// Pure: no client state is touched.
func ParseToolCallUpdate(params json.RawMessage) (ToolCallUpdate, bool) {
	raw, sessionID := unwrapSessionUpdate(params)
	var update struct {
		SessionUpdate string          `json:"sessionUpdate"`
		ToolCallID    string          `json:"toolCallId"`
		Name          string          `json:"name"`
		Title         string          `json:"title"`
		Kind          string          `json:"kind"`
		Status        string          `json:"status"`
		RawInput      json.RawMessage `json:"rawInput"`
		RawOutput     json.RawMessage `json:"rawOutput"`
		Content       json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &update); err != nil {
		return ToolCallUpdate{}, false
	}
	if update.SessionUpdate != ToolCallSessionUpdate && update.SessionUpdate != ToolCallUpdateSessionUpdate {
		return ToolCallUpdate{}, false
	}
	if update.ToolCallID == "" {
		return ToolCallUpdate{}, false
	}
	name := update.Name
	if name == "" {
		name = update.Title
	}
	copied := make(json.RawMessage, len(raw))
	copy(copied, raw)
	return ToolCallUpdate{
		UpdateKind: update.SessionUpdate,
		ToolCallID: update.ToolCallID,
		Name:       name,
		Title:      update.Title,
		Kind:       update.Kind,
		Status:     update.Status,
		SessionID:  sessionID,
		RawInput:   decodeAnyValue(update.RawInput),
		RawOutput:  decodeAnyValue(update.RawOutput),
		Content:    decodeAnyValue(update.Content),
		Raw:        copied,
	}, true
}

// ParseChildSessionUpdate parses one opencode child-session update
// params object. It reports false when childSessionId is missing —
// every other shape is the turns folder's business (it mirrors the
// Bun foldOpenCodeChildUpdate guards). Pure: no client state.
func ParseChildSessionUpdate(params json.RawMessage) (ToolCallUpdate, bool) {
	var parsed struct {
		ChildSessionID string `json:"childSessionId"`
		Title          string `json:"title"`
		Type           string `json:"type"`
		Status         string `json:"status"`
	}
	if err := json.Unmarshal(params, &parsed); err != nil || parsed.ChildSessionID == "" {
		return ToolCallUpdate{}, false
	}
	copied := make(json.RawMessage, len(params))
	copy(copied, params)
	upd := ToolCallUpdate{
		UpdateKind: ChildSessionUpdateKind,
		Title:      strings.TrimSpace(parsed.Title),
		Raw:        copied,
	}
	if parsed.Type == "status" {
		upd.Status = parsed.Status
	}
	return upd, true
}

// unwrapSessionUpdate returns the inner update object and the
// params sessionId: session/update params wrap the update under
// "update"; a bare update object is used as-is.
func unwrapSessionUpdate(params json.RawMessage) (json.RawMessage, string) {
	var wrapper struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if err := json.Unmarshal(params, &wrapper); err == nil && len(wrapper.Update) > 0 {
		return wrapper.Update, wrapper.SessionID
	}
	return params, wrapper.SessionID
}

// decodeAnyValue decodes one raw JSON value into the generic shape;
// absent or malformed values decode to nil (the folder re-reads Raw
// when it needs exact types).
func decodeAnyValue(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	return value
}
