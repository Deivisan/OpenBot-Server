// Agent creation caller (lane agent_create): the producer behind
// POST /v1/agents that destrava agent-create-operation-v1,
// agent-create-model, agent-welcome-v1 and queue-welcome-v1.
//
// Bun semantics at the pinned fork (5221b9a222):
//
//   - Contracts: agent-create-operation-v1.ts decodes only an
//     optional `operationId` UUIDv4 off the creation request
//     (request-side codec on POST /v1/agents, http-codecs.ts V9/V10);
//     agent-create-model is the v4–v8 codec flag on the same route
//     (isAgentCreateRoute = POST /v1/agents) preserving
//     provider/model/reasoningEffort; agent-welcome-v1.ts is a bare
//     capability marker (no routes); queue-welcome-v1.ts projects
//     `welcome: true` onto queue snapshots while a welcome pends
//     (any other present value throws, so the flag is only ever set
//     true — already enforced by welcome_naming.go).
//   - Route (route-agents.ts:256-265): POST /v1/agents decodes the
//     body with agentCreate() (request-helpers.ts:504: avatarSeed
//     pattern, avatarHue required null|hue, description string
//     <=2000, name/initialMessage required trimmed text, provider /
//     model / reasoningEffort validated only when present), checks
//     the provider visibility gates, then calls createAgent(input,
//     sender, welcome) where welcome is exactly "the peer claimed
//     agent-welcome-v1", and answers 201 with the AgentSummary.
//   - Service (agent-service.ts:4009-4095): operationId dedupe via
//     the (sender, operationId) key (pending handle for concurrent
//     duplicates, mailbox receipt replay after commit); the owner
//     validates/trims the initial message, creates the record
//     (agent-store.ts:366: id `agent-<uuid>`, newest unshifted to
//     the roster front, workspace mkdir 0700, defaults
//     codex/gpt-6-luna/low/access "full"/preview "No messages
//     yet"/threadId null), prepares the workspace, assigns the
//     requested or starting model (#assignNewAgentModel: explicit
//     provider+model wins, else the starting choice, else fail
//     when a model is needed), ensureThreadId (stable
//     `openbot-thread-<agentId>`), then sends the initial message
//     flagged welcome when welcome=true. A failure after the record
//     exists rolls the agent data back and emits agents-changed —
//     mirrored here (DeleteCreatedAgent + workspace removal + the
//     OnCreated hook).
//
// What this lane ships and does not fabricate:
//
//   - The route, the decoder (route validators above, in UTF-16
//     units like every wire limit here), the insert into
//     projection_agents (+ the initial projection_threads row,
//     mirroring rotateThread), the operation dedupe (the existing
//     AgentExtCreateOperationRegistry: in-process only, exactly the
//     Bun pending/receipt windows minus the durable mailbox receipt
//     this host does not have — a restart forgets committed keys,
//     like the Bun retry window expiring), the welcome delivery
//     through the existing AgentWelcomeDriver (turns.DeliverWelcome:
//     item_type agent_welcome, dedupe claim, queue behind a busy
//     agent) and, for peers that did not claim agent-welcome-v1,
//     the initial message through the optional SendInitial seam
//     (the coordinator wires turns.Driver.SendMessage there; with
//     neither sender wired the agent is created and the initial
//     message is NOT delivered — a documented gap, never a faked
//     turn). The post-create broadcast is the daemon's existing
//     agents-changed emitter via the OnCreated hook: there is no
//     "agent-create-operation" event in the Bun wire, the
//     capability is a request codec.
//   - Model assignment: explicit provider+model win; a lone
//     provider falls back to the Bun descriptor default model for
//     the providers that have one (codex/claude/grok/inception/
//     deepseek/openrouter); otherwise AgentCreateDefaults (the
//     coordinator's host default) and finally the opencode free
//     tier model `opencode/big-pickle` (contracts
//     FREE_TIER_MODEL_IDS) under provider opencode. This host has
//     no endpoint-picker producer in teamapi, so the Bun
//     "starting choice from available endpoints" is replaced by
//     these injectable defaults — never by a validation bypass:
//     the resulting model always passes isAgentModel.
//   - Layout inicial: the Bun create route does not touch the
//     sidebar layout (assignment belongs to saveProfile); a new
//     agent appears in the layout through roster normalization on
//     the extras read paths (live KnownAgentIDs). The optional
//     OnLayoutAssign hook (AgentCreateLayoutAssigner over the
//     extras LayoutStore) runs best-effort after a successful
//     create for coordinators that want the assign persisted; its
//     error never fails a creation that already committed.
//
// Announce rule: WithAgentCreateCapabilities registers the route
// always (honest 400 while Store is nil, mirroring WithTurnRetry)
// and announces agent-create-model, agent-create-operation-v1,
// agent-welcome-v1 and queue-welcome-v1 ONLY with Store AND
// Welcome wired — without a welcome driver the welcome flag could
// never appear, so announcing would advertise a flow that cannot
// happen (welcome_naming.go / queue/lifecycle.go rule). The
// service also satisfies AgentTailCreateProducer, so the
// agent_tail/agent_events gates fire from the same producer.
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

