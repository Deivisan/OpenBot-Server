package teamapi

import (
	"context"
	"fmt"
)

// Output deliveries ledger: the claimable post record Bun keeps
// per output step (workflow_output_deliveries, migration 0046)
// and the WorkflowOutputPoster wrapper that drives it. Bun
// semantics mirrored (workflow-run-store.ts
// addOutput/output/claimOutput/endOutput and startPost/
// resumeOutput/sendOutput/sendChat in workflows.ts, at the fork
// pin):
//
//   - addOutput inserts a 'pending' row once per step
//     (INSERT OR IGNORE on the step_id primary key) before any
//     post is attempted; the row is the restart resume point.
//   - claimOutput moves pending -> sending and counts the
//     attempt; only one claim wins.
//   - endOutput settles pending/sending into sent (sent_at set),
//     failed or uncertain, keeping the failure reason.
//   - Resume on a later post attempt: sent posts nothing and
//     settles done; failed settles failed with the Bun
//     outputError text for its reason; uncertain settles failed
//     uncertain; a leftover sending (a claim from before a
//     restart) ends uncertain with reason "restart" and settles
//     failed uncertain; pending claims and posts fresh.
//
// Ledgered targets are the ones Bun ledgers: channel and the
// chat apps (discord/telegram/slack, whose sendChat records the
// plan text — or the emoji for a react — before posting).
// chat-channel posts carry no ledger row in Bun (the channel
// post is idempotent on the step id instead) and github runs its
// separate action ledger; both pass through the wrapper
// untouched, as do notify/unknown targets (the runner never
// dispatches those to a poster).
//
// Schema: the Go-created table carries Bun's columns verbatim
// (step_id primary key into workflow_steps, connection_id,
// place_id, text, the status check, reason, attempts, sent_at,
// created_at, updated_at) plus three nullable satellite columns
// (workflow_id, run_id, target) recording what the ledger row
// belongs to without a join. On a Bun-written database the table
// already exists without them, so EnsureOutputsSchema adds them
// with ALTER TABLE ADD COLUMN — purely additive, and Bun's own
// inserts/selects (explicit column lists, named reads) are
// unaffected. Reads coalesce the satellite columns with the step
// row, so Bun-written rows answer workflow/run too; their target
// honestly reads "" (Bun never recorded it). Two documented
// divergences on Go-created databases only: no
// REFERENCES projection_messaging_connections foreign key (the
// poster seam owns the connection check, and the hermetic store
// test needs no connections table), and the extra columns above.
// A Bun-created table keeps its foreign key; a Go-created one
// accepts Bun's inserts unchanged.
//
// Coordinator wiring (exact lines, daemon.go's
// WorkflowSatelliteDeps literal): add
// `Answers: teamapi.NewWorkflowStoreAnswerSource(workflowStore),`
// (see wf_answers_store.go) and
// `Outputs: teamapi.NewWorkflowStoreOutputPoster(teamapi.WorkflowStoreOutputPosterDeps{Store: workflowStore}),`
// — with no Next poster yet the wrapper preserves the runner's
// honest missing-producer outcomes and records nothing; when the
// messaging poster lands, its variable fills Next and the same
// line carries the ledger. No coordinator schema lines are
// needed: every ledger method runs EnsureOutputsSchema first
// (the runs-store pattern).
//
// Seam enrichment still owed by the coordinator (listed, not
// wired here because those files are shared): the discord/
// telegram/slack plans are built from the run payload and source
// (Bun discordTriggerMessage(run.payload) and friends), which
// neither WorkflowTurnRequest nor WorkflowOutputRequest carries
// today. Optional exact lines for that lane: add `Payload *string`
// to WorkflowTurnRequest (workflows_runs.go) and fill it in
// launchRunnerLocked from the run it already receives
// (`Payload: runPayloadOf(run),` with a nil-safe helper beside
// it), add `Payload string` to WorkflowOutputRequest
// (wf_satellites.go) and fill it at the five output call sites,
// then the wrapper's ledger text for chat apps becomes the plan
// text the inner poster built instead of req.Text. Until then
// the channel ledger text is exact (req.Text is already the
// resultText body) and a react's ledger text is the emoji, as in
// Bun; other chat-app plan texts stay approximated by req.Text
// — the inner poster still receives the original request
// verbatim, so only the ledger copy diverges. There is also no
// restart sweep in this host: a sending row is ended
// uncertain/"restart" only when its step is posted again (the
// wrapper's resume path), never by a background pass.

