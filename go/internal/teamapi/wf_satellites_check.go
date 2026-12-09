package teamapi

import (
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Workflow answer specs and the condition check DSL: pure ports of
// the Bun contracts in packages/contracts/src/ipc-workflow-answers.ts
// (parseWorkflowAnswerSpec, checkWorkflowAnswer, lastJsonObject,
// parseWorkflowCheck, workflowCheckPasses) plus the answer reading
// helpers of src/backend/workflows/workflow-answers.ts (readAnswer,
// answerFixAsk, modelAnswerAsk). The satellite runner in
// wf_satellites.go consumes them; they have no host state, no I/O
// and no goroutines.
//
// Semantics mirrored from Bun:
//   - An answer spec is `name: type` lines split on newlines/semicolons
//     (at most 20 fields); a trailing "?" on the name marks it
//     optional; a missing type means text; type words map through
//     TYPE_WORDS, anything else with "|" or a leading "one of " is a
//     choice over the listed labels.
//   - checkWorkflowAnswer coerces a record against the fields
//     (text trims and stringifies scalars, integer requires a safe
//     integer, yes/no accepts true/yes/false/no, list keeps
//     stringified scalars, choice canonicalizes case) and reports
//     missing/empty/type/label problems; blank optional fields are
//     dropped, and a given empty list is kept only in "given" mode.
//   - readAnswer takes the last balanced JSON object in the reply
//     (lastJsonObject), unwraps a sole {"answer": {...}} envelope
//     unless a field is literally named "answer", refuses unknown
//     keys and miscased names, and answers JSON.stringify(answer)
//     in field order on success.
//   - A check is `and`-joined tests grouped by `or` (and binds
//     tighter). A test is a bare field (`set`), `not field`
//     (`unset`), a comparison (`=`, `!=`, `>`, `>=`, `<`, `<=`,
//     plus `==` as `=`), or worded (`is`, `is not`, `contains`).
//     Quoted values may contain the joiner words. workflowCheckPasses
//     is some-group-every-test over the answer record: list values
//     support contains/=/!= membership and length comparisons,
//     numbers compare numerically (NaN wanted values never pass),
//     booleans only =/!= against true/yes/false/no, strings compare
//     case-insensitively, and `set` means present and non-blank
//     (true, non-zero, non-empty list, non-blank string).
//
// Documented port divergences (all inert, none faked):
//   - Go's RE2 has no lookahead or backreferences, so the field-name
//     pattern (Bun ^(?!__)) and unquote (Bun backreference) are
//     hand checks with the same accept/reject outcome for every
//     string the JS patterns decide on text without newlines in the
//     quoted-value case (unquote declines values containing \n,
//     exactly like JS `.` without the s flag).
//   - JS \s in the hand-scanned splitWords is matched with
//     unicode.IsSpace; the compiled test patterns use Go \s (ASCII
//     space class). Node field text with exotic unicode spaces at a
//     joiner boundary is the only observable difference.
//   - JS Number() conversions go through wfJSNumber, which covers
//     the decimal/hex/binary/octal/Infinity spellings JS accepts;
//     Go ParseFloat also tolerates a few spellings JS rejects
//     (notably "inf" and digit underscores), so a check comparing
//     against such a literal can differ. Model output never
//     legitimately produces them as check literals.
//   - Extra-key problems are sorted by name: a Go map has lost the
//     JSON insertion order JS Object.keys preserves. Problem sets
//     are identical; only their order is normalized.

const (
	// WorkflowAnswerFieldName is WORKFLOW_ANSWER_FIELD.
	WorkflowAnswerFieldName = "answer"
	// WorkflowCheckFieldName is WORKFLOW_CHECK_FIELD.
	WorkflowCheckFieldName = "check"
	// WorkflowAnswerMaxFields is WORKFLOW_ANSWER_MAX_FIELDS.
	WorkflowAnswerMaxFields = 20
)

// Answer-spec value modes for CheckWorkflowAnswer (Bun
// WorkflowAnswerExtraKeys / WorkflowAnswerEmptyList).
const (
	WorkflowAnswerExtraIgnore         = "ignore"
	WorkflowAnswerExtraRefuse         = "refuse"
	WorkflowAnswerExtraRefuseMiscased = "refuseMiscased"
	WorkflowAnswerEmptyRefuse         = "refuse"
	WorkflowAnswerEmptyGiven          = "given"
)

// WorkflowCheck operators (Bun WORKFLOW_CHECK_OPERATORS).
const (
	WorkflowCheckOpEqual     = "="
	WorkflowCheckOpNotEqual  = "!="
	WorkflowCheckOpGreater   = ">"
	WorkflowCheckOpGreaterEq = ">="
	WorkflowCheckOpLess      = "<"
	WorkflowCheckOpLessEq    = "<="
	WorkflowCheckOpContains  = "contains"
	WorkflowCheckOpSet       = "set"
	WorkflowCheckOpUnset     = "unset"
)

var workflowCheckOperators = map[string]bool{
	WorkflowCheckOpEqual: true, WorkflowCheckOpNotEqual: true,
	WorkflowCheckOpGreater: true, WorkflowCheckOpGreaterEq: true,
	WorkflowCheckOpLess: true, WorkflowCheckOpLessEq: true,
	WorkflowCheckOpContains: true, WorkflowCheckOpSet: true,
	WorkflowCheckOpUnset: true,
}

// WorkflowAnswerField is one parsed answer-spec field.
type WorkflowAnswerField struct {
	Name     string
	Type     string // text | number | integer | yes/no | list | choice
	Labels   []string
	Optional bool
}

// WorkflowAnswerSpecProblem is one spec parse problem (Bun
// WorkflowAnswerSpecProblem; only the fields the name-fix loop
// needs are carried).
type WorkflowAnswerSpecProblem struct {
	Code string // name | type | labels | duplicate | many
	Line string
	Name string
	Type string
}

// WorkflowAnswerValueProblem is one answer-value problem (Bun
// WorkflowAnswerValueProblem).
type WorkflowAnswerValueProblem struct {
	Name    string
	Problem string // missing | empty | type | label | unknown | json
}

// WorkflowCheckTest is one parsed check test.
type WorkflowCheckTest struct {
	Name     string
	Operator string
	Value    string
}

// WorkflowCheck is a parsed check: or-groups of and-tests.
type WorkflowCheck [][]WorkflowCheckTest

var workflowAnswerTypeWords = map[string]string{
	"text": "text", "string": "text",
	"number": "number", "integer": "integer", "int": "integer",
	"float":  "number",
	"yes/no": "yes/no", "yesno": "yes/no", "boolean": "yes/no", "bool": "yes/no",
	"list": "list", "list of text": "list", "text[]": "list",
	"string[]": "list", "array": "list",
}

var workflowFieldNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,39}$`)

// ParseWorkflowAnswerSpec ports parseWorkflowAnswerSpec. It returns
// the parsed fields (capped at WorkflowAnswerMaxFields) and every
// problem found, in line order (plus a trailing "many").
func ParseWorkflowAnswerSpec(text string) ([]WorkflowAnswerField, []WorkflowAnswerSpecProblem) {
	lines := regexp.MustCompile(`[\n;]`).Split(text, -1)
	fields := []WorkflowAnswerField{}
	var problems []WorkflowAnswerSpecProblem
	seen := map[string]bool{}
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		colon := strings.Index(line, ":")
		rawName := line
		typeText := "text"
		if colon >= 0 {
			rawName = strings.TrimSpace(line[:colon])
			typeText = strings.TrimSpace(line[colon+1:])
		}
		optional := strings.HasSuffix(rawName, "?")
		name := rawName
		if optional {
			name = strings.TrimSpace(rawName[:len(rawName)-1])
		}
		if !workflowFieldNameRe.MatchString(name) || strings.HasPrefix(name, "__") {
			problems = append(problems, WorkflowAnswerSpecProblem{Code: "name", Line: line})
			continue
		}
		if seen[name] {
			problems = append(problems, WorkflowAnswerSpecProblem{Code: "duplicate", Name: name})
			continue
		}
		parsedType, labels, ok := workflowAnswerTypeOf(typeText)
		if !ok {
			problems = append(problems, WorkflowAnswerSpecProblem{Code: "type", Name: name, Type: typeText})
			continue
		}
		if parsedType == "choice" && len(labels) < 2 {
			problems = append(problems, WorkflowAnswerSpecProblem{Code: "labels", Name: name})
			continue
		}
		seen[name] = true
		fields = append(fields, WorkflowAnswerField{Name: name, Type: parsedType, Labels: labels, Optional: optional})
	}
	if len(fields) > WorkflowAnswerMaxFields {
		problems = append(problems, WorkflowAnswerSpecProblem{Code: "many"})
		fields = fields[:WorkflowAnswerMaxFields]
	}
	return fields, problems
}

// workflowAnswerTypeOf ports answerType: known type words first,
// then choice lists split on "|" or, after a leading "one of ",
// on ",".
func workflowAnswerTypeOf(text string) (string, []string, bool) {
	lowered := strings.ToLower(text)
	lowered = regexp.MustCompile(`\s+`).ReplaceAllString(lowered, " ")
	word := lowered
	if word == "" {
		word = "text"
	}
	if known, ok := workflowAnswerTypeWords[word]; ok {
		return known, nil, true
	}
	listed := text
	oneOf := strings.HasPrefix(word, "one of ")
	if oneOf {
		trimmed := strings.TrimSpace(text)
		if len(trimmed) >= len("one of ") {
			listed = trimmed[len("one of "):]
		} else {
			listed = trimmed
		}
	} else if strings.HasPrefix(word, "choice ") {
		// "choice a|b|c": the type keyword is not a label.
		if fields := strings.Fields(text); len(fields) > 0 && strings.EqualFold(fields[0], "choice") {
			listed = strings.TrimSpace(strings.TrimPrefix(text, fields[0]))
		}
	}
	var separator string
	switch {
	case strings.Contains(listed, "|"):
		separator = "|"
	case oneOf:
		separator = ","
	default:
		return "", nil, false
	}
	labels := []string{}
	labelSeen := map[string]bool{}
	for _, part := range strings.Split(listed, separator) {
		label := strings.TrimSpace(part)
		label = wfStripQuotes(label)
		if label == "" || labelSeen[label] {
			continue
		}
		labelSeen[label] = true
		labels = append(labels, label)
	}
	return "choice", labels, true
}

// wfStripQuotes removes one leading and one trailing quote (' or "),
// mirroring the JS global replace of /^["']|["']$/.
func wfStripQuotes(value string) string {
	if len(value) > 0 && (value[0] == '"' || value[0] == '\'') {
		value = value[1:]
	}
	if len(value) > 0 && (value[len(value)-1] == '"' || value[len(value)-1] == '\'') {
		value = value[:len(value)-1]
	}
	return value
}

// WorkflowAnswerFieldsOf ports workflowAnswerFieldsOf: the parsed
// answer spec when the node can give an answer (agent, llm, or a
// webhook trigger) and declares one, else nil.
func WorkflowAnswerFieldsOf(node WorkflowNode) []WorkflowAnswerField {
	if !wfCanGiveWorkflowAnswer(node) {
		return nil
	}
	spec := workflowNodeFieldText(node, WorkflowAnswerFieldName)
	if strings.TrimSpace(spec) == "" {
		return nil
	}
	fields, _ := ParseWorkflowAnswerSpec(spec)
	return fields
}

func wfCanGiveWorkflowAnswer(node WorkflowNode) bool {
	switch node.Kind {
	case "agent", "llm":
		return true
	case "trigger":
		return workflowNodeFieldText(node, "trigger") == "webhook"
	}
	return false
}

var workflowDecimalRe = regexp.MustCompile(`^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?$`)

// CheckWorkflowAnswer ports checkWorkflowAnswer. value is the
// decoded JSON record (any); a non-object value reads as {}. The
// returned answer holds coerced values keyed by field name.
func CheckWorkflowAnswer(fields []WorkflowAnswerField, value any, extraKeys, emptyList string) (map[string]any, []WorkflowAnswerValueProblem) {
	record, _ := value.(map[string]any)
	if record == nil {
		record = map[string]any{}
	}
	problems := wfExtraKeyProblems(fields, record, extraKeys)
	answer := map[string]any{}
	for _, field := range fields {
		raw, present := record[field.Name]
		absent := !present || raw == nil
		checked, hasChecked, problem := wfAnswerValueCheck(field, raw, absent)
		switch {
		case problem != "":
			problems = append(problems, WorkflowAnswerValueProblem{Name: field.Name, Problem: problem})
		case hasChecked && !wfAnswerIsBlank(checked):
			answer[field.Name] = checked
		case field.Optional:
			continue
		case emptyList == WorkflowAnswerEmptyGiven && wfIsEmptyList(raw) && hasChecked && wfIsListValue(checked):
			answer[field.Name] = checked
		default:
			problemName := "empty"
			if absent {
				problemName = "missing"
			}
			problems = append(problems, WorkflowAnswerValueProblem{Name: field.Name, Problem: problemName})
		}
	}
	return answer, problems
}

func wfExtraKeyProblems(fields []WorkflowAnswerField, record map[string]any, extraKeys string) []WorkflowAnswerValueProblem {
	if extraKeys == WorkflowAnswerExtraIgnore || extraKeys == "" {
		return nil
	}
	names := map[string]bool{}
	folded := map[string]bool{}
	for _, field := range fields {
		names[field.Name] = true
		folded[strings.ToLower(field.Name)] = true
	}
	keys := make([]string, 0, len(record))
	for key := range record {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var problems []WorkflowAnswerValueProblem
	for _, key := range keys {
		if names[key] {
			continue
		}
		if extraKeys == WorkflowAnswerExtraRefuse || folded[strings.ToLower(key)] {
			problems = append(problems, WorkflowAnswerValueProblem{Name: key, Problem: "unknown"})
		}
	}
	return problems
}

// wfAnswerValueCheck ports answerValue. It returns (value, true, "")
// for a coerced value, (nil, false, "") for the JS `undefined`
// (absent or the empty string), or (nil, false, problem).
func wfAnswerValueCheck(field WorkflowAnswerField, raw any, absent bool) (any, bool, string) {
	if absent {
		return nil, false, ""
	}
	if text, isText := raw.(string); isText && text == "" {
		return nil, false, ""
	}
	switch field.Type {
	case "text":
		if text, ok := raw.(string); ok {
			return strings.TrimSpace(text), true, ""
		}
		if number, ok := wfToFloat64(raw); ok {
			return wfJSNumberString(number), true, ""
		}
		if flag, ok := raw.(bool); ok {
			return strconv.FormatBool(flag), true, ""
		}
		return nil, false, "type"
	case "number", "integer":
		number := math.NaN()
		if value, ok := wfToFloat64(raw); ok {
			number = value
		} else if text, ok := raw.(string); ok && workflowDecimalRe.MatchString(strings.TrimSpace(text)) {
			number = wfJSNumber(text)
		}
		fits := false
		if field.Type == "integer" {
			fits = !math.IsNaN(number) && !math.IsInf(number, 0) &&
				math.Trunc(number) == number && math.Abs(number) <= 9007199254740991
		} else {
			fits = !math.IsNaN(number) && !math.IsInf(number, 0)
		}
		if fits {
			return number, true, ""
		}
		return nil, false, "type"
	case "yes/no":
		if flag, ok := raw.(bool); ok {
			return flag, true, ""
		}
		word := ""
		if text, ok := raw.(string); ok {
			word = strings.ToLower(strings.TrimSpace(text))
		}
		switch word {
		case "true", "yes":
			return true, true, ""
		case "false", "no":
			return false, true, ""
		}
		return nil, false, "type"
	case "list":
		items, isList := wfListItems(raw)
		if !isList {
			return nil, false, "type"
		}
		texts := make([]string, 0, len(items))
		allText := true
		for _, item := range items {
			switch v := item.(type) {
			case string:
				texts = append(texts, strings.TrimSpace(v))
			default:
				if number, ok := wfToFloat64(item); ok {
					texts = append(texts, wfJSNumberString(number))
				} else {
					allText = false
				}
			}
		}
		if !allText {
			return nil, false, "type"
		}
		filtered := texts[:0]
		for _, text := range texts {
			if text != "" {
				filtered = append(filtered, text)
			}
		}
		return filtered, true, ""
	case "choice":
		text, ok := raw.(string)
		if !ok {
			return nil, false, "type"
		}
		word := strings.ToLower(strings.TrimSpace(text))
		for _, label := range field.Labels {
			if strings.ToLower(label) == word {
				return label, true, ""
			}
		}
		return nil, false, "label"
	default:
		return nil, false, "type"
	}
}

func wfListItems(raw any) ([]any, bool) {
	switch v := raw.(type) {
	case []any:
		return v, true
	case []string:
		items := make([]any, len(v))
		for i, item := range v {
			items[i] = item
		}
		return items, true
	}
	return nil, false
}

func wfIsEmptyList(raw any) bool {
	items, ok := wfListItems(raw)
	return ok && len(items) == 0
}

func wfIsListValue(value any) bool {
	_, ok := value.([]string)
	return ok
}

func wfAnswerIsBlank(value any) bool {
	if text, ok := value.(string); ok {
		return text == ""
	}
	if list, ok := value.([]string); ok {
		return len(list) == 0
	}
	return false
}

// wfToFloat64 reads a JSON number (decoded as float64) or a Go
// numeric from an answer seam map.
func wfToFloat64(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		parsed, err := v.Float64()
		return parsed, err == nil
	}
	return 0, false
}

// wfJSNumberString renders a number the way JS String(number) does
// for the magnitudes answer values carry.
func wfJSNumberString(number float64) string {
	switch {
	case math.IsNaN(number):
		return "NaN"
	case math.IsInf(number, 1):
		return "Infinity"
	case math.IsInf(number, -1):
		return "-Infinity"
	case number == math.Trunc(number) && math.Abs(number) < 1e21:
		return strconv.FormatFloat(number, 'f', -1, 64)
	default:
		return strconv.FormatFloat(number, 'g', -1, 64)
	}
}

// wfJSNumber ports JS Number(string): blank is 0, 0x/0b/0o integers
// parse unsigned, Infinity spellings map, anything else goes
// through decimal parsing with NaN on failure.
func wfJSNumber(text string) float64 {
	value := strings.TrimSpace(text)
	if value == "" {
		return 0
	}
	switch value {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	lower := strings.ToLower(value)
	for _, prefix := range []struct {
		marker string
		base   int
	}{
		{"0x", 16}, {"0b", 2}, {"0o", 8},
	} {
		if strings.HasPrefix(lower, prefix.marker) {
			digits := value[len(prefix.marker):]
			if digits == "" {
				return math.NaN()
			}
			parsed, err := strconv.ParseInt(digits, prefix.base, 64)
			if err != nil {
				return math.NaN()
			}
			return float64(parsed)
		}
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return math.NaN()
	}
	return parsed
}

// LastWorkflowJSONObject ports lastJsonObject: the last JSON object
// in text whose braces balance (string- and escape-aware), or nil.
func LastWorkflowJSONObject(text string) map[string]any {
	var found map[string]any
	start := strings.Index(text, "{")
	for start >= 0 {
		end := wfBalancedEnd(text, start)
		if end < 0 {
			next := strings.Index(text[start+1:], "{")
			if next < 0 {
				break
			}
			start = start + 1 + next
			continue
		}
		parsed := wfParseJSONRecord(text[start : end+1])
		if parsed != nil {
			found = parsed
		}
		advance := start + 1
		if parsed != nil {
			advance = end + 1
		}
		next := strings.Index(text[advance:], "{")
		if next < 0 {
			break
		}
		start = advance + next
	}
	return found
}

func wfParseJSONRecord(text string) map[string]any {
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		return nil
	}
	record, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	return record
}

// wfBalancedEnd finds the closing brace matching the "{" at start,
// skipping string contents. Byte scanning is safe: every structural
// character is ASCII and UTF-8 continuation bytes never alias one.
func wfBalancedEnd(text string, start int) int {
	depth := 0
	inString := false
	escaped := false
	for index := start; index < len(text); index++ {
		character := text[index]
		switch {
		case inString:
			switch {
			case escaped:
				escaped = false
			case character == '\\':
				escaped = true
			case character == '"':
				inString = false
			}
		case character == '"':
			inString = true
		case character == '{':
			depth++
		case character == '}':
			depth--
			if depth == 0 {
				return index
			}
		}
	}
	return -1
}

// ReadWorkflowAnswer ports readAnswer/readGivenAnswer: unwrap a
// sole {"answer": {...}} envelope (unless a field is named
// "answer"), refuse unknown keys, keep a given empty list, and on
// success return the answer as a JSON object in field order.
func ReadWorkflowAnswer(fields []WorkflowAnswerField, text string) (string, []WorkflowAnswerValueProblem) {
	record := LastWorkflowJSONObject(text)
	if record == nil {
		names := make([]string, len(fields))
		for i, field := range fields {
			names[i] = field.Name
		}
		return "", []WorkflowAnswerValueProblem{{Name: strings.Join(names, ", "), Problem: "json"}}
	}
	if len(record) == 1 {
		if wrapped, ok := record[WorkflowAnswerFieldName].(map[string]any); ok {
			hasAnswerField := false
			for _, field := range fields {
				if field.Name == WorkflowAnswerFieldName {
					hasAnswerField = true
				}
			}
			if !hasAnswerField {
				record = wrapped
			}
		}
	}
	answer, problems := CheckWorkflowAnswer(fields, record, WorkflowAnswerExtraRefuse, WorkflowAnswerEmptyGiven)
	if len(problems) > 0 {
		return "", problems
	}
	return wfMarshalAnswerOrdered(fields, answer), nil
}

func wfMarshalAnswerOrdered(fields []WorkflowAnswerField, answer map[string]any) string {
	var builder strings.Builder
	builder.WriteByte('{')
	first := true
	for _, field := range fields {
		value, present := answer[field.Name]
		if !present {
			continue
		}
		if !first {
			builder.WriteByte(',')
		}
		first = false
		nameBytes, _ := json.Marshal(field.Name)
		valueBytes, err := json.Marshal(value)
		if err != nil {
			valueBytes = []byte("null")
		}
		builder.Write(nameBytes)
		builder.WriteByte(':')
		builder.Write(valueBytes)
	}
	builder.WriteByte('}')
	return builder.String()
}

// WorkflowAnswerProblemNames joins problem field names (Bun
// answerProblemNames).
func WorkflowAnswerProblemNames(problems []WorkflowAnswerValueProblem) string {
	names := make([]string, len(problems))
	for i, problem := range problems {
		names[i] = problem.Name
	}
	return strings.Join(names, ", ")
}

// WorkflowAnswerFixText renders value problems for a fix prompt
// (Bun workflowAnswerFixText).
func WorkflowAnswerFixText(problems []WorkflowAnswerValueProblem) string {
	texts := make([]string, len(problems))
	for i, problem := range problems {
		texts[i] = wfAnswerValueProblemText(problem)
	}
	return strings.Join(texts, "; ")
}

func wfAnswerValueProblemText(problem WorkflowAnswerValueProblem) string {
	switch problem.Problem {
	case "missing":
		return problem.Name + " is missing"
	case "empty":
		return problem.Name + " is empty"
	case "label":
		return problem.Name + " is not one of the labels"
	case "unknown":
		return problem.Name + " is not one of the fields (names are case-sensitive)"
	case "json":
		return "the reply has no JSON object"
	case "type":
		return problem.Name + " has the wrong type"
	}
	return problem.Name + " is invalid"
}

// WorkflowAnswerInstruction renders the field list lines (Bun
// workflowAnswerInstruction).
func WorkflowAnswerInstruction(fields []WorkflowAnswerField) string {
	lines := make([]string, len(fields))
	for i, field := range fields {
		hint := field.Type
		switch field.Type {
		case "choice":
			quoted := make([]string, len(field.Labels))
			for j, label := range field.Labels {
				encoded, _ := json.Marshal(label)
				quoted[j] = string(encoded)
			}
			hint = "one of " + strings.Join(quoted, ", ")
		case "yes/no":
			hint = "true or false"
		case "list":
			hint = "list of text"
		}
		line := "- " + field.Name + ": " + hint
		if field.Optional {
			line += ", optional"
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}

// WorkflowModelAnswerAsk is the model answer contract appended to
// an llm prompt that declares answer fields (Bun modelAnswerAsk).
func WorkflowModelAnswerAsk(fields []WorkflowAnswerField) string {
	return "Answer with only one JSON object, with no other text, with these fields:\n" + WorkflowAnswerInstruction(fields)
}

// WorkflowAnswerFixAsk is the one-shot correction prompt after a
// reply that did not fit the answer fields (Bun answerFixAsk).
func WorkflowAnswerFixAsk(fields []WorkflowAnswerField, problems []WorkflowAnswerValueProblem) string {
	return "Your answer did not fit: " + WorkflowAnswerFixText(problems) +
		". Send only the corrected JSON object with these fields:\n" + WorkflowAnswerInstruction(fields)
}

// --- check DSL -------------------------------------------------------------

var (
	workflowCheckComparisonRe = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]{0,39})\s*(!=|>=|<=|==|=|>|<)\s*([^\s=<>!].*)$`)
	workflowCheckWordedRe     = regexp.MustCompile(`(?i)^([A-Za-z_][A-Za-z0-9_]{0,39})\s+(contains|is not|is)\s+(.+)$`)
	workflowCheckBareRe       = regexp.MustCompile(`(?i)^(not\s+)?([A-Za-z_][A-Za-z0-9_]{0,39})$`)
)

