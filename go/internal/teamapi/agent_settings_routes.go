// Routes for agent-instructions-v1, agent-task-limit-v1 and
// agent-usage-limit-v1, appended by the With* attaches below (the
// WithAgentMemories pattern: append routes, ensure the manifest
// entry idempotently, announce only with a complete producer).
//
//   - agent-instructions-v1: admin-only read/save of the agent's
//     instruction file (agent_instructions.go). Announced when
//     wired with a store (or a custom resolver).
//   - agent-task-limit-v1: admin-only {taskLimit} read/update
//     persisted in agent_json (agent_settings_limits.go).
//     Announced when wired with a task-limit store.
//   - agent-usage-limit-v1: member routes. The list serves the
//     snapshot seam (honest empty lists when unwired); the switch
//     serves the switcher seam (honest 400 when unwired). The
//     capability is announced ONLY when a switcher is wired —
//     announcing it without one would advertise a switch that
//     always fails. A switch onto a foreign (non-"default")
//     provider account by a remote non-admin peer is a 403
//     `admin_required` (the routes themselves are member routes,
//     so the handler applies the gate the Admin flag would).
package teamapi

import (
	"context"
	"errors"
	"net/http"
)

// Capability names (the pinned *-v1 contracts).
const (
	AgentInstructionsCapability = "agent-instructions-v1"
	AgentTaskLimitCapability    = "agent-task-limit-v1"
	AgentUsageLimitCapability   = "agent-usage-limit-v1"
)

// ensureCapabilityDefLocked finds the manifest entry for name and
// merges refs into it without duplicating, or appends a new
// unannounced entry when the core table does not declare it yet.
// The caller holds r.mu and flips Announced via setAnnouncedLocked
// when the producer is complete. Idempotent: attaching twice (or a
// coordinator later adding the static entry) never duplicates
// defs or route refs.
func (r *Router) ensureCapabilityDefLocked(name string, refs []RouteRef) {
	for i := range r.defs {
		if r.defs[i].Name != name {
			continue
		}
		known := make(map[RouteRef]bool, len(r.defs[i].Routes))
		for _, ref := range r.defs[i].Routes {
			known[ref] = true
		}
		for _, ref := range refs {
			if !known[ref] {
				r.defs[i].Routes = append(r.defs[i].Routes, ref)
			}
		}
		return
	}
	routes := make([]RouteRef, len(refs))
	copy(routes, refs)
	r.defs = append(r.defs, CapabilityDef{Name: name, Routes: routes, Announced: false})
}

func routeRefsOf(routes []Route) []RouteRef {
	refs := make([]RouteRef, 0, len(routes))
	for _, route := range routes {
		refs = append(refs, RouteRef{Method: route.Method, Path: route.Pattern})
	}
	return refs
}

// --- agent-instructions-v1 --------------------------------------------------

// AgentInstructionsDeps is everything the instructions routes need.
// Store answers agent existence through the default resolver;
// WorkDir is the daemon workdir (fallback workspaces live in
// <WorkDir>/Agents/<row id>); Resolver, when set, replaces the
// default AgentWorkspaceResolver(store, workDir) entirely.
type AgentInstructionsDeps struct {
	Store    Store
	WorkDir  string
	Resolver AgentWorkspaceResolver
}

