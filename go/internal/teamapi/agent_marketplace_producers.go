// Agent marketplace producers (lane agent_marketplace): the concrete
// producers behind extras.AgentCreator (agent-import-v1/v2),
// extras.HermesCreator (hermes-import-v1), extras.Publisher
// (agent-publish-v1), extras.Installer (agent-install-v1) and
// AgentMarketplaceUpdater (agent-update-v1), plus the
// AgentMarketplaceWiring helper that mounts them and attaches.
//
// Fork evidence at the pin (5221b9a222):
//
//   - Import: AgentImportService.importAgent/importChannel
//     (src/main/agent-import-service.ts:667,600) create the profile
//     via createAgentProfile (avatarSeed `<key>-<uuid>`, hue null),
//     restore files/skills/routines/memories from the archive, save
//     the channel with the imported members/lead, and roll back with
//     deleteAgent/deleteChannel (plus skill-library withdraws) on
//     any failure. The Go staged store keeps only the preview
//     (extras.StagedImportsStore), so this lane's creator restores
//     profiles + channels for real (projection_agents row via
//     AgentCreateStore.InsertCreatedAgent, workspace mkdir 0700,
//     channel via ChannelStore.Save with the key->agentId map of the
//     same apply) and rolls back the same way. The archive payload
//     (files/skills/routines/memories, channel instructions) is NOT
//     restored: it does not survive the Go stage step, and inventing
//     it would fabricate user data. Activation condition for full
//     parity: the extras staged store retains the archive/manifest
//     for the apply step (extras lane). Title is likewise dropped by
//     the current InsertCreatedAgent summary shape (agent_create
//     lane) — documented, not worked around here.
//   - Hermes: HermesImportService (src/main/hermes-import-service.ts)
//     links profiles to agents in
//     `<userData>/openbot-hermes-imports-v1.json`
//     ({version:1, links:{directory:agentId}}), turns SOUL.md into
//     the description via personaInstructions (2000 UTF-16 limit,
//     long SOUL copied to imported/hermes/SOUL.md in the workspace),
//     and never copies secrets/terminal/gateway/history (preview-
//     only approve items). This lane's creator mirrors the links
//     file and the SOUL handling over the on-disk Hermes profile;
//     skills/routines/memories/MCP transfer need writers the
//     HermesCreator seam does not carry, so they are not imported
//     (documented gap, not a silent half-copy of credentials).
//     Re-import of a linked profile returns the existing agent
//     instead of duplicating (Bun additionally refreshes the
//     description via updateAgent; this host's AgentCreateStore has
//     no update verb yet, so the refresh is deferred).
//   - Publish/Install/Update: AgentTemplateService.publish/install
//     and AgentMarketplaceService.install call the remote CentralAuth
//     marketplace (`requestAuthorized`/`downloadAuthorized` on
//     /v1/agent-templates/ and /v1/marketplace/agents/). This Go
//     host has no marketplace client (internal/skills/marketplace.go:
//     "no marketplace catalog on this host"; internal/account does
//     not export a generic authorized request). The Publisher/
//     Installer/Updater adapters below are therefore GATED: they
//     validate the wire shape (codec bounds, base64 PNG card,
//     timezone, identifier lengths) and delegate to an injected
//     remote func when the coordinator supplies one; with no func
//     they answer the honest unsupported error and the wiring does
//     not inject them at all, so the capabilities stay unannounced
//     and the extras install Gate stays closed. A local-only
//     "publish" that mints an unresolvable shareUrl would be a
//     fabricated producer and is deliberately not shipped.
//     Activation condition: a CentralAuth marketplace client lands
//     (account lane) and the coordinator passes RemotePublish /
//     RemoteInstallTemplate / RemoteInstallMarketplace /
//     RemoteUpdateMarketplace in AgentMarketplaceDeps.
//
// Announce rule: nil func/dep = not injected = unannounced (the
// routes answer their honest 400s). AgentMarketplaceWiring.Attach
// injects only real producers into the nil fields of the shared
// extras service, opens the install Gate only with a real
// installer (both funcs, mirroring the Bun marketplaceAgents +
// agentTemplates pair), and re-decides the announcements through
// WithAgentTailCapabilities — the consolidated gate that already
// requires route + producer for import-v1/v2, publish, install,
// hermes and update. Call Attach once at startup AFTER
// AddAdminRoutes (extras routes) — before or after the daemon's
// WithAgentTailCapabilities block both work, because that attach
// reads the live service fields; Attach is idempotent in effect
// (producer injection is nil-only, route upserts replace in place).
package teamapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

// agentMarketplaceHermesSoulCopyRel is SOUL_COPY in the Bun Hermes
// service: where a long SOUL.md lands inside the agent workspace.
var agentMarketplaceHermesSoulCopyRel = filepath.Join("imported", "hermes", "SOUL.md")

// agentMarketplaceHermesSoulPointer is SOUL_POINTER: appended to a
// truncated persona description so the agent knows where the full
// text lives.
const agentMarketplaceHermesSoulPointer = "\n\nThe full persona is in imported/hermes/SOUL.md. Read it before your first task."

// agentMarketplaceHermesMaxSoulBytes caps the SOUL.md read. The
// Bun reader reads the whole file; the cap only bounds memory for
// a pathological profile on disk (the description copy is capped
// at the codec bound anyway, and the workspace copy is the one
// place the full text matters — 4 MiB is far beyond any persona).
const agentMarketplaceHermesMaxSoulBytes = 4 * 1024 * 1024