var _ WorkflowOutputPoster = (*WorkflowStoreOutputPoster)(nil)

// Workflow output delivery statuses (Bun OUTPUT_STATUSES). These
// are ledger states, distinct from the poster outcome values in
// wf_satellites.go.
const (
	WorkflowOutputDeliveryPending   = "pending"
	WorkflowOutputDeliverySending   = "sending"
	WorkflowOutputDeliverySent      = "sent"
	WorkflowOutputDeliveryFailed    = "failed"
	WorkflowOutputDeliveryUncertain = "uncertain"
)

// WorkflowOutputDelivery is one stored output delivery row: the
// claimable record of one output step's post to one place.
type WorkflowOutputDelivery struct {
	StepID       string  `json:"stepId"`
	WorkflowID   string  `json:"workflowId"`
	RunID        *string `json:"runId"`
	Target       string  `json:"target,omitempty"`
	ConnectionID string  `json:"connectionId"`
	PlaceID      string  `json:"placeId"`
	Text         string  `json:"text"`
	Status       string  `json:"status"`
	Reason       *string `json:"reason"`
	Attempts     int64   `json:"attempts"`
	SentAt       *string `json:"sentAt"`
	CreatedAt    string  `json:"createdAt"`
	UpdatedAt    string  `json:"updatedAt"`
}

// NewWorkflowOutputDelivery is the addOutput input (Bun
// Pick<WorkflowOutputDelivery, "stepId" | "connectionId" |
// "placeId" | "text"> plus the satellite columns). WorkflowID and
// RunID are derived from the step row when left empty; Target
// stays "" for rows that do not know it (Bun-written rows).
type NewWorkflowOutputDelivery struct {
	StepID       string
	WorkflowID   string
	RunID        *string
	Target       string
	ConnectionID string
	PlaceID      string
	Text         string
}

// workflowOutputDeliveriesTableDDL is Bun's migration-0046 table
// plus the nullable satellite columns (see the file header).
const workflowOutputDeliveriesTableDDL = `CREATE TABLE IF NOT EXISTS workflow_output_deliveries (
	step_id TEXT PRIMARY KEY REFERENCES workflow_steps(step_id) ON DELETE CASCADE,
	workflow_id TEXT,
	run_id TEXT,
	target TEXT,
	connection_id TEXT NOT NULL,
	place_id TEXT NOT NULL,
	text TEXT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('pending', 'sending', 'sent', 'failed', 'uncertain')),
	reason TEXT,
	attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0),
	sent_at TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
)`

const workflowOutputDeliveriesIndexDDL = `CREATE INDEX IF NOT EXISTS workflow_output_deliveries_workflow
	ON workflow_output_deliveries(workflow_id, created_at DESC, step_id)`

// EnsureOutputsSchema creates the output deliveries table when
// missing (the runs tables first: the ledger references steps)
// and adds the satellite columns to a Bun-created table that
// lacks them. Like EnsureRunsSchema it is cheap when present and
// runs at the start of every ledger method. The ALTER statements
// use only the internal column constants below — never caller
// input.
func (s *WorkflowStore) EnsureOutputsSchema(ctx context.Context) error {
	if err := s.EnsureRunsSchema(ctx); err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx, workflowOutputDeliveriesTableDDL); err != nil {
		return fmt.Errorf("workflows: ensure outputs schema: %w", err)
	}
	rows, err := s.db.Query(ctx, "PRAGMA table_info(workflow_output_deliveries)")
	if err != nil {
		return fmt.Errorf("workflows: ensure outputs schema: %w", err)
	}
	present := make(map[string]bool, len(rows))
	for _, row := range rows {
		present[rowString(row, "name")] = true
	}
	for _, column := range []struct{ name, ddl string }{
		{"workflow_id", "workflow_id TEXT"},
		{"run_id", "run_id TEXT"},
		{"target", "target TEXT"},
	} {
		if present[column.name] {
			continue
		}
		if _, err := s.db.Exec(ctx, "ALTER TABLE workflow_output_deliveries ADD COLUMN "+column.ddl); err != nil {
			return fmt.Errorf("workflows: ensure outputs schema: %w", err)
		}
	}
	if _, err := s.db.Exec(ctx, workflowOutputDeliveriesIndexDDL); err != nil {
		return fmt.Errorf("workflows: ensure outputs schema: %w", err)
	}
	return nil
}

