// Admin dispatcher: the Team API routes for skills, vault and extras.
//
// The producers live in internal/skills, internal/vault and
// internal/extras; this file only translates the wire codecs (the
// pinned contracts in packages/contracts/src/team-protocol/, fork pin
// e65d5921e7, and the Bun route files in src/main/team-api/) into
// calls on those producers. Route shapes:
//
//   - skills (skills-admin-v1, skill-library-v1, skill-learning-v1,
//     github-skills-v1): list/install/uninstall/set-enabled, library
//     list/delete, learning settings/update, suggestion save, GitHub
//     read. skill-problems-v1 has no HTTP route (problems ride in the
//     installed-skill `problem` field) and skills-events-v1 has none
//     either (the `skills-changed` event); both capabilities are
//     announced with the rest because their producers exist.
//   - vault (vault-v1..v4): list/save/delete/reveal/reset per version
//     plus codes on v3/v4. The wire shaping per version mirrors
//     route-vault.ts: v1 hides apiKey items and strips hasTwoStep and
//     agents; v2 adds apiKey and the `key` reveal field; v3 adds
//     twoStepKey and codes; v4 keeps agents. vault-import-v1 has no
//     producer (the Go vault has no CSV importer): the route is
//     declared with a nil handler and answers an honest 400.
//   - extras: the service's own route table, translated one-to-one;
//     capabilities follow extras.Capabilities().
//
// Wiring seam: Router.AddAdminRoutes attaches the producers once at
// startup (the daemon's AttachAdmin) and flips the manifest entries to
// announced. Until it is called the routes do not exist (404), not
// honest 400: unlike session-settings and speech, the admin routes are
// appended by the seam (the connectors pattern), not pre-declared.
//
// Member checks (requireAdmin, hidden agents) ARE enforced here: the
// Router gates Admin routes by the peer's role in DispatchQuery and
// answers 404 for hidden agent ids (path/query/body) plus drops hidden
// ids from GET /v1/agents. The bridge threads the role through
// PeerContext; the local socket (empty peer) is never gated. Pins are
// per-member through Request.Member.
package teamapi

import (
	"context"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// SkillsDeps is the skills producer set the admin routes need. The
// library and the marketplace are built per request from the agent
// roster (the roster changes when agents are created), so only the
// roots and the file-backed stores are held here.
type SkillsDeps struct {
	// LibraryRoot holds published local skills:
	// <userData>/local-skills (LocalSkillLibrary in the fork).
	LibraryRoot string
	// HomeDir is the home directory ($HOME); home skills live in
	// <HomeDir>/.agents/skills. "" disables home skills.
	HomeDir string
	// GitHub reads public-repo skills (unauthenticated API).
	GitHub *skills.GitHubSource
	// Learning is the skill-learning preference store.
	Learning *skills.LearningStore
	// Suggestions records saved skill suggestions.
	Suggestions *skills.SuggestionStore
}

// AdminDeps is everything the admin routes need. Store is the agent
// roster (workspaces resolve from it at request time); WorkDir is the
// daemon workdir (agent workspaces live in <WorkDir>/Agents/<id>, the
// Rust blueprint's agent_workspace). Vault and Extras are the shared
// instances the daemon built; nil means that surface is skipped (its
// routes stay unknown). OnSkillsChanged, when set, fires after a
// skill install/uninstall/set-enabled (the `skills-changed` event;
// the daemon logs it until the bridge owns the event stream).
type AdminDeps struct {
	Store           Store
	WorkDir         string
	Skills          SkillsDeps
	Vault           *vault.Vault
	Extras          *extras.Service
	OnSkillsChanged func(agentID string)
}

// AddAdminRoutes appends the admin routes for the producers present in
// deps and flips their manifest entries to announced. Call it once at
// startup; a second call would duplicate the routes. It returns the
// capability names it announced, for the daemon to log. Skills and
// vault routes are Admin (Bun route-skills-admin.ts and route-vault.ts
// both requireAdmin); the extras routes are Admin only where the Bun
// route requires it (see extrasAdminRoute) — dashboard, pins, folders
// and library are per-member UI state, not admin-only. The vault
// import route has no handler and stays an honest 400 for allowed
// callers.
func (r *Router) AddAdminRoutes(deps AdminDeps) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	attached := []string{}
	markAdmin := func(from int) {
		for i := from; i < len(r.routes); i++ {
			r.routes[i].Admin = true
		}
	}
	if deps.Store != nil && deps.Skills.LibraryRoot != "" &&
		deps.Skills.GitHub != nil && deps.Skills.Learning != nil &&
		deps.Skills.Suggestions != nil {
		from := len(r.routes)
		for _, route := range skillsAdminRoutes(deps) {
			r.routes = append(r.routes, route)
		}
		markAdmin(from)
		for _, name := range []string{
			skills.CapabilityLibrary, skills.CapabilityAdmin,
			skills.CapabilityLearning, skills.CapabilityProblems,
			skills.CapabilityEvents, skills.CapabilityGitHub,
		} {
			r.setAnnouncedLocked(name)
			attached = append(attached, name)
		}
	}
	if deps.Vault != nil {
		from := len(r.routes)
		for _, route := range vaultAdminRoutes(deps.Vault) {
			r.routes = append(r.routes, route)
		}
		markAdmin(from)
		for _, name := range []string{"vault-v1", "vault-v2", "vault-v3", "vault-v4"} {
			r.setAnnouncedLocked(name)
			attached = append(attached, name)
		}
	}
	if deps.Extras != nil {
		for _, route := range deps.Extras.Routes() {
			r.routes = append(r.routes, extrasAdminRoute(deps.Extras, route))
		}
		for _, cap := range extras.Capabilities() {
			if cap.Announced {
				r.setAnnouncedLocked(cap.Name)
				attached = append(attached, cap.Name)
			}
		}
	}
	return attached
}

