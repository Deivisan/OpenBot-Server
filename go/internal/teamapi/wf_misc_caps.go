package teamapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"regexp"
)

// Workflow satellite capabilities (inventory §6 workflows, L5): the
// eight modules route-workflows.ts serves behind their own
// capability gates in Bun — workflows-github-v1,
// workflows-chats-v1, workflows-channels-v1, workflows-answers-v1,
// workflows-agent-files-v1, workflows-portable-v1,
// workflows-step-settings-v1 and workflow-presence-v1 — plus the
// presence relay in wf_misc_presence.go. Contracts at the fork pin
// (team-protocol/workflows-{github,portable,step-settings}-v1.ts,
// workflow-presence-v1.ts, and the four one-line marker modules).
//
// Producer audit (Bun #servedCapabilities in team-api-server.ts
// gates github on workflows.github, portable on workflows.files,
// chats on workflows+routineResults, and the rest on workflows
// alone):
//
//   - workflows-step-settings-v1: SERVED + ANNOUNCED. The producer
//     is the persisted step row: Bun's Workflows.stepSettings reads
//     settings_json/sources_json (migration 0066) off the run
//     store. The Go schema carries both columns but the step
//     select never read them and the engine never writes them yet
//     (workflows_runs.go documents the writer as this satellite),
//     so the route answers the stored values verbatim — nulls
//     until the engine writer lands — validated against the wire
//     codec. Visibility mirrors Bun's route: unknown or hidden
//     step/workflow answers the step 404.
//   - workflows-portable-v1: seam only, NOT announced. No portable
//     exporter exists in this host (Bun's WorkflowFileExporter
//     over encodeWorkflowFile + agents/channels/attachments is not
//     ported). WithWorkflowMisc declares the route (honest 400)
//     and serves it only when a WorkflowPortableExporter is
//     wired; only then does the capability announce.
//   - workflows-github-v1: seam only, NOT announced. The Go host
//     has GitHub connector pieces (connectors.GitHubService
//     status/repositories) but no workflow directory (labels/
//     people), no delivery history ledger (0049) and no
//     recent-events producer behind run-last-event. The four
//     routes declare honest 400 until a WorkflowGitHubDirectory
//     adapter over real producers is wired; only then does the
//     capability announce.
//   - workflow-presence-v1: no HTTP routes (WebRTC spot controls).
//     The relay hub is ported in wf_misc_presence.go; the def is
//     registered unannounced until the bridge feeds it control
//     frames — announcing now would claim a transport this host
//     does not relay yet.
//   - workflows-chats-v1: marker, NOT announced. The client lists
//     telegram/slack workflow chats from the routine-results
//     places options, which have no producer in this host yet
//     (Bun gates it on admin.routineResults). Announce when the
//     routine-results routes land.
//   - workflows-channels-v1 / workflows-answers-v1 /
//     workflows-agent-files-v1: markers, ANNOUNCED with the
//     workflows attach (Bun's gate is workflows alone). Their
//     data rides surfaces this host already serves: channel
//     lists (WithChannels), step outputs/answer fields and agent
//     step files on the workflows run routes. Route-less defs,
//     the browser_empty.go marker precedent.

// Workflow satellite capability names (the eight satellite modules
// above; WorkflowsCapability/pause/folders live in workflows.go
// and workflow_folders.go).
const (
	WorkflowsGitHubCapability       = "workflows-github-v1"
	WorkflowsChatsCapability        = "workflows-chats-v1"
	WorkflowsChannelsCapability     = "workflows-channels-v1"
	WorkflowsAnswersCapability      = "workflows-answers-v1"
	WorkflowsAgentFilesCapability   = "workflows-agent-files-v1"
	WorkflowsPortableCapability     = "workflows-portable-v1"
	WorkflowsStepSettingsCapability = "workflows-step-settings-v1"
	WorkflowPresenceCapability      = "workflow-presence-v1"
)

