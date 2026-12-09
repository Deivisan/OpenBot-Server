package teamapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// Workflow step-kind satellite producers (inventory §6 workflows,
// §11 L5): the deferred kinds behind the WorkflowTurnRunner seam
// in workflows_runs.go — llm, image, condition (both the check-DSL
// and the model-judged forms) and output-with-target. The engine
// settles trigger/prompt/asset/output-without-target inline and
// agent steps through the daemon's turn adapter; this runner
// covers the rest so the engine no longer settles them failed for
// want of a producer shape. It announces nothing: wiring it (with
// whatever seams exist) stays the coordinator's line, exactly like
// the side-question seam in side_question.go.
//
// Bun semantics mirrored (workflows.ts execute/startGeneration/
// startMedia and the output senders, at the fork pin):
//   - llm: one toolless model generation (Bun generateText under
//     the generation lock) over modelStepPrompt(system, prompt,
//     input); provider/model/effort ride from the node fields.
//     When the node declares answer fields, the prompt gains the
//     JSON answer contract, a reply that does not fit is retried
//     once with the fix ask, and the step output is the checked
//     answer JSON (ReadWorkflowAnswer) — twice-wrong settles
//     failed with the Bun answerInvalid text. Without fields the
//     reply is the output verbatim.
//   - condition with a check: parseWorkflowCheck over the node's
//     check field; invalid settles failed checkInvalid, valid
//     settles done with output = input and branch yes/no from
//     workflowCheckPasses over the step's answer. Condition
//     without a check (the rule form): one toolless generation
//     over conditionPrompt(rule, input); the first word decides
//     the branch, anything unclear settles failed
//     conditionUnclear. Output is the input in both forms.
//   - image: media kind/specs/model resolution over the published
//     tables (wf_satellites_prompts.go), the mediaStepPrompt, and
//     one generateMedia call whose attachment id is the step
//     output; credit providers (sunra/higgsfield/openbot) ride a
//     4-wide semaphore and subscription providers a 2-wide one,
//     mirroring Bun's creditMedia/subscriptionMedia. An empty
//     request (no prompt, no input, no pictures) settles failed
//     mediaEmptyRequest before any producer check, an absent
//     producer settles failed nodeUnsupported, an unresolvable
//     model settles failed modelUnavailable — Bun's order.
//   - output: target "" never reaches this runner (the engine
//     settles it inline). "channel" posts resultText(title, input)
//     to connectionId/placeId (missing place or blank input settle
//     without posting, exactly as Bun sendOutput); "chat-channel"
//     posts the input as a workflow-authored channel note;
//     discord/telegram/slack and github delegate their plans to
//     the poster seam (see boundaries); "notify" and any unknown
//     target settle done with the input, Bun's default branch.
//     Poster failure outcomes map through Bun's outputError texts
//     (not-running/gone/refused, else uncertain).
//
// Turn lifetimes: every seam call runs under the context the
// engine hands RunStep (producer lifetime + turn timeout) — never
// a request context. A seam error wrapping context.Canceled or
// DeadlineExceeded reports interrupted, matching the Workflow-
// TurnRunner contract (InterruptStep plus the engine's own turn
// cancel). No goroutine is spawned here: the pump goroutine in
// workflows_runs.go owns the step. The only locks held across a
// seam call are Bun's own serialization points: the generation
// lock around text generation and the media semaphores.
//
// Documented boundaries (satellite modules OUT of this lane; the
// seams below are where they plug in):
//   - No toolless/ephemeral generation exists in the Go host
//     today (side_question.go documents the same gap for internal/
//     acp + internal/turns: one session per client, no tool-
//     refusal mode, and RunOnceAgent persists a tooled chat turn).
//     The llm/condition-rule producers therefore sit behind
//     WorkflowTextGenerator; with no generator wired they settle
//     failed honestly instead of faking a chat turn. The driver
//     addition the seam needs is the PromptToolless entry point
//     side_question.go specifies, plus a choose-model default
//     when provider/model are nil (Bun chooseTextModel).
//   - Node provider strings are passed through unvalidated: Bun
//     filters through isAgentProvider; the Go host has no provider
//     table here, so validation rides the generator seam. Effort
//     IS validated against AGENT_REASONING_EFFORTS.
//   - Answer-field sources for the check form: Bun merges the
//     checked answers of every upstream answer source
//     (stepAnswer over workflowAnswerSources, spec-filtered). The
//     runner seam carries only the step input text, so the
//     default derivation reads the last JSON object in that input
//     unfiltered (no spec coercion, no {"data": ...} unwrap). The
//     WorkflowAnswerSource seam overrides it when the
//     answers/store satellite wires the faithful derivation.
//   - Media inputs: Bun resolves image/file edge inputs (+ first/
//     last-frame/video roles), earlier-job lookups for openbot
//     retries, picture sizing and the live catalogs from the
//     graph + run store. The seam carries none of that yet, so
//     Images/EarlierJobIDs start empty and specs resolve against
//     the built-in model table only. No Go media generation seam
//     exists today (turns/answer_files.go says the same), so with
//     no generator wired image settles failed honestly.
//   - Output plans/ledgers: Bun records a claimable output
//     delivery before posting (addOutput/claimOutput/endOutput)
//     and resumes it after a restart, builds discord/telegram/
//     slack reply/react plans from the run payload, and runs the
//     whole GitHub plan/api/action ledger. The Go run store has
//     no output deliveries table (workflows_runs_store.go), the
//     runner seam carries no run payload, title (TitleOf seam
//     supplies it when wired) or trigger message. So: channel and
//     chat-channel delegate one poster call and settle from its
//     outcome (an uncertain outcome is failed-uncertain and not
//     resumable here); github/discord/telegram/slack delegate
//     everything plan-shaped to the poster and return its
//     Message verbatim when it gives one; with no poster wired,
//     github settles failed githubNotConnected and the chat apps
//     settle failed outputNotRunning — Bun's own missing-producer
//     branches. The notify side effect (push notice) also stays
//     unwired: the engine's settle still fires workflows-changed.
//
// Coordinator wiring (exact lines, see the lane report): replace
// `Runner: workflowTurnAdapter{driver: d.turns}` with
// `Runner: teamapi.NewWorkflowSatelliteRunner(teamapi.
// WorkflowSatelliteDeps{Agent: workflowTurnAdapter{driver:
// d.turns}})` and add seam fields as their drivers land. Nothing
// is announced here; the workflows-v1 flip stays with the
// coordinator once the adapter wiring serves every kind.

