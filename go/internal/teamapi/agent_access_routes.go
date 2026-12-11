// Routes for the remaining agent-settings cluster
// (agent_access_defaults.go is the persistence layer), attached by
// WithAgentAccessDefaults (the WithAgentTaskLimit pattern: append
// routes, ensure the manifest entry idempotently, announce only
// with a complete producer):
//
//   - agent-access-v1: POST /v1/agent-access {} -> snapshot and
//     /v1/agent-access/set {revision, everyone, roles} -> snapshot.
//     Read is a member route; the snapshot's everyone/roles halves
//     ride only for admin peers (or the local socket) — a plain
//     member reads revision+mine. Set is Admin and optimistic: a
//     stale revision answers 409 and changes nothing.
//   - agent-defaults-v1: POST /v1/admin/agents/defaults {} -> the
//     overview, .../update (partial) -> overview, .../choice
//     {agentIds, setting, choice} -> overview. Admin-only.
//   - agent-new-chat-v1: POST /v1/admin/agents/new-chat {agentId} ->
//     {allowNewChat} and .../update {agentId, allowNewChat} -> same.
//     The read answers the EFFECTIVE value (own ?? host default),
//     the update writes the own flag. Admin-only.
//   - agent-plan-card-v1: same shapes with {quickAcknowledgement}.
//   - agent-host-settings-v1: POST /v1/admin/agents/host-settings
//     {agentId} -> {computerUse, allowAutomation, busyMessageMode,
//     defaultBusyMessageMode} and .../update (partial, busyMessageMode
//     nullable) -> same. allowAutomation is effective; busyMessageMode
//     is the own nullable value; defaultBusyMessageMode is the host
//     busy default from the defaults file.
//   - agent-admin-v1: POST /v1/admin/agents/settings {agentId} ->
//     {access, autoApprove, autoApproveLocked} and .../update
//     ({access?, autoApprove?}, at least one required) -> same.
//   - agent-pending-runtime-v1: POST /v1/agent-pending-runtime/update
//     {agentId, provider?, model?, reasoningEffort?,
//     providerAccountId?} -> {}. Member route (Bun: not under /admin/).
//     Partial fields merge over the stored pendingRuntime; the merged
//     runtime must be complete and persist-valid or the answer is 400
//     and nothing is written. The turn lane applies the pending
//     runtime at the next turn; this surface only persists it.
//   - agent-model-inputs-v1: POST /v1/agent-model-inputs/list {} ->
//     {models}. Served from the catalog seam; unwired it answers an
//     honest empty list and stays unannounced (providers lane owns
//     the catalog). Member route.
//   - agent-update-v1: POST /v1/admin/agents/update-marketplace
//     {agentId, listingId, timezone} -> {agentId, name}. Gated on the
//     marketplace updater seam exactly like the Bun route without the
//     marketplaceAgents service: unwired it answers an honest 400
//     `unsupported` and stays unannounced.
//
// Announce policy (announce only with route + producer + test):
// new-chat/plan-card/host-settings/admin/pending-runtime announce
// with the per-agent settings store; defaults announces with the
// store plus a defaults file; access announces with its file store;
// model-inputs and update-marketplace announce only with their
// seams. WithAgentAccessDefaults always appends the routes when any
// producer is wired (unwired surfaces answer honest 400s); with no
// producer at all it is a no-op.
//
// Access sets fire OnAgentAccessChanged with the new revision (the
// coordinator wires it to the bridge `agent-access-changed`
// broadcast). Hidden agents: per-agent routes answer 404 for a
// hidden agentId (checked in the handler — /v1/agent-pending-runtime
// is outside the dispatcher's body check prefixes), and the
// defaults overview / access snapshots drop hidden agents.
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"path/filepath"
	"strings"
)

// AgentAccessDefaultsDeps is everything the access/defaults routes
// need.
//
//   - Settings is the per-agent own-settings store (*SQLStore in
//     production).
//   - Dir is userData (the defaults/access preference files live
//     there under their Go names); DefaultsPath/AccessPath override
//     them (tests).
//   - ModelInputs is the optional model-inputs catalog seam.
//   - MarketplaceUpdater is the optional marketplace update seam.
//   - OnAgentAccessChanged, when set, fires after a successful
//     access set with the new revision.
type AgentAccessDefaultsDeps struct {
	Settings             AgentPerAgentSettingsStore
	Dir                  string
	DefaultsPath         string
	AccessPath           string
	ModelInputs          AgentModelInputsFunc
	MarketplaceUpdater   AgentMarketplaceUpdater
	OnAgentAccessChanged func(revision int)
}

