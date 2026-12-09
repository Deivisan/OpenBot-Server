// Agent tail capabilities (lane agent_tail): a consolidated decision
// point for the seventeen agent capabilities the parity inventory
// (§6 agents/memories-adjacent, §8 versioned, §9 analytics, §10.10)
// still listed as MISSING or served-but-unannounced. Entry point:
// WithAgentTailCapabilities (the established With* pattern — ensure
// the manifest def idempotently, append/replace routes, announce
// ONLY with route + real producer + hermetic test).
//
// Per-capability state at the fork pin (5221b9a222) and in this host
// (evidence: packages/contracts/src/team-protocol/*,
// src/main/team-api/route-agent-*.ts, route-agents.ts, and the Go
// attaches cited per row):
//
//   - agent-import-v1: routes live in extras (via AddAdminRoutes);
//     stage/discard have a real producer (extras.StageArchive +
//     StagedImportsStore), apply needs extras.AgentCreator. Announced
//     here only with Creator wired AND the extras routes present
//     (mirrors the agent_ext.go gate).
//   - agent-import-v2: NO routes existed. This file implements the
//     chunked upload producer for real (open/chunk/stage spool —
//     disk-backed when AgentTailDeps.ImportSpoolDir is set, memory
//     otherwise) delegating the stage step to extras.StageArchive +
//     the shared StagedImportsStore, so a v2-staged token applies
//     through the v1 apply route. Announced only when that whole
//     chain is live (spool + Staged store + Creator).
//   - agent-install-v1: routes live in extras; the Bun gate needs
//     BOTH marketplaceAgents and agentTemplates (Gate.Open) plus a
//     real Installer. Announced only then (this attach is the first
//     teamapi-side caller of that gate).
//   - agent-publish-v1: routes live in extras; preview is real when
//     AgentSource is wired (the daemon does), publish/unpublish need
//     extras.Publisher. Announced only with both (agent_ext rule).
//   - agent-update-v1: route lives in agent_access_routes.go behind
//     the AgentMarketplaceUpdater seam. When a deps updater is
//     supplied this attach swaps that route's handler in place (or
//     appends it) and announces; unwired it stays an honest 400.
//   - agent-turn-retry-v1: routes live in turn_retry.go behind the
//     TurnRetryDriver seam (the daemon currently wires nil). A deps
//     driver upgrades the handlers in place and announces (mirrors
//     agent_ext.go).
//   - hermes-import-v1: routes live in extras; read/discard are real
//     (Hermes home scan + staged store), apply needs
//     extras.HermesCreator. Announced only with it (no earlier
//     attach announced hermes).
//   - agent-usage-limit-v1: routes live in agent_settings_routes.go;
//     list is honest-empty and switch an honest 400 while unwired.
//     A deps switcher swaps both handlers and announces (the routes
//     are appended when WithAgentUsageLimit never ran).
//   - agent-analytics: route + SQLStore producer are real
//     (analytics_ext.go); announcement stays gated on the Bun v15
//     analytics schema at attach time AND the route being present,
//     exactly like WithAnalyticsExt. This attach re-checks the same
//     gate so a coordinator that wires the route by any path gets
//     the identical ruling.
//   - agent-duplication: NO route existed. This file adds
//     POST /v1/agents/{id}/duplicate {operationId} -> 201
//     {agent, layout} (route-agents.ts:298-300, DuplicateAgentResult
//     in ipc-agents.ts:385) behind the AgentTailDuplicator seam; the
//     Bun producer copies workspace/avatar and mutates the sidebar
//     layout (agent-store duplication), which is the agent-creation
//     lane's producer — NOT fabricated here. Unwired the route
//     answers honest 400 and the capability stays unannounced.
//   - agent-create-model: codec flag on POST /v1/agents (v5-adapter
//     decodeAgentCreateModel preserves provider/model/
//     reasoningEffort strings). No creation route exists on this
//     host yet, so this file ships the pure decoder
//     (AgentTailDecodeCreateModel, reusing the existing validators)
//     and the AgentTailCreateProducer seam; the capability (and
//     agent-create-operation-v1, the operationId codec on the same
//     request) announce only when a creation producer is wired AND
//     a POST /v1/agents handler is present at attach time.
//   - agent-create-operation-v1: decoder + dedupe registry already
//     live in agent_ext.go (pure, tested). Same gate as above: it
//     rides the future creation route. See WithAgentTailCapabilities.
//   - agent-activity: event-only marker for turn-progress events
//     (team-api-server.ts:4242). The pure builder lives in
//     analytics_ext.go (AnalyticsExtNewTurnProgress); this host's
//     turn driver emits no turn-progress yet. Announced only when
//     deps.TurnProgressEmitter is wired — i.e. only together with a
//     real emitter in the turns lane.
//   - agent-background-work-v1 / agent-plan-steps-v1: event-only
//     side projections of the runtime-snapshot event; the pure
//     transformers live in agent_ext.go. This host emits no
//     runtime-snapshot events yet. Announced only with
//     deps.RuntimeSnapshotEmitter wired (the coordinator wires it
//     only when a producer actually emits snapshots carrying
//     backgroundWork/planSteps).
//   - agent-error-link-v1: event-only side projection on error
//     events; the pure transformer lives in agent_ext.go. The Bun
//     link source is the Codex sign-in URL, which this
//     opencode-only host never produces. Announced only with
//     deps.ErrorLinkSource wired.
//   - agent-welcome-v1: no own routes; the producer
//     (turns.Driver.DeliverWelcome) and the peer projections exist
//     (welcome_naming.go, queue_ext.go), but no agent-creation
//     caller delivers welcomes yet, so announcing would advertise a
//     flow that cannot happen. Delegates to WithAgentWelcome when
//     deps.WelcomeDriver is set — pass a driver ONLY together with
//     the creation caller (same rule as queue_ext.go).
//
// Announce rule (repo invariant): a capability is announced only
// when its routes exist (handler non-nil), its producer is real,
// and its behavior is covered by hermetic tests. Call
// WithAgentTailCapabilities once at startup AFTER AddAdminRoutes
// (the extras routes it re-checks) and after the attaches that own
// the routes it upgrades (WithTurnRetry, WithAgentAccessDefaults,
// WithAgentUsageLimit, WithAnalyticsExt). It returns the capability
// names it announced, for the daemon to log.
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

