package teamapi

import (
	"context"
	"encoding/json"
	"strings"
)

// UI block producer persistence + read projection (lane uiblocks2):
// the writing side channels2 found missing. The Bun producer chain
// (pin 5221b9a222) is openbot-tool-router tool ->
// AttentionRegistry.surfaceUiBlock (src/backend/agent/
// attention-registry.ts:2553) -> #persistQuestionPrompt (:3344),
// which appends one assistant message to the conversation snapshot:
//
//	id        question-prompt:<turnId>:<requestId>
//	turnId    the turn that ran the tool call
//	author    "assistant" (source "assistant")
//	text      questionPromptText(questions, null)
//	            (src/backend/agent/prompts.ts:449: one
//	            "Question: <question>" block per fallback question,
//	            joined by blank lines)
//	status    "completed"
//	itemType  "question_prompt"
//	questionPrompt {requestId, questions, resolution: null}
//	uiBlock   the normalized ConversationUiBlock (version 1)
//
// The Go derivation already exists (turns.UiBlockProducer); the ACP
// forwarding already exists (acp.SetToolCallSink). What was missing
// is this file: the store verbs that write that exact message_json
// shape into projection_thread_messages (the same table and keys
// the Bun host reads back — P0 data compatibility in both
// directions), the extractor the projections read from, and the
// read-side attach that puts the block on the wire.
//
// Announcement policy (capability only with route + real producer +
// hermetic test): WithUiBlocksExt announces ui-blocks-v1 and
// agent-task-ui-blocks-v1 when it wraps the agent-tasks/read
// handler over a real message source — the chain synthetic ACP
// event -> turns producer -> this persistence -> projected read is
// covered by tests in both packages. The sibling facets
// (ui-block-vault-v1, ui-block-health-v1, ui-block-location-v1,
// ui-block-auto-answer-v1, ui-block-preview-edit-v1) are projected
// onto blocks for peers that claimed them (the Add*Requests
// helpers in uiblocks_projection.go), but their capabilities stay
// UNANNOUNCED until the answer side exists in this host:
//   - vault: saving the answered form into the vault store
//     (Bun #resolvePersistedPrompt vaultSaved path);
//   - health/location: fulfilling the answered request (the
//     HealthKit values / SharedLocation capture) and returning
//     them to the blocked tool call;
//   - auto-answer: the Bun #answerAutomatically timer that answers
//     an acknowledge_request card after planStartAfterMs;
//   - preview-edit: applying UiConfirmPreviewEdit on the answer.
// Announcing any of them today would make the app render forms
// whose answers go nowhere, because the MCP bridge does not yet
// offer the ui tools to the agent and holds no pending MCP tool
// call for the answer (see the coordinator lines in
// docs/lanes/uiblocks2.md; the derivation + persistence seam below
// is what those lines plug into).
//
// Fail-open where the Bun throws: a stored block that no longer
// normalizes is dropped by the extractor instead of failing the
// whole read (WithConversationUiBlocks itself keeps the Bun throw
// for its own callers; this attach feeds it only validated
// blocks). A projection error serves the base read unchanged and
// is logged through deps.Logf — the channels2 precedent.

// UiBlockQuestionPromptItemType is itemType "question_prompt" (Bun
// #persistQuestionPrompt): the persisted card row.
const UiBlockQuestionPromptItemType = "question_prompt"

// QuestionPromptMessageID is the persisted card message id
// ("question-prompt:<turnId>:<requestId>", Bun
// #persistQuestionPrompt). requestID is the tool-call identity the
// producer observed (the ACP toolCallId in this host; the provider
// request id in Bun).
func QuestionPromptMessageID(turnID, requestID string) string {
	return "question-prompt:" + turnID + ":" + requestID
}

// UiBlockQuestionPromptText port questionPromptText(questions,
// null) (prompts.ts:449): with no resolution, each question is
// one "Question: ..." block, joined by a blank line. The answered
// form (with resolution answers) belongs to the pending-answer
// lane, which rewrites the text through UpdateMessageUiBlock.
func UiBlockQuestionPromptText(questions []AgentPromptQuestion) string {
	blocks := make([]string, 0, len(questions))
	for _, question := range questions {
		blocks = append(blocks, "Question: "+question.Question)
	}
	return strings.Join(blocks, "\n\n")
}

// UiBlockFromMessageJSON extracts the normalized UI block from one
// persisted message_json, or nil when the row carries none (or a
// malformed one: a bad stored block must never fail a conversation
// read — see the fail-open note in the file header). Mirrors
// SubagentsFromMessageJSON.
func UiBlockFromMessageJSON(raw string) *ConversationUiBlock {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		return nil
	}
	value, present := record["uiBlock"]
	if !present {
		return nil
	}
	block, ok := NormalizeConversationUiBlock(value)
	if !ok {
		return nil
	}
	return block
}

