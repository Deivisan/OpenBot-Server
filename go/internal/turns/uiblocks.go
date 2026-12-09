package turns

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// UI block producer: derives conversation UI blocks from tool-call
// observations, per the Bun producers funnelled through
// AttentionRegistry.surfaceUiBlock (src/backend/agent/
// attention-registry.ts) from the openbot-tool-router tools
// (src/backend/agent/openbot-tool-router.ts, schemas in
// src/backend/openbot-tools.ts):
//
//	ask_ui                confirm spec straight from the block arg
//	acknowledge_request   confirm spec built from message/steps/labels
//	request_location      form spec + location marker
//	read_health           form spec + health read request
//	write_health          form spec + health write request
//	request_api_key       form spec (+ vault scope field) + apiKey marker
//	send_gmail_draft      confirm spec built from the fetched draft
//	request_vault_item    form spec + vault request kind
//
// The producer is pure derivation: it validates the tool arguments
// against the Bun tool schemas (the bounds are the UI_BLOCK_LIMITS
// teamapi enforces again through NormalizeConversationUiBlockValue),
// builds the spec exactly as the Bun tool handlers do (host-side
// labels are the Bun en source texts — this host has no i18n table
// yet), normalizes the finished block through the contract layer,
// and hands it to the sink. It never persists, never emits events
// and never answers the tool call: in Bun, surfaceUiBlock also
// persists the `question_prompt` message, holds the pending prompt
// and answers the blocked tool call when the user responds. Those
// steps belong to the pending-answer lane; the sink seam below is
// where they attach.
//
// Wiring the coordinator owns (this lane must not edit acp core,
// turns core or the daemon):
//
//  1. internal/acp (client.go): surface tool_call session updates.
//     handleSessionUpdate today only collects agent_message_chunk
//     text and drops every other kind. Add, beside SetChunkSink:
//
//         type ToolCallUpdate struct {
//             ToolCallID string
//             Name       string // update.name ?? update.title
//             Title      string
//             Kind       string
//             Status     string // pending | in_progress | completed | failed
//             RawInput   any
//             RawOutput  any
//             Locations  []string
//         }
//         func (c *Client) SetToolCallSink(sink func(ToolCallUpdate))
//
//     handleSessionUpdate forwards sessionUpdate=="tool_call" (and
//     tool_call_update on completed/failed, for turn bookkeeping)
//     to the sink attributed by the turn context, exactly like
//     registerPending attributes holds — and dispatches it in a
//     goroutine like OnPending, so the read loop never waits on a
//     Gmail fetch or a store write. The sink closure in (2) maps
//     ToolCallUpdate onto ToolCallObservation below.
//  2. internal/turns (turns.go): a Driver field and an Options
//     field carrying the *UiBlockProducer (default: NewUiBlock-
//     Producer with the daemon sink), and in runTurn, right after
//     client.SetChunkSink(...):
//
//         client.SetToolCallSink(producerSink(rec))
//
//     where producerSink adapts the acp update to ObserveToolCall
//     with (rec.agentID, rec.threadID, rec.id) — or simply:
//
//         client.SetToolCallSink(d.uiBlocks.ToolCallSink(rec.agentID, rec.threadID, rec.id))
//
//     once ToolCallObservation mirrors acp.ToolCallUpdate (the
//     coordinator may instead make the observation the acp type).
//  3. internal/daemon: build the producer with a sink that persists
//     the question_prompt message (id
//     `question-prompt:<turnId>:<toolCallId>`, author assistant,
//     itemType question_prompt, text = the fallback-questions text,
//     uiBlock = SurfacedUiBlock.Block) and emits the `prompt` bridge
//     event. Persistence needs a store addition (coordinator-owned
//     sqlstore.go): InsertMessageWithUiBlock(ctx, ..., blockJSON) or
//     a general extra-fields insert; projectMessageRow then needs
//     the ConversationMessage.UiBlock field (teamapi store.go) for
//     the read projections in teamapi/uiblocks_projection.go to
//     have a source. Only then may DeclareUiBlocksCapabilities'
//     entries flip to announced.
//  4. The MCP bridge tool handlers (internal/mcp, coordinator):
//     offer ask_ui/acknowledge_request/request_location/
//     read_health/write_health/request_api_key to the agent so
//     opencode can call them at all (today the bridge serves only
//     the messaging tools), and block the tool call on the pending
//     answer (the pending-answer lane). Until then this producer
//     also fires for any MCP server tool whose name matches (the
//     name match strips one `openbot.`/`openbot_`/`openbot/`
//     namespace prefix, covering both the Codex dynamic-tool name
//     and the opencode MCP surface).
//
// Gating that lives outside the producer (Bun: messaging-thread and
// channel refusals, vault readiness for request_vault_item, the
// quick-acknowledgement setting, Gmail account sign-in) stays with
// the sink/handler that owns that state: VaultReady, PlanCard and
// GmailDraft in UiBlockProducerOptions are the seams. A refusal
// returns UiBlockOutcome.Refusal — the text the tool handler should
// answer the agent with (Bun refuses the tool call so the agent can
// correct its arguments and retry); an empty refusal with a nil
// block means the observation was not a ui-block tool call.