// WithAgentAccessDefaults appends the access/defaults cluster routes
// and announces each capability whose producer is complete. Call it
// once at startup. It returns the capability names it announced, for
// the daemon to log.
func (r *Router) WithAgentAccessDefaults(deps AgentAccessDefaultsDeps) []string {
	if deps.Settings == nil && deps.Dir == "" && deps.DefaultsPath == "" && deps.AccessPath == "" {
		return nil
	}
	svc := &agentAccessDefaultsService{deps: deps}
	if deps.DefaultsPath != "" {
		svc.defaults = &AgentDefaultsStore{Path: deps.DefaultsPath}
	} else if deps.Dir != "" {
		svc.defaults = &AgentDefaultsStore{Path: filepath.Join(deps.Dir, AgentDefaultsFileName)}
	}
	if deps.AccessPath != "" {
		svc.access = &AgentAccessStore{Path: deps.AccessPath}
	} else if deps.Dir != "" {
		svc.access = &AgentAccessStore{Path: filepath.Join(deps.Dir, AgentAccessFileName)}
	}
	routes := []Route{
		{Method: "POST", Pattern: "/v1/agent-access", Capability: AgentAccessCapability, Handler: svc.accessRead},
		{Method: "POST", Pattern: "/v1/agent-access/set", Capability: AgentAccessCapability, Handler: svc.accessSet, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/defaults", Capability: AgentDefaultsCapability, Handler: svc.defaultsRead, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/defaults/update", Capability: AgentDefaultsCapability, Handler: svc.defaultsUpdate, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/defaults/choice", Capability: AgentDefaultsCapability, Handler: svc.defaultsChoice, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/new-chat", Capability: AgentNewChatCapability, Handler: svc.newChatRead, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/new-chat/update", Capability: AgentNewChatCapability, Handler: svc.newChatUpdate, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/plan-card", Capability: AgentPlanCardCapability, Handler: svc.planCardRead, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/plan-card/update", Capability: AgentPlanCardCapability, Handler: svc.planCardUpdate, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/host-settings", Capability: AgentHostSettingsCapability, Handler: svc.hostSettingsRead, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/host-settings/update", Capability: AgentHostSettingsCapability, Handler: svc.hostSettingsUpdate, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/settings", Capability: AgentAdminCapability, Handler: svc.adminRead, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/settings/update", Capability: AgentAdminCapability, Handler: svc.adminUpdate, Admin: true},
		{Method: "POST", Pattern: "/v1/agent-pending-runtime/update", Capability: AgentPendingRuntimeCapability, Handler: svc.pendingRuntimeUpdate},
		{Method: "POST", Pattern: "/v1/agent-model-inputs/list", Capability: AgentModelInputsCapability, Handler: svc.modelInputsList},
		{Method: "POST", Pattern: "/v1/admin/agents/update-marketplace", Capability: AgentUpdateCapability, Handler: svc.marketplaceUpdate, Admin: true},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	slices := map[string][]Route{
		AgentAccessCapability:         routes[0:2],
		AgentDefaultsCapability:       routes[2:5],
		AgentNewChatCapability:        routes[5:7],
		AgentPlanCardCapability:       routes[7:9],
		AgentHostSettingsCapability:   routes[9:11],
		AgentAdminCapability:          routes[11:13],
		AgentPendingRuntimeCapability: routes[13:14],
		AgentModelInputsCapability:    routes[14:15],
		AgentUpdateCapability:         routes[15:16],
	}
	for name, owned := range slices {
		r.ensureCapabilityDefLocked(name, routeRefsOf(owned))
	}
	announced := []string{}
	announce := func(name string) {
		r.setAnnouncedLocked(name)
		announced = append(announced, name)
	}
	if svc.access != nil {
		announce(AgentAccessCapability)
	}
	if deps.Settings != nil {
		if svc.defaults != nil {
			announce(AgentDefaultsCapability)
		}
		announce(AgentNewChatCapability)
		announce(AgentPlanCardCapability)
		announce(AgentHostSettingsCapability)
		announce(AgentAdminCapability)
		announce(AgentPendingRuntimeCapability)
	}
	if deps.ModelInputs != nil {
		announce(AgentModelInputsCapability)
	}
	if deps.MarketplaceUpdater != nil {
		announce(AgentUpdateCapability)
	}
	return announced
}

type agentAccessDefaultsService struct {
	deps     AgentAccessDefaultsDeps
	defaults *AgentDefaultsStore
	access   *AgentAccessStore
}

func errAgentAccessDefaultsUnsupported() error {
	return errUnsupported("Agent settings are not supported by this connection.")
}

func (s *agentAccessDefaultsService) requireSettings() error {
	if s.deps.Settings == nil {
		return errAgentAccessDefaultsUnsupported()
	}
	return nil
}

// mapAgentAccessDefaultsErr maps store errors onto dispatcher errors.
func mapAgentAccessDefaultsErr(err error) error {
	if errors.Is(err, ErrAgentNotFound) {
		return errAgentNotFound()
	}
	return err
}

// checkAccessDefaultsHidden refuses a hidden agent addressed by a
// route the dispatcher's body check does not cover.
func checkAccessDefaultsHidden(req Request, agentID string) error {
	if req.HiddenAgents[agentID] {
		return errAgentNotFound()
	}
	return nil
}

// hostDefaults returns the compiled defaults when no defaults file
// store is wired (reads still answer; updates refuse in the handler).
func (s *agentAccessDefaultsService) hostDefaults() (AgentDefaults, string) {
	if s.defaults == nil {
		d := DefaultAgentDefaults
		d.PlanStartAfterMs = cloneAgentPlanStartPtr(d.PlanStartAfterMs)
		return d, DefaultAgentBusyMessageMode
	}
	return s.defaults.Load()
}

// ownSettings reads one agent's own settings (404 for a ghost).
func (s *agentAccessDefaultsService) ownSettings(ctx context.Context, req Request, agentID string) (AgentOwnSettingsValues, error) {
	if err := checkAccessDefaultsHidden(req, agentID); err != nil {
		return AgentOwnSettingsValues{}, err
	}
	values, found, err := s.deps.Settings.AgentOwnSettings(ctx, agentID)
	if err != nil {
		return AgentOwnSettingsValues{}, mapAgentAccessDefaultsErr(err)
	}
	if !found {
		return AgentOwnSettingsValues{}, errAgentNotFound()
	}
	return values, nil
}

func effectiveBool(own *bool, fallback bool) bool {
	if own != nil {
		return *own
	}
	return fallback
}

// decodeNullableCountValue decodes a nullable count field (the
// contracts' nullable(count)): null clears, otherwise a safe
// non-negative integer. Range validation is the caller's.
func decodeNullableCountValue(encoded json.RawMessage) (*int, error) {
	if string(encoded) == "null" {
		return nil, nil
	}
	var n float64
	if err := json.Unmarshal(encoded, &n); err != nil {
		return nil, errInvalid("count is invalid")
	}
	if n < 0 || n > 9007199254740991 || n != math.Trunc(n) {
		return nil, errInvalid("count is invalid")
	}
	value := int(n)
	return &value, nil
}

// decodeIdentifierList decodes a codec identifier list field: an
// array of at most capLimit identifiers (non-blank, at most 128
// UTF-16 units, validIdentifier charset).
func decodeIdentifierList(raw map[string]json.RawMessage, key string, capLimit int) ([]string, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw[key], &items); err != nil || items == nil {
		return nil, errInvalid(key + " must be an array")
	}
	if len(items) > capLimit {
		return nil, errInvalid(key + " is too large")
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		var value string
		if err := json.Unmarshal(item, &value); err != nil || !validIdentifier(value) ||
			strings.TrimSpace(value) == "" || utf16Len(value) > agentWireIdentifierMaxUTF16 {
			return nil, errInvalid(key + " is invalid")
		}
		out = append(out, value)
	}
	return out, nil
}

// --- agent-defaults-v1 ---------------------------------------------------------

type agentDefaultsOverviewWire struct {
	Defaults        AgentDefaults            `json:"defaults"`
	BusyMessageMode string                   `json:"busyMessageMode"`
	Agents          []agentDefaultsAgentWire `json:"agents"`
}

type agentDefaultsAgentWire struct {
	AgentID              string  `json:"agentId"`
	AllowAutomation      *bool   `json:"allowAutomation"`
	AllowNewChat         *bool   `json:"allowNewChat"`
	QuickAcknowledgement *bool   `json:"quickAcknowledgement"`
	BusyMessageMode      *string `json:"busyMessageMode"`
}

func (s *agentAccessDefaultsService) defaultsOverview(ctx context.Context, hidden map[string]bool) (agentDefaultsOverviewWire, error) {
	defaults, busy := s.hostDefaults()
	rows, err := s.deps.Settings.ListAgentOwnSettings(ctx)
	if err != nil {
		return agentDefaultsOverviewWire{}, mapAgentAccessDefaultsErr(err)
	}
	agents := make([]agentDefaultsAgentWire, 0, len(rows))
	for _, row := range rows {
		if hidden[row.AgentID] {
			continue
		}
		agents = append(agents, agentDefaultsAgentWire{
			AgentID:              row.AgentID,
			AllowAutomation:      row.Values.AllowAutomation,
			AllowNewChat:         row.Values.AllowNewChat,
			QuickAcknowledgement: row.Values.QuickAcknowledgement,
			BusyMessageMode:      row.Values.BusyMessageMode,
		})
		if len(agents) >= AgentDefaultsMaxAgents {
			break
		}
	}
	return agentDefaultsOverviewWire{Defaults: defaults, BusyMessageMode: busy, Agents: agents}, nil
}

// defaultsRead serves POST /v1/admin/agents/defaults {} -> overview.
func (s *agentAccessDefaultsService) defaultsRead(ctx context.Context, req Request) (Result, error) {
	if err := s.requireSettings(); err != nil {
		return Result{}, err
	}
	if _, err := decodeAdminBody(req.Body, nil, nil); err != nil {
		return Result{}, err
	}
	overview, err := s.defaultsOverview(ctx, req.HiddenAgents)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: overview}, nil
}