// Capability names owned or consolidated by this lane and not already
// declared as exported constants elsewhere in the package.
const (
	// AgentTailImportV2Capability is agent-import-v2
	// (agent-import-v2.ts, outside the 294 but announced by Bun).
	AgentTailImportV2Capability = "agent-import-v2"
	// AgentTailHermesCapability is hermes-import-v1.
	AgentTailHermesCapability = "hermes-import-v1"
)

// Route paths (the pinned contracts).
const (
	AgentTailImportV2OpenRoute  = "/v1/agent-import/v2/open"
	AgentTailImportV2ChunkRoute = "/v1/agent-import/v2/chunk"
	AgentTailImportV2StageRoute = "/v1/agent-import/v2/stage"
	// AgentTailDuplicateRoute is POST /v1/agents/{id}/duplicate
	// (TEAM_API_ROUTES agents duplicate, route-agents.ts:298).
	AgentTailDuplicateRoute = "/v1/agents/{id}/duplicate"
	// AgentTailCreateRoute is POST /v1/agents (agent creation; the
	// route belongs to the future creation lane — this lane only
	// references it for the create-model/create-operation gate).
	AgentTailCreateRoute = "/v1/agents"
)

// Unsupported texts (Bun source texts, error.team.* in
// packages/i18n/src/messages/en/error/team.ts and error/import.ts).
const (
	agentTailImportUnsupportedText = "Importing agents is not supported by this connection."
	agentTailDuplicateUnsupported  = "agent duplication is not supported by this host"
	agentTailExportClosedText      = "The export is no longer open. Choose it again."
	agentTailChooseZipText         = "Choose a .zip file."
	agentTailHostBusyText          = "The server is reading other exports. Try again in a few minutes."
)

// agentTailImportV2ChunkBytes is AGENT_IMPORT_V2_CHUNK_BYTES
// (agent-import-v2.ts): the max bytes one chunk request carries.
const agentTailImportV2ChunkBytes = 8 * 1024 * 1024

// agentTailImportV2Slots is UPLOAD_SLOTS in the Bun
// AgentImportService: part uploads held at once.
const agentTailImportV2Slots = 4

// agentTailIdentifierMaxUTF16 is INPUT_LIMITS.identifier (128 UTF-16
// units), the stringField bound the Bun duplicate route applies to
// operationId.
const agentTailIdentifierMaxUTF16 = 128

// ---------------------------------------------------------------------
// Deps
// ---------------------------------------------------------------------

