// Routes for agent-backup-models-v1 (+ agent-backup-model-effort-v1),
// agent-speed-v1, agent-fast-mode-v1 and agent-notification-levels-v1
// (agent_settings2.go is the persistence layer), attached by
// WithAgentSettings2 (the WithAgentMemories / WithAgentTaskLimit
// pattern: append routes, ensure the manifest entry idempotently,
// announce only with a complete producer).
//
// Wire shapes follow the pinned contracts:
//
//   - backup-models (agent-backup-models-v1.ts): POST
//     /v1/admin/agents/backup-models {agentId} and .../update
//     {agentId, backupModels} -> {backupModels, usageLimitReturn}.
//     Admin-only (Bun requireAdmin).
//   - fast-mode (agent-fast-mode-v1.ts): POST /v1/agent-fast-mode/models
//     {} -> {models:[{provider,id,fastServiceTier}]}, .../agent-fast-mode
//     {agentId} -> {fastMode}, .../update {agentId, fastMode} -> {fastMode}.
//     Read is a member route (Bun "view"); update is Admin (Bun
//     "manage", mapped to server admin like agent-memories inclusion).
//   - speed (agent-speed-v1.ts): same shapes with {speed} and models
//     that may carry ultrafastServiceTier.
//   - notification levels (agent-notification-levels-v1.ts): POST
//     /v1/agent-notification-levels {} -> snapshot, .../set
//     {agentId, level} -> snapshot, .../server {level} -> snapshot.
//     Member routes scoped to the requesting member (req.Member,
//     "owner" for the local socket).
//
// Announce policy (announce only with route + producer + test):
//   - agent-backup-models-v1 and agent-backup-model-effort-v1 are
//     announced together when the agent_json store is wired: the
//     producer persists backup order including reasoningEffort and
//     round-trips it (the Bun keepSavedEfforts path exists only for
//     clients that did not negotiate the effort capability).
//   - agent-speed-v1 and agent-fast-mode-v1 are announced with the
//     same store (settings read/update are fully produced; the
//     models lists serve the catalog seam, honest empty lists while
//     no seam is wired — the providers lane owns the real tiers).
//   - agent-notification-levels-v1 is announced when the preference
//     file store is wired. Mutations fire OnNotificationLevelsChanged
//     (the coordinator wires it to the bridge
//     `agent-notification-levels-changed` broadcast, the
//     memory-changes pattern); the REST snapshot is complete without
//     the hook.
//
// Unattached honesty: WithAgentSettings2 always appends the routes;
// with a nil store (or no levels path) the affected handlers answer
// an honest 400 `unsupported` and nothing is announced — the same
// shape the dispatcher gives a declared route with no producer.
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
)

// Capability names (the pinned *-v1 contracts).
const (
	AgentBackupModelsCapability       = "agent-backup-models-v1"
	AgentBackupModelEffortCapability  = "agent-backup-model-effort-v1"
	AgentSpeedCapability              = "agent-speed-v1"
	AgentFastModeCapability           = "agent-fast-mode-v1"
	AgentNotificationLevelsCapability = "agent-notification-levels-v1"
)

// AgentSettings2Deps is everything the agent_settings2 routes need.
//
//   - Agents answers agent existence (notification-levels set).
//   - Model is the agent_json store (backup models + fast/speed
//     flags). *SQLStore in production.
//   - Dir is userData (the notification-levels preference file lives
//     there under its Bun name); LevelsPath overrides it (tests).
//   - FastModels is the optional models-catalog seam; nil serves
//     honest empty model lists.
//   - OnNotificationLevelsChanged, when set, fires after a
//     successful notification-levels mutation with the fresh
//     (hidden-filtered) snapshot.
type AgentSettings2Deps struct {
	Agents                      Store
	Model                       AgentBackupModelsStore
	Dir                         string
	LevelsPath                  string
	FastModels                  AgentFastModelsFunc
	OnNotificationLevelsChanged func(snapshot AgentNotificationLevelsSnapshot)
}