// Fixed step-failure texts (Bun source texts error.workflow.* and
// error.backend.channel* in packages/i18n/src/messages/en).
const (
	wfSatConditionUnclearText     = "The model did not answer yes or no."
	wfSatCheckInvalidText         = "The check of this step is not valid. Correct it, then run the step again."
	wfSatAnswerInvalidText        = "The answer did not have the fields that this step asks for: %s. Run the step again."
	wfSatMediaEmptyText           = "Write a description, or run the steps before this one so that a text or a picture comes in."
	wfSatMediaFailedText          = "The model could not make the image or video. Run the step again."
	wfSatModelUnavailableText     = "The model of this step is not available. Choose a different model for this step."
	wfSatNodeUnsupportedText      = "This version of OpenBot cannot run image, file and message steps yet."
	wfSatOutputPlaceMissingText   = "Choose a messaging place for this output."
	wfSatOutputChannelMissingText = "Choose a channel for this output."
	wfSatOutputChannelFailedText  = "OpenBot could not post the result in the channel. Run the step again."
	wfSatChannelNotFoundText      = "Channel not found."
	wfSatChannelArchivedText      = "Restore this channel before sending messages or changing tasks."
	wfSatOutputConnectionOffText  = "The messaging connection of this output is off or removed. Choose a place again."
	wfSatOutputNotRunningText     = "The messaging connection does not run now. Try again when it runs."
	wfSatOutputRefusedText        = "The place refused the post. Make sure that OpenBot can post there."
	wfSatOutputUncertainText      = "The post stopped on its way. Part of it can be in the place. Look there before you try again."
	wfSatGitHubNotConnectedText   = "Connect GitHub on the computer that runs this workflow."

	// wfSatelliteAccountNameLimit is INPUT_LIMITS.accountName, the
	// chat-channel author name slice.
	wfSatelliteAccountNameLimit = 120
)