// agentMarketplaceLinksVersion is LINKS_VERSION in the Bun Hermes
// links file.
const agentMarketplaceLinksVersion = 1

// AgentMarketplaceChannelStore is the channel persistence seam the
// import creator needs. *ChannelStore satisfies it (Save creates
// the projection_channels row, Delete removes it for rollback).
type AgentMarketplaceChannelStore interface {
	Save(ctx context.Context, channelID string, draft ChannelDraftInput, update bool) (*Channel, error)
	Delete(ctx context.Context, channelID string) error
}

// AgentMarketplaceDeps is everything the marketplace producers and
// the wiring need. Every field is optional; a nil Store makes the
// local creators answer honest errors and keeps import/hermes
// unannounced, and nil Remote* funcs keep publish/install/update
// gated (not injected, Gate closed, unannounced).
type AgentMarketplaceDeps struct {
	// Store is the agent-creation persistence seam (daemon:
	// d.sqlStore, which implements AgentCreateStore).
	Store AgentCreateStore
	// TailStore is the router Store the agent-tail attach answers
	// agent existence from (daemon: d.sqlStore). Nil falls back to
	// Store when it also implements Store.
	TailStore Store
	// Channels persists imported channels (daemon: d.channelStore).
	// Nil makes CreateChannel skip channels honestly (agents are
	// unaffected); the apply result reports each skipped channel.
	Channels AgentMarketplaceChannelStore
	// AgentsRoot backs workspacePath (<root>/<agentId>) and the
	// 0700 workspace mkdir (daemon: <userData>/agents, like the
	// agent-create wiring). Empty derives the relative agents/<id>
	// path and skips the mkdir, mirroring AgentCreateService.
	AgentsRoot string
	// Defaults are the starting-choice provider/model/effort
	// fallbacks, resolved through the same logic as agent creation.
	Defaults AgentCreateDefaults
	// HermesLinksPath is the Hermes profile->agent links file
	// (daemon: <userData>/openbot-hermes-imports-v1.json, the Bun
	// name/format). Empty keeps links in memory only.
	HermesLinksPath string
	// ImportSpoolDir is forwarded to the agent-import-v2 spool of
	// the agent-tail attach (daemon: <userData>/agent-import-v2-spool).
	ImportSpoolDir string
	// Now overrides the record timestamp clock (tests). Nil uses
	// nowRFC3339Millis.
	Now func() string

	// RemotePublish/RemoteUnpublish are the CentralAuth template
	// publish/unpublish calls (extras.Publisher shape). Nil keeps
	// agent-publish-v1 gated and unannounced.
	RemotePublish   func(agentID, card string) (extras.TemplatePublication, error)
	RemoteUnpublish func(agentID string) error
	// RemoteInstallTemplate/RemoteInstallMarketplace are the
	// CentralAuth install calls (extras.Installer shape). Both must
	// be set for the wiring to open the extras Gate (the Bun pair
	// marketplaceAgents + agentTemplates); one alone installs
	// nothing because the existing route checks the Gate first.
	RemoteInstallTemplate    func(input extras.InstallTemplateInput) (extras.InstalledAgent, error)
	RemoteInstallMarketplace func(input extras.InstallMarketplaceInput) (extras.InstalledAgent, error)
	// RemoteUpdateMarketplace is the CentralAuth marketplace-update
	// call (AgentMarketplaceUpdater shape). Nil keeps
	// agent-update-v1 gated and unannounced.
	RemoteUpdateMarketplace func(ctx context.Context, req AgentMarketplaceUpdateRequest) (string, error)
}

// ---------------------------------------------------------------------
// Shared profile factory (import + Hermes creators)
// ---------------------------------------------------------------------

// agentMarketplaceFactory creates agent profiles over the
// AgentCreateStore seam with workspace mkdir and rollback — the
// local half of the Bun createAgentProfile + acquireUseRelease
// pattern. All failures are plain errors: the extras apply loops
// surface them as per-agent skip reasons.
type agentMarketplaceFactory struct {
	store      AgentCreateStore
	agentsRoot string
	resolver   *AgentCreateService
	now        func() string
}

func newAgentMarketplaceFactory(deps AgentMarketplaceDeps) *agentMarketplaceFactory {
	now := deps.Now
	if now == nil {
		now = nowRFC3339Millis
	}
	return &agentMarketplaceFactory{
		store:      deps.Store,
		agentsRoot: deps.AgentsRoot,
		resolver:   NewAgentCreateService(AgentCreateDeps{Defaults: deps.Defaults}),
		now:        now,
	}
}