const workflowOutputSelect = `
	SELECT o.step_id,
		COALESCE(o.workflow_id, s.workflow_id) AS workflow_id,
		COALESCE(o.run_id, s.run_id) AS run_id,
		o.target, o.connection_id, o.place_id, o.text, o.status, o.reason,
		o.attempts, o.sent_at, o.created_at, o.updated_at
	FROM workflow_output_deliveries AS o
	LEFT JOIN workflow_steps AS s ON s.step_id = o.step_id`

func workflowOutputDeliveryFromRow(row map[string]any) WorkflowOutputDelivery {
	return WorkflowOutputDelivery{
		StepID:       rowString(row, "step_id"),
		WorkflowID:   rowString(row, "workflow_id"),
		RunID:        rowStringPtr(row, "run_id"),
		Target:       rowString(row, "target"),
		ConnectionID: rowString(row, "connection_id"),
		PlaceID:      rowString(row, "place_id"),
		Text:         rowString(row, "text"),
		Status:       rowString(row, "status"),
		Reason:       rowStringPtr(row, "reason"),
		Attempts:     rowInt(row, "attempts"),
		SentAt:       rowStringPtr(row, "sent_at"),
		CreatedAt:    rowString(row, "created_at"),
		UpdatedAt:    rowString(row, "updated_at"),
	}
}

// AddWorkflowOutput records one output delivery pending (Bun
// addOutput): the first row for a step wins and later inserts
// are ignored, answering the stored row either way. An unknown
// step answers ErrWorkflowStepNotFound (the step row is the
// ledger's foreign key and the workflow/run derivation source).
func (s *WorkflowStore) AddWorkflowOutput(ctx context.Context, input NewWorkflowOutputDelivery) (WorkflowOutputDelivery, error) {
	if err := s.EnsureOutputsSchema(ctx); err != nil {
		return WorkflowOutputDelivery{}, err
	}
	if input.StepID == "" {
		return WorkflowOutputDelivery{}, errInvalid("workflow output delivery stepId is required")
	}
	step, found, err := s.StepByID(ctx, input.StepID)
	if err != nil {
		return WorkflowOutputDelivery{}, fmt.Errorf("workflows: add output delivery: %w", err)
	}
	if !found {
		return WorkflowOutputDelivery{}, ErrWorkflowStepNotFound
	}
	workflowID := input.WorkflowID
	if workflowID == "" {
		workflowID = step.WorkflowID
	}
	runID := input.RunID
	if runID == nil {
		runID = step.RunID
	}
	now := nowRFC3339Millis()
	if _, err := s.db.Exec(ctx,
		`INSERT OR IGNORE INTO workflow_output_deliveries
		 (step_id, workflow_id, run_id, target, connection_id, place_id, text, status, attempts, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', 0, ?, ?)`,
		input.StepID, workflowID, stringPtrOrNil(runID), input.Target,
		input.ConnectionID, input.PlaceID, input.Text, now, now); err != nil {
		return WorkflowOutputDelivery{}, fmt.Errorf("workflows: add output delivery: %w", err)
	}
	delivery, found, err := s.WorkflowOutputByStep(ctx, input.StepID)
	if err != nil {
		return WorkflowOutputDelivery{}, err
	}
	if !found {
		return WorkflowOutputDelivery{}, fmt.Errorf("workflows: output delivery for step %s disappeared", input.StepID)
	}
	return *delivery, nil
}

