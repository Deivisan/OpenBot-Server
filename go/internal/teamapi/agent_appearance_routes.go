// Routes for agent-colors-v1 and chat-colors-v1 (agent_appearance.go
// is the persistence layer), attached by WithAgentAppearance (the
// WithAgentTaskLimit pattern: append routes, ensure the manifest
// entry idempotently, announce only with a producer).
//
// Wire shapes follow the pinned contracts:
//
//   - agent-colors-v1: POST /v1/agent-colors {} -> {agents} (member
//     read) and /v1/agent-colors/set {agentId, color|null} -> the
//     fresh snapshot. The set is Admin (the Bun settings surface
//     gates color writes to server admins — the same mapping
//     agent-memories inclusion uses for Bun "manage").
//   - chat-colors-v1: POST /v1/chat-colors {} -> {agents, members}
//     and /v1/chat-colors/set {agentId, color|null} -> the fresh
//     snapshot. Set input names an agent only (the codec has no
//     member color write); members ride read-only from the
//     MemberChatColorsFunc seam.
//
// Hidden filtering mirrors Bun: the snapshots drop hidden agents
// and a set naming a hidden agent answers 404 `agent_not_found`
// (requireVisibleBodyAgent parity, checked in the handler because
// these prefixes are not in the dispatcher's body check list).
//
// Announce policy (announce only with route + producer + test):
// both capabilities announce when the appearance store is wired.
// The chat members list serves the seam sanitized, or an honest
// empty list while no seam is wired (see agent_appearance.go).
//
// Mutations fire OnAgentColorsChanged / OnChatColorsChanged with the
// fresh hidden-filtered snapshot (the coordinator wires them to the
// bridge `agent-colors-changed` / `chat-colors-changed` broadcasts,
// the memories-changed pattern); the REST snapshot is complete
// without the hooks.
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

// MemberChatColorsFunc is the chat-colors members seam: the team
// member roster's chat colors (MemberColors in Bun, projected from
// the member records). A nil func serves an honest empty members
// list; the daemon owns the roster and wires it when it can.
type MemberChatColorsFunc func(ctx context.Context) ([]MemberChatColorEntry, error)

// AgentAppearanceDeps is everything the appearance routes need.
type AgentAppearanceDeps struct {
	Store                AgentAppearanceStore
	Members              MemberChatColorsFunc
	OnAgentColorsChanged func(snapshot AgentColorsSnapshot)
	OnChatColorsChanged  func(snapshot ChatColorsSnapshot)
}