func (r *Router) setAnnouncedLocked(name string) {
	for i := range r.defs {
		if r.defs[i].Name == name {
			r.defs[i].Announced = true
		}
	}
}

// decodeAdminBody decodes a request body as an object with the required
// and optional keys (the contracts' `fields` decoder). An empty body
// counts as {}: admin routes take an empty body.
func decodeAdminBody(body json.RawMessage, required, optional []string) (map[string]json.RawMessage, error) {
	if len(body) == 0 {
		body = json.RawMessage("{}")
	}
	return decodeTurnBody(body, required, optional)
}

// utf16Len counts UTF-16 code units, the unit the wire limits use
// (JS .length). Astral runes count twice.
func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

// decodeSkillIDField extracts a required skill id: a non-empty string
// of at most 256 UTF-16 units (skills-admin-v1.ts string(256)). Skill
// ids carry prefixes (`workspace:`, `home:`, `github:`), so they are
// not identifiers.
func decodeSkillIDField(raw map[string]json.RawMessage, key string) (string, error) {
	var value string
	if err := json.Unmarshal(raw[key], &value); err != nil {
		return "", errInvalid(key + " must be a string")
	}
	if value == "" || utf16Len(value) > skills.MaxSkillIDLen {
		return "", errInvalid(key + " is required and must fit 256 UTF-16 units")
	}
	return value, nil
}

func decodeOptionalStringField(raw map[string]json.RawMessage, key string, maxUTF16 int) (string, bool, error) {
	encoded, ok := raw[key]
	if !ok || string(encoded) == "null" {
		return "", false, nil
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return "", false, errInvalid(key + " must be a string")
	}
	if utf16Len(value) > maxUTF16 {
		return "", false, errInvalid(key + " is too long")
	}
	return value, true, nil
}

func decodeOptionalBoolField(raw map[string]json.RawMessage, key string) (bool, error) {
	encoded, ok := raw[key]
	if !ok || string(encoded) == "null" {
		return false, nil
	}
	var value bool
	if err := json.Unmarshal(encoded, &value); err != nil {
		return false, errInvalid(key + " must be a boolean")
	}
	return value, nil
}

// agentWorkspaces resolves the agent roster to workspace paths at
// request time, so agents created after boot resolve without a
// restart. Agent workspaces live in <WorkDir>/Agents/<id> (the Rust
// blueprint's agent_workspace); a missing directory is not an error —
// the skills producers treat it as an agent with no skills yet.
func (d AdminDeps) agentWorkspaces(ctx context.Context) ([]skills.AgentWorkspace, error) {
	workDir := d.WorkDir
	if workDir == "" {
		workDir = "/opt/openbot"
	}
	raws, err := d.Store.ListAgents(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]skills.AgentWorkspace, 0, len(raws))
	for _, raw := range raws {
		var parsed struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil || parsed.ID == "" {
			continue
		}
		out = append(out, skills.AgentWorkspace{
			AgentID:       parsed.ID,
			WorkspacePath: filepath.Join(workDir, "Agents", parsed.ID),
		})
	}
	return out, nil
}

func (d AdminDeps) library(ctx context.Context) (*skills.Library, error) {
	workspaces, err := d.agentWorkspaces(ctx)
	if err != nil {
		return nil, err
	}
	return &skills.Library{
		Root:       d.Skills.LibraryRoot,
		Workspaces: workspaces,
		HomeDir:    d.Skills.HomeDir,
	}, nil
}

func (d AdminDeps) marketplace(ctx context.Context) (*skills.Marketplace, error) {
	workspaces, err := d.agentWorkspaces(ctx)
	if err != nil {
		return nil, err
	}
	library, err := d.library(ctx)
	if err != nil {
		return nil, err
	}
	return &skills.Marketplace{
		Workspaces: workspaces,
		HomeDir:    d.Skills.HomeDir,
		Library:    library,
		OnChanged:  d.OnSkillsChanged,
	}, nil
}

// skillsErr maps a skills error onto the dispatcher error, preserving
// its code, message and status. Other errors pass through to the
// dispatcher's 500.
func skillsErr(err error) error {
	var serr *skills.Error
	if errors.As(err, &serr) {
		return &Error{Code: serr.Code, Message: serr.Message, Status: serr.Status}
	}
	return err
}

