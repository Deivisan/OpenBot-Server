package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
)

// Agent memories routes (agent-memories-v1, agent-memory-limit-v1,
// agent-memory-source-v1, agent-builtin-memory-v1, browsing-memory-v1,
// memory-review-v1) plus the baseline v1 memories CRUD
// (GET/POST/PATCH/DELETE /v1/agents/{id}/memories[...], TEAM_API_ROUTES
// agent.memories) the Bun host serves from route-agent-memories.ts.
//
// Wire shapes follow the pinned contracts:
//   - agent-memories page/selection/inclusion (agent-memories-v1.ts):
//     POST bodies, page size 256, inclusion batch 25, memory text
//     string(500), identifiers at most 128 UTF-16 units (admin-wire).
//   - baseline memories (v1.ts "GET/POST/PATCH memories"): the v1
//     shape carries botId instead of agentId and strips the site
//     (Bun releasedMemory), like the conversation snapshot.
//   - settings snapshots (agent-memory-limit-v1.ts etc.): {limit,
//     choices}, {interval, choices}, {enabled}, {memory},
//     {memory, account}.
//
// Admin gating mirrors Bun: every /v1/admin/... route here is Admin
// (requireAdmin); the inclusion route is Admin too (Bun
// requireAgentLevel "manage" — this host has no per-agent ACL, so
// manage maps to server admin, the same mapping session-settings
// uses). Page/selection reads and the baseline CRUD are member
// routes (Bun "view" / no level check).
//
// Announce policy (the repo invariant: announce only with route +
// producer + test):
//   - agent-memories-v1, agent-memory-limit-v1,
//     agent-builtin-memory-v1, browsing-memory-v1: announced here.
//     Browsing memory announces its preference surface only; the
//     recording effect needs the browser host (follow-up).
//   - agent-memory-source-v1: PARTIAL, unannounced. Reads and the
//     openbot/off updates are real (agent_json flags); the external
//     app choices (hindsight/mem0) need an MCP account + sign-in
//     producer this host does not have, so updates refuse them with
//     the Bun account error instead of storing a fake account.
//   - memory-review-v1: settings served, unannounced. The review job
//     itself is an LLM pass over the memories (Bun
//     memory-review.ts) with no producer here — no background ACP
//     turn scheduler exists to run it — so announcing the capability
//     would advertise a review that never happens. The interval
//     preference persists honestly for when the job lands.
//   - memory-changes-v1: NOT announced, no routes. The contract is a
//     side-projection attaching per-message memoryChanges to
//     conversation snapshots (withConversationMemoryChanges); its
//     producer is the turn pipeline reporting staged remember/forget
//     outcomes, which this host's turn driver does not emit yet.
//     Mutations here fire OnMemoriesChanged so the coordinator can
//     broadcast memories-changed (the skills-changed pattern); the
//     per-message projection is a turn-lane follow-up.

// AgentMemoriesDeps is everything the memories routes need. Store
// answers agent existence; Memories is the agent-memory store
// (*SQLStore in production); Dir is userData (the preference files
// live there under their Bun names); OnMemoriesChanged, when set,
// fires after a successful mutation (the coordinator wires it to
// the bridge memories-changed broadcast, like OnSkillsChanged).
type AgentMemoriesDeps struct {
	Store             Store
	Memories          AgentMemoryStoreIface
	Dir               string
	OnMemoriesChanged func(agentID string)
}

// Capability names (the pinned *-v1 contracts).
const (
	AgentMemoriesCapability      = "agent-memories-v1"
	AgentMemoryLimitCapability   = "agent-memory-limit-v1"
	AgentMemorySourceCapability  = "agent-memory-source-v1"
	AgentBuiltinMemoryCapability = "agent-builtin-memory-v1"
	BrowsingMemoryCapability     = "browsing-memory-v1"
	MemoryReviewCapability       = "memory-review-v1"
	MemoryChangesCapability      = "memory-changes-v1"
)

// Preference file names (application-services.ts).
const (
	agentMemoryLimitPreferenceFile = "openbot-agent-memory-limit-v1.json"
	browsingMemoryPreferenceFile   = "openbot-browsing-memory-v1.json"
	memoryReviewPreferenceFile     = "openbot-memory-review-v1.json"
)