// Workflow satellite route paths (WORKFLOWS_STEP_SETTINGS_ROUTES,
// WORKFLOWS_PORTABLE_ROUTES, WORKFLOWS_GITHUB_ROUTES).
const (
	WorkflowStepSettingsRoute   = "/v1/workflows/step-settings"
	WorkflowPortableExportRoute = "/v1/workflows/export"
	WorkflowGitHubCatalogRoute  = "/v1/workflows/github/catalog"
	WorkflowGitHubOptionsRoute  = "/v1/workflows/github/options"
	WorkflowGitHubHistoryRoute  = "/v1/workflows/github/history"
	WorkflowGitHubRunLastRoute  = "/v1/workflows/github/run-last-event"
)

// Wire bounds from the satellite codecs (INPUT_LIMITS at the pin).
const (
	wfMiscStepSettingsMaxEntries = 32
	wfMiscStepSettingsNameMax    = 64
	wfMiscStepSettingsValueMax   = 20_000
	wfMiscStepSourcesMax         = 400 // WORKFLOWS_STEP_SOURCE_MAX
	wfMiscSourceTypeMax          = 32
	wfMiscPortableNameMax        = 255
	wfMiscPortableAssetsMax      = 200 // INPUT_LIMITS.workflowNodes
	wfMiscPortableTextMax        = 2 * 1024 * 1024
	wfMiscGitHubReposMax         = 1_000
	wfMiscGitHubDeliveriesMax    = 2_000
	wfMiscGitHubRunsMax          = 500
	wfMiscGitHubOptionsMax       = 500
	wfMiscGitHubRepoMax          = 140
	wfMiscGitHubTitleMax         = 1_024
	wfMiscGitHubLabelMax         = 100
	wfMiscGitHubPersonMax        = 39
	wfMiscGitHubTimestampMax     = 64
	wfMiscStepTextMax            = 32_000 // run-detail clip (Bun memberStep)
)

// WorkflowPortableAsset is one exported file reference
// ({key, fileId, node, step}).
type WorkflowPortableAsset struct {
	Key    string `json:"key"`
	FileID string `json:"fileId"`
	Node   string `json:"node"`
	Step   string `json:"step"`
}

// WorkflowPortableSecretField names one secret-bearing field
// ({node, step, field}).
type WorkflowPortableSecretField struct {
	Node  string `json:"node"`
	Step  string `json:"step"`
	Field string `json:"field"`
}

// WorkflowPortableProblem is the export problem variant: kind
// secret carries Fields, asset-missing/asset-too-large carry
// Node+Step, too-large carries only the kind.
type WorkflowPortableProblem struct {
	Kind   string                        `json:"kind"`
	Fields []WorkflowPortableSecretField `json:"fields,omitempty"`
	Node   string                        `json:"node,omitempty"`
	Step   string                        `json:"step,omitempty"`
}

// WorkflowPortableExport is the /v1/workflows/export answer.
type WorkflowPortableExport struct {
	Text    *string                  `json:"text"`
	Assets  []WorkflowPortableAsset  `json:"assets"`
	Problem *WorkflowPortableProblem `json:"problem"`
}

// WorkflowPortableExporter is the portable-export producer seam
// (Bun WorkflowFileExporter.source). Implementations answer from
// the workflow detail; the handler re-validates the result
// against the portable codec before it goes on the wire.
type WorkflowPortableExporter interface {
	ExportWorkflow(ctx context.Context, detail *WorkflowDetail) (WorkflowPortableExport, error)
}

// WorkflowGitHubRepository is one catalog entry.
type WorkflowGitHubRepository struct {
	FullName string `json:"fullName"`
	Private  bool   `json:"private"`
	CanWrite bool   `json:"canWrite"`
	Events   bool   `json:"events"`
}

// WorkflowGitHubCatalog is the catalog answer ({connected,
// repositories}).
type WorkflowGitHubCatalog struct {
	Connected    bool                       `json:"connected"`
	Repositories []WorkflowGitHubRepository `json:"repositories"`
}