func skillsAdminRoutes(deps AdminDeps) []Route {
	return []Route{
		{Method: "POST", Pattern: skills.RouteLibraryList, Capability: skills.CapabilityLibrary, Handler: skillsLibraryList(deps)},
		{Method: "POST", Pattern: skills.RouteLibraryDelete, Capability: skills.CapabilityLibrary, Handler: skillsLibraryDelete(deps)},
		{Method: "POST", Pattern: skills.RouteAdminList, Capability: skills.CapabilityAdmin, Handler: skillsAdminList(deps)},
		{Method: "POST", Pattern: skills.RouteAdminInstall, Capability: skills.CapabilityAdmin, Handler: skillsAdminInstall(deps)},
		{Method: "POST", Pattern: skills.RouteAdminUninstall, Capability: skills.CapabilityAdmin, Handler: skillsAdminUninstall(deps)},
		{Method: "POST", Pattern: skills.RouteAdminSetEnabled, Capability: skills.CapabilityAdmin, Handler: skillsAdminSetEnabled(deps)},
		{Method: "POST", Pattern: skills.RouteLearningGet, Capability: skills.CapabilityLearning, Handler: skillsLearningGet(deps)},
		{Method: "POST", Pattern: skills.RouteLearningUpdate, Capability: skills.CapabilityLearning, Handler: skillsLearningUpdate(deps)},
		{Method: "POST", Pattern: skills.RouteSuggestionSave, Capability: skills.CapabilityLearning, Handler: skillsSuggestionSave(deps)},
		{Method: "POST", Pattern: skills.RouteGitHubRead, Capability: skills.CapabilityGitHub, Handler: skillsGitHubRead(deps)},
	}
}

// skillsLibraryList serves POST /v1/admin/skills/library/list ->
// `{skills: [...]}` (route-skill-library.ts). The body is empty.
func skillsLibraryList(deps AdminDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if _, err := decodeAdminBody(req.Body, nil, nil); err != nil {
			return Result{}, err
		}
		library, err := deps.library(ctx)
		if err != nil {
			return Result{}, err
		}
		list, err := library.List()
		if err != nil {
			return Result{}, skillsErr(err)
		}
		if list == nil {
			list = []skills.LibrarySkill{}
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"skills": list}}, nil
	}
}

// skillsLibraryDelete serves POST /v1/admin/skills/library/delete
// `{skillIds}` -> `{}` (route-skill-library.ts). An id that is neither
// in the visible list nor a local bundle that still exists on disk
// answers 404, like the Bun route's localNotFound.
func skillsLibraryDelete(deps AdminDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeAdminBody(req.Body, []string{"skillIds"}, nil)
		if err != nil {
			return Result{}, err
		}
		var ids []string
		if err := json.Unmarshal(raw["skillIds"], &ids); err != nil {
			return Result{}, errInvalid("skillIds must be an array of strings")
		}
		if len(ids) == 0 || len(ids) > skills.MaxLibraryDelete {
			return Result{}, errInvalid("skillIds must hold 1..100 ids")
		}
		for _, id := range ids {
			if id == "" || utf16Len(id) > skills.MaxSkillIDLen {
				return Result{}, errInvalid("invalid skill id")
			}
		}
		library, err := deps.library(ctx)
		if err != nil {
			return Result{}, err
		}
		visible, err := library.List()
		if err != nil {
			return Result{}, skillsErr(err)
		}
		known := make(map[string]bool, len(visible))
		for _, skill := range visible {
			known[skill.ID] = true
		}
		for _, id := range ids {
			if known[id] {
				continue
			}
			// Local bundles are not in List() (it scans folder and
			// home skills only), but Delete removes them: a bundle
			// that still exists on disk is a known id.
			if !skills.IsLocalSkillID(id) {
				return Result{}, errNotFound("skill not found in the library")
			}
			if _, err := library.Get(id); err != nil {
				return Result{}, errNotFound("skill not found in the library")
			}
		}
		if err := library.Delete(ids); err != nil {
			return Result{}, skillsErr(err)
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// skillsAdminList serves POST /v1/admin/skills/list `{agentId}` ->
// the installed skills array (route-skills-admin.ts).
func skillsAdminList(deps AdminDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeAdminBody(req.Body, []string{"agentId"}, nil)
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		marketplace, err := deps.marketplace(ctx)
		if err != nil {
			return Result{}, err
		}
		list, err := marketplace.ListInstalled(agentID)
		if err != nil {
			return Result{}, skillsErr(err)
		}
		if list == nil {
			list = []skills.InstalledSkill{}
		}
		return Result{Status: http.StatusOK, Body: list}, nil
	}
}

// skillsAdminInstall serves POST /v1/admin/skills/install
// `{agentId, skillId, versionId?, replaceModified?}` -> the installed
// skill (route-skills-admin.ts). A skill id the host cannot resolve
// (a marketplace id, a GitHub id) answers the honest 400 the
// marketplace returns, not a 409.
func skillsAdminInstall(deps AdminDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeAdminBody(req.Body, []string{"agentId", "skillId"}, []string{"versionId", "replaceModified"})
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		skillID, err := decodeSkillIDField(raw, "skillId")
		if err != nil {
			return Result{}, err
		}
		versionID, _, err := decodeOptionalStringField(raw, "versionId", 160)
		if err != nil {
			return Result{}, err
		}
		replaceModified, err := decodeOptionalBoolField(raw, "replaceModified")
		if err != nil {
			return Result{}, err
		}
		marketplace, err := deps.marketplace(ctx)
		if err != nil {
			return Result{}, err
		}
		installed, err := marketplace.Install(agentID, skillID, skills.InstallOptions{
			VersionID:       versionID,
			ReplaceModified: replaceModified,
		})
		if err != nil {
			return Result{}, skillsErr(err)
		}
		return Result{Status: http.StatusOK, Body: installed}, nil
	}
}