// WithAgentMemories appends the memories routes and announces the
// capabilities whose producers are complete (see the announce policy
// above). Call it once at startup. It returns the capability names
// it announced, for the daemon to log.
func (r *Router) WithAgentMemories(deps AgentMemoriesDeps) []string {
	if deps.Store == nil || deps.Memories == nil {
		return nil
	}
	limitStore := &MemoryLimitStore{Path: filepath.Join(deps.Dir, agentMemoryLimitPreferenceFile)}
	browsingStore := &BrowsingMemoryStore{Path: filepath.Join(deps.Dir, browsingMemoryPreferenceFile)}
	reviewStore := &MemoryReviewStore{Path: filepath.Join(deps.Dir, memoryReviewPreferenceFile)}
	svc := &agentMemoriesService{
		deps:          deps,
		limitStore:    limitStore,
		browsingStore: browsingStore,
		reviewStore:   reviewStore,
	}
	routes := []Route{
		{Method: "POST", Pattern: "/v1/agent-memories/page", Capability: AgentMemoriesCapability, Handler: svc.page},
		{Method: "POST", Pattern: "/v1/agent-memories/selection", Capability: AgentMemoriesCapability, Handler: svc.selection},
		{Method: "POST", Pattern: "/v1/agent-memories/inclusion", Capability: AgentMemoriesCapability, Handler: svc.inclusion, Admin: true},
		{Method: "GET", Pattern: "/v1/agents/{id}/memories", Handler: svc.baselineList},
		{Method: "POST", Pattern: "/v1/agents/{id}/memories", Handler: svc.baselineCreate},
		{Method: "DELETE", Pattern: "/v1/agents/{id}/memories", Handler: svc.baselineClear},
		{Method: "PATCH", Pattern: "/v1/agents/{id}/memories/{memoryId}", Handler: svc.baselineUpdate},
		{Method: "DELETE", Pattern: "/v1/agents/{id}/memories/{memoryId}", Handler: svc.baselineDelete},
		{Method: "POST", Pattern: "/v1/admin/host/agent-memory-limit", Capability: AgentMemoryLimitCapability, Handler: svc.memoryLimitGet, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/host/agent-memory-limit/update", Capability: AgentMemoryLimitCapability, Handler: svc.memoryLimitUpdate, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/host/browsing-memory", Capability: BrowsingMemoryCapability, Handler: svc.browsingMemoryGet, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/host/browsing-memory/update", Capability: BrowsingMemoryCapability, Handler: svc.browsingMemoryUpdate, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/host/memory-review", Capability: MemoryReviewCapability, Handler: svc.memoryReviewGet, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/host/memory-review/update", Capability: MemoryReviewCapability, Handler: svc.memoryReviewUpdate, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/builtin-memory", Capability: AgentBuiltinMemoryCapability, Handler: svc.builtinMemoryGet, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/builtin-memory/update", Capability: AgentBuiltinMemoryCapability, Handler: svc.builtinMemoryUpdate, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/memory-source", Capability: AgentMemorySourceCapability, Handler: svc.memorySourceGet, Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/memory-source/update", Capability: AgentMemorySourceCapability, Handler: svc.memorySourceUpdate, Admin: true},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	attached := []string{}
	for _, name := range []string{
		AgentMemoriesCapability, AgentMemoryLimitCapability,
		AgentBuiltinMemoryCapability, BrowsingMemoryCapability,
	} {
		r.setAnnouncedLocked(name)
		attached = append(attached, name)
	}
	return attached
}

type agentMemoriesService struct {
	deps          AgentMemoriesDeps
	limitStore    *MemoryLimitStore
	browsingStore *BrowsingMemoryStore
	reviewStore   *MemoryReviewStore
}

func (s *agentMemoriesService) changed(agentID string) {
	if s.deps.OnMemoriesChanged != nil {
		s.deps.OnMemoriesChanged(agentID)
	}
}

func (s *agentMemoriesService) requireAgent(ctx context.Context, agentID string) error {
	_, found, err := s.deps.Store.Agent(ctx, agentID)
	if err != nil {
		return err
	}
	if !found {
		return errAgentNotFound()
	}
	return nil
}

// mapAgentMemoryErr maps store errors onto dispatcher errors.
// Selection conflicts/budget follow the Bun producer (400 with the
// Bun message); an unknown memory on the baseline CRUD answers 404
// (Bun leaks a 500 here — a plain Error outside its expected list —
// which this host's consistent not_found replaces; noted deviation).
func mapAgentMemoryErr(err error) error {
	var limitErr *agentMemoryLimitError
	switch {
	case errors.Is(err, ErrAgentMemoryGone):
		return errNotFound("This memory no longer exists.")
	case errors.As(err, &limitErr):
		return errInvalid(limitErr.Error())
	case errors.Is(err, ErrAgentMemoryTextRequired),
		errors.Is(err, ErrAgentMemoryTextTooLong),
		errors.Is(err, ErrAgentMemorySelectionConflict),
		errors.Is(err, ErrAgentMemoryEssentialBudget),
		errors.Is(err, ErrAgentMemoryUserControlled):
		return errInvalid(err.Error())
	case errors.Is(err, ErrAgentNotFound):
		return errAgentNotFound()
	default:
		return err
	}
}

// --- decoders ---------------------------------------------------------------

// decodeMemoryTextField extracts the `text` field of a memories
// create/update body (Bun stringField with maxLength 500): required,
// non-blank, at most 500 UTF-16 units untrimmed. The store trims
// and re-validates.
func decodeMemoryTextField(raw map[string]json.RawMessage) (string, error) {
	value, err := decodeRawString(raw, "text")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(value) == "" {
		return "", errInvalid("Memory text is required.")
	}
	if utf16Len(value) > AgentMemoryTextMax {
		return "", errInvalid("Memory text is too long.")
	}
	return value, nil
}

func decodeRawString(raw map[string]json.RawMessage, key string) (string, error) {
	var value string
	if err := json.Unmarshal(raw[key], &value); err != nil {
		return "", errInvalid(key + " must be a string")
	}
	return value, nil
}

// decodeAfterCursor extracts the page cursor: null or a non-blank
// identifier of at most 128 UTF-16 units (nullable(identifier), and
// the Bun route's stringField default bound).
func decodeAfterCursor(raw map[string]json.RawMessage) (*string, error) {
	encoded := raw["after"]
	if string(encoded) == "null" {
		return nil, nil
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, errInvalid("after must be a string or null")
	}
	if strings.TrimSpace(value) == "" || utf16Len(value) > AgentMemoryIdentifierMax {
		return nil, errInvalid("after is invalid")
	}
	return &value, nil
}

// decodeMemoryIDField extracts a memory id from a body: a non-blank
// string of at most 128 UTF-16 units (requireString identifier).
func decodeMemoryIDField(raw map[string]json.RawMessage, key string) (string, error) {
	value, err := decodeRawString(raw, key)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(value) == "" || utf16Len(value) > AgentMemoryIdentifierMax {
		return "", errInvalid(key + " is invalid")
	}
	return value, nil
}

// decodeCountField extracts a non-negative safe-integer count field
// (the contracts' `count` decoder): a JSON number, integral, >= 0.
func decodeCountField(raw map[string]json.RawMessage, key string) (int, error) {
	var value float64
	if err := json.Unmarshal(raw[key], &value); err != nil {
		return 0, errInvalid(key + " must be a number")
	}
	if value < 0 || value != float64(int64(value)) || value > 9007199254740991 {
		return 0, errInvalid(key + " is invalid")
	}
	return int(value), nil
}

// decodeInclusionChanges decodes the inclusion batch: at most 25
// changes (the contract list bound). An empty batch is a no-op
// success here — the contract list has no minimum (the Bun parse
// wrapper requires 1..25; noted divergence, contract wins).
func decodeInclusionChanges(encoded json.RawMessage) ([]AgentMemorySelectionChange, error) {
	var rawChanges []json.RawMessage
	if err := json.Unmarshal(encoded, &rawChanges); err != nil {
		return nil, errInvalid("changes must be an array")
	}
	if len(rawChanges) > AgentMemoryInclusionBatchSize {
		return nil, errInvalid("changes must hold at most 25 entries")
	}
	changes := make([]AgentMemorySelectionChange, 0, len(rawChanges))
	for _, rawChange := range rawChanges {
		raw, err := decodeExactBody(rawChange, "memoryId", "inclusion", "expectedRevision")
		if err != nil {
			return nil, err
		}
		memoryID, err := decodeMemoryIDField(raw, "memoryId")
		if err != nil {
			return nil, err
		}
		inclusion, err := decodeRawString(raw, "inclusion")
		if err != nil {
			return nil, err
		}
		switch inclusion {
		case "essential", "searchable", "automatic":
		default:
			return nil, errInvalid("inclusion is invalid")
		}
		revision, err := decodeCountField(raw, "expectedRevision")
		if err != nil {
			return nil, err
		}
		changes = append(changes, AgentMemorySelectionChange{
			MemoryID: memoryID, Inclusion: inclusion, ExpectedRevision: revision,
		})
	}
	return changes, nil
}

// --- wire shapes --------------------------------------------------------------

// wireAgentMemory renders one memory for the agent-memories-v1 page
// route (the contract fields; no site).
func wireAgentMemory(memory AgentMemory) map[string]any {
	return map[string]any{
		"id":           memory.ID,
		"agentId":      memory.AgentID,
		"text":         memory.Text,
		"origin":       memory.Origin,
		"sourceTurnId": memory.SourceTurnID,
		"createdAt":    memory.CreatedAt,
		"updatedAt":    memory.UpdatedAt,
	}
}

// wireAgentMemoryV1 renders one memory for the baseline v1 CRUD
// (botId instead of agentId, no site — the v1.ts "GET memories"
// keys).
func wireAgentMemoryV1(memory AgentMemory) map[string]any {
	return map[string]any{
		"id":           memory.ID,
		"botId":        memory.AgentID,
		"text":         memory.Text,
		"origin":       memory.Origin,
		"sourceTurnId": memory.SourceTurnID,
		"createdAt":    memory.CreatedAt,
		"updatedAt":    memory.UpdatedAt,
	}
}

// --- agent-memories-v1 page/selection/inclusion --------------------------------

// page serves POST /v1/agent-memories/page {agentId, after} ->
// {memories, nextCursor}: id-ordered pages of 256.
func (s *agentMemoriesService) page(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "agentId", "after")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	after, err := decodeAfterCursor(raw)
	if err != nil {
		return Result{}, err
	}
	if err := s.requireAgent(ctx, agentID); err != nil {
		return Result{}, err
	}
	memories, hasMore, err := s.deps.Memories.ListAgentMemoriesPage(ctx, agentID, after, AgentMemoryPageSize)
	if err != nil {
		return Result{}, err
	}
	wire := make([]map[string]any, 0, len(memories))
	for _, memory := range memories {
		wire = append(wire, wireAgentMemory(memory))
	}
	var nextCursor *string
	if hasMore && len(memories) > 0 {
		last := memories[len(memories)-1].ID
		nextCursor = &last
	}
	return Result{Status: http.StatusOK, Body: map[string]any{
		"memories":   wire,
		"nextCursor": nextCursor,
	}}, nil
}

// selection serves POST /v1/agent-memories/selection {agentId,
// after} -> {agentId, selections, usedBytes, budgetBytes,
// nextCursor}.
func (s *agentMemoriesService) selection(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "agentId", "after")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	after, err := decodeAfterCursor(raw)
	if err != nil {
		return Result{}, err
	}
	if err := s.requireAgent(ctx, agentID); err != nil {
		return Result{}, err
	}
	selections, usedBytes, budgetBytes, hasMore, err := s.deps.Memories.SelectionPage(ctx, agentID, after, AgentMemoryPageSize)
	if err != nil {
		return Result{}, err
	}
	wire := make([]AgentMemorySelection, 0, len(selections))
	wire = append(wire, selections...)
	var nextCursor *string
	if hasMore && len(selections) > 0 {
		last := selections[len(selections)-1].MemoryID
		nextCursor = &last
	}
	return Result{Status: http.StatusOK, Body: map[string]any{
		"agentId":     agentID,
		"selections":  wire,
		"usedBytes":   usedBytes,
		"budgetBytes": budgetBytes,
		"nextCursor":  nextCursor,
	}}, nil
}