// WithAgentSettings2 appends the agent_settings2 routes (always:
// unwired surfaces answer an honest 400) and announces each
// capability whose producer is complete. Call it once at startup.
// It returns the capability names it announced, for the daemon to
// log.
func (r *Router) WithAgentSettings2(deps AgentSettings2Deps) []string {
	svc := &agentSettings2Service{deps: deps}
	if deps.LevelsPath != "" {
		svc.levels = &AgentNotificationLevelsStore{Path: deps.LevelsPath}
	} else if deps.Dir != "" {
		svc.levels = &AgentNotificationLevelsStore{Path: filepath.Join(deps.Dir, AgentNotificationLevelsFile)}
	}
	routes := []Route{
		{Method: "POST", Pattern: "/v1/admin/agents/backup-models", Capability: AgentBackupModelsCapability, Handler: svc.backupRead, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/backup-models/update", Capability: AgentBackupModelsCapability, Handler: svc.backupUpdate, Admin: true},
		{Method: "POST", Pattern: "/v1/agent-fast-mode/models", Capability: AgentFastModeCapability, Handler: svc.fastModels},
		{Method: "POST", Pattern: "/v1/agent-fast-mode", Capability: AgentFastModeCapability, Handler: svc.fastRead},
		{Method: "POST", Pattern: "/v1/agent-fast-mode/update", Capability: AgentFastModeCapability, Handler: svc.fastUpdate, Admin: true},
		{Method: "POST", Pattern: "/v1/agent-speed/models", Capability: AgentSpeedCapability, Handler: svc.speedModels},
		{Method: "POST", Pattern: "/v1/agent-speed", Capability: AgentSpeedCapability, Handler: svc.speedRead},
		{Method: "POST", Pattern: "/v1/agent-speed/update", Capability: AgentSpeedCapability, Handler: svc.speedUpdate, Admin: true},
		{Method: "POST", Pattern: "/v1/agent-notification-levels", Capability: AgentNotificationLevelsCapability, Handler: svc.notificationRead},
		{Method: "POST", Pattern: "/v1/agent-notification-levels/set", Capability: AgentNotificationLevelsCapability, Handler: svc.notificationSet},
		{Method: "POST", Pattern: "/v1/agent-notification-levels/server", Capability: AgentNotificationLevelsCapability, Handler: svc.notificationServer},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	backupRefs := routeRefsOf(routes[:2])
	r.ensureCapabilityDefLocked(AgentBackupModelsCapability, backupRefs)
	r.ensureCapabilityDefLocked(AgentBackupModelEffortCapability, backupRefs)
	r.ensureCapabilityDefLocked(AgentFastModeCapability, routeRefsOf(routes[2:5]))
	r.ensureCapabilityDefLocked(AgentSpeedCapability, routeRefsOf(routes[5:8]))
	r.ensureCapabilityDefLocked(AgentNotificationLevelsCapability, routeRefsOf(routes[8:]))
	announced := []string{}
	if deps.Model != nil {
		r.setAnnouncedLocked(AgentBackupModelsCapability)
		r.setAnnouncedLocked(AgentBackupModelEffortCapability)
		r.setAnnouncedLocked(AgentSpeedCapability)
		r.setAnnouncedLocked(AgentFastModeCapability)
		announced = append(announced,
			AgentBackupModelsCapability, AgentBackupModelEffortCapability,
			AgentSpeedCapability, AgentFastModeCapability)
	}
	if svc.levels != nil && deps.Agents != nil {
		r.setAnnouncedLocked(AgentNotificationLevelsCapability)
		announced = append(announced, AgentNotificationLevelsCapability)
	}
	return announced
}

type agentSettings2Service struct {
	deps   AgentSettings2Deps
	levels *AgentNotificationLevelsStore
}

func errAgentSettings2Unsupported() error {
	return errUnsupported("Agent settings are not supported by this connection.")
}

func (s *agentSettings2Service) requireModel() error {
	if s.deps.Model == nil {
		return errAgentSettings2Unsupported()
	}
	return nil
}

func (s *agentSettings2Service) requireLevels() error {
	if s.levels == nil {
		return errAgentSettings2Unsupported()
	}
	return nil
}

// mapAgentSettings2Err maps store errors onto dispatcher errors.
func mapAgentSettings2Err(err error) error {
	if errors.Is(err, ErrAgentNotFound) {
		return errAgentNotFound()
	}
	return err
}

// checkAgentSettings2Hidden refuses a hidden agent addressed by a
// route the dispatcher's body check does not cover (Bun
// requireVisibleBodyAgent parity).
func checkAgentSettings2Hidden(req Request, agentID string) error {
	if req.HiddenAgents[agentID] {
		return errAgentNotFound()
	}
	return nil
}

// notificationLevelsKey is the member whose levels a request reads
// and writes: the authenticated member id, or "owner" for the local
// socket (the Bun OWNER_NOTIFICATION_KEY).
func notificationLevelsKey(req Request) string {
	if req.Member != "" {
		return req.Member
	}
	return agentNotificationLevelsOwnerKey
}

func (s *agentSettings2Service) notifyLevelsChanged(snapshot AgentNotificationLevelsSnapshot) {
	if s.deps.OnNotificationLevelsChanged != nil {
		s.deps.OnNotificationLevelsChanged(snapshot)
	}
}

// --- decoders -----------------------------------------------------------------

// decodeNullableNotificationLevel extracts a level field: null
// (clear) or one of AgentNotificationLevelValues.
func decodeNullableNotificationLevel(raw map[string]json.RawMessage, key string) (*string, error) {
	if string(raw[key]) == "null" {
		return nil, nil
	}
	value, err := decodeRawString(raw, key)
	if err != nil {
		return nil, err
	}
	if !IsValidAgentNotificationLevel(value) {
		return nil, errInvalid(key + " is invalid")
	}
	return &value, nil
}

// decodeBackupModelsValue decodes the update body's backupModels
// field: null clears (nil), otherwise {automatic, order} with at
// most AgentBackupModelLimit choices, each
// {provider, model, providerAccountId?, reasoningEffort?} validated
// by the codec regexes and the effort enum (400 on any violation).
func decodeBackupModelsValue(encoded json.RawMessage) (*AgentBackupModels, error) {
	if string(encoded) == "null" {
		return nil, nil
	}
	raw, err := decodeExactBody(encoded, "automatic", "order")
	if err != nil {
		return nil, errInvalid("backupModels is invalid")
	}
	automatic, err := decodeBoolField(raw, "automatic")
	if err != nil {
		return nil, errInvalid("backupModels is invalid")
	}
	var rawOrder []json.RawMessage
	if err := json.Unmarshal(raw["order"], &rawOrder); err != nil || rawOrder == nil {
		return nil, errInvalid("backupModels is invalid")
	}
	if len(rawOrder) > AgentBackupModelLimit {
		return nil, errInvalid("backupModels is invalid")
	}
	backup := &AgentBackupModels{
		Automatic: automatic,
		Order:     make([]AgentBackupModelChoice, 0, len(rawOrder)),
	}
	for _, rawChoice := range rawOrder {
		choiceRaw, err := decodeAdminBody(rawChoice,
			[]string{"provider", "model"},
			[]string{"providerAccountId", "reasoningEffort"})
		if err != nil {
			return nil, errInvalid("backupModels is invalid")
		}
		provider, err := decodeRawString(choiceRaw, "provider")
		if err != nil {
			return nil, errInvalid("backupModels is invalid")
		}
		model, err := decodeRawString(choiceRaw, "model")
		if err != nil {
			return nil, errInvalid("backupModels is invalid")
		}
		choice := AgentBackupModelChoice{Provider: provider, Model: model}
		if _, ok := choiceRaw["providerAccountId"]; ok {
			account, err := decodeRawString(choiceRaw, "providerAccountId")
			if err != nil || !IsValidProviderAccountID(account) {
				return nil, errInvalid("backupModels is invalid")
			}
			choice.ProviderAccountID = &account
		}
		if _, ok := choiceRaw["reasoningEffort"]; ok {
			effort, err := decodeRawString(choiceRaw, "reasoningEffort")
			if err != nil || !IsAgentReasoningEffort(effort) {
				return nil, errInvalid("backupModels is invalid")
			}
			choice.ReasoningEffort = &effort
		}
		if !IsValidAgentBackupModelChoice(choice) {
			return nil, errInvalid("backupModels is invalid")
		}
		backup.Order = append(backup.Order, choice)
	}
	return backup, nil
}

// --- wire shapes --------------------------------------------------------------

type agentBackupModelsWire struct {
	BackupModels     *AgentBackupModels     `json:"backupModels"`
	UsageLimitReturn *AgentUsageLimitReturn `json:"usageLimitReturn"`
}

type agentFastModeWire struct {
	FastMode *bool `json:"fastMode"`
}

type agentSpeedWire struct {
	Speed *string `json:"speed"`
}

type agentFastModelsWire struct {
	Models []AgentFastModel `json:"models"`
}

func (s *agentSettings2Service) backupWire(ctx context.Context, agentID string) (agentBackupModelsWire, error) {
	backup, ret, found, err := s.deps.Model.AgentBackupModelsConfig(ctx, agentID)
	if err != nil {
		return agentBackupModelsWire{}, mapAgentSettings2Err(err)
	}
	if !found {
		return agentBackupModelsWire{}, errAgentNotFound()
	}
	return agentBackupModelsWire{BackupModels: backup, UsageLimitReturn: ret}, nil
}

// --- agent-backup-models-v1 ---------------------------------------------------

// backupRead serves POST /v1/admin/agents/backup-models {agentId} ->
// {backupModels, usageLimitReturn}.
func (s *agentSettings2Service) backupRead(ctx context.Context, req Request) (Result, error) {
	if err := s.requireModel(); err != nil {
		return Result{}, err
	}
	agentID, err := decodeAgentID(req.Body)
	if err != nil {
		return Result{}, err
	}
	if err := checkContractAgentID(agentID); err != nil {
		return Result{}, err
	}
	wire, err := s.backupWire(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: wire}, nil
}

// backupUpdate serves POST /v1/admin/agents/backup-models/update
// {agentId, backupModels} -> the fresh settings. A null backupModels
// deletes the key; the usageLimitReturn is re-read, never written
// here (only the turn lane writes it).
func (s *agentSettings2Service) backupUpdate(ctx context.Context, req Request) (Result, error) {
	if err := s.requireModel(); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "agentId", "backupModels")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	if err := checkContractAgentID(agentID); err != nil {
		return Result{}, err
	}
	backup, err := decodeBackupModelsValue(raw["backupModels"])
	if err != nil {
		return Result{}, err
	}
	if err := s.deps.Model.SetAgentBackupModelsConfig(ctx, agentID, backup); err != nil {
		return Result{}, mapAgentSettings2Err(err)
	}
	wire, err := s.backupWire(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: wire}, nil
}

// --- agent-fast-mode-v1 / agent-speed-v1 ---------------------------------------

// fastFlags reads the persisted flags for the read/update answers.
func (s *agentSettings2Service) fastFlags(ctx context.Context, agentID string) (fastMode *bool, ultrafast *bool, err error) {
	fastMode, ultrafast, found, err := s.deps.Model.AgentFastModeFlags(ctx, agentID)
	if err != nil {
		return nil, nil, mapAgentSettings2Err(err)
	}
	if !found {
		return nil, nil, errAgentNotFound()
	}
	return fastMode, ultrafast, nil
}

func ultrafastValue(ultrafast *bool) bool {
	return ultrafast != nil && *ultrafast
}

// fastRead serves POST /v1/agent-fast-mode {agentId} -> {fastMode}.
// The ultrafast flag is not exposed here (the Bun fastMode()
// projection returns fastMode only).
func (s *agentSettings2Service) fastRead(ctx context.Context, req Request) (Result, error) {
	if err := s.requireModel(); err != nil {
		return Result{}, err
	}
	agentID, err := decodeAgentID(req.Body)
	if err != nil {
		return Result{}, err
	}
	if err := checkContractAgentID(agentID); err != nil {
		return Result{}, err
	}
	if err := checkAgentSettings2Hidden(req, agentID); err != nil {
		return Result{}, err
	}
	fastMode, _, err := s.fastFlags(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: agentFastModeWire{FastMode: fastMode}}, nil
}

// fastUpdate serves POST /v1/agent-fast-mode/update {agentId,
// fastMode} -> {fastMode}. The team route never carries ultrafast
// input, so the write clears it (Bun routeAgentFastMode drops the
// field before updateFastMode).
func (s *agentSettings2Service) fastUpdate(ctx context.Context, req Request) (Result, error) {
	if err := s.requireModel(); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "agentId", "fastMode")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	if err := checkContractAgentID(agentID); err != nil {
		return Result{}, err
	}
	fastMode, err := decodeBoolField(raw, "fastMode")
	if err != nil {
		return Result{}, errInvalid("fastMode must be a boolean")
	}
	if err := checkAgentSettings2Hidden(req, agentID); err != nil {
		return Result{}, err
	}
	if err := s.deps.Model.SetAgentFastModeFlags(ctx, agentID, fastMode, false); err != nil {
		return Result{}, mapAgentSettings2Err(err)
	}
	stored, _, err := s.fastFlags(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: agentFastModeWire{FastMode: stored}}, nil
}