// Poster outcome values (WorkflowOutputResult.Outcome). "posted"
// settles done; the messaging failures ride Bun's outputError
// mapping; "missing"/"archived" are the chat-channel outcomes.
const (
	WorkflowOutputPosted     = "posted"
	WorkflowOutputMissing    = "missing"
	WorkflowOutputArchived   = "archived"
	WorkflowOutputFailed     = "failed"
	WorkflowOutputGone       = "gone"
	WorkflowOutputNotRunning = "not-running"
	WorkflowOutputRefused    = "refused"
	WorkflowOutputUncertain  = "uncertain"
)

// WorkflowTextRequest is one toolless generation (Bun
// WorkflowTextRequest). Provider/Model/Effort are nil when the
// node does not choose (the generator picks its default, Bun
// chooseTextModel). Images are file paths (empty until the
// media-inputs satellite resolves graph edges). AnswerFields is
// set only for llm steps that declare an answer spec, so the
// generator can schema-constrain the reply (Bun outputSchema).
type WorkflowTextRequest struct {
	Provider     *string
	Model        *string
	Effort       *string
	Prompt       string
	Images       []string
	AnswerFields []WorkflowAnswerField
}

// WorkflowTextGenerator is the one-shot toolless generation seam
// (the PromptToolless entry point side_question.go specifies).
// Implementations must honor ctx cancellation and must not
// persist, queue or event anything — the step row is the only
// record. Calls are serialized by the runner (Bun generationLock).
type WorkflowTextGenerator interface {
	GenerateWorkflowText(ctx context.Context, req WorkflowTextRequest) (string, error)
}

// WorkflowMediaImage is one picture input with its role (Bun
// MediaImageRole).
type WorkflowMediaImage struct {
	Role         string // first | last | reference | file
	AttachmentID string
}

// WorkflowMediaRequest is one media generation (Bun
// WorkflowMediaRequest). EarlierJobIDs carries openbot retry
// lookups (empty until the run-store satellite exists).
type WorkflowMediaRequest struct {
	JobID         string
	EarlierJobIDs []string
	Kind          string // image | video
	Provider      string
	Model         string
	CatalogID     string
	Account       *string
	Specs         WorkflowMediaSpecs
	Prompt        string
	Images        []WorkflowMediaImage
	Voice         *string
}

// WorkflowMediaGenerator is the media generation seam. It returns
// the stored attachment id; sizing/cropping to Specs.Size rides
// the generator (Bun sizePicture falls back to the uncropped
// picture on failure, which the generator owns).
type WorkflowMediaGenerator interface {
	GenerateWorkflowMedia(ctx context.Context, req WorkflowMediaRequest) (string, error)
}

// WorkflowOutputRequest is one output delivery attempt. Fields are
// the node's own (copied defensively); Text is already the exact
// post body for channel/chat-channel (resultText / raw input),
// and the raw step input for the chat apps and github, whose
// plans the poster builds. Title feeds the chat-channel author
// name; AuthorID is "workflow:<workflowId>" for chat-channel.
type WorkflowOutputRequest struct {
	Target       string
	WorkflowID   string
	RunID        *string
	StepID       string
	NodeID       string
	ConnectionID string
	PlaceID      string
	ChannelID    string
	Repository   string
	Item         string
	Action       string
	Emoji        string
	Text         string
	Title        string
	AuthorID     string
}

// WorkflowOutputResult is the poster's verdict: Outcome (posted |
// missing | archived | not-running | gone | refused |
// uncertain | failed), Output (the step output on posted — only
// github's differs from the step input), and Message (a
// satellite-specific failure text, e.g. a GitHub plan refusal,
// returned verbatim when set).
type WorkflowOutputResult struct {
	Outcome string
	Output  string
	Message string
}