// inclusion serves POST /v1/agent-memories/inclusion {agentId,
// changes} -> {} (the contract's empty response). Order mirrors
// the Bun route: agentId shape, existence, then the batch decode.
func (s *agentMemoriesService) inclusion(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "agentId", "changes")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	if err := s.requireAgent(ctx, agentID); err != nil {
		return Result{}, err
	}
	changes, err := decodeInclusionChanges(raw["changes"])
	if err != nil {
		return Result{}, err
	}
	if err := s.deps.Memories.SetAgentMemoryInclusions(ctx, agentID, changes); err != nil {
		return Result{}, mapAgentMemoryErr(err)
	}
	s.changed(agentID)
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// --- baseline memories CRUD -----------------------------------------------------

func pathAgentID(req Request) (string, error) {
	agentID := req.Params["id"]
	if strings.TrimSpace(agentID) == "" || utf16Len(agentID) > AgentMemoryIdentifierMax*2 {
		return "", errInvalid("invalid agentId")
	}
	return agentID, nil
}

func pathMemoryID(req Request) (string, error) {
	memoryID := req.Params["memoryId"]
	if strings.TrimSpace(memoryID) == "" || utf16Len(memoryID) > AgentMemoryIdentifierMax {
		return "", errInvalid("invalid memoryId")
	}
	return memoryID, nil
}