// AgentTailDeps is everything WithAgentTailCapabilities needs. Every
// field is optional; a nil producer keeps its capability(s)
// unannounced (routes that exist answer their honest 400s). Store
// answers agent existence for the handlers this attach upgrades.
// Extras is the shared extras service the daemon already built (its
// routes are attached by AddAdminRoutes); Publisher/Creator/
// HermesCreator/Installer, when set, are injected into it (only
// into nil fields) exactly like WithAgentExt does. ImportSpoolDir,
// when set, backs the v2 upload spool on disk under that directory
// (production: a userData subdir); empty means an in-memory spool,
// bounded by the same size/slot limits.
type AgentTailDeps struct {
	Store  Store
	Extras *extras.Service

	Publisher     extras.Publisher
	Creator       extras.AgentCreator
	HermesCreator extras.HermesCreator
	Installer     extras.Installer

	ImportSpoolDir string

	Retry              TurnRetryDriver
	MarketplaceUpdater AgentMarketplaceUpdater
	UsageSnapshot      AgentUsageLimitSnapshotFunc
	UsageSwitcher      AgentUsageLimitSwitcher

	DuplicateAgent AgentTailDuplicator
	CreateProducer AgentTailCreateProducer
	WelcomeDriver  AgentWelcomeDriver

	// TurnProgressEmitter, when wired, receives every turn-progress
	// event the turns lane emits; its presence is the producer
	// claim behind agent-activity. Wire it only together with the
	// real emitter.
	TurnProgressEmitter func(AnalyticsExtTurnProgressEvent)
	// RuntimeSnapshotEmitter, when wired, is called when the host
	// emits a runtime-snapshot event carrying backgroundWork and
	// planSteps; its presence is the producer claim behind
	// agent-background-work-v1 and agent-plan-steps-v1. Wire it
	// only together with the real snapshot producer.
	RuntimeSnapshotEmitter func()
	// ErrorLinkSource supplies the https link an error event should
	// carry (the agent-error-link-v1 source); its presence is the
	// producer claim behind agent-error-link-v1.
	ErrorLinkSource func() (string, bool)
}

// ---------------------------------------------------------------------
// agent-duplication producer seam
// ---------------------------------------------------------------------

// ErrAgentTailDuplicationFailed marks a duplication the producer
// refused (Bun AgentDuplicationFailed: e.g. the duplicate-name or
// workspace-copy gate). The route answers it as 409.
var ErrAgentTailDuplicationFailed = &Error{Code: "agent_duplication_failed", Message: "agent duplication failed", Status: http.StatusConflict}

// AgentTailDuplicateResult is the route answer (DuplicateAgentResult:
// the created agent summary plus the post-duplication sidebar layout
// snapshot). Both halves are required; a producer returning a nil
// half is a host error, never a fabricated body.
type AgentTailDuplicateResult struct {
	Agent  any `json:"agent"`
	Layout any `json:"layout"`
}

// AgentTailDuplicator is the duplication producer seam. The Bun
// implementation copies the source workspace and avatar, uniquifies
// the name, records an operation receipt and mutates the sidebar
// layout (agent-store.ts duplication + duplication-gate.ts); that
// writer belongs to the agent-creation lane and does not exist on
// this host yet, so no implementation is shipped here.
type AgentTailDuplicator interface {
	DuplicateAgent(ctx context.Context, agentID, operationID string) (AgentTailDuplicateResult, error)
}

// ---------------------------------------------------------------------
// agent-create-model / agent-create-operation producer seam
// ---------------------------------------------------------------------

// AgentTailCreateModel is the decoded provider/model/reasoningEffort
// triple of a creation request (v5-adapter decodeAgentCreateModel):
// each field is present only when the request carried it.
type AgentTailCreateModel struct {
	Provider        *string `json:"provider,omitempty"`
	Model           *string `json:"model,omitempty"`
	ReasoningEffort *string `json:"reasoningEffort,omitempty"`
}

// AgentTailDecodeCreateModel mirrors decodeAgentCreateModel
// (v5-adapter.ts:311): the body must be a JSON object; provider, when
// present, must be a contract provider; model, when present, must be
// a string matching the model pattern; reasoningEffort, when
// present, must be a bounded non-empty string. Divergence: the Bun
// checks reasoningEffort against the per-version effort list; this
// host has no such list (efforts ride the usage-limit snapshot
// producer), so the Go decoder applies the codec string(32) bound
// instead. Present-but-null fields are invalid, like the Bun.
func AgentTailDecodeCreateModel(body json.RawMessage) (AgentTailCreateModel, error) {
	var out AgentTailCreateModel
	var raw map[string]json.RawMessage
	if len(body) == 0 || json.Unmarshal(body, &raw) != nil || raw == nil {
		return out, errInvalid("Invalid agent creation request.")
	}
	decode := func(field string, validate func(string) bool, errText string) (*string, error) {
		encoded, present := raw[field]
		if !present {
			return nil, nil
		}
		var value string
		if json.Unmarshal(encoded, &value) != nil || !validate(value) {
			return nil, errInvalid(errText)
		}
		return &value, nil
	}
	var err error
	if out.Provider, err = decode("provider", func(v string) bool {
		return agentTurnRetryProviders[v]
	}, "Invalid agent provider."); err != nil {
		return AgentTailCreateModel{}, err
	}
	if out.Model, err = decode("model", IsValidUsageModel, "Invalid agent model."); err != nil {
		return AgentTailCreateModel{}, err
	}
	if out.ReasoningEffort, err = decode("reasoningEffort", func(v string) bool {
		return v != "" && utf16Len(v) <= AgentUsageReasoningEffortMaxUTF16
	}, "Invalid reasoning effort."); err != nil {
		return AgentTailCreateModel{}, err
	}
	return out, nil
}