// WithAgentAppearance appends the colors routes and announces
// agent-colors-v1 and chat-colors-v1. Call it once at startup; with
// no store it is a no-op (no routes, nothing announced). It returns
// the capability names it announced, for the daemon to log.
func (r *Router) WithAgentAppearance(deps AgentAppearanceDeps) []string {
	if deps.Store == nil {
		return nil
	}
	svc := &agentAppearanceService{deps: deps}
	routes := []Route{
		{Method: "POST", Pattern: "/v1/agent-colors", Capability: AgentColorsCapability, Handler: svc.agentRead},
		{Method: "POST", Pattern: "/v1/agent-colors/set", Capability: AgentColorsCapability, Handler: svc.agentSet, Admin: true},
		{Method: "POST", Pattern: "/v1/chat-colors", Capability: ChatColorsCapability, Handler: svc.chatRead},
		{Method: "POST", Pattern: "/v1/chat-colors/set", Capability: ChatColorsCapability, Handler: svc.chatSet, Admin: true},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(AgentColorsCapability, routeRefsOf(routes[:2]))
	r.ensureCapabilityDefLocked(ChatColorsCapability, routeRefsOf(routes[2:]))
	r.setAnnouncedLocked(AgentColorsCapability)
	r.setAnnouncedLocked(ChatColorsCapability)
	return []string{AgentColorsCapability, ChatColorsCapability}
}

type agentAppearanceService struct {
	deps AgentAppearanceDeps
}

// mapAgentAppearanceErr maps store errors onto dispatcher errors.
func mapAgentAppearanceErr(err error) error {
	if errors.Is(err, ErrAgentNotFound) {
		return errAgentNotFound()
	}
	return err
}

// checkAppearanceHidden refuses a hidden agent addressed by a colors
// route the dispatcher's body check does not cover.
func checkAppearanceHidden(req Request, agentID string) error {
	if req.HiddenAgents[agentID] {
		return errAgentNotFound()
	}
	return nil
}

// decodeNullableColorField decodes a set body's color field: null
// clears (nil), otherwise a `#rrggbb` lowercase string. Anything
// else is a 400 with the Bun codec message for the surface.
func decodeNullableColorField(raw map[string]json.RawMessage, invalidMessage string) (*string, error) {
	if string(raw["color"]) == "null" {
		return nil, nil
	}
	value, err := decodeRawString(raw, "color")
	if err != nil || !IsValidAvatarColor(value) {
		return nil, errInvalid(invalidMessage)
	}
	return &value, nil
}

func (s *agentAppearanceService) agentSnapshot(ctx context.Context, hidden map[string]bool) (AgentColorsSnapshot, error) {
	entries, err := s.deps.Store.AgentAvatarColors(ctx)
	if err != nil {
		return AgentColorsSnapshot{}, err
	}
	entries = filterHiddenColorEntries(sanitizeAgentColorEntries(entries, AgentColorsListCap), hidden)
	return AgentColorsSnapshot{Agents: entries}, nil
}

func (s *agentAppearanceService) chatSnapshot(ctx context.Context, hidden map[string]bool) (ChatColorsSnapshot, error) {
	entries, err := s.deps.Store.AgentChatColors(ctx)
	if err != nil {
		return ChatColorsSnapshot{}, err
	}
	entries = filterHiddenColorEntries(sanitizeAgentColorEntries(entries, ChatColorsAgentsListCap), hidden)
	members := []MemberChatColorEntry{}
	if s.deps.Members != nil {
		roster, err := s.deps.Members(ctx)
		if err != nil {
			return ChatColorsSnapshot{}, err
		}
		members = sanitizeMemberChatColorEntries(roster, ChatColorsMembersCap)
	}
	return ChatColorsSnapshot{Agents: entries, Members: members}, nil
}

// agentRead serves POST /v1/agent-colors {} -> {agents}.
func (s *agentAppearanceService) agentRead(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	snapshot, err := s.agentSnapshot(ctx, req.HiddenAgents)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: snapshot}, nil
}

// agentSet serves POST /v1/agent-colors/set {agentId, color} ->
// {agents}. Null clears the agent's avatarColor.
func (s *agentAppearanceService) agentSet(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "agentId", "color")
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
	color, err := decodeNullableColorField(raw, "Invalid agent color.")
	if err != nil {
		return Result{}, err
	}
	if err := checkAppearanceHidden(req, agentID); err != nil {
		return Result{}, err
	}
	if err := s.deps.Store.SetAgentAvatarColor(ctx, agentID, color); err != nil {
		return Result{}, mapAgentAppearanceErr(err)
	}
	snapshot, err := s.agentSnapshot(ctx, req.HiddenAgents)
	if err != nil {
		return Result{}, err
	}
	if s.deps.OnAgentColorsChanged != nil {
		s.deps.OnAgentColorsChanged(snapshot)
	}
	return Result{Status: http.StatusOK, Body: snapshot}, nil
}

// chatRead serves POST /v1/chat-colors {} -> {agents, members}.
func (s *agentAppearanceService) chatRead(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	snapshot, err := s.chatSnapshot(ctx, req.HiddenAgents)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: snapshot}, nil
}

// chatSet serves POST /v1/chat-colors/set {agentId, color} ->
// {agents, members}. Null clears the agent's chatColor.
func (s *agentAppearanceService) chatSet(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "agentId", "color")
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
	color, err := decodeNullableColorField(raw, "Invalid chat color.")
	if err != nil {
		return Result{}, err
	}
	if err := checkAppearanceHidden(req, agentID); err != nil {
		return Result{}, err
	}
	if err := s.deps.Store.SetAgentChatColor(ctx, agentID, color); err != nil {
		return Result{}, mapAgentAppearanceErr(err)
	}
	snapshot, err := s.chatSnapshot(ctx, req.HiddenAgents)
	if err != nil {
		return Result{}, err
	}
	if s.deps.OnChatColorsChanged != nil {
		s.deps.OnChatColorsChanged(snapshot)
	}
	return Result{Status: http.StatusOK, Body: snapshot}, nil
}