// WorkflowGitHubLabel is one options label ({name, color}); Color
// is six hex digits.
type WorkflowGitHubLabel struct {
	Name  string `json:"name"`
	Color string `json:"color"`
}

// WorkflowGitHubOptions is the options answer ({labels, people}).
type WorkflowGitHubOptions struct {
	Labels []WorkflowGitHubLabel `json:"labels"`
	People []string              `json:"people"`
}

// WorkflowGitHubItem is one issue/PR reference ({repository,
// number, pullRequest, title}).
type WorkflowGitHubItem struct {
	Repository  string `json:"repository"`
	Number      int64  `json:"number"`
	PullRequest bool   `json:"pullRequest"`
	Title       string `json:"title"`
}

// WorkflowGitHubDelivery is one history delivery.
type WorkflowGitHubDelivery struct {
	ID         string              `json:"id"`
	NodeID     string              `json:"nodeId"`
	Event      string              `json:"event"`
	Item       *WorkflowGitHubItem `json:"item"`
	ReceivedAt string              `json:"receivedAt"`
	Outcome    string              `json:"outcome"`
	Reason     *string             `json:"reason"`
	RunID      *string             `json:"runId"`
}

// WorkflowGitHubRunRef is one history run ({runId, item}).
type WorkflowGitHubRunRef struct {
	RunID string             `json:"runId"`
	Item  WorkflowGitHubItem `json:"item"`
}

// WorkflowGitHubHistory is the history answer ({deliveries,
// runs}).
type WorkflowGitHubHistory struct {
	Deliveries []WorkflowGitHubDelivery `json:"deliveries"`
	Runs       []WorkflowGitHubRunRef   `json:"runs"`
}

// WorkflowGitHubDirectory is the GitHub workflow producer seam
// (Bun WorkflowGitHubDirectory + Workflows.githubHistory/
// githubLastEvent). Catalog/Options are admin routes;
// RunLastEvent starts a real run and answers its detail, shaped
// like the run route (member clip). Implementations must honor
// ctx; a seam error is answered host_error, never a fabricated
// catalog.
type WorkflowGitHubDirectory interface {
	Catalog(ctx context.Context) (WorkflowGitHubCatalog, error)
	Options(ctx context.Context, repository string) (WorkflowGitHubOptions, error)
	History(ctx context.Context, workflowID string) (WorkflowGitHubHistory, error)
	RunLastEvent(ctx context.Context, workflowID, nodeID, requestID string) (WorkflowRunDetail, error)
}

// WorkflowMiscDeps is the attach surface for WithWorkflowMisc.
// Portable/GitHub stay nil until their producers exist; the
// routes then declare without handlers (honest 400) and those
// capabilities stay unannounced.
type WorkflowMiscDeps struct {
	Store    *WorkflowStore
	Portable WorkflowPortableExporter
	GitHub   WorkflowGitHubDirectory
}

