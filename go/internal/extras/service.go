package extras

import (
	"context"
	"encoding/json"
	"time"
)

// Service is the extras surface: the four local-file stores, the
// install gate, and the optional remote producers (publisher,
// installer, creators, agent roster). The coordinator builds it from
// userData and wires its routes into the Team API dispatcher at merge
// time; until the remote producers exist, their routes answer honest
// 400s and their capabilities stay unannounced.
type Service struct {
	Dashboard *DashboardStore
	Pins      *PinsStore
	Layout    *LayoutStore
	Library   *LibraryFoldersStore
	Staged    *StagedImportsStore
	Gate      Gate

	// Publisher publishes/unpublishes templates (remote marketplace).
	// Nil means publish/unpublish are honestly unsupported.
	Publisher Publisher
	// Installer installs agents (remote marketplace + templates).
	// Nil means installs are honestly unsupported (besides the gate).
	Installer Installer
	// AgentSource supplies the agent data a template preview is built
	// from. Nil means preview is honestly unsupported.
	AgentSource func(agentID string) (TemplateAgent, bool)
	// Creator creates agents/channels from a staged import. Nil means
	// apply is honestly unsupported.
	Creator AgentCreator
	// HermesCreator creates agents from a Hermes preview. Nil means
	// Hermes apply is honestly unsupported.
	HermesCreator HermesCreator
	// HermesHomeDir is the Hermes home scanned by the read route.
	// Empty means HermesHome().
	HermesHomeDir string
	// AgentExists reports whether an agent id is known (the roster).
	AgentExists func(agentID string) bool
	// HiddenAgents reports whether an agent id is hidden from the
	// viewer (the user-hidden list, internal/hidden). Nil means
	// nothing is hidden. It is a live predicate — the store is
	// consulted on every read, so hide/unhide reflects on the next
	// snapshot without rewiring. The daemon wires it in AttachAdmin.
	HiddenAgents func(agentID string) bool
	// OnAgentsChanged, when set, fires after an install (marketplace
	// or template) or an import apply (agent import or Hermes)
	// creates an agent — the `agents-changed` broadcast (issue #29;
	// Bun emits it on every agent create). It never fires on a failed
	// install/import. Nil means no broadcast.
	OnAgentsChanged func()
	// KnownAgentIDs is the roster order (used by move-agent).
	KnownAgentIDs []string
	// FileAgent reports the owner of a file id for library placement.
	FileAgent func(fileID string) (string, bool)
}

// LoadService loads the extras stores from a userData directory. A
// store that fails to load yields the empty store and a warning in the
// returned slice (the Bun host warns and serves empty); the service
// still works.
func LoadService(userData string) (*Service, []error) {
	svc := &Service{
		Gate:          Gate{},
		AgentExists:   func(string) bool { return false },
		KnownAgentIDs: []string{},
		FileAgent:     func(string) (string, bool) { return "", false },
	}
	var warnings []error
	dashboard, err := LoadDashboard(userData)
	if err != nil {
		warnings = append(warnings, err)
	}
	svc.Dashboard = dashboard
	pins, err := LoadPins(userData)
	if err != nil {
		warnings = append(warnings, err)
	}
	svc.Pins = pins
	layout, err := LoadLayout(userData)
	if err != nil {
		warnings = append(warnings, err)
	}
	svc.Layout = layout
	library, err := LoadLibraryFolders(userData)
	if err != nil {
		warnings = append(warnings, err)
	}
	svc.Library = library
	staged, err := LoadStagedImports(userData)
	if err != nil {
		warnings = append(warnings, err)
	}
	svc.Staged = staged
	return svc, warnings
}