// WorkflowOutputPoster is the output delivery seam. The runner
// owns the Bun pre-checks (missing place/channel, blank input)
// and the outcome-to-text mapping; everything plan-shaped
// (connection registry, trigger-message plans, claim ledger,
// GitHub api calls) rides this seam.
type WorkflowOutputPoster interface {
	PostWorkflowOutput(ctx context.Context, req WorkflowOutputRequest) (WorkflowOutputResult, error)
}

// WorkflowAnswerSource derives the checked answer record a
// condition check evaluates over (Bun stepAnswer). Nil means the
// runner's last-JSON-object derivation from the step input (see
// the file header for its divergence).
type WorkflowAnswerSource interface {
	WorkflowAnswers(ctx context.Context, req WorkflowTurnRequest) (map[string]any, error)
}

// WorkflowSatelliteDeps is the attach surface for
// NewWorkflowSatelliteRunner. Agent delegates agent-kind steps
// (nil settles them failed honestly). Text/Media/Outputs/Answers
// are the satellite seams; nil keeps the honest-failed fallback
// per kind. TitleOf supplies the workflow title for output
// texts/poster author names; nil titles as "".
type WorkflowSatelliteDeps struct {
	Agent   WorkflowTurnRunner
	Text    WorkflowTextGenerator
	Media   WorkflowMediaGenerator
	Outputs WorkflowOutputPoster
	Answers WorkflowAnswerSource
	TitleOf func(workflowID string) string
}

var workflowSatelliteEfforts = map[string]bool{
	"none": true, "minimal": true, "low": true, "medium": true,
	"high": true, "xhigh": true, "max": true, "ultra": true,
}

const (
	workflowCreditMediaAtOnce       = 4
	workflowSubscriptionMediaAtOnce = 2
)

var errWorkflowTextUnavailable = errors.New("workflow text generation is not available on this host")

// WorkflowSatelliteRunner is the WorkflowTurnRunner for the
// deferred step kinds. The zero value is usable (it settles every
// kind failed honestly except the inline ones the engine never
// dispatches here); NewWorkflowSatelliteRunner is the intended
// constructor.
type WorkflowSatelliteRunner struct {
	agent   WorkflowTurnRunner
	text    WorkflowTextGenerator
	media   WorkflowMediaGenerator
	outputs WorkflowOutputPoster
	answers WorkflowAnswerSource
	titleOf func(workflowID string) string

	genMu sync.Mutex // Bun generationLock: one text generation at a time

	semOnce           sync.Once
	creditMedia       chan struct{}
	subscriptionMedia chan struct{}
}

// NewWorkflowSatelliteRunner builds the satellite runner over the
// deps seams.
func NewWorkflowSatelliteRunner(deps WorkflowSatelliteDeps) *WorkflowSatelliteRunner {
	runner := &WorkflowSatelliteRunner{
		agent:   deps.Agent,
		text:    deps.Text,
		media:   deps.Media,
		outputs: deps.Outputs,
		answers: deps.Answers,
		titleOf: deps.TitleOf,
	}
	runner.ensureSemaphores()
	return runner
}

func (r *WorkflowSatelliteRunner) ensureSemaphores() {
	r.semOnce.Do(func() {
		r.creditMedia = make(chan struct{}, workflowCreditMediaAtOnce)
		r.subscriptionMedia = make(chan struct{}, workflowSubscriptionMediaAtOnce)
	})
}

// RunStep implements WorkflowTurnRunner for llm/image/condition/
// output kinds and delegates agent steps.
func (r *WorkflowSatelliteRunner) RunStep(ctx context.Context, req WorkflowTurnRequest) (WorkflowTurnResult, error) {
	switch req.Kind {
	case "agent":
		if r.agent != nil {
			return r.agent.RunStep(ctx, req)
		}
		return wfSatelliteFailedResult(req.Kind), nil
	case "llm":
		return r.runLLM(ctx, req), nil
	case "condition":
		return r.runCondition(ctx, req), nil
	case "image":
		return r.runImage(ctx, req), nil
	case "output":
		return r.runOutput(ctx, req), nil
	default:
		return wfSatelliteFailedResult(req.Kind), nil
	}
}

