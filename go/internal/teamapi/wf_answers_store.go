package teamapi

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
)

// WorkflowAnswerSource over the workflow store: the faithful
// stepAnswer derivation the satellite runner's seam was waiting
// for (wf_satellites.go, "Answer-field sources for the check
// form"). Bun semantics mirrored (workflow-answers.ts
// givenAnswer/givenAnswers/stepAnswer and answerOf/stepGraph in
// workflows.ts, plus workflowAnswerSources and the trigger-field
// tables in the contracts package, at the fork pin):
//
//   - Sources are the upstream answer-giving nodes of the step's
//     node (workflowAnswerSources): walked backwards over text
//     edges only, through condition/approval pass-throughs, with
//     spec fields from workflowAnswerFieldsOf, or — with no spec —
//     the built-in trigger fields (schedule/github/discord/
//     telegram/slack) under the host scope (triggerFields: true).
//   - Only the latest step per source node counts, and only when
//     done with a non-empty output: in a run, the latest attempt
//     per node of that run (Bun latestSteps); solo, the workflow's
//     newest done step per node (Bun latestDone).
//   - Each output is spec-filtered (givenAnswer): the last JSON
//     object in the output, a trigger node's {"data": ...} unwrap,
//     then checkWorkflowAnswer in ignore/given mode for spec
//     sources — coerced values only, problems discarded — and for
//     built-in trigger sources the record projected through the
//     trigger-field paths then checked in ignore/refuse mode
//     (Bun triggerAnswer defaults).
//   - Answers merge in step-sequence order; a later source's
//     field overwrites an earlier one's (Bun Object.fromEntries
//     over the sequence-sorted given answers).
//
// Graph and latest-steps resolution mirrors Bun answerOf: the
// run's graph snapshot wins over the workflow detail graph, and a
// run step reads only its own run's steps (a solo done step never
// leaks into a run, and vice versa). An unknown step, workflow or
// node answers an honest empty record (Bun answerOf returns {}
// when no graph is found) — never the runner's fallback. That
// fallback (the last JSON object of the step input, unfiltered)
// stays documented in wf_satellites.go and applies only while no
// Answers seam is wired; wiring this source replaces it for every
// condition check.
//
// Documented port divergences, both inert:
//   - The schedule-record patterns use Go RE2 \S (ASCII space
//     class) where JS uses the unicode \s; only exotic unicode
//     spaces inside a trigger output line could differ.
//   - Bun reads outputs from the step rows the walk settled; this
//     host's walk stores the same rows, so no derivation input is
//     missing. Step settings/sources columns are not consulted
//     (Bun stepAnswer does not read them either).
//
// Coordinator wiring (exact line, daemon.go's WorkflowSatelliteDeps
// literal): add `Answers: teamapi.NewWorkflowStoreAnswerSource(workflowStore),`
// next to the Agent field. The source is immutable after
// construction and spawns no goroutines; the store's single
// connection serializes its reads.

var _ WorkflowAnswerSource = (*WorkflowStoreAnswerSource)(nil)

// WorkflowStoreAnswerSource is the WorkflowAnswerSource over a
// WorkflowStore. The zero value (and a nil receiver) answers an
// honest empty record instead of panicking.
type WorkflowStoreAnswerSource struct {
	store *WorkflowStore
}

// NewWorkflowStoreAnswerSource builds the answer source over the
// workflow store.
func NewWorkflowStoreAnswerSource(store *WorkflowStore) *WorkflowStoreAnswerSource {
	return &WorkflowStoreAnswerSource{store: store}
}

// StepAnswer derives the checked answer record one step's node
// merges from its upstream sources (Bun stepAnswer over the
// step's graph and latest steps).
func (s *WorkflowStoreAnswerSource) StepAnswer(ctx context.Context, stepID string) (map[string]any, error) {
	return s.WorkflowAnswers(ctx, WorkflowTurnRequest{StepID: stepID})
}

