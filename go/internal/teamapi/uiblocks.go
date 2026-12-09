package teamapi

import (
	"encoding/json"
	"math"
	"regexp"
	"strings"
	"time"
)

// Conversation UI blocks (the ui-blocks* family): ui-blocks-v1,
// agent-task-ui-blocks-v1, ui-block-vault-v1, ui-block-health-v1,
// ui-block-location-v1, ui-block-auto-answer-v1 and
// ui-block-preview-edit-v1 (packages/contracts/src/ui-blocks.ts,
// team-protocol/{ui-blocks,agent-task-ui-blocks,ui-block-*}v1.ts).
//
// A conversation UI block is the card a tool call shows in the chat
// instead of plain text: a confirm, quick-replies, choice or form
// spec plus its pending/answered state, persisted on the assistant
// `question_prompt` message the prompt was surfaced with. The wire
// projections (uiblocks_projection.go) copy the block from the
// host-side source snapshot onto projected conversations under a
// 1M-unit budget, stripping the host-only fields (vault, apiKey,
// location, health, state.autoAnswer) on the base protocol and
// re-attaching each one only when the peer claimed the matching
// sibling capability.
//
// Producer ownership (honest read-only lane): deriving a block from
// a tool call lives in internal/turns (uiblocks.go there) — the Bun
// producers are the openbot-tool-router tools ask_ui,
// acknowledge_request, request_location, read_health/write_health,
// request_api_key, send_gmail_draft and request_vault_item, all
// funnelled through AttentionRegistry.surfaceUiBlock. This file is
// the contract layer both sides share: the types, the faithful
// normalize/validate port of ui-blocks.ts (every bound in UTF-16
// units, the JS `.length` unit), the health-request parser
// (health.ts parseHealthRequest) and the fallback prompt questions
// surfaceUiBlock derives from a spec. It declares the family
// capabilities unannounced (DeclareUiBlocksCapabilities): the
// coordinator flips them once the ACP tool-call sink, the
// question_prompt persistence and the ConversationMessage uiBlock
// field land (exact lines in the lane report). The answer path
// (uiBlockAnswersFromResponse / uiBlockOutcomeText /
// uiBlockResponseFromAnswers) is pending-prompt machinery and stays
// with that lane; only response validation, which normalization
// needs, is ported here.

// Capability names (the pinned *-v1 contracts).
const (
	UiBlocksCapability           = "ui-blocks-v1"
	AgentTaskUiBlocksCapability  = "agent-task-ui-blocks-v1"
	UiBlockVaultCapability       = "ui-block-vault-v1"
	UiBlockHealthCapability      = "ui-block-health-v1"
	UiBlockLocationCapability    = "ui-block-location-v1"
	UiBlockAutoAnswerCapability  = "ui-block-auto-answer-v1"
	UiBlockPreviewEditCapability = "ui-block-preview-edit-v1"
)

// UiBlockVersion is UI_BLOCK_VERSION: the only block version.
const UiBlockVersion = 1

// Wire limits (UI_BLOCK_LIMITS in ui-blocks.ts), in UTF-16 units.
const (
	UiBlockSpecJSONLimit         = 64_000
	UiBlockResponseJSONLimit     = 16_000
	UiBlockIDLimit               = 64
	UiBlockTitleLimit            = 200
	UiBlockLabelLimit            = 120
	UiBlockMetaLimit             = 60
	UiBlockTextLimit             = 2_000
	UiBlockPreviewLimit          = 8_000
	UiBlockFieldValueLimit       = 8_000
	UiBlockOutcomeLimit          = 300
	UiBlockActionsLimit          = 4
	UiBlockQuickRepliesLimit     = 8
	UiBlockChoiceOptionsLimit    = 20
	UiBlockConfirmFieldsLimit    = 8
	UiBlockFormFieldsLimit       = 20
	UiBlockSelectOptionsLimit    = 50
	UiBlockSegmentedOptionsLimit = 6
	UiBlockHoldMinMs             = 400
	UiBlockHoldMaxMs             = 3_000
	UiBlockTimestampLimit        = 160
)

// Special action/question ids (ui-blocks.ts).
const (
	UiBlockSubmitActionID     = "submit"
	UiBlockTextActionID       = "_text"
	UiChoiceValuesKey         = "selected"
	UiConfirmActionQuestionID = "action"
	UiQuickRepliesQuestionID  = "reply"
	UiChoiceQuestionID        = "choice"
	UiConfirmEditActionID     = "edit_preview"
	UiConfirmPreviewAnswerID  = "_preview"
	UiAPIKeyScopeFieldID      = "scope"
	UiLocationFieldID         = "location"
	UiHealthFieldID           = "health"
)

// Vault text limit for a saved item's name (VAULT_TEXT_LIMIT).
const uiBlockVaultTextLimit = 512

// Prompt-question limits (INPUT_LIMITS in input-limits.ts) the
// fallback questions clip to.
const (
	uiBlockPromptOptionsLimit     = 5
	uiBlockPromptHeaderLimit      = 120
	uiBlockPromptQuestionLimit    = 2_000
	uiBlockPromptOptionLabelLimit = 120
	uiBlockPromptOptionDescLimit  = 2_000
	uiBlockAccountNameLimit       = 120
	uiBlockIdentifierLimit        = 128
)

// UiBlock types and statuses (UI_BLOCK_TYPES / UI_BLOCK_STATUSES).
const (
	UiBlockTypeConfirm      = "confirm"
	UiBlockTypeQuickReplies = "quick_replies"
	UiBlockTypeChoice       = "choice"
	UiBlockTypeForm         = "form"
)

const (
	UiBlockStatusPending  = "pending"
	UiBlockStatusAnswered = "answered"
	UiBlockStatusExpired  = "expired"
	UiBlockStatusClosed   = "closed"
)

var uiBlockIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)
var uiBlockLast4Pattern = regexp.MustCompile(`^\d{4}$`)
var uiBlockDatePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

var uiBlockLegacyKeyIDs = map[string]bool{
	"botId": true, "recipientBotId": true, "recipientBotIds": true, "senderBotId": true,
}

var uiActionStyles = map[string]bool{
	"primary": true, "secondary": true, "ghost": true, "danger": true,
}

var uiVaultBrands = map[string]bool{
	"visa": true, "mastercard": true, "amex": true, "discover": true,
}

// IsUiBlockId mirrors isUiBlockId: 1-64 chars of [A-Za-z0-9_.:-], no
// leading underscore, and not a legacy routing key id.
func IsUiBlockId(value any) bool {
	text, ok := value.(string)
	return ok && isUiBlockId(text)
}

func isUiBlockId(text string) bool {
	return uiBlockIDPattern.MatchString(text) && !strings.HasPrefix(text, "_") && !uiBlockLegacyKeyIDs[text]
}

// UiAction is one confirm action button.
type UiAction struct {
	ID      string  `json:"id"`
	Label   string  `json:"label"`
	Style   *string `json:"style,omitempty"`
	Confirm *bool   `json:"confirm,omitempty"`
}

// UiOption is one quick-reply/choice option.
type UiOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// UiChoiceOption extends UiOption with meta/selected.
type UiChoiceOption struct {
	ID       string  `json:"id"`
	Label    string  `json:"label"`
	Meta     *string `json:"meta,omitempty"`
	Selected *bool   `json:"selected,omitempty"`
}

// UiConfirmField is one confirm field: either a fixed value or a
// select whose chosen option rides the response under Select.
type UiConfirmField struct {
	Label   string   `json:"label"`
	Value   *string  `json:"value,omitempty"`
	Select  *string  `json:"select,omitempty"`
	Options []string `json:"options,omitempty"`
}