// AgentTailCreateAgentInput is what a creation producer receives:
// the raw request body (the creation lane decodes the full
// CreateAgentInput — name, description, avatarSeed/avatarHue,
// initialMessage — with its own validators), the create-model
// triple, and the validated operationId when the request carried
// one (agent-create-operation-v1; decode via
// DecodeAgentExtCreateOperation). The welcome delivery rides the
// same request: the creation caller decides delivery from the
// peer's claimed capabilities, exactly like route-agents.ts.
type AgentTailCreateAgentInput struct {
	RawBody          json.RawMessage
	Model            AgentTailCreateModel
	OperationID      string
	OperationPresent bool
}

// AgentTailCreateProducer is the agent-creation producer seam. No
// implementation exists on this host yet (there is no POST /v1/agents
// route and no projection_agents writer in the daemon); the seam
// exists so the creation lane lands behind it.
type AgentTailCreateProducer interface {
	CreateAgent(ctx context.Context, in AgentTailCreateAgentInput) (agentID string, err error)
}

// ---------------------------------------------------------------------
// agent-import-v2 spool producer
// ---------------------------------------------------------------------

// agentTailUpload is one open part upload (Bun PartUpload): the
// declared total size and how much has been received. Exactly one of
// buf (memory spool) or path (disk spool) holds the bytes.
type agentTailUpload struct {
	owner    string
	size     int64
	received int64
	writing  bool
	buf      []byte
	path     string
}

// agentTailImportV2Service is the chunked-upload producer behind
// agent-import-v2 (open/chunk/stage), mirroring
// AgentImportService.openUpload/writeUpload/stageParts: at most
// agentTailImportV2Slots uploads held at once, opening a new upload
// drops the owner's earlier ones, chunks must start exactly where
// the upload ends and fit the declared size. The stage step hands
// the assembled archive to extras.StageArchive and stores the
// preview in the shared staged-imports store under kind "agent", so
// the existing v1 apply route consumes the token. TTL expiry from
// the Bun (30 min idle sweep) is NOT ported: uploads end on
// stage, on the owner opening a replacement, or at process exit.
type agentTailImportV2Service struct {
	mu      sync.Mutex
	dir     string
	extras  *extras.Service
	uploads map[string]*agentTailUpload
}

// newAgentTailImportV2Service builds the spool. A non-empty dir
// backs uploads with files under it (created lazily, 0600 like the
// Bun); an empty dir keeps them in memory.
func newAgentTailImportV2Service(dir string, svc *extras.Service) *agentTailImportV2Service {
	return &agentTailImportV2Service{dir: dir, extras: svc, uploads: make(map[string]*agentTailUpload)}
}

// usable reports whether the full v2 chain can serve: the spool
// itself plus the extras staged store the stage step writes to.
func (s *agentTailImportV2Service) usable() bool {
	return s != nil && s.extras != nil && s.extras.Staged != nil
}

// dropLocked removes one upload and its disk file. Caller holds mu.
func (s *agentTailImportV2Service) dropLocked(uploadID string, up *agentTailUpload) {
	delete(s.uploads, uploadID)
	if up.path != "" {
		_ = os.Remove(up.path)
	}
}

// open registers a new upload of the declared size for owner.
// Errors carry the Bun route statuses: open failures answer 400.
func (s *agentTailImportV2Service) open(owner string, size int64) (string, error) {
	if size == 0 {
		return "", errInvalid(agentTailChooseZipText)
	}
	if size < 0 || size > extras.AgentImportMaxUpload {
		return "", errInvalid("import archive is too large")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.uploads) >= agentTailImportV2Slots {
		return "", errInvalid(agentTailHostBusyText)
	}
	uploadID := newUUID()
	up := &agentTailUpload{owner: owner, size: size}
	if s.dir != "" {
		if err := os.MkdirAll(s.dir, 0o700); err != nil {
			return "", err
		}
		up.path = filepath.Join(s.dir, uploadID+".zip")
		f, err := os.OpenFile(up.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return "", err
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(up.path)
			return "", err
		}
		up.buf = nil
	} else {
		up.buf = make([]byte, 0, size)
	}
	// Opening a new upload drops the owner's earlier ones (Bun
	// openUpload releases the owner first).
	for id, other := range s.uploads {
		if other.owner == owner {
			s.dropLocked(id, other)
		}
	}
	s.uploads[uploadID] = up
	return uploadID, nil
}