// WorkflowAnswers implements WorkflowAnswerSource: the merged,
// spec-filtered answers of the condition node req identifies.
func (s *WorkflowStoreAnswerSource) WorkflowAnswers(ctx context.Context, req WorkflowTurnRequest) (map[string]any, error) {
	if s == nil || s.store == nil || req.StepID == "" {
		return map[string]any{}, nil
	}
	step, found, err := s.store.StepByID(ctx, req.StepID)
	if err != nil {
		return nil, fmt.Errorf("workflow answers: load step: %w", err)
	}
	if !found {
		return map[string]any{}, nil
	}
	workflowID := step.WorkflowID
	if workflowID == "" {
		workflowID = req.WorkflowID
	}
	nodeID := step.NodeID
	if nodeID == "" {
		nodeID = req.NodeID
	}
	runID := step.RunID
	if runID == nil {
		runID = req.RunID
	}
	latest, err := s.store.wfStoreLatestSteps(ctx, workflowID, runID)
	if err != nil {
		return nil, fmt.Errorf("workflow answers: load latest steps: %w", err)
	}
	// Bun stepGraph: the run's graph snapshot wins over the
	// workflow's current detail graph.
	var graph *WorkflowGraph
	if runID != nil {
		run, runFound, runErr := s.store.RunByID(ctx, *runID)
		if runErr != nil {
			return nil, fmt.Errorf("workflow answers: load run: %w", runErr)
		}
		if runFound && run.Graph != nil {
			graph = run.Graph
		}
	}
	if graph == nil {
		detail, detailFound, detailErr := s.store.Detail(ctx, workflowID)
		if detailErr != nil {
			return nil, fmt.Errorf("workflow answers: load workflow: %w", detailErr)
		}
		if detailFound {
			detailGraph := detail.Graph
			graph = &detailGraph
		}
	}
	if graph == nil {
		return map[string]any{}, nil
	}
	return wfStoreStepAnswer(*graph, nodeID, latest), nil
}

// wfStoreLatestSteps mirrors Bun answerOf's latest map: in a run,
// the newest attempt per node (a later attempt wins ties, as in
// Bun latestSteps); solo, the newest done step per node.
func (s *WorkflowStore) wfStoreLatestSteps(ctx context.Context, workflowID string, runID *string) (map[string]StoredWorkflowStep, error) {
	if runID == nil {
		return s.LatestDoneSteps(ctx, workflowID)
	}
	steps, err := s.StepsOfRun(ctx, *runID)
	if err != nil {
		return nil, err
	}
	latest := make(map[string]StoredWorkflowStep, len(steps))
	for _, step := range steps {
		current, ok := latest[step.NodeID]
		if !ok || step.Attempt >= current.Attempt {
			latest[step.NodeID] = step
		}
	}
	return latest, nil
}

// wfStoreAnswerSourceEntry is one upstream answer source (Bun
// WorkflowAnswerSource in the contracts package).
type wfStoreAnswerSourceEntry struct {
	node    WorkflowNode
	fields  []WorkflowAnswerField
	builtIn bool
}

// wfStoreAnswerSources ports workflowAnswerSources with the host
// scope (triggerFields: true): text edges backwards from nodeID,
// condition/approval pass-throughs recursed into inline, every
// upstream node visited at most once.
func wfStoreAnswerSources(graph WorkflowGraph, nodeID string) []wfStoreAnswerSourceEntry {
	nodes := make(map[string]WorkflowNode, len(graph.Nodes))
	for _, node := range graph.Nodes {
		nodes[node.ID] = node
	}
	var sources []wfStoreAnswerSourceEntry
	seen := map[string]bool{nodeID: true}
	var visit func(id string)
	visit = func(id string) {
		for _, edge := range graph.Edges {
			if edge.To != id || edge.Type != "text" || seen[edge.From] {
				continue
			}
			seen[edge.From] = true
			node, ok := nodes[edge.From]
			if !ok {
				continue
			}
			if fields := WorkflowAnswerFieldsOf(node); len(fields) > 0 {
				sources = append(sources, wfStoreAnswerSourceEntry{node: node, fields: fields})
				continue
			}
			if builtIn := wfStoreTriggerFieldsOf(node); len(builtIn) > 0 {
				fields := make([]WorkflowAnswerField, len(builtIn))
				for i, field := range builtIn {
					fields[i] = field.field
				}
				sources = append(sources, wfStoreAnswerSourceEntry{node: node, fields: fields, builtIn: true})
				continue
			}
			if node.Kind == "condition" || node.Kind == "approval" {
				visit(node.ID)
			}
		}
	}
	visit(nodeID)
	return sources
}

// wfStoreStepAnswer ports stepAnswer: the done sources' given
// answers merged in step-sequence order, later fields winning.
func wfStoreStepAnswer(graph WorkflowGraph, nodeID string, latest map[string]StoredWorkflowStep) map[string]any {
	type given struct {
		sequence int64
		answer   map[string]any
	}
	givens := make([]given, 0)
	for _, source := range wfStoreAnswerSources(graph, nodeID) {
		step, ok := latest[source.node.ID]
		if !ok || step.Status != "done" || step.Output == nil || *step.Output == "" {
			continue
		}
		givens = append(givens, given{sequence: step.Sequence, answer: wfStoreGivenAnswer(source, *step.Output)})
	}
	sort.SliceStable(givens, func(i, j int) bool { return givens[i].sequence < givens[j].sequence })
	merged := map[string]any{}
	for _, entry := range givens {
		for name, value := range entry.answer {
			merged[name] = value
		}
	}
	return merged
}

