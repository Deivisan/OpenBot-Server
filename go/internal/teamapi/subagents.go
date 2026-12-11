package teamapi

import (
	"encoding/json"
	"errors"
	"strings"
)

// Conversation subagents (subagents-v1, packages/contracts/src/
// team-protocol/subagents-v1.ts + ipc-conversation-subagents.ts).
//
// There is no HTTP route of its own: subagents-v1 is a
// side-projection. When the peer's claimed capabilities include
// subagents-v1, conversation reads (the v7/v8 adapters in Bun,
// team-protocol/v7-adapter.ts and v8-adapter.ts) attach a
// `subagents` list to each message that carries one, copied from the
// host-side source snapshot under a 1_000_000-char wire budget.
// This file ports that projection faithfully (types, validation,
// clamp, attach) so the Go host has the exact wire shape ready.
//
// Why nothing is announced yet: the producer does not exist in this
// host. In Bun the lists are folded from provider notifications —
// Codex thread/start + spawnAgent items (foldCodexSubagentItem) and
// Claude Agent/Task tool calls with their task_started/updated/
// notification system messages (foldClaudeSubagentCall/Message/
// Result/TaskMessage in src/backend/agent/subagent-updates.ts) —
// into per-turn state, published as `turn/subagents/updated` and
// persisted on the assistant message (turn-lifecycle.ts
// #applySubagents/#trackSubagents). The Go host has none of that:
//
//   - internal/acp.handleSessionUpdate only collects
//     agent_message_chunk text; every other session/update kind —
//     tool calls included — is dropped, so an opencode subagent
//     (its Task tool) never reaches any folding state.
//   - internal/turns has no subagent state, no turn/subagents event
//     and persists assistant messages without a subagents field.
//   - ConversationMessage (store.go) has no Subagents field to
//     project.
//
// Announcing subagents-v1 today would make the app render subagent
// docks that never fill (the inventory's "announce only with
// producer + test" rule), so DeclareSubagentsCapability registers
// the manifest entry unannounced and this lane announces nothing.
// The coordinator lines that finish the surface, in order:
//
//  1. internal/acp: surface non-chunk session updates to the turns
//     driver (a sink beside SetChunkSink, e.g.
//     SetUpdateSink(func(kind string, raw json.RawMessage)) — the
//     driver owns folding, the client stays a transport.
//  2. internal/turns: per-turn subagent state folding the opencode
//     Task/Agent tool_call + tool_result updates (and any
//     subagent-specific session/update kinds opencode emits) into
//     []ConversationSubagent, emitted as a turn/subagents/updated
//     driver event, and persisted on the assistant message row at
//     finishTurn (message_json subagents key) — signature sketch:
//
//         func foldSubagentUpdate(state *subagentState, turnID string, kind string, raw json.RawMessage, now string)
//
//     clamped through ClampConversationSubagents before any write.
//  3. teamapi (coordinator): add Subagents *[]ConversationSubagent
//     `json:"subagents,omitempty"` to ConversationMessage (or the
//     map equivalent in the page builders), fill it in
//     projectMessageRow from message_json, then flip this entry to
//     announced in DeclareSubagentsCapability's caller — the
//     conversation read paths must only attach when the peer
//     claimed subagents-v1, mirroring the Bun adapters' capability
//     gate. WithConversationSubagents below is the attach step
//     those paths call (it operates on decoded JSON values, like
//     the Bun original).
//
// Until (1)-(3) land, the honest wire behaviour is unchanged: no
// capability, no subagents key, messages exactly as today.

// SubagentsCapability is the subagents-v1 capability name.
const SubagentsCapability = "subagents-v1"

// ConversationSubagentsItemType is CONVERSATION_SUBAGENTS_ITEM_TYPE:
// the message item type excluded from side-question chat context
// and from channel transcript noise filters.
const ConversationSubagentsItemType = "subagents"

// Wire limits (ipc-conversation-subagents.ts), in UTF-16 units —
// the unit every contract string bound uses.
const (
	// ConversationSubagentLimit caps one message's subagent list.
	ConversationSubagentLimit = 24
	// ConversationSubagentStepLimit caps one subagent's step list.
	ConversationSubagentStepLimit = 40
	// ConversationSubagentTitleLimit caps a subagent title.
	ConversationSubagentTitleLimit = 300

	subagentAgentTypeLimit = 80
	subagentPromptLimit    = 2_000
	subagentStepTextLimit  = 500
	subagentErrorLimit     = 500
	subagentTimeLimit      = 160

	// conversationSubagentsWireBudget is the total JSON size the
	// projection may attach to one conversation answer.
	conversationSubagentsWireBudget = 1_000_000
)

// ConversationSubagentStatus is one subagent's lifecycle state.
type ConversationSubagentStatus string