// speedRead serves POST /v1/agent-speed {agentId} -> {speed}.
func (s *agentSettings2Service) speedRead(ctx context.Context, req Request) (Result, error) {
	if err := s.requireModel(); err != nil {
		return Result{}, err
	}
	agentID, err := decodeAgentID(req.Body)
	if err != nil {
		return Result{}, err
	}
	if err := checkContractAgentID(agentID); err != nil {
		return Result{}, err
	}
	if err := checkAgentSettings2Hidden(req, agentID); err != nil {
		return Result{}, err
	}
	fastMode, ultrafast, err := s.fastFlags(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: agentSpeedWire{Speed: AgentSpeedOf(fastMode, ultrafastValue(ultrafast))}}, nil
}

// speedUpdate serves POST /v1/agent-speed/update {agentId, speed} ->
// {speed}. The speed maps to fastMode/ultrafast flags
// (agentFastModeSettings) and persists through the same write as
// fast-mode.
func (s *agentSettings2Service) speedUpdate(ctx context.Context, req Request) (Result, error) {
	if err := s.requireModel(); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "agentId", "speed")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	if err := checkContractAgentID(agentID); err != nil {
		return Result{}, err
	}
	speed, err := decodeRawString(raw, "speed")
	if err != nil {
		return Result{}, errInvalid("speed is invalid")
	}
	fastMode, ultrafast, ok := AgentFastModeOf(speed)
	if !ok {
		return Result{}, errInvalid("speed is invalid")
	}
	if err := checkAgentSettings2Hidden(req, agentID); err != nil {
		return Result{}, err
	}
	if err := s.deps.Model.SetAgentFastModeFlags(ctx, agentID, fastMode, ultrafast); err != nil {
		return Result{}, mapAgentSettings2Err(err)
	}
	storedFast, storedUltra, err := s.fastFlags(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: agentSpeedWire{Speed: AgentSpeedOf(storedFast, ultrafastValue(storedUltra))}}, nil
}