// WithAgentInstructions appends the instructions routes and
// announces agent-instructions-v1. Call it once at startup. With
// neither a store nor a resolver it is a no-op. It returns the
// capability names it announced, for the daemon to log.
func (r *Router) WithAgentInstructions(deps AgentInstructionsDeps) []string {
	resolver := deps.Resolver
	if resolver == nil {
		if deps.Store == nil {
			return nil
		}
		resolver = NewAgentWorkspaceResolver(deps.Store, deps.WorkDir)
	}
	svc := newAgentInstructionFileService(resolver)
	routes := []Route{
		{Method: "POST", Pattern: "/v1/admin/agents/instructions", Capability: AgentInstructionsCapability, Handler: svc.readHandler, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/instructions/save", Capability: AgentInstructionsCapability, Handler: svc.saveHandler, Admin: true},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(AgentInstructionsCapability, routeRefsOf(routes))
	r.setAnnouncedLocked(AgentInstructionsCapability)
	return []string{AgentInstructionsCapability}
}

func instructionFileWire(state instructionFileState) map[string]any {
	return map[string]any{
		"fileName": state.fileName,
		"exists":   state.exists,
		"text":     state.text,
	}
}

// readHandler serves POST /v1/admin/agents/instructions {agentId}
// -> {fileName, exists, text}.
func (s *agentInstructionFileService) readHandler(ctx context.Context, req Request) (Result, error) {
	agentID, err := decodeAgentID(req.Body)
	if err != nil {
		return Result{}, err
	}
	if err := checkContractAgentID(agentID); err != nil {
		return Result{}, err
	}
	state, err := s.read(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: instructionFileWire(state)}, nil
}

// saveHandler serves POST /v1/admin/agents/instructions/save
// {agentId, text, expected} -> {fileName, exists, text}. Bounds
// are UTF-16 units: text at most 32000, expected at most 256000.
func (s *agentInstructionFileService) saveHandler(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "agentId", "text", "expected")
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
	text, err := decodeRawString(raw, "text")
	if err != nil {
		return Result{}, err
	}
	if utf16Len(text) > AgentInstructionSaveMaxUTF16 {
		return Result{}, errInvalid("text is too long")
	}
	expected, err := decodeRawString(raw, "expected")
	if err != nil {
		return Result{}, err
	}
	if utf16Len(expected) > AgentInstructionReadMaxUTF16 {
		return Result{}, errInvalid("expected is too long")
	}
	state, err := s.save(ctx, agentID, text, expected)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: instructionFileWire(state)}, nil
}

// --- agent-task-limit-v1 ------------------------------------------------------

// AgentTaskLimitDeps is everything the task-limit routes need.
type AgentTaskLimitDeps struct {
	Store AgentTaskLimitStore
}

// WithAgentTaskLimit appends the task-limit routes and announces
// agent-task-limit-v1. Call it once at startup; with no store it
// is a no-op. It returns the capability names it announced, for
// the daemon to log.
func (r *Router) WithAgentTaskLimit(deps AgentTaskLimitDeps) []string {
	if deps.Store == nil {
		return nil
	}
	svc := &agentTaskLimitService{store: deps.Store}
	routes := []Route{
		{Method: "POST", Pattern: "/v1/admin/agents/task-limit", Capability: AgentTaskLimitCapability, Handler: svc.getHandler, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/task-limit/update", Capability: AgentTaskLimitCapability, Handler: svc.updateHandler, Admin: true},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(AgentTaskLimitCapability, routeRefsOf(routes))
	r.setAnnouncedLocked(AgentTaskLimitCapability)
	return []string{AgentTaskLimitCapability}
}

type agentTaskLimitService struct {
	store AgentTaskLimitStore
}

func mapAgentTaskLimitErr(err error) error {
	if errors.Is(err, ErrAgentNotFound) {
		return errAgentNotFound()
	}
	return err
}

// getHandler serves POST /v1/admin/agents/task-limit {agentId} ->
// {taskLimit: 1..4|null}.
func (s *agentTaskLimitService) getHandler(ctx context.Context, req Request) (Result, error) {
	agentID, err := decodeAgentID(req.Body)
	if err != nil {
		return Result{}, err
	}
	if err := checkContractAgentID(agentID); err != nil {
		return Result{}, err
	}
	limit, found, err := s.store.AgentTaskLimit(ctx, agentID)
	if err != nil {
		return Result{}, mapAgentTaskLimitErr(err)
	}
	if !found {
		return Result{}, errAgentNotFound()
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"taskLimit": limit}}, nil
}

// updateHandler serves POST /v1/admin/agents/task-limit/update
// {agentId, taskLimit} -> {taskLimit}. taskLimit null deletes the
// key; a value outside 1..4 (or non-integral) is a 400.
func (s *agentTaskLimitService) updateHandler(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "agentId", "taskLimit")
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
	limit, err := decodeTaskLimitValue(raw["taskLimit"])
	if err != nil {
		return Result{}, err
	}
	if err := s.store.SetAgentTaskLimit(ctx, agentID, limit); err != nil {
		return Result{}, mapAgentTaskLimitErr(err)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"taskLimit": limit}}, nil
}

// --- agent-usage-limit-v1 -----------------------------------------------------

// AgentUsageLimitDeps is everything the usage-limit routes need.
// Store, when set, gates the switch on agent existence (404 for a
// ghost). Snapshot and Switcher are the producer seams; both may
// be nil (honest empty list / honest 400, capability unannounced).
type AgentUsageLimitDeps struct {
	Store    Store
	Snapshot AgentUsageLimitSnapshotFunc
	Switcher AgentUsageLimitSwitcher
}