const (
	SubagentStatusRunning   ConversationSubagentStatus = "running"
	SubagentStatusCompleted ConversationSubagentStatus = "completed"
	SubagentStatusFailed    ConversationSubagentStatus = "failed"
	SubagentStatusStopped   ConversationSubagentStatus = "stopped"
)

// ConversationSubagentStepKind is one folded step's kind.
type ConversationSubagentStepKind string

const (
	SubagentStepThinking ConversationSubagentStepKind = "thinking"
	SubagentStepText     ConversationSubagentStepKind = "text"
	SubagentStepSearch   ConversationSubagentStepKind = "search"
	SubagentStepRead     ConversationSubagentStepKind = "read"
	SubagentStepEdit     ConversationSubagentStepKind = "edit"
	SubagentStepCommand  ConversationSubagentStepKind = "command"
	SubagentStepWeb      ConversationSubagentStepKind = "web"
	SubagentStepTool     ConversationSubagentStepKind = "tool"
)

// ConversationSubagentStep is one step of a subagent's folded
// activity (a thought, a message block, one tool call).
type ConversationSubagentStep struct {
	ID   string                       `json:"id"`
	Kind ConversationSubagentStepKind `json:"kind"`
	Text string                       `json:"text"`
}

// ConversationSubagent is one subagent in wire shape
// (ConversationSubagent in ipc-conversation-subagents.ts).
// AgentType, Prompt, EndedAt and Error are nullable; Background is
// present only when true.
type ConversationSubagent struct {
	ID         string                     `json:"id"`
	Title      string                     `json:"title"`
	AgentType  *string                    `json:"agentType"`
	Prompt     *string                    `json:"prompt"`
	Status     ConversationSubagentStatus `json:"status"`
	StartedAt  string                     `json:"startedAt"`
	EndedAt    *string                    `json:"endedAt"`
	Steps      []ConversationSubagentStep `json:"steps"`
	Error      *string                    `json:"error"`
	Background bool                       `json:"background,omitempty"`
}

// ErrInvalidConversationSubagents mirrors the Bun projection's
// throw on a malformed source list.
var ErrInvalidConversationSubagents = errors.New("Invalid conversation subagents.")

// DeclareSubagentsCapability ensures the subagents-v1 manifest
// entry exists, unannounced. It never announces: announcement waits
// for the turns/acp producer documented above. Call it once at
// startup next to the other With* wiring when the coordinator
// lands that producer; until then the entry's absence changes
// nothing on the wire.
func (r *Router) DeclareSubagentsCapability() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.defs {
		if r.defs[i].Name == SubagentsCapability {
			return
		}
	}
	r.defs = append(r.defs, CapabilityDef{
		Name:      SubagentsCapability,
		Routes:    []RouteRef{},
		Announced: false,
	})
}

// AnnounceSubagents flips the subagents-v1 entry on. Call it only
// after the turns/acp folding producer is wired (and the batch
// compiles/tests green): the capability advertises the subagents
// list in conversation messages, which the producer persists and
// the projection fills. Declaring without this keeps the entry
// served-but-unannounced.
func (r *Router) AnnounceSubagents() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setAnnouncedLocked(SubagentsCapability)
}

// IsConversationSubagents reports whether value (decoded JSON) is a
// valid subagent list, mirroring isConversationSubagents: an array
// of at most 24 records, each with an identifier id, bounded title,
// nullable bounded agentType/prompt/endedAt/error, a known status,
// a bounded startedAt, at most 40 valid steps, and background
// absent-or-true. Unknown keys are tolerated, like the Bun record
// checks.
func IsConversationSubagents(value any) bool {
	list, ok := value.([]any)
	if !ok || len(list) > ConversationSubagentLimit {
		return false
	}
	for _, item := range list {
		if !isConversationSubagent(item) {
			return false
		}
	}
	return true
}

func isConversationSubagent(value any) bool {
	record, ok := value.(map[string]any)
	if !ok {
		return false
	}
	id, ok := record["id"].(string)
	if !ok || !isSubagentIdentifier(id) {
		return false
	}
	if !isSubagentBounded(record["title"], ConversationSubagentTitleLimit) {
		return false
	}
	// Nullable fields must still be present (Bun: undefined fails
	// isNullableBoundedString; only an explicit null passes).
	if _, present := record["agentType"]; !present || !isSubagentNullableBounded(record["agentType"], subagentAgentTypeLimit) {
		return false
	}
	if _, present := record["prompt"]; !present || !isSubagentNullableBounded(record["prompt"], subagentPromptLimit) {
		return false
	}
	status, ok := record["status"].(string)
	if !ok || !isSubagentStatus(status) {
		return false
	}
	if !isSubagentBounded(record["startedAt"], subagentTimeLimit) {
		return false
	}
	if _, present := record["endedAt"]; !present || !isSubagentNullableBounded(record["endedAt"], subagentTimeLimit) {
		return false
	}
	steps, ok := record["steps"].([]any)
	if !ok || len(steps) > ConversationSubagentStepLimit {
		return false
	}
	for _, step := range steps {
		if !isConversationSubagentStep(step) {
			return false
		}
	}
	if _, present := record["error"]; !present || !isSubagentNullableBounded(record["error"], subagentErrorLimit) {
		return false
	}
	if background, present := record["background"]; present && background != true {
		return false
	}
	return true
}