// baselineList serves GET /v1/agents/{id}/memories -> the memory
// array in store order (newest first).
func (s *agentMemoriesService) baselineList(ctx context.Context, req Request) (Result, error) {
	agentID, err := pathAgentID(req)
	if err != nil {
		return Result{}, err
	}
	if err := s.requireAgent(ctx, agentID); err != nil {
		return Result{}, err
	}
	memories, err := s.deps.Memories.ListAgentMemories(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	wire := make([]map[string]any, 0, len(memories))
	for _, memory := range memories {
		wire = append(wire, wireAgentMemoryV1(memory))
	}
	return Result{Status: http.StatusOK, Body: wire}, nil
}

// baselineCreate serves POST /v1/agents/{id}/memories {text} -> 201
// the saved memory. An existing text returns that fact (still 201,
// Bun parity).
func (s *agentMemoriesService) baselineCreate(ctx context.Context, req Request) (Result, error) {
	agentID, err := pathAgentID(req)
	if err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "text")
	if err != nil {
		return Result{}, err
	}
	text, err := decodeMemoryTextField(raw)
	if err != nil {
		return Result{}, err
	}
	if err := s.requireAgent(ctx, agentID); err != nil {
		return Result{}, err
	}
	memory, err := s.deps.Memories.CreateAgentMemory(ctx, agentID, text, s.limitStore.Load())
	if err != nil {
		return Result{}, mapAgentMemoryErr(err)
	}
	s.changed(agentID)
	return Result{Status: http.StatusCreated, Body: wireAgentMemoryV1(memory)}, nil
}