// Routes builds the extras route table. Served routes get a handler;
// routes without a producer get nil (honest 400, capability not
// announced).
func (s *Service) Routes() []Route {
	return []Route{
		{Method: "GET", Path: "/v1/dashboard", Capability: "dashboard-v1", Handler: s.handleDashboardRead},
		{Method: "POST", Path: "/v1/dashboard/actions", Capability: "dashboard-v1", Handler: s.handleDashboardActions},
		{Method: "POST", Path: "/v1/sidebar-pins", Capability: "sidebar-pins-v1", Handler: s.handlePinsRead},
		{Method: "POST", Path: "/v1/sidebar-pins/set", Capability: "sidebar-pins-v1", Handler: s.handlePinsSet},
		{Method: "POST", Path: "/v1/sidebar-pins/seed", Capability: "sidebar-pins-v1", Handler: s.handlePinsSet},
		{Method: "GET", Path: "/v1/sidebar-folders", Capability: "sidebar-folders-v1", Handler: s.handleLayoutRead},
		{Method: "POST", Path: "/v1/sidebar-folders/actions", Capability: "sidebar-folders-v1", Handler: s.handleLayoutActions},
		{Method: "GET", Path: "/v1/library-folders", Capability: "library-folders-v1", Handler: s.handleLibraryRead},
		{Method: "POST", Path: "/v1/library-folders/actions", Capability: "library-folders-v1", Handler: s.handleLibraryActions},
		{Method: "POST", Path: "/v1/admin/agents/template-preview", Capability: "agent-publish-v1", Handler: s.handleTemplatePreview},
		{Method: "POST", Path: "/v1/admin/agents/template-publish", Capability: "agent-publish-v1", Handler: s.handleTemplatePublish},
		{Method: "POST", Path: "/v1/admin/agents/template-unpublish", Capability: "agent-publish-v1", Handler: s.handleTemplateUnpublish},
		{Method: "POST", Path: "/v1/admin/agents/install-marketplace", Capability: "agent-install-v1", Handler: s.handleInstallMarketplace},
		{Method: "POST", Path: "/v1/admin/agents/install-template", Capability: "agent-install-v1", Handler: s.handleInstallTemplate},
		{Method: "POST", Path: "/v1/agent-import/stage", Capability: "agent-import-v1", Handler: s.handleImportStage},
		{Method: "POST", Path: "/v1/agent-import/apply", Capability: "agent-import-v1", Handler: s.handleImportApply},
		{Method: "POST", Path: "/v1/agent-import/discard", Capability: "agent-import-v1", Handler: s.handleImportDiscard},
		{Method: "POST", Path: "/v1/hermes-import/read", Capability: "hermes-import-v1", Handler: s.handleHermesRead},
		{Method: "POST", Path: "/v1/hermes-import/apply", Capability: "hermes-import-v1", Handler: s.handleHermesApply},
		{Method: "POST", Path: "/v1/hermes-import/discard", Capability: "hermes-import-v1", Handler: s.handleHermesDiscard},
	}
}

// Dispatch routes one request, with the same semantics as the teamapi
// dispatcher: unknown path 404, known path under a wrong method 405,
// known route without a producer honest 400.
func (s *Service) Dispatch(ctx context.Context, method, path string, body json.RawMessage) Result {
	return s.DispatchMember(ctx, method, path, "", body)
}

// DispatchMember is Dispatch with the requesting member id (pins are
// per-member).
func (s *Service) DispatchMember(ctx context.Context, method, path, member string, body json.RawMessage) Result {
	routes := s.Routes()
	pathKnown := false
	for i := range routes {
		if routes[i].Path != path {
			continue
		}
		pathKnown = true
		if routes[i].Method != method {
			continue
		}
		if routes[i].Handler == nil {
			return errorResult(errUnsupported("route not served by this host"))
		}
		result, err := routes[i].Handler(ctx, Request{Method: method, Path: path, Member: member, Body: body})
		if err != nil {
			if rpcErr, ok := err.(*Error); ok {
				return errorResult(rpcErr)
			}
			if refusal, ok := err.(*DashboardRefusal); ok {
				return errorResult(&Error{Code: "dashboard_refused", Message: refusal.Error(), Status: 400})
			}
			if refusal, ok := err.(*LibraryFolderRefusal); ok {
				return errorResult(&Error{Code: "library_folder_refused", Message: refusal.Error(), Status: 400})
			}
			return errorResult(&Error{Code: "host_error", Message: "internal error", Status: 500})
		}
		return Result{Status: 200, Body: result}
	}
	if pathKnown {
		return errorResult(&Error{Code: "method_not_allowed", Message: "method not allowed", Status: 405})
	}
	return errorResult(errNotFound("route not found"))
}

// decodeBody unmarshals a request body into target; an empty body
// decodes as the zero value.
func decodeBody(body json.RawMessage, target any) error {
	if len(body) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, target); err != nil {
		return errInvalid("invalid request body")
	}
	return nil
}

func (s *Service) handleDashboardRead(ctx context.Context, req Request) (any, error) {
	return SnapshotView(s.Dashboard.Snapshot()), nil
}

func (s *Service) handleDashboardActions(ctx context.Context, req Request) (any, error) {
	var action DashboardAction
	if err := decodeBody(req.Body, &action); err != nil {
		return nil, err
	}
	if err := DecodeDashboardAction(action); err != nil {
		return nil, err
	}
	now := nowRFC3339()
	next, err := s.Dashboard.Mutate(DashboardChange{Type: action.Type, Action: action}, now)
	if err != nil {
		return nil, err
	}
	return SnapshotView(next), nil
}

// VisibleLayout returns the sidebar layout snapshot with hidden
// agents filtered out of the assignments and the agent order. It is
// the snapshot both read paths answer (GET /v1/sidebar-folders and
// the bridge REF). Without a layout store it answers the empty
// layout, never a panic.
func (s *Service) VisibleLayout() SidebarLayout {
	if s == nil || s.Layout == nil {
		return EmptySidebarLayout
	}
	return VisibleLayout(s.Layout.Layout(), s.HiddenAgents)
}

