package teamapi

import (
	"fmt"
	"strings"
	"testing"
)

func TestParseWorkflowAnswerSpec(t *testing.T) {
	fields, problems := ParseWorkflowAnswerSpec("priority: choice high|normal|low\ncount?: integer; urgent: yes/no\nnote\nratio: float")
	if len(problems) != 0 {
		t.Fatalf("problems = %v, want none", problems)
	}
	want := []WorkflowAnswerField{
		{Name: "priority", Type: "choice", Labels: []string{"high", "normal", "low"}},
		{Name: "count", Type: "integer", Optional: true},
		{Name: "urgent", Type: "yes/no"},
		{Name: "note", Type: "text"},
		{Name: "ratio", Type: "number"},
	}
	if len(fields) != len(want) {
		t.Fatalf("fields = %+v, want %+v", fields, want)
	}
	for i := range want {
		got, exp := fields[i], want[i]
		if got.Name != exp.Name || got.Type != exp.Type || got.Optional != exp.Optional ||
			strings.Join(got.Labels, ",") != strings.Join(exp.Labels, ",") {
			t.Errorf("field %d = %+v, want %+v", i, got, exp)
		}
	}
}

func TestParseWorkflowAnswerSpecProblems(t *testing.T) {
	cases := []struct {
		name string
		spec string
		code string
	}{
		{"bad name", "bad-name: text", "name"},
		{"leading underscores banned", "__hidden: text", "name"},
		{"duplicate", "x: text\nx: text", "duplicate"},
		{"unknown type", "x: banana", "type"},
		{"choice needs two labels", "x: one of only", "labels"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, problems := ParseWorkflowAnswerSpec(tc.spec)
			found := false
			for _, problem := range problems {
				if problem.Code == tc.code {
					found = true
				}
			}
			if !found {
				t.Fatalf("problems = %v, want a %q problem", problems, tc.code)
			}
		})
	}

	oneOf, problems := ParseWorkflowAnswerSpec("x: one of 'a', \"b\"")
	if len(problems) != 0 || len(oneOf) != 1 || oneOf[0].Type != "choice" ||
		strings.Join(oneOf[0].Labels, ",") != "a,b" {
		t.Fatalf("oneOf = %+v problems = %v, want choice [a b] unquoted", oneOf, problems)
	}

	var many strings.Builder
	for i := 0; i < WorkflowAnswerMaxFields+1; i++ {
		fmt.Fprintf(&many, "f%d: text\n", i)
	}
	fields, problems := ParseWorkflowAnswerSpec(many.String())
	if len(fields) != WorkflowAnswerMaxFields {
		t.Fatalf("fields = %d, want cap %d", len(fields), WorkflowAnswerMaxFields)
	}
	foundMany := false
	for _, problem := range problems {
		if problem.Code == "many" {
			foundMany = true
		}
	}
	if !foundMany {
		t.Fatalf("problems = %v, want a many problem", problems)
	}
}

func TestCheckWorkflowAnswerCoercions(t *testing.T) {
	fields := []WorkflowAnswerField{
		{Name: "title", Type: "text"},
		{Name: "count", Type: "integer"},
		{Name: "ratio", Type: "number"},
		{Name: "urgent", Type: "yes/no"},
		{Name: "tags", Type: "list"},
		{Name: "priority", Type: "choice", Labels: []string{"high", "low"}},
		{Name: "note", Type: "text", Optional: true},
	}
	answer, problems := CheckWorkflowAnswer(fields, map[string]any{
		"title":    42,
		"count":    "7",
		"ratio":    1.5,
		"urgent":   "yes",
		"tags":     []any{" a ", 3, ""},
		"priority": "HIGH",
	}, WorkflowAnswerExtraRefuse, WorkflowAnswerEmptyRefuse)
	if len(problems) != 0 {
		t.Fatalf("problems = %v, want none", problems)
	}
	if answer["title"] != "42" || answer["count"] != float64(7) || answer["urgent"] != true ||
		answer["priority"] != "high" {
		t.Fatalf("answer = %v", answer)
	}
	tags, ok := answer["tags"].([]string)
	if !ok || strings.Join(tags, ",") != "a,3" {
		t.Fatalf("tags = %v (%T), want [a 3]", answer["tags"], answer["tags"])
	}
	if _, present := answer["note"]; present {
		t.Fatalf("optional missing note must be dropped: %v", answer)
	}
}