// ToolCallObservation is one tool-call event a turn observes. The
// acp seam (above) maps its ToolCallUpdate onto this shape.
type ToolCallObservation struct {
	// ToolCallID is the ACP toolCallId.
	ToolCallID string
	// Name is the tool name (update.name ?? update.title).
	Name string
	// Title is the tool call title (fallback when Name is empty).
	Title string
	// Kind is the ACP tool kind (other, read, execute, ...).
	Kind string
	// Status is pending/in_progress/completed/failed; completed and
	// failed observations never derive a block.
	Status string
	// UpdateKind is "tool_call" for the initial call and
	// "tool_call_update" for later updates (never derived from).
	UpdateKind string
	// RawInput is the tool arguments: a decoded JSON object, or a
	// JSON string/bytes carrying one.
	RawInput any
	// RawOutput is carried for the answer lane; unused here.
	RawOutput any
}

// UiBlockSurfaced is one derived block ready for the sink: the full
// normalized block plus the fallback questions surfaceUiBlock would
// persist and hold alongside it.
type UiBlockSurfaced struct {
	AgentID    string
	ThreadID   string
	TurnID     string
	ToolCallID string
	Block      teamapi.ConversationUiBlock
	Questions  []teamapi.AgentPromptQuestion
}

// UiBlockSink receives every derived block. The daemon's sink
// persists the question_prompt message and emits the prompt event.
type UiBlockSink func(UiBlockSurfaced)

// GmailDraft is the fetched-draft input send_gmail_draft derives
// its card from (Bun GmailDraft, gmail-drafts.ts, minus ids/tokens).
type GmailDraft struct {
	From        string
	To          string
	Cc          string
	Bcc         string
	Subject     string
	Body        string
	TextBody    string
	BodyCut     bool
	Attachments []string
}

// UiBlockProducerOptions builds a UiBlockProducer. Every func field
// is optional: a nil VaultReady reads false, a nil PlanCard refuses
// acknowledge_request (plan card off), a nil GmailDraft refuses
// send_gmail_draft (no draft reader wired).
type UiBlockProducerOptions struct {
	Sink       UiBlockSink
	Now        func() time.Time
	NewID      func() string
	VaultReady func() bool
	// PlanCard reports the quick-acknowledgement gate for an agent:
	// enabled, and the auto-start wait (nil = no auto answer, the
	// Bun defaults.planStartAfterMs null case).
	PlanCard func(agentID string) (enabled bool, startAfterMs *time.Duration)
	// GmailDraft fetches one draft by id (accounts, sign-in and the
	// changed-draft check stay with the fetcher/answer lane).
	GmailDraft func(ctx context.Context, draftID string) (*GmailDraft, error)
}

// UiBlockProducer derives UI blocks from tool calls. It is safe for
// concurrent use: it holds no mutable state beyond the options.
type UiBlockProducer struct {
	sink       UiBlockSink
	now        func() time.Time
	newID      func() string
	vaultReady func() bool
	planCard   func(agentID string) (bool, *time.Duration)
	gmailDraft func(ctx context.Context, draftID string) (*GmailDraft, error)
}

// NewUiBlockProducer builds the producer; a nil sink drops derived
// blocks (derivation still returns them in the outcome).
func NewUiBlockProducer(opts UiBlockProducerOptions) *UiBlockProducer {
	p := &UiBlockProducer{
		sink:       opts.Sink,
		now:        opts.Now,
		newID:      opts.NewID,
		vaultReady: opts.VaultReady,
		planCard:   opts.PlanCard,
		gmailDraft: opts.GmailDraft,
	}
	if p.now == nil {
		p.now = time.Now
	}
	if p.newID == nil {
		p.newID = newUUID
	}
	return p
}

// UiBlockOutcome is one ObserveToolCall result: Block set (and the
// sink called) on derivation, Refusal set when the tool names a
// ui-block tool but its arguments or gates refuse it, both empty
// when the observation is not a ui-block tool call.
type UiBlockOutcome struct {
	Block   *teamapi.ConversationUiBlock
	Refusal string
}

// ToolCallSink returns the closure a turn installs on its ACP
// client for one (agent, thread, turn): it derives and sinks every
// ui-block tool call of that turn, in the caller's goroutine — the
// acp seam must dispatch it off the read loop (see the file doc).
func (p *UiBlockProducer) ToolCallSink(agentID, threadID, turnID string) func(ToolCallObservation) {
	return func(obs ToolCallObservation) {
		if p == nil {
			return
		}
		p.ObserveToolCall(context.Background(), agentID, threadID, turnID, obs)
	}
}