var agentDefaultsOptionalKeys = []string{
	"allowAutomation", "allowNewChat", "quickAcknowledgement",
	"planStartAfterMs", "automationRunsPerHour", "commitCoAuthor", "busyMessageMode",
}

// defaultsUpdate serves POST /v1/admin/agents/defaults/update
// (partial) -> overview. Provided fields merge over the saved
// defaults; {} is a no-op success.
func (s *agentAccessDefaultsService) defaultsUpdate(ctx context.Context, req Request) (Result, error) {
	if err := s.requireSettings(); err != nil {
		return Result{}, err
	}
	if s.defaults == nil {
		return Result{}, errAgentAccessDefaultsUnsupported()
	}
	raw, err := decodeAdminBody(req.Body, nil, agentDefaultsOptionalKeys)
	if err != nil {
		return Result{}, err
	}
	defaults, busy := s.defaults.Load()
	for _, key := range []string{"allowAutomation", "allowNewChat", "quickAcknowledgement", "commitCoAuthor"} {
		if _, ok := raw[key]; !ok {
			continue
		}
		value, err := decodeBoolField(raw, key)
		if err != nil {
			return Result{}, errInvalid("Invalid agent defaults.")
		}
		switch key {
		case "allowAutomation":
			defaults.AllowAutomation = value
		case "allowNewChat":
			defaults.AllowNewChat = value
		case "quickAcknowledgement":
			defaults.QuickAcknowledgement = value
		case "commitCoAuthor":
			defaults.CommitCoAuthor = value
		}
	}
	if encoded, ok := raw["planStartAfterMs"]; ok {
		value, err := decodeNullableCountValue(encoded)
		if err != nil || !IsValidPlanStartAfterMs(value) {
			return Result{}, errInvalid("Invalid agent defaults.")
		}
		defaults.PlanStartAfterMs = value
	}
	if encoded, ok := raw["automationRunsPerHour"]; ok {
		value, err := decodeNullableCountValue(encoded)
		if err != nil || value == nil || !IsValidAutomationRunsPerHour(*value) {
			return Result{}, errInvalid("Invalid agent defaults.")
		}
		defaults.AutomationRunsPerHour = *value
	}
	if _, ok := raw["busyMessageMode"]; ok {
		mode, err := decodeRawString(raw, "busyMessageMode")
		if err != nil || !IsValidAgentBusyMessageMode(mode) {
			return Result{}, errInvalid("Invalid agent defaults.")
		}
		busy = mode
	}
	if err := s.defaults.Save(defaults, busy); err != nil {
		return Result{}, err
	}
	overview, err := s.defaultsOverview(ctx, req.HiddenAgents)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: overview}, nil
}