// UiFormField is one form field (text/textarea/select/segmented/date).
type UiFormField struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"`
	Label       *string  `json:"label,omitempty"`
	Options     []string `json:"options,omitempty"`
	Required    *bool    `json:"required,omitempty"`
	Placeholder *string  `json:"placeholder,omitempty"`
	Value       *string  `json:"value,omitempty"`
	Secret      *bool    `json:"secret,omitempty"`
}

// UiConfirmBlock is the confirm spec.
type UiConfirmBlock struct {
	Type        string           `json:"type"`
	Title       string           `json:"title"`
	Danger      *bool            `json:"danger,omitempty"`
	ConfirmHold *int             `json:"confirmHold,omitempty"`
	Fields      []UiConfirmField `json:"fields,omitempty"`
	Preview     *string          `json:"preview,omitempty"`
	Actions     []UiAction       `json:"actions"`
}

// UiQuickRepliesBlock is the quick_replies spec.
type UiQuickRepliesBlock struct {
	Type      string     `json:"type"`
	Title     *string    `json:"title,omitempty"`
	Options   []UiOption `json:"options"`
	AllowText *bool      `json:"allowText,omitempty"`
}

// UiChoiceBlock is the choice spec.
type UiChoiceBlock struct {
	Type     string           `json:"type"`
	Title    string           `json:"title"`
	Multiple *bool            `json:"multiple,omitempty"`
	Options  []UiChoiceOption `json:"options"`
	Submit   *string          `json:"submit,omitempty"`
}

// UiFormBlock is the form spec.
type UiFormBlock struct {
	Type   string        `json:"type"`
	Title  string        `json:"title"`
	Fields []UiFormField `json:"fields"`
	Submit *string       `json:"submit,omitempty"`
}

// UiBlockSpec is the spec union. Exactly one variant is set.
type UiBlockSpec struct {
	Type         string
	Confirm      *UiConfirmBlock
	QuickReplies *UiQuickRepliesBlock
	Choice       *UiChoiceBlock
	Form         *UiFormBlock
}

// MarshalJSON renders the set variant (with its type tag).
func (s UiBlockSpec) MarshalJSON() ([]byte, error) {
	switch {
	case s.Confirm != nil:
		return json.Marshal(s.Confirm)
	case s.QuickReplies != nil:
		return json.Marshal(s.QuickReplies)
	case s.Choice != nil:
		return json.Marshal(s.Choice)
	case s.Form != nil:
		return json.Marshal(s.Form)
	}
	return nil, errInvalid("ui block spec has no variant")
}

// UnmarshalJSON decodes by the type tag WITHOUT validating: callers
// that need the contract validation use NormalizeUiBlockSpec.
func (s *UiBlockSpec) UnmarshalJSON(data []byte) error {
	var tag struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &tag); err != nil {
		return err
	}
	s.Type = tag.Type
	switch tag.Type {
	case UiBlockTypeConfirm:
		s.Confirm = &UiConfirmBlock{}
		return json.Unmarshal(data, s.Confirm)
	case UiBlockTypeQuickReplies:
		s.QuickReplies = &UiQuickRepliesBlock{}
		return json.Unmarshal(data, s.QuickReplies)
	case UiBlockTypeChoice:
		s.Choice = &UiChoiceBlock{}
		return json.Unmarshal(data, s.Choice)
	case UiBlockTypeForm:
		s.Form = &UiFormBlock{}
		return json.Unmarshal(data, s.Form)
	}
	return errInvalid("ui block spec type is invalid")
}

// Helpers on the union, mirroring the Bun accessors.

// SpecType returns the spec type tag.
func (s UiBlockSpec) SpecType() string { return s.Type }

// IsSecretFormField reports whether field is a secret text field.
func IsSecretFormField(field UiFormField) bool {
	return field.Kind == "text" && field.Secret != nil && *field.Secret
}

func (s UiBlockSpec) actions() []UiAction {
	if s.Confirm != nil {
		return s.Confirm.Actions
	}
	return nil
}

// UiBlockValue is a response value: a string, or a string list for
// multi-select choice answers.
type UiBlockValue = any

// UiBlockResponse is a validated answer to a block.
type UiBlockResponse struct {
	ActionID string                  `json:"actionId"`
	Values   map[string]UiBlockValue `json:"values,omitempty"`
	Text     *string                 `json:"text,omitempty"`
}

// ConversationUiBlockSender is a block responder identity.
type ConversationUiBlockSender struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// UiBlockAutoAnswer schedules an automatic answer (acknowledge card).
type UiBlockAutoAnswer struct {
	ActionID string `json:"actionId"`
	At       string `json:"at"`
	Done     *bool  `json:"done,omitempty"`
}

// UiBlockState is the block lifecycle state.
type UiBlockState struct {
	Status      string                     `json:"status"`
	Response    *UiBlockResponse           `json:"response,omitempty"`
	RespondedBy *ConversationUiBlockSender `json:"respondedBy,omitempty"`
	RespondedAt *string                    `json:"respondedAt,omitempty"`
	Outcome     *string                    `json:"outcome,omitempty"`
	AutoAnswer  *UiBlockAutoAnswer         `json:"autoAnswer,omitempty"`
}

// UiVaultSavedItem is the vault item a vault block saved.
type UiVaultSavedItem struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Brand *string `json:"brand,omitempty"`
	Last4 *string `json:"last4,omitempty"`
}

// UiBlockVaultRequest asks for a vault login/card/contact form.
type UiBlockVaultRequest struct {
	Kind  string            `json:"kind"`
	Saved *UiVaultSavedItem `json:"saved,omitempty"`
}

// ConversationUiBlock is the persisted block (version 1).
type ConversationUiBlock struct {
	Version  int                   `json:"version"`
	BlockID  string                `json:"blockId"`
	Spec     UiBlockSpec           `json:"spec"`
	State    UiBlockState          `json:"state"`
	Vault    *UiBlockVaultRequest  `json:"vault,omitempty"`
	APIKey   bool                  `json:"apiKey,omitempty"`
	Location bool                  `json:"location,omitempty"`
	Health   *UiBlockHealthRequest `json:"health,omitempty"`
}

// AgentPromptQuestion is one fallback prompt question.
type AgentPromptQuestion struct {
	ID          string              `json:"id"`
	Header      string              `json:"header"`
	Question    string              `json:"question"`
	Detail      *string             `json:"detail,omitempty"`
	IsSecret    bool                `json:"isSecret"`
	Options     []AgentPromptOption `json:"options"`
	MultiSelect *bool               `json:"multiSelect,omitempty"`
}

// AgentPromptOption is one fallback question option.
type AgentPromptOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

// --- health requests (health.ts) -------------------------------------------

// Health types (HEALTH_TYPES).
var HealthTypes = []string{
	"steps", "distance", "activeEnergy", "heartRate", "restingHeartRate",
	"heartRateVariability", "sleep", "workouts", "weight", "bodyFat",
	"water", "caffeine", "dietaryEnergy", "protein", "carbohydrates",
	"fat", "mindfulMinutes",
}

var healthTypeSet = func() map[string]bool {
	out := make(map[string]bool, len(HealthTypes))
	for _, t := range HealthTypes {
		out[t] = true
	}
	return out
}()

var healthWritableQuantityRanges = map[string][2]float64{
	"steps": {1, 100_000}, "distance": {1, 500_000},
	"activeEnergy": {1, 20_000}, "heartRate": {20, 300},
	"weight": {1, 700}, "bodyFat": {1, 90}, "water": {1, 10_000},
	"caffeine": {1, 2_000}, "dietaryEnergy": {1, 20_000},
	"protein": {0.1, 1_000}, "carbohydrates": {0.1, 2_000},
	"fat": {0.1, 1_000},
}