// wfStoreGivenAnswer ports givenAnswer: one source's output read
// against its fields, keeping only the coerced values.
func wfStoreGivenAnswer(source wfStoreAnswerSourceEntry, output string) map[string]any {
	if source.builtIn {
		return wfStoreTriggerAnswer(source.node, output)
	}
	record := LastWorkflowJSONObject(output)
	if record == nil {
		return map[string]any{}
	}
	var given any = record
	if source.node.Kind == "trigger" {
		if data, ok := record["data"]; ok {
			given = data
		}
	}
	answer, _ := CheckWorkflowAnswer(source.fields, given, WorkflowAnswerExtraIgnore, WorkflowAnswerEmptyGiven)
	return answer
}

// wfStoreTriggerAnswer ports triggerAnswer: the built-in trigger
// record (schedule lines or the last JSON object) projected
// through the trigger-field paths, then checked with Bun's
// defaults (ignore extra keys, refuse an empty list).
func wfStoreTriggerAnswer(node WorkflowNode, output string) map[string]any {
	fields := wfStoreTriggerFieldsOf(node)
	if len(fields) == 0 {
		return map[string]any{}
	}
	var record map[string]any
	if workflowNodeFieldText(node, "trigger") == "schedule" {
		scheduleRecord, ok := wfStoreScheduleRecord(output)
		if !ok {
			return map[string]any{}
		}
		record = scheduleRecord
	} else {
		record = LastWorkflowJSONObject(output)
		if record == nil {
			return map[string]any{}
		}
	}
	flat := make([]WorkflowAnswerField, len(fields))
	for i, field := range fields {
		flat[i] = field.field
	}
	answer, _ := CheckWorkflowAnswer(flat, wfStoreTriggerRecord(fields, record), WorkflowAnswerExtraIgnore, WorkflowAnswerEmptyRefuse)
	return answer
}

// wfStoreTriggerField is one built-in trigger field with the
// record path it reads (Bun WorkflowTriggerField).
type wfStoreTriggerField struct {
	field WorkflowAnswerField
	path  []string
}

func wfStoreTriggerFieldOf(name, typ string, optional bool, path ...string) wfStoreTriggerField {
	return wfStoreTriggerField{
		field: WorkflowAnswerField{Name: name, Type: typ, Optional: optional},
		path:  slices.Clone(path),
	}
}

func wfStoreDataPath(path ...string) []string {
	return append([]string{"data"}, path...)
}

func wfStoreMessageTriggerFields() []wfStoreTriggerField {
	return []wfStoreTriggerField{
		wfStoreTriggerFieldOf("text", "text", false, wfStoreDataPath("text")...),
		wfStoreTriggerFieldOf("author", "text", false, wfStoreDataPath("author")...),
		wfStoreTriggerFieldOf("author_id", "text", false, wfStoreDataPath("authorId")...),
		wfStoreTriggerFieldOf("message_id", "text", false, wfStoreDataPath("messageId")...),
	}
}

