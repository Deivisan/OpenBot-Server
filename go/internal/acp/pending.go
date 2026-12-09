package acp

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// How long a held request waits for the user (Bun USER_ANSWER_LIMIT_MS).
const pendingTTL = 600 * time.Second

// How recently a client must have announced the approval UI for a request
// to pend instead of auto-answering.
const pendingHoldWindow = 600 * time.Second

// Permission option kinds (ACP): an option of any other kind is an answer.
var permissionOptionKinds = map[string]bool{
	"allow_once":    true,
	"allow_always":  true,
	"reject_once":   true,
	"reject_always": true,
}

// PendingOption is one option of a held session/request_permission call.
type PendingOption struct {
	OptionID string
	Name     string
	Kind     string
}

// TurnContext is the turn a held permission request belongs to.
type TurnContext struct {
	AgentID  string
	ThreadID string
	TurnID   string
	Cwd      string
}

// PendingRequest is one agent -> client session/request_permission held for
// the user.
//
// The agent's tool call stays blocked until the user answers (respond
// route), the answer window lapses (expiry), or the turn ends
// (cancellation). Only held while a capable client was seen recently;
// otherwise the call is auto-answered as before, so a turn never blocks
// for a UI that is not there.
type PendingRequest struct {
	// ID is the raw ACP JSON-RPC id, echoed verbatim on the wire.
	ID json.RawMessage
	// Key is the registry key: the JSON rendering of ID (numbers normalised).
	Key string
	// QuestionID is the stable question id for the prompt projection (q<seq>).
	QuestionID string
	// Seq is the monotonic registration sequence (list order).
	Seq uint64
	// AgentID is the agent the request belongs to. ThreadID and TurnID
	// are "" for requests outside a turn (read-loop tests).
	AgentID  string
	ThreadID string
	TurnID   string
	Cwd      string
	// ToolKind is the raw toolCall.kind (execute, edit, ...).
	ToolKind string
	Title    *string
	// RawInput is the raw toolCall.rawInput (the command for execute).
	RawInput any
	// Locations are the toolCall.locations paths.
	Locations []string
	Options   []PendingOption

	// client is the ACP client holding this request: the turn
	// driver's per-turn client, not the daemon's long-lived one.
	// Respond answers through it.
	client *Client

	timer *time.Timer
}

// Respond answers the held request through the client that holds
// it: accept picks the first allow option, anything else the first
// reject option (see RespondToApproval).
func (p *PendingRequest) Respond(decision string) error {
	if p.client == nil {
		return fmt.Errorf("acp: pending request has no client")
	}
	return p.client.RespondToApproval(p.ID, decision)
}

func (p *PendingRequest) stopTimer() {
	if p.timer != nil {
		p.timer.Stop()
	}
}

// IsQuestion reports whether the agent offers answers instead of
// allow/reject: every option kind is outside the permission set.
// Permission requests (any allow_*/reject_* option, or none at all) are
// approvals.
func (p *PendingRequest) IsQuestion() bool {
	if len(p.Options) == 0 {
		return false
	}
	for _, option := range p.Options {
		if permissionOptionKinds[option.Kind] {
			return false
		}
	}
	return true
}

// ApprovalKind is the wire kind of the approval projection (Bun mapping):
// execute is a command, edit/delete/move a file change, the rest a
// permission grant.
func (p *PendingRequest) ApprovalKind() string {
	switch p.ToolKind {
	case "execute":
		return "command"
	case "edit", "delete", "move":
		return "file-change"
	default:
		return "permissions"
	}
}

// pendingKey renders a wire request id for the registry: numbers render as
// integers when integral so 1 and 1.0 address the same entry.
func pendingKey(id json.RawMessage) string {
	var num json.Number
	if err := json.Unmarshal(id, &num); err == nil {
		if i, err := num.Int64(); err == nil {
			return fmt.Sprintf("%d", i)
		}
		if f, err := num.Float64(); err == nil {
			return fmt.Sprintf("%v", f)
		}
		return num.String()
	}
	return string(id)
}

// pendingReply is the JSON-RPC reply for a held request: `selected` with
// the option id, or `cancelled` when nothing was selected.
func pendingReply(id json.RawMessage, selected *string) map[string]any {
	outcome := map[string]any{"outcome": "cancelled"}
	if selected != nil {
		outcome = map[string]any{"outcome": "selected", "optionId": *selected}
	}
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  map[string]any{"outcome": outcome},
	}
}

// bestPermissionOption picks the option a decision selects (Bun
// bestPermissionOption): accept takes the first allow_once, else
// allow_always; decline takes the first reject_once, else reject_always.
func bestPermissionOption(options []PendingOption, accepted bool) *PendingOption {
	kinds := []string{"reject_once", "reject_always"}
	if accepted {
		kinds = []string{"allow_once", "allow_always"}
	}
	for _, kind := range kinds {
		for i := range options {
			if options[i].Kind == kind {
				return &options[i]
			}
		}
	}
	return nil
}

// approvalReply builds the reply for an approval decision.
func approvalReply(entry *PendingRequest, decision string) map[string]any {
	var selected *string
	if option := bestPermissionOption(entry.Options, decision == "accept"); option != nil {
		selected = &option.OptionID
	}
	return pendingReply(entry.ID, selected)
}