// AgentCreateRoute is POST /v1/agents (isAgentCreateRoute).
const AgentCreateRoute = "/v1/agents"

// Wire limits (INPUT_LIMITS at the pin, UTF-16 units).
const (
	agentCreateNameMaxUTF16        = 80
	agentCreateDescriptionMaxUTF16 = 2_000
	agentCreateMessageMaxUTF16     = 100_000
	agentCreateMaxAgents           = 500 // INPUT_LIMITS.hostAgents
)

const agentCreateNewPreview = "No messages yet" // NEW_AGENT_PREVIEW

// ErrAgentCreateFull marks a creation refused by the roster cap
// (AgentHostLimitError: the Bun store refuses past the agent
// limit). The Bun route surfaces it through the lifecycle failure
// path (500); this host answers the honest 409 instead.
var ErrAgentCreateFull = &Error{Code: "agent_limit_reached", Message: "agent limit reached", Status: http.StatusConflict}

// agentCreateAvatarSeedPattern is AVATAR_SEED_PATTERN.
var agentCreateAvatarSeedPattern = regexp.MustCompile(`^[a-z0-9:-]{1,128}$`)

// agentCreateProviderDefaultModels are the non-empty descriptor
// defaults of agent-providers.ts (the "" defaults carry no model
// to land on; those providers resolve through AgentCreateDefaults).
var agentCreateProviderDefaultModels = map[string]string{
	"codex":      "gpt-6-luna",
	"claude":     "claude-haiku-5-5",
	"grok":       "grok-4.7",
	"inception":  "mercury-3",
	"deepseek":   "deepseek-v4-pro",
	"openrouter": "anthropic/claude-sonnet-5.5",
}

// agentCreateReasoningEfforts is AGENT_REASONING_EFFORTS.
var agentCreateReasoningEfforts = map[string]bool{
	"none": true, "minimal": true, "low": true, "medium": true,
	"high": true, "xhigh": true, "max": true, "ultra": true,
}

// agentCreateAvatarHues is AVATAR_HUES.
var agentCreateAvatarHues = map[int64]bool{
	0: true, 30: true, 55: true, 100: true, 150: true,
	185: true, 215: true, 245: true, 280: true, 320: true,
}

// AgentCreateInput is the decoded creation request (CreateAgentInput
// minus the fields the route decoder never forwards: avatarColor and
// providerAccountId are internal-only in the Bun route).
type AgentCreateInput struct {
	Name            string
	Description     string
	AvatarSeed      string
	AvatarHue       *int64 // nil = JSON null
	InitialMessage  string
	Provider        *string
	Model           *string
	ReasoningEffort *string
	OperationID     string
	HasOperationID  bool
}