// WithWorkflowMisc attaches the workflow satellite surface:
// step-settings (always over the store), portable export and the
// four GitHub routes (handlers only when their seams are wired,
// honest 400 otherwise), and the marker defs. It announces
// step-settings plus the channels/answers/agent-files markers
// now; portable/github announce only with their seam wired;
// chats/presence stay unannounced (see the file header). Call it
// once at startup, after WithWorkflows, with the live store.
func (r *Router) WithWorkflowMisc(deps WorkflowMiscDeps) []string {
	if deps.Store == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == WorkflowsStepSettingsCapability {
			return wfMiscAnnouncedNames(r.defs)
		}
	}
	r.routes = append(r.routes,
		Route{Method: "POST", Pattern: WorkflowStepSettingsRoute, Capability: WorkflowsStepSettingsCapability, Handler: workflowStepSettingsRoute(deps)},
		Route{Method: "POST", Pattern: WorkflowPortableExportRoute, Capability: WorkflowsPortableCapability, Handler: wfMiscPortableHandler(deps)},
		Route{Method: "POST", Pattern: WorkflowGitHubCatalogRoute, Capability: WorkflowsGitHubCapability, Admin: true, Handler: wfMiscGitHubCatalogHandler(deps)},
		Route{Method: "POST", Pattern: WorkflowGitHubOptionsRoute, Capability: WorkflowsGitHubCapability, Admin: true, Handler: wfMiscGitHubOptionsHandler(deps)},
		Route{Method: "POST", Pattern: WorkflowGitHubHistoryRoute, Capability: WorkflowsGitHubCapability, Handler: wfMiscGitHubHistoryHandler(deps)},
		Route{Method: "POST", Pattern: WorkflowGitHubRunLastRoute, Capability: WorkflowsGitHubCapability, Handler: wfMiscGitHubRunLastHandler(deps)},
	)
	r.defs = append(r.defs,
		CapabilityDef{Name: WorkflowsStepSettingsCapability, Routes: []RouteRef{{Method: "POST", Path: WorkflowStepSettingsRoute}}, Announced: true},
		CapabilityDef{Name: WorkflowsPortableCapability, Routes: []RouteRef{{Method: "POST", Path: WorkflowPortableExportRoute}}, Announced: deps.Portable != nil},
		CapabilityDef{Name: WorkflowsGitHubCapability, Routes: []RouteRef{
			{Method: "POST", Path: WorkflowGitHubCatalogRoute},
			{Method: "POST", Path: WorkflowGitHubOptionsRoute},
			{Method: "POST", Path: WorkflowGitHubHistoryRoute},
			{Method: "POST", Path: WorkflowGitHubRunLastRoute},
		}, Announced: deps.GitHub != nil},
		CapabilityDef{Name: WorkflowsChannelsCapability, Announced: true},
		CapabilityDef{Name: WorkflowsAnswersCapability, Announced: true},
		CapabilityDef{Name: WorkflowsAgentFilesCapability, Announced: true},
		CapabilityDef{Name: WorkflowsChatsCapability},
		CapabilityDef{Name: WorkflowPresenceCapability},
	)
	return wfMiscAnnouncedNames(r.defs)
}

// wfMiscAnnouncedNames returns the satellite capabilities this
// attach announced (the caller holds the lock).
func wfMiscAnnouncedNames(defs []CapabilityDef) []string {
	out := []string{}
	for _, def := range defs {
		if !def.Announced {
			continue
		}
		switch def.Name {
		case WorkflowsGitHubCapability, WorkflowsChatsCapability, WorkflowsChannelsCapability,
			WorkflowsAnswersCapability, WorkflowsAgentFilesCapability, WorkflowsPortableCapability,
			WorkflowsStepSettingsCapability, WorkflowPresenceCapability:
			out = append(out, def.Name)
		}
	}
	return out
}

func wfMiscSeamError(err error) error {
	return &Error{Code: "host_error", Message: err.Error(), Status: http.StatusInternalServerError}
}

func wfMiscInvalidStored(what string) error {
	return &Error{Code: "host_error", Message: "stored workflow " + what + " failed validation", Status: http.StatusInternalServerError}
}

// --- step-settings -------------------------------------------------

// WorkflowStepSource is one step-settings source ({from, type,
// stepId, attachmentId}; the ids are nullable).
type WorkflowStepSource struct {
	From         string  `json:"from"`
	Type         string  `json:"type"`
	StepID       *string `json:"stepId"`
	AttachmentID *string `json:"attachmentId"`
}

// wfMiscStepSettingsBody is the step-settings answer. Settings is
// a decoded record whose numbers stay json.Number so they
// re-marshal exactly as stored.
type wfMiscStepSettingsBody struct {
	Settings map[string]any       `json:"settings"`
	Sources  []WorkflowStepSource `json:"sources"`
}