// agentDefaultSettingKeys are the per-agent settings the choice
// route can set (AGENT_DEFAULT_SETTING_KEYS).
var agentDefaultSettingKeys = map[string]bool{
	"allowAutomation": true, "allowNewChat": true,
	"quickAcknowledgement": true, "busyMessageMode": true,
}

// defaultsChoice serves POST /v1/admin/agents/defaults/choice
// {agentIds, setting, choice} -> overview. "default" clears the own
// flag, "on"/"off" set it (busyMessageMode: on=steer, off=queue —
// agentDefaultChoiceValues). Every named agent must exist (404 on
// the first ghost, nothing written).
func (s *agentAccessDefaultsService) defaultsChoice(ctx context.Context, req Request) (Result, error) {
	if err := s.requireSettings(); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "agentIds", "setting", "choice")
	if err != nil {
		return Result{}, err
	}
	agentIDs, err := decodeIdentifierList(raw, "agentIds", AgentDefaultsMaxAgents)
	if err != nil {
		return Result{}, err
	}
	setting, err := decodeRawString(raw, "setting")
	if err != nil || !agentDefaultSettingKeys[setting] {
		return Result{}, errInvalid("Invalid agent default choice.")
	}
	choice, err := decodeRawString(raw, "choice")
	if err != nil || (choice != "default" && choice != "on" && choice != "off") {
		return Result{}, errInvalid("Invalid agent default choice.")
	}
	// Deduplicate, preserving order, and verify every agent exists
	// before writing anything.
	seen := make(map[string]bool, len(agentIDs))
	unique := make([]string, 0, len(agentIDs))
	for _, agentID := range agentIDs {
		if !seen[agentID] {
			seen[agentID] = true
			unique = append(unique, agentID)
		}
	}
	for _, agentID := range unique {
		if _, err := s.ownSettings(ctx, req, agentID); err != nil {
			return Result{}, err
		}
	}
	patch := agentDefaultChoicePatch(setting, choice)
	for _, agentID := range unique {
		if err := s.deps.Settings.SetAgentOwnSettings(ctx, agentID, patch); err != nil {
			return Result{}, mapAgentAccessDefaultsErr(err)
		}
	}
	overview, err := s.defaultsOverview(ctx, req.HiddenAgents)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: overview}, nil
}

// agentDefaultChoicePatch mirrors agentDefaultChoiceValues.
func agentDefaultChoicePatch(setting, choice string) AgentOwnSettingsPatch {
	if setting == "busyMessageMode" {
		switch choice {
		case "default":
			return AgentOwnSettingsPatch{ClearBusyMessageMode: true}
		case "on":
			mode := AgentBusyModeSteer
			return AgentOwnSettingsPatch{BusyMessageMode: &mode}
		default:
			mode := AgentBusyModeQueue
			return AgentOwnSettingsPatch{BusyMessageMode: &mode}
		}
	}
	value := choice == "on"
	var patch AgentOwnSettingsPatch
	switch setting {
	case "allowAutomation":
		if choice == "default" {
			patch.ClearAllowAutomation = true
		} else {
			patch.AllowAutomation = &value
		}
	case "allowNewChat":
		if choice == "default" {
			patch.ClearAllowNewChat = true
		} else {
			patch.AllowNewChat = &value
		}
	case "quickAcknowledgement":
		if choice == "default" {
			patch.ClearQuickAck = true
		} else {
			patch.QuickAcknowledgement = &value
		}
	}
	return patch
}

// --- agent-new-chat-v1 / agent-plan-card-v1 ------------------------------------