// AgentCreateRecord is one agents-projection row to insert.
type AgentCreateRecord struct {
	ID              string
	Name            string
	Description     string
	Provider        string
	Model           string
	ReasoningEffort string
	AvatarSeed      string
	AvatarHue       *int64
	ThreadID        string
	WorkspacePath   string
	UpdatedAt       string
}

// AgentCreateStore is the creation persistence seam. *SQLStore
// implements it (below); tests may substitute a fake.
type AgentCreateStore interface {
	InsertCreatedAgent(ctx context.Context, rec AgentCreateRecord) error
	DeleteCreatedAgent(ctx context.Context, agentID, threadID string) error
	Agent(ctx context.Context, id string) (json.RawMessage, bool, error)
}

// AgentCreateDefaults are the injectable starting-choice fallbacks
// (see the file header). Empty fields fall back to the Bun
// defaults (provider opencode is this host's runnable provider;
// effort "low" is DEFAULT_REASONING_EFFORT).
type AgentCreateDefaults struct {
	Provider        string
	Model           string
	ReasoningEffort string
}

// AgentCreateDeps bundles everything WithAgentCreateCapabilities
// needs. Store and Welcome gate the announcements; both are
// required for any capability to be announced.
type AgentCreateDeps struct {
	Store   AgentCreateStore
	Welcome AgentWelcomeDriver
	// SendInitial delivers the initial message as a normal user
	// turn for peers that did not claim agent-welcome-v1 (the
	// coordinator wires turns.Driver.SendMessage). Optional: with
	// neither sender wired the agent is created undelivered.
	SendInitial func(ctx context.Context, agentID, text string) error
	// OnLayoutAssign, when set, runs best-effort after a successful
	// create (see AgentCreateLayoutAssigner).
	OnLayoutAssign func(agentID string) error
	// OnCreated fires after a successful create (and after a
	// rollback): the daemon wires d.emitAgentsChanged.
	OnCreated func(ctx context.Context, agentID string)
	// AgentsRoot backs workspacePath (<root>/<agentId>) and the
	// 0700 workspace mkdir. Empty derives a relative agents/<id>
	// path and skips the mkdir.
	AgentsRoot string
	Defaults   AgentCreateDefaults
	// Registry is the operation dedupe registry; nil builds a
	// fresh in-process one. Call WithAgentCreateCapabilities once:
	// a second call replaces the handler (and its registry).
	Registry *AgentExtCreateOperationRegistry
}

// AgentCreateService is the creation producer (route handler +
// AgentTailCreateProducer adapter share one implementation).
type AgentCreateService struct {
	store          AgentCreateStore
	welcome        AgentWelcomeDriver
	sendInitial    func(ctx context.Context, agentID, text string) error
	onLayoutAssign func(agentID string) error
	onCreated      func(ctx context.Context, agentID string)
	agentsRoot     string
	defaults       AgentCreateDefaults
	registry       *AgentExtCreateOperationRegistry
}

var _ AgentTailCreateProducer = (*AgentCreateService)(nil)

// NewAgentCreateService builds the producer from its deps.
func NewAgentCreateService(deps AgentCreateDeps) *AgentCreateService {
	registry := deps.Registry
	if registry == nil {
		registry = NewAgentExtCreateOperationRegistry()
	}
	return &AgentCreateService{
		store:          deps.Store,
		welcome:        deps.Welcome,
		sendInitial:    deps.SendInitial,
		onLayoutAssign: deps.OnLayoutAssign,
		onCreated:      deps.OnCreated,
		agentsRoot:     deps.AgentsRoot,
		defaults:       deps.Defaults,
		registry:       registry,
	}
}

// --- decoder (route-agents agentCreate + the operation/model codecs) -------