// skillsAdminUninstall serves POST /v1/admin/skills/uninstall
// `{agentId, skillId, removeModified?}` -> `{}`. removeModified is
// accepted and ignored: the Go marketplace never refuses an uninstall
// over a modified skill (it removes the lock entry either way).
func skillsAdminUninstall(deps AdminDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeAdminBody(req.Body, []string{"agentId", "skillId"}, []string{"removeModified"})
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		skillID, err := decodeSkillIDField(raw, "skillId")
		if err != nil {
			return Result{}, err
		}
		if _, err := decodeOptionalBoolField(raw, "removeModified"); err != nil {
			return Result{}, err
		}
		marketplace, err := deps.marketplace(ctx)
		if err != nil {
			return Result{}, err
		}
		if err := marketplace.Uninstall(agentID, skillID); err != nil {
			return Result{}, skillsErr(err)
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// skillsAdminSetEnabled serves POST /v1/admin/skills/set-enabled
// `{agentId, skillId, enabled}` -> the installed skill.
func skillsAdminSetEnabled(deps AdminDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeAdminBody(req.Body, []string{"agentId", "skillId", "enabled"}, nil)
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		skillID, err := decodeSkillIDField(raw, "skillId")
		if err != nil {
			return Result{}, err
		}
		var enabled bool
		if err := json.Unmarshal(raw["enabled"], &enabled); err != nil {
			return Result{}, errInvalid("enabled must be a boolean")
		}
		marketplace, err := deps.marketplace(ctx)
		if err != nil {
			return Result{}, err
		}
		installed, err := marketplace.SetEnabled(agentID, skillID, enabled)
		if err != nil {
			return Result{}, skillsErr(err)
		}
		return Result{Status: http.StatusOK, Body: installed}, nil
	}
}

// skillsLearningGet serves POST /v1/admin/host/skill-learning ->
// `{mode, choices}` (route-skill-learning.ts).
func skillsLearningGet(deps AdminDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if _, err := decodeAdminBody(req.Body, nil, nil); err != nil {
			return Result{}, err
		}
		snapshot, err := deps.Skills.Learning.Snapshot()
		if err != nil {
			return Result{}, skillsErr(err)
		}
		return Result{Status: http.StatusOK, Body: snapshot}, nil
	}
}

// skillsLearningUpdate serves POST /v1/admin/host/skill-learning/update
// `{mode}` -> the new `{mode, choices}`.
func skillsLearningUpdate(deps AdminDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeAdminBody(req.Body, []string{"mode"}, nil)
		if err != nil {
			return Result{}, err
		}
		var mode string
		if err := json.Unmarshal(raw["mode"], &mode); err != nil {
			return Result{}, errInvalid("mode must be a string")
		}
		if _, err := deps.Skills.Learning.Set(skills.LearningMode(mode)); err != nil {
			return Result{}, skillsErr(err)
		}
		snapshot, err := deps.Skills.Learning.Snapshot()
		if err != nil {
			return Result{}, skillsErr(err)
		}
		return Result{Status: http.StatusOK, Body: snapshot}, nil
	}
}

// skillsSuggestionSave serves POST /v1/skill-suggestions/save
// `{agentId, messageId}` -> `{saved: bool}`
// (route-skill-suggestion-save.ts). An unknown agent answers 404.
func skillsSuggestionSave(deps AdminDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeAdminBody(req.Body, []string{"agentId", "messageId"}, nil)
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		messageID, err := decodeStringField(raw, "messageId")
		if err != nil {
			return Result{}, err
		}
		_, found, err := deps.Store.Agent(ctx, agentID)
		if err != nil {
			return Result{}, err
		}
		if !found {
			return Result{}, errAgentNotFound()
		}
		saved, err := deps.Skills.Suggestions.Save(agentID, messageID)
		if err != nil {
			return Result{}, skillsErr(err)
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"saved": saved}}, nil
	}
}

// skillsGitHubRead serves POST /v1/admin/skills/github/read `{link}`
// -> the GitHub skill (route-github-skills.ts).
func skillsGitHubRead(deps AdminDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeAdminBody(req.Body, []string{"link"}, nil)
		if err != nil {
			return Result{}, err
		}
		var link string
		if err := json.Unmarshal(raw["link"], &link); err != nil {
			return Result{}, errInvalid("link must be a string")
		}
		if link == "" || utf16Len(link) > skills.MaxGitHubLinkLen {
			return Result{}, errInvalid("link is required and must fit 2048 UTF-16 units")
		}
		result, err := deps.Skills.GitHub.Read(ctx, link)
		if err != nil {
			return Result{}, skillsErr(err)
		}
		return Result{Status: http.StatusOK, Body: result}, nil
	}
}

// ---------------------------------------------------------------------------
// Vault
// ---------------------------------------------------------------------------

// vaultVersion is one wire version of the vault routes (v1..v4).
type vaultVersion int

const (
	vaultV1 vaultVersion = 1
	vaultV2 vaultVersion = 2
	vaultV3 vaultVersion = 3
	vaultV4 vaultVersion = 4
)

func vaultCapability(version vaultVersion) string {
	return fmt.Sprintf("vault-v%d", int(version))
}