// ParseWorkflowCheck ports parseWorkflowCheck. The boolean is
// false exactly when Bun returns null (empty text, an empty
// and-group, or any unparsable test).
func ParseWorkflowCheck(text string) (WorkflowCheck, bool) {
	groups := wfSplitWords(strings.TrimSpace(text), "or")
	if len(groups) == 0 {
		return nil, false
	}
	check := WorkflowCheck{}
	for _, group := range groups {
		tests := wfSplitWords(group, "and")
		if len(tests) == 0 {
			return nil, false
		}
		parsed := make([]WorkflowCheckTest, 0, len(tests))
		for _, candidate := range tests {
			test, ok := wfParseCheckTest(candidate)
			if !ok {
				return nil, false
			}
			parsed = append(parsed, test)
		}
		check = append(check, parsed)
	}
	return check, true
}

func wfParseCheckTest(text string) (WorkflowCheckTest, bool) {
	if bare := workflowCheckBareRe.FindStringSubmatch(text); bare != nil && bare[2] != "" {
		operator := WorkflowCheckOpSet
		if bare[1] != "" {
			operator = WorkflowCheckOpUnset
		}
		return WorkflowCheckTest{Name: bare[2], Operator: operator}, true
	}
	if compared := workflowCheckComparisonRe.FindStringSubmatch(text); compared != nil &&
		compared[1] != "" && compared[2] != "" && compared[3] != "" {
		operator := compared[2]
		if operator == "==" {
			operator = WorkflowCheckOpEqual
		}
		if !workflowCheckOperators[operator] {
			return WorkflowCheckTest{}, false
		}
		return WorkflowCheckTest{Name: compared[1], Operator: operator, Value: wfUnquoteCheckValue(compared[3])}, true
	}
	if worded := workflowCheckWordedRe.FindStringSubmatch(text); worded != nil &&
		worded[1] != "" && worded[2] != "" && worded[3] != "" {
		var operator string
		switch strings.ToLower(worded[2]) {
		case "contains":
			operator = WorkflowCheckOpContains
		case "is":
			operator = WorkflowCheckOpEqual
		default:
			operator = WorkflowCheckOpNotEqual
		}
		return WorkflowCheckTest{Name: worded[1], Operator: operator, Value: wfUnquoteCheckValue(worded[3])}, true
	}
	return WorkflowCheckTest{}, false
}