// chunk appends one part at the exact offset. Errors answer 409
// like the Bun writeUpload path.
func (s *agentTailImportV2Service) chunk(owner, uploadID string, offset int64, body []byte) (int64, error) {
	conflict := func(msg string) error {
		return &Error{Code: "conflict", Message: msg, Status: http.StatusConflict}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	up, ok := s.uploads[uploadID]
	if !ok || up.owner != owner {
		return 0, conflict(agentTailExportClosedText)
	}
	if up.writing || offset != up.received {
		return 0, conflict("The part does not start where the upload ends.")
	}
	if len(body) == 0 || up.received+int64(len(body)) > up.size {
		return 0, conflict("The part does not fit the size of the upload.")
	}
	up.writing = true
	defer func() { up.writing = false }()
	if up.path != "" {
		f, err := os.OpenFile(up.path, os.O_WRONLY, 0o600)
		if err != nil {
			return 0, err
		}
		_, werr := f.WriteAt(body, offset)
		cerr := f.Close()
		if werr != nil {
			return 0, werr
		}
		if cerr != nil {
			return 0, cerr
		}
	} else {
		up.buf = append(up.buf, body...)
	}
	up.received += int64(len(body))
	return up.received, nil
}

// stage closes a complete upload and stages its preview through the
// extras producer. Errors answer 400 like the Bun stageParts path.
func (s *agentTailImportV2Service) stage(owner, uploadID string) (extras.AgentImportPreview, error) {
	s.mu.Lock()
	up, ok := s.uploads[uploadID]
	if !ok || up.owner != owner {
		s.mu.Unlock()
		return extras.AgentImportPreview{}, errInvalid(agentTailExportClosedText)
	}
	if up.writing || up.received != up.size {
		s.mu.Unlock()
		return extras.AgentImportPreview{}, errInvalid("The upload is not complete.")
	}
	delete(s.uploads, uploadID)
	path := up.path
	buf := up.buf
	s.mu.Unlock()

	var archive []byte
	var err error
	if path != "" {
		defer func() { _ = os.Remove(path) }()
		archive, err = os.ReadFile(path)
		if err != nil {
			return extras.AgentImportPreview{}, err
		}
	} else {
		archive = buf
	}
	preview, err := extras.StageArchive(archive, nil)
	if err != nil {
		return extras.AgentImportPreview{}, err
	}
	if err := s.extras.Staged.Put(preview.Token, "agent", preview); err != nil {
		return extras.AgentImportPreview{}, err
	}
	return preview, nil
}

// --- v2 handlers ------------------------------------------------------

// agentTailImportV2Open serves POST /v1/agent-import/v2/open
// {size} -> {uploadId}. Gate order mirrors route-agent-import.ts:
// capability claim (and producer) first, then the body.
func (s *agentTailImportV2Service) openHandler(ctx context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, AgentTailImportV2Capability, agentTailImportUnsupportedText); err != nil {
		return Result{}, err
	}
	if !s.usable() {
		return Result{}, errUnsupported(agentTailImportUnsupportedText)
	}
	raw, err := decodeExactBody(req.Body, "size")
	if err != nil {
		return Result{}, err
	}
	size, err := agentTailDecodeCount(raw["size"])
	if err != nil {
		return Result{}, errInvalid("size is invalid.")
	}
	uploadID, err := s.open(req.Member, size)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"uploadId": uploadID}}, nil
}

// agentTailImportV2Chunk serves POST /v1/agent-import/v2/chunk
// ?upload=<id>&offset=<n> with the raw part bytes -> {received}.
func (s *agentTailImportV2Service) chunkHandler(ctx context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, AgentTailImportV2Capability, agentTailImportUnsupportedText); err != nil {
		return Result{}, err
	}
	if !s.usable() {
		return Result{}, errUnsupported(agentTailImportUnsupportedText)
	}
	offsetText := req.Query.Get("offset")
	offset, err := agentTailParseOffset(offsetText)
	if err != nil {
		return Result{}, errInvalid("offset is invalid.")
	}
	uploadID := req.Query.Get("upload")
	if uploadID == "" || utf16Len(uploadID) > agentTailIdentifierMaxUTF16 {
		return Result{}, errInvalid("upload is invalid.")
	}
	if len(req.Body) > agentTailImportV2ChunkBytes {
		return Result{}, &Error{Code: "payload_too_large", Message: "request body too large", Status: http.StatusRequestEntityTooLarge}
	}
	received, err := s.chunk(req.Member, uploadID, offset, req.Body)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"received": received}}, nil
}

// agentTailImportV2Stage serves POST /v1/agent-import/v2/stage
// {uploadId} -> the v1 import preview.
func (s *agentTailImportV2Service) stageHandler(ctx context.Context, req Request) (Result, error) {
	if err := browserEmptyCapGate(req, AgentTailImportV2Capability, agentTailImportUnsupportedText); err != nil {
		return Result{}, err
	}
	if !s.usable() {
		return Result{}, errUnsupported(agentTailImportUnsupportedText)
	}
	raw, err := decodeExactBody(req.Body, "uploadId")
	if err != nil {
		return Result{}, err
	}
	uploadID, err := decodeStringField(raw, "uploadId")
	if err != nil {
		return Result{}, err
	}
	if utf16Len(uploadID) > agentTailIdentifierMaxUTF16 {
		return Result{}, errInvalid("uploadId is invalid")
	}
	preview, err := s.stage(req.Member, uploadID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: preview}, nil
}