// wfStoreTriggerFieldsOf ports workflowTriggerFields: the
// built-in fields of a trigger node by its trigger kind (manual
// and webhook have none; a webhook spec source reads through
// givenAnswer instead).
func wfStoreTriggerFieldsOf(node WorkflowNode) []wfStoreTriggerField {
	if node.Kind != "trigger" {
		return nil
	}
	switch workflowNodeFieldText(node, "trigger") {
	case "schedule":
		return []wfStoreTriggerField{
			wfStoreTriggerFieldOf("run_time", "text", false, "runTime"),
			wfStoreTriggerFieldOf("local_date", "text", true, "localDate"),
			wfStoreTriggerFieldOf("local_time", "text", true, "localTime"),
			wfStoreTriggerFieldOf("weekday", "text", true, "weekday"),
		}
	case "github":
		return []wfStoreTriggerField{
			wfStoreTriggerFieldOf("repository", "text", false, wfStoreDataPath("repository")...),
			wfStoreTriggerFieldOf("actor", "text", false, wfStoreDataPath("actor")...),
			wfStoreTriggerFieldOf("action", "text", true, wfStoreDataPath("action")...),
			wfStoreTriggerFieldOf("number", "integer", false, wfStoreDataPath("number")...),
			wfStoreTriggerFieldOf("pull_request", "yes/no", false, wfStoreDataPath("pullRequest")...),
			wfStoreTriggerFieldOf("url", "text", false, wfStoreDataPath("url")...),
			wfStoreTriggerFieldOf("title", "text", true, wfStoreDataPath("title")...),
			wfStoreTriggerFieldOf("body", "text", true, wfStoreDataPath("body")...),
			wfStoreTriggerFieldOf("author", "text", true, wfStoreDataPath("author")...),
			wfStoreTriggerFieldOf("state", "text", true, wfStoreDataPath("state")...),
			wfStoreTriggerFieldOf("labels", "list", true, wfStoreDataPath("labels")...),
			wfStoreTriggerFieldOf("label", "text", true, wfStoreDataPath("label")...),
			wfStoreTriggerFieldOf("assignee", "text", true, wfStoreDataPath("assignee")...),
			wfStoreTriggerFieldOf("reviewer", "text", true, wfStoreDataPath("reviewer")...),
			wfStoreTriggerFieldOf("comment_author", "text", true, wfStoreDataPath("comment", "author")...),
			wfStoreTriggerFieldOf("comment_body", "text", true, wfStoreDataPath("comment", "body")...),
			wfStoreTriggerFieldOf("comment_url", "text", true, wfStoreDataPath("comment", "url")...),
			wfStoreTriggerFieldOf("check_conclusion", "text", true, wfStoreDataPath("checks", "conclusion")...),
			wfStoreTriggerFieldOf("check_app", "text", true, wfStoreDataPath("checks", "app")...),
			wfStoreTriggerFieldOf("head_branch", "text", true, wfStoreDataPath("checks", "headBranch")...),
		}
	case "discord":
		return append(wfStoreMessageTriggerFields(),
			wfStoreTriggerFieldOf("channel", "text", false, wfStoreDataPath("channel")...),
			wfStoreTriggerFieldOf("channel_id", "text", false, wfStoreDataPath("channelId")...),
			wfStoreTriggerFieldOf("server", "text", false, wfStoreDataPath("server")...),
		)
	case "telegram":
		return append(wfStoreMessageTriggerFields(),
			wfStoreTriggerFieldOf("chat", "text", false, wfStoreDataPath("chat")...),
			wfStoreTriggerFieldOf("chat_id", "text", false, wfStoreDataPath("chatId")...),
		)
	case "slack":
		return append(wfStoreMessageTriggerFields(),
			wfStoreTriggerFieldOf("channel", "text", false, wfStoreDataPath("channel")...),
			wfStoreTriggerFieldOf("channel_id", "text", false, wfStoreDataPath("channelId")...),
			wfStoreTriggerFieldOf("workspace", "text", false, wfStoreDataPath("workspace")...),
			wfStoreTriggerFieldOf("thread_id", "text", true, wfStoreDataPath("threadId")...),
		)
	default:
		return nil
	}
}

// wfStoreTriggerRecord ports workflowTriggerRecord: each field's
// path walked through nested records; missing, null and empty
// string values are skipped (false and 0 are kept, as in Bun).
func wfStoreTriggerRecord(fields []wfStoreTriggerField, record map[string]any) map[string]any {
	projected := map[string]any{}
	for _, field := range fields {
		var current any = record
		found := true
		for _, key := range field.path {
			currentRecord, isRecord := current.(map[string]any)
			if !isRecord {
				found = false
				break
			}
			value, present := currentRecord[key]
			if !present {
				found = false
				break
			}
			current = value
		}
		if !found || current == nil {
			continue
		}
		if text, isText := current.(string); isText && text == "" {
			continue
		}
		projected[field.field.Name] = current
	}
	return projected
}

var (
	wfStoreScheduleRunTimeRe   = regexp.MustCompile(`(?m)^Run time: (\S+)$`)
	wfStoreScheduleLocalTimeRe = regexp.MustCompile(`(?m)^Local time of this run: ([A-Za-z]+), (\d{4}-\d{2}-\d{2}) (\d{2}:\d{2}) in `)
)

// wfStoreScheduleRecord ports workflowScheduleRecord: the run
// time (required) plus weekday/local date/time when the local
// line is present.
func wfStoreScheduleRecord(output string) (map[string]any, bool) {
	runTime := wfStoreScheduleRunTimeRe.FindStringSubmatch(output)
	if runTime == nil {
		return nil, false
	}
	record := map[string]any{"runTime": runTime[1]}
	if local := wfStoreScheduleLocalTimeRe.FindStringSubmatch(output); local != nil {
		record["weekday"] = local[1]
		record["localDate"] = local[2]
		record["localTime"] = local[3]
	}
	return record, true
}