func TestCheckWorkflowAnswerProblems(t *testing.T) {
	fields := []WorkflowAnswerField{
		{Name: "count", Type: "integer"},
		{Name: "urgent", Type: "yes/no"},
		{Name: "priority", Type: "choice", Labels: []string{"high", "low"}},
		{Name: "tags", Type: "list"},
	}
	answer, problems := CheckWorkflowAnswer(fields, map[string]any{
		"count":    2.5,
		"urgent":   "maybe",
		"priority": "mid",
		"tags":     []any{},
		"extra":    1,
		"COUNT":    3,
	}, WorkflowAnswerExtraRefuseMiscased, WorkflowAnswerEmptyRefuse)
	_ = answer
	byName := map[string]string{}
	for _, problem := range problems {
		byName[problem.Name] = problem.Problem
	}
	// refuseMiscased flags only COUNT (miscased), not extra; the
	// integer 2.5 is a type problem, the bad label a label problem,
	// and the empty list (refuse mode) an empty problem.
	want := map[string]string{
		"count": "type", "urgent": "type", "priority": "label", "tags": "empty", "COUNT": "unknown",
	}
	for name, problem := range want {
		if byName[name] != problem {
			t.Errorf("problem[%q] = %q, want %q (all: %v)", name, byName[name], problem, problems)
		}
	}
	if _, present := byName["extra"]; present {
		t.Errorf("refuseMiscased must ignore %q: %v", "extra", problems)
	}
}

func TestCheckWorkflowAnswerGivenEmptyList(t *testing.T) {
	fields := []WorkflowAnswerField{{Name: "tags", Type: "list"}}
	answer, problems := CheckWorkflowAnswer(fields, map[string]any{"tags": []any{}}, WorkflowAnswerExtraIgnore, WorkflowAnswerEmptyGiven)
	if len(problems) != 0 {
		t.Fatalf("problems = %v, want none in given mode", problems)
	}
	tags, ok := answer["tags"].([]string)
	if !ok || len(tags) != 0 {
		t.Fatalf("tags = %v (%T), want given empty list", answer["tags"], answer["tags"])
	}
}

func TestReadWorkflowAnswer(t *testing.T) {
	fields := []WorkflowAnswerField{
		{Name: "name", Type: "text"},
		{Name: "count", Type: "integer"},
	}
	// Field order wins over wire order; the answer envelope unwraps.
	output, problems := ReadWorkflowAnswer(fields, `{"answer":{"count":2,"name":"x"}} trailing`)
	if len(problems) != 0 || output != `{"name":"x","count":2}` {
		t.Fatalf("output = %q problems = %v, want ordered JSON", output, problems)
	}
	// A field literally named "answer" disables the unwrap.
	answerFields := []WorkflowAnswerField{{Name: "answer", Type: "text"}}
	output, problems = ReadWorkflowAnswer(answerFields, `{"answer":"hi"}`)
	if len(problems) != 0 || output != `{"answer":"hi"}` {
		t.Fatalf("output = %q problems = %v, want no unwrap", output, problems)
	}
	// No JSON object at all: one json problem over all field names.
	_, problems = ReadWorkflowAnswer(fields, "no json here")
	if len(problems) != 1 || problems[0].Problem != "json" || problems[0].Name != "name, count" {
		t.Fatalf("problems = %v, want single json problem", problems)
	}
	// Unknown keys are refused.
	_, problems = ReadWorkflowAnswer(fields, `{"name":"x","count":1,"zzz":2}`)
	foundUnknown := false
	for _, problem := range problems {
		if problem.Name == "zzz" && problem.Problem == "unknown" {
			foundUnknown = true
		}
	}
	if !foundUnknown {
		t.Fatalf("problems = %v, want unknown zzz", problems)
	}
}

