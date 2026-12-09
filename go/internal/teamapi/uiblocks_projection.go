package teamapi

import (
	"encoding/json"
	"errors"
	"net/url"
	"time"
)

// UI block wire projections (team-protocol/ui-blocks-v1.ts,
// agent-task-ui-blocks-v1.ts, ui-block-{vault,health,location,
// auto-answer}-v1.ts): how a persisted ConversationUiBlock reaches
// a peer whose claimed capabilities decide which host-only fields
// ride along.
//
//   - withConversationUiBlocks (ui-blocks-v1): the base projection.
//     Every source message's block is normalized (a malformed block
//     is ErrInvalidConversationUiBlock, the Bun throw), stripped of
//     vault/apiKey/location/health and of state.autoAnswer, and
//     copied onto the projected message with the same id — source
//     messages newest-first, then references, first candidate per id
//     wins, under a 1_000_000 UTF-16-unit JSON budget.
//   - withAgentTaskUiBlocks (agent-task-ui-blocks-v1): the base
//     projection on the agent-tasks/read route only.
//   - withAgentTaskEventUiBlocks: the same on the snapshot of an
//     `agent-task-conversation` event.
//   - The sibling adders (ui-block-vault/health/location/
//     auto-answer-v1): after the base projection, re-attach one
//     host-only facet onto every projected block whose
//     (messageId, blockId) the source carries, walking at most
//     depth 12 (the Bun MAXIMUM_DEPTH). They mutate the target
//     decoded values in place, like the Bun Object.assign originals.
//
// UiBlockPreviewEditCapability (ui-block-preview-edit-v1) is a
// marker capability: its file carries only the name. The preview
// edit semantics are UiConfirmPreviewEditable/UiConfirmPreviewEdit
// in uiblocks.go, consumed by the pending-answer lane.

// ErrInvalidConversationUiBlock mirrors the Bun projection throw on
// a malformed source UI block.
var ErrInvalidConversationUiBlock = errors.New("Invalid conversation UI block.")

// conversationUiBlocksWireBudget is CONVERSATION_UI_BLOCKS_WIRE_BUDGET.
const conversationUiBlocksWireBudget = 1_000_000

// DeclareUiBlocksCapabilities registers the ui-blocks* family
// manifest entries, unannounced. Announcement waits for the
// coordinator wiring documented in uiblocks.go (ACP tool-call sink,
// question_prompt persistence with the uiBlock field, and the
// ConversationMessage projection): announcing today would make the
// app render cards that never arrive. The coordinator flips each
// entry with setAnnouncedLocked (same package) or a follow-up
// With* attach once that producer is live; until then the entries'
// absence changes nothing on the wire.
func (r *Router) DeclareUiBlocksCapabilities() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := []string{
		UiBlocksCapability,
		AgentTaskUiBlocksCapability,
		UiBlockVaultCapability,
		UiBlockHealthCapability,
		UiBlockLocationCapability,
		UiBlockAutoAnswerCapability,
		UiBlockPreviewEditCapability,
	}
	for _, name := range names {
		found := false
		for i := range r.defs {
			if r.defs[i].Name == name {
				found = true
				break
			}
		}
		if !found {
			r.defs = append(r.defs, CapabilityDef{Name: name, Routes: []RouteRef{}, Announced: false})
		}
	}
	return names
}

func uiBlockStrippedValue(block *ConversationUiBlock) (any, int, bool) {
	stripped := *block
	stripped.Vault = nil
	stripped.APIKey = false
	stripped.Location = false
	stripped.Health = nil
	stripped.State.AutoAnswer = nil
	encoded, err := json.Marshal(stripped)
	if err != nil {
		return nil, 0, false
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil, 0, false
	}
	return decoded, utf16Len(string(encoded)), true
}