func vaultAdminRoutes(v *vault.Vault) []Route {
	routes := []Route{}
	for _, version := range []vaultVersion{vaultV1, vaultV2, vaultV3, vaultV4} {
		prefix := "/v1/admin/vault"
		if version > 1 {
			prefix = fmt.Sprintf("/v1/admin/vault/v%d", int(version))
		}
		capability := vaultCapability(version)
		routes = append(routes,
			Route{Method: "POST", Pattern: prefix + "/list", Capability: capability, Handler: vaultList(v, version)},
			Route{Method: "POST", Pattern: prefix + "/save", Capability: capability, Handler: vaultSave(v, version)},
			Route{Method: "POST", Pattern: prefix + "/delete", Capability: capability, Handler: vaultDelete(v, version)},
			Route{Method: "POST", Pattern: prefix + "/reveal", Capability: capability, Handler: vaultReveal(v, version)},
			Route{Method: "POST", Pattern: prefix + "/reset", Capability: capability, Handler: vaultReset(v, version)},
		)
		if version >= vaultV3 {
			routes = append(routes, Route{Method: "POST", Pattern: prefix + "/codes", Capability: capability, Handler: vaultCodes(v, version)})
		}
	}
	return routes
}

// mapVaultErr maps a vault error onto the dispatcher error. Unknown
// errors pass through to the dispatcher's 500.
func mapVaultErr(err error) error {
	switch {
	case errors.Is(err, vault.ErrNotFound):
		return &Error{Code: "not_found", Message: "This item is no longer in the Vault.", Status: 404}
	case errors.Is(err, vault.ErrValidation):
		return &Error{Code: "invalid_request", Message: "Enter a valid value.", Status: 400}
	case errors.Is(err, vault.ErrUnreadable):
		return &Error{Code: "unsupported", Message: "The Vault file is unreadable. Reset the Vault to use it again.", Status: 400}
	case errors.Is(err, vault.ErrLimit):
		return &Error{Code: "invalid_request", Message: "The Vault is full. Delete some items, then try again.", Status: 400}
	case errors.Is(err, vault.ErrNoSecret):
		return &Error{Code: "not_found", Message: "This item has no such secret.", Status: 404}
	case errors.Is(err, vault.ErrField):
		return &Error{Code: "invalid_request", Message: "The field is invalid.", Status: 400}
	default:
		return err
	}
}

// wireVaultState shapes a vault state for one wire version, mirroring
// wireState in route-vault.ts: v1 drops apiKey items; v1-v3 drop the
// per-item agent scope; v1-v2 drop hasTwoStep from login summaries;
// addedBy truncates to 512 UTF-16 units.
func wireVaultState(state vault.State, version vaultVersion) map[string]any {
	items := make([]any, 0, len(state.Items))
	for _, item := range state.Items {
		if version == vaultV1 && item.Kind == vault.KindAPIKey {
			continue
		}
		raw, err := json.Marshal(item)
		if err != nil {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			continue
		}
		if version < vaultV4 {
			delete(m, "agents")
		}
		if version < vaultV3 && item.Kind == vault.KindLogin {
			delete(m, "hasTwoStep")
		}
		if addedBy, ok := m["addedBy"].(string); ok {
			m["addedBy"] = truncateUTF16(addedBy, vault.TextLimit)
		}
		items = append(items, m)
	}
	return map[string]any{"status": string(state.Status), "items": items}
}

func vaultList(v *vault.Vault, version vaultVersion) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if _, err := decodeAdminBody(req.Body, nil, nil); err != nil {
			return Result{}, err
		}
		// The Bun list route reloads the vault and answers the state;
		// this host is the only writer, so the in-memory state is the
		// reloaded state.
		return Result{Status: http.StatusOK, Body: wireVaultState(v.State(), version)}, nil
	}
}

func vaultSave(v *vault.Vault, version vaultVersion) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		in, err := decodeVaultSave(req.Body, version)
		if err != nil {
			return Result{}, err
		}
		state, err := v.Save(in)
		if err != nil {
			return Result{}, mapVaultErr(err)
		}
		notifyVaultChanged(v)
		return Result{Status: http.StatusOK, Body: wireVaultState(state, version)}, nil
	}
}

func vaultDelete(v *vault.Vault, version vaultVersion) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeAdminBody(req.Body, []string{"id"}, nil)
		if err != nil {
			return Result{}, err
		}
		id, err := decodeVaultID(raw)
		if err != nil {
			return Result{}, err
		}
		if version == vaultV1 {
			// v1 has no apiKey kind: deleting one answers 400
			// itemMissing, like the Bun route.
			for _, item := range v.State().Items {
				if item.ID == id && item.Kind == vault.KindAPIKey {
					return Result{}, errInvalid("vault item not found")
				}
			}
		}
		state, err := v.Delete(id)
		if err != nil {
			return Result{}, mapVaultErr(err)
		}
		notifyVaultChanged(v)
		return Result{Status: http.StatusOK, Body: wireVaultState(state, version)}, nil
	}
}

func vaultReveal(v *vault.Vault, version vaultVersion) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeAdminBody(req.Body, []string{"id", "field"}, nil)
		if err != nil {
			return Result{}, err
		}
		id, err := decodeVaultID(raw)
		if err != nil {
			return Result{}, err
		}
		var field string
		if err := json.Unmarshal(raw["field"], &field); err != nil {
			return Result{}, errInvalid("field must be a string")
		}
		// v1 has no `key` field (apiKey does not exist there).
		allowed := map[string]bool{"password": true, "number": true, "securityCode": true}
		if version >= vaultV2 {
			allowed["key"] = true
		}
		if !allowed[field] {
			return Result{}, errInvalid("field is invalid")
		}
		value, err := v.Reveal(id, vault.SecretField(field))
		if err != nil {
			return Result{}, mapVaultErr(err)
		}
		// The reveal codec bounds the value: 1024 UTF-16 units on v1,
		// 8192 on v2+.
		limit := 1024
		if version >= vaultV2 {
			limit = 8192
		}
		if utf16Len(value) > limit {
			return Result{}, errInvalid("secret exceeds the wire limit")
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"value": value}}, nil
	}
}