// agentCreateStringField reads one required-present string field:
// absent reports present=false; a present non-string (null
// included) is invalid.
func agentCreateStringField(raw map[string]json.RawMessage, key string) (string, bool, error) {
	encoded, present := raw[key]
	if !present {
		return "", false, nil
	}
	if len(encoded) == 0 || encoded[0] != '"' {
		return "", true, errInvalid(key + " is invalid.")
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return "", true, errInvalid(key + " is invalid.")
	}
	return value, true, nil
}

// agentCreateRequiredText mirrors requiredCreateText: a string,
// non-blank after trim, within the UTF-16 cap (checked on the raw
// value, like the Bun route).
func agentCreateRequiredText(raw map[string]json.RawMessage, field string, maxUTF16 int) (string, error) {
	value, present, err := agentCreateStringField(raw, field)
	if err != nil {
		return "", errInvalid(field + " is invalid.")
	}
	if !present || strings.TrimSpace(value) == "" || utf16Len(value) > maxUTF16 {
		return "", errInvalid(field + " is invalid.")
	}
	return value, nil
}

// DecodeAgentCreateInput decodes one POST /v1/agents body with the
// Bun route validators (request-helpers agentCreate), the
// create-model codec validators for provider/model/reasoningEffort
// that are present, and the operationId codec
// (DecodeAgentExtCreateOperation). Unknown fields are ignored,
// like the Bun route (it picks the fields it forwards).
func DecodeAgentCreateInput(body json.RawMessage) (AgentCreateInput, error) {
	var raw map[string]json.RawMessage
	if len(body) == 0 || json.Unmarshal(body, &raw) != nil || raw == nil {
		return AgentCreateInput{}, errInvalid("Invalid agent creation request.")
	}
	var in AgentCreateInput
	var err error
	// avatarSeed: required, the seed pattern (non-string invalid).
	seed, present, serr := agentCreateStringField(raw, "avatarSeed")
	if serr != nil || !present || !agentCreateAvatarSeedPattern.MatchString(seed) {
		return AgentCreateInput{}, errInvalid("avatarSeed is invalid.")
	}
	in.AvatarSeed = seed
	// avatarHue: required present, null or one of AVATAR_HUES.
	hueRaw, present := raw["avatarHue"]
	if !present {
		return AgentCreateInput{}, errInvalid("avatarHue is invalid.")
	}
	if string(hueRaw) != "null" {
		var hue float64
		if err := json.Unmarshal(hueRaw, &hue); err != nil || hue != float64(int64(hue)) || !agentCreateAvatarHues[int64(hue)] {
			return AgentCreateInput{}, errInvalid("avatarHue is invalid.")
		}
		value := int64(hue)
		in.AvatarHue = &value
	}
	// description: required string (empty allowed), capped.
	desc, present, serr := agentCreateStringField(raw, "description")
	if serr != nil || !present || utf16Len(desc) > agentCreateDescriptionMaxUTF16 {
		return AgentCreateInput{}, errInvalid("description is invalid.")
	}
	in.Description = desc
	// name / initialMessage: required trimmed text.
	if in.Name, err = agentCreateRequiredText(raw, "name", agentCreateNameMaxUTF16); err != nil {
		return AgentCreateInput{}, err
	}
	if in.InitialMessage, err = agentCreateRequiredText(raw, "initialMessage", agentCreateMessageMaxUTF16); err != nil {
		return AgentCreateInput{}, err
	}
	// provider / model / reasoningEffort: validated when present.
	if value, present, serr := agentCreateStringField(raw, "provider"); serr != nil {
		return AgentCreateInput{}, errInvalid("provider is invalid.")
	} else if present {
		if !agentTurnRetryProviders[value] {
			return AgentCreateInput{}, errInvalid("provider is invalid.")
		}
		in.Provider = &value
	}
	if value, present, serr := agentCreateStringField(raw, "model"); serr != nil {
		return AgentCreateInput{}, errInvalid("model is invalid.")
	} else if present {
		if !IsValidUsageModel(value) {
			return AgentCreateInput{}, errInvalid("model is invalid.")
		}
		in.Model = &value
	}
	if value, present, serr := agentCreateStringField(raw, "reasoningEffort"); serr != nil {
		return AgentCreateInput{}, errInvalid("reasoningEffort is invalid.")
	} else if present {
		if !agentCreateReasoningEfforts[value] {
			return AgentCreateInput{}, errInvalid("reasoningEffort is invalid.")
		}
		in.ReasoningEffort = &value
	}
	// operationId (agent-create-operation-v1 codec).
	opID, hasOp, err := DecodeAgentExtCreateOperation(body)
	if err != nil {
		return AgentCreateInput{}, err
	}
	in.OperationID, in.HasOperationID = opID, hasOp
	return in, nil
}