// baselineUpdate serves PATCH /v1/agents/{id}/memories/{memoryId}
// {text} -> 200 the updated memory.
func (s *agentMemoriesService) baselineUpdate(ctx context.Context, req Request) (Result, error) {
	agentID, err := pathAgentID(req)
	if err != nil {
		return Result{}, err
	}
	memoryID, err := pathMemoryID(req)
	if err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "text")
	if err != nil {
		return Result{}, err
	}
	text, err := decodeMemoryTextField(raw)
	if err != nil {
		return Result{}, err
	}
	if err := s.requireAgent(ctx, agentID); err != nil {
		return Result{}, err
	}
	memory, err := s.deps.Memories.UpdateAgentMemory(ctx, agentID, memoryID, text)
	if err != nil {
		return Result{}, mapAgentMemoryErr(err)
	}
	s.changed(agentID)
	return Result{Status: http.StatusOK, Body: wireAgentMemoryV1(memory)}, nil
}

// baselineDelete serves DELETE /v1/agents/{id}/memories/{memoryId}
// -> {}. (Bun answers 204 empty; this host answers 200 {} like its
// other queue mutations — queueUpdate precedent.)
func (s *agentMemoriesService) baselineDelete(ctx context.Context, req Request) (Result, error) {
	agentID, err := pathAgentID(req)
	if err != nil {
		return Result{}, err
	}
	memoryID, err := pathMemoryID(req)
	if err != nil {
		return Result{}, err
	}
	if err := s.requireAgent(ctx, agentID); err != nil {
		return Result{}, err
	}
	deleted, err := s.deps.Memories.DeleteAgentMemory(ctx, agentID, memoryID)
	if err != nil {
		return Result{}, err
	}
	if !deleted {
		return Result{}, errNotFound("This memory no longer exists.")
	}
	s.changed(agentID)
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// baselineClear serves DELETE /v1/agents/{id}/memories -> {} (all
// memories of the agent removed).
func (s *agentMemoriesService) baselineClear(ctx context.Context, req Request) (Result, error) {
	agentID, err := pathAgentID(req)
	if err != nil {
		return Result{}, err
	}
	if err := s.requireAgent(ctx, agentID); err != nil {
		return Result{}, err
	}
	count, err := s.deps.Memories.ClearAgentMemories(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	if count > 0 {
		s.changed(agentID)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// --- host settings: memory limit, browsing memory, memory review -------------

// memoryLimitGet serves POST /v1/admin/host/agent-memory-limit ->
// {limit, choices}.
func (s *agentMemoriesService) memoryLimitGet(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.limitStore.Snapshot()}, nil
}

// memoryLimitUpdate serves POST /v1/admin/host/agent-memory-limit/update
// {limit} -> the new snapshot. A limit outside the choices answers
// 400 (Bun isAgentMemoryLimit).
func (s *agentMemoriesService) memoryLimitUpdate(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "limit")
	if err != nil {
		return Result{}, err
	}
	limit, err := decodeCountField(raw, "limit")
	if err != nil {
		return Result{}, err
	}
	if !IsAgentMemoryLimit(limit) {
		return Result{}, errInvalid("Agent memory limit is required.")
	}
	if _, err := s.limitStore.Set(limit); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.limitStore.Snapshot()}, nil
}

// browsingMemoryGet serves POST /v1/admin/host/browsing-memory ->
// {enabled}.
func (s *agentMemoriesService) browsingMemoryGet(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"enabled": s.browsingStore.Load()}}, nil
}