func vaultReset(v *vault.Vault, version vaultVersion) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if _, err := decodeAdminBody(req.Body, nil, nil); err != nil {
			return Result{}, err
		}
		// Reset is the recovery path for an unreadable store only;
		// resetting a readable vault answers 409, like the Bun route.
		if v.Status() != vault.StatusUnreadable {
			return Result{}, &Error{Code: "conflict", Message: "The Vault on this server can be read, so it was not reset.", Status: 409}
		}
		state, err := v.Reset()
		if err != nil {
			return Result{}, mapVaultErr(err)
		}
		notifyVaultChanged(v)
		return Result{Status: http.StatusOK, Body: wireVaultState(state, version)}, nil
	}
}

func vaultCodes(v *vault.Vault, version vaultVersion) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if _, err := decodeAdminBody(req.Body, nil, nil); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: v.Codes(time.Now())}, nil
	}
}

func decodeVaultID(raw map[string]json.RawMessage) (string, error) {
	var id string
	if err := json.Unmarshal(raw["id"], &id); err != nil {
		return "", errInvalid("id must be a string")
	}
	if id == "" || utf16Len(id) > 64 {
		return "", errInvalid("id is invalid")
	}
	return id, nil
}

// decodeVaultSave decodes a save input, mirroring decodeVaultSaveInput
// in vault-inputs.ts and the per-version saveInput codecs: required
// keys per kind, nullable secrets (null keeps the existing secret),
// twoStepKey only on v3+, agents only on v4. Unknown keys answer 400.
func decodeVaultSave(body json.RawMessage, version vaultVersion) (vault.SaveInput, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return vault.SaveInput{}, errInvalid("request body must be a JSON object")
	}
	var kind string
	if err := json.Unmarshal(raw["kind"], &kind); err != nil {
		return vault.SaveInput{}, errInvalid("kind must be a string")
	}
	allowed := map[string]bool{"kind": true, "id": true}
	switch kind {
	case "login":
		for _, key := range []string{"website", "username", "notes", "password"} {
			allowed[key] = true
		}
		if version >= vaultV3 {
			allowed["twoStepKey"] = true
		}
	case "card":
		for _, key := range []string{"label", "nameOnCard", "expMonth", "expYear", "billingContactId", "number", "securityCode", "fillSites"} {
			allowed[key] = true
		}
	case "contact":
		for _, key := range []string{"label", "fullName", "address", "address2", "city", "region", "postalCode", "country", "phone", "email"} {
			allowed[key] = true
		}
	case "apiKey":
		if version == vaultV1 {
			return vault.SaveInput{}, errInvalid("unknown kind \"apiKey\"")
		}
		for _, key := range []string{"name", "notes", "key"} {
			allowed[key] = true
		}
	default:
		return vault.SaveInput{}, errInvalid("unknown kind " + strconv.Quote(kind))
	}
	if version >= vaultV4 {
		allowed["agents"] = true
	}
	for key := range raw {
		if !allowed[key] {
			return vault.SaveInput{}, errInvalid("request body has unexpected key " + key)
		}
	}
	for _, key := range []string{"kind", "id"} {
		if _, ok := raw[key]; !ok {
			return vault.SaveInput{}, errInvalid("request body is missing " + key)
		}
	}
	in := vault.SaveInput{Kind: vault.Kind(kind)}
	id, err := decodeVaultNullableID(raw)
	if err != nil {
		return vault.SaveInput{}, err
	}
	in.ID = id
	agents, err := decodeVaultAgents(raw, version)
	if err != nil {
		return vault.SaveInput{}, err
	}
	in.Agents = agents
	switch kind {
	case "login":
		if err := decodeVaultLogin(raw, &in, version); err != nil {
			return vault.SaveInput{}, err
		}
	case "card":
		if err := decodeVaultCard(raw, &in); err != nil {
			return vault.SaveInput{}, err
		}
	case "contact":
		if err := decodeVaultContact(raw, &in); err != nil {
			return vault.SaveInput{}, err
		}
	case "apiKey":
		if err := decodeVaultAPIKey(raw, &in); err != nil {
			return vault.SaveInput{}, err
		}
	}
	return in, nil
}

func decodeVaultNullableID(raw map[string]json.RawMessage) (*string, error) {
	encoded, ok := raw["id"]
	if !ok || string(encoded) == "null" {
		return nil, nil
	}
	var id string
	if err := json.Unmarshal(encoded, &id); err != nil {
		return nil, errInvalid("id must be a string or null")
	}
	if id == "" || utf16Len(id) > 64 {
		return nil, errInvalid("id is invalid")
	}
	return &id, nil
}