func isConversationSubagentStep(value any) bool {
	record, ok := value.(map[string]any)
	if !ok {
		return false
	}
	id, ok := record["id"].(string)
	if !ok || !isSubagentIdentifier(id) {
		return false
	}
	kind, ok := record["kind"].(string)
	if !ok || !isSubagentStepKind(kind) {
		return false
	}
	return isSubagentBounded(record["text"], subagentStepTextLimit)
}

func isSubagentIdentifier(value string) bool {
	return value != "" && utf16Len(value) <= 128
}

func isSubagentBounded(value any, limit int) bool {
	text, ok := value.(string)
	return ok && utf16Len(text) <= limit
}

func isSubagentNullableBounded(value any, limit int) bool {
	return value == nil || isSubagentBounded(value, limit)
}

func isSubagentStatus(status string) bool {
	switch ConversationSubagentStatus(status) {
	case SubagentStatusRunning, SubagentStatusCompleted, SubagentStatusFailed, SubagentStatusStopped:
		return true
	}
	return false
}

func isSubagentStepKind(kind string) bool {
	switch ConversationSubagentStepKind(kind) {
	case SubagentStepThinking, SubagentStepText, SubagentStepSearch, SubagentStepRead,
		SubagentStepEdit, SubagentStepCommand, SubagentStepWeb, SubagentStepTool:
		return true
	}
	return false
}