// workflowStepSettingsRoute serves POST /v1/workflows/step-settings
// {stepId} -> {settings, sources}: the persisted step settings
// (Bun Workflows.stepSettings). Unknown steps and workflows the
// peer cannot see answer the step 404, Bun's route shape.
func workflowStepSettingsRoute(deps WorkflowMiscDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"stepId"}, nil)
		if err != nil {
			return Result{}, err
		}
		stepID, err := decodeWorkflowIdentifier(raw["stepId"], "stepId")
		if err != nil {
			return Result{}, err
		}
		if err := deps.Store.EnsureRunsSchema(ctx); err != nil {
			return Result{}, err
		}
		rows, err := deps.Store.db.Query(ctx,
			`SELECT workflow_id, agent_id, settings_json, sources_json FROM workflow_steps WHERE step_id = ?`, stepID)
		if err != nil {
			return Result{}, err
		}
		if len(rows) == 0 {
			return Result{}, ErrWorkflowStepNotFound
		}
		row := rows[0]
		workflowID := rowString(row, "workflow_id")
		if _, derr := workflowDetailVisible(ctx, WorkflowsDeps{Store: deps.Store}, req, workflowID); derr != nil {
			if errors.Is(derr, ErrWorkflowNotFound) {
				return Result{}, ErrWorkflowStepNotFound
			}
			return Result{}, derr
		}
		if agentID := rowStringPtr(row, "agent_id"); agentID != nil && req.HiddenAgents[*agentID] {
			return Result{}, ErrWorkflowStepNotFound
		}
		settings, err := wfMiscDecodeStepSettings(rowStringPtr(row, "settings_json"))
		if err != nil {
			return Result{}, err
		}
		sources, err := wfMiscDecodeStepSources(rowStringPtr(row, "sources_json"))
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: wfMiscStepSettingsBody{Settings: settings, Sources: sources}}, nil
	}
}

// wfMiscDecodeStepSettings validates the stored settings record
// against the step-settings codec: at most 32 entries, names of
// 1..64 UTF-16 units, values boolean / finite number / string of
// at most 20_000 UTF-16 units. NULL stays nil.
func wfMiscDecodeStepSettings(raw *string) (map[string]any, error) {
	if raw == nil {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(*raw)))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, wfMiscInvalidStored("step settings")
	}
	record, ok := value.(map[string]any)
	if !ok {
		return nil, wfMiscInvalidStored("step settings")
	}
	if len(record) > wfMiscStepSettingsMaxEntries {
		return nil, wfMiscInvalidStored("step settings")
	}
	for name, field := range record {
		if name == "" || utf16Len(name) > wfMiscStepSettingsNameMax {
			return nil, wfMiscInvalidStored("step settings")
		}
		switch v := field.(type) {
		case bool:
		case json.Number:
			f, err := v.Float64()
			if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
				return nil, wfMiscInvalidStored("step settings")
			}
		case string:
			if utf16Len(v) > wfMiscStepSettingsValueMax {
				return nil, wfMiscInvalidStored("step settings")
			}
		default:
			return nil, wfMiscInvalidStored("step settings")
		}
	}
	return record, nil
}

// wfMiscDecodeStepSources validates the stored sources list
// against the codec: at most WORKFLOWS_STEP_SOURCE_MAX entries of
// {from: identifier, type: string(32), stepId/attachmentId:
// nullable identifier}. NULL stays nil.
func wfMiscDecodeStepSources(raw *string) ([]WorkflowStepSource, error) {
	if raw == nil {
		return nil, nil
	}
	var list []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(*raw), &list); err != nil {
		return nil, wfMiscInvalidStored("step sources")
	}
	if list == nil || len(list) > wfMiscStepSourcesMax {
		return nil, wfMiscInvalidStored("step sources")
	}
	out := make([]WorkflowStepSource, 0, len(list))
	for _, entry := range list {
		source, err := wfMiscDecodeStepSource(entry)
		if err != nil {
			return nil, err
		}
		out = append(out, source)
	}
	return out, nil
}