// browsingMemoryUpdate serves POST /v1/admin/host/browsing-memory/update
// {enabled} -> the new snapshot.
func (s *agentMemoriesService) browsingMemoryUpdate(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "enabled")
	if err != nil {
		return Result{}, err
	}
	enabled, err := decodeBoolField(raw, "enabled")
	if err != nil {
		return Result{}, errInvalid("Browsing memory setting is required.")
	}
	if _, err := s.browsingStore.Set(enabled); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"enabled": enabled}}, nil
}

// memoryReviewGet serves POST /v1/admin/host/memory-review ->
// {interval, choices}. Served but unannounced (see file header).
func (s *agentMemoriesService) memoryReviewGet(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.reviewStore.Snapshot()}, nil
}

// memoryReviewUpdate serves POST /v1/admin/host/memory-review/update
// {interval} -> the new snapshot.
func (s *agentMemoriesService) memoryReviewUpdate(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "interval")
	if err != nil {
		return Result{}, err
	}
	interval, err := decodeCountField(raw, "interval")
	if err != nil {
		return Result{}, err
	}
	if !IsMemoryReviewInterval(interval) {
		return Result{}, errInvalid("Memory review interval is required.")
	}
	if _, err := s.reviewStore.Set(interval); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.reviewStore.Snapshot()}, nil
}

// --- per-agent settings: builtin memory, memory source --------------------------