// createProfile inserts one agent row (newest first, via the store)
// after mkdir-ing its workspace, mirroring AgentCreateService's
// createOwned minus the initial-message delivery (imports have no
// initial message). On any failure after the mkdir the workspace
// is removed; the caller rolls back a created row with rollback.
func (f *agentMarketplaceFactory) createProfile(ctx context.Context, name, description, avatarSeed string, modelOverride *string) (extras.InstalledAgent, string, string, error) {
	// Shape validation mirrors the create validators (name trimmed
	// text <=80, description <=2000, avatar seed pattern), in
	// UTF-16 units like every wire limit here.
	name = strings.TrimSpace(name)
	if name == "" || utf16Len(name) > extras.AgentImportMaxName {
		return extras.InstalledAgent{}, "", "", errors.New("invalid agent name")
	}
	if utf16Len(description) > agentCreateDescriptionMaxUTF16 {
		return extras.InstalledAgent{}, "", "", errors.New("invalid agent description")
	}
	if !agentCreateAvatarSeedPattern.MatchString(avatarSeed) {
		return extras.InstalledAgent{}, "", "", errors.New("invalid agent avatar seed")
	}
	if f.store == nil {
		return extras.InstalledAgent{}, "", "", errors.New("agent creation store unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	agentID := "agent-" + newUUID()
	threadID := "openbot-thread-" + agentID // stableThreadId, like agent_create
	workspacePath := filepath.Join("agents", agentID)
	if f.agentsRoot != "" {
		workspacePath = filepath.Join(f.agentsRoot, agentID)
		if err := os.MkdirAll(workspacePath, 0o700); err != nil {
			return extras.InstalledAgent{}, "", "", fmt.Errorf("agent_marketplace: workspace: %w", err)
		}
	}
	provider, model, effort := f.resolver.resolveModel(AgentCreateInput{Model: modelOverride})
	rec := AgentCreateRecord{
		ID:              agentID,
		Name:            name,
		Description:     strings.TrimSpace(description),
		Provider:        provider,
		Model:           model,
		ReasoningEffort: effort,
		AvatarSeed:      avatarSeed,
		ThreadID:        threadID,
		WorkspacePath:   workspacePath,
		UpdatedAt:       f.now(),
	}
	if err := f.store.InsertCreatedAgent(ctx, rec); err != nil {
		if f.agentsRoot != "" {
			_ = os.RemoveAll(workspacePath)
		}
		return extras.InstalledAgent{}, "", "", err
	}
	return extras.InstalledAgent{AgentID: agentID, Name: name}, workspacePath, threadID, nil
}

// rollback removes a just-created profile (row + workspace), the
// Bun deleteAgent half of a failed import. Best-effort: the apply
// loop is already failing this agent.
func (f *agentMarketplaceFactory) rollback(ctx context.Context, agentID, threadID, workspacePath string) {
	if ctx == nil {
		ctx = context.Background()
	}
	if f.store != nil {
		_ = f.store.DeleteCreatedAgent(ctx, agentID, threadID)
	}
	if f.agentsRoot != "" && workspacePath != "" {
		_ = os.RemoveAll(workspacePath)
	}
}

// ---------------------------------------------------------------------
// extras.AgentCreator (agent-import-v1/v2 apply)
// ---------------------------------------------------------------------

// AgentMarketplaceCreator is the concrete extras.AgentCreator over
// the AgentCreateStore seam. It creates preview agents as real
// profiles (see the file header for what the staged preview does
// and does not carry) and preview channels through the channel
// store, resolving channel member keys through the agents created
// earlier in the same apply (the Bun agentIds map). The key map is
// per-creator and overwritten by newer creates, so a channel in
// the same apply always resolves to that apply's agents; it lives
// as long as the service does (bounded by overwrite, one entry per
// import key ever seen — at most the roster's worth of keys).
type AgentMarketplaceCreator struct {
	factory  *agentMarketplaceFactory
	channels AgentMarketplaceChannelStore

	mu      sync.Mutex
	created map[string]string // import key -> agentID
}

var _ extras.AgentCreator = (*AgentMarketplaceCreator)(nil)

// NewAgentMarketplaceCreator builds the import creator from deps.
func NewAgentMarketplaceCreator(deps AgentMarketplaceDeps) *AgentMarketplaceCreator {
	return &AgentMarketplaceCreator{
		factory:  newAgentMarketplaceFactory(deps),
		channels: deps.Channels,
		created:  map[string]string{},
	}
}

// CreateAgent creates one imported agent profile. The avatar seed
// mirrors the Bun (`<key>-<uuid>`); the title and the archive
// payload are not carried by the preview (see the file header).
func (c *AgentMarketplaceCreator) CreateAgent(agent extras.AgentImportPreviewAgent) (extras.InstalledAgent, error) {
	if !extras.ValidAgentImportKey(agent.Key) {
		return extras.InstalledAgent{}, errors.New("invalid import agent key")
	}
	if utf16Len(agent.Title) > 120 { // agent-import-v1.ts title string(120)
		return extras.InstalledAgent{}, errors.New("invalid import agent title")
	}
	ctx := context.Background()
	created, _, _, err := c.factory.createProfile(ctx, agent.Name, agent.Description, agent.Key+"-"+newUUID(), nil)
	if err != nil {
		return extras.InstalledAgent{}, err
	}
	c.mu.Lock()
	c.created[agent.Key] = created.AgentID
	c.mu.Unlock()
	return created, nil
}

// CreateChannel creates one imported channel from the agents
// created earlier in the same apply. Members whose keys did not
// import are dropped (the Bun flatMaps the same way); a channel
// with no imported members is skipped, like the Bun
// noMembersImported failure. Channel instructions/memories/
// routines from the manifest are not in the preview and are not
// restored (see the file header).
func (c *AgentMarketplaceCreator) CreateChannel(channel extras.AgentImportPreviewChannel) (extras.InstalledAgent, error) {
	if !extras.ValidAgentImportKey(channel.Key) {
		return extras.InstalledAgent{}, errors.New("invalid import channel key")
	}
	if c.channels == nil {
		return extras.InstalledAgent{}, errors.New("channel creation is not supported by this host")
	}
	if strings.TrimSpace(channel.Name) == "" || utf16Len(channel.Name) > extras.AgentImportMaxName {
		return extras.InstalledAgent{}, errors.New("invalid import channel name")
	}
	c.mu.Lock()
	members := make([]ChannelMember, 0, len(channel.MemberKeys))
	for _, key := range channel.MemberKeys {
		if agentID, ok := c.created[key]; ok && agentID != "" {
			members = append(members, ChannelMember{AgentID: agentID})
		}
	}
	var lead *string
	if channel.LeadKey != nil {
		if agentID, ok := c.created[*channel.LeadKey]; ok && agentID != "" {
			lead = &agentID
		}
	}
	c.mu.Unlock()
	if len(members) == 0 {
		return extras.InstalledAgent{}, errors.New("no imported members for channel")
	}
	ctx := context.Background()
	channelID := newUUID()
	saved, err := c.channels.Save(ctx, channelID, ChannelDraftInput{
		Name:         strings.TrimSpace(channel.Name),
		Title:        channel.Title,
		Instructions: "",
		Members:      members,
		LeadAgentID:  lead,
	}, false)
	if err != nil {
		return extras.InstalledAgent{}, err
	}
	if saved == nil || saved.ID == "" {
		return extras.InstalledAgent{}, errors.New("channel creation returned no channel")
	}
	return extras.InstalledAgent{AgentID: saved.ID, Name: saved.Name}, nil
}

// ---------------------------------------------------------------------
// extras.HermesCreator (hermes-import-v1 apply)
// ---------------------------------------------------------------------

// agentMarketplaceHermesLinksFile is the on-disk links shape
// (Bun StoredLinks): {"version":1,"links":{directory:agentId}}.
type agentMarketplaceHermesLinksFile struct {
	Version int               `json:"version"`
	Links   map[string]string `json:"links"`
}

// AgentMarketplaceHermesCreator is the concrete extras.HermesCreator
// over the AgentCreateStore seam plus the Bun-compatible links
// file. Only the profile and the SOUL.md instructions are imported
// (see the file header); skills/routines/memories/MCP items and
// the approve-only secrets/terminal/gateway/history items are
// never copied. Creates are serialized on the links mutex so a
// concurrent apply of the same profile cannot duplicate it.
type AgentMarketplaceHermesCreator struct {
	factory   *agentMarketplaceFactory
	linksPath string

	mu          sync.Mutex
	linksLoaded bool
	links       map[string]string
}

var _ extras.HermesCreator = (*AgentMarketplaceHermesCreator)(nil)

// NewAgentMarketplaceHermesCreator builds the Hermes creator.
func NewAgentMarketplaceHermesCreator(deps AgentMarketplaceDeps) *AgentMarketplaceHermesCreator {
	return &AgentMarketplaceHermesCreator{
		factory:   newAgentMarketplaceFactory(deps),
		linksPath: deps.HermesLinksPath,
	}
}

// CreateHermesAgent imports one Hermes profile: re-imports of a
// linked profile return the linked agent; fresh profiles become
// new agents whose description is the SOUL.md persona when the
// caller allowed `instructions` (long SOULs are copied into the
// workspace, like the Bun). The profile model, when it passes the
// usage-model validator, becomes the agent model.
func (c *AgentMarketplaceHermesCreator) CreateHermesAgent(profile extras.HermesImportProfile, allowed []string) (extras.InstalledAgent, error) {
	if !extras.ValidHermesProfileKey(profile.Key) {
		return extras.InstalledAgent{}, errors.New("invalid Hermes profile key")
	}
	if strings.TrimSpace(profile.Name) == "" || utf16Len(profile.Name) > extras.AgentImportMaxName {
		return extras.InstalledAgent{}, errors.New("invalid Hermes profile name")
	}
	// The allow list may only name items of this profile (the
	// apply loop already checks; direct callers get the same gate).
	known := make(map[string]bool, len(profile.Items))
	for _, item := range profile.Items {
		known[item.ID] = true
	}
	allow := make(map[string]bool, len(allowed))
	for _, id := range allowed {
		if !known[id] {
			return extras.InstalledAgent{}, errors.New("unknown Hermes item")
		}
		allow[id] = true
	}

	ctx := context.Background()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadLinksLocked()
	linkKey := agentMarketplaceHermesLinkKey(profile)
	if linkedID := c.links[linkKey]; linkedID != "" && c.factory.store != nil {
		if existing, found, err := c.factory.store.Agent(ctx, linkedID); err == nil && found {
			name := profile.Name
			var parsed struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(existing, &parsed) == nil && parsed.Name != "" {
				name = parsed.Name
			}
			// Already imported: return the linked agent. The Bun
			// additionally refreshes the description here via
			// updateAgent; this host has no update verb on the
			// creation store yet (documented in the file header).
			return extras.InstalledAgent{AgentID: linkedID, Name: name}, nil
		}
		// Linked agent is gone (or unreadable): fall through and
		// create fresh, then re-point the link below.
	}

	description := ""
	soul := ""
	long := false
	if allow["instructions"] && profile.Path != "" {
		if text, err := readHermesSoul(profile.Path); err == nil {
			soul = text
			description, long = agentMarketplacePersonaInstructions(text)
		}
		// An unreadable SOUL.md degrades to an empty description:
		// the preview reader already decided the item exists from
		// the same files, so this only fires on a race/delete.
	}
	var modelOverride *string
	if profile.Model != nil && IsValidUsageModel(*profile.Model) {
		modelOverride = profile.Model
	}
	avatarSeed := "hermes-" + profile.Key + "-" + newUUID()
	created, workspacePath, threadID, err := c.factory.createProfile(ctx, profile.Name, description, avatarSeed, modelOverride)
	if err != nil {
		return extras.InstalledAgent{}, err
	}
	if long {
		if err := writeAgentMarketplaceFile(filepath.Join(workspacePath, agentMarketplaceHermesSoulCopyRel), []byte(soul)); err != nil {
			c.factory.rollback(ctx, created.AgentID, threadID, workspacePath)
			return extras.InstalledAgent{}, err
		}
	}
	c.links[linkKey] = created.AgentID
	// Best-effort like the Bun (a failed link save is a warning
	// there, not a failed import): the agent exists either way and
	// a later re-import would duplicate instead of linking.
	_ = c.saveLinksLocked()
	return created, nil
}

// agentMarketplaceHermesLinkKey is the links-file key for a
// profile: the cleaned profile directory (the preview Path), or a
// synthetic key when the caller supplied no path. The Bun keys by
// realpath(directory); Clean is the local equivalent for the
// paths the extras reader produces.
func agentMarketplaceHermesLinkKey(profile extras.HermesImportProfile) string {
	if strings.TrimSpace(profile.Path) != "" {
		return filepath.Clean(profile.Path)
	}
	return "key:" + profile.Key
}

// readHermesSoul reads <profileDir>/SOUL.md, capped. A missing
// file is an error the caller degrades (see CreateHermesAgent).
func readHermesSoul(profileDir string) (string, error) {
	f, err := os.Open(filepath.Join(profileDir, "SOUL.md"))
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, agentMarketplaceHermesMaxSoulBytes))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// agentMarketplacePersonaInstructions mirrors personaInstructions:
// the SOUL text when it fits the description bound (UTF-16 units),
// else the last-paragraph prefix that fits plus the pointer to the
// workspace copy, flagged long so the caller copies the full text.
func agentMarketplacePersonaInstructions(soul string) (string, bool) {
	limit := agentCreateDescriptionMaxUTF16
	if utf16Len(soul) <= limit {
		return soul, false
	}
	room := limit - utf16Len(agentMarketplaceHermesSoulPointer)
	start := truncateUTF16(soul, room)
	if paragraph := strings.LastIndex(start, "\n\n"); paragraph > room/2 {
		start = start[:paragraph]
	}
	start = strings.TrimRightFunc(start, unicode.IsSpace)
	return start + agentMarketplaceHermesSoulPointer, true
}

// loadLinksLocked reads the links file once (missing/corrupt/
// wrong-version reads as empty, like the Bun decodeLinks).
// Caller holds mu.
func (c *AgentMarketplaceHermesCreator) loadLinksLocked() {
	if c.linksLoaded {
		return
	}
	c.linksLoaded = true
	c.links = map[string]string{}
	if c.linksPath == "" {
		return
	}
	data, err := os.ReadFile(c.linksPath)
	if err != nil {
		return
	}
	var stored agentMarketplaceHermesLinksFile
	if json.Unmarshal(data, &stored) != nil || stored.Version != agentMarketplaceLinksVersion {
		return
	}
	for dir, agentID := range stored.Links {
		if agentID != "" && utf16Len(agentID) <= agentWireIdentifierMaxUTF16 {
			c.links[dir] = agentID
		}
	}
}

// saveLinksLocked atomically rewrites the links file (temp +
// rename, 0600). Caller holds mu.
func (c *AgentMarketplaceHermesCreator) saveLinksLocked() error {
	if c.linksPath == "" {
		return nil
	}
	body, err := json.Marshal(agentMarketplaceHermesLinksFile{Version: agentMarketplaceLinksVersion, Links: c.links})
	if err != nil {
		return err
	}
	return writeAgentMarketplaceFile(c.linksPath, body)
}

// writeAgentMarketplaceFile writes data atomically: parent mkdir
// 0700, temp file 0600 in the same directory, rename over the
// target. The temp name carries a UUID so concurrent writers
// (only the Hermes creator here, serialized) never collide.
func writeAgentMarketplaceFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp-" + newUUID()
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// ---------------------------------------------------------------------
// Gated remote adapters: extras.Publisher / extras.Installer
// ---------------------------------------------------------------------

// The extras dispatcher renders *extras.Error with its own status
// and everything else as a 500; the Bun publish/install routes map
// service failures to 409 with the failure message. These helpers
// keep that mapping producer-side so a future remote func's errors
// surface like the Bun's instead of as opaque 500s.
func extrasInvalid(message string) *extras.Error {
	return &extras.Error{Code: "invalid_request", Message: message, Status: http.StatusBadRequest}
}

func extrasUnsupported(message string) *extras.Error {
	return &extras.Error{Code: "unsupported", Message: message, Status: http.StatusBadRequest}
}

func extrasHostError(message string) *extras.Error {
	return &extras.Error{Code: "host_error", Message: message, Status: http.StatusInternalServerError}
}

// extrasRemoteFailure converts a remote func failure to the Bun
// route shape: an *extras.Error passes through, anything else is
// the 409 the publish/install routes answer.
func extrasRemoteFailure(err error) error {
	if err == nil {
		return nil
	}
	var rpcErr *extras.Error
	if errors.As(err, &rpcErr) {
		return rpcErr
	}
	return &extras.Error{Code: "marketplace_failed", Message: err.Error(), Status: http.StatusConflict}
}

// validateInstalledAgent checks an installer result against the
// agent-install-v1 codec ({agentId: identifier, name: string(256)}).
// An invalid remote answer is a host error, never a fix-up.
func validateInstalledAgent(installed extras.InstalledAgent) error {
	if strings.TrimSpace(installed.AgentID) == "" || utf16Len(installed.AgentID) > agentWireIdentifierMaxUTF16 {
		return extrasHostError("marketplace returned an invalid agent id")
	}
	if strings.TrimSpace(installed.Name) == "" || utf16Len(installed.Name) > extras.TemplateMaxName {
		return extrasHostError("marketplace returned an invalid agent name")
	}
	return nil
}

// AgentMarketplacePublisher is the gated extras.Publisher adapter:
// shape validation + delegation to the injected remote funcs. With
// no func it answers the honest unsupported — but the wiring never
// injects it in that state, so the capability stays unannounced.
type AgentMarketplacePublisher struct {
	PublishFunc   func(agentID, card string) (extras.TemplatePublication, error)
	UnpublishFunc func(agentID string) error
}

var _ extras.Publisher = (*AgentMarketplacePublisher)(nil)

// NewAgentMarketplacePublisher builds the gated publisher from deps.
func NewAgentMarketplacePublisher(deps AgentMarketplaceDeps) *AgentMarketplacePublisher {
	return &AgentMarketplacePublisher{PublishFunc: deps.RemotePublish, UnpublishFunc: deps.RemoteUnpublish}
}

// Publish validates the publish input (agent id bound, optional
// base64 PNG card — isAgentTemplateCardPng in the Bun) and
// delegates. The extras handler already applied the same card
// length bound; this is the defense-in-depth copy for direct use.
func (p *AgentMarketplacePublisher) Publish(agentID, card string) (extras.TemplatePublication, error) {
	if strings.TrimSpace(agentID) == "" || utf16Len(agentID) > agentWireIdentifierMaxUTF16 {
		return extras.TemplatePublication{}, extrasInvalid("invalid agent id")
	}
	if len(card) > extras.TemplateImageBase64Max {
		return extras.TemplatePublication{}, extrasInvalid("invalid template card")
	}
	if card != "" && !agentMarketplaceIsPNGCard(card) {
		return extras.TemplatePublication{}, extrasInvalid("invalid template card")
	}
	if p == nil || p.PublishFunc == nil {
		return extras.TemplatePublication{}, extrasUnsupported("template publish is not supported by this host")
	}
	publication, err := p.PublishFunc(agentID, card)
	if err != nil {
		return extras.TemplatePublication{}, extrasRemoteFailure(err)
	}
	// agent-publish-v1 publication codec: templateId identifier,
	// shareUrl string(2048), publishedAt string(64). An invalid
	// remote answer must not be laundered into a valid-looking one.
	if strings.TrimSpace(publication.TemplateID) == "" || utf16Len(publication.TemplateID) > agentWireIdentifierMaxUTF16 ||
		strings.TrimSpace(publication.ShareURL) == "" || utf16Len(publication.ShareURL) > 2048 ||
		strings.TrimSpace(publication.PublishedAt) == "" || utf16Len(publication.PublishedAt) > 64 {
		return extras.TemplatePublication{}, extrasHostError("marketplace returned an invalid publication")
	}
	return publication, nil
}

// Unpublish delegates to the remote func when wired.
func (p *AgentMarketplacePublisher) Unpublish(agentID string) error {
	if strings.TrimSpace(agentID) == "" || utf16Len(agentID) > agentWireIdentifierMaxUTF16 {
		return extrasInvalid("invalid agent id")
	}
	if p == nil || p.UnpublishFunc == nil {
		return extrasUnsupported("template unpublish is not supported by this host")
	}
	return extrasRemoteFailure(p.UnpublishFunc(agentID))
}

// agentMarketplaceIsPNGCard reports whether card is base64 decoding
// to PNG magic bytes (the Bun isAgentTemplateCardPng gate).
func agentMarketplaceIsPNGCard(card string) bool {
	decoded, err := base64.StdEncoding.DecodeString(card)
	if err != nil || len(decoded) < 8 {
		return false
	}
	pngMagic := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	for i, b := range pngMagic {
		if decoded[i] != b {
			return false
		}
	}
	return true
}

// AgentMarketplaceInstaller is the gated extras.Installer adapter:
// shape validation + delegation to the injected remote funcs. The
// extras Gate still decides whether installs may run at all (the
// wiring only opens it when both funcs are wired).
type AgentMarketplaceInstaller struct {
	InstallTemplateFunc    func(input extras.InstallTemplateInput) (extras.InstalledAgent, error)
	InstallMarketplaceFunc func(input extras.InstallMarketplaceInput) (extras.InstalledAgent, error)
}

var _ extras.Installer = (*AgentMarketplaceInstaller)(nil)

// NewAgentMarketplaceInstaller builds the gated installer from deps.
func NewAgentMarketplaceInstaller(deps AgentMarketplaceDeps) *AgentMarketplaceInstaller {
	return &AgentMarketplaceInstaller{
		InstallTemplateFunc:    deps.RemoteInstallTemplate,
		InstallMarketplaceFunc: deps.RemoteInstallMarketplace,
	}
}

// InstallTemplate validates the template-install input and delegates.
func (i *AgentMarketplaceInstaller) InstallTemplate(input extras.InstallTemplateInput) (extras.InstalledAgent, error) {
	if strings.TrimSpace(input.TemplateID) == "" || utf16Len(input.TemplateID) > agentWireIdentifierMaxUTF16 {
		return extras.InstalledAgent{}, extrasInvalid("invalid template id")
	}
	if !extras.ValidTimezone(input.Timezone) {
		return extras.InstalledAgent{}, extrasInvalid("invalid timezone")
	}
	if utf16Len(input.ExpectedUpdatedAt) > 64 {
		return extras.InstalledAgent{}, extrasInvalid("invalid expected updated at")
	}
	if i == nil || i.InstallTemplateFunc == nil {
		return extras.InstalledAgent{}, extrasUnsupported("agent install is not supported by this host")
	}
	installed, err := i.InstallTemplateFunc(input)
	if err != nil {
		return extras.InstalledAgent{}, extrasRemoteFailure(err)
	}
	if err := validateInstalledAgent(installed); err != nil {
		return extras.InstalledAgent{}, err
	}
	return installed, nil
}

// InstallMarketplace validates the marketplace-install input and
// delegates.
func (i *AgentMarketplaceInstaller) InstallMarketplace(input extras.InstallMarketplaceInput) (extras.InstalledAgent, error) {
	if strings.TrimSpace(input.ListingID) == "" || utf16Len(input.ListingID) > agentWireIdentifierMaxUTF16 {
		return extras.InstalledAgent{}, extrasInvalid("invalid listing id")
	}
	if !extras.ValidTimezone(input.Timezone) {
		return extras.InstalledAgent{}, extrasInvalid("invalid timezone")
	}
	if strings.TrimSpace(input.ReceiptID) == "" || utf16Len(input.ReceiptID) > agentWireIdentifierMaxUTF16 {
		return extras.InstalledAgent{}, extrasInvalid("invalid receipt id")
	}
	if i == nil || i.InstallMarketplaceFunc == nil {
		return extras.InstalledAgent{}, extrasUnsupported("agent install is not supported by this host")
	}
	installed, err := i.InstallMarketplaceFunc(input)
	if err != nil {
		return extras.InstalledAgent{}, extrasRemoteFailure(err)
	}
	if err := validateInstalledAgent(installed); err != nil {
		return extras.InstalledAgent{}, err
	}
	return installed, nil
}

// ---------------------------------------------------------------------
// Gated remote adapter: AgentMarketplaceUpdater (agent-update-v1)
// ---------------------------------------------------------------------

// AgentMarketplaceUpdaterAdapter is the gated
// AgentMarketplaceUpdater: shape validation + delegation to the
// injected remote func. The teamapi route handler already decoded
// and bounded the same fields; this adapter is the producer-side
// copy so direct callers get the same ruling.
type AgentMarketplaceUpdaterAdapter struct {
	UpdateFunc func(ctx context.Context, req AgentMarketplaceUpdateRequest) (string, error)
}

var _ AgentMarketplaceUpdater = (*AgentMarketplaceUpdaterAdapter)(nil)

// NewAgentMarketplaceUpdaterAdapter builds the gated updater.
func NewAgentMarketplaceUpdaterAdapter(deps AgentMarketplaceDeps) *AgentMarketplaceUpdaterAdapter {
	return &AgentMarketplaceUpdaterAdapter{UpdateFunc: deps.RemoteUpdateMarketplace}
}

// UpdateMarketplaceAgent validates the update request, delegates,
// and maps failures the way the Bun install route does (409 with
// the failure message; *Error passes through).
func (u *AgentMarketplaceUpdaterAdapter) UpdateMarketplaceAgent(ctx context.Context, req AgentMarketplaceUpdateRequest) (string, error) {
	if err := checkContractAgentID(req.AgentID); err != nil {
		return "", err
	}
	if strings.TrimSpace(req.ListingID) == "" || utf16Len(req.ListingID) > agentWireIdentifierMaxUTF16 {
		return "", errInvalid("listingId is invalid")
	}
	if !extras.ValidTimezone(req.Timezone) {
		return "", errInvalid("timezone is invalid")
	}
	if u == nil || u.UpdateFunc == nil {
		return "", errUnsupported("agent marketplace update is not supported by this host")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	name, err := u.UpdateFunc(ctx, req)
	if err != nil {
		var rpcErr *Error
		if errors.As(err, &rpcErr) {
			return "", rpcErr
		}
		return "", &Error{Code: "marketplace_update_failed", Message: err.Error(), Status: http.StatusConflict}
	}
	if strings.TrimSpace(name) == "" {
		return "", errInvalid("Invalid marketplace update.")
	}
	return name, nil
}

// ---------------------------------------------------------------------
// Wiring
// ---------------------------------------------------------------------

// AgentMarketplaceWiring mounts the marketplace producers from
// AgentMarketplaceDeps. The zero value is safe (every producer
// answers honestly / stays unannounced). Typed-nil Store values
// read as absent, like the agent-create wiring.
type AgentMarketplaceWiring struct {
	Deps AgentMarketplaceDeps
}

// NewAgentMarketplaceWiring captures the coordinator-shaped deps.
func NewAgentMarketplaceWiring(deps AgentMarketplaceDeps) AgentMarketplaceWiring {
	return AgentMarketplaceWiring{Deps: deps}
}

// storeOK reports whether a usable creation store was supplied
// (dropping typed nils so the announcement gates never see a
// producer that cannot persist).
func (w AgentMarketplaceWiring) storeOK() bool {
	return !agentCreateAttachIsNil(w.Deps.Store)
}

// Creator returns the import creator, or nil without a store
// (wiring nil keeps agent-import-v1/v2 unannounced — announcing
// imports that cannot create agents would mislead the app).
func (w AgentMarketplaceWiring) Creator() extras.AgentCreator {
	if !w.storeOK() {
		return nil
	}
	return NewAgentMarketplaceCreator(w.Deps)
}

// HermesCreator returns the Hermes creator, or nil without a store.
func (w AgentMarketplaceWiring) HermesCreator() extras.HermesCreator {
	if !w.storeOK() {
		return nil
	}
	return NewAgentMarketplaceHermesCreator(w.Deps)
}

// Publisher returns the gated publisher only when a remote func is
// wired (either direction); nil keeps agent-publish-v1 unannounced.
func (w AgentMarketplaceWiring) Publisher() extras.Publisher {
	if w.Deps.RemotePublish == nil && w.Deps.RemoteUnpublish == nil {
		return nil
	}
	return NewAgentMarketplacePublisher(w.Deps)
}

// Installer returns the gated installer only when a remote install
// func is wired; nil keeps agent-install-v1 unannounced and the
// extras Gate closed.
func (w AgentMarketplaceWiring) Installer() extras.Installer {
	if w.Deps.RemoteInstallTemplate == nil && w.Deps.RemoteInstallMarketplace == nil {
		return nil
	}
	return NewAgentMarketplaceInstaller(w.Deps)
}

// MarketplaceUpdater returns the gated updater only when its
// remote func is wired; nil keeps agent-update-v1 unannounced.
func (w AgentMarketplaceWiring) MarketplaceUpdater() AgentMarketplaceUpdater {
	if w.Deps.RemoteUpdateMarketplace == nil {
		return nil
	}
	return NewAgentMarketplaceUpdaterAdapter(w.Deps)
}

// installerComplete reports whether both remote install funcs are
// wired — the Bun gate pair (marketplaceAgents + agentTemplates)
// the extras Gate.Open() requires before any install may run.
func (w AgentMarketplaceWiring) installerComplete() bool {
	return w.Deps.RemoteInstallTemplate != nil && w.Deps.RemoteInstallMarketplace != nil
}

// tailStore resolves the router Store for the agent-tail attach:
// explicit TailStore wins, else the creation Store when it
// implements Store (the daemon's *SQLStore does).
func (w AgentMarketplaceWiring) tailStore() Store {
	if !agentCreateAttachIsNil(w.Deps.TailStore) {
		return w.Deps.TailStore
	}
	if store := w.Deps.Store; store != nil && !agentCreateAttachIsNil(store) {
		if routerStore, ok := store.(Store); ok {
			return routerStore
		}
	}
	return nil
}

// TailDeps builds the AgentTailDeps this wiring decides through,
// for a coordinator that prefers passing the producers into
// WithAgentTailCapabilities directly (svc may be nil; the
// extras-field gates then stay closed exactly like agent_tail's).
func (w AgentMarketplaceWiring) TailDeps(svc *extras.Service) AgentTailDeps {
	return AgentTailDeps{
		Store:              w.tailStore(),
		Extras:             svc,
		Publisher:          w.Publisher(),
		Creator:            w.Creator(),
		HermesCreator:      w.HermesCreator(),
		Installer:          w.Installer(),
		ImportSpoolDir:     w.Deps.ImportSpoolDir,
		MarketplaceUpdater: w.MarketplaceUpdater(),
	}
}

// Attach injects the real producers into the shared extras
// service's nil fields (an already-wired producer wins, like every
// other attach), opens the extras install Gate only with a
// complete remote installer, and re-decides the six capabilities
// through WithAgentTailCapabilities. It returns the capability
// names that attach announced (agent-import-v1, agent-import-v2
// and hermes-import-v1 with a store; publish/install/update only
// with their remote funcs) for the daemon log. A nil router
// attaches nothing; a nil svc skips the extras injection (the
// updater upgrade still applies).
//
// Call once at startup after AddAdminRoutes. If the coordinator
// already called WithAgentTailCapabilities, this second call is
// the agent_tail idempotent re-decision: routes it owns are
// upserted in place and announcements only flip on. (The v2 spool
// is rebuilt empty — at startup no upload is in flight yet.)
func (w AgentMarketplaceWiring) Attach(r *Router, svc *extras.Service) []string {
	if r == nil {
		return nil
	}
	deps := w.TailDeps(svc)
	if svc != nil {
		if deps.Creator != nil && svc.Creator == nil {
			svc.Creator = deps.Creator
		}
		if deps.HermesCreator != nil && svc.HermesCreator == nil {
			svc.HermesCreator = deps.HermesCreator
		}
		if deps.Publisher != nil && svc.Publisher == nil {
			svc.Publisher = deps.Publisher
		}
		if deps.Installer != nil && svc.Installer == nil {
			svc.Installer = deps.Installer
		}
		if w.installerComplete() {
			svc.Gate = extras.Gate{MarketplaceAgents: true, AgentTemplates: true}
		}
	}
	return r.WithAgentTailCapabilities(deps)
}