func wfMiscDecodeStepSource(entry map[string]json.RawMessage) (WorkflowStepSource, error) {
	var source WorkflowStepSource
	from, err := wfMiscDecodeNullableIdentifier(entry["from"], "from", false)
	if err != nil || from == nil {
		return source, wfMiscInvalidStored("step sources")
	}
	source.From = *from
	var typ string
	if err := json.Unmarshal(entry["type"], &typ); err != nil || utf16Len(typ) > wfMiscSourceTypeMax {
		return source, wfMiscInvalidStored("step sources")
	}
	source.Type = typ
	if source.StepID, err = wfMiscDecodeNullableIdentifier(entry["stepId"], "stepId", true); err != nil {
		return source, wfMiscInvalidStored("step sources")
	}
	if source.AttachmentID, err = wfMiscDecodeNullableIdentifier(entry["attachmentId"], "attachmentId", true); err != nil {
		return source, wfMiscInvalidStored("step sources")
	}
	return source, nil
}

// wfMiscDecodeNullableIdentifier decodes one nullable-identifier
// field: absent/null answer nil when optional; a present value
// must be an identifier (1..128 UTF-16 units).
func wfMiscDecodeNullableIdentifier(raw json.RawMessage, field string, optional bool) (*string, error) {
	if len(raw) == 0 {
		if optional {
			return nil, nil
		}
		return nil, errInvalid("invalid " + field)
	}
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	if value == nil {
		if optional {
			return nil, nil
		}
		return nil, errInvalid("invalid " + field)
	}
	if *value == "" || utf16Len(*value) > 128 {
		return nil, errInvalid("invalid " + field)
	}
	return value, nil
}

// --- portable ------------------------------------------------------

// wfMiscPortableHandler serves POST /v1/workflows/export
// {workflowId} -> {text, assets, problem} through the exporter
// seam. Without a seam it is nil (the route declares honest 400
// and the capability stays unannounced). Visibility follows the
// core lane's simplification: a visible detail (Bun additionally
// requires the manage level this host does not model per-member).
func wfMiscPortableHandler(deps WorkflowMiscDeps) Handler {
	if deps.Portable == nil {
		return nil
	}
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"workflowId"}, nil)
		if err != nil {
			return Result{}, err
		}
		workflowID, err := decodeWorkflowIdentifier(raw["workflowId"], "workflowId")
		if err != nil {
			return Result{}, err
		}
		detail, err := workflowDetailVisible(ctx, WorkflowsDeps{Store: deps.Store}, req, workflowID)
		if err != nil {
			return Result{}, err
		}
		exported, err := deps.Portable.ExportWorkflow(ctx, detail)
		if err != nil {
			return Result{}, wfMiscSeamError(err)
		}
		if err := wfMiscValidatePortable(exported); err != nil {
			return Result{}, err
		}
		if exported.Assets == nil {
			exported.Assets = []WorkflowPortableAsset{}
		}
		return Result{Status: http.StatusOK, Body: exported}, nil
	}
}

// wfMiscValidatePortable re-checks a seam answer against the
// portable codec bounds before it goes on the wire.
func wfMiscValidatePortable(exported WorkflowPortableExport) error {
	atName := func(s string) bool { return utf16Len(s) <= wfMiscPortableNameMax }
	if exported.Text != nil && utf16Len(*exported.Text) > wfMiscPortableTextMax {
		return wfMiscInvalidStored("portable export")
	}
	if len(exported.Assets) > wfMiscPortableAssetsMax {
		return wfMiscInvalidStored("portable export")
	}
	for _, asset := range exported.Assets {
		if asset.Key == "" || utf16Len(asset.Key) > 128 || asset.FileID == "" || utf16Len(asset.FileID) > 128 ||
			!atName(asset.Node) || !atName(asset.Step) {
			return wfMiscInvalidStored("portable export")
		}
	}
	if p := exported.Problem; p != nil {
		switch p.Kind {
		case "secret":
			for _, f := range p.Fields {
				if !atName(f.Node) || !atName(f.Step) || !atName(f.Field) {
					return wfMiscInvalidStored("portable export")
				}
			}
		case "asset-missing", "asset-too-large":
			if !atName(p.Node) || !atName(p.Step) {
				return wfMiscInvalidStored("portable export")
			}
		case "too-large":
		default:
			return wfMiscInvalidStored("portable export")
		}
	}
	return nil
}