// --- model resolution (the #assignNewAgentModel starting choice) -----------

func (s *AgentCreateService) resolveModel(in AgentCreateInput) (provider, model, effort string) {
	provider = s.defaults.Provider
	if in.Provider != nil {
		provider = *in.Provider
	}
	if provider == "" {
		provider = "opencode"
	}
	switch {
	case in.Model != nil:
		model = *in.Model
	default:
		if def, ok := agentCreateProviderDefaultModels[provider]; ok && def != "" {
			model = def
		} else if s.defaults.Model != "" {
			model = s.defaults.Model
		} else {
			// The opencode free-tier id the pin itself treats as
			// a real model (FREE_TIER_MODEL_IDS); only reached
			// when neither the input nor the coordinator named
			// a model for this provider.
			model = "opencode/big-pickle"
		}
	}
	effort = s.defaults.ReasoningEffort
	if in.ReasoningEffort != nil {
		effort = *in.ReasoningEffort
	}
	if effort == "" {
		effort = "low"
	}
	return provider, model, effort
}

// --- creation (owner path) --------------------------------------------------

// CreateAgentFull creates one agent from a decoded input and
// answers the stored AgentSummary JSON. welcome is the route's
// peer-claim decision (true only when the peer claimed
// agent-welcome-v1). senderID scopes the operation dedupe key
// (the Bun memberSender id; "" for the local socket / adapter).
func (s *AgentCreateService) CreateAgentFull(ctx context.Context, senderID string, welcome bool, in AgentCreateInput) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.store == nil {
		return nil, errUnsupported("agent creation is not supported by this host")
	}
	// Operation dedupe (agent-create-operation-v1).
	op, committedID, duplicate := s.registry.Begin(senderID, in.OperationID)
	if committedID != "" {
		return s.loadSummary(ctx, committedID)
	}
	if duplicate && op != nil {
		agentID, err := op.Wait(ctx)
		if err != nil {
			if errors.Is(err, ErrAgentExtCreateOperationFailed) {
				// The owner failed and released the claim: the
				// Bun waiter answers the failure only to its own
				// caller; a later retry may own a fresh attempt.
				// This host answers the honest failure (retrying
				// implicitly could double-charge the welcome).
				return nil, &Error{Code: "agent_create_failed", Message: "a concurrent agent creation with this operation id failed", Status: http.StatusConflict}
			}
			return nil, err
		}
		return s.loadSummary(ctx, agentID)
	}
	summary, err := s.createOwned(ctx, welcome, in)
	if err != nil {
		if op != nil {
			op.Fail()
		}
		return nil, err
	}
	if op != nil {
		// Commit under the created id parsed from the summary.
		var head struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(summary, &head)
		op.Complete(head.ID)
	}
	return summary, nil
}

func (s *AgentCreateService) loadSummary(ctx context.Context, agentID string) (json.RawMessage, error) {
	raw, found, err := s.store.Agent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errAgentNotFound()
	}
	return raw, nil
}

