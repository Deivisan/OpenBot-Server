// Prompt detail/multi-select parser for held ACP requests (lane
// prompts_final): derives the Bun prompt questions (detail +
// multiSelect) from the raw wire data a session/request_permission
// call already carries, so the pending-prompt projections can ship
// them to peers that claimed prompt-detail-v1 / prompt-multi-select-v1.
//
// Evidence (fork pin 5221b9a222):
//
//   - The Bun producers of detail/multiSelect are the ask_user tool
//     fields (openbot-tools.ts:742-774: questions[] with optional
//     detail <= INPUT_LIMITS.promptQuestion and multiSelect boolean)
//     and MCP/ACP elicitations. Both are normalized host-side by
//     agent/prompts.ts: promptQuestions (153-170: id/header/question
//     fallbacks, promptQuestionDetail 148-151 = trimmed detail sliced
//     to 2000 UTF-16 units, isSecret === true, options
//     label/description, multiSelect === true only),
//     elicitationFieldQuestions (192-219: question = description ??
//     message ?? fallback, detail = first-field message piece plus a
//     hidden-options piece, multiSelect = isElicitationMultiSelect
//     98-100 = type array with choices from elicitationChoices
//     85-96: titled anyOf/oneOf consts or enum strings) and
//     secretElicitationField (61-64).
//   - In this host the same wire data arrives inside the
//     session/request_permission params: registerPending (pending.go)
//     already stores toolCall.rawInput verbatim on PendingRequest
//     (RawInput any, decoded), but nothing ever looked for questions
//     inside it. WirePendingPrompt (teamapi/pending_inputs.go) then
//     hardcodes multiSelect:false and omits detail, and no attach
//     announced prompt-detail-v1 / prompt-multi-select-v1 (inventory
//     MISSING ×2).
//
// This file is the parse half only — pure derivation, no registry
// change, no fabricated producer: when the provider's rawInput
// carries no ask_user/elicitation question shape, the parsers return
// nothing and the wire stays exactly as before. The projectors live
// in teamapi/prompts_final_pending.go; the announcement gate is
// teamapi.WithPromptsFinalCapabilities (coordinator flips it only
// after the pending list + prompt event encode points apply the
// per-peer projector — see docs/lanes/prompts_final.md).
//
// Documented divergences from the Bun normalizers:
//
//   - Question id fallback: Bun mints randomUUID() when id is absent
//     (promptQuestions:157). A pure parser must not mint ids; absent
//     ids stay "". The pending wire never uses the parsed id anyway
//     (WirePendingPrompt rides hold.QuestionID); the id matters only
//     for future multi-question surfaces.
//   - Elicitation detail: the hidden-options piece (prompts.ts:203)
//     is an i18n sourceText and this host has no i18n table, so only
//     the first-field message piece is synthesized (212). A field
//     whose detail would come solely from hidden options carries no
//     detail here.
//   - Elicitation field order: Bun walks Object.entries in document
//     order (JSON.parse keeps it). RawInput reaches us already
//     decoded into a Go map by registerPending, so the order is lost
//     before this parser runs; properties are walked in sorted-key
//     order instead. The order only affects which field counts as
//     "index 0" for the detail message piece.
//   - Ask_user header/question/options are NOT sliced (faithful to
//     promptQuestions, which relies on the tool schema's zod bounds
//     upstream); the elicitation path slices header/question/label/
//     description exactly like elicitationFieldQuestions. A safety
//     cap of INPUT_LIMITS.promptQuestions (32) bounds every list.
package acp

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"unicode/utf16"
)

// Wire bounds from INPUT_LIMITS (input-limits.ts:61-66), in UTF-16
// code units — the unit every Bun string limit uses.
const (
	// PromptsFinalPromptQuestionsMax caps one parsed question list
	// (INPUT_LIMITS.promptQuestions).
	PromptsFinalPromptQuestionsMax = 32
	// PromptsFinalPromptQuestionMaxUTF16 bounds detail and the
	// elicitation question text (INPUT_LIMITS.promptQuestion).
	PromptsFinalPromptQuestionMaxUTF16 = 2_000
	// PromptsFinalPromptHeaderMaxUTF16 bounds elicitation headers
	// (INPUT_LIMITS.promptHeader).
	PromptsFinalPromptHeaderMaxUTF16 = 120
	// PromptsFinalPromptOptionLabelMaxUTF16 bounds elicitation option
	// labels (INPUT_LIMITS.promptOptionLabel).
	PromptsFinalPromptOptionLabelMaxUTF16 = 120
	// PromptsFinalPromptOptionDescriptionMaxUTF16 bounds elicitation
	// option descriptions (INPUT_LIMITS.promptOptionDescription).
	PromptsFinalPromptOptionDescriptionMaxUTF16 = 2_000
)