// --- github --------------------------------------------------------

var wfMiscGitHubTokenPattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9.-]{0,31}$`)
var wfMiscGitHubColorPattern = regexp.MustCompile(`^[0-9a-fA-F]{6}$`)

func wfMiscGitHubValidRepository(s string) bool {
	return s != "" && utf16Len(s) <= wfMiscGitHubRepoMax
}

func wfMiscGitHubValidItem(item WorkflowGitHubItem) bool {
	return wfMiscGitHubValidRepository(item.Repository) && item.Number >= 1 && utf16Len(item.Title) <= wfMiscGitHubTitleMax
}

// wfMiscGitHubCatalogHandler serves POST
// /v1/workflows/github/catalog (admin, Route.Admin) through the
// seam; nil seam leaves the honest 400.
func wfMiscGitHubCatalogHandler(deps WorkflowMiscDeps) Handler {
	if deps.GitHub == nil {
		return nil
	}
	return func(ctx context.Context, req Request) (Result, error) {
		if err := decodeEmptyBody(req.Body); err != nil {
			return Result{}, err
		}
		catalog, err := deps.GitHub.Catalog(ctx)
		if err != nil {
			return Result{}, wfMiscSeamError(err)
		}
		if len(catalog.Repositories) > wfMiscGitHubReposMax {
			return Result{}, wfMiscInvalidStored("github catalog")
		}
		for _, repo := range catalog.Repositories {
			if !wfMiscGitHubValidRepository(repo.FullName) {
				return Result{}, wfMiscInvalidStored("github catalog")
			}
		}
		if catalog.Repositories == nil {
			catalog.Repositories = []WorkflowGitHubRepository{}
		}
		return Result{Status: http.StatusOK, Body: catalog}, nil
	}
}

// wfMiscGitHubOptionsHandler serves POST
// /v1/workflows/github/options {repository} -> {labels, people}.
func wfMiscGitHubOptionsHandler(deps WorkflowMiscDeps) Handler {
	if deps.GitHub == nil {
		return nil
	}
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"repository"}, nil)
		if err != nil {
			return Result{}, err
		}
		var repository string
		if err := json.Unmarshal(raw["repository"], &repository); err != nil || !wfMiscGitHubValidRepository(repository) {
			return Result{}, errInvalid("invalid repository")
		}
		options, err := deps.GitHub.Options(ctx, repository)
		if err != nil {
			return Result{}, wfMiscSeamError(err)
		}
		if len(options.Labels) > wfMiscGitHubOptionsMax || len(options.People) > wfMiscGitHubOptionsMax {
			return Result{}, wfMiscInvalidStored("github options")
		}
		for _, label := range options.Labels {
			if utf16Len(label.Name) > wfMiscGitHubLabelMax || !wfMiscGitHubColorPattern.MatchString(label.Color) {
				return Result{}, wfMiscInvalidStored("github options")
			}
		}
		for _, person := range options.People {
			if utf16Len(person) > wfMiscGitHubPersonMax {
				return Result{}, wfMiscInvalidStored("github options")
			}
		}
		if options.Labels == nil {
			options.Labels = []WorkflowGitHubLabel{}
		}
		if options.People == nil {
			options.People = []string{}
		}
		return Result{Status: http.StatusOK, Body: options}, nil
	}
}

// wfMiscGitHubHistoryHandler serves POST
// /v1/workflows/github/history {workflowId} -> {deliveries, runs}
// for a workflow the peer can see.
func wfMiscGitHubHistoryHandler(deps WorkflowMiscDeps) Handler {
	if deps.GitHub == nil {
		return nil
	}
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"workflowId"}, nil)
		if err != nil {
			return Result{}, err
		}
		workflowID, err := decodeWorkflowIdentifier(raw["workflowId"], "workflowId")
		if err != nil {
			return Result{}, err
		}
		if _, err := workflowDetailVisible(ctx, WorkflowsDeps{Store: deps.Store}, req, workflowID); err != nil {
			return Result{}, err
		}
		history, err := deps.GitHub.History(ctx, workflowID)
		if err != nil {
			return Result{}, wfMiscSeamError(err)
		}
		if len(history.Deliveries) > wfMiscGitHubDeliveriesMax || len(history.Runs) > wfMiscGitHubRunsMax {
			return Result{}, wfMiscInvalidStored("github history")
		}
		for _, d := range history.Deliveries {
			if d.ID == "" || d.NodeID == "" || !wfMiscGitHubTokenPattern.MatchString(d.Event) ||
				!wfMiscGitHubTokenPattern.MatchString(d.Outcome) || utf16Len(d.ReceivedAt) > wfMiscGitHubTimestampMax ||
				(d.Item != nil && !wfMiscGitHubValidItem(*d.Item)) ||
				(d.Reason != nil && !wfMiscGitHubTokenPattern.MatchString(*d.Reason)) {
				return Result{}, wfMiscInvalidStored("github history")
			}
		}
		for _, run := range history.Runs {
			if run.RunID == "" || !wfMiscGitHubValidItem(run.Item) {
				return Result{}, wfMiscInvalidStored("github history")
			}
		}
		if history.Deliveries == nil {
			history.Deliveries = []WorkflowGitHubDelivery{}
		}
		if history.Runs == nil {
			history.Runs = []WorkflowGitHubRunRef{}
		}
		return Result{Status: http.StatusOK, Body: history}, nil
	}
}

// wfMiscGitHubRunLastHandler serves POST
// /v1/workflows/github/run-last-event {workflowId, nodeId,
// requestId}; the answer is the started run detail, clipped like
// the run route (last 2000 steps, 32_000-unit output/error).
func wfMiscGitHubRunLastHandler(deps WorkflowMiscDeps) Handler {
	if deps.GitHub == nil {
		return nil
	}
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"workflowId", "nodeId", "requestId"}, nil)
		if err != nil {
			return Result{}, err
		}
		workflowID, err := decodeWorkflowIdentifier(raw["workflowId"], "workflowId")
		if err != nil {
			return Result{}, err
		}
		nodeID, err := decodeWorkflowIdentifier(raw["nodeId"], "nodeId")
		if err != nil {
			return Result{}, err
		}
		requestID, err := decodeWorkflowIdentifier(raw["requestId"], "requestId")
		if err != nil {
			return Result{}, err
		}
		if _, err := workflowDetailVisible(ctx, WorkflowsDeps{Store: deps.Store}, req, workflowID); err != nil {
			return Result{}, err
		}
		detail, err := deps.GitHub.RunLastEvent(ctx, workflowID, nodeID, requestID)
		if err != nil {
			return Result{}, wfMiscSeamError(err)
		}
		return Result{Status: http.StatusOK, Body: wfMiscClipRunDetail(detail)}, nil
	}
}

// wfMiscClipRunDetail mirrors Bun's memberRun/fittedRun shaping
// for seam answers: steps capped at the codec's last 2000, step
// and run error/output text clipped at 32_000 UTF-16 units.
func wfMiscClipRunDetail(detail WorkflowRunDetail) WorkflowRunDetail {
	out := detail
	if len(out.Steps) > workflowRunStepLimit {
		out.Steps = out.Steps[len(out.Steps)-workflowRunStepLimit:]
	}
	steps := make([]WorkflowStep, len(out.Steps))
	for i, step := range out.Steps {
		step.Output = wfMiscClipPtr(step.Output)
		step.Error = wfMiscClipPtr(step.Error)
		steps[i] = step
	}
	out.Steps = steps
	out.Run.Error = wfMiscClipPtr(out.Run.Error)
	return out
}

func wfMiscClipPtr(s *string) *string {
	if s == nil || utf16Len(*s) <= wfMiscStepTextMax {
		return s
	}
	clipped := truncateUTF16(*s, wfMiscStepTextMax)
	return &clipped
}