// VisibleLibraryFolders returns the library folders snapshot with
// hidden agents filtered out of the folders and the placement. It is
// the snapshot both library paths answer (GET /v1/library-folders
// and POST /v1/library-folders/actions). Without a library store it
// answers the empty snapshot, never a panic.
func (s *Service) VisibleLibraryFolders() LibraryFoldersSnapshot {
	if s == nil || s.Library == nil {
		return EmptyLibraryFolders
	}
	return VisibleLibraryFolders(s.Library.Snapshot(), s.HiddenAgents)
}

func (s *Service) handlePinsRead(ctx context.Context, req Request) (any, error) {
	return s.Pins.GetVisible(req.Member, s.HiddenAgents), nil
}

func (s *Service) handlePinsSet(ctx context.Context, req Request) (any, error) {
	var body struct {
		Items       []SidebarPin `json:"items"`
		FolderItems []SidebarPin `json:"folderItems"`
	}
	if err := decodeBody(req.Body, &body); err != nil {
		return nil, err
	}
	// Fresh pins for hidden agents are dropped before the store
	// (Bun route-sidebar-pins.ts: visible()), mirroring the read
	// filter; the store keeps previously-stored hidden pins.
	items := body.Items
	folderItems := body.FolderItems
	if items != nil {
		items = filterVisiblePins(items, s.HiddenAgents)
	}
	if folderItems != nil {
		folderItems = filterVisiblePins(folderItems, s.HiddenAgents)
	}
	return s.Pins.SetVisible(req.Member, items, folderItems, s.HiddenAgents, nowRFC3339())
}

func (s *Service) handleLayoutRead(ctx context.Context, req Request) (any, error) {
	return s.VisibleLayout(), nil
}

func (s *Service) handleLayoutActions(ctx context.Context, req Request) (any, error) {
	var action SidebarLayoutAction
	if err := decodeBody(req.Body, &action); err != nil {
		return nil, err
	}
	// A hidden agent id in the action answers 404 `agent_not_found`
	// (Bun route-sidebar-folders.ts), before the store validates
	// anything else.
	if s.HiddenAgents != nil {
		for _, agentID := range []string{action.AgentID, stringOrEmpty(action.BeforeAgentID)} {
			if agentID != "" && s.HiddenAgents(agentID) {
				return nil, errAgentNotFound()
			}
		}
	}
	return s.Layout.Mutate(action, s.AgentExists, s.KnownAgentIDs)
}

func (s *Service) handleLibraryRead(ctx context.Context, req Request) (any, error) {
	return s.VisibleLibraryFolders(), nil
}

func (s *Service) handleLibraryActions(ctx context.Context, req Request) (any, error) {
	var action LibraryFolderAction
	if err := decodeBody(req.Body, &action); err != nil {
		return nil, err
	}
	folderCtx := LibraryFolderContext{AgentExists: s.AgentExists, FileAgent: s.FileAgent}
	// An action naming a hidden agent answers 404 `agent_not_found`
	// (Bun route-library-folders.ts: requireFolderAccess), before
	// the store validates anything else.
	if s.HiddenAgents != nil {
		for _, agentID := range libraryActionAgentIDs(s.Library.Snapshot(), action, folderCtx) {
			if s.HiddenAgents(agentID) {
				return nil, errAgentNotFound()
			}
		}
	}
	if _, err := s.Library.Mutate(action, folderCtx); err != nil {
		return nil, err
	}
	// The change path answers the visible snapshot, like the Bun
	// route (visible(snapshot) after the change).
	return s.VisibleLibraryFolders(), nil
}

func (s *Service) handleTemplatePreview(ctx context.Context, req Request) (any, error) {
	var body struct {
		AgentID string `json:"agentId"`
	}
	if err := decodeBody(req.Body, &body); err != nil {
		return nil, err
	}
	if s.AgentSource == nil {
		return nil, errUnsupported("template preview is not supported by this host")
	}
	agent, ok := s.AgentSource(body.AgentID)
	if !ok {
		return nil, errNotFound("agent not found")
	}
	return PreviewTemplate(agent)
}

func (s *Service) handleTemplatePublish(ctx context.Context, req Request) (any, error) {
	var body struct {
		AgentID string `json:"agentId"`
		Card    string `json:"card"`
	}
	if err := decodeBody(req.Body, &body); err != nil {
		return nil, err
	}
	return PublishTemplate(s.Publisher, body.AgentID, body.Card)
}