// WorkflowOutputByStep reads one delivery by step id (Bun
// output), or (nil, false, nil) when the step has none.
func (s *WorkflowStore) WorkflowOutputByStep(ctx context.Context, stepID string) (*WorkflowOutputDelivery, bool, error) {
	if err := s.EnsureOutputsSchema(ctx); err != nil {
		return nil, false, err
	}
	rows, err := s.db.Query(ctx, workflowOutputSelect+" WHERE o.step_id = ?", stepID)
	if err != nil {
		return nil, false, fmt.Errorf("workflows: read output delivery: %w", err)
	}
	if len(rows) == 0 {
		return nil, false, nil
	}
	delivery := workflowOutputDeliveryFromRow(rows[0])
	return &delivery, true, nil
}

// workflowOutputListDefaultLimit and the cap bound one list read.
const (
	workflowOutputListDefaultLimit = 50
	workflowOutputListMaxLimit     = 500
)

// ListWorkflowOutputs returns one workflow's deliveries newest
// first. An unknown workflow answers an empty (non-nil) list.
func (s *WorkflowStore) ListWorkflowOutputs(ctx context.Context, workflowID string, limit int) ([]WorkflowOutputDelivery, error) {
	if err := s.EnsureOutputsSchema(ctx); err != nil {
		return nil, err
	}
	if limit < 1 {
		limit = workflowOutputListDefaultLimit
	}
	if limit > workflowOutputListMaxLimit {
		limit = workflowOutputListMaxLimit
	}
	rows, err := s.db.Query(ctx,
		workflowOutputSelect+` WHERE COALESCE(o.workflow_id, s.workflow_id) = ?
		 ORDER BY o.created_at DESC, o.step_id DESC LIMIT ?`,
		workflowID, limit)
	if err != nil {
		return nil, fmt.Errorf("workflows: list output deliveries: %w", err)
	}
	out := make([]WorkflowOutputDelivery, 0, len(rows))
	for _, row := range rows {
		out = append(out, workflowOutputDeliveryFromRow(row))
	}
	return out, nil
}