// builtinMemoryGet serves POST /v1/admin/agents/builtin-memory
// {agentId} -> {memory}: whether the builtin (OpenBot) memory is
// the agent's active source (agentOpenBotMemoryActive).
func (s *agentMemoriesService) builtinMemoryGet(ctx context.Context, req Request) (Result, error) {
	agentID, err := decodeAgentID(req.Body)
	if err != nil {
		return Result{}, err
	}
	memory, source, found, err := s.deps.Memories.AgentMemoryFlags(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	if !found {
		return Result{}, errAgentNotFound()
	}
	active := AgentMemoryChoiceOf(memory, source) == AgentMemoryChoiceOpenBot
	return Result{Status: http.StatusOK, Body: map[string]any{"memory": active}}, nil
}

// builtinMemoryUpdate serves POST /v1/admin/agents/builtin-memory/update
// {agentId, memory} -> {memory}. Like Bun it also clears any
// external memory source (and, in Bun, removes the old memory MCP
// app server — this host has no MCP app producer to remove).
func (s *agentMemoriesService) builtinMemoryUpdate(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "agentId", "memory")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	memory, err := decodeBoolField(raw, "memory")
	if err != nil {
		return Result{}, err
	}
	if _, _, found, err := s.deps.Memories.AgentMemoryFlags(ctx, agentID); err != nil {
		return Result{}, err
	} else if !found {
		return Result{}, errAgentNotFound()
	}
	if err := s.deps.Memories.SetAgentMemoryFlags(ctx, agentID, &memory, nil, true); err != nil {
		return Result{}, mapAgentMemoryErr(err)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"memory": memory}}, nil
}

// memorySourceSnapshot renders the memory-source settings answer
// {memory, account}: the account is the external app's MCP server
// when a source is stored. This host has no MCP server list or
// sign-in state, so the name is the app display name and signedIn
// is honestly false.
func (s *agentMemoriesService) memorySourceSnapshot(ctx context.Context, agentID string) (map[string]any, error) {
	memory, source, found, err := s.deps.Memories.AgentMemoryFlags(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errAgentNotFound()
	}
	choice := AgentMemoryChoiceOf(memory, source)
	var account any
	if source != nil && IsAgentMemoryApp(choice) {
		account = map[string]any{
			"mcpServerId": source.MCPServerID,
			"name":        truncateUTF16(AgentMemoryAppNames[source.App], 200),
			"signedIn":    false,
		}
	}
	return map[string]any{"memory": choice, "account": account}, nil
}

// memorySourceGet serves POST /v1/admin/agents/memory-source
// {agentId} -> {memory, account}.
func (s *agentMemoriesService) memorySourceGet(ctx context.Context, req Request) (Result, error) {
	agentID, err := decodeAgentID(req.Body)
	if err != nil {
		return Result{}, err
	}
	body, err := s.memorySourceSnapshot(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: body}, nil
}

// memorySourceUpdate serves POST /v1/admin/agents/memory-source/update
// {agentId, memory, mcpServerId?} -> {memory, account}. The
// external app choices refuse with the Bun account error (no MCP
// account producer here); the capability stays unannounced.
func (s *agentMemoriesService) memorySourceUpdate(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeAdminBody(req.Body, []string{"agentId", "memory"}, []string{"mcpServerId"})
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	choice, err := decodeRawString(raw, "memory")
	if err != nil {
		return Result{}, err
	}
	if utf16Len(choice) > 64 || !IsAgentMemoryChoice(choice) {
		return Result{}, errInvalid("memory is invalid")
	}
	hasMCP := false
	if _, ok := raw["mcpServerId"]; ok {
		if _, err := decodeMemoryIDField(raw, "mcpServerId"); err != nil {
			return Result{}, err
		}
		hasMCP = true
	}
	if IsAgentMemoryApp(choice) != hasMCP {
		return Result{}, errInvalid("Invalid memory source.")
	}
	if _, _, found, err := s.deps.Memories.AgentMemoryFlags(ctx, agentID); err != nil {
		return Result{}, err
	} else if !found {
		return Result{}, errAgentNotFound()
	}
	if IsAgentMemoryApp(choice) {
		// Bun requires a signed-in MCP account owned by the app
		// (requireMemoryApp); this host has no such producer.
		return Result{}, errInvalid("Sign in to the memory app for this agent first.")
	}
	enabled := choice == AgentMemoryChoiceOpenBot
	if err := s.deps.Memories.SetAgentMemoryFlags(ctx, agentID, &enabled, nil, true); err != nil {
		return Result{}, mapAgentMemoryErr(err)
	}
	body, err := s.memorySourceSnapshot(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: body}, nil
}