func wfUnquoteCheckValue(text string) string {
	value := strings.TrimSpace(text)
	if len(value) >= 2 && strings.Contains(value, "\n") {
		return value
	}
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		return value[1 : len(value)-1]
	}
	return value
}

// wfSplitWords ports splitWords: split on whitespace-joined
// `word`, ignoring occurrences inside quotes that open after
// whitespace or a comparison character. When any part trims to
// empty it returns no parts at all (Bun returns [] then).
func wfSplitWords(text string, word string) []string {
	runes := []rune(text)
	wordRunes := []rune(word)
	parts := []string{}
	start := 0
	var quote rune
	for index := 0; index < len(runes); index++ {
		character := runes[index]
		if quote != 0 {
			if character == quote {
				quote = 0
			}
			continue
		}
		if (character == '"' || character == '\'') && wfOpensQuote(runes, index) {
			quote = character
			continue
		}
		if !unicode.IsSpace(character) {
			continue
		}
		// ^\s+word\s+ anchored at index.
		cursor := index
		for cursor < len(runes) && unicode.IsSpace(runes[cursor]) {
			cursor++
		}
		matched := true
		for offset, wanted := range wordRunes {
			if cursor+offset >= len(runes) || unicode.ToLower(runes[cursor+offset]) != wanted {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		after := cursor + len(wordRunes)
		if after >= len(runes) || !unicode.IsSpace(runes[after]) {
			continue
		}
		parts = append(parts, strings.TrimSpace(string(runes[start:index])))
		end := after
		for end < len(runes) && unicode.IsSpace(runes[end]) {
			end++
		}
		index = end - 1
		start = end
	}
	parts = append(parts, strings.TrimSpace(string(runes[start:])))
	filtered := 0
	for _, part := range parts {
		if part != "" {
			filtered++
		}
	}
	if filtered != len(parts) {
		return []string{}
	}
	return parts
}

func wfOpensQuote(runes []rune, index int) bool {
	if index == 0 {
		return true
	}
	previous := runes[index-1]
	return unicode.IsSpace(previous) || previous == '=' || previous == '<' ||
		previous == '>' || previous == '!'
}

// WorkflowCheckPasses ports workflowCheckPasses over an answer
// record (values string | float64 | bool | []string | []any).
func WorkflowCheckPasses(check WorkflowCheck, answer map[string]any) bool {
	for _, group := range check {
		all := true
		for _, test := range group {
			value, present := answer[test.Name]
			if !wfCheckTestPasses(test, value, present) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

func wfCheckTestPasses(test WorkflowCheckTest, value any, present bool) bool {
	if !present || value == nil {
		return test.Operator == WorkflowCheckOpUnset
	}
	if test.Operator == WorkflowCheckOpSet {
		return wfCheckIsSet(value)
	}
	if test.Operator == WorkflowCheckOpUnset {
		return !wfCheckIsSet(value)
	}
	wanted := strings.TrimSpace(test.Value)
	if items, isList := wfListItems(value); isList {
		lowered := make([]string, len(items))
		for i, item := range items {
			lowered[i] = strings.ToLower(wfAnswerItemText(item))
		}
		word := strings.ToLower(wanted)
		switch test.Operator {
		case WorkflowCheckOpContains:
			for _, item := range lowered {
				if strings.Contains(item, word) {
					return true
				}
			}
			return false
		case WorkflowCheckOpEqual:
			return wfStringSliceHas(lowered, word)
		case WorkflowCheckOpNotEqual:
			return !wfStringSliceHas(lowered, word)
		default:
			return wfCompareNumbers(test.Operator, float64(len(items)), wfJSNumber(wanted))
		}
	}
	if number, ok := wfToFloat64(value); ok {
		if test.Operator == WorkflowCheckOpContains {
			return strings.Contains(wfJSNumberString(number), wanted)
		}
		return wfCompareNumbers(test.Operator, number, wfJSNumber(wanted))
	}
	if flag, ok := value.(bool); ok {
		word := strings.ToLower(wanted)
		truthy := word == "true" || word == "yes"
		switch test.Operator {
		case WorkflowCheckOpEqual:
			return flag == truthy
		case WorkflowCheckOpNotEqual:
			return flag != truthy
		}
		return false
	}
	if text, ok := value.(string); ok {
		lowered := strings.ToLower(strings.TrimSpace(text))
		word := strings.ToLower(wanted)
		switch test.Operator {
		case WorkflowCheckOpContains:
			return strings.Contains(lowered, word)
		case WorkflowCheckOpEqual:
			return lowered == word
		case WorkflowCheckOpNotEqual:
			return lowered != word
		default:
			return wfCompareNumbers(test.Operator, wfJSNumber(text), wfJSNumber(wanted))
		}
	}
	return false
}

// wfAnswerItemText renders one list item for check comparison:
// strings as-is, numbers JS-stringified (the Bun answer typing
// only ever holds strings here; JSON-derived answers may not).
func wfAnswerItemText(item any) string {
	if text, ok := item.(string); ok {
		return text
	}
	if number, ok := wfToFloat64(item); ok {
		return wfJSNumberString(number)
	}
	return ""
}

func wfStringSliceHas(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func wfCheckIsSet(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return strings.TrimSpace(v) != ""
	case []string:
		return len(v) > 0
	case []any:
		return len(v) > 0
	}
	if number, ok := wfToFloat64(value); ok {
		return number != 0
	}
	return false
}

func wfCompareNumbers(operator string, left, right float64) bool {
	if math.IsNaN(left) || math.IsNaN(right) || math.IsInf(left, 0) || math.IsInf(right, 0) {
		return false
	}
	switch operator {
	case WorkflowCheckOpEqual:
		return left == right
	case WorkflowCheckOpNotEqual:
		return left != right
	case WorkflowCheckOpGreater:
		return left > right
	case WorkflowCheckOpGreaterEq:
		return left >= right
	case WorkflowCheckOpLess:
		return left < right
	case WorkflowCheckOpLessEq:
		return left <= right
	}
	return false
}