// createOwned is the #createAgent body: mkdir, insert, deliver the
// initial message (welcome-flagged or normal), roll back on a
// delivery failure.
func (s *AgentCreateService) createOwned(ctx context.Context, welcome bool, in AgentCreateInput) (json.RawMessage, error) {
	agentID := "agent-" + newUUID()
	threadID := "openbot-thread-" + agentID // stableThreadId
	workspacePath := filepath.Join("agents", agentID)
	if s.agentsRoot != "" {
		workspacePath = filepath.Join(s.agentsRoot, agentID)
		if err := os.MkdirAll(workspacePath, 0o700); err != nil {
			return nil, fmt.Errorf("agent_create: workspace: %w", err)
		}
	}
	provider, model, effort := s.resolveModel(in)
	rec := AgentCreateRecord{
		ID:              agentID,
		Name:            strings.TrimSpace(in.Name),
		Description:     strings.TrimSpace(in.Description),
		Provider:        provider,
		Model:           model,
		ReasoningEffort: effort,
		AvatarSeed:      in.AvatarSeed,
		AvatarHue:       in.AvatarHue,
		ThreadID:        threadID,
		WorkspacePath:   workspacePath,
		UpdatedAt:       nowRFC3339Millis(),
	}
	rollback := func(cause error) (json.RawMessage, error) {
		_ = s.store.DeleteCreatedAgent(ctx, agentID, threadID)
		if s.agentsRoot != "" {
			_ = os.RemoveAll(workspacePath)
		}
		if s.onCreated != nil {
			s.onCreated(ctx, agentID)
		}
		return nil, cause
	}
	if err := s.store.InsertCreatedAgent(ctx, rec); err != nil {
		if s.agentsRoot != "" {
			_ = os.RemoveAll(workspacePath)
		}
		return nil, err
	}
	text := strings.TrimSpace(in.InitialMessage)
	var derr error
	switch {
	case welcome && s.welcome != nil:
		_, _, derr = s.welcome.DeliverWelcome(ctx, agentID, text)
	case s.sendInitial != nil:
		derr = s.sendInitial(ctx, agentID, text)
	default:
		// No sender wired: the agent exists, the initial message
		// is undelivered (documented gap — the coordinator wires
		// the turns driver as Welcome and/or SendInitial).
	}
	if derr != nil {
		return rollback(fmt.Errorf("agent_create: deliver initial message: %w", derr))
	}
	if s.onLayoutAssign != nil {
		// Best-effort: the roster row is the source of truth and
		// the layout read paths normalize from it (see header).
		_ = s.onLayoutAssign(agentID)
	}
	if s.onCreated != nil {
		s.onCreated(ctx, agentID)
	}
	return s.loadSummary(ctx, agentID)
}

// CreateAgent implements AgentTailCreateProducer for the
// agent_tail/agent_events gates. The seam carries no peer, so the
// welcome decision cannot be the peer-claim one: the initial
// message is delivered welcome-flagged when a welcome driver is
// wired (internal creation is the first-run/profile flow), else
// through SendInitial when wired. The HTTP handler above is the
// authoritative peer-claim path.
func (s *AgentCreateService) CreateAgent(ctx context.Context, in AgentTailCreateAgentInput) (string, error) {
	decoded, err := DecodeAgentCreateInput(in.RawBody)
	if err != nil {
		return "", err
	}
	if in.OperationPresent && decoded.OperationID == "" {
		decoded.OperationID, decoded.HasOperationID = in.OperationID, true
	}
	summary, err := s.CreateAgentFull(ctx, "", s.welcome != nil, decoded)
	if err != nil {
		return "", err
	}
	var head struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(summary, &head); err != nil || head.ID == "" {
		return "", fmt.Errorf("agent_create: created summary without id")
	}
	return head.ID, nil
}

// --- route ------------------------------------------------------------------