var healthIntervalTypes = map[string]bool{"sleep": true, "mindfulMinutes": true}

var healthWorkoutActivities = map[string]bool{
	"running": true, "walking": true, "cycling": true, "swimming": true,
	"hiking": true, "yoga": true, "strengthTraining": true, "hiit": true,
	"elliptical": true, "rowing": true, "dance": true, "pilates": true,
	"tennis": true, "soccer": true, "basketball": true, "climbing": true,
	"crossTraining": true, "stairs": true, "coreTraining": true,
	"mindAndBody": true, "other": true,
}

var healthIntervals = map[string]bool{
	"day": true, "week": true, "month": true, "total": true,
}

// Health limits (HEALTH_LIMITS).
const (
	HealthRangeDays              = 400
	HealthValuesLimit            = 120
	HealthWriteEntriesLimit      = 20
	HealthEntryHours             = 24
	HealthWorkoutEnergyKcalLimit = 20_000
	HealthWorkoutDistanceLimit   = 500_000
	HealthFutureMs               = 5 * 60_000
)

// HealthWriteEntry is one write entry (quantity, interval or workout).
type HealthWriteEntry struct {
	Type           string   `json:"type"`
	Value          *float64 `json:"value,omitempty"`
	Start          string   `json:"start"`
	End            *string  `json:"end,omitempty"`
	Activity       *string  `json:"activity,omitempty"`
	EnergyKcal     *float64 `json:"energyKcal,omitempty"`
	DistanceMeters *float64 `json:"distanceMeters,omitempty"`
}

// UiBlockHealthRequest is a health read or write request.
type UiBlockHealthRequest struct {
	Action   string             `json:"action"`
	Types    []string           `json:"types,omitempty"`
	Start    string             `json:"start,omitempty"`
	End      string             `json:"end,omitempty"`
	Interval string             `json:"interval,omitempty"`
	Entries  []HealthWriteEntry `json:"entries,omitempty"`
}