// ClaimWorkflowOutput claims a pending delivery for posting
// (Bun claimOutput): pending -> sending with the attempt count
// bumped. It reports whether this call won the claim.
func (s *WorkflowStore) ClaimWorkflowOutput(ctx context.Context, stepID string) (bool, error) {
	if err := s.EnsureOutputsSchema(ctx); err != nil {
		return false, err
	}
	result, err := s.db.Exec(ctx,
		`UPDATE workflow_output_deliveries
		 SET status = 'sending', attempts = attempts + 1, updated_at = ?
		 WHERE step_id = ? AND status = 'pending'`,
		nowRFC3339Millis(), stepID)
	if err != nil {
		return false, fmt.Errorf("workflows: claim output delivery: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("workflows: claim output delivery: %w", err)
	}
	return changed > 0, nil
}

// EndWorkflowOutput settles a pending/sending delivery as sent,
// failed or uncertain (Bun endOutput): sent_at is set exactly
// for sent. It reports whether a row changed; any other status
// (a poster outcome like "posted" included) is refused.
func (s *WorkflowStore) EndWorkflowOutput(ctx context.Context, stepID, status string, reason *string) (bool, error) {
	switch status {
	case WorkflowOutputDeliverySent, WorkflowOutputDeliveryFailed, WorkflowOutputDeliveryUncertain:
	default:
		return false, errInvalid("workflow output delivery end status must be sent, failed or uncertain")
	}
	if err := s.EnsureOutputsSchema(ctx); err != nil {
		return false, err
	}
	now := nowRFC3339Millis()
	var sentAt any
	if status == WorkflowOutputDeliverySent {
		sentAt = now
	}
	result, err := s.db.Exec(ctx,
		`UPDATE workflow_output_deliveries
		 SET status = ?, reason = ?, sent_at = ?, updated_at = ?
		 WHERE step_id = ? AND status IN ('pending', 'sending')`,
		status, stringPtrOrNil(reason), sentAt, now, stepID)
	if err != nil {
		return false, fmt.Errorf("workflows: end output delivery: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("workflows: end output delivery: %w", err)
	}
	return changed > 0, nil
}

// --- poster wrapper --------------------------------------------------------

// WorkflowStoreOutputPosterDeps is the attach surface for
// NewWorkflowStoreOutputPoster. Next is the inner poster (nil
// keeps the runner's honest missing-producer outcomes and
// records nothing); Logf receives ledger end failures, which
// never mask an outcome the poster already decided.
type WorkflowStoreOutputPosterDeps struct {
	Store *WorkflowStore
	Next  WorkflowOutputPoster
	Logf  func(format string, args ...any)
}

// WorkflowStoreOutputPoster is the WorkflowOutputPoster that
// records a claimable delivery before delegating the post and
// ends it from the poster's outcome (Bun startPost). It is
// immutable after construction and spawns no goroutines; the
// store serializes the ledger writes.
type WorkflowStoreOutputPoster struct {
	store *WorkflowStore
	next  WorkflowOutputPoster
	logf  func(format string, args ...any)
}

// NewWorkflowStoreOutputPoster builds the ledgering poster over
// its deps.
func NewWorkflowStoreOutputPoster(deps WorkflowStoreOutputPosterDeps) *WorkflowStoreOutputPoster {
	return &WorkflowStoreOutputPoster{store: deps.Store, next: deps.Next, logf: deps.Logf}
}

func (p *WorkflowStoreOutputPoster) log(format string, args ...any) {
	if p != nil && p.logf != nil {
		p.logf(format, args...)
	}
}

// wfStoreOutputLedgered reports whether Bun records a delivery
// row for the target (channel and the chat apps; chat-channel
// and github do not ledger here).
func wfStoreOutputLedgered(target string) bool {
	switch target {
	case "channel", "discord", "telegram", "slack":
		return true
	}
	return false
}

// wfStoreOutputNoPosterOutcome is the outcome a ledgered target
// settles with when no inner poster exists, chosen so the
// runner's outcome mapping reproduces its nil-poster texts
// (channel: connection off; chat apps: not running).
func wfStoreOutputNoPosterOutcome(target string) string {
	switch target {
	case "channel":
		return WorkflowOutputGone
	case "discord", "telegram", "slack":
		return WorkflowOutputNotRunning
	default:
		return WorkflowOutputFailed
	}
}

// wfStoreOutputEndFor maps a poster outcome onto the ledger end
// (Bun startPost: posted -> sent; the uncertain outcome ->
// uncertain with itself as reason; any other failure -> failed
// with the failure as reason). A zero outcome from a poster reads
// as a reason-less failure.
func wfStoreOutputEndFor(outcome string) (string, *string) {
	switch outcome {
	case WorkflowOutputPosted:
		return WorkflowOutputDeliverySent, nil
	case WorkflowOutputUncertain:
		return WorkflowOutputDeliveryUncertain, workflowStrPtr(WorkflowOutputUncertain)
	case "":
		return WorkflowOutputDeliveryFailed, nil
	default:
		return WorkflowOutputDeliveryFailed, workflowStrPtr(outcome)
	}
}

// PostWorkflowOutput implements WorkflowOutputPoster: ledgered
// targets record/claim/end around the inner post exactly as Bun
// startPost/resumeOutput do; every other target delegates
// untouched. Pre-checks (missing place/channel, blank input)
// stay the runner's, as in Bun's caller.
func (p *WorkflowStoreOutputPoster) PostWorkflowOutput(ctx context.Context, req WorkflowOutputRequest) (WorkflowOutputResult, error) {
	if p == nil {
		return WorkflowOutputResult{Outcome: WorkflowOutputFailed}, nil
	}
	if !wfStoreOutputLedgered(req.Target) {
		return p.delegate(ctx, req)
	}
	if p.next == nil {
		return WorkflowOutputResult{Outcome: wfStoreOutputNoPosterOutcome(req.Target)}, nil
	}
	if p.store == nil || req.StepID == "" || req.ConnectionID == "" || req.PlaceID == "" {
		return p.next.PostWorkflowOutput(ctx, req)
	}
	ledgerText := req.Text
	if req.Action == "react" && req.Emoji != "" {
		ledgerText = req.Emoji
	}
	delivery, err := p.store.AddWorkflowOutput(ctx, NewWorkflowOutputDelivery{
		StepID: req.StepID, WorkflowID: req.WorkflowID, RunID: req.RunID,
		Target: req.Target, ConnectionID: req.ConnectionID, PlaceID: req.PlaceID,
		Text: ledgerText,
	})
	if err != nil {
		return WorkflowOutputResult{}, fmt.Errorf("workflow output ledger: %w", err)
	}
	if delivery.Status != WorkflowOutputDeliveryPending {
		// A row from an earlier attempt: resume it (Bun
		// resumeOutput) instead of posting again.
		return p.resumeResult(ctx, delivery)
	}
	claimed, err := p.store.ClaimWorkflowOutput(ctx, req.StepID)
	if err != nil {
		return WorkflowOutputResult{}, fmt.Errorf("workflow output ledger: %w", err)
	}
	if !claimed {
		// Another attempt claimed or ended the row meanwhile.
		// A row still sending is in flight elsewhere: leave it
		// sending for the coordinator's sweep (this host has no
		// sweep yet — see the file header) and settle this
		// attempt uncertain rather than posting a duplicate.
		current, found, readErr := p.store.WorkflowOutputByStep(ctx, req.StepID)
		if readErr != nil {
			return WorkflowOutputResult{}, fmt.Errorf("workflow output ledger: %w", readErr)
		}
		if !found || current.Status == WorkflowOutputDeliverySending {
			return WorkflowOutputResult{Outcome: WorkflowOutputUncertain}, nil
		}
		return p.resumeResult(ctx, *current)
	}
	result, err := p.next.PostWorkflowOutput(ctx, req)
	if err != nil {
		// Bun onExit: an interrupted/defective post ends the
		// delivery uncertain; the runner maps the error itself.
		if _, endErr := p.store.EndWorkflowOutput(ctx, req.StepID, WorkflowOutputDeliveryUncertain, workflowStrPtr("interrupted")); endErr != nil {
			p.log("workflows: end interrupted output step=%s: %v", req.StepID, endErr)
		}
		return WorkflowOutputResult{}, err
	}
	status, reason := wfStoreOutputEndFor(result.Outcome)
	if _, endErr := p.store.EndWorkflowOutput(ctx, req.StepID, status, reason); endErr != nil {
		p.log("workflows: end output step=%s: %v", req.StepID, endErr)
	}
	return result, nil
}

// resumeResult answers a post attempt from a pre-existing
// delivery row (Bun resumeOutput). A leftover sending row is
// ended uncertain/"restart" here, because this attempt is the
// first to touch it after the restart that orphaned the claim.
func (p *WorkflowStoreOutputPoster) resumeResult(ctx context.Context, delivery WorkflowOutputDelivery) (WorkflowOutputResult, error) {
	switch delivery.Status {
	case WorkflowOutputDeliverySent:
		return WorkflowOutputResult{Outcome: WorkflowOutputPosted}, nil
	case WorkflowOutputDeliveryFailed:
		reason := ""
		if delivery.Reason != nil {
			reason = *delivery.Reason
		}
		switch reason {
		case WorkflowOutputNotRunning, WorkflowOutputGone, WorkflowOutputRefused:
			return WorkflowOutputResult{Outcome: reason}, nil
		default:
			// Bun outputError covers only its failure enum;
			// any other stored reason (including a reason-less
			// failure) collapses to the uncertain text through
			// the runner's default mapping.
			return WorkflowOutputResult{Outcome: WorkflowOutputUncertain}, nil
		}
	case WorkflowOutputDeliverySending:
		if _, err := p.store.EndWorkflowOutput(ctx, delivery.StepID, WorkflowOutputDeliveryUncertain, workflowStrPtr("restart")); err != nil {
			p.log("workflows: end restarted output step=%s: %v", delivery.StepID, err)
		}
		return WorkflowOutputResult{Outcome: WorkflowOutputUncertain}, nil
	case WorkflowOutputDeliveryUncertain:
		return WorkflowOutputResult{Outcome: WorkflowOutputUncertain}, nil
	default:
		return WorkflowOutputResult{Outcome: WorkflowOutputUncertain}, nil
	}
}

// delegate passes a request to the inner poster untouched (or
// answers the generic failed outcome when there is none, which
// the runner maps per target exactly like its nil-poster
// branches).
func (p *WorkflowStoreOutputPoster) delegate(ctx context.Context, req WorkflowOutputRequest) (WorkflowOutputResult, error) {
	if p.next != nil {
		return p.next.PostWorkflowOutput(ctx, req)
	}
	return WorkflowOutputResult{Outcome: WorkflowOutputFailed}, nil
}