// decodeVaultAgents decodes the v4 agent scope: absent keeps the scope,
// null clears it, an array replaces it.
func decodeVaultAgents(raw map[string]json.RawMessage, version vaultVersion) ([]string, error) {
	encoded, ok := raw["agents"]
	if !ok {
		return nil, nil
	}
	if version < vaultV4 {
		return nil, errInvalid("request body has unexpected key agents")
	}
	if string(encoded) == "null" {
		return []string{}, nil
	}
	var agents []string
	if err := json.Unmarshal(encoded, &agents); err != nil {
		return nil, errInvalid("agents must be an array of strings")
	}
	if len(agents) == 0 {
		return nil, errInvalid("agents is invalid")
	}
	if len(agents) > vault.AgentScopeLimit {
		return nil, errInvalid("agents exceeds the limit")
	}
	seen := make(map[string]bool, len(agents))
	out := make([]string, 0, len(agents))
	for _, agent := range agents {
		if agent == "" || utf16Len(agent) > vault.AgentIDLimit || seen[agent] {
			return nil, errInvalid("agents is invalid")
		}
		seen[agent] = true
		out = append(out, agent)
	}
	return out, nil
}

// vaultText decodes a required text field: a string, trimmed, within
// the limit in UTF-16 units (Bun text()).
func vaultText(raw map[string]json.RawMessage, key string, limit int) (string, error) {
	encoded, ok := raw[key]
	if !ok {
		return "", errInvalid("request body is missing " + key)
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return "", errInvalid(key + " must be a string")
	}
	value = strings.TrimSpace(value)
	if utf16Len(value) > limit {
		return "", errInvalid(key + " is too long")
	}
	return value, nil
}

// vaultNullableSecret decodes a nullable secret field: null keeps the
// existing secret, a string sets it (empty clears it).
func vaultNullableSecret(raw map[string]json.RawMessage, key string, limit int) (*string, error) {
	encoded, ok := raw[key]
	if !ok {
		return nil, errInvalid("request body is missing " + key)
	}
	if string(encoded) == "null" {
		return nil, nil
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, errInvalid(key + " must be a string or null")
	}
	if utf16Len(value) > limit {
		return nil, errInvalid(key + " is too long")
	}
	return &value, nil
}

func decodeVaultLogin(raw map[string]json.RawMessage, in *vault.SaveInput, version vaultVersion) error {
	website, err := vaultText(raw, "website", vault.TextLimit)
	if err != nil {
		return err
	}
	if !validWebsite(website) {
		return errInvalid("website is invalid")
	}
	in.Website = website
	username, err := vaultText(raw, "username", vault.TextLimit)
	if err != nil {
		return err
	}
	in.Username = username
	notes, err := vaultText(raw, "notes", vault.NotesLimit)
	if err != nil {
		return err
	}
	in.Notes = notes
	password, err := vaultNullableSecret(raw, "password", vault.PasswordLimit)
	if err != nil {
		return err
	}
	if password != nil && strings.TrimSpace(*password) == "" {
		return errInvalid("password is required")
	}
	in.Password = password
	if version >= vaultV3 {
		encoded, ok := raw["twoStepKey"]
		if ok {
			// Absent keeps the key; "" clears it; null is invalid
			// (the codec's twoStepKey is a string, not nullable).
			var key string
			if err := json.Unmarshal(encoded, &key); err != nil {
				return errInvalid("twoStepKey must be a string")
			}
			normalized, err := normalizeTwoStepKey(key)
			if err != nil {
				return err
			}
			in.TwoStepKey = &normalized
		}
	}
	return nil
}

func decodeVaultCard(raw map[string]json.RawMessage, in *vault.SaveInput) error {
	label, err := vaultText(raw, "label", vault.TextLimit)
	if err != nil {
		return err
	}
	in.Label = label
	nameOnCard, err := vaultText(raw, "nameOnCard", vault.TextLimit)
	if err != nil {
		return err
	}
	in.NameOnCard = nameOnCard
	var expMonth, expYear int
	if err := json.Unmarshal(raw["expMonth"], &expMonth); err != nil {
		return errInvalid("expMonth must be an integer")
	}
	if err := json.Unmarshal(raw["expYear"], &expYear); err != nil {
		return errInvalid("expYear must be an integer")
	}
	if expMonth < 1 || expMonth > 12 || expYear < 2000 || expYear > 2099 {
		return errInvalid("expiry is invalid")
	}
	in.ExpMonth, in.ExpYear = expMonth, expYear
	billing, err := decodeVaultNullableIDField(raw, "billingContactId")
	if err != nil {
		return err
	}
	in.BillingContactID = billing
	number, err := vaultNullableSecret(raw, "number", vault.CardNumberLimit)
	if err != nil {
		return err
	}
	if number != nil {
		digits, err := normalizeCardNumber(*number)
		if err != nil {
			return err
		}
		in.Number = &digits
	}
	securityCode, err := vaultNullableSecret(raw, "securityCode", vault.CardSecurityCodeLimit)
	if err != nil {
		return err
	}
	if securityCode != nil && *securityCode != "" && !securityCodePattern.MatchString(*securityCode) {
		return errInvalid("securityCode is invalid")
	}
	in.SecurityCode = securityCode
	if encoded, ok := raw["fillSites"]; ok {
		var sites []string
		if err := json.Unmarshal(encoded, &sites); err != nil {
			return errInvalid("fillSites must be an array of strings")
		}
		if len(sites) > vault.FillSiteLimit {
			return errInvalid("fillSites exceeds the limit")
		}
		for _, site := range sites {
			if utf16Len(site) > vault.TextLimit {
				return errInvalid("fillSites entry is too long")
			}
		}
		in.FillSites = sites
	}
	return nil
}