// InterruptStep delegates agent interrupts; the satellite kinds
// have no driver turn to interrupt — the engine cancels their
// turn context, which every seam above honors.
func (r *WorkflowSatelliteRunner) InterruptStep(ctx context.Context, req WorkflowInterruptRequest) bool {
	if req.Kind == "agent" && r.agent != nil {
		return r.agent.InterruptStep(ctx, req)
	}
	return false
}

func wfSatelliteFailedResult(kind string) WorkflowTurnResult {
	return WorkflowTurnResult{
		Status: workflowTurnFailed,
		Error:  fmt.Sprintf("workflow step kind %s has no producer in this host", kind),
	}
}

func wfSatelliteCompletedResult(output string) WorkflowTurnResult {
	return WorkflowTurnResult{Status: workflowTurnCompleted, Output: output}
}

func wfSatelliteFailedTextResult(message string) WorkflowTurnResult {
	return WorkflowTurnResult{Status: workflowTurnFailed, Error: message}
}

// wfSatelliteSeamError maps a seam failure onto the runner
// contract: context ends report interrupted (the engine settles
// stopped), everything else failed with the seam's text.
func wfSatelliteSeamError(ctx context.Context, err error) WorkflowTurnResult {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return WorkflowTurnResult{Status: workflowTurnInterrupted}
	}
	if ctx != nil && ctx.Err() != nil {
		return WorkflowTurnResult{Status: workflowTurnInterrupted}
	}
	return WorkflowTurnResult{Status: workflowTurnFailed, Error: err.Error()}
}

func (r *WorkflowSatelliteRunner) generateText(ctx context.Context, req WorkflowTextRequest) (string, error) {
	if r.text == nil {
		return "", errWorkflowTextUnavailable
	}
	r.genMu.Lock()
	defer r.genMu.Unlock()
	return r.text.GenerateWorkflowText(ctx, req)
}

// wfSatelliteTextChoice reads provider/model/effort off a node
// (Bun startGeneration with isAgentProvider/isReasoningEffort
// validation; provider strings pass through — see the header).
func wfSatelliteTextChoice(node WorkflowNode) (provider, model, effort *string) {
	if value := workflowNodeFieldText(node, "provider"); value != "" {
		copied := value
		provider = &copied
	}
	if value := workflowNodeFieldText(node, "model"); value != "" {
		copied := value
		model = &copied
	}
	if value := workflowNodeFieldText(node, "effort"); value != "" && workflowSatelliteEfforts[value] {
		copied := value
		effort = &copied
	}
	return provider, model, effort
}

func (r *WorkflowSatelliteRunner) runLLM(ctx context.Context, req WorkflowTurnRequest) WorkflowTurnResult {
	if r.text == nil {
		return wfSatelliteFailedResult(req.Kind)
	}
	fields := WorkflowAnswerFieldsOf(req.Node)
	prompt := WorkflowModelStepPrompt(
		workflowNodeFieldText(req.Node, "system"),
		workflowNodeFieldText(req.Node, "prompt"),
		req.Input,
	)
	if len(fields) > 0 {
		prompt += "\n\n" + WorkflowModelAnswerAsk(fields)
	}
	provider, model, effort := wfSatelliteTextChoice(req.Node)
	generate := func(body string) (string, error) {
		return r.generateText(ctx, WorkflowTextRequest{
			Provider: provider, Model: model, Effort: effort,
			Prompt: body, AnswerFields: fields,
		})
	}
	text, err := generate(prompt)
	if err != nil {
		return wfSatelliteSeamError(ctx, err)
	}
	if len(fields) == 0 {
		return wfSatelliteCompletedResult(text)
	}
	output, problems := ReadWorkflowAnswer(fields, text)
	if len(problems) == 0 {
		return wfSatelliteCompletedResult(output)
	}
	fixPrompt := prompt + "\n\n--- your answer ---\n" + text + "\n\n" + WorkflowAnswerFixAsk(fields, problems)
	fixed, err := generate(fixPrompt)
	if err != nil {
		return wfSatelliteSeamError(ctx, err)
	}
	output, problems = ReadWorkflowAnswer(fields, fixed)
	if len(problems) > 0 {
		return wfSatelliteFailedTextResult(fmt.Sprintf(wfSatAnswerInvalidText, WorkflowAnswerProblemNames(problems)))
	}
	return wfSatelliteCompletedResult(output)
}