// WithAgentUsageLimit appends the usage-limit routes (always: the
// list answers honest empty lists and the switch an honest 400
// while unwired) and announces agent-usage-limit-v1 ONLY when a
// switcher is wired. Call it once at startup. It returns the
// capability names it announced, for the daemon to log.
func (r *Router) WithAgentUsageLimit(deps AgentUsageLimitDeps) []string {
	svc := &agentUsageLimitService{deps: deps}
	routes := []Route{
		{Method: "POST", Pattern: "/v1/agent-usage-limit/list", Capability: AgentUsageLimitCapability, Handler: svc.listHandler},
		{Method: "POST", Pattern: "/v1/agent-usage-limit/switch", Capability: AgentUsageLimitCapability, Handler: svc.switchHandler},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(AgentUsageLimitCapability, routeRefsOf(routes))
	if deps.Switcher != nil {
		r.setAnnouncedLocked(AgentUsageLimitCapability)
		return []string{AgentUsageLimitCapability}
	}
	return nil
}

type agentUsageLimitService struct {
	deps AgentUsageLimitDeps
}

// listHandler serves POST /v1/agent-usage-limit/list {} -> the
// usage snapshot. With no snapshot producer it serves the honest
// empty snapshot (no holds, no listed models).
func (s *agentUsageLimitService) listHandler(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	if s.deps.Snapshot == nil {
		return Result{Status: http.StatusOK, Body: AgentUsageLimitSnapshot{}.sanitized()}, nil
	}
	snapshot, err := s.deps.Snapshot(ctx)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: snapshot.sanitized()}, nil
}

// switchHandler serves POST /v1/agent-usage-limit/switch
// {agentId, provider, model, reasoningEffort, providerAccountId?}
// -> {}. Order mirrors the codec: shape and regex/length
// validation first (400), then the foreign-account admin gate
// (403 for a remote non-admin switching onto a non-"default"
// account), then agent existence (404), then the producer (400
// honest while no switcher is wired).
func (s *agentUsageLimitService) switchHandler(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeAdminBody(req.Body,
		[]string{"agentId", "provider", "model", "reasoningEffort"},
		[]string{"providerAccountId"})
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
	provider, err := decodeRawString(raw, "provider")
	if err != nil {
		return Result{}, err
	}
	if !IsValidUsageProviderID(provider) {
		return Result{}, errInvalid("provider is invalid")
	}
	model, err := decodeRawString(raw, "model")
	if err != nil {
		return Result{}, err
	}
	if !IsValidUsageModel(model) {
		return Result{}, errInvalid("model is invalid")
	}
	effort, err := decodeRawString(raw, "reasoningEffort")
	if err != nil {
		return Result{}, err
	}
	if effort == "" || utf16Len(effort) > AgentUsageReasoningEffortMaxUTF16 {
		return Result{}, errInvalid("reasoningEffort is invalid")
	}
	var account *string
	if encoded, ok := raw["providerAccountId"]; ok && string(encoded) != "null" {
		value, err := decodeRawString(raw, "providerAccountId")
		if err != nil {
			return Result{}, err
		}
		if !IsValidProviderAccountID(value) {
			return Result{}, errInvalid("providerAccountId is invalid")
		}
		account = &value
	}
	// Foreign-account switch: only an admin peer (or the local
	// socket, which is never remote) may move an agent onto
	// someone else's provider account.
	if account != nil && *account != "default" && req.Peer.IsRemote() && !req.Peer.IsAdmin() {
		return Result{}, errAdminRequired()
	}
	if s.deps.Store != nil {
		_, found, err := s.deps.Store.Agent(ctx, agentID)
		if err != nil {
			return Result{}, err
		}
		if !found {
			return Result{}, errAgentNotFound()
		}
	}
	if s.deps.Switcher == nil {
		return Result{}, errUnsupported("agent usage limit switching is not available on this host")
	}
	if err := s.deps.Switcher.SwitchAgentUsageLimit(ctx, AgentUsageLimitSwitchRequest{
		AgentID:           agentID,
		Provider:          provider,
		Model:             model,
		ReasoningEffort:   effort,
		ProviderAccountID: account,
	}); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}