// decodeVaultNullableIDField decodes a required nullable id field:
// null clears, a string sets. Absent is an error (the Bun decoder
// requires the key).
func decodeVaultNullableIDField(raw map[string]json.RawMessage, key string) (*string, error) {
	encoded, ok := raw[key]
	if !ok {
		return nil, errInvalid("request body is missing " + key)
	}
	if string(encoded) == "null" {
		return nil, nil
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, errInvalid(key + " must be a string or null")
	}
	if value == "" || utf16Len(value) > 64 {
		return nil, errInvalid(key + " is invalid")
	}
	return &value, nil
}

func decodeVaultContact(raw map[string]json.RawMessage, in *vault.SaveInput) error {
	fields := []struct {
		key   string
		apply func(string)
	}{
		{"label", func(v string) { in.Label = v }},
		{"fullName", func(v string) { in.FullName = v }},
		{"address", func(v string) { in.Address = v }},
		{"address2", func(v string) { in.Address2 = v }},
		{"city", func(v string) { in.City = v }},
		{"region", func(v string) { in.Region = v }},
		{"postalCode", func(v string) { in.PostalCode = v }},
		{"country", func(v string) { in.Country = v }},
		{"phone", func(v string) { in.Phone = v }},
		{"email", func(v string) { in.Email = v }},
	}
	for _, field := range fields {
		value, err := vaultText(raw, field.key, vault.TextLimit)
		if err != nil {
			return err
		}
		field.apply(value)
	}
	in.Country = strings.ToUpper(in.Country)
	if in.Country != "" && !countryPattern.MatchString(in.Country) {
		return errInvalid("country is invalid")
	}
	if in.FullName == "" && in.Address == "" && in.Phone == "" && in.Email == "" {
		return errInvalid("contact is empty")
	}
	return nil
}

var apiKeyNamePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
var securityCodePattern = regexp.MustCompile(`^\d{3,4}$`)
var countryPattern = regexp.MustCompile(`^[A-Z]{2}$`)

func decodeVaultAPIKey(raw map[string]json.RawMessage, in *vault.SaveInput) error {
	name, err := vaultText(raw, "name", vault.APIKeyNameLimit)
	if err != nil {
		return err
	}
	if !apiKeyNamePattern.MatchString(name) {
		return errInvalid("apiKey name is invalid")
	}
	in.Name = name
	notes, err := vaultText(raw, "notes", vault.NotesLimit)
	if err != nil {
		return err
	}
	in.Notes = notes
	key, err := vaultNullableSecret(raw, "key", vault.APIKeyLimit)
	if err != nil {
		return err
	}
	if key != nil && *key == "" {
		return errInvalid("apiKey is required")
	}
	in.Key = key
	return nil
}

// validWebsite mirrors vaultWebsite in vault-inputs.ts: a trimmed
// absolute http(s) URL with a hostname and no userinfo.
func validWebsite(s string) bool {
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.Hostname() == "" || u.User != nil {
		return false
	}
	return true
}

// normalizeCardNumber strips spaces and dashes and checks the number
// is 12-19 digits with a valid Luhn checksum (cardNumber in
// vault-inputs.ts).
func normalizeCardNumber(number string) (string, error) {
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, number)
	if len(digits) < 12 || len(digits) > 19 {
		return "", errInvalid("card number is invalid")
	}
	sum := 0
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if (len(digits)-1-i)%2 == 1 {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	if sum%10 != 0 {
		return "", errInvalid("card number is invalid")
	}
	return digits, nil
}

// normalizeTwoStepKey normalizes an otpauth secret the way the Bun
// decoder does (normalizeTwoStepKey in two-step-code.ts): uppercase,
// spaces and dashes stripped, base32-decodable. An empty key clears
// the stored key.
func normalizeTwoStepKey(key string) (string, error) {
	if key == "" {
		return "", nil
	}
	s := strings.ToUpper(key)
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "-", "")
	if rem := len(s) % 8; rem != 0 {
		s += strings.Repeat("=", 8-rem)
	}
	if _, err := base32.StdEncoding.DecodeString(s); err != nil {
		return "", errInvalid("twoStepKey is invalid")
	}
	return s, nil
}

// ---------------------------------------------------------------------------
// Extras
// ---------------------------------------------------------------------------

// extrasAdminRoute translates one extras route into a teamapi route,
// forwarding the member id for the per-member pins routes.
func extrasAdminRoute(svc *extras.Service, route extras.Route) Route {
	// Admin only where the Bun route requires it: template publish
	// and agent install are admin (route-agent-admin.ts,
	// route-agent-install.ts), Hermes import is admin
	// (route-hermes-import.ts). Dashboard, pins, folders, library
	// and agent import are per-member state with no requireAdmin in
	// the Bun (route-dashboard.ts uses requireAgentLevel;
	// route-sidebar-pins.ts, route-sidebar-folders.ts and
	// route-agent-import.ts have no admin check).
	admin := false
	switch route.Capability {
	case "agent-publish-v1", "agent-install-v1", "hermes-import-v1":
		admin = true
	}
	return Route{
		Method:     route.Method,
		Pattern:    route.Path,
		Capability: route.Capability,
		Admin:      admin,
		Handler: func(ctx context.Context, req Request) (Result, error) {
			res := svc.DispatchMember(ctx, req.Method, req.Path, req.Member, req.Body)
			return Result{Status: res.Status, Body: res.Body}, nil
		},
	}
}