// promptReply builds the reply for a prompt answer: the first selected
// label names the option; anything else (no match, no answer) cancels.
func promptReply(entry *PendingRequest, answers map[string][]string) map[string]any {
	var selected *string
	if labels, ok := answers[entry.QuestionID]; ok && len(labels) > 0 {
		label := labels[0]
		for i := range entry.Options {
			if entry.Options[i].Name == label {
				selected = &entry.Options[i].OptionID
				break
			}
		}
	} else if len(answers) > 0 {
		// Any single answer map (the Bun host takes the first value).
		for _, labels := range answers {
			if len(labels) == 0 {
				continue
			}
			label := labels[0]
			for i := range entry.Options {
				if entry.Options[i].Name == label {
					selected = &entry.Options[i].OptionID
					break
				}
			}
			break
		}
	}
	return pendingReply(entry.ID, selected)
}

// holdLive reports whether a client announced the matching capability
// recently enough to be around to answer.
func (c *Client) holdLive(question bool) bool {
	c.capMu.Lock()
	defer c.capMu.Unlock()
	var seen *time.Time
	if question {
		seen = c.promptsSeen
	} else {
		seen = c.approvalSeen
	}
	return seen != nil && time.Since(*seen) < pendingHoldWindow
}

// registerPending holds a session/request_permission call for the user
// instead of answering it now. It returns false when the call must be
// auto-answered: no live session, no running turn, no capable client, or a
// malformed or duplicate request.
func (c *Client) registerPending(params json.RawMessage, id json.RawMessage) bool {
	var parsed struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ToolCallID string `json:"toolCallId"`
			Kind       string `json:"kind"`
			Title      string `json:"title"`
			RawInput   any    `json:"rawInput"`
			Locations  []struct {
				Path string `json:"path"`
			} `json:"locations"`
		} `json:"toolCall"`
		Options []struct {
			OptionID string `json:"optionId"`
			Name     string `json:"name"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if err := json.Unmarshal(params, &parsed); err != nil {
		return false
	}
	if parsed.SessionID == "" || parsed.ToolCall.ToolCallID == "" {
		return false
	}
	// Never block the read loop on the session lock: a locked or missing
	// session means no turn is running, so auto-answer.
	if !c.sessionMu.TryLock() {
		return false
	}
	c.mu.Lock()
	live := c.session != "" && c.session == parsed.SessionID
	c.mu.Unlock()
	c.sessionMu.Unlock()
	if !live {
		return false
	}
	c.turnMu.Lock()
	ctx := c.turnCtx
	c.turnMu.Unlock()
	if ctx == nil {
		return false
	}
	options := make([]PendingOption, 0, len(parsed.Options))
	for _, option := range parsed.Options {
		if option.OptionID == "" || option.Name == "" || option.Kind == "" {
			continue
		}
		options = append(options, PendingOption{
			OptionID: option.OptionID,
			Name:     option.Name,
			Kind:     option.Kind,
		})
	}
	locations := make([]string, 0, len(parsed.ToolCall.Locations))
	for _, loc := range parsed.ToolCall.Locations {
		locations = append(locations, loc.Path)
	}
	seq := c.heldSeq.Add(1)
	var title *string
	if parsed.ToolCall.Title != "" {
		title = &parsed.ToolCall.Title
	}
	entry := &PendingRequest{
		ID:         id,
		Key:        pendingKey(id),
		QuestionID: fmt.Sprintf("q%d", seq),
		Seq:        seq,
		AgentID:    ctx.AgentID,
		ThreadID:   ctx.ThreadID,
		TurnID:     ctx.TurnID,
		Cwd:        ctx.Cwd,
		ToolKind:   parsed.ToolCall.Kind,
		Title:      title,
		RawInput:   parsed.ToolCall.RawInput,
		Locations:  locations,
		Options:    options,
		client:     c,
	}
	if !c.holdLive(entry.IsQuestion()) {
		return false
	}
	key := entry.Key
	// Arm the expiry timer BEFORE publishing the entry: a reader that
	// obtains the entry from the registry must see a fully initialised
	// timer (the registry mutex orders the assignment before the insert).
	entry.timer = time.AfterFunc(pendingTTL, func() { c.expirePending(key) })
	c.heldMu.Lock()
	if _, dup := c.held[entry.Key]; dup {
		c.heldMu.Unlock()
		entry.stopTimer()
		fmt.Fprintf(os.Stderr, "acp: pending duplicate id, auto-answering\n")
		return false
	}
	c.held[entry.Key] = entry
	c.heldMu.Unlock()
	kind := "approval"
	if entry.IsQuestion() {
		kind = "question"
	}
	fmt.Fprintf(os.Stderr, "acp: pending held kind=%s request=%s\n", kind, entry.Key)
	// The hook runs in a goroutine: the read loop must never wait
	// on a card post (or any other sink) to keep reading frames.
	if hook := c.OnPending; hook != nil {
		go hook(entry)
	}
	return true
}

// expirePending resolves one held request as `cancelled` (expiry): silently
// absent when the user already answered it.
func (c *Client) expirePending(key string) {
	c.heldMu.Lock()
	entry, ok := c.held[key]
	if ok {
		delete(c.held, key)
	}
	c.heldMu.Unlock()
	if !ok {
		return
	}
	fmt.Fprintf(os.Stderr, "acp: pending expired request=%s\n", key)
	if err := c.writeMessage(pendingReply(entry.ID, nil)); err != nil {
		fmt.Fprintf(os.Stderr, "acp: pending expiry reply failed: %v\n", err)
	}
}