// agentTailDecodeCount decodes a codec count field: a JSON number
// that is a safe non-negative integer (the Bun
// Number.isSafeInteger guard on {size}).
func agentTailDecodeCount(encoded json.RawMessage) (int64, error) {
	var num json.Number
	dec := json.NewDecoder(strings.NewReader(string(encoded)))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return 0, err
	}
	num, ok := value.(json.Number)
	if !ok {
		return 0, fmt.Errorf("not a number")
	}
	n, err := num.Int64()
	if err != nil || n < 0 {
		return 0, fmt.Errorf("not a count")
	}
	return n, nil
}

// agentTailParseOffset mirrors the Bun chunk guard: decimal digits
// only (/^\d+$/u) and a safe integer.
func agentTailParseOffset(text string) (int64, error) {
	if text == "" {
		return 0, fmt.Errorf("empty offset")
	}
	for _, r := range text {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("invalid offset")
		}
	}
	return strconv.ParseInt(text, 10, 64)
}

// --- duplicate handler -------------------------------------------------

// agentTailDuplicateHandler serves POST /v1/agents/{id}/duplicate
// {operationId} -> 201 {agent, layout}. Shape validation runs
// first (the Bun stringField), then agent existence (404 for a
// ghost, the usage-limit switch precedent), then the producer; an
// unwired producer answers the honest 400.
func agentTailDuplicateHandler(store Store, dup AgentTailDuplicator) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeExactBody(req.Body, "operationId")
		if err != nil {
			return Result{}, err
		}
		operationID, err := decodeStringField(raw, "operationId")
		if err != nil {
			return Result{}, err
		}
		if strings.TrimSpace(operationID) == "" || utf16Len(operationID) > agentTailIdentifierMaxUTF16 {
			return Result{}, errInvalid("operationId is invalid")
		}
		agentID := req.Params["id"]
		if store != nil {
			if _, found, err := store.Agent(ctx, agentID); err != nil {
				return Result{}, err
			} else if !found {
				return Result{}, errAgentNotFound()
			}
		}
		if dup == nil {
			return Result{}, errUnsupported(agentTailDuplicateUnsupported)
		}
		result, err := dup.DuplicateAgent(ctx, agentID, operationID)
		if err != nil {
			if errors.Is(err, ErrAgentTailDuplicationFailed) {
				return Result{}, ErrAgentTailDuplicationFailed
			}
			if rpcErr, ok := err.(*Error); ok {
				return Result{}, rpcErr
			}
			return Result{}, err
		}
		if result.Agent == nil || result.Layout == nil {
			return Result{}, errors.New("agent_tail: duplicate producer returned an incomplete result")
		}
		return Result{Status: http.StatusCreated, Body: result}, nil
	}
}

// ---------------------------------------------------------------------
// Attach
// ---------------------------------------------------------------------