// fastModelsList serves the models routes: the catalog seam
// sanitized per route (fast excludes "claude" and never carries
// ultrafastServiceTier; speed keeps both). With no producer wired
// the list is honestly empty (the Bun answer when no model offers
// a fast tier); with nothing wired at all it is the unattached 400.
func (s *agentSettings2Service) fastModelsList(ctx context.Context, includeUltrafast bool, excludeClaude bool) (Result, error) {
	if s.deps.Model == nil && s.deps.FastModels == nil {
		return Result{}, errAgentSettings2Unsupported()
	}
	models := []AgentFastModel(nil)
	if s.deps.FastModels != nil {
		catalog, err := s.deps.FastModels(ctx)
		if err != nil {
			return Result{}, err
		}
		models = catalog
	}
	return Result{Status: http.StatusOK, Body: agentFastModelsWire{
		Models: sanitizeAgentFastModels(models, includeUltrafast, excludeClaude),
	}}, nil
}

// fastModels serves POST /v1/agent-fast-mode/models {} -> {models}.
func (s *agentSettings2Service) fastModels(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	return s.fastModelsList(ctx, false, true)
}

// speedModels serves POST /v1/agent-speed/models {} -> {models}.
func (s *agentSettings2Service) speedModels(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	return s.fastModelsList(ctx, true, false)
}