// ClampConversationSubagents mirrors clampConversationSubagents:
// at most 24 entries, duplicate or invalid ids dropped, title
// collapsed to one line and cut to 300, agentType/error collapsed
// and nulled when empty, prompt trimmed (never collapsed) and cut
// to 2_000, times cut raw to 160, steps clamped to non-empty text
// with identifier ids and keeping only the last 40. It returns nil
// when nothing survives (the Bun null), so callers can omit the
// key entirely.
func ClampConversationSubagents(subagents []ConversationSubagent) []ConversationSubagent {
	result := make([]ConversationSubagent, 0, len(subagents))
	seen := make(map[string]bool, len(subagents))
	for _, subagent := range subagents {
		if len(result) >= ConversationSubagentLimit {
			break
		}
		if !isSubagentIdentifier(subagent.ID) || seen[subagent.ID] {
			continue
		}
		seen[subagent.ID] = true
		steps := make([]ConversationSubagentStep, 0, len(subagent.Steps))
		for _, step := range subagent.Steps {
			text := clampSubagentText(step.Text, subagentStepTextLimit, true)
			if text != "" && isSubagentIdentifier(step.ID) {
				steps = append(steps, ConversationSubagentStep{ID: step.ID, Kind: step.Kind, Text: text})
			}
		}
		if len(steps) > ConversationSubagentStepLimit {
			steps = steps[len(steps)-ConversationSubagentStepLimit:]
		}
		result = append(result, ConversationSubagent{
			ID:         subagent.ID,
			Title:      clampSubagentText(subagent.Title, ConversationSubagentTitleLimit, true),
			AgentType:  clampSubagentNullable(subagent.AgentType, subagentAgentTypeLimit, true),
			Prompt:     clampSubagentNullable(subagent.Prompt, subagentPromptLimit, false),
			Status:     subagent.Status,
			StartedAt:  truncateUTF16(subagent.StartedAt, subagentTimeLimit),
			EndedAt:    clampSubagentEndedAt(subagent.EndedAt),
			Steps:      steps,
			Error:      clampSubagentNullable(subagent.Error, subagentErrorLimit, true),
			Background: subagent.Background,
		})
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

func clampSubagentEndedAt(endedAt *string) *string {
	if endedAt == nil {
		return nil
	}
	cut := truncateUTF16(*endedAt, subagentTimeLimit)
	return &cut
}

// clampSubagentText mirrors clampText: optionally collapse every
// whitespace run to one space, trim, then cut to limit UTF-16
// units.
func clampSubagentText(value string, limit int, oneLine bool) string {
	if oneLine {
		value = strings.Join(strings.Fields(value), " ")
	} else {
		value = strings.TrimSpace(value)
	}
	return truncateUTF16(value, limit)
}

func clampSubagentNullable(value *string, limit int, oneLine bool) *string {
	if value == nil {
		return nil
	}
	clamped := clampSubagentText(*value, limit, oneLine)
	if clamped == "" {
		return nil
	}
	return &clamped
}

// ConversationSubagentsText renders the one-line-per-subagent list
// the Bun helper produces for prompt text: "- <title|agentType|id>".
func ConversationSubagentsText(subagents []ConversationSubagent) string {
	lines := make([]string, 0, len(subagents))
	for _, subagent := range subagents {
		label := subagent.Title
		if label == "" && subagent.AgentType != nil {
			label = *subagent.AgentType
		}
		if label == "" {
			label = subagent.ID
		}
		lines = append(lines, "- "+label)
	}
	return strings.Join(lines, "\n")
}

// WithConversationSubagents mirrors withConversationSubagents
// (subagents-v1.ts): it copies each source message's validated,
// clamped subagents onto the projected message with the same id —
// source.messages newest-first, then source.references — under the
// 1M-char budget, first candidate per id wins. Projected and
// source are decoded JSON values; when either is not an object the
// projected value is returned unchanged. A malformed source list
// answers ErrInvalidConversationSubagents (the Bun throw) and the
// caller decides whether to fail the read or drop the projection.
// Inputs are never mutated.
func WithConversationSubagents(projected, source any) (any, error) {
	projectedRecord, projectedOK := projected.(map[string]any)
	sourceRecord, sourceOK := source.(map[string]any)
	if !projectedOK || !sourceOK {
		return projected, nil
	}
	type candidate struct {
		id        string
		subagents any
		size      int
	}
	candidates := make([]candidate, 0)
	collect := func(message any) error {
		record, ok := message.(map[string]any)
		if !ok {
			return nil
		}
		raw, present := record["subagents"]
		if !present {
			return nil
		}
		if !IsConversationSubagents(raw) {
			return ErrInvalidConversationSubagents
		}
		typed, err := decodeConversationSubagents(raw)
		if err != nil {
			return ErrInvalidConversationSubagents
		}
		clamped := ClampConversationSubagents(typed)
		if clamped == nil {
			clamped = []ConversationSubagent{}
		}
		encoded, err := json.Marshal(clamped)
		if err != nil {
			return ErrInvalidConversationSubagents
		}
		id, ok := record["id"].(string)
		if !ok {
			return nil
		}
		var decoded any
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			return ErrInvalidConversationSubagents
		}
		candidates = append(candidates, candidate{id: id, subagents: decoded, size: utf16Len(string(encoded))})
		return nil
	}
	if messages, ok := sourceRecord["messages"].([]any); ok {
		for i := len(messages) - 1; i >= 0; i-- {
			if err := collect(messages[i]); err != nil {
				return nil, err
			}
		}
	}
	if references, ok := sourceRecord["references"].(map[string]any); ok {
		for _, message := range references {
			if err := collect(message); err != nil {
				return nil, err
			}
		}
	}
	if len(candidates) == 0 {
		return projected, nil
	}
	lists := make(map[string]any, len(candidates))
	used := 0
	for _, cand := range candidates {
		if _, taken := lists[cand.id]; taken {
			continue
		}
		if used+cand.size > conversationSubagentsWireBudget {
			continue
		}
		lists[cand.id] = cand.subagents
		used += cand.size
	}
	attach := func(message any) any {
		record, ok := message.(map[string]any)
		if !ok {
			return message
		}
		id, ok := record["id"].(string)
		if !ok {
			return message
		}
		subagents, ok := lists[id]
		if !ok {
			return message
		}
		copied := make(map[string]any, len(record)+1)
		for key, value := range record {
			copied[key] = value
		}
		copied["subagents"] = subagents
		return copied
	}
	result := make(map[string]any, len(projectedRecord))
	for key, value := range projectedRecord {
		result[key] = value
	}
	if messages, ok := result["messages"].([]any); ok {
		mapped := make([]any, len(messages))
		for i, message := range messages {
			mapped[i] = attach(message)
		}
		result["messages"] = mapped
	}
	if references, ok := result["references"].(map[string]any); ok {
		mapped := make(map[string]any, len(references))
		for id, value := range references {
			mapped[id] = attach(value)
		}
		result["references"] = mapped
	}
	return result, nil
}

// decodeConversationSubagents converts a validated decoded-JSON
// list to the typed shape for clamping, via a JSON round-trip (the
// validation above has already established the field types; the
// round-trip only fails on shapes validation cannot see).
func decodeConversationSubagents(value any) ([]ConversationSubagent, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var typed []ConversationSubagent
	if err := json.Unmarshal(encoded, &typed); err != nil {
		return nil, err
	}
	return typed, nil
}