// WithAgentTailCapabilities ensures the manifest entries of the
// seventeen lane capabilities, registers the routes this lane owns
// (agent-import-v2 spool, agent-duplication), upgrades the handlers
// owned by earlier attaches when the corresponding producer seam is
// supplied here (turn-retry driver, marketplace updater, usage-limit
// switcher), and announces each capability whose producer is
// complete (see the file header for the per-capability ruling).
// Call it once at startup AFTER AddAdminRoutes and the With*
// attaches it upgrades. Idempotent: a second call replaces the
// handlers it owns and re-decides the same announcements. It
// returns the capability names it announced, for the daemon to log.
func (r *Router) WithAgentTailCapabilities(deps AgentTailDeps) []string {
	// Producer injection into the shared extras service (nil fields
	// only — an already-wired producer wins), mirroring WithAgentExt.
	if deps.Extras != nil {
		if deps.Publisher != nil && deps.Extras.Publisher == nil {
			deps.Extras.Publisher = deps.Publisher
		}
		if deps.Creator != nil && deps.Extras.Creator == nil {
			deps.Extras.Creator = deps.Creator
		}
		if deps.HermesCreator != nil && deps.Extras.HermesCreator == nil {
			deps.Extras.HermesCreator = deps.HermesCreator
		}
		if deps.Installer != nil && deps.Extras.Installer == nil {
			deps.Extras.Installer = deps.Installer
		}
	}

	// agent-analytics schema gate (computed before the lock, like
	// WithAnalyticsExt: the store seam + the v15 row).
	analyticsReady := false
	if seam, ok := deps.Store.(AnalyticsExtStore); ok && seam != nil {
		if present, err := seam.AnalyticsExtSchemaPresent(context.Background()); err == nil && present {
			analyticsReady = true
		}
	}

	// Welcome delegation (locks internally): announces
	// agent-welcome-v1 and its queue-welcome-v1 side projection
	// only with a driver — the coordinator passes one only together
	// with the creation caller (see the file header).
	var welcomeAnnounced []string
	if deps.WelcomeDriver != nil {
		welcomeAnnounced = r.WithAgentWelcome(deps.WelcomeDriver)
	}

	importV2 := newAgentTailImportV2Service(deps.ImportSpoolDir, deps.Extras)

	r.mu.Lock()
	defer r.mu.Unlock()
	announced := []string{}
	announce := func(name string) {
		r.setAnnouncedLocked(name)
		announced = append(announced, name)
	}
	routeServed := func(method, pattern string) bool {
		route, _, _ := r.lookupLocked(method, pattern)
		return route.Pattern != "" && route.Handler != nil
	}
	// upsertRoute replaces the handler of an existing route in place
	// or appends it (the agent_ext upgrade pattern).
	upsertRoute := func(route Route) {
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				r.routes[i].Handler = route.Handler
				r.routes[i].Capability = route.Capability
				r.routes[i].Admin = route.Admin
				return
			}
		}
		r.routes = append(r.routes, route)
	}

	// --- agent-import-v1 (extras producer) -----------------------------
	importV1Refs := []RouteRef{
		{Method: "POST", Path: "/v1/agent-import/stage"},
		{Method: "POST", Path: "/v1/agent-import/apply"},
		{Method: "POST", Path: "/v1/agent-import/discard"},
	}
	r.ensureCapabilityDefLocked("agent-import-v1", importV1Refs)
	if deps.Extras != nil && deps.Extras.Creator != nil {
		served := true
		for _, ref := range importV1Refs {
			served = served && routeServed(ref.Method, ref.Path)
		}
		if served {
			announce("agent-import-v1")
		}
	}

	// --- agent-import-v2 (this lane's spool producer) ------------------
	importV2Refs := []RouteRef{
		{Method: "POST", Path: AgentTailImportV2OpenRoute},
		{Method: "POST", Path: AgentTailImportV2ChunkRoute},
		{Method: "POST", Path: AgentTailImportV2StageRoute},
	}
	r.ensureCapabilityDefLocked(AgentTailImportV2Capability, importV2Refs)
	upsertRoute(Route{Method: "POST", Pattern: AgentTailImportV2OpenRoute, Capability: AgentTailImportV2Capability, Handler: importV2.openHandler})
	upsertRoute(Route{Method: "POST", Pattern: AgentTailImportV2ChunkRoute, Capability: AgentTailImportV2Capability, Handler: importV2.chunkHandler})
	upsertRoute(Route{Method: "POST", Pattern: AgentTailImportV2StageRoute, Capability: AgentTailImportV2Capability, Handler: importV2.stageHandler})
	if importV2.usable() && deps.Extras.Creator != nil {
		announce(AgentTailImportV2Capability)
	}

	// --- agent-publish-v1 (extras producer) ----------------------------
	publishRefs := []RouteRef{
		{Method: "POST", Path: "/v1/admin/agents/template-preview"},
		{Method: "POST", Path: "/v1/admin/agents/template-publish"},
		{Method: "POST", Path: "/v1/admin/agents/template-unpublish"},
	}
	r.ensureCapabilityDefLocked("agent-publish-v1", publishRefs)
	if deps.Extras != nil && deps.Extras.Publisher != nil && deps.Extras.AgentSource != nil {
		served := true
		for _, ref := range publishRefs {
			served = served && routeServed(ref.Method, ref.Path)
		}
		if served {
			announce("agent-publish-v1")
		}
	}

	// --- agent-install-v1 (extras gate + installer) --------------------
	installRefs := []RouteRef{
		{Method: "POST", Path: "/v1/admin/agents/install-marketplace"},
		{Method: "POST", Path: "/v1/admin/agents/install-template"},
	}
	r.ensureCapabilityDefLocked("agent-install-v1", installRefs)
	if deps.Extras != nil && deps.Extras.Installer != nil && deps.Extras.Gate.Open() {
		served := true
		for _, ref := range installRefs {
			served = served && routeServed(ref.Method, ref.Path)
		}
		if served {
			announce("agent-install-v1")
		}
	}

	// --- hermes-import-v1 (extras producer) ----------------------------
	hermesRefs := []RouteRef{
		{Method: "POST", Path: "/v1/hermes-import/read"},
		{Method: "POST", Path: "/v1/hermes-import/apply"},
		{Method: "POST", Path: "/v1/hermes-import/discard"},
	}
	r.ensureCapabilityDefLocked(AgentTailHermesCapability, hermesRefs)
	if deps.Extras != nil && deps.Extras.HermesCreator != nil {
		served := true
		for _, ref := range hermesRefs {
			served = served && routeServed(ref.Method, ref.Path)
		}
		if served {
			announce(AgentTailHermesCapability)
		}
	}

	// --- agent-update-v1 (marketplace updater seam) --------------------
	r.ensureCapabilityDefLocked(AgentUpdateCapability,
		[]RouteRef{{Method: "POST", Path: "/v1/admin/agents/update-marketplace"}})
	if deps.MarketplaceUpdater != nil {
		svc := &agentAccessDefaultsService{deps: AgentAccessDefaultsDeps{MarketplaceUpdater: deps.MarketplaceUpdater}}
		upsertRoute(Route{Method: "POST", Pattern: "/v1/admin/agents/update-marketplace", Capability: AgentUpdateCapability, Handler: svc.marketplaceUpdate, Admin: true})
		announce(AgentUpdateCapability)
	}

	// --- agent-turn-retry-v1 (driver seam) -----------------------------
	retryRefs := []RouteRef{
		{Method: "POST", Path: "/v1/agents/{id}/retry-turn"},
		{Method: "POST", Path: "/v1/agents/{id}/retry-turn/model"},
	}
	r.ensureCapabilityDefLocked(TurnRetryCapability, retryRefs)
	if deps.Retry != nil {
		upsertRoute(Route{Method: "POST", Pattern: "/v1/agents/{id}/retry-turn", Capability: TurnRetryCapability, Handler: retryTurn(deps.Store, deps.Retry, false)})
		upsertRoute(Route{Method: "POST", Pattern: "/v1/agents/{id}/retry-turn/model", Capability: TurnRetryCapability, Handler: retryTurn(deps.Store, deps.Retry, true)})
		announce(TurnRetryCapability)
	}

	// --- agent-usage-limit-v1 (switcher seam) --------------------------
	r.ensureCapabilityDefLocked(AgentUsageLimitCapability, []RouteRef{
		{Method: "POST", Path: "/v1/agent-usage-limit/list"},
		{Method: "POST", Path: "/v1/agent-usage-limit/switch"},
	})
	if deps.UsageSwitcher != nil {
		svc := &agentUsageLimitService{deps: AgentUsageLimitDeps{
			Store: deps.Store, Snapshot: deps.UsageSnapshot, Switcher: deps.UsageSwitcher,
		}}
		upsertRoute(Route{Method: "POST", Pattern: "/v1/agent-usage-limit/list", Capability: AgentUsageLimitCapability, Handler: svc.listHandler})
		upsertRoute(Route{Method: "POST", Pattern: "/v1/agent-usage-limit/switch", Capability: AgentUsageLimitCapability, Handler: svc.switchHandler})
		announce(AgentUsageLimitCapability)
	}

	// --- agent-analytics (analytics_ext producer + schema gate) -------
	r.ensureCapabilityDefLocked(AgentAnalyticsCapability,
		[]RouteRef{{Method: "GET", Path: AnalyticsExtAgentRoute}})
	if analyticsReady && routeServed("GET", AnalyticsExtAgentRoute) {
		announce(AgentAnalyticsCapability)
	}

	// --- agent-duplication (this lane's route + producer seam) --------
	r.ensureCapabilityDefLocked(AgentDuplicationCapability,
		[]RouteRef{{Method: "POST", Path: AgentTailDuplicateRoute}})
	upsertRoute(Route{Method: "POST", Pattern: AgentTailDuplicateRoute, Capability: AgentDuplicationCapability, Handler: agentTailDuplicateHandler(deps.Store, deps.DuplicateAgent)})
	if deps.DuplicateAgent != nil {
		announce(AgentDuplicationCapability)
	}

	// --- agent-create-model + agent-create-operation-v1 ----------------
	// Both ride the future POST /v1/agents creation route: announce
	// only with a creation producer AND a live create handler.
	r.ensureCapabilityDefLocked(AgentCreateModelCapability,
		[]RouteRef{{Method: "POST", Path: AgentTailCreateRoute}})
	r.ensureCapabilityDefLocked(AgentExtCreateOperationCapability, nil)
	if deps.CreateProducer != nil && routeServed("POST", AgentTailCreateRoute) {
		announce(AgentCreateModelCapability)
		announce(AgentExtCreateOperationCapability)
	}

	// --- event-only projections (no routes; producer = emitter) -------
	r.ensureCapabilityDefLocked(AgentActivityCapability, nil)
	if deps.TurnProgressEmitter != nil {
		announce(AgentActivityCapability)
	}
	r.ensureCapabilityDefLocked(AgentExtBackgroundWorkCapability, nil)
	r.ensureCapabilityDefLocked(AgentExtPlanStepsCapability, nil)
	if deps.RuntimeSnapshotEmitter != nil {
		announce(AgentExtBackgroundWorkCapability)
		announce(AgentExtPlanStepsCapability)
	}
	r.ensureCapabilityDefLocked(AgentExtErrorLinkCapability, nil)
	if deps.ErrorLinkSource != nil {
		announce(AgentExtErrorLinkCapability)
	}

	// --- agent-welcome-v1 (delegated above; def guaranteed here) ------
	r.ensureCapabilityDefLocked(AgentWelcomeCapability, nil)

	announced = append(announced, welcomeAnnounced...)
	return announced
}