// AgentCreateLayoutAssigner builds the best-effort layout hook
// over the extras LayoutStore (an unassigned assign, the initial
// placement). It needs the roster predicates the daemon already
// wires on the extras service (AgentExists / KnownAgentIDs).
func AgentCreateLayoutAssigner(layout *extras.LayoutStore, exists func(string) bool, known func() []string) func(agentID string) error {
	if layout == nil {
		return nil
	}
	return func(agentID string) error {
		_, err := layout.Mutate(extras.SidebarLayoutAction{Type: "assign", AgentID: agentID}, exists, knownIDs(known))
		return err
	}
}

func knownIDs(known func() []string) []string {
	if known == nil {
		return nil
	}
	return known()
}

// agentCreateHandler serves POST /v1/agents (201 + AgentSummary).
func (s *AgentCreateService) agentCreateHandler() Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		in, err := DecodeAgentCreateInput(req.Body)
		if err != nil {
			return Result{}, err
		}
		// route-agents.ts:260: welcome exactly when the peer
		// claimed agent-welcome-v1 (a nil claim list is the local
		// socket, which passes by the welcomePeerAllows precedent).
		welcome := queueHoldPeerHas(req.Peer, AgentWelcomeCapability)
		summary, err := s.CreateAgentFull(ctx, req.Peer.MemberID, welcome, in)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusCreated, Body: summary}, nil
	}
}

// WithAgentCreateCapabilities registers POST /v1/agents and
// announces agent-create-model, agent-create-operation-v1,
// agent-welcome-v1 and queue-welcome-v1 ONLY with Store and
// Welcome both wired (see the file header). It returns the
// capability names this call announced. Call once at startup,
// after WithWelcomeNaming (the welcome projections it gates).
func (r *Router) WithAgentCreateCapabilities(deps AgentCreateDeps) []string {
	svc := NewAgentCreateService(deps)
	r.mu.Lock()
	defer r.mu.Unlock()
	refs := []RouteRef{{Method: "POST", Path: AgentCreateRoute}}
	r.ensureCapabilityDefLocked(AgentCreateModelCapability, refs)
	r.ensureCapabilityDefLocked(AgentExtCreateOperationCapability, refs)
	r.ensureWelcomeNamingDef(AgentWelcomeCapability)
	r.ensureWelcomeNamingDef(QueueWelcomeCapability)
	// Upsert the create route (append, or replace in place).
	replaced := false
	for i := range r.routes {
		if r.routes[i].Method == "POST" && r.routes[i].Pattern == AgentCreateRoute {
			r.routes[i].Handler = svc.agentCreateHandler()
			r.routes[i].Capability = AgentCreateModelCapability
			replaced = true
			break
		}
	}
	if !replaced {
		r.routes = append(r.routes, Route{
			Method:     "POST",
			Pattern:    AgentCreateRoute,
			Capability: AgentCreateModelCapability,
			Handler:    svc.agentCreateHandler(),
		})
	}
	if deps.Store == nil || deps.Welcome == nil {
		return nil
	}
	announced := []string{}
	for _, name := range []string{
		AgentCreateModelCapability,
		AgentExtCreateOperationCapability,
		AgentWelcomeCapability,
		QueueWelcomeCapability,
	} {
		r.setAnnouncedLocked(name)
		announced = append(announced, name)
	}
	return announced
}

// --- SQLStore verbs -----------------------------------------------------------

// agentCreateAgentJSON is the projection_agents.agent_json shape
// (the AgentSummary fields the contract validator requires; the
// optional fields stay absent on a fresh record, like the Bun
// #createRecord output after ensureThreadId).
type agentCreateAgentJSON struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	Title           string  `json:"title"`
	Description     string  `json:"description"`
	Notifications   bool    `json:"notifications"`
	Provider        string  `json:"provider"`
	Model           string  `json:"model"`
	ReasoningEffort string  `json:"reasoningEffort"`
	Access          string  `json:"access"`
	ComputerUse     bool    `json:"computerUse"`
	ThreadID        *string `json:"threadId"`
	WorkspacePath   string  `json:"workspacePath"`
	Preview         string  `json:"preview"`
	UpdatedAt       *string `json:"updatedAt"`
	AvatarSeed      string  `json:"avatarSeed"`
	AvatarHue       *int64  `json:"avatarHue"`
	AvatarURL       *string `json:"avatarUrl"`
}