// writeMessageJSONKeys read-modify-writes selected keys of one
// message_json (other keys preserved byte-for-byte via a
// RawMessage round-trip, the AttachMessageSubagents pattern) and
// bumps the thread revision exactly like the message inserts. A
// missing row is a silent no-op.
func (s *SQLStore) writeMessageJSONKeys(ctx context.Context, threadID, messageID string, keys map[string]json.RawMessage) error {
	rows, err := s.db.Query(ctx,
		"SELECT message_json FROM projection_thread_messages WHERE thread_id = ? AND message_id = ? LIMIT 1",
		threadID, messageID)
	if err != nil {
		if isNoSuchTable(err) {
			return nil
		}
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	record := make(map[string]json.RawMessage)
	if raw := rowString(rows[0], "message_json"); strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			return err
		}
	}
	for key, value := range keys {
		record[key] = value
	}
	messageJSON, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx,
		"UPDATE projection_thread_messages SET message_json = ? WHERE thread_id = ? AND message_id = ?",
		string(messageJSON), threadID, messageID); err != nil {
		return err
	}
	_, _ = s.db.Exec(ctx,
		"UPDATE projection_threads SET last_event_sequence = last_event_sequence + 1 WHERE thread_id = ?",
		threadID)
	return nil
}

// AttachMessageUiBlock writes the block (normalized), the source
// marker and — when questions are given — the questionPrompt
// record {requestId, questions, resolution: null} onto one
// already-inserted message row (the Bun #persistQuestionPrompt
// keys). InsertMessageWithUiBlock composes the insert with this
// attach; the pending-answer lane reuses it through
// UpdateMessageUiBlock.
func (s *SQLStore) AttachMessageUiBlock(ctx context.Context, threadID, messageID string, block *ConversationUiBlock, questions []AgentPromptQuestion, requestID string) error {
	if block == nil {
		return errInvalid("uiBlock is required")
	}
	normalized, ok := NormalizeConversationUiBlockValue(*block)
	if !ok {
		return errInvalid("uiBlock is invalid")
	}
	encodedBlock, err := json.Marshal(normalized)
	if err != nil {
		return err
	}
	keys := map[string]json.RawMessage{
		"uiBlock": encodedBlock,
		"source":  json.RawMessage(`"assistant"`),
	}
	if questions != nil {
		promptRecord, err := json.Marshal(map[string]any{
			"requestId":  requestID,
			"questions":  questions,
			"resolution": nil,
		})
		if err != nil {
			return err
		}
		keys["questionPrompt"] = promptRecord
	}
	return s.writeMessageJSONKeys(ctx, threadID, messageID, keys)
}

// InsertMessageWithUiBlock appends the question_prompt card row
// (Bun #persistQuestionPrompt shape: assistant author, completed
// status, itemType question_prompt) carrying the normalized block
// and the fallback questions. The caller supplies messageID via
// QuestionPromptMessageID and text via
// UiBlockQuestionPromptText(questions).
func (s *SQLStore) InsertMessageWithUiBlock(ctx context.Context, threadID, messageID, turnID, requestID, text string, block *ConversationUiBlock, questions []AgentPromptQuestion) error {
	if block == nil {
		return errInvalid("uiBlock is required")
	}
	normalized, ok := NormalizeConversationUiBlockValue(*block)
	if !ok {
		return errInvalid("uiBlock is invalid")
	}
	if err := s.InsertMessageWithAttachments(ctx, threadID, messageID, turnID, "assistant", "completed", UiBlockQuestionPromptItemType, text, nil); err != nil {
		return err
	}
	return s.AttachMessageUiBlock(ctx, threadID, messageID, normalized, questions, requestID)
}

// UpdateMessageUiBlock rewrites one card's block (and optionally
// its text) in place — the store half of Bun
// #resolvePersistedPrompt: the answer lane writes the answered
// state (plus vault.saved / edited preview inside the block) and
// the resolution text here. The questionPrompt record is left
// untouched. A nil text keeps the stored text.
func (s *SQLStore) UpdateMessageUiBlock(ctx context.Context, threadID, messageID string, block *ConversationUiBlock, text *string) error {
	if block == nil {
		return errInvalid("uiBlock is required")
	}
	normalized, ok := NormalizeConversationUiBlockValue(*block)
	if !ok {
		return errInvalid("uiBlock is invalid")
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return err
	}
	keys := map[string]json.RawMessage{"uiBlock": encoded}
	if text != nil {
		encodedText, err := json.Marshal(*text)
		if err != nil {
			return err
		}
		keys["text"] = encodedText
	}
	return s.writeMessageJSONKeys(ctx, threadID, messageID, keys)
}

// UiBlockMessageSource is the read side WithUiBlocksExt needs:
// the raw message rows of one thread (the SQLStore satisfies it).
type UiBlockMessageSource interface {
	ListMessages(ctx context.Context, threadID string, before *OrderKey, limit int) ([]MessageRow, error)
}

// UiBlocksExtDeps is everything the ui-blocks read attach needs.
// Logf, when set, receives projection failures (the read itself
// never fails for them — fail-open, see the file header).
type UiBlocksExtDeps struct {
	Logf func(format string, args ...any)
}