func (r *WorkflowSatelliteRunner) runCondition(ctx context.Context, req WorkflowTurnRequest) WorkflowTurnResult {
	checkText := workflowNodeFieldText(req.Node, WorkflowCheckFieldName)
	if strings.TrimSpace(checkText) != "" {
		return r.runConditionCheck(ctx, req, checkText)
	}
	if r.text == nil {
		return wfSatelliteFailedResult(req.Kind)
	}
	provider, model, effort := wfSatelliteTextChoice(req.Node)
	text, err := r.generateText(ctx, WorkflowTextRequest{
		Provider: provider, Model: model, Effort: effort,
		Prompt: WorkflowConditionPrompt(workflowNodeFieldText(req.Node, "rule"), req.Input),
	})
	if err != nil {
		return wfSatelliteSeamError(ctx, err)
	}
	branch, ok := WorkflowConditionAnswer(text)
	if !ok {
		return wfSatelliteFailedTextResult(wfSatConditionUnclearText)
	}
	return wfSatelliteConditionResult(req.Input, branch)
}

func (r *WorkflowSatelliteRunner) runConditionCheck(ctx context.Context, req WorkflowTurnRequest, checkText string) WorkflowTurnResult {
	check, ok := ParseWorkflowCheck(checkText)
	if !ok {
		return wfSatelliteFailedTextResult(wfSatCheckInvalidText)
	}
	answer, err := r.conditionAnswers(ctx, req)
	if err != nil {
		return wfSatelliteSeamError(ctx, err)
	}
	branch := "no"
	if WorkflowCheckPasses(check, answer) {
		branch = "yes"
	}
	return wfSatelliteConditionResult(req.Input, branch)
}

// conditionAnswers reads the step's answer record through the
// seam when wired, else derives it from the last JSON object in
// the step input (documented divergence in the file header).
func (r *WorkflowSatelliteRunner) conditionAnswers(ctx context.Context, req WorkflowTurnRequest) (map[string]any, error) {
	if r.answers != nil {
		return r.answers.WorkflowAnswers(ctx, req)
	}
	record := LastWorkflowJSONObject(req.Input)
	if record == nil {
		return map[string]any{}, nil
	}
	return record, nil
}

func wfSatelliteConditionResult(input, branch string) WorkflowTurnResult {
	branchCopy := branch
	return WorkflowTurnResult{
		Status: workflowTurnCompleted,
		Output: input,
		Branch: &branchCopy,
	}
}