func healthParseTime(value any) (time.Time, bool) {
	text, ok := value.(string)
	if !ok || utf16Len(text) > 40 {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05Z", "2006-01-02"} {
		if parsed, err := time.Parse(layout, text); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func healthISOTime(value any) (string, bool) {
	parsed, ok := healthParseTime(value)
	if !ok {
		return "", false
	}
	return parsed.UTC().Format("2006-01-02T15:04:05.000Z"), true
}

func healthBucketLimit(interval string, startMs, endMs int64) int64 {
	span := endMs - startMs
	if span < 0 {
		span = 0
	}
	const dayMs = 86_400_000
	switch interval {
	case "total":
		return 1
	case "week":
		return (span+7*dayMs-1)/(7*dayMs) + 1
	case "month":
		return (span+28*dayMs-1)/(28*dayMs) + 1
	default: // day
		return (span+dayMs-1)/dayMs + 1
	}
}

// HealthReadValueCount mirrors healthReadValueCount.
func HealthReadValueCount(types []string, interval, start, end string) int {
	series := 0
	for _, t := range types {
		if t != "workouts" {
			series++
		}
	}
	startTime, err1 := time.Parse(time.RFC3339Nano, start)
	endTime, err2 := time.Parse(time.RFC3339Nano, end)
	if err1 != nil || err2 != nil {
		return 0
	}
	return series * int(healthBucketLimit(interval, startTime.UnixMilli(), endTime.UnixMilli()))
}

func parseHealthReadRequest(record map[string]any) (*UiBlockHealthRequest, bool) {
	rawTypes, ok := record["types"].([]any)
	if !ok || len(rawTypes) == 0 || len(rawTypes) > len(HealthTypes) {
		return nil, false
	}
	types := make([]string, 0, len(rawTypes))
	seen := map[string]bool{}
	for _, raw := range rawTypes {
		text, ok := raw.(string)
		if !ok || !healthTypeSet[text] || seen[text] {
			return nil, false
		}
		seen[text] = true
		types = append(types, text)
	}
	start, okStart := healthISOTime(record["start"])
	end, okEnd := healthISOTime(record["end"])
	interval, okInterval := record["interval"].(string)
	if !okInterval || !okStart || !okEnd || !healthIntervals[interval] {
		return nil, false
	}
	startTime, _ := time.Parse(time.RFC3339Nano, start)
	endTime, _ := time.Parse(time.RFC3339Nano, end)
	spanMs := endTime.UnixMilli() - startTime.UnixMilli()
	if spanMs <= 0 || spanMs > int64(HealthRangeDays)*86_400_000 {
		return nil, false
	}
	req := &UiBlockHealthRequest{Action: "read", Types: types, Start: start, End: end, Interval: interval}
	if HealthReadValueCount(types, interval, start, end) > HealthValuesLimit {
		return nil, false
	}
	return req, true
}

func parseHealthSpan(record map[string]any) (string, string, bool) {
	start, okStart := healthISOTime(record["start"])
	end, okEnd := healthISOTime(record["end"])
	if !okStart || !okEnd {
		return "", "", false
	}
	startTime, _ := time.Parse(time.RFC3339Nano, start)
	endTime, _ := time.Parse(time.RFC3339Nano, end)
	span := endTime.UnixMilli() - startTime.UnixMilli()
	if span <= 0 || span > int64(HealthEntryHours)*3_600_000 {
		return "", "", false
	}
	return start, end, true
}

func healthFiniteIn(value any, min, max float64) (float64, bool) {
	num, ok := value.(float64)
	return num, ok && !math.IsNaN(num) && !math.IsInf(num, 0) && num >= min && num <= max
}

func parseHealthWriteEntry(value any) (HealthWriteEntry, bool) {
	record, ok := value.(map[string]any)
	if !ok {
		return HealthWriteEntry{}, false
	}
	typ, _ := record["type"].(string)
	if bounds, isQuantity := healthWritableQuantityRanges[typ]; isQuantity {
		start, okStart := healthISOTime(record["start"])
		number, okNumber := healthFiniteIn(record["value"], bounds[0], bounds[1])
		if !okStart || !okNumber {
			return HealthWriteEntry{}, false
		}
		entry := HealthWriteEntry{Type: typ, Value: &number, Start: start}
		if record["end"] != nil {
			_, end, okSpan := parseHealthSpan(record)
			if !okSpan {
				return HealthWriteEntry{}, false
			}
			entry.End = &end
		}
		return entry, true
	}
	if healthIntervalTypes[typ] {
		start, end, okSpan := parseHealthSpan(record)
		if !okSpan {
			return HealthWriteEntry{}, false
		}
		return HealthWriteEntry{Type: typ, Start: start, End: &end}, true
	}
	activity, okActivity := record["activity"].(string)
	if typ != "workouts" || !okActivity || !healthWorkoutActivities[activity] {
		return HealthWriteEntry{}, false
	}
	start, end, okSpan := parseHealthSpan(record)
	if !okSpan {
		return HealthWriteEntry{}, false
	}
	entry := HealthWriteEntry{Type: "workouts", Activity: &activity, Start: start, End: &end}
	if record["energyKcal"] != nil {
		number, ok := healthFiniteIn(record["energyKcal"], 1, HealthWorkoutEnergyKcalLimit)
		if !ok {
			return HealthWriteEntry{}, false
		}
		entry.EnergyKcal = &number
	}
	if record["distanceMeters"] != nil {
		number, ok := healthFiniteIn(record["distanceMeters"], 1, HealthWorkoutDistanceLimit)
		if !ok {
			return HealthWriteEntry{}, false
		}
		entry.DistanceMeters = &number
	}
	return entry, true
}

func parseHealthWriteRequest(record map[string]any) (*UiBlockHealthRequest, bool) {
	rawEntries, ok := record["entries"].([]any)
	if !ok || len(rawEntries) == 0 || len(rawEntries) > HealthWriteEntriesLimit {
		return nil, false
	}
	entries := make([]HealthWriteEntry, 0, len(rawEntries))
	for _, raw := range rawEntries {
		entry, ok := parseHealthWriteEntry(raw)
		if !ok {
			return nil, false
		}
		entries = append(entries, entry)
	}
	return &UiBlockHealthRequest{Action: "write", Entries: entries}, true
}

// ParseHealthRequest mirrors parseHealthRequest: a read or write
// health request, or nil when invalid.
func ParseHealthRequest(value any) (*UiBlockHealthRequest, bool) {
	record, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	switch record["action"] {
	case "read":
		return parseHealthReadRequest(record)
	case "write":
		return parseHealthWriteRequest(record)
	}
	return nil, false
}

// CopyHealthRequest mirrors copyHealthRequest (deep copy).
func CopyHealthRequest(request *UiBlockHealthRequest) *UiBlockHealthRequest {
	if request == nil {
		return nil
	}
	copied := *request
	if request.Types != nil {
		copied.Types = append([]string(nil), request.Types...)
	}
	if request.Entries != nil {
		copied.Entries = append([]HealthWriteEntry(nil), request.Entries...)
	}
	return &copied
}

// HealthTypesOf mirrors healthTypesOf.
func HealthTypesOf(request *UiBlockHealthRequest) []string {
	if request == nil {
		return nil
	}
	if request.Action == "read" {
		return append([]string(nil), request.Types...)
	}
	seen := map[string]bool{}
	out := []string{}
	for _, entry := range request.Entries {
		if !seen[entry.Type] {
			seen[entry.Type] = true
			out = append(out, entry.Type)
		}
	}
	return out
}

// --- spec/block normalization (ui-blocks.ts) -------------------------------

func uiBlockJSONLen(value any) int {
	encoded, err := json.Marshal(value)
	if err != nil {
		return math.MaxInt32
	}
	return utf16Len(string(encoded))
}

func uiBlockRecord(value any) (map[string]any, bool) {
	record, ok := value.(map[string]any)
	return record, ok
}

func uiBlockString(value any, max int, nonBlank bool) (string, bool) {
	text, ok := value.(string)
	if !ok || utf16Len(text) > max {
		return "", false
	}
	if nonBlank && strings.TrimSpace(text) == "" {
		return "", false
	}
	return text, true
}

func uiBlockOptString(record map[string]any, key string, max int) (*string, bool) {
	raw, present := record[key]
	if !present {
		return nil, true
	}
	text, ok := uiBlockString(raw, max, true)
	if !ok {
		return nil, false
	}
	return &text, true
}

func uiBlockOptBool(record map[string]any, key string) (*bool, bool) {
	raw, present := record[key]
	if !present {
		return nil, true
	}
	flag, ok := raw.(bool)
	if !ok {
		return nil, false
	}
	return &flag, true
}

func uiBlockArray(value any, min, max int) ([]any, bool) {
	list, ok := value.([]any)
	if !ok || len(list) < min || len(list) > max {
		return nil, false
	}
	return list, true
}

func uiBlockUnique(values []string) bool {
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if seen[value] {
			return false
		}
		seen[value] = true
	}
	return true
}

func uiBlockLowerTrim(text string) string { return strings.ToLower(strings.TrimSpace(text)) }

func readUiAction(value any) (UiAction, bool) {
	record, ok := uiBlockRecord(value)
	if !ok {
		return UiAction{}, false
	}
	id, ok := record["id"].(string)
	if !ok || !isUiBlockId(id) {
		return UiAction{}, false
	}
	label, ok := uiBlockString(record["label"], UiBlockLabelLimit, true)
	if !ok {
		return UiAction{}, false
	}
	action := UiAction{ID: id, Label: label}
	if raw, present := record["style"]; present {
		style, ok := raw.(string)
		if !ok || !uiActionStyles[style] {
			return UiAction{}, false
		}
		action.Style = &style
	}
	confirm, ok := uiBlockOptBool(record, "confirm")
	if !ok {
		return UiAction{}, false
	}
	action.Confirm = confirm
	return action, true
}

func readUiActions(value any, min int) ([]UiAction, bool) {
	list, ok := uiBlockArray(value, min, UiBlockActionsLimit)
	if !ok {
		return nil, false
	}
	actions := make([]UiAction, 0, len(list))
	ids := make([]string, 0, len(list))
	for _, raw := range list {
		action, ok := readUiAction(raw)
		if !ok {
			return nil, false
		}
		actions = append(actions, action)
		ids = append(ids, action.ID)
	}
	if !uiBlockUnique(ids) {
		return nil, false
	}
	return actions, true
}

func readUiOption(value any) (UiOption, bool) {
	record, ok := uiBlockRecord(value)
	if !ok {
		return UiOption{}, false
	}
	id, ok := record["id"].(string)
	if !ok || !isUiBlockId(id) {
		return UiOption{}, false
	}
	label, ok := uiBlockString(record["label"], UiBlockLabelLimit, true)
	if !ok {
		return UiOption{}, false
	}
	return UiOption{ID: id, Label: label}, true
}

func checkUiUniqueOptions(ids, labels []string) bool {
	return uiBlockUnique(ids) && uiBlockUnique(labels)
}

func readUiStringOptions(value any, max int) ([]string, bool) {
	list, ok := uiBlockArray(value, 1, max)
	if !ok {
		return nil, false
	}
	options := make([]string, 0, len(list))
	lowered := make([]string, 0, len(list))
	for _, raw := range list {
		text, ok := uiBlockString(raw, UiBlockLabelLimit, true)
		if !ok {
			return nil, false
		}
		options = append(options, text)
		lowered = append(lowered, uiBlockLowerTrim(text))
	}
	if !uiBlockUnique(lowered) {
		return nil, false
	}
	return options, true
}

func readUiConfirmField(value any) (UiConfirmField, bool) {
	record, ok := uiBlockRecord(value)
	if !ok {
		return UiConfirmField{}, false
	}
	label, ok := uiBlockString(record["label"], UiBlockLabelLimit, true)
	if !ok {
		return UiConfirmField{}, false
	}
	if rawSelect, present := record["select"]; present {
		selectID, ok := rawSelect.(string)
		if !ok || !isUiBlockId(selectID) || selectID == UiConfirmActionQuestionID {
			return UiConfirmField{}, false
		}
		options, ok := readUiStringOptions(record["options"], UiBlockSelectOptionsLimit)
		if !ok {
			return UiConfirmField{}, false
		}
		return UiConfirmField{Label: label, Select: &selectID, Options: options}, true
	}
	text, ok := uiBlockString(record["value"], UiBlockTextLimit, false)
	if !ok {
		return UiConfirmField{}, false
	}
	return UiConfirmField{Label: label, Value: &text}, true
}

func readUiConfirm(record map[string]any) (*UiConfirmBlock, bool) {
	title, ok := uiBlockString(record["title"], UiBlockTitleLimit, true)
	if !ok {
		return nil, false
	}
	actions, ok := readUiActions(record["actions"], 1)
	if !ok {
		return nil, false
	}
	block := &UiConfirmBlock{Type: UiBlockTypeConfirm, Title: title, Actions: actions}
	danger, ok := uiBlockOptBool(record, "danger")
	if !ok {
		return nil, false
	}
	block.Danger = danger
	if raw, present := record["confirmHold"]; present {
		number, ok := raw.(float64)
		if !ok || math.IsNaN(number) || math.IsInf(number, 0) || number != math.Trunc(number) ||
			number < UiBlockHoldMinMs || number > UiBlockHoldMaxMs {
			return nil, false
		}
		hold := int(number)
		block.ConfirmHold = &hold
	}
	if _, present := record["fields"]; present {
		list, ok := uiBlockArray(record["fields"], 0, UiBlockConfirmFieldsLimit)
		if !ok {
			return nil, false
		}
		fields := make([]UiConfirmField, 0, len(list))
		selects := []string{}
		for _, raw := range list {
			field, ok := readUiConfirmField(raw)
			if !ok {
				return nil, false
			}
			if field.Select != nil {
				selects = append(selects, *field.Select)
			}
			fields = append(fields, field)
		}
		if !uiBlockUnique(selects) {
			return nil, false
		}
		block.Fields = fields
	}
	preview, ok := uiBlockOptString(record, "preview", UiBlockPreviewLimit)
	if !ok {
		return nil, false
	}
	block.Preview = preview
	labels := make([]string, 0, len(actions))
	for _, action := range actions {
		labels = append(labels, uiBlockLowerTrim(action.Label))
	}
	if !uiBlockUnique(labels) {
		return nil, false
	}
	return block, true
}

func readUiQuickReplies(record map[string]any) (*UiQuickRepliesBlock, bool) {
	list, ok := uiBlockArray(record["options"], 1, UiBlockQuickRepliesLimit)
	if !ok {
		return nil, false
	}
	options := make([]UiOption, 0, len(list))
	ids, labels := []string{}, []string{}
	for _, raw := range list {
		option, ok := readUiOption(raw)
		if !ok {
			return nil, false
		}
		options = append(options, option)
		ids = append(ids, option.ID)
		labels = append(labels, uiBlockLowerTrim(option.Label))
	}
	if !checkUiUniqueOptions(ids, labels) {
		return nil, false
	}
	block := &UiQuickRepliesBlock{Type: UiBlockTypeQuickReplies, Options: options}
	title, ok := uiBlockOptString(record, "title", UiBlockTitleLimit)
	if !ok {
		return nil, false
	}
	block.Title = title
	allowText, ok := uiBlockOptBool(record, "allowText")
	if !ok {
		return nil, false
	}
	block.AllowText = allowText
	return block, true
}

func readUiChoiceOption(value any) (UiChoiceOption, bool) {
	option, ok := readUiOption(value)
	if !ok {
		return UiChoiceOption{}, false
	}
	record, _ := uiBlockRecord(value)
	out := UiChoiceOption{ID: option.ID, Label: option.Label}
	meta, ok := uiBlockOptString(record, "meta", UiBlockMetaLimit)
	if !ok {
		return UiChoiceOption{}, false
	}
	out.Meta = meta
	selected, ok := uiBlockOptBool(record, "selected")
	if !ok {
		return UiChoiceOption{}, false
	}
	out.Selected = selected
	return out, true
}

func readUiChoice(record map[string]any) (*UiChoiceBlock, bool) {
	list, ok := uiBlockArray(record["options"], 1, UiBlockChoiceOptionsLimit)
	if !ok {
		return nil, false
	}
	options := make([]UiChoiceOption, 0, len(list))
	ids, labels := []string{}, []string{}
	selectedCount := 0
	for _, raw := range list {
		option, ok := readUiChoiceOption(raw)
		if !ok {
			return nil, false
		}
		if option.Selected != nil && *option.Selected {
			selectedCount++
		}
		options = append(options, option)
		ids = append(ids, option.ID)
		labels = append(labels, uiBlockLowerTrim(option.Label))
	}
	if !checkUiUniqueOptions(ids, labels) {
		return nil, false
	}
	title, ok := uiBlockString(record["title"], UiBlockTitleLimit, true)
	if !ok {
		return nil, false
	}
	block := &UiChoiceBlock{Type: UiBlockTypeChoice, Title: title, Options: options}
	multiple, ok := uiBlockOptBool(record, "multiple")
	if !ok {
		return nil, false
	}
	block.Multiple = multiple
	if !(multiple != nil && *multiple) && selectedCount > 1 {
		return nil, false
	}
	submit, ok := uiBlockOptString(record, "submit", UiBlockLabelLimit)
	if !ok {
		return nil, false
	}
	block.Submit = submit
	return block, true
}

func isUiDate(value any) (string, bool) {
	text, ok := value.(string)
	if !ok || !uiBlockDatePattern.MatchString(text) {
		return "", false
	}
	parsed, err := time.Parse("2006-01-02", text)
	if err != nil || parsed.Format("2006-01-02") != text {
		return "", false
	}
	return text, true
}

func readUiFormField(value any) (UiFormField, bool) {
	record, ok := uiBlockRecord(value)
	if !ok {
		return UiFormField{}, false
	}
	id, ok := record["id"].(string)
	if !ok || !isUiBlockId(id) {
		return UiFormField{}, false
	}
	kind, ok := record["kind"].(string)
	if !ok {
		return UiFormField{}, false
	}
	switch kind {
	case "text", "textarea", "select", "segmented", "date":
	default:
		return UiFormField{}, false
	}
	field := UiFormField{ID: id, Kind: kind}
	if kind == "select" || kind == "segmented" {
		maxOptions := UiBlockSelectOptionsLimit
		if kind == "segmented" {
			maxOptions = UiBlockSegmentedOptionsLimit
		}
		options, ok := readUiStringOptions(record["options"], maxOptions)
		if !ok {
			return UiFormField{}, false
		}
		field.Options = options
		label, ok := uiBlockOptString(record, "label", UiBlockLabelLimit)
		if !ok {
			return UiFormField{}, false
		}
		field.Label = label
		if raw, present := record["value"]; present {
			text, ok := raw.(string)
			if !ok {
				return UiFormField{}, false
			}
			found := false
			for _, option := range options {
				if option == text {
					found = true
					break
				}
			}
			if !found {
				return UiFormField{}, false
			}
			field.Value = &text
		}
	} else if kind == "date" {
		label, ok := uiBlockString(record["label"], UiBlockLabelLimit, true)
		if !ok {
			return UiFormField{}, false
		}
		field.Label = &label
		if raw, present := record["value"]; present {
			text, ok := isUiDate(raw)
			if !ok {
				return UiFormField{}, false
			}
			field.Value = &text
		}
	} else {
		label, ok := uiBlockString(record["label"], UiBlockLabelLimit, true)
		if !ok {
			return UiFormField{}, false
		}
		field.Label = &label
		placeholder, ok := uiBlockOptString(record, "placeholder", UiBlockLabelLimit)
		if !ok {
			return UiFormField{}, false
		}
		field.Placeholder = placeholder
		if raw, present := record["value"]; present {
			text, ok := uiBlockString(raw, UiBlockFieldValueLimit, false)
			if !ok {
				return UiFormField{}, false
			}
			field.Value = &text
		}
		secret, ok := uiBlockOptBool(record, "secret")
		if !ok {
			return UiFormField{}, false
		}
		if secret != nil && *secret && (kind != "text" || field.Value != nil) {
			return UiFormField{}, false
		}
		field.Secret = secret
	}
	required, ok := uiBlockOptBool(record, "required")
	if !ok {
		return UiFormField{}, false
	}
	field.Required = required
	return field, true
}

func readUiForm(record map[string]any) (*UiFormBlock, bool) {
	list, ok := uiBlockArray(record["fields"], 1, UiBlockFormFieldsLimit)
	if !ok {
		return nil, false
	}
	fields := make([]UiFormField, 0, len(list))
	ids := []string{}
	for _, raw := range list {
		field, ok := readUiFormField(raw)
		if !ok {
			return nil, false
		}
		fields = append(fields, field)
		ids = append(ids, field.ID)
	}
	if !uiBlockUnique(ids) {
		return nil, false
	}
	title, ok := uiBlockString(record["title"], UiBlockTitleLimit, true)
	if !ok {
		return nil, false
	}
	block := &UiFormBlock{Type: UiBlockTypeForm, Title: title, Fields: fields}
	submit, ok := uiBlockOptString(record, "submit", UiBlockLabelLimit)
	if !ok {
		return nil, false
	}
	block.Submit = submit
	return block, true
}

// NormalizeUiBlockSpec mirrors normalizeUiBlockSpec: the validated,
// normalized spec, or nil when the value breaks a rule.
func NormalizeUiBlockSpec(value any) (*UiBlockSpec, bool) {
	if uiBlockJSONLen(value) > UiBlockSpecJSONLimit {
		return nil, false
	}
	record, ok := uiBlockRecord(value)
	if !ok {
		return nil, false
	}
	typ, _ := record["type"].(string)
	switch typ {
	case UiBlockTypeConfirm:
		block, ok := readUiConfirm(record)
		if !ok {
			return nil, false
		}
		return &UiBlockSpec{Type: typ, Confirm: block}, true
	case UiBlockTypeQuickReplies:
		block, ok := readUiQuickReplies(record)
		if !ok {
			return nil, false
		}
		return &UiBlockSpec{Type: typ, QuickReplies: block}, true
	case UiBlockTypeChoice:
		block, ok := readUiChoice(record)
		if !ok {
			return nil, false
		}
		return &UiBlockSpec{Type: typ, Choice: block}, true
	case UiBlockTypeForm:
		block, ok := readUiForm(record)
		if !ok {
			return nil, false
		}
		return &UiBlockSpec{Type: typ, Form: block}, true
	}
	return nil, false
}

// NormalizeUiBlockSpecValue validates a typed spec by round-tripping
// it through the JSON normalizer (the producer's builders route
// through here so a built spec can never disagree with the wire).
func NormalizeUiBlockSpecValue(spec UiBlockSpec) (*UiBlockSpec, bool) {
	encoded, err := json.Marshal(spec)
	if err != nil {
		return nil, false
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil, false
	}
	return NormalizeUiBlockSpec(decoded)
}

func readUiValues(value any, max int) (map[string]any, bool) {
	record, ok := uiBlockRecord(value)
	if !ok || len(record) > max {
		return nil, false
	}
	out := make(map[string]any, len(record))
	for key, entry := range record {
		if !isUiBlockId(key) {
			return nil, false
		}
		out[key] = entry
	}
	return out, true
}

func uiBlockCheckActionID(spec *UiBlockSpec, actionID string) bool {
	if actionID == UiBlockTextActionID {
		return true
	}
	switch spec.Type {
	case UiBlockTypeQuickReplies:
		for _, option := range spec.QuickReplies.Options {
			if option.ID == actionID {
				return true
			}
		}
		return false
	case UiBlockTypeChoice, UiBlockTypeForm:
		return actionID == UiBlockSubmitActionID
	case UiBlockTypeConfirm:
		for _, action := range spec.Confirm.Actions {
			if action.ID == actionID {
				return true
			}
		}
	}
	return false
}

func readUiResponseValues(spec *UiBlockSpec, record map[string]any, actionID string, stored bool) (map[string]UiBlockValue, bool) {
	if actionID == UiBlockTextActionID {
		if _, present := record["values"]; present {
			return nil, false
		}
		return nil, true
	}
	switch spec.Type {
	case UiBlockTypeConfirm:
		rawValues, present := record["values"]
		if !present {
			return nil, true
		}
		selects := map[string][]string{}
		if spec.Confirm != nil {
			for _, field := range spec.Confirm.Fields {
				if field.Select != nil {
					selects[*field.Select] = field.Options
				}
			}
		}
		raw, ok := readUiValues(rawValues, len(selects))
		if !ok {
			return nil, false
		}
		values := map[string]UiBlockValue{}
		for key, entry := range raw {
			options, known := selects[key]
			text, isString := entry.(string)
			if !known || !isString {
				return nil, false
			}
			found := false
			for _, option := range options {
				if option == text {
					found = true
					break
				}
			}
			if !found {
				return nil, false
			}
			values[key] = text
		}
		return values, true
	case UiBlockTypeChoice:
		raw, ok := readUiValues(record["values"], 1)
		if !ok {
			return nil, false
		}
		selected, present := raw[UiChoiceValuesKey]
		if !present {
			return nil, false
		}
		ids := []string{}
		for _, option := range spec.Choice.Options {
			ids = append(ids, option.ID)
		}
		maxChosen := 1
		if spec.Choice.Multiple != nil && *spec.Choice.Multiple {
			maxChosen = len(ids)
		}
		list, ok := uiBlockArray(selected, 1, maxChosen)
		if !ok {
			return nil, false
		}
		chosen := []string{}
		for _, rawID := range list {
			text, ok := rawID.(string)
			if !ok {
				return nil, false
			}
			found := false
			for _, id := range ids {
				if id == text {
					found = true
					break
				}
			}
			if !found {
				return nil, false
			}
			chosen = append(chosen, text)
		}
		if !uiBlockUnique(chosen) {
			return nil, false
		}
		return map[string]UiBlockValue{UiChoiceValuesKey: chosen}, true
	case UiBlockTypeForm:
		raw := map[string]any{}
		if rawValues, present := record["values"]; present {
			parsed, ok := readUiValues(rawValues, len(spec.Form.Fields))
			if !ok {
				return nil, false
			}
			raw = parsed
		}
		fields := map[string]UiFormField{}
		for _, field := range spec.Form.Fields {
			fields[field.ID] = field
		}
		for key := range raw {
			if _, known := fields[key]; !known {
				return nil, false
			}
		}
		values := map[string]UiBlockValue{}
		for _, field := range spec.Form.Fields {
			secret := stored && IsSecretFormField(field)
			entry, present := raw[field.ID]
			if secret {
				entry, present = nil, false
			}
			if !present || entry == "" {
				required := field.Required != nil && *field.Required
				if required && !(stored && IsSecretFormField(field)) {
					return nil, false
				}
				if present && entry == "" {
					values[field.ID] = ""
				}
				continue
			}
			text, isString := entry.(string)
			if !isString {
				return nil, false
			}
			switch field.Kind {
			case "select", "segmented":
				found := false
				for _, option := range field.Options {
					if option == text {
						found = true
						break
					}
				}
				if !found {
					return nil, false
				}
				values[field.ID] = text
			case "date":
				if _, ok := isUiDate(text); !ok {
					return nil, false
				}
				values[field.ID] = text
			default:
				if _, ok := uiBlockString(text, UiBlockFieldValueLimit, false); !ok {
					return nil, false
				}
				values[field.ID] = text
			}
		}
		return values, true
	}
	if _, present := record["values"]; present {
		return nil, false
	}
	return nil, true
}

func readUiResponse(spec *UiBlockSpec, value any, stored bool) (*UiBlockResponse, bool) {
	if uiBlockJSONLen(value) > UiBlockResponseJSONLimit {
		return nil, false
	}
	record, ok := uiBlockRecord(value)
	if !ok {
		return nil, false
	}
	actionID, ok := record["actionId"].(string)
	if !ok || !uiBlockCheckActionID(spec, actionID) {
		return nil, false
	}
	response := &UiBlockResponse{ActionID: actionID}
	values, ok := readUiResponseValues(spec, record, actionID, stored)
	if !ok {
		return nil, false
	}
	response.Values = values
	if actionID == UiBlockTextActionID {
		text, ok := uiBlockString(record["text"], UiBlockFieldValueLimit, true)
		if !ok {
			return nil, false
		}
		response.Text = &text
	} else if _, present := record["text"]; present {
		return nil, false
	}
	return response, true
}

// ValidateUiBlockResponse mirrors validateUiBlockResponse (the
// unstored read: secret form values are validated when present).
func ValidateUiBlockResponse(spec *UiBlockSpec, value any) (*UiBlockResponse, bool) {
	if spec == nil {
		return nil, false
	}
	return readUiResponse(spec, value, false)
}

func readUiSender(value any) (*ConversationUiBlockSender, bool) {
	record, ok := uiBlockRecord(value)
	if !ok {
		return nil, false
	}
	id, ok := record["id"].(string)
	if !ok || id == "" || utf16Len(id) > uiBlockIdentifierLimit {
		return nil, false
	}
	name, ok := record["name"].(string)
	if !ok || utf16Len(name) > uiBlockAccountNameLimit {
		return nil, false
	}
	return &ConversationUiBlockSender{ID: id, Name: name}, true
}

func readUiAutoAnswer(spec *UiBlockSpec, value any) (*UiBlockAutoAnswer, bool) {
	record, ok := uiBlockRecord(value)
	if !ok {
		return nil, false
	}
	actionID, ok := record["actionId"].(string)
	if !ok || !isUiBlockId(actionID) {
		return nil, false
	}
	found := false
	for _, action := range spec.actions() {
		if action.ID == actionID {
			found = true
			break
		}
	}
	if !found {
		return nil, false
	}
	at, ok := uiBlockString(record["at"], UiBlockTimestampLimit, true)
	if !ok {
		return nil, false
	}
	if _, err := time.Parse(time.RFC3339Nano, at); err != nil {
		if _, err2 := time.Parse("2006-01-02T15:04:05.000Z", at); err2 != nil {
			return nil, false
		}
	}
	out := &UiBlockAutoAnswer{ActionID: actionID, At: at}
	done, ok := uiBlockOptBool(record, "done")
	if !ok {
		return nil, false
	}
	out.Done = done
	return out, true
}

func readUiState(spec *UiBlockSpec, value any) (UiBlockState, bool) {
	record, ok := uiBlockRecord(value)
	if !ok {
		return UiBlockState{}, false
	}
	status, ok := record["status"].(string)
	switch status {
	case UiBlockStatusPending, UiBlockStatusAnswered, UiBlockStatusExpired, UiBlockStatusClosed:
	default:
		return UiBlockState{}, false
	}
	state := UiBlockState{Status: status}
	if raw, present := record["response"]; present {
		response, ok := readUiResponse(spec, raw, true)
		if !ok {
			return UiBlockState{}, false
		}
		state.Response = response
	}
	if status == UiBlockStatusAnswered && state.Response == nil {
		return UiBlockState{}, false
	}
	if raw, present := record["respondedBy"]; present {
		sender, ok := readUiSender(raw)
		if !ok {
			return UiBlockState{}, false
		}
		state.RespondedBy = sender
	}
	respondedAt, ok := uiBlockOptString(record, "respondedAt", UiBlockTimestampLimit)
	if !ok {
		return UiBlockState{}, false
	}
	state.RespondedAt = respondedAt
	outcome, ok := uiBlockOptString(record, "outcome", UiBlockOutcomeLimit)
	if !ok {
		return UiBlockState{}, false
	}
	state.Outcome = outcome
	if raw, present := record["autoAnswer"]; present {
		autoAnswer, ok := readUiAutoAnswer(spec, raw)
		if !ok {
			return UiBlockState{}, false
		}
		state.AutoAnswer = autoAnswer
	}
	return state, true
}

func readUiVaultRequest(spec *UiBlockSpec, value any) (*UiBlockVaultRequest, bool) {
	record, ok := uiBlockRecord(value)
	if !ok || spec.Type != UiBlockTypeForm {
		return nil, false
	}
	kind, ok := record["kind"].(string)
	switch kind {
	case "login", "card", "contact":
	default:
		return nil, false
	}
	out := &UiBlockVaultRequest{Kind: kind}
	raw, present := record["saved"]
	if !present {
		return out, true
	}
	saved, ok := uiBlockRecord(raw)
	if !ok {
		return nil, false
	}
	id, ok := saved["id"].(string)
	if !ok || id == "" || utf16Len(id) > uiBlockIdentifierLimit {
		return nil, false
	}
	name, ok := uiBlockString(saved["name"], uiBlockVaultTextLimit, false)
	if !ok {
		return nil, false
	}
	item := &UiVaultSavedItem{ID: id, Name: name}
	if rawBrand, present := saved["brand"]; present {
		brand, ok := rawBrand.(string)
		if !ok || !uiVaultBrands[brand] {
			return nil, false
		}
		item.Brand = &brand
	}
	if rawLast4, present := saved["last4"]; present {
		last4, ok := rawLast4.(string)
		if !ok || !uiBlockLast4Pattern.MatchString(last4) {
			return nil, false
		}
		item.Last4 = &last4
	}
	out.Saved = item
	return out, true
}

// NormalizeConversationUiBlock mirrors normalizeConversationUiBlock.
func NormalizeConversationUiBlock(value any) (*ConversationUiBlock, bool) {
	record, ok := uiBlockRecord(value)
	if !ok {
		return nil, false
	}
	version, ok := record["version"].(float64)
	if !ok || version != UiBlockVersion {
		return nil, false
	}
	spec, ok := NormalizeUiBlockSpec(record["spec"])
	if !ok {
		return nil, false
	}
	state, ok := readUiState(spec, record["state"])
	if !ok {
		return nil, false
	}
	block := &ConversationUiBlock{Version: UiBlockVersion, Spec: *spec, State: state}
	blockID, ok := record["blockId"].(string)
	if !ok || !isUiBlockId(blockID) {
		return nil, false
	}
	block.BlockID = blockID
	if raw, present := record["vault"]; present {
		vault, ok := readUiVaultRequest(spec, raw)
		if !ok {
			return nil, false
		}
		block.Vault = vault
	}
	if record["apiKey"] == true && spec.Type == UiBlockTypeForm {
		block.APIKey = true
	}
	if record["location"] == true && spec.Type == UiBlockTypeForm {
		block.Location = true
	}
	if spec.Type == UiBlockTypeForm {
		if health, ok := ParseHealthRequest(record["health"]); ok {
			block.Health = health
		}
	}
	return block, true
}

// NormalizeConversationUiBlockValue validates a typed block by
// round-tripping it through the JSON normalizer.
func NormalizeConversationUiBlockValue(block ConversationUiBlock) (*ConversationUiBlock, bool) {
	encoded, err := json.Marshal(block)
	if err != nil {
		return nil, false
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil, false
	}
	return NormalizeConversationUiBlock(decoded)
}

// UiBlockActionIsPrivileged mirrors uiBlockActionIsPrivileged.
func UiBlockActionIsPrivileged(spec *UiBlockSpec, actionID string) bool {
	if spec == nil {
		return false
	}
	for _, action := range spec.actions() {
		if action.ID != actionID {
			continue
		}
		if action.Style != nil && *action.Style == "danger" {
			return true
		}
		if action.Confirm != nil && *action.Confirm {
			return true
		}
		return spec.Type == UiBlockTypeConfirm && spec.Confirm.Danger != nil && *spec.Confirm.Danger &&
			action.Style != nil && *action.Style == "primary"
	}
	return false
}

// UiBlockHasPrivilegedAction mirrors uiBlockHasPrivilegedAction.
func UiBlockHasPrivilegedAction(spec *UiBlockSpec) bool {
	if spec == nil {
		return false
	}
	for _, action := range spec.actions() {
		if UiBlockActionIsPrivileged(spec, action.ID) {
			return true
		}
	}
	return false
}

// UiConfirmPreviewEditable mirrors uiConfirmPreviewEditable.
func UiConfirmPreviewEditable(spec *UiBlockSpec) bool {
	if spec == nil || spec.Confirm == nil || spec.Confirm.Preview == nil {
		return false
	}
	for _, action := range spec.Confirm.Actions {
		if action.ID == UiConfirmEditActionID {
			return true
		}
	}
	return false
}

// UiConfirmPreviewEdit mirrors uiConfirmPreviewEdit: it splits the
// `_preview` answer off the map. The second result is the edited
// preview (nil when unchanged). ok is false on a contract violation.
func UiConfirmPreviewEdit(spec *UiBlockSpec, answers map[string][]string) (rest map[string][]string, preview *string, ok bool) {
	edit, present := answers[UiConfirmPreviewAnswerID]
	rest = make(map[string][]string, len(answers))
	for key, value := range answers {
		if key != UiConfirmPreviewAnswerID {
			rest[key] = value
		}
	}
	if !present {
		return rest, nil, true
	}
	if spec == nil || spec.Confirm == nil || !UiConfirmPreviewEditable(spec) || len(edit) != 1 {
		return nil, nil, false
	}
	text := ""
	if len(edit) > 0 {
		text = edit[0]
	}
	if utf16Len(text) > UiBlockPreviewLimit || strings.TrimSpace(text) == "" {
		return nil, nil, false
	}
	if text == *spec.Confirm.Preview {
		return rest, nil, true
	}
	return rest, &text, true
}

// --- fallback questions (uiBlockFallbackQuestions) -------------------------

func uiBlockClip(text string, max int) string {
	if utf16Len(text) <= max {
		return text
	}
	return truncateUTF16(text, max-1) + "…"
}

func uiBlockQuestion(id, header, body string, options []AgentPromptOption, customOptions bool, secret bool) AgentPromptQuestion {
	_ = customOptions
	out := AgentPromptQuestion{
		ID:       id,
		Header:   uiBlockClip(header, uiBlockPromptHeaderLimit),
		Question: uiBlockClip(body, uiBlockPromptQuestionLimit),
		IsSecret: secret,
	}
	if options != nil {
		out.Options = make([]AgentPromptOption, 0, len(options))
		for _, option := range options {
			out.Options = append(out.Options, AgentPromptOption{
				Label:       uiBlockClip(option.Label, uiBlockPromptOptionLabelLimit),
				Description: uiBlockClip(option.Description, uiBlockPromptOptionDescLimit),
			})
		}
	}
	return out
}

func uiBlockFittingOptions(labels []string) []AgentPromptOption {
	if len(labels) > uiBlockPromptOptionsLimit {
		return nil
	}
	out := make([]AgentPromptOption, 0, len(labels))
	for _, label := range labels {
		out = append(out, AgentPromptOption{Label: label})
	}
	return out
}

func uiBlockListText(labels []string) string {
	lines := make([]string, 0, len(labels))
	for _, label := range labels {
		lines = append(lines, "- "+label)
	}
	return strings.Join(lines, "\n")
}

func uiBlockConfirmFieldLine(field UiConfirmField) string {
	if field.Select != nil {
		first := ""
		if len(field.Options) > 0 {
			first = field.Options[0]
		}
		return field.Label + ": " + first
	}
	value := ""
	if field.Value != nil {
		value = *field.Value
	}
	return field.Label + ": " + value
}

// UiBlockFallbackQuestions mirrors uiBlockFallbackQuestions: the
// plain prompt questions a client without ui-block rendering asks.
func UiBlockFallbackQuestions(spec *UiBlockSpec) []AgentPromptQuestion {
	if spec == nil {
		return nil
	}
	switch spec.Type {
	case UiBlockTypeConfirm:
		block := spec.Confirm
		details := make([]string, 0, len(block.Fields))
		for _, field := range block.Fields {
			details = append(details, uiBlockConfirmFieldLine(field))
		}
		parts := []string{block.Title, strings.Join(details, "\n")}
		if block.Preview != nil && *block.Preview != "" {
			parts = append(parts, *block.Preview)
		}
		bodyParts := []string{}
		for _, part := range parts {
			if part != "" {
				bodyParts = append(bodyParts, part)
			}
		}
		labels := make([]string, 0, len(block.Actions))
		actionOptions := make([]AgentPromptOption, 0, len(block.Actions))
		for _, action := range block.Actions {
			labels = append(labels, action.Label)
			actionOptions = append(actionOptions, AgentPromptOption{Label: action.Label})
		}
		questions := []AgentPromptQuestion{
			uiBlockQuestion(UiConfirmActionQuestionID, block.Title, strings.Join(bodyParts, "\n\n"), actionOptions, true, false),
		}
		for _, field := range block.Fields {
			if field.Select == nil {
				continue
			}
			options := uiBlockFittingOptions(field.Options)
			body := field.Label
			if options == nil {
				body = field.Label + "\n\n" + uiBlockListText(field.Options)
			}
			questions = append(questions, uiBlockQuestion(*field.Select, field.Label, body, options, options != nil, false))
		}
		return questions
	case UiBlockTypeQuickReplies:
		block := spec.QuickReplies
		labels := make([]string, 0, len(block.Options))
		for _, option := range block.Options {
			labels = append(labels, option.Label)
		}
		options := uiBlockFittingOptions(labels)
		title := strings.Join(labels, " / ")
		if block.Title != nil {
			title = *block.Title
		}
		body := title
		if options == nil {
			body = title + "\n\n" + uiBlockListText(labels)
		}
		return []AgentPromptQuestion{uiBlockQuestion(UiQuickRepliesQuestionID, title, body, options, options != nil, false)}
	case UiBlockTypeChoice:
		block := spec.Choice
		labels := make([]string, 0, len(block.Options))
		labelOptions := make([]AgentPromptOption, 0, len(block.Options))
		for _, option := range block.Options {
			label := option.Label
			if option.Meta != nil {
				label = option.Label + " (" + *option.Meta + ")"
			}
			labels = append(labels, label)
			description := ""
			if option.Meta != nil {
				description = *option.Meta
			}
			labelOptions = append(labelOptions, AgentPromptOption{Label: option.Label, Description: description})
		}
		multiple := block.Multiple != nil && *block.Multiple
		var options []AgentPromptOption
		if !multiple {
			options = uiBlockFittingOptions(labelsForOptions(block))
		}
		if options != nil {
			return []AgentPromptQuestion{uiBlockQuestion(UiChoiceQuestionID, block.Title, block.Title, labelOptions, true, false)}
		}
		return []AgentPromptQuestion{uiBlockQuestion(UiChoiceQuestionID, block.Title, block.Title+"\n\n"+uiBlockListText(labels), nil, false, false)}
	case UiBlockTypeForm:
		block := spec.Form
		questions := make([]AgentPromptQuestion, 0, len(block.Fields))
		for _, field := range block.Fields {
			label := field.ID
			if field.Label != nil {
				label = *field.Label
			}
			switch field.Kind {
			case "select", "segmented":
				options := uiBlockFittingOptions(field.Options)
				body := label
				if options == nil {
					body = label + "\n\n" + uiBlockListText(field.Options)
				}
				questions = append(questions, uiBlockQuestion(field.ID, label, body, options, options != nil, false))
			case "date":
				questions = append(questions, uiBlockQuestion(field.ID, label, label+" (YYYY-MM-DD)", nil, false, false))
			default:
				questions = append(questions, uiBlockQuestion(field.ID, label, label, nil, false, IsSecretFormField(field)))
			}
		}
		return questions
	}
	return nil
}

func labelsForOptions(block *UiChoiceBlock) []string {
	labels := make([]string, 0, len(block.Options))
	for _, option := range block.Options {
		labels = append(labels, option.Label)
	}
	return labels
}