func (d UiBlocksExtDeps) logf(format string, args ...any) {
	if d.Logf != nil {
		d.Logf(format, args...)
	}
}

// WithUiBlocksExt attaches the ui-blocks producer's read side: it
// wraps the POST /v1/agent-tasks/read handler with the base
// projection (WithConversationUiBlocks over the stored rows) and
// the per-claim facet re-attach, and announces ui-blocks-v1 +
// agent-task-ui-blocks-v1. The sibling capabilities get manifest
// entries (via DeclareUiBlocksCapabilities semantics) but stay
// unannounced until their answer consumers exist (file header).
// Call it once at startup AFTER the route table exists (NewRouter);
// wrapping a handler that is not installed (or a nil source)
// announces nothing. It returns the capability names this call
// announced, for the daemon to log.
func (r *Router) WithUiBlocksExt(source UiBlockMessageSource, deps UiBlocksExtDeps) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	readRefs := []RouteRef{{Method: "POST", Path: AgentTasksReadRoute}}
	for _, name := range []string{
		UiBlocksCapability, AgentTaskUiBlocksCapability, UiBlockVaultCapability,
		UiBlockHealthCapability, UiBlockLocationCapability,
		UiBlockAutoAnswerCapability, UiBlockPreviewEditCapability,
	} {
		r.ensureCapabilityDefLocked(name, readRefs)
	}
	if source == nil {
		return nil
	}
	wrapped := false
	for i := range r.routes {
		if r.routes[i].Handler == nil {
			continue
		}
		if r.routes[i].Method == "POST" && r.routes[i].Pattern == AgentTasksReadRoute {
			r.routes[i].Handler = uiBlocksExtWrapRead(r.routes[i].Handler, source, deps)
			wrapped = true
		}
	}
	if !wrapped {
		return nil
	}
	attached := []string{}
	for _, name := range []string{UiBlocksCapability, AgentTaskUiBlocksCapability} {
		r.setAnnouncedLocked(name)
		attached = append(attached, name)
	}
	return attached
}

// uiBlocksExtWrapRead projects stored uiBlocks onto the
// agent-tasks/read answer: the base block (host-only facets
// stripped) for a peer that claimed a base capability, plus each
// facet for a peer that claimed its sibling. A nil capability
// list (local socket) passes every gate (queueHoldPeerHas rule).
// Any failure serves the inner answer unchanged.
func uiBlocksExtWrapRead(next Handler, source UiBlockMessageSource, deps UiBlocksExtDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		res, err := next(ctx, req)
		if err != nil {
			return res, err
		}
		if !queueHoldPeerHas(req.Peer, UiBlocksCapability) &&
			!queueHoldPeerHas(req.Peer, AgentTaskUiBlocksCapability) {
			return res, nil
		}
		encoded, err := json.Marshal(res.Body)
		if err != nil {
			deps.logf("uiblocks_ext: marshal read answer: %v", err)
			return res, nil
		}
		var projected any
		if err := json.Unmarshal(encoded, &projected); err != nil {
			deps.logf("uiblocks_ext: decode read answer: %v", err)
			return res, nil
		}
		projectedRecord, ok := projected.(map[string]any)
		if !ok {
			return res, nil
		}
		threadID, _ := projectedRecord["threadId"].(string)
		if threadID == "" {
			return res, nil
		}
		rows, err := source.ListMessages(ctx, threadID, nil, 500)
		if err != nil {
			deps.logf("uiblocks_ext: list messages thread=%s: %v", threadID, err)
			return res, nil
		}
		sourceMessages := make([]any, 0, len(rows))
		for _, row := range rows {
			block := UiBlockFromMessageJSON(row.MessageJSON)
			if block == nil {
				continue
			}
			encoded, err := json.Marshal(block)
			if err != nil {
				continue
			}
			var decoded any
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				continue
			}
			sourceMessages = append(sourceMessages, map[string]any{
				"id":      row.MessageID,
				"uiBlock": decoded,
			})
		}
		if len(sourceMessages) == 0 {
			return res, nil
		}
		sourceAny := map[string]any{"messages": sourceMessages}
		out, err := WithConversationUiBlocks(projected, sourceAny)
		if err != nil {
			deps.logf("uiblocks_ext: project uiBlocks thread=%s: %v", threadID, err)
			return res, nil
		}
		if queueHoldPeerHas(req.Peer, UiBlockVaultCapability) {
			AddUiBlockVaultRequests(out, sourceAny)
		}
		if queueHoldPeerHas(req.Peer, UiBlockHealthCapability) {
			AddUiBlockHealthRequests(out, sourceAny)
		}
		if queueHoldPeerHas(req.Peer, UiBlockLocationCapability) {
			AddUiBlockLocationRequests(out, sourceAny)
		}
		if queueHoldPeerHas(req.Peer, UiBlockAutoAnswerCapability) {
			AddUiBlockAutoAnswers(out, sourceAny)
		}
		res.Body = out
		return res, nil
	}
}