// newChatRead serves POST /v1/admin/agents/new-chat {agentId} ->
// {allowNewChat} (effective: own ?? host default).
func (s *agentAccessDefaultsService) newChatRead(ctx context.Context, req Request) (Result, error) {
	if err := s.requireSettings(); err != nil {
		return Result{}, err
	}
	agentID, err := decodeAgentID(req.Body)
	if err != nil {
		return Result{}, err
	}
	if err := checkContractAgentID(agentID); err != nil {
		return Result{}, err
	}
	values, err := s.ownSettings(ctx, req, agentID)
	if err != nil {
		return Result{}, err
	}
	defaults, _ := s.hostDefaults()
	return Result{Status: http.StatusOK, Body: map[string]any{
		"allowNewChat": effectiveBool(values.AllowNewChat, defaults.AllowNewChat),
	}}, nil
}

// newChatUpdate serves POST /v1/admin/agents/new-chat/update
// {agentId, allowNewChat} -> {allowNewChat}.
func (s *agentAccessDefaultsService) newChatUpdate(ctx context.Context, req Request) (Result, error) {
	if err := s.requireSettings(); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "agentId", "allowNewChat")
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
	value, err := decodeBoolField(raw, "allowNewChat")
	if err != nil {
		return Result{}, errInvalid("allowNewChat must be a boolean")
	}
	if err := checkAccessDefaultsHidden(req, agentID); err != nil {
		return Result{}, err
	}
	if err := s.deps.Settings.SetAgentOwnSettings(ctx, agentID, AgentOwnSettingsPatch{AllowNewChat: &value}); err != nil {
		return Result{}, mapAgentAccessDefaultsErr(err)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"allowNewChat": value}}, nil
}

// planCardRead serves POST /v1/admin/agents/plan-card {agentId} ->
// {quickAcknowledgement} (effective).
func (s *agentAccessDefaultsService) planCardRead(ctx context.Context, req Request) (Result, error) {
	if err := s.requireSettings(); err != nil {
		return Result{}, err
	}
	agentID, err := decodeAgentID(req.Body)
	if err != nil {
		return Result{}, err
	}
	if err := checkContractAgentID(agentID); err != nil {
		return Result{}, err
	}
	values, err := s.ownSettings(ctx, req, agentID)
	if err != nil {
		return Result{}, err
	}
	defaults, _ := s.hostDefaults()
	return Result{Status: http.StatusOK, Body: map[string]any{
		"quickAcknowledgement": effectiveBool(values.QuickAcknowledgement, defaults.QuickAcknowledgement),
	}}, nil
}

// planCardUpdate serves POST /v1/admin/agents/plan-card/update
// {agentId, quickAcknowledgement} -> {quickAcknowledgement}.
func (s *agentAccessDefaultsService) planCardUpdate(ctx context.Context, req Request) (Result, error) {
	if err := s.requireSettings(); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "agentId", "quickAcknowledgement")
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
	value, err := decodeBoolField(raw, "quickAcknowledgement")
	if err != nil {
		return Result{}, errInvalid("quickAcknowledgement must be a boolean")
	}
	if err := checkAccessDefaultsHidden(req, agentID); err != nil {
		return Result{}, err
	}
	if err := s.deps.Settings.SetAgentOwnSettings(ctx, agentID, AgentOwnSettingsPatch{QuickAcknowledgement: &value}); err != nil {
		return Result{}, mapAgentAccessDefaultsErr(err)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"quickAcknowledgement": value}}, nil
}

// --- agent-host-settings-v1 -----------------------------------------------------

func (s *agentAccessDefaultsService) hostSettingsWire(values AgentOwnSettingsValues) map[string]any {
	defaults, busy := s.hostDefaults()
	var busyValue *string
	if values.BusyMessageMode != nil {
		mode := *values.BusyMessageMode
		busyValue = &mode
	}
	return map[string]any{
		"computerUse":            effectiveBool(values.ComputerUse, true),
		"allowAutomation":        effectiveBool(values.AllowAutomation, defaults.AllowAutomation),
		"busyMessageMode":        busyValue,
		"defaultBusyMessageMode": busy,
	}
}

// hostSettingsRead serves POST /v1/admin/agents/host-settings
// {agentId} -> the host settings of the agent.
func (s *agentAccessDefaultsService) hostSettingsRead(ctx context.Context, req Request) (Result, error) {
	if err := s.requireSettings(); err != nil {
		return Result{}, err
	}
	agentID, err := decodeAgentID(req.Body)
	if err != nil {
		return Result{}, err
	}
	if err := checkContractAgentID(agentID); err != nil {
		return Result{}, err
	}
	values, err := s.ownSettings(ctx, req, agentID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.hostSettingsWire(values)}, nil
}