// --- agent-notification-levels-v1 ---------------------------------------------

// notificationRead serves POST /v1/agent-notification-levels {} ->
// the requesting member's snapshot.
func (s *agentSettings2Service) notificationRead(ctx context.Context, req Request) (Result, error) {
	if err := s.requireLevels(); err != nil {
		return Result{}, err
	}
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	snapshot := s.levels.Snapshot(notificationLevelsKey(req), req.HiddenAgents)
	return Result{Status: http.StatusOK, Body: snapshot}, nil
}

// notificationSet serves POST /v1/agent-notification-levels/set
// {agentId, level} -> the fresh snapshot. A null level deletes the
// entry. Order mirrors the Bun route: shape (400), visible-agent
// and existence (404), then the write.
func (s *agentSettings2Service) notificationSet(ctx context.Context, req Request) (Result, error) {
	if err := s.requireLevels(); err != nil {
		return Result{}, err
	}
	if s.deps.Agents == nil {
		return Result{}, errAgentSettings2Unsupported()
	}
	raw, err := decodeExactBody(req.Body, "agentId", "level")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	if err := checkContractAgentID(agentID); err != nil {
		return Result{}, err
	}
	level, err := decodeNullableNotificationLevel(raw, "level")
	if err != nil {
		return Result{}, err
	}
	if err := checkAgentSettings2Hidden(req, agentID); err != nil {
		return Result{}, err
	}
	_, found, err := s.deps.Agents.Agent(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	if !found {
		return Result{}, errAgentNotFound()
	}
	key := notificationLevelsKey(req)
	if _, err := s.levels.SetAgentNotificationLevel(key, agentID, level); err != nil {
		return Result{}, err
	}
	snapshot := s.levels.Snapshot(key, req.HiddenAgents)
	s.notifyLevelsChanged(snapshot)
	return Result{Status: http.StatusOK, Body: snapshot}, nil
}

// notificationServer serves POST /v1/agent-notification-levels/server
// {level} -> the fresh snapshot.
func (s *agentSettings2Service) notificationServer(ctx context.Context, req Request) (Result, error) {
	if err := s.requireLevels(); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "level")
	if err != nil {
		return Result{}, err
	}
	level, err := decodeNullableNotificationLevel(raw, "level")
	if err != nil {
		return Result{}, err
	}
	key := notificationLevelsKey(req)
	if _, err := s.levels.SetServerNotificationLevel(key, level); err != nil {
		return Result{}, err
	}
	snapshot := s.levels.Snapshot(key, req.HiddenAgents)
	s.notifyLevelsChanged(snapshot)
	return Result{Status: http.StatusOK, Body: snapshot}, nil
}