func (s *Service) handleTemplateUnpublish(ctx context.Context, req Request) (any, error) {
	var body struct {
		AgentID string `json:"agentId"`
	}
	if err := decodeBody(req.Body, &body); err != nil {
		return nil, err
	}
	if err := UnpublishTemplate(s.Publisher, body.AgentID); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (s *Service) handleInstallMarketplace(ctx context.Context, req Request) (any, error) {
	var input InstallMarketplaceInput
	if err := decodeBody(req.Body, &input); err != nil {
		return nil, err
	}
	result, err := InstallFromMarketplace(s.Gate, s.Installer, input)
	if err != nil {
		return nil, err
	}
	s.notifyAgentsChanged()
	return result, nil
}

func (s *Service) handleInstallTemplate(ctx context.Context, req Request) (any, error) {
	var input InstallTemplateInput
	if err := decodeBody(req.Body, &input); err != nil {
		return nil, err
	}
	result, err := InstallFromTemplate(s.Gate, s.Installer, input)
	if err != nil {
		return nil, err
	}
	s.notifyAgentsChanged()
	return result, nil
}

func (s *Service) handleImportStage(ctx context.Context, req Request) (any, error) {
	// The stage body is the raw zip bytes, base64 is not used: the
	// app uploads the archive as the request body. The coordinator
	// passes the bytes through as the raw body.
	preview, err := StageArchive(req.Body, nil)
	if err != nil {
		return nil, err
	}
	if err := s.Staged.Put(preview.Token, "agent", preview); err != nil {
		return nil, err
	}
	return preview, nil
}

func (s *Service) handleImportApply(ctx context.Context, req Request) (any, error) {
	var body struct {
		Token       string   `json:"token"`
		Keys        []string `json:"keys"`
		ChannelKeys []string `json:"channelKeys"`
		Timezone    string   `json:"timezone"`
	}
	if err := decodeBody(req.Body, &body); err != nil {
		return nil, err
	}
	staged, ok := s.Staged.Get(body.Token)
	if !ok || staged.Kind != "agent" {
		return nil, errInvalid("unknown import token")
	}
	var preview AgentImportPreview
	if err := json.Unmarshal(staged.Preview, &preview); err != nil {
		return nil, err
	}
	if s.Creator == nil {
		return nil, errUnsupported("agent import is not supported by this host")
	}
	result, err := ApplyAgentImport(preview, body.Token, body.Keys, body.ChannelKeys, body.Timezone, s.Creator)
	if err != nil {
		return nil, err
	}
	_ = s.Staged.Delete(body.Token)
	s.notifyAgentsChanged()
	return result, nil
}

func (s *Service) handleImportDiscard(ctx context.Context, req Request) (any, error) {
	var body struct {
		Token string `json:"token"`
	}
	if err := decodeBody(req.Body, &body); err != nil {
		return nil, err
	}
	_ = s.Staged.Delete(body.Token)
	return map[string]any{}, nil
}

func (s *Service) handleHermesRead(ctx context.Context, req Request) (any, error) {
	home := s.HermesHomeDir
	if home == "" {
		home = HermesHome()
	}
	preview, err := ReadHermesHome(home)
	if err != nil {
		return nil, err
	}
	if err := ValidateHermesPreview(preview); err != nil {
		return nil, err
	}
	if err := s.Staged.Put(preview.Token, "hermes", preview); err != nil {
		return nil, err
	}
	return preview, nil
}

func (s *Service) handleHermesApply(ctx context.Context, req Request) (any, error) {
	var input HermesApplyInput
	if err := decodeBody(req.Body, &input); err != nil {
		return nil, err
	}
	staged, ok := s.Staged.Get(input.Token)
	if !ok || staged.Kind != "hermes" {
		return nil, errInvalid("unknown Hermes import token")
	}
	var preview HermesImportPreview
	if err := json.Unmarshal(staged.Preview, &preview); err != nil {
		return nil, err
	}
	// Validate the request before the capability check: an empty (or
	// over-max) profile selection is an invalid request, not an
	// unsupported host.
	if len(input.Profiles) == 0 || len(input.Profiles) > HermesMaxProfiles {
		return nil, errInvalid("invalid Hermes profile selection")
	}
	if s.HermesCreator == nil {
		return nil, errUnsupported("Hermes import is not supported by this host")
	}
	result, err := ApplyHermesImport(preview, input, s.HermesCreator)
	if err != nil {
		return nil, err
	}
	_ = s.Staged.Delete(input.Token)
	s.notifyAgentsChanged()
	return result, nil
}

func (s *Service) handleHermesDiscard(ctx context.Context, req Request) (any, error) {
	var body struct {
		Token string `json:"token"`
	}
	if err := decodeBody(req.Body, &body); err != nil {
		return nil, err
	}
	_ = s.Staged.Delete(body.Token)
	return map[string]any{}, nil
}

// nowRFC3339 returns the current UTC time in RFC3339. The dashboard
// and pins stamp it on changed snapshots. Tests pass their own
// timestamps; this is only the handler default.
func nowRFC3339() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}