var (
	uiBlockAPIKeyNamePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	uiBlockDraftIDPattern    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

// ObserveToolCall derives at most one block from one observation
// and sinks it. See UiBlockOutcome for the result contract.
func (p *UiBlockProducer) ObserveToolCall(ctx context.Context, agentID, threadID, turnID string, obs ToolCallObservation) UiBlockOutcome {
	if obs.UpdateKind == "tool_call_update" || obs.Status == "completed" || obs.Status == "failed" {
		return UiBlockOutcome{}
	}
	name := obs.Name
	if name == "" {
		name = obs.Title
	}
	name = uiBlockToolName(name)
	args, ok := uiBlockArgs(obs.RawInput)
	switch name {
	case "ask_ui":
		if !ok {
			return refuse("The block breaks a rule: ids and option labels must be unique, an id must not be botId or a similar name, and a value must be one of its options. Correct the block and retry.")
		}
		return p.askUi(agentID, threadID, turnID, obs.ToolCallID, args)
	case "acknowledge_request":
		if !ok {
			return refuse("OpenBot could not show this block.")
		}
		return p.acknowledgeRequest(agentID, threadID, turnID, obs.ToolCallID, args)
	case "request_location":
		if !ok {
			return refuse("OpenBot could not show this card. Use a shorter reason and retry.")
		}
		return p.requestLocation(agentID, threadID, turnID, obs.ToolCallID, args)
	case "read_health", "write_health":
		if !ok {
			return refuse("OpenBot could not show this card. Use a shorter reason and retry.")
		}
		if name == "read_health" {
			return p.readHealth(agentID, threadID, turnID, obs.ToolCallID, args)
		}
		return p.writeHealth(agentID, threadID, turnID, obs.ToolCallID, args)
	case "request_api_key":
		if !ok {
			return refuse("OpenBot could not show this form. Use a shorter title and retry.")
		}
		return p.requestAPIKey(agentID, threadID, turnID, obs.ToolCallID, args)
	case "send_gmail_draft":
		if !ok {
			return refuse("OpenBot could not show this draft.")
		}
		return p.sendGmailDraft(ctx, agentID, threadID, turnID, obs.ToolCallID, args)
	case "request_vault_item":
		if !ok {
			return refuse("OpenBot could not show this form. Use a shorter title or shorter values and retry.")
		}
		return p.requestVaultItem(agentID, threadID, turnID, obs.ToolCallID, args)
	}
	return UiBlockOutcome{}
}

func refuse(text string) UiBlockOutcome { return UiBlockOutcome{Refusal: text} }

// uiBlockToolName strips one openbot namespace prefix and lowers
// the name, covering "ask_ui", "openbot.ask_ui" and the opencode
// MCP surface "openbot_ask_ui".
func uiBlockToolName(name string) string {
	trimmed := strings.TrimSpace(name)
	lowered := strings.ToLower(trimmed)
	for _, prefix := range []string{"openbot.", "openbot_", "openbot/", "openbot:", "openbot-"} {
		if strings.HasPrefix(lowered, prefix) {
			return strings.TrimPrefix(lowered, prefix)
		}
	}
	return lowered
}

// uiBlockArgs decodes the raw input into an argument object.
func uiBlockArgs(raw any) (map[string]any, bool) {
	switch value := raw.(type) {
	case map[string]any:
		return value, true
	case string:
		var decoded any
		if err := json.Unmarshal([]byte(value), &decoded); err != nil {
			return nil, false
		}
		record, ok := decoded.(map[string]any)
		return record, ok
	case []byte:
		var decoded any
		if err := json.Unmarshal(value, &decoded); err != nil {
			return nil, false
		}
		record, ok := decoded.(map[string]any)
		return record, ok
	case json.RawMessage:
		var decoded any
		if err := json.Unmarshal(value, &decoded); err != nil {
			return nil, false
		}
		record, ok := decoded.(map[string]any)
		return record, ok
	}
	if raw == nil {
		return map[string]any{}, true
	}
	return nil, false
}

func uiBlockUTF16Len(s string) int { return len(utf16.Encode([]rune(s))) }

func uiBlockText(s string, max int) bool {
	return strings.TrimSpace(s) != "" && uiBlockUTF16Len(s) <= max
}

// uiBlockReqString is a required non-blank bounded string argument.
func uiBlockReqString(args map[string]any, key string, max int) (string, bool) {
	text, ok := args[key].(string)
	if !ok || !uiBlockText(text, max) {
		return "", false
	}
	return text, true
}

// uiBlockOptLabel is an optional non-blank label argument.
func uiBlockOptLabel(args map[string]any, key string) (*string, bool) {
	raw, present := args[key]
	if !present || raw == nil {
		return nil, true
	}
	text, ok := uiBlockReqString(args, key, teamapi.UiBlockLabelLimit)
	if !ok {
		return nil, false
	}
	return &text, true
}

func uiBlockStrptr(s string) *string { return &s }
func uiBlockBoolptr(b bool) *bool    { return &b }

func (p *UiBlockProducer) finish(agentID, threadID, turnID, toolCallID string, block teamapi.ConversationUiBlock) UiBlockOutcome {
	normalized, ok := teamapi.NormalizeConversationUiBlockValue(block)
	if !ok {
		return refuse("OpenBot could not show this block.")
	}
	spec := normalized.Spec
	questions := teamapi.UiBlockFallbackQuestions(&spec)
	if p.sink != nil {
		p.sink(UiBlockSurfaced{
			AgentID: agentID, ThreadID: threadID, TurnID: turnID, ToolCallID: toolCallID,
			Block: *normalized, Questions: questions,
		})
	}
	return UiBlockOutcome{Block: normalized}
}

func (p *UiBlockProducer) pendingBlock(blockID string, spec teamapi.UiBlockSpec) teamapi.ConversationUiBlock {
	return teamapi.ConversationUiBlock{
		Version: teamapi.UiBlockVersion,
		BlockID: blockID,
		Spec:    spec,
		State:   teamapi.UiBlockState{Status: teamapi.UiBlockStatusPending},
	}
}

// askUi derives openbot.ask_ui ({blockId?, block:{confirm spec}}).
func (p *UiBlockProducer) askUi(agentID, threadID, turnID, toolCallID string, args map[string]any) UiBlockOutcome {
	refusal := refuse("The block breaks a rule: ids and option labels must be unique, an id must not be botId or a similar name, and a value must be one of its options. Correct the block and retry.")
	rawBlock, present := args["block"]
	if !present {
		return refusal
	}
	spec, ok := teamapi.NormalizeUiBlockSpec(rawBlock)
	if !ok {
		return refusal
	}
	blockID := p.newID()
	if raw, present := args["blockId"]; present && raw != nil {
		text, isString := raw.(string)
		if !isString || !teamapi.IsUiBlockId(text) {
			return refusal
		}
		blockID = text
	}
	return p.finish(agentID, threadID, turnID, toolCallID, p.pendingBlock(blockID, *spec))
}

// acknowledgeRequest derives openbot.acknowledge_request.
func (p *UiBlockProducer) acknowledgeRequest(agentID, threadID, turnID, toolCallID string, args map[string]any) UiBlockOutcome {
	if p.planCard == nil {
		return refuse("The user has not turned on the plan card for you. Start the work without it.")
	}
	enabled, startAfterMs := p.planCard(agentID)
	if !enabled {
		return refuse("The user has not turned on the plan card for you. Start the work without it.")
	}
	message, ok := uiBlockReqString(args, "message", teamapi.UiBlockTitleLimit)
	if !ok {
		return refuse("OpenBot could not show this block.")
	}
	rawSteps, present := args["steps"].([]any)
	if !present || len(rawSteps) == 0 || len(rawSteps) > 4 {
		return refuse("OpenBot could not show this block.")
	}
	fields := make([]teamapi.UiConfirmField, 0, len(rawSteps))
	for _, rawStep := range rawSteps {
		step, isRecord := rawStep.(map[string]any)
		if !isRecord {
			return refuse("OpenBot could not show this block.")
		}
		label, okLabel := uiBlockReqString(step, "label", teamapi.UiBlockLabelLimit)
		text, okText := uiBlockReqString(step, "step", teamapi.UiBlockTextLimit)
		if !okLabel || !okText {
			return refuse("OpenBot could not show this block.")
		}
		fields = append(fields, teamapi.UiConfirmField{Label: label, Value: uiBlockStrptr(text)})
	}
	startLabel, okStart := uiBlockReqString(args, "startLabel", teamapi.UiBlockLabelLimit)
	cancelLabel, okCancel := uiBlockReqString(args, "cancelLabel", teamapi.UiBlockLabelLimit)
	if !okStart || !okCancel {
		return refuse("OpenBot could not show this block.")
	}
	alternativeLabel, okAlt := uiBlockOptLabel(args, "alternativeLabel")
	if !okAlt {
		return refuse("OpenBot could not show this block.")
	}
	actions := []teamapi.UiAction{{ID: "start", Label: startLabel, Style: uiBlockStrptr("primary")}}
	if alternativeLabel != nil {
		actions = append(actions, teamapi.UiAction{ID: "alternative", Label: *alternativeLabel})
	}
	actions = append(actions, teamapi.UiAction{ID: "cancel", Label: cancelLabel, Style: uiBlockStrptr("ghost")})
	spec := teamapi.UiBlockSpec{Type: teamapi.UiBlockTypeConfirm, Confirm: &teamapi.UiConfirmBlock{
		Type: teamapi.UiBlockTypeConfirm, Title: message, Fields: fields, Actions: actions,
	}}
	normalizedSpec, ok := teamapi.NormalizeUiBlockSpecValue(spec)
	if !ok {
		return refuse("Each button needs a different label. Correct the labels and retry.")
	}
	block := p.pendingBlock(p.newID(), *normalizedSpec)
	if startAfterMs != nil {
		at := p.now().Add(*startAfterMs).UTC().Format("2006-01-02T15:04:05.000Z")
		block.State.AutoAnswer = &teamapi.UiBlockAutoAnswer{ActionID: "start", At: at}
	}
	return p.finish(agentID, threadID, turnID, toolCallID, block)
}

// requestLocation derives openbot.request_location.
func (p *UiBlockProducer) requestLocation(agentID, threadID, turnID, toolCallID string, args map[string]any) UiBlockOutcome {
	reason, ok := uiBlockReqString(args, "reason", teamapi.UiBlockTitleLimit)
	if !ok {
		return refuse("OpenBot could not show this card. Use a shorter reason and retry.")
	}
	spec := teamapi.UiBlockSpec{Type: teamapi.UiBlockTypeForm, Form: &teamapi.UiFormBlock{
		Type:  teamapi.UiBlockTypeForm,
		Title: reason,
		Fields: []teamapi.UiFormField{{
			ID: teamapi.UiLocationFieldID, Kind: "text",
			Label: uiBlockStrptr("Your location"), Placeholder: uiBlockStrptr("City, address or place"),
			Secret: uiBlockBoolptr(true),
		}},
		Submit: uiBlockStrptr("Share"),
	}}
	normalizedSpec, ok := teamapi.NormalizeUiBlockSpecValue(spec)
	if !ok {
		return refuse("OpenBot could not show this card. Use a shorter reason and retry.")
	}
	block := p.pendingBlock(p.newID(), *normalizedSpec)
	block.Location = true
	return p.finish(agentID, threadID, turnID, toolCallID, block)
}

func uiBlockISO(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func uiBlockParseTime(text string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05Z", "2006-01-02"} {
		if parsed, err := time.Parse(layout, text); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func (p *UiBlockProducer) healthBlock(agentID, threadID, turnID, toolCallID, reason string, request *teamapi.UiBlockHealthRequest) UiBlockOutcome {
	placeholder := "Open this chat on your iPhone to save"
	if request.Action == "read" {
		placeholder = "Open this chat on your iPhone to share"
	}
	spec := teamapi.UiBlockSpec{Type: teamapi.UiBlockTypeForm, Form: &teamapi.UiFormBlock{
		Type:  teamapi.UiBlockTypeForm,
		Title: reason,
		Fields: []teamapi.UiFormField{{
			ID: teamapi.UiHealthFieldID, Kind: "text",
			Label: uiBlockStrptr("Apple Health"), Placeholder: uiBlockStrptr(placeholder),
			Secret: uiBlockBoolptr(true),
		}},
		Submit: uiBlockStrptr("Send"),
	}}
	normalizedSpec, ok := teamapi.NormalizeUiBlockSpecValue(spec)
	if !ok {
		return refuse("OpenBot could not show this card. Use a shorter reason and retry.")
	}
	block := p.pendingBlock(p.newID(), *normalizedSpec)
	block.Health = request
	return p.finish(agentID, threadID, turnID, toolCallID, block)
}

// readHealth derives openbot.read_health.
func (p *UiBlockProducer) readHealth(agentID, threadID, turnID, toolCallID string, args map[string]any) UiBlockOutcome {
	refuseCard := refuse("OpenBot could not show this card. Use a shorter reason and retry.")
	reason, ok := uiBlockReqString(args, "reason", teamapi.UiBlockTitleLimit)
	if !ok {
		return refuseCard
	}
	rawTypes, present := args["types"].([]any)
	if !present || len(rawTypes) == 0 {
		return refuseCard
	}
	types := make([]string, 0, len(rawTypes))
	for _, raw := range rawTypes {
		text, isString := raw.(string)
		if !isString {
			return refuseCard
		}
		types = append(types, text)
	}
	startText, okStart := args["start"].(string)
	if !okStart {
		return refuseCard
	}
	start, okStartTime := uiBlockParseTime(startText)
	if !okStartTime {
		return refuseCard
	}
	now := p.now()
	end := now
	if rawEnd, present := args["end"]; present && rawEnd != nil {
		endText, isString := rawEnd.(string)
		if !isString {
			return refuseCard
		}
		endTime, okEnd := uiBlockParseTime(endText)
		if !okEnd {
			return refuseCard
		}
		end = endTime
	}
	if end.After(now) {
		end = now
	}
	if !start.Before(end) {
		return refuse("start must be before end and before now.")
	}
	interval := "day"
	if rawInterval, present := args["interval"]; present && rawInterval != nil {
		text, isString := rawInterval.(string)
		if !isString {
			return refuseCard
		}
		interval = text
	}
	typesAny := make([]any, 0, len(types))
	for _, text := range types {
		typesAny = append(typesAny, text)
	}
	startISO, endISO := uiBlockISO(start), uiBlockISO(end)
	if count := teamapi.HealthReadValueCount(types, interval, startISO, endISO); count > teamapi.HealthValuesLimit {
		return refuse("This asks for about " + strconv.Itoa(count) + " values; the most is 120. Use fewer types, a longer interval or a shorter range.")
	}
	candidate := map[string]any{
		"action": "read", "types": typesAny,
		"start": startISO, "end": endISO, "interval": interval,
	}
	request, ok := teamapi.ParseHealthRequest(candidate)
	if !ok {
		return refuse("types must not repeat.")
	}
	return p.healthBlock(agentID, threadID, turnID, toolCallID, reason, request)
}

// writeHealth derives openbot.write_health.
func (p *UiBlockProducer) writeHealth(agentID, threadID, turnID, toolCallID string, args map[string]any) UiBlockOutcome {
	refuseCard := refuse("OpenBot could not show this card. Use a shorter reason and retry.")
	reason, ok := uiBlockReqString(args, "reason", teamapi.UiBlockTitleLimit)
	if !ok {
		return refuseCard
	}
	rawEntries, present := args["entries"].([]any)
	if !present || len(rawEntries) == 0 || len(rawEntries) > teamapi.HealthWriteEntriesLimit {
		return refuseCard
	}
	now := p.now()
	latest := now.Add(teamapi.HealthFutureMs * time.Millisecond)
	entries := make([]any, 0, len(rawEntries))
	for _, raw := range rawEntries {
		record, isRecord := raw.(map[string]any)
		if !isRecord {
			return refuseCard
		}
		entry := map[string]any{}
		for _, key := range []string{"type", "value", "end", "activity", "energyKcal", "distanceMeters"} {
			if value, present := record[key]; present {
				entry[key] = value
			}
		}
		startText := uiBlockISO(now)
		if value, present := record["start"]; present && value != nil {
			text, isString := value.(string)
			if !isString {
				return refuseCard
			}
			parsed, okParsed := uiBlockParseTime(text)
			if !okParsed {
				return refuseCard
			}
			startText = uiBlockISO(parsed)
		}
		entry["start"] = startText
		if _, ok := teamapi.ParseHealthRequest(map[string]any{"action": "write", "entries": []any{entry}}); !ok {
			return refuse("The entries are not valid.")
		}
		startTime, _ := uiBlockParseTime(startText)
		if startTime.After(latest) {
			return refuse("An entry is in the future.")
		}
		if rawEnd, present := entry["end"]; present && rawEnd != nil {
			endText, isString := rawEnd.(string)
			if !isString {
				return refuseCard
			}
			endTime, okEnd := uiBlockParseTime(endText)
			if !okEnd || endTime.After(latest) {
				return refuse("An entry is in the future.")
			}
		}
		entries = append(entries, entry)
	}
	request, ok := teamapi.ParseHealthRequest(map[string]any{"action": "write", "entries": entries})
	if !ok {
		return refuse("The entries are not valid.")
	}
	return p.healthBlock(agentID, threadID, turnID, toolCallID, reason, request)
}

// requestAPIKey derives openbot.request_api_key.
func (p *UiBlockProducer) requestAPIKey(agentID, threadID, turnID, toolCallID string, args map[string]any) UiBlockOutcome {
	refuseForm := refuse("OpenBot could not show this form. Use a shorter title and retry.")
	name, okName := args["name"].(string)
	if !okName || !uiBlockAPIKeyNamePattern.MatchString(name) {
		return refuseForm
	}
	title, okTitle := uiBlockReqString(args, "title", teamapi.UiBlockTitleLimit)
	if !okTitle {
		return refuseForm
	}
	placeholder, okPlaceholder := uiBlockOptLabel(args, "placeholder")
	submit, okSubmit := uiBlockOptLabel(args, "submit")
	if !okPlaceholder || !okSubmit {
		return refuseForm
	}
	vault := p.vaultReady != nil && p.vaultReady()
	keyField := teamapi.UiFormField{
		ID: "key", Kind: "text", Label: uiBlockStrptr(name),
		Required: uiBlockBoolptr(true), Secret: uiBlockBoolptr(true), Placeholder: placeholder,
	}
	fields := []teamapi.UiFormField{keyField}
	if vault {
		fields = append(fields, teamapi.UiFormField{
			ID: teamapi.UiAPIKeyScopeFieldID, Kind: "segmented",
			Label:    uiBlockStrptr("Save for"),
			Options:  []string{"All agents (Vault)", "Only this agent"},
			Required: uiBlockBoolptr(true), Value: uiBlockStrptr("All agents (Vault)"),
		})
	}
	spec := teamapi.UiBlockSpec{Type: teamapi.UiBlockTypeForm, Form: &teamapi.UiFormBlock{
		Type: teamapi.UiBlockTypeForm, Title: title, Fields: fields, Submit: submit,
	}}
	normalizedSpec, ok := teamapi.NormalizeUiBlockSpecValue(spec)
	if !ok {
		return refuseForm
	}
	block := p.pendingBlock(p.newID(), *normalizedSpec)
	block.APIKey = vault
	return p.finish(agentID, threadID, turnID, toolCallID, block)
}

// sendGmailDraft derives openbot.send_gmail_draft.
func (p *UiBlockProducer) sendGmailDraft(ctx context.Context, agentID, threadID, turnID, toolCallID string, args map[string]any) UiBlockOutcome {
	draftID, ok := args["draftId"].(string)
	if !ok || !uiBlockDraftIDPattern.MatchString(draftID) {
		return refuse("OpenBot could not show this draft.")
	}
	if p.gmailDraft == nil {
		return refuse("This OpenBot server cannot show Gmail drafts.")
	}
	draft, err := p.gmailDraft(ctx, draftID)
	if err != nil {
		return refuse(err.Error())
	}
	if draft == nil {
		return refuse("OpenBot could not show this draft.")
	}
	spec, ok := gmailSendCardSpec(draft)
	if !ok {
		return refuse("OpenBot could not show this draft.")
	}
	normalizedSpec, ok := teamapi.NormalizeUiBlockSpecValue(spec)
	if !ok {
		return refuse("OpenBot could not show this draft.")
	}
	return p.finish(agentID, threadID, turnID, toolCallID, p.pendingBlock(p.newID(), *normalizedSpec))
}

func gmailSendCardSpec(draft *GmailDraft) (teamapi.UiBlockSpec, bool) {
	pairs := [][2]string{
		{"From", draft.From},
		{"To", draft.To},
		{"Cc", draft.Cc},
		{"Bcc", draft.Bcc},
		{"Subject", subjectOrEmpty(draft.Subject)},
		{"Attachments", strings.Join(draft.Attachments, ", ")},
	}
	fenceLen := 3
	run := 0
	for _, r := range draft.Body + draft.TextBody {
		if r == '`' {
			run++
			if run+1 > fenceLen {
				fenceLen = run + 1
			}
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", fenceLen)
	block := func(text string) string { return fence + "text\n" + text + "\n" + fence }
	textVersion := ""
	if draft.TextBody != "" {
		textVersion = "\n\nMail apps that show only plain text show this version:\n\n" + block(draft.TextBody)
	}
	cut := ""
	if draft.BodyCut {
		cut = "\n\nThe email is longer. Open the draft in Gmail to read all of it."
	}
	preview := uiBlockTruncateUTF16(block(draft.Body)+textVersion+cut, teamapi.UiBlockPreviewLimit)
	fields := []teamapi.UiConfirmField{}
	for _, pair := range pairs {
		if strings.TrimSpace(pair[1]) == "" {
			continue
		}
		value := uiBlockTruncateUTF16(pair[1], teamapi.UiBlockTextLimit)
		fields = append(fields, teamapi.UiConfirmField{Label: pair[0], Value: &value})
	}
	confirm := true
	spec := teamapi.UiBlockSpec{Type: teamapi.UiBlockTypeConfirm, Confirm: &teamapi.UiConfirmBlock{
		Type:    teamapi.UiBlockTypeConfirm,
		Title:   "Send this email?",
		Fields:  fields,
		Preview: &preview,
		Actions: []teamapi.UiAction{
			{ID: "send", Label: "Send email", Style: uiBlockStrptr("primary"), Confirm: &confirm},
			{ID: "cancel", Label: "Don't send"},
		},
	}}
	return spec, true
}

func subjectOrEmpty(subject string) string {
	if subject == "" {
		// Bun substitutes the no-subject text before the trim filter.
		return "(no subject)"
	}
	return subject
}

func uiBlockTruncateUTF16(s string, max int) string {
	if uiBlockUTF16Len(s) <= max {
		return s
	}
	units := utf16.Encode([]rune(s))
	if len(units) > max {
		units = units[:max]
	}
	// Drop a trailing lone surrogate so the result stays valid UTF-8.
	if len(units) > 0 {
		last := units[len(units)-1]
		if last >= 0xDC00 && last <= 0xDFFF {
			units = units[:len(units)-1]
		}
	}
	return string(utf16.Decode(units))
}

// request_vault_item derivation (attention-registry requestVaultItem).

var uiVaultRequestFields = map[string][]string{
	"login":   {"website", "username", "password"},
	"card":    {"label", "nameOnCard", "number", "expiry", "securityCode"},
	"contact": {"label", "fullName", "address", "address2", "city", "region", "postalCode", "country", "phone", "email"},
}

var uiVaultPrefill = map[string][]string{
	"login":   {"website", "username"},
	"card":    {"label", "nameOnCard", "expMonth", "expYear"},
	"contact": {"label", "fullName", "address", "address2", "city", "region", "postalCode", "country", "phone", "email"},
}

var uiVaultRequired = map[string]bool{"website": true, "password": true, "number": true, "expiry": true}
var uiVaultSecret = map[string]bool{"password": true, "number": true, "securityCode": true}

var uiVaultLabels = map[string]string{
	"website": "Website", "username": "Username or email", "password": "Password",
	"label": "Label", "nameOnCard": "Name on card", "number": "Card number",
	"expiry": "Expiry", "securityCode": "Security code", "fullName": "Full name",
	"address": "Address", "address2": "Address line 2", "city": "City",
	"region": "State or region", "postalCode": "ZIP or postal code",
	"country": "Country code", "phone": "Phone", "email": "Email address",
}

func (p *UiBlockProducer) requestVaultItem(agentID, threadID, turnID, toolCallID string, args map[string]any) UiBlockOutcome {
	refuseForm := refuse("OpenBot could not show this form. Use a shorter title or shorter values and retry.")
	kind, ok := args["kind"].(string)
	fieldsForKind, known := uiVaultRequestFields[kind]
	if !ok || !known {
		return refuseForm
	}
	title, okTitle := uiBlockReqString(args, "title", teamapi.UiBlockTitleLimit)
	if !okTitle {
		return refuseForm
	}
	allowed := map[string]bool{}
	for _, field := range uiVaultPrefill[kind] {
		allowed[field] = true
	}
	for key, value := range args {
		if value == nil || key == "kind" || key == "title" {
			continue
		}
		if !allowed[key] {
			return refuse(key + " is not a field of a " + kind + ". You can fill in: " + strings.Join(uiVaultPrefill[kind], ", ") + ".")
		}
	}
	_, hasMonth := args["expMonth"]
	_, hasYear := args["expYear"]
	if hasMonth != hasYear {
		return refuse("Give expMonth and expYear together.")
	}
	var expMonth, expYear int
	if hasMonth {
		monthFloat, okMonth := args["expMonth"].(float64)
		yearFloat, okYear := args["expYear"].(float64)
		if !okMonth || !okYear || monthFloat != math.Trunc(monthFloat) || yearFloat != math.Trunc(yearFloat) ||
			monthFloat < 1 || monthFloat > 12 || yearFloat < 2000 || yearFloat > 2099 {
			return refuseForm
		}
		expMonth, expYear = int(monthFloat), int(yearFloat)
	}
	fields := make([]teamapi.UiFormField, 0, len(fieldsForKind))
	for _, id := range fieldsForKind {
		field := teamapi.UiFormField{ID: id, Kind: "text", Label: uiBlockStrptr(uiVaultLabels[id])}
		if uiVaultRequired[id] {
			field.Required = uiBlockBoolptr(true)
		}
		if uiVaultSecret[id] {
			field.Secret = uiBlockBoolptr(true)
		}
		if id == "expiry" {
			field.Placeholder = uiBlockStrptr("MM/YY")
		}
		var value *string
		switch {
		case id == "expiry" && hasMonth:
			text := twoDigit(expMonth) + "/" + twoDigit(expYear%100)
			value = &text
		case uiVaultSecret[id]:
			// Secret fields are never prefilled.
		default:
			if raw, present := args[id]; present {
				if text, isString := raw.(string); isString && strings.TrimSpace(text) != "" {
					trimmed := strings.TrimSpace(text)
					value = &trimmed
				}
			}
		}
		field.Value = value
		fields = append(fields, field)
	}
	spec := teamapi.UiBlockSpec{Type: teamapi.UiBlockTypeForm, Form: &teamapi.UiFormBlock{
		Type: teamapi.UiBlockTypeForm, Title: title, Fields: fields, Submit: uiBlockStrptr("Save to Vault"),
	}}
	normalizedSpec, ok := teamapi.NormalizeUiBlockSpecValue(spec)
	if !ok {
		return refuseForm
	}
	block := p.pendingBlock(p.newID(), *normalizedSpec)
	block.Vault = &teamapi.UiBlockVaultRequest{Kind: kind}
	return p.finish(agentID, threadID, turnID, toolCallID, block)
}

func twoDigit(v int) string {
	if v >= 0 && v < 10 {
		return "0" + strconv.Itoa(v)
	}
	return strconv.Itoa(v)
}