// InsertCreatedAgent inserts one agent row (newest first:
// sort_order one below the current minimum, mirroring the Bun
// unshift) plus its initial projection_threads row when that
// table exists, in one transaction. The roster cap is enforced
// inside the transaction. All values are parameters.
func (s *SQLStore) InsertCreatedAgent(ctx context.Context, rec AgentCreateRecord) error {
	if s == nil || s.db == nil {
		return errUnsupported("agent creation store unavailable")
	}
	if !s.tableExists(ctx, "projection_agents") {
		return fmt.Errorf("agent_create: projection_agents table missing")
	}
	hasThreads := s.tableExists(ctx, "projection_threads")
	summary := agentCreateAgentJSON{
		ID:              rec.ID,
		Name:            rec.Name,
		Title:           "",
		Description:     rec.Description,
		Notifications:   true,
		Provider:        rec.Provider,
		Model:           rec.Model,
		ReasoningEffort: rec.ReasoningEffort,
		Access:          "full",
		ComputerUse:     true,
		WorkspacePath:   rec.WorkspacePath,
		Preview:         agentCreateNewPreview,
		AvatarSeed:      rec.AvatarSeed,
		AvatarHue:       rec.AvatarHue,
	}
	if rec.ThreadID != "" {
		threadID := rec.ThreadID
		summary.ThreadID = &threadID
	}
	if rec.UpdatedAt != "" {
		updatedAt := rec.UpdatedAt
		summary.UpdatedAt = &updatedAt
	}
	agentJSON, err := json.Marshal(summary)
	if err != nil {
		return fmt.Errorf("agent_create: marshal agent summary: %w", err)
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var count, minSort int64
	row := tx.QueryRowContext(ctx, "SELECT COUNT(*), COALESCE(MIN(sort_order), 1) FROM projection_agents")
	if err := row.Scan(&count, &minSort); err != nil {
		return fmt.Errorf("agent_create: count agents: %w", err)
	}
	if count >= agentCreateMaxAgents {
		return ErrAgentCreateFull
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.ThreadID, rec.Model, rec.UpdatedAt, string(agentJSON), minSort-1); err != nil {
		return fmt.Errorf("agent_create: insert agent: %w", err)
	}
	if hasThreads && rec.ThreadID != "" {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO projection_threads
			   (thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
			 VALUES (?, ?, ?, NULL, ?, ?, 0)`,
			rec.ThreadID, rec.ID, rec.Name, rec.UpdatedAt, rec.UpdatedAt); err != nil {
			return fmt.Errorf("agent_create: insert thread: %w", err)
		}
	}
	return tx.Commit()
}

// DeleteCreatedAgent removes a just-created agent row (and its
// initial thread row/messages) — the rollback half of a failed
// creation, mirroring the Bun deleteData after a failed
// #createAgent. Best-effort per statement: a missing table reads
// as already gone.
func (s *SQLStore) DeleteCreatedAgent(ctx context.Context, agentID, threadID string) error {
	if s == nil || s.db == nil {
		return errUnsupported("agent creation store unavailable")
	}
	if threadID != "" && s.tableExists(ctx, "projection_thread_messages") {
		_, _ = s.db.Exec(ctx, "DELETE FROM projection_thread_messages WHERE thread_id = ?", threadID)
	}
	if threadID != "" && s.tableExists(ctx, "projection_threads") {
		_, _ = s.db.Exec(ctx, "DELETE FROM projection_threads WHERE thread_id = ? AND agent_id = ?", threadID, agentID)
	}
	_, err := s.db.Exec(ctx, "DELETE FROM projection_agents WHERE agent_id = ?", agentID)
	if isNoSuchTable(err) {
		return nil
	}
	return err
}