func (r *WorkflowSatelliteRunner) runImage(ctx context.Context, req WorkflowTurnRequest) WorkflowTurnResult {
	fields := req.Node.Fields
	kind := WorkflowMediaKindOf(fields)
	// Bun's empty check counts graph-resolved pictures; this host
	// carries none yet, so the picture term is always false here.
	if strings.TrimSpace(workflowNodeFieldText(req.Node, "prompt")) == "" &&
		strings.TrimSpace(req.Input) == "" {
		return wfSatelliteFailedTextResult(wfSatMediaEmptyText)
	}
	if r.media == nil {
		return wfSatelliteFailedTextResult(wfSatNodeUnsupportedText)
	}
	model := WorkflowMediaModelOf(fields, nil)
	if model == nil {
		return wfSatelliteFailedTextResult(wfSatModelUnavailableText)
	}
	specs := WorkflowMediaSpecsOf(fields, kind, model)
	providerModel := model.ProviderModel
	if providerModel == "" {
		providerModel = model.ID
	}
	mediaReq := WorkflowMediaRequest{
		JobID:     req.StepID,
		Kind:      kind,
		Provider:  model.Provider,
		Model:     providerModel,
		CatalogID: model.ID,
		Account:   WorkflowMediaAccount(fields),
		Specs:     specs,
		Prompt:    WorkflowMediaStepPrompt(fields, kind, req.Input, specs, model.Provider),
		Voice:     WorkflowMediaVoice(fields, kind, model),
	}
	r.ensureSemaphores()
	semaphore := r.subscriptionMedia
	if WorkflowPaysWithCredits(model.Provider) {
		semaphore = r.creditMedia
	}
	select {
	case semaphore <- struct{}{}:
		defer func() { <-semaphore }()
	case <-ctx.Done():
		return WorkflowTurnResult{Status: workflowTurnInterrupted}
	}
	attachmentID, err := r.media.GenerateWorkflowMedia(ctx, mediaReq)
	if err != nil {
		return wfSatelliteSeamError(ctx, err)
	}
	if attachmentID == "" {
		return wfSatelliteFailedTextResult(wfSatMediaFailedText)
	}
	return wfSatelliteCompletedResult(attachmentID)
}

func (r *WorkflowSatelliteRunner) runOutput(ctx context.Context, req WorkflowTurnRequest) WorkflowTurnResult {
	target := workflowNodeFieldText(req.Node, "target")
	switch target {
	case "channel":
		return r.runOutputChannel(ctx, req)
	case "chat-channel":
		return r.runOutputChatChannel(ctx, req)
	case "github":
		return r.runOutputGitHub(ctx, req)
	case "discord", "telegram", "slack":
		return r.runOutputChatApp(ctx, req, target)
	case "file":
		// The engine settles file outputs unsupported before the
		// seam; keep the branch honest if one ever arrives.
		return wfSatelliteFailedTextResult(wfSatNodeUnsupportedText)
	default:
		// "notify" and unknown targets: Bun's default branch
		// notifies and settles done with the input.
		return wfSatelliteCompletedResult(req.Input)
	}
}

func (r *WorkflowSatelliteRunner) runOutputChannel(ctx context.Context, req WorkflowTurnRequest) WorkflowTurnResult {
	connectionID := workflowNodeFieldText(req.Node, "connectionId")
	placeID := workflowNodeFieldText(req.Node, "placeId")
	if connectionID == "" || placeID == "" {
		return wfSatelliteFailedTextResult(wfSatOutputPlaceMissingText)
	}
	if strings.TrimSpace(req.Input) == "" {
		return wfSatelliteCompletedResult("")
	}
	if r.outputs == nil {
		return wfSatelliteFailedTextResult(wfSatOutputConnectionOffText)
	}
	title := r.workflowTitle(req.WorkflowID)
	result, err := r.outputs.PostWorkflowOutput(ctx, WorkflowOutputRequest{
		Target: "channel", WorkflowID: req.WorkflowID, RunID: req.RunID,
		StepID: req.StepID, NodeID: req.NodeID,
		ConnectionID: connectionID, PlaceID: placeID,
		Text: WorkflowResultText(title, req.Input), Title: title,
	})
	if err != nil {
		return wfSatelliteSeamError(ctx, err)
	}
	if result.Outcome == WorkflowOutputPosted {
		return wfSatelliteCompletedResult(req.Input)
	}
	return wfSatelliteFailedTextResult(wfSatelliteOutputError(result.Outcome))
}