// hostSettingsUpdate serves POST /v1/admin/agents/host-settings/update
// {agentId, computerUse?, allowAutomation?, busyMessageMode?} ->
// the fresh settings. A null busyMessageMode clears the own mode.
func (s *agentAccessDefaultsService) hostSettingsUpdate(ctx context.Context, req Request) (Result, error) {
	if err := s.requireSettings(); err != nil {
		return Result{}, err
	}
	raw, err := decodeAdminBody(req.Body,
		[]string{"agentId"},
		[]string{"computerUse", "allowAutomation", "busyMessageMode"})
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
	var patch AgentOwnSettingsPatch
	if _, ok := raw["computerUse"]; ok {
		value, err := decodeBoolField(raw, "computerUse")
		if err != nil {
			return Result{}, errInvalid("computerUse must be a boolean")
		}
		patch.ComputerUse = &value
	}
	if _, ok := raw["allowAutomation"]; ok {
		value, err := decodeBoolField(raw, "allowAutomation")
		if err != nil {
			return Result{}, errInvalid("allowAutomation must be a boolean")
		}
		patch.AllowAutomation = &value
	}
	if encoded, ok := raw["busyMessageMode"]; ok {
		if string(encoded) == "null" {
			patch.ClearBusyMessageMode = true
		} else {
			mode, err := decodeRawString(raw, "busyMessageMode")
			if err != nil || !IsValidAgentBusyMessageMode(mode) {
				return Result{}, errInvalid("busyMessageMode is invalid")
			}
			patch.BusyMessageMode = &mode
		}
	}
	if err := checkAccessDefaultsHidden(req, agentID); err != nil {
		return Result{}, err
	}
	if err := s.deps.Settings.SetAgentOwnSettings(ctx, agentID, patch); err != nil {
		return Result{}, mapAgentAccessDefaultsErr(err)
	}
	values, err := s.ownSettings(ctx, req, agentID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.hostSettingsWire(values)}, nil
}

// --- agent-admin-v1 -------------------------------------------------------------

func agentAdminWire(values AgentOwnSettingsValues) map[string]any {
	access := "full"
	if values.Access != nil {
		access = *values.Access
	}
	return map[string]any{
		"access":            access,
		"autoApprove":       effectiveBool(values.AutoApprove, true),
		"autoApproveLocked": false,
	}
}

// adminRead serves POST /v1/admin/agents/settings {agentId} ->
// {access, autoApprove, autoApproveLocked}.
func (s *agentAccessDefaultsService) adminRead(ctx context.Context, req Request) (Result, error) {
	if err := s.requireSettings(); err != nil {
		return Result{}, err
	}
	agentID, err := decodeAgentID(req.Body)
	if err != nil {
		return Result{}, err
	}
	if err := checkContractAgentID(agentID); err != nil {
		return Result{}, err
	}
	values, err := s.ownSettings(ctx, req, agentID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: agentAdminWire(values)}, nil
}

// adminUpdate serves POST /v1/admin/agents/settings/update
// {agentId, access?, autoApprove?} -> the fresh settings. At least
// one of access/autoApprove is required (parseUpdateAgentAdminSettingsInput).
func (s *agentAccessDefaultsService) adminUpdate(ctx context.Context, req Request) (Result, error) {
	if err := s.requireSettings(); err != nil {
		return Result{}, err
	}
	raw, err := decodeAdminBody(req.Body, []string{"agentId"}, []string{"access", "autoApprove"})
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
	_, hasAccess := raw["access"]
	_, hasAuto := raw["autoApprove"]
	if !hasAccess && !hasAuto {
		return Result{}, errInvalid("Invalid agent settings update.")
	}
	var patch AgentOwnSettingsPatch
	if hasAccess {
		access, err := decodeRawString(raw, "access")
		if err != nil || (access != "full" && access != "workspace") {
			return Result{}, errInvalid("access is invalid")
		}
		patch.Access = &access
	}
	if hasAuto {
		value, err := decodeBoolField(raw, "autoApprove")
		if err != nil {
			return Result{}, errInvalid("autoApprove must be a boolean")
		}
		patch.AutoApprove = &value
	}
	if err := checkAccessDefaultsHidden(req, agentID); err != nil {
		return Result{}, err
	}
	if err := s.deps.Settings.SetAgentOwnSettings(ctx, agentID, patch); err != nil {
		return Result{}, mapAgentAccessDefaultsErr(err)
	}
	values, err := s.ownSettings(ctx, req, agentID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: agentAdminWire(values)}, nil
}

// --- agent-pending-runtime-v1 ---------------------------------------------------