// PromptsFinalQuestionOption is one parsed question option.
type PromptsFinalQuestionOption struct {
	Label       string
	Description string
}

// PromptsFinalQuestion is one parsed prompt question, normalized the
// way Bun's promptQuestions / elicitationFieldQuestions normalize
// theirs. Detail is nil when the source carried no usable detail
// (absent, non-string, or whitespace-only after the Bun trim);
// MultiSelect is true only when the source flag was exactly true
// (ask_user) or the elicitation property is a multi-choice array.
type PromptsFinalQuestion struct {
	ID          string
	Header      string
	Question    string
	Detail      *string
	IsSecret    bool
	Options     []PromptsFinalQuestionOption
	MultiSelect bool
}

var promptsFinalSecretFieldPattern = regexp.MustCompile(`(?i)api[_-]?key|secret|token|password|passphrase|credential`)

// promptsFinalRecord is the Bun isRecord check over a decoded JSON
// value.
func promptsFinalRecord(value any) (map[string]any, bool) {
	record, ok := value.(map[string]any)
	return record, ok
}

// promptsFinalStringField is the Bun getString over one field.
func promptsFinalStringField(record map[string]any, key string) (string, bool) {
	text, ok := record[key].(string)
	return text, ok
}

// promptsFinalTruncateUTF16 slices s to at most max UTF-16 code units
// (the JS String.prototype.slice unit). A trailing high surrogate
// whose low half was cut is dropped so the result stays valid UTF-8
// (teamapi.truncateUTF16 precedent); JS would keep the lone surrogate.
func promptsFinalTruncateUTF16(s string, max int) string {
	if max < 0 {
		return ""
	}
	if utf16LenCount(s) <= max {
		return s
	}
	units := utf16.Encode([]rune(s))
	units = units[:max]
	if len(units) > 0 {
		if last := units[len(units)-1]; last >= 0xD800 && last <= 0xDBFF {
			units = units[:len(units)-1]
		}
	}
	return string(utf16.Decode(units))
}

// promptsFinalDetail is promptQuestionDetail: the trimmed detail
// string sliced to the promptQuestion bound, or nil when nothing
// usable remains.
func promptsFinalDetail(record map[string]any) *string {
	text, ok := promptsFinalStringField(record, "detail")
	if !ok {
		return nil
	}
	trimmed := promptsFinalTruncateUTF16(strings.TrimSpace(text), PromptsFinalPromptQuestionMaxUTF16)
	if trimmed == "" {
		return nil
	}
	detail := trimmed
	return &detail
}

func promptsFinalIsTrue(record map[string]any, key string) bool {
	flag, ok := record[key].(bool)
	return ok && flag
}

// promptsFinalQuestionFromRecord mirrors one promptQuestions item.
func promptsFinalQuestionFromRecord(record map[string]any) PromptsFinalQuestion {
	question := PromptsFinalQuestion{
		Detail:      promptsFinalDetail(record),
		IsSecret:    promptsFinalIsTrue(record, "isSecret"),
		MultiSelect: promptsFinalIsTrue(record, "multiSelect"),
	}
	if id, ok := promptsFinalStringField(record, "id"); ok {
		question.ID = id
	}
	if header, ok := promptsFinalStringField(record, "header"); ok {
		question.Header = header
	} else {
		question.Header = "Question"
	}
	if text, ok := promptsFinalStringField(record, "question"); ok {
		question.Question = text
	} else {
		question.Question = "The agent needs more information."
	}
	if rawOptions, ok := record["options"].([]any); ok {
		options := make([]PromptsFinalQuestionOption, 0, len(rawOptions))
		for _, raw := range rawOptions {
			option, isRecord := promptsFinalRecord(raw)
			if !isRecord {
				continue
			}
			choice := PromptsFinalQuestionOption{Label: "Option"}
			if label, has := promptsFinalStringField(option, "label"); has {
				choice.Label = label
			}
			if description, has := promptsFinalStringField(option, "description"); has {
				choice.Description = description
			}
			options = append(options, choice)
		}
		question.Options = options
	}
	return question
}

// promptsFinalQuestionList parses a decoded questions array the way
// promptQuestions does (records only, capped at the
// promptQuestions bound).
func promptsFinalQuestionList(rawList []any) []PromptsFinalQuestion {
	questions := make([]PromptsFinalQuestion, 0, min(len(rawList), PromptsFinalPromptQuestionsMax))
	for _, raw := range rawList {
		if len(questions) >= PromptsFinalPromptQuestionsMax {
			break
		}
		record, ok := promptsFinalRecord(raw)
		if !ok {
			continue
		}
		questions = append(questions, promptsFinalQuestionFromRecord(record))
	}
	return questions
}