func (r *WorkflowSatelliteRunner) runOutputChatChannel(ctx context.Context, req WorkflowTurnRequest) WorkflowTurnResult {
	channelID := workflowNodeFieldText(req.Node, "channelId")
	if channelID == "" {
		return wfSatelliteFailedTextResult(wfSatOutputChannelMissingText)
	}
	if strings.TrimSpace(req.Input) == "" {
		return wfSatelliteCompletedResult("")
	}
	if r.outputs == nil {
		return wfSatelliteFailedTextResult(wfSatOutputChannelFailedText)
	}
	title := r.workflowTitle(req.WorkflowID)
	result, err := r.outputs.PostWorkflowOutput(ctx, WorkflowOutputRequest{
		Target: "chat-channel", WorkflowID: req.WorkflowID, RunID: req.RunID,
		StepID: req.StepID, NodeID: req.NodeID, ChannelID: channelID,
		Text:     req.Input,
		Title:    truncateUTF16(title, wfSatelliteAccountNameLimit),
		AuthorID: "workflow:" + req.WorkflowID,
	})
	if err != nil {
		return wfSatelliteSeamError(ctx, err)
	}
	switch result.Outcome {
	case WorkflowOutputPosted:
		return wfSatelliteCompletedResult(req.Input)
	case WorkflowOutputMissing:
		return wfSatelliteFailedTextResult(wfSatChannelNotFoundText)
	case WorkflowOutputArchived:
		return wfSatelliteFailedTextResult(wfSatChannelArchivedText)
	default:
		return wfSatelliteFailedTextResult(wfSatOutputChannelFailedText)
	}
}

func (r *WorkflowSatelliteRunner) runOutputGitHub(ctx context.Context, req WorkflowTurnRequest) WorkflowTurnResult {
	if r.outputs == nil {
		return wfSatelliteFailedTextResult(wfSatGitHubNotConnectedText)
	}
	result, err := r.outputs.PostWorkflowOutput(ctx, WorkflowOutputRequest{
		Target: "github", WorkflowID: req.WorkflowID, RunID: req.RunID,
		StepID: req.StepID, NodeID: req.NodeID,
		Repository: workflowNodeFieldText(req.Node, "repository"),
		Item:       workflowNodeFieldText(req.Node, "item"),
		Action:     workflowNodeFieldText(req.Node, "action"),
		Text:       req.Input,
	})
	if err != nil {
		return wfSatelliteSeamError(ctx, err)
	}
	if result.Outcome == WorkflowOutputPosted {
		output := result.Output
		if output == "" {
			output = req.Input
		}
		return wfSatelliteCompletedResult(output)
	}
	if result.Message != "" {
		return wfSatelliteFailedTextResult(result.Message)
	}
	return wfSatelliteFailedTextResult(wfSatGitHubNotConnectedText)
}

func (r *WorkflowSatelliteRunner) runOutputChatApp(ctx context.Context, req WorkflowTurnRequest, target string) WorkflowTurnResult {
	if r.outputs == nil {
		return wfSatelliteFailedTextResult(wfSatOutputNotRunningText)
	}
	result, err := r.outputs.PostWorkflowOutput(ctx, WorkflowOutputRequest{
		Target: target, WorkflowID: req.WorkflowID, RunID: req.RunID,
		StepID: req.StepID, NodeID: req.NodeID,
		ConnectionID: workflowNodeFieldText(req.Node, "connectionId"),
		PlaceID:      workflowNodeFieldText(req.Node, "placeId"),
		Action:       workflowNodeFieldText(req.Node, "action"),
		Emoji:        workflowNodeFieldText(req.Node, "emoji"),
		Text:         req.Input,
	})
	if err != nil {
		return wfSatelliteSeamError(ctx, err)
	}
	if result.Outcome == WorkflowOutputPosted {
		return wfSatelliteCompletedResult(req.Input)
	}
	if result.Message != "" {
		return wfSatelliteFailedTextResult(result.Message)
	}
	return wfSatelliteFailedTextResult(wfSatelliteOutputError(result.Outcome))
}

// wfSatelliteOutputError ports Bun outputError.
func wfSatelliteOutputError(outcome string) string {
	switch outcome {
	case WorkflowOutputNotRunning:
		return wfSatOutputNotRunningText
	case WorkflowOutputGone:
		return wfSatOutputConnectionOffText
	case WorkflowOutputRefused:
		return wfSatOutputRefusedText
	default:
		return wfSatOutputUncertainText
	}
}

func (r *WorkflowSatelliteRunner) workflowTitle(workflowID string) string {
	if r.titleOf == nil {
		return ""
	}
	return r.titleOf(workflowID)
}