// pendingRuntimeUpdate serves POST /v1/agent-pending-runtime/update
// {agentId, provider?, model?, reasoningEffort?, providerAccountId?}
// -> {}. Provided fields merge over the stored pending runtime; the
// merged runtime must validate (complete + persist-valid) or the
// answer is 400 and nothing is written.
func (s *agentAccessDefaultsService) pendingRuntimeUpdate(ctx context.Context, req Request) (Result, error) {
	if err := s.requireSettings(); err != nil {
		return Result{}, err
	}
	raw, err := decodeAdminBody(req.Body,
		[]string{"agentId"},
		[]string{"provider", "model", "reasoningEffort", "providerAccountId"})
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
	values, err := s.ownSettings(ctx, req, agentID)
	if err != nil {
		return Result{}, err
	}
	runtime := AgentPendingRuntime{}
	if values.PendingRuntime != nil {
		runtime = *values.PendingRuntime
	} else {
		// First pending swap: seed from the agent's current runtime
		// (Bun derives provider/effort from the previous agent
		// state). Without the seed a model-only swap has no provider
		// and the merged runtime never validates. An unset effort
		// falls back to medium, the picker's default.
		runtime.Provider = values.Provider
		runtime.Model = values.Model
		runtime.ReasoningEffort = values.ReasoningEffort
		if !IsAgentReasoningEffort(runtime.ReasoningEffort) {
			runtime.ReasoningEffort = "medium"
		}
	}
	if _, ok := raw["provider"]; ok {
		value, err := decodeRawString(raw, "provider")
		if err != nil || !IsValidUsageProviderID(value) {
			return Result{}, errInvalid("Invalid pending runtime.")
		}
		runtime.Provider = value
	}
	if _, ok := raw["model"]; ok {
		value, err := decodeRawString(raw, "model")
		if err != nil || !IsValidUsageModel(value) {
			return Result{}, errInvalid("Invalid pending runtime.")
		}
		runtime.Model = value
	}
	if _, ok := raw["reasoningEffort"]; ok {
		value, err := decodeRawString(raw, "reasoningEffort")
		if err != nil || value == "" || utf16Len(value) > 32 {
			return Result{}, errInvalid("Invalid pending runtime.")
		}
		runtime.ReasoningEffort = value
	}
	if _, ok := raw["providerAccountId"]; ok {
		value, err := decodeRawString(raw, "providerAccountId")
		if err != nil || !IsValidProviderAccountID(value) {
			return Result{}, errInvalid("Invalid pending runtime.")
		}
		account := value
		runtime.ProviderAccountID = &account
	}
	if !IsValidAgentPendingRuntime(&runtime) {
		return Result{}, errInvalid("Invalid pending runtime.")
	}
	if err := s.deps.Settings.SetAgentOwnSettings(ctx, agentID, AgentOwnSettingsPatch{PendingRuntime: &runtime}); err != nil {
		return Result{}, mapAgentAccessDefaultsErr(err)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// --- agent-access-v1 ------------------------------------------------------------

type agentAccessSnapshotWire struct {
	Revision int               `json:"revision"`
	Mine     map[string]string `json:"mine"`
	Everyone map[string]string `json:"everyone,omitempty"`
	Roles    []AgentAccessRole `json:"roles,omitempty"`
}

// accessMemberKey is the member whose `mine` the snapshot answers:
// the authenticated member id, or "owner" for the local socket (the
// notification-levels key precedent).
func accessMemberKey(req Request) string {
	if req.Member != "" {
		return req.Member
	}
	return "owner"
}

func (s *agentAccessDefaultsService) accessSnapshot(req Request, state AgentAccessState, includeAdmin bool) agentAccessSnapshotWire {
	snapshot := agentAccessSnapshotWire{
		Revision: state.Revision,
		Mine:     AgentAccessMine(state, accessMemberKey(req), req.HiddenAgents),
	}
	if includeAdmin {
		snapshot.Everyone = visibleAgentAccessLevels(state.Everyone, req.HiddenAgents)
		snapshot.Roles = visibleAgentAccessRoles(state.Roles, req.HiddenAgents)
	}
	return snapshot
}

// accessRead serves POST /v1/agent-access {} -> the caller's
// snapshot. The everyone/roles halves ride only for admin peers (or
// the local socket, which is never remote).
func (s *agentAccessDefaultsService) accessRead(ctx context.Context, req Request) (Result, error) {
	if s.access == nil {
		return Result{}, errAgentAccessDefaultsUnsupported()
	}
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	includeAdmin := !req.Peer.IsRemote() || req.Peer.IsAdmin()
	return Result{Status: http.StatusOK, Body: s.accessSnapshot(req, s.access.Load(), includeAdmin)}, nil
}

// decodeAccessLevelsField decodes one levels record from a set body:
// an object of at most AgentAccessLevelsCap entries, identifier
// keys (<=128 UTF-16 units, non-blank), known level values.
func decodeAccessLevelsField(encoded json.RawMessage) (map[string]string, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &raw); err != nil || raw == nil {
		return nil, errInvalid("Invalid agent access levels.")
	}
	if len(raw) > AgentAccessLevelsCap {
		return nil, errInvalid("Invalid agent access levels.")
	}
	out := make(map[string]string, len(raw))
	for agentID, encodedLevel := range raw {
		if strings.TrimSpace(agentID) == "" || utf16Len(agentID) > agentWireIdentifierMaxUTF16 {
			return nil, errInvalid("Invalid agent access levels.")
		}
		var level string
		if err := json.Unmarshal(encodedLevel, &level); err != nil || !IsValidAgentAccessLevel(level) {
			return nil, errInvalid("Invalid agent access levels.")
		}
		out[agentID] = level
	}
	return out, nil
}

// decodeAccessRolesField decodes the set body's roles list with the
// ipc validators (isRoles): at most AgentAccessRolesCap roles with
// unique ids, trimmed non-blank names <=100 UTF-16 units, valid
// level maps and member id lists (member ids deduplicated on copy).
func decodeAccessRolesField(encoded json.RawMessage) ([]AgentAccessRole, error) {
	var rawRoles []json.RawMessage
	if err := json.Unmarshal(encoded, &rawRoles); err != nil || rawRoles == nil {
		return nil, errInvalid("Invalid agent access change.")
	}
	if len(rawRoles) > AgentAccessRolesCap {
		return nil, errInvalid("Invalid agent access change.")
	}
	out := make([]AgentAccessRole, 0, len(rawRoles))
	seen := make(map[string]bool, len(rawRoles))
	for _, rawRole := range rawRoles {
		roleRaw, err := decodeExactBody(rawRole, "id", "name", "agents", "memberIds")
		if err != nil {
			return nil, errInvalid("Invalid agent access change.")
		}
		id, err := decodeStringField(roleRaw, "id")
		if err != nil || utf16Len(id) > agentWireIdentifierMaxUTF16 {
			return nil, errInvalid("Invalid agent access change.")
		}
		if seen[id] {
			return nil, errInvalid("Invalid agent access change.")
		}
		seen[id] = true
		name, err := decodeRawString(roleRaw, "name")
		if err != nil || strings.TrimSpace(name) == "" || utf16Len(name) > AgentAccessRoleNameMaxUTF16 {
			return nil, errInvalid("Invalid agent access change.")
		}
		agents, err := decodeAccessLevelsField(roleRaw["agents"])
		if err != nil {
			return nil, errInvalid("Invalid agent access change.")
		}
		memberIDs, err := decodeIdentifierList(roleRaw, "memberIds", AgentAccessMembersCap)
		if err != nil {
			return nil, errInvalid("Invalid agent access change.")
		}
		members := make([]string, 0, len(memberIDs))
		memberSeen := make(map[string]bool, len(memberIDs))
		for _, memberID := range memberIDs {
			if !memberSeen[memberID] {
				memberSeen[memberID] = true
				members = append(members, memberID)
			}
		}
		out = append(out, AgentAccessRole{
			ID: id, Name: strings.TrimSpace(name), Agents: agents, MemberIDs: members,
		})
	}
	return out, nil
}

// accessSet serves POST /v1/agent-access/set
// {revision, everyone, roles} -> the fresh snapshot. The revision
// is optimistic concurrency: a stale body answers 409 with the
// EN agentAccessStale text and changes nothing; a successful set
// stores revision+1.
func (s *agentAccessDefaultsService) accessSet(ctx context.Context, req Request) (Result, error) {
	if s.access == nil {
		return Result{}, errAgentAccessDefaultsUnsupported()
	}
	raw, err := decodeExactBody(req.Body, "revision", "everyone", "roles")
	if err != nil {
		return Result{}, err
	}
	revision, err := decodeNullableCountValue(raw["revision"])
	if err != nil || revision == nil {
		return Result{}, errInvalid("Invalid agent access change.")
	}
	everyone, err := decodeAccessLevelsField(raw["everyone"])
	if err != nil {
		return Result{}, err
	}
	roles, err := decodeAccessRolesField(raw["roles"])
	if err != nil {
		return Result{}, err
	}
	state := s.access.Load()
	if *revision != state.Revision {
		// Bun route-agent-access.ts:40: AgentAccessStale throws
		// HttpError(409, sourceText("error.team.agentAccessStale")).
		// Bun's HttpError carries no code field (status+message
		// only), so the Go 409 convention applies: code "conflict".
		return Result{}, &Error{Code: "conflict", Message: "Someone changed the roles. Open them again and make your change.", Status: http.StatusConflict}
	}
	next := AgentAccessState{Revision: state.Revision + 1, Everyone: everyone, Roles: roles}
	if err := s.access.Save(next); err != nil {
		return Result{}, err
	}
	stored := s.access.Load()
	if s.deps.OnAgentAccessChanged != nil {
		s.deps.OnAgentAccessChanged(stored.Revision)
	}
	return Result{Status: http.StatusOK, Body: s.accessSnapshot(req, stored, true)}, nil
}

// --- agent-model-inputs-v1 --------------------------------------------------------

type agentModelInputsWire struct {
	Models []AgentModelInputEntry `json:"models"`
}

// modelInputsList serves POST /v1/agent-model-inputs/list {} ->
// {models}. Unwired, the honest empty list.
func (s *agentAccessDefaultsService) modelInputsList(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	models := []AgentModelInputEntry{}
	if s.deps.ModelInputs != nil {
		catalog, err := s.deps.ModelInputs(ctx)
		if err != nil {
			return Result{}, err
		}
		models = sanitizeAgentModelInputs(catalog)
	}
	return Result{Status: http.StatusOK, Body: agentModelInputsWire{Models: models}}, nil
}

// --- agent-update-v1 (marketplace gate) -------------------------------------------

// marketplaceUpdate serves POST /v1/admin/agents/update-marketplace
// {agentId, listingId, timezone} -> {agentId, name}. Without a
// marketplace updater the answer is the honest gate 400 (the Bun
// route without the marketplaceAgents service).
func (s *agentAccessDefaultsService) marketplaceUpdate(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "agentId", "listingId", "timezone")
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
	listingID, err := decodeStringField(raw, "listingId")
	if err != nil {
		return Result{}, err
	}
	if utf16Len(listingID) > agentWireIdentifierMaxUTF16 {
		return Result{}, errInvalid("listingId is invalid")
	}
	timezone, err := decodeRawString(raw, "timezone")
	if err != nil || strings.TrimSpace(timezone) == "" || utf16Len(timezone) > 255 {
		return Result{}, errInvalid("timezone is invalid")
	}
	if err := checkAccessDefaultsHidden(req, agentID); err != nil {
		return Result{}, err
	}
	if s.deps.MarketplaceUpdater == nil {
		return Result{}, errUnsupported("agent marketplace update is not supported by this host")
	}
	name, err := s.deps.MarketplaceUpdater.UpdateMarketplaceAgent(ctx, AgentMarketplaceUpdateRequest{
		AgentID: agentID, ListingID: listingID, Timezone: timezone,
	})
	if err != nil {
		return Result{}, err
	}
	name = truncateUTF16(name, 256)
	if name == "" {
		return Result{}, errInvalid("Invalid marketplace update.")
	}
	return Result{Status: http.StatusOK, Body: map[string]any{
		"agentId": agentID, "name": name,
	}}, nil
}