// promptsFinalDecodeRawInput accepts the shapes RawInput reaches us
// in: an already-decoded JSON value, or JSON text/bytes carrying one.
func promptsFinalDecodeRawInput(raw any) any {
	var text string
	switch value := raw.(type) {
	case string:
		text = value
	case []byte:
		text = string(value)
	case json.RawMessage:
		text = string(value)
	default:
		return raw
	}
	var decoded any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		return nil
	}
	return decoded
}

// promptsFinalIsSingleQuestion reports whether a record reads as one
// question (a question string, or detail/multiSelect markers without
// a questions array around them).
func promptsFinalIsSingleQuestion(record map[string]any) bool {
	if _, ok := promptsFinalStringField(record, "question"); ok {
		return true
	}
	if _, present := record["detail"]; present {
		return true
	}
	_, multiPresent := record["multiSelect"]
	return multiPresent
}

// promptsFinalElicitationChoices mirrors elicitationChoices: titled
// anyOf/oneOf consts first, then enum strings. It returns nil when
// the property carries no choices.
func promptsFinalElicitationChoices(property map[string]any) []PromptsFinalQuestionOption {
	source := property
	isArray := false
	if typeText, ok := promptsFinalStringField(property, "type"); ok && typeText == "array" {
		isArray = true
		if items, ok := promptsFinalRecord(property["items"]); ok {
			source = items
		} else {
			source = nil
		}
	}
	if source == nil {
		return nil
	}
	titled := func(key string) []PromptsFinalQuestionOption {
		rawList, ok := source[key].([]any)
		if !ok {
			return nil
		}
		options := make([]PromptsFinalQuestionOption, 0, len(rawList))
		for _, raw := range rawList {
			record, isRecord := promptsFinalRecord(raw)
			if !isRecord {
				continue
			}
			value, has := promptsFinalStringField(record, "const")
			if !has || value == "" {
				continue
			}
			label := value
			if title, has := promptsFinalStringField(record, "title"); has {
				label = title
			}
			description := ""
			if text, has := promptsFinalStringField(record, "description"); has {
				description = text
			}
			options = append(options, PromptsFinalQuestionOption{
				Label:       promptsFinalTruncateUTF16(label, PromptsFinalPromptOptionLabelMaxUTF16),
				Description: promptsFinalTruncateUTF16(description, PromptsFinalPromptOptionDescriptionMaxUTF16),
			})
		}
		if len(options) == 0 {
			return nil
		}
		return options
	}
	if isArray {
		if options := titled("anyOf"); options != nil {
			return options
		}
		if options := titled("oneOf"); options != nil {
			return options
		}
	} else if options := titled("oneOf"); options != nil {
		return options
	}
	rawEnum, ok := source["enum"].([]any)
	if !ok {
		return nil
	}
	options := make([]PromptsFinalQuestionOption, 0, len(rawEnum))
	for _, raw := range rawEnum {
		if value, isString := raw.(string); isString {
			options = append(options, PromptsFinalQuestionOption{
				Label: promptsFinalTruncateUTF16(value, PromptsFinalPromptOptionLabelMaxUTF16),
			})
		}
	}
	if len(options) == 0 {
		return nil
	}
	return options
}