func TestLastWorkflowJSONObject(t *testing.T) {
	record := LastWorkflowJSONObject(`{"a":"} brace in string"} then {"b":1}`)
	if record == nil || record["b"] != float64(1) {
		t.Fatalf("record = %v, want last object {b:1}", record)
	}
	record = LastWorkflowJSONObject(`{broken} {"ok":true}`)
	if record == nil || record["ok"] != true {
		t.Fatalf("record = %v, want the valid object after the broken one", record)
	}
	if record := LastWorkflowJSONObject("plain text"); record != nil {
		t.Fatalf("record = %v, want nil", record)
	}
}

func TestParseWorkflowCheck(t *testing.T) {
	cases := []struct {
		name string
		text string
		want WorkflowCheck
	}{
		{"bare set", "urgent", WorkflowCheck{{{Name: "urgent", Operator: "set"}}}},
		{"bare unset", "not done", WorkflowCheck{{{Name: "done", Operator: "unset"}}}},
		{"comparison", "priority = high", WorkflowCheck{{{Name: "priority", Operator: "=", Value: "high"}}}},
		{"double equals", "count == 3", WorkflowCheck{{{Name: "count", Operator: "=", Value: "3"}}}},
		{"ordered", "count >= 2", WorkflowCheck{{{Name: "count", Operator: ">=", Value: "2"}}}},
		{"worded is not", "state is not closed", WorkflowCheck{{{Name: "state", Operator: "!=", Value: "closed"}}}},
		{"worded contains quoted or", `title contains "refund or exchange"`,
			WorkflowCheck{{{Name: "title", Operator: "contains", Value: "refund or exchange"}}}},
		{"and binds tighter than or", "a = 1 and b = 2 or c = 3", WorkflowCheck{
			{{Name: "a", Operator: "=", Value: "1"}, {Name: "b", Operator: "=", Value: "2"}},
			{{Name: "c", Operator: "=", Value: "3"}},
		}},
		{"quoted and inside value", `note = "a and b"`, WorkflowCheck{{{Name: "note", Operator: "=", Value: "a and b"}}}},
		{"trailing and stays in the value", "priority = high and",
			WorkflowCheck{{{Name: "priority", Operator: "=", Value: "high and"}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseWorkflowCheck(tc.text)
			if !ok {
				t.Fatalf("ParseWorkflowCheck(%q) not ok", tc.text)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	for _, invalid := range []string{"", "priority =", "and count > 2", "not-a-field = 1"} {
		if _, ok := ParseWorkflowCheck(invalid); ok {
			t.Errorf("ParseWorkflowCheck(%q) ok, want invalid", invalid)
		}
	}
}

func TestWorkflowCheckPasses(t *testing.T) {
	answer := map[string]any{
		"priority": "High",
		"count":    float64(3),
		"urgent":   true,
		"done":     false,
		"tags":     []string{"Refund", "vip"},
		"title":    "Refund request",
		"ratio":    0.0,
	}
	cases := []struct {
		check string
		pass  bool
	}{
		{"priority = high", true},
		{"priority != high", false},
		{"priority = low", false},
		{"count > 2", true},
		{"count >= 3", true},
		{"count < 3", false},
		{"count > abc", false}, // NaN wanted never compares
		{"urgent = yes", true},
		{"urgent != true", false},
		{"done = no", true},
		{"tags contains refund", true},
		{"tags contains missing", false},
		{"tags = vip", true},
		{"tags != vip", false},
		{"tags > 1", true}, // list length comparison
		{"title contains refund", true},
		{"title contains EXCHANGE", false},
		{"urgent", true},
		{"done", false},
		{"ratio", false},
		{"not done", true},
		{"not urgent", false},
		{"missing", false},
		{"not missing", true},
		{"missing = x", false},
		{"priority = low or count > 2", true},
		{"priority = low and count > 2", false},
	}
	for _, tc := range cases {
		check, ok := ParseWorkflowCheck(tc.check)
		if !ok {
			t.Fatalf("check %q did not parse", tc.check)
		}
		if got := WorkflowCheckPasses(check, answer); got != tc.pass {
			t.Errorf("check %q passes = %v, want %v", tc.check, got, tc.pass)
		}
	}
}