// WithConversationUiBlocks mirrors withConversationUiBlocks.
// Projected and source are decoded JSON values; when either is not
// an object the projected value is returned unchanged. Inputs are
// never mutated.
func WithConversationUiBlocks(projected, source any) (any, error) {
	projectedRecord, projectedOK := projected.(map[string]any)
	sourceRecord, sourceOK := source.(map[string]any)
	if !projectedOK || !sourceOK {
		return projected, nil
	}
	type candidate struct {
		id    string
		block any
		size  int
	}
	candidates := []candidate{}
	collect := func(message any) error {
		record, ok := message.(map[string]any)
		if !ok {
			return nil
		}
		raw, present := record["uiBlock"]
		if !present {
			return nil
		}
		block, ok := NormalizeConversationUiBlock(raw)
		if !ok {
			return ErrInvalidConversationUiBlock
		}
		value, size, ok := uiBlockStrippedValue(block)
		if !ok {
			return ErrInvalidConversationUiBlock
		}
		if id, isString := record["id"].(string); isString {
			candidates = append(candidates, candidate{id: id, block: value, size: size})
		}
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
	blocks := make(map[string]any, len(candidates))
	used := 0
	for _, cand := range candidates {
		if _, taken := blocks[cand.id]; taken {
			continue
		}
		if used+cand.size > conversationUiBlocksWireBudget {
			continue
		}
		blocks[cand.id] = cand.block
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
		block, found := blocks[id]
		if !found {
			return message
		}
		copied := make(map[string]any, len(record)+1)
		for key, value := range record {
			copied[key] = value
		}
		copied["uiBlock"] = block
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

// AgentTasksReadRoute is AGENT_TASKS_ROUTES.read.
const AgentTasksReadRoute = "/v1/agent-tasks/read"

// WithAgentTaskUiBlocks mirrors withAgentTaskUiBlocks: the base
// projection on the agent-tasks/read route only.
func WithAgentTaskUiBlocks(path string, projected, source any) (any, error) {
	parsed, err := url.Parse(path)
	if err != nil {
		return projected, nil
	}
	if parsed.Path != AgentTasksReadRoute {
		return projected, nil
	}
	return WithConversationUiBlocks(projected, source)
}

// WithAgentTaskEventUiBlocks mirrors withAgentTaskEventUiBlocks: an
// `agent-task-conversation` event's snapshot gains the base
// projection from the source snapshot. The Bun original validates
// the result with isConversationSnapshot; this host has no such
// validator, so the check here is the record shape only — a
// malformed snapshot passes through (the caller that owns snapshot
// validation is the conversation lane).
func WithAgentTaskEventUiBlocks(event map[string]any, source any) (map[string]any, error) {
	if event == nil || event["type"] != "agent-task-conversation" {
		return event, nil
	}
	sourceRecord, ok := source.(map[string]any)
	if !ok {
		return event, nil
	}
	encoded, err := json.Marshal(event["snapshot"])
	if err != nil {
		return nil, err
	}
	var projected any
	if err := json.Unmarshal(encoded, &projected); err != nil {
		return nil, err
	}
	snapshot, err := WithConversationUiBlocks(projected, sourceRecord["snapshot"])
	if err != nil {
		return nil, err
	}
	if _, isRecord := snapshot.(map[string]any); !isRecord {
		return nil, errors.New("Invalid agent task conversation event.")
	}
	result := make(map[string]any, len(event))
	for key, value := range event {
		result[key] = value
	}
	result["snapshot"] = snapshot
	return result, nil
}

// --- sibling facet re-attach ----------------------------------------------

const uiBlockFacetMaxDepth = 12

func uiBlockKey(messageID, blockID string) string { return messageID + "\n" + blockID }

func collectUiBlockFacets(source any, facet func(*ConversationUiBlock) (any, bool)) map[string]any {
	facets := map[string]any{}
	var walk func(value any, depth int)
	walk = func(value any, depth int) {
		if depth > uiBlockFacetMaxDepth {
			return
		}
		switch node := value.(type) {
		case []any:
			for _, item := range node {
				walk(item, depth+1)
			}
		case map[string]any:
			if id, ok := node["id"].(string); ok {
				if raw, present := node["uiBlock"]; present {
					if block, ok := NormalizeConversationUiBlock(raw); ok {
						if value, has := facet(block); has {
							facets[uiBlockKey(id, block.BlockID)] = value
						}
					}
				}
			}
			for _, child := range node {
				walk(child, depth+1)
			}
		}
	}
	walk(source, 0)
	return facets
}

func applyUiBlockFacets(target any, facets map[string]any, apply func(block map[string]any, facet any)) {
	if len(facets) == 0 {
		return
	}
	var walk func(value any, depth int)
	walk = func(value any, depth int) {
		if depth > uiBlockFacetMaxDepth {
			return
		}
		switch node := value.(type) {
		case []any:
			for _, item := range node {
				walk(item, depth+1)
			}
		case map[string]any:
			if id, ok := node["id"].(string); ok {
				if block, ok := node["uiBlock"].(map[string]any); ok {
					if blockID, ok := block["blockId"].(string); ok {
						if facet, found := facets[uiBlockKey(id, blockID)]; found {
							apply(block, facet)
						}
					}
				}
			}
			for _, child := range node {
				walk(child, depth+1)
			}
		}
	}
	walk(target, 0)
}

func uiBlockFacetValue(value any) any {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil
	}
	return decoded
}

// AddUiBlockVaultRequests mirrors addUiBlockVaultRequests: each
// projected block gains the source block's vault request (with its
// saved item copy). Target is mutated in place.
func AddUiBlockVaultRequests(target, source any) {
	facets := collectUiBlockFacets(source, func(block *ConversationUiBlock) (any, bool) {
		if block.Vault == nil {
			return nil, false
		}
		return uiBlockFacetValue(block.Vault), true
	})
	applyUiBlockFacets(target, facets, func(block map[string]any, facet any) {
		block["vault"] = uiBlockFacetValue(facet)
	})
}

// AddUiBlockHealthRequests mirrors addUiBlockHealthRequests.
func AddUiBlockHealthRequests(target, source any) {
	facets := collectUiBlockFacets(source, func(block *ConversationUiBlock) (any, bool) {
		if block.Health == nil {
			return nil, false
		}
		return uiBlockFacetValue(CopyHealthRequest(block.Health)), true
	})
	applyUiBlockFacets(target, facets, func(block map[string]any, facet any) {
		block["health"] = uiBlockFacetValue(facet)
	})
}

// AddUiBlockLocationRequests mirrors addUiBlockLocationRequests.
func AddUiBlockLocationRequests(target, source any) {
	facets := collectUiBlockFacets(source, func(block *ConversationUiBlock) (any, bool) {
		return true, block.Location
	})
	applyUiBlockFacets(target, facets, func(block map[string]any, facet any) {
		block["location"] = true
	})
}

// AddUiBlockAutoAnswers mirrors addUiBlockAutoAnswers.
func AddUiBlockAutoAnswers(target, source any) {
	facets := collectUiBlockFacets(source, func(block *ConversationUiBlock) (any, bool) {
		if block.State.AutoAnswer == nil {
			return nil, false
		}
		return uiBlockFacetValue(block.State.AutoAnswer), true
	})
	applyUiBlockFacets(target, facets, func(block map[string]any, facet any) {
		if state, ok := block["state"].(map[string]any); ok {
			state["autoAnswer"] = uiBlockFacetValue(facet)
		}
	})
}

// --- shared location answer codec ------------------------------------------

// SharedLocation is the location answer a location block produces.
type SharedLocation struct {
	Latitude       float64  `json:"latitude"`
	Longitude      float64  `json:"longitude"`
	AccuracyMeters *float64 `json:"accuracyMeters"`
	CapturedAt     string   `json:"capturedAt"`
}

// SharedLocationAccuracyLimit caps accuracyMeters.
const SharedLocationAccuracyLimit = 100_000

const sharedLocationCapturedAtLimit = 64

// EncodeSharedLocationAnswer mirrors encodeSharedLocationAnswer.
func EncodeSharedLocationAnswer(location SharedLocation) string {
	encoded, _ := json.Marshal(location)
	return string(encoded)
}

func sharedLocationBounded(value any, min, max float64) (float64, bool) {
	number, ok := value.(float64)
	if !ok {
		return 0, false
	}
	// NaN/Inf cannot arrive from encoding/json numbers, but a
	// caller-built decoded value could carry them.
	if number != number || number > 1e308 || number < -1e308 {
		return 0, false
	}
	return number, number >= min && number <= max
}

// DecodeSharedLocationAnswer mirrors decodeSharedLocationAnswer.
func DecodeSharedLocationAnswer(text string) (*SharedLocation, bool) {
	var decoded any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		return nil, false
	}
	record, ok := decoded.(map[string]any)
	if !ok {
		return nil, false
	}
	latitude, okLat := sharedLocationBounded(record["latitude"], -90, 90)
	longitude, okLon := sharedLocationBounded(record["longitude"], -180, 180)
	if !okLat || !okLon {
		return nil, false
	}
	location := &SharedLocation{Latitude: latitude, Longitude: longitude}
	if raw, present := record["accuracyMeters"]; present && raw != nil {
		accuracy, ok := sharedLocationBounded(raw, 0, SharedLocationAccuracyLimit)
		if !ok {
			return nil, false
		}
		location.AccuracyMeters = &accuracy
	} else if !present {
		return nil, false
	}
	capturedAt, ok := record["capturedAt"].(string)
	if !ok || utf16Len(capturedAt) > sharedLocationCapturedAtLimit {
		return nil, false
	}
	if _, err := time.Parse(time.RFC3339Nano, capturedAt); err != nil {
		if _, err2 := time.Parse("2006-01-02T15:04:05.000Z", capturedAt); err2 != nil {
			return nil, false
		}
	}
	location.CapturedAt = capturedAt
	return location, true
}