// promptsFinalElicitationQuestions mirrors
// elicitationFieldQuestions over one requestedSchema, with the
// subject "ACP" (acpElicitationQuestions). Detail carries only the
// first-field message piece (see the file header for the hidden-
// options divergence).
func promptsFinalElicitationQuestions(params, schema map[string]any) []PromptsFinalQuestion {
	properties, ok := promptsFinalRecord(schema["properties"])
	if !ok || len(properties) == 0 {
		return nil
	}
	message := ""
	if text, has := promptsFinalStringField(params, "message"); has {
		message = strings.TrimSpace(text)
	}
	ids := make([]string, 0, len(properties))
	for id := range properties {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	questions := make([]PromptsFinalQuestion, 0, min(len(ids), PromptsFinalPromptQuestionsMax))
	for index, id := range ids {
		if len(questions) >= PromptsFinalPromptQuestionsMax {
			break
		}
		property, isRecord := promptsFinalRecord(properties[id])
		if !isRecord {
			continue
		}
		description, hasDescription := promptsFinalStringField(property, "description")
		text := "ACP needs more information."
		if hasDescription {
			text = description
		} else if message != "" {
			text = message
		}
		header := id
		if title, has := promptsFinalStringField(property, "title"); has {
			header = title
		}
		question := PromptsFinalQuestion{
			ID:       id,
			Header:   promptsFinalTruncateUTF16(header, PromptsFinalPromptHeaderMaxUTF16),
			Question: promptsFinalTruncateUTF16(text, PromptsFinalPromptQuestionMaxUTF16),
		}
		if index == 0 && hasDescription && description != "" && message != "" && message != description {
			detail := promptsFinalTruncateUTF16(message, PromptsFinalPromptQuestionMaxUTF16)
			if detail != "" {
				question.Detail = &detail
			}
		}
		if promptsFinalIsTrue(property, "writeOnly") {
			question.IsSecret = true
		} else if format, has := promptsFinalStringField(property, "format"); has && format == "password" {
			question.IsSecret = true
		} else if title, has := promptsFinalStringField(property, "title"); promptsFinalSecretFieldPattern.MatchString(id + " " + promptsFinalOrEmpty(title, has)) {
			question.IsSecret = true
		}
		choices := promptsFinalElicitationChoices(property)
		if choices != nil {
			question.Options = choices
		} else if typeText, has := promptsFinalStringField(property, "type"); has && typeText == "boolean" {
			question.Options = []PromptsFinalQuestionOption{
				{Label: "Yes"},
				{Label: "No"},
			}
		}
		if typeText, has := promptsFinalStringField(property, "type"); has && typeText == "array" && len(choices) > 0 {
			question.MultiSelect = true
		}
		questions = append(questions, question)
	}
	return questions
}

func promptsFinalOrEmpty(text string, has bool) string {
	if !has {
		return ""
	}
	return text
}

// PromptsFinalParseQuestions derives prompt questions from one raw
// value in the shapes a tool call's rawInput (or a request's params)
// carries them: an ask_user argument object ({questions:[...]}), a
// bare questions array, a single question record, an elicitation
// params object ({requestedSchema, message}), or JSON text/bytes of
// any of those. Anything else — a plain command string, a permission
// argument object, nil — yields nil: no producer, no questions.
func PromptsFinalParseQuestions(raw any) []PromptsFinalQuestion {
	decoded := promptsFinalDecodeRawInput(raw)
	if decoded == nil {
		return nil
	}
	if list, ok := decoded.([]any); ok {
		return promptsFinalQuestionList(list)
	}
	record, ok := promptsFinalRecord(decoded)
	if !ok {
		return nil
	}
	if rawQuestions, present := record["questions"]; present {
		if list, isList := rawQuestions.([]any); isList {
			return promptsFinalQuestionList(list)
		}
		return nil
	}
	if schema, ok := promptsFinalRecord(record["requestedSchema"]); ok {
		return promptsFinalElicitationQuestions(record, schema)
	}
	if promptsFinalIsSingleQuestion(record) {
		return []PromptsFinalQuestion{promptsFinalQuestionFromRecord(record)}
	}
	if nested, present := record["rawInput"]; present {
		return PromptsFinalParseQuestions(nested)
	}
	return nil
}

// PromptsFinalParsePendingParams parses the questions out of one
// session/request_permission params document. Precedence (first
// non-empty wins): toolCall.rawInput, then the params object itself
// (questions array / elicitation schema / single question), then the
// toolCall record. Malformed input yields nil.
func PromptsFinalParsePendingParams(params json.RawMessage) []PromptsFinalQuestion {
	var decoded any
	if err := json.Unmarshal(params, &decoded); err != nil {
		return nil
	}
	record, ok := promptsFinalRecord(decoded)
	if !ok {
		return nil
	}
	var toolCall map[string]any
	if rawToolCall, present := record["toolCall"]; present {
		toolCall, _ = promptsFinalRecord(rawToolCall)
	}
	if toolCall != nil {
		if rawInput, present := toolCall["rawInput"]; present {
			if questions := PromptsFinalParseQuestions(rawInput); len(questions) > 0 {
				return questions
			}
		}
	}
	if questions := PromptsFinalParseQuestions(record); len(questions) > 0 {
		return questions
	}
	if toolCall != nil {
		return PromptsFinalParseQuestions(toolCall)
	}
	return nil
}

// PromptsFinalQuestions derives the prompt questions carried by
// this held request's rawInput (the ask_user argument object when
// the provider ran the question through a tool call). A nil receiver
// or a rawInput without a question shape yields nil.
func (p *PendingRequest) PromptsFinalQuestions() []PromptsFinalQuestion {
	if p == nil {
		return nil
	}
	return PromptsFinalParseQuestions(p.RawInput)
}

// PromptsFinalPrimary returns the first parsed question — the one
// the single-question pending wire (WirePendingPrompt) projects —
// or false when the hold carries no question shape.
func (p *PendingRequest) PromptsFinalPrimary() (PromptsFinalQuestion, bool) {
	questions := p.PromptsFinalQuestions()
	if len(questions) == 0 {
		return PromptsFinalQuestion{}, false
	}
	return questions[0], true
}
