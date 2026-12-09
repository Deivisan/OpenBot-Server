// ACP registry (acp-registry-v1): the six admin routes that let the
// app search the Agent Client Protocol registry and install registry
// agents as custom agents on this host.
//
// Contract (packages/contracts/src/team-protocol/acp-registry-v1.ts
// @ fork pin 5221b9a222): POST /v1/admin/acp-registry/{search,
// installed,status,install,cancel,remove}, all adminRoute. Bodies:
// search/install are bare lists / {agents, restart}; cancel/remove
// answer {}. Wire limits: registryId string(128), query string(256),
// entry list ≤4096.
//
// Bun host behavior (src/main/team-api/route-acp-registry.ts +
// src/main/acp-registry.ts):
//   - The headless host passes NO admin.acpRegistry
//     (packages/server-headless/src/main.ts) and #servedCapabilities
//     gates acp-registry-v1 on it (team-api-server.ts:3692), so Bun
//     headless answers every route 400 registryUnavailable BEFORE
//     requireAdmin and before any body parse.
//   - With the registry wired, the route requires admin, parses with
//     the boundary parsers (acp-registry-boundary.ts), and converts
//     EVERY failure inside the switch — parse errors included — to
//     HttpError 409 with the redacted message. This file mirrors
//     that: service errors (parse included) are 409 registry_error
//     with the Bun source-text messages below.
//   - AcpRegistry keeps installed.json records under
//     <dir>/acp-registry (generation folders under versions/),
//     tracks installing/failed operations, serializes commits,
//     rolls a failed save back, and uninstalls under a runtime
//     removal gate. The service below mirrors each step; the three
//     pieces with no producer in this host today are seams:
//     Catalog (acp.HTTPCatalog is the real source),
//     Installer (acp.RealRegistryInstaller is the real preparer),
//     and Agents — the Bun CustomAgentChanges subset (list /
//     saveIfUnchanged / remove + restart result). There is no
//     custom-agent store in the Go host yet (custom-agents-v1 stays
//     a gated refusal in misc_admin_caps.go), so until the daemon
//     wires all three seams the routes answer the Bun gated 400
//     and the capability is NOT announced. No producer is invented:
//     an unwired catalog/installer never yields a fake empty list
//     or a fake install.
package teamapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// ACPRegistryCapability is the acp-registry-v1 capability name.
const ACPRegistryCapability = "acp-registry-v1"

// ACP registry routes (acp-registry-v1.ts ACP_REGISTRY_ROUTES).
const (
	ACPRegistrySearchRoute    = "/v1/admin/acp-registry/search"
	ACPRegistryInstalledRoute = "/v1/admin/acp-registry/installed"
	ACPRegistryStatusRoute    = "/v1/admin/acp-registry/status"
	ACPRegistryInstallRoute   = "/v1/admin/acp-registry/install"
	ACPRegistryCancelRoute    = "/v1/admin/acp-registry/cancel"
	ACPRegistryRemoveRoute    = "/v1/admin/acp-registry/remove"
)

// Bun source texts (packages/i18n/src/messages/en/error/provider.ts),
// pinned verbatim; a typo here fails the tests that pin them.
const (
	acpRegistryUnavailableText      = "The ACP registry is not available. Try again."
	acpRegistryInvalidText          = "The ACP registry returned invalid data."
	acpRegistryMissingText          = "This agent is not in the ACP registry."
	acpRegistryBusyText             = "An installation is already in progress for this agent."
	acpRegistryCancelledText        = "The agent installation was cancelled."
	acpRegistryInstallFailedText    = "The agent installation failed. The previous installation is unchanged."
	acpRegistryBindingChangedText   = "The custom agent changed during installation. Try again."
	acpRegistryRemoveBusyText       = "Wait for the agent installation and active ACP work to finish before you remove it."
	acpRegistryNativeInvalidText    = "The provider download does not contain a valid installation."
	acpRegistryChecksumText         = "The provider installation did not pass its integrity check."
	acpCustomAgentIDInvalidText     = "An agent ID must be lowercase letters, digits or `-`, and cannot be the ID of a built-in provider."
	acpRegistryParseIDText          = "Invalid registry agent ID."
	acpRegistryParseQueryText       = "Invalid registry search."
	acpRegistryParseInstallText     = "Invalid registry installation request."
	acpRegistryPrerequisiteTemplate = "Install %s on the host before you install this agent."
)

// acpRegistryPaths lists the six POST paths in contract order.
var acpRegistryPaths = []string{
	ACPRegistrySearchRoute,
	ACPRegistryInstalledRoute,
	ACPRegistryStatusRoute,
	ACPRegistryInstallRoute,
	ACPRegistryCancelRoute,
	ACPRegistryRemoveRoute,
}

// --- custom-agents seam (Bun CustomAgentChanges subset) ----------------------

// ACPRegistryAgent is one saved custom agent summary (Bun
// CustomAgentSummary). ResolvedCommand nil renders wire null.
type ACPRegistryAgent struct {
	ID              string
	Name            string
	Command         string
	Args            []string
	EnvNames        []string
	UsagePrompt     *string
	ResolvedCommand *string
}

// ACPRegistryEnvInput is one env entry of a save (Bun
// CustomAgentEnvInput; Value nil clears the name).
type ACPRegistryEnvInput struct {
	Name  string
	Value *string
}

// ACPRegistrySaveInput mirrors Bun SaveCustomAgentInput.
type ACPRegistrySaveInput struct {
	ID          string
	Name        string
	Command     string
	Args        []string
	Env         []ACPRegistryEnvInput
	UsagePrompt *string
}

// ACPRegistryCustomAgents is the seam the registry install flow
// writes through: the Bun CustomAgentChanges list/saveIfUnchanged/
// remove subset, returning the post-save agent list and the runtime
// restart outcome (restarted | skipped-busy | not-running). The
// implementation must apply the Bun saveIfUnchanged binding rule
// (fail when the current agent differs from expected) — the rollback
// path in this file relies on the same contract.
type ACPRegistryCustomAgents interface {
	List(ctx context.Context) ([]ACPRegistryAgent, error)
	SaveIfUnchanged(ctx context.Context, input ACPRegistrySaveInput, expected *ACPRegistryAgent) (agents []ACPRegistryAgent, restart string, err error)
	Remove(ctx context.Context, id string) (agents []ACPRegistryAgent, restart string, err error)
}

// ACPRegistryDeps is everything WithACPRegistryCapabilities needs.
// Dir is the userData root (records live in <Dir>/acp-registry).
// Target overrides the catalog binary target key (tests); empty uses
// the runtime GOOS/GOARCH mapping. WithRuntimeRemoval mirrors the
// Bun withRuntimeRemoval gate around uninstall; nil runs the removal
// directly.
type ACPRegistryDeps struct {
	Dir                string
	Catalog            acp.CatalogSource
	Installer          acp.RegistryInstaller
	Agents             ACPRegistryCustomAgents
	Target             string
	WithRuntimeRemoval func(ctx context.Context, customAgentIDs []string, fn func(ctx context.Context) error) error
}

func (d ACPRegistryDeps) wired() bool {
	return d.Dir != "" && d.Catalog != nil && d.Installer != nil && d.Agents != nil
}

// WithACPRegistryCapabilities appends the six acp-registry routes.
// When every producer is wired (Dir + Catalog + Installer + Agents)
// the routes are Admin and acp-registry-v1 is announced; otherwise
// the routes are the Bun headless gated refusal (400
// registryUnavailable, capability never announced) — honest 400
// instead of 404, exactly the Bun headless answer. Call once at
// startup. It returns the capability names it announced, for the
// daemon to log.
func (r *Router) WithACPRegistryCapabilities(deps ACPRegistryDeps) []string {
	var routes []Route
	wired := deps.wired()
	if wired {
		svc := newACPRegistryService(deps)
		routes = []Route{
			{Method: "POST", Pattern: ACPRegistrySearchRoute, Capability: ACPRegistryCapability, Handler: svc.searchHandler, Admin: true},
			{Method: "POST", Pattern: ACPRegistryInstalledRoute, Capability: ACPRegistryCapability, Handler: svc.installedHandler, Admin: true},
			{Method: "POST", Pattern: ACPRegistryStatusRoute, Capability: ACPRegistryCapability, Handler: svc.statusHandler, Admin: true},
			{Method: "POST", Pattern: ACPRegistryInstallRoute, Capability: ACPRegistryCapability, Handler: svc.installHandler, Admin: true},
			{Method: "POST", Pattern: ACPRegistryCancelRoute, Capability: ACPRegistryCapability, Handler: svc.cancelHandler, Admin: true},
			{Method: "POST", Pattern: ACPRegistryRemoveRoute, Capability: ACPRegistryCapability, Handler: svc.removeHandler, Admin: true},
		}
	} else {
		routes = gatedPostRoutes(ACPRegistryCapability, acpRegistryUnavailableText, acpRegistryPaths...)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(ACPRegistryCapability, routeRefsOf(routes))
	if !wired {
		return nil
	}
	r.setAnnouncedLocked(ACPRegistryCapability)
	return []string{ACPRegistryCapability}
}

// --- installed-records store --------------------------------------------------

// acpRegistryRecord is one installed.json row (Bun Installed schema).
type acpRegistryRecord struct {
	RegistryID    string `json:"registryId"`
	CustomAgentID string `json:"customAgentId"`
	Version       string `json:"version"`
	Distribution  string `json:"distribution"`
	Removed       bool   `json:"removed,omitempty"`
	Generation    string `json:"generation"`
	Command       string `json:"command"`
}

// acpRegistryStore persists records at <root>/installed.json with the
// Bun write discipline: dir 0700, tmp file 0600, atomic rename.
type acpRegistryStore struct {
	root string // <Dir>/acp-registry
}

func (s *acpRegistryStore) load() ([]acpRegistryRecord, error) {
	data, err := os.ReadFile(filepath.Join(s.root, "installed.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []acpRegistryRecord{}, nil
		}
		return nil, err
	}
	var records []acpRegistryRecord
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, fmt.Errorf("%w: %v", acp.ErrRegistryInvalid, err)
	}
	for _, rec := range records {
		if rec.RegistryID == "" || rec.CustomAgentID == "" || rec.Version == "" || rec.Distribution == "" || rec.Generation == "" || rec.Command == "" {
			return nil, acp.ErrRegistryInvalid
		}
	}
	if records == nil {
		records = []acpRegistryRecord{}
	}
	return records, nil
}

func (s *acpRegistryStore) write(records []acpRegistryRecord) error {
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(records)
	if err != nil {
		return err
	}
	generation := newACPRegistryGeneration()
	if generation == "" {
		return errors.New("acp registry: cannot mint temp name")
	}
	tmp := filepath.Join(s.root, "installed-"+generation+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(s.root, "installed.json")); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (s *acpRegistryStore) removeGeneration(generation string) error {
	return os.RemoveAll(filepath.Join(s.root, "versions", generation))
}

// newACPRegistryGeneration mints a UUID-shaped generation id from
// crypto/rand (the Bun randomUUID); "" only when rand fails.
func newACPRegistryGeneration() string {
	var b [16]byte
	if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
		return ""
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	hexed := hex.EncodeToString(b[:])
	return hexed[0:8] + "-" + hexed[8:12] + "-" + hexed[12:16] + "-" + hexed[16:20] + "-" + hexed[20:32]
}

// --- service ------------------------------------------------------------------

type acpRegistryOperationState struct {
	RegistryID string
	State      string
	Message    *string
}

type acpRegistryOperation struct {
	cancel     context.CancelFunc
	committing bool
	done       chan struct{}
}

type acpRegistryService struct {
	deps   ACPRegistryDeps
	store  *acpRegistryStore
	target string

	mu       sync.Mutex
	active   map[string]*acpRegistryOperation
	removing map[string]bool
	status   map[string]acpRegistryOperationState
	commitMu sync.Mutex
}

func newACPRegistryService(deps ACPRegistryDeps) *acpRegistryService {
	target := deps.Target
	if target == "" {
		target = acp.RegistryTarget(runtime.GOOS, runtime.GOARCH)
	}
	return &acpRegistryService{
		deps:     deps,
		store:    &acpRegistryStore{root: filepath.Join(deps.Dir, "acp-registry")},
		target:   target,
		active:   map[string]*acpRegistryOperation{},
		removing: map[string]bool{},
		status:   map[string]acpRegistryOperationState{},
	}
}

// acpRegistryErr builds the Bun route's 409 answer for this surface.
func acpRegistryErr(message string) *Error {
	return &Error{Code: "registry_error", Message: message, Status: http.StatusConflict}
}

// acpRegistryOpError maps an operation failure to the wire 409: known
// installer/catalog sentinels become their Bun source texts; anything
// else is the (secret-scrubbed) error message, truncated to the
// codec's 2048-unit message bound.
func acpRegistryOpError(err error, secrets []string) *Error {
	var message string
	switch {
	case errors.Is(err, acp.ErrRegistryPrerequisite):
		tool := err.Error()
		if idx := strings.LastIndex(tool, ": "); idx >= 0 {
			tool = tool[idx+2:]
		}
		message = fmt.Sprintf(acpRegistryPrerequisiteTemplate, tool)
	case errors.Is(err, acp.ErrNativeChecksum):
		message = acpRegistryChecksumText
	case errors.Is(err, acp.ErrNativeArchiveInvalid):
		message = acpRegistryNativeInvalidText
	case errors.Is(err, acp.ErrRegistryInvalid):
		message = acpRegistryInvalidText
	case errors.Is(err, acp.ErrRegistryMissing):
		message = acpRegistryMissingText
	case errors.Is(err, acp.ErrRegistryUnavailable):
		message = acpRegistryUnavailableText
	case errors.Is(err, context.Canceled):
		message = acpRegistryCancelledText
	default:
		message = acpRegistryScrub(err.Error(), secrets)
	}
	if message == "" {
		message = acpRegistryInstallFailedText
	}
	if utf16Len(message) > 2048 {
		message = string([]rune(message)[:2048])
	}
	return acpRegistryErr(message)
}

// acpRegistryScrub replaces every known secret value (catalog env
// values of length ≥4, the Bun prepare scrub) with •••.
func acpRegistryScrub(message string, secrets []string) string {
	for _, secret := range secrets {
		if len([]rune(secret)) >= 4 && secret != "" {
			message = strings.ReplaceAll(message, secret, "•••")
		}
	}
	return message
}

// acpRegistrySecrets collects env values from every distribution of
// the entry (the Bun scrub set for prepare failures).
func acpRegistrySecrets(entry acp.RegistryAgent) []string {
	var secrets []string
	collect := func(env map[string]string) {
		for _, v := range env {
			secrets = append(secrets, v)
		}
	}
	for _, binary := range entry.Distribution.Binary {
		collect(binary.Env)
	}
	if entry.Distribution.Npx != nil {
		collect(entry.Distribution.Npx.Env)
	}
	if entry.Distribution.Uvx != nil {
		collect(entry.Distribution.Uvx.Env)
	}
	return secrets
}

func (s *acpRegistryService) listAgents(ctx context.Context) ([]ACPRegistryAgent, *Error) {
	agents, err := s.deps.Agents.List(ctx)
	if err != nil {
		return nil, acpRegistryOpError(err, nil)
	}
	return agents, nil
}

func (s *acpRegistryService) loadRecords() ([]acpRegistryRecord, *Error) {
	records, err := s.store.load()
	if err != nil {
		return nil, acpRegistryOpError(err, nil)
	}
	return records, nil
}

// installedList mirrors Bun listInstalled: records that are not
// removed and still match a saved custom agent by id + command.
func (s *acpRegistryService) installedList(ctx context.Context) ([]acpRegistryRecord, []ACPRegistryAgent, []acpRegistryRecord, *Error) {
	agents, apiErr := s.listAgents(ctx)
	if apiErr != nil {
		return nil, nil, nil, apiErr
	}
	records, apiErr := s.loadRecords()
	if apiErr != nil {
		return nil, nil, nil, apiErr
	}
	installed := []acpRegistryRecord{}
	bindings := []acpRegistryRecord{}
	matchesAgent := func(rec acpRegistryRecord) bool {
		for _, agent := range agents {
			if agent.ID == rec.CustomAgentID && agent.Command == rec.Command {
				return true
			}
		}
		return false
	}
	for _, rec := range records {
		if matchesAgent(rec) {
			bindings = append(bindings, rec)
			if !rec.Removed {
				installed = append(installed, rec)
			}
		}
	}
	return installed, agents, bindings, nil
}

func (s *acpRegistryService) search(ctx context.Context, query string) ([]map[string]any, *Error) {
	installed, _, bindings, apiErr := s.installedList(ctx)
	if apiErr != nil {
		return nil, apiErr
	}
	entries, err := s.deps.Catalog.Catalog(ctx)
	if err != nil {
		return nil, acpRegistryOpError(err, nil)
	}
	entries = acp.FilterRegistryAgents(entries, query)
	out := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		var installedVersion any
		var customAgentID any
		for _, rec := range installed {
			if rec.RegistryID == entry.ID {
				installedVersion = rec.Version
				customAgentID = rec.CustomAgentID
				break
			}
		}
		if customAgentID == nil {
			for _, rec := range bindings {
				if rec.RegistryID == entry.ID {
					customAgentID = rec.CustomAgentID
					break
				}
			}
		}
		var website, license any
		if entry.Website != "" {
			website = entry.Website
		}
		if entry.License != "" {
			license = entry.License
		}
		out = append(out, map[string]any{
			"id":               entry.ID,
			"name":             entry.Name,
			"version":          entry.Version,
			"description":      entry.Description,
			"website":          website,
			"license":          license,
			"distributions":    acp.DistributionsFor(entry, s.target),
			"installedVersion": installedVersion,
			"customAgentId":    customAgentID,
		})
	}
	return out, nil
}

func (s *acpRegistryService) installed(ctx context.Context) ([]map[string]any, *Error) {
	installed, _, _, apiErr := s.installedList(ctx)
	if apiErr != nil {
		return nil, apiErr
	}
	out := make([]map[string]any, 0, len(installed))
	for _, rec := range installed {
		out = append(out, map[string]any{
			"registryId":    rec.RegistryID,
			"customAgentId": rec.CustomAgentID,
			"version":       rec.Version,
			"distribution":  rec.Distribution,
		})
	}
	return out, nil
}

func (s *acpRegistryService) statusSnapshot() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	states := make([]acpRegistryOperationState, 0, len(s.status))
	for _, state := range s.status {
		states = append(states, state)
	}
	sort.Slice(states, func(i, j int) bool { return states[i].RegistryID < states[j].RegistryID })
	out := make([]map[string]any, 0, len(states))
	for _, state := range states {
		var message any
		if state.Message != nil {
			message = *state.Message
		}
		out = append(out, map[string]any{
			"registryId": state.RegistryID,
			"state":      state.State,
			"message":    message,
		})
	}
	return out
}

func (s *acpRegistryService) cancel(registryID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.active[registryID]; ok && !op.committing {
		op.cancel()
	}
}

// --- install ------------------------------------------------------------------

type acpRegistryInstallInput struct {
	RegistryID      string
	CustomAgentID   string
	Name            string
	HasName         bool
	Distribution    string
	HasDistribution bool
}

var acpRegistryAgentProviders = map[string]bool{
	"codex": true, "claude": true, "grok": true, "opencode": true,
	"antigravity": true, "cursor": true, "cline": true, "pi": true,
	"muse": true, "inception": true, "deepseek": true, "openrouter": true,
	"hermes": true, "acp": true, "kimi": true, "devin": true,
	"copilot": true, "mistral": true,
}

var acpReservedCustomAgentIDs = map[string]bool{
	"codex": true, "claude": true, "grok": true, "opencode": true,
	"antigravity": true, "acp": true, "custom": true,
}

var acpCustomAgentIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// acpIsCustomAgentID mirrors isCustomAgentId (pattern + reserved set).
func acpIsCustomAgentID(id string) bool {
	return acpCustomAgentIDPattern.MatchString(id) && !acpReservedCustomAgentIDs[id]
}

// acpIsNewCustomAgentID mirrors isNewCustomAgentId (also not a
// built-in provider id).
func acpIsNewCustomAgentID(id string) bool {
	return acpIsCustomAgentID(id) && !acpRegistryAgentProviders[id]
}

func (s *acpRegistryService) install(ctx context.Context, input acpRegistryInstallInput) (map[string]any, *Error) {
	s.mu.Lock()
	if _, busy := s.active[input.RegistryID]; busy || s.removing[input.RegistryID] {
		s.mu.Unlock()
		return nil, acpRegistryErr(acpRegistryBusyText)
	}
	opCtx, cancel := context.WithCancel(ctx)
	op := &acpRegistryOperation{cancel: cancel, done: make(chan struct{})}
	s.active[input.RegistryID] = op
	s.status[input.RegistryID] = acpRegistryOperationState{RegistryID: input.RegistryID, State: "installing"}
	s.mu.Unlock()

	result, apiErr := s.installInner(opCtx, op, input)

	s.mu.Lock()
	if apiErr == nil {
		delete(s.status, input.RegistryID)
	} else if opCtx.Err() != nil {
		delete(s.status, input.RegistryID)
	} else {
		message := apiErr.Message
		s.status[input.RegistryID] = acpRegistryOperationState{RegistryID: input.RegistryID, State: "failed", Message: &message}
	}
	delete(s.active, input.RegistryID)
	s.mu.Unlock()
	close(op.done)
	cancel()
	return result, apiErr
}

func (s *acpRegistryService) installInner(ctx context.Context, op *acpRegistryOperation, input acpRegistryInstallInput) (map[string]any, *Error) {
	entries, err := s.deps.Catalog.Catalog(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, acpRegistryErr(acpRegistryCancelledText)
		}
		return nil, acpRegistryOpError(err, nil)
	}
	var entry *acp.RegistryAgent
	for i := range entries {
		if entries[i].ID == input.RegistryID {
			entry = &entries[i]
			break
		}
	}
	if entry == nil {
		return nil, acpRegistryErr(acpRegistryMissingText)
	}
	available := acp.DistributionsFor(*entry, s.target)
	distribution := input.Distribution
	if !input.HasDistribution && len(available) > 0 {
		distribution = available[0]
	}
	if distribution == "" || !containsString(available, distribution) {
		return nil, acpRegistryErr(acpRegistryMissingText)
	}
	agents, apiErr := s.listAgents(ctx)
	if apiErr != nil {
		return nil, apiErr
	}
	var old *ACPRegistryAgent
	for i := range agents {
		if agents[i].ID == input.CustomAgentID {
			old = &agents[i]
			break
		}
	}
	if old == nil && !acpIsNewCustomAgentID(input.CustomAgentID) {
		return nil, acpRegistryErr(acpCustomAgentIDInvalidText)
	}
	records, apiErr := s.loadRecords()
	if apiErr != nil {
		return nil, apiErr
	}
	if old != nil {
		bound := false
		for _, rec := range records {
			if rec.RegistryID == entry.ID && rec.CustomAgentID == old.ID && rec.Command == old.Command {
				bound = true
				break
			}
		}
		if !bound {
			return nil, acpRegistryErr(acpRegistryBindingChangedText)
		}
	}
	generation := newACPRegistryGeneration()
	if generation == "" {
		return nil, acpRegistryErr(acpRegistryInstallFailedText)
	}
	folder := filepath.Join(s.store.root, "versions", generation)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, acpRegistryOpError(err, nil)
	}
	activated := false
	defer func() {
		if activated {
			return
		}
		current, err := s.deps.Agents.List(ctx)
		if err != nil {
			return
		}
		for _, agent := range current {
			if strings.HasPrefix(agent.Command, folder+"/") || strings.HasPrefix(agent.Command, folder+"\\") {
				return
			}
		}
		_ = os.RemoveAll(folder)
	}()

	prepared, err := s.deps.Installer.Prepare(ctx, *entry, distribution, folder)
	if err != nil {
		if ctx.Err() != nil {
			return nil, acpRegistryErr(acpRegistryCancelledText)
		}
		return nil, acpRegistryOpError(err, acpRegistrySecrets(*entry))
	}
	name := ""
	if old != nil {
		name = old.Name
	} else if input.HasName {
		name = input.Name
	} else {
		name = strings.TrimSpace(entry.Name)
		if name == "" {
			name = entry.ID
		}
		if runes := []rune(name); len(runes) > 80 {
			name = string(runes[:80])
		}
	}
	envInputs := make([]ACPRegistryEnvInput, 0, len(prepared.Env))
	envNames := make([]string, 0, len(prepared.Env))
	for envName := range prepared.Env {
		envNames = append(envNames, envName)
	}
	sort.Strings(envNames)
	for _, envName := range envNames {
		value := prepared.Env[envName]
		envInputs = append(envInputs, ACPRegistryEnvInput{Name: envName, Value: &value})
	}
	var usagePrompt *string
	if old != nil {
		usagePrompt = old.UsagePrompt
	}
	saveInput := ACPRegistrySaveInput{
		ID:          input.CustomAgentID,
		Name:        name,
		Command:     prepared.Command,
		Args:        prepared.Args,
		Env:         envInputs,
		UsagePrompt: usagePrompt,
	}
	record := acpRegistryRecord{
		RegistryID:    entry.ID,
		CustomAgentID: input.CustomAgentID,
		Version:       entry.Version,
		Distribution:  distribution,
		Generation:    generation,
		Command:       prepared.Command,
	}

	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	if ctx.Err() != nil {
		return nil, acpRegistryErr(acpRegistryCancelledText)
	}
	s.mu.Lock()
	op.committing = true
	s.mu.Unlock()
	commitCtx := context.WithoutCancel(ctx)
	if err := s.store.write(append(records, record)); err != nil {
		return nil, acpRegistryOpError(err, nil)
	}
	savedAgents, restart, err := s.deps.Agents.SaveIfUnchanged(commitCtx, saveInput, old)
	if err != nil {
		s.rollbackInstall(commitCtx, record, old, prepared.Command)
		return nil, acpRegistryOpError(err, acpRegistrySecrets(*entry))
	}
	activated = true
	return map[string]any{
		"agents":  acpRegistryAgentsWire(savedAgents),
		"restart": restart,
	}, nil
}

// rollbackInstall mirrors AcpRegistry.rollback: restore the previous
// agent (or remove the new one) when the save partially landed, then
// drop the generation record. Secondary failures are swallowed — the
// original save error is the answer.
func (s *acpRegistryService) rollbackInstall(ctx context.Context, record acpRegistryRecord, old *ACPRegistryAgent, preparedCommand string) {
	if current, err := s.deps.Agents.List(ctx); err == nil {
		for _, agent := range current {
			if agent.ID != record.CustomAgentID || agent.Command != preparedCommand {
				continue
			}
			currentCopy := agent
			if old != nil {
				envInputs := make([]ACPRegistryEnvInput, 0, len(old.EnvNames))
				for _, envName := range old.EnvNames {
					envInputs = append(envInputs, ACPRegistryEnvInput{Name: envName, Value: nil})
				}
				_, _, _ = s.deps.Agents.SaveIfUnchanged(ctx, ACPRegistrySaveInput{
					ID:          old.ID,
					Name:        old.Name,
					Command:     old.Command,
					Args:        old.Args,
					Env:         envInputs,
					UsagePrompt: old.UsagePrompt,
				}, &currentCopy)
			} else {
				_, _, _ = s.deps.Agents.Remove(ctx, record.CustomAgentID)
			}
			break
		}
	}
	if records, err := s.store.load(); err == nil {
		kept := make([]acpRegistryRecord, 0, len(records))
		for _, rec := range records {
			if rec.Generation != record.Generation {
				kept = append(kept, rec)
			}
		}
		_ = s.store.write(kept)
	}
}

// acpRegistryAgentsWire renders the install result agent list:
// {id,name,command,args,envNames,resolvedCommand} per agent.
func acpRegistryAgentsWire(agents []ACPRegistryAgent) []map[string]any {
	out := make([]map[string]any, 0, len(agents))
	for _, agent := range agents {
		args := agent.Args
		if args == nil {
			args = []string{}
		}
		envNames := agent.EnvNames
		if envNames == nil {
			envNames = []string{}
		}
		var resolved any
		if agent.ResolvedCommand != nil {
			resolved = *agent.ResolvedCommand
		}
		out = append(out, map[string]any{
			"id":              agent.ID,
			"name":            agent.Name,
			"command":         agent.Command,
			"args":            args,
			"envNames":        envNames,
			"resolvedCommand": resolved,
		})
	}
	return out
}

// --- uninstall ----------------------------------------------------------------

func (s *acpRegistryService) uninstall(ctx context.Context, registryID string) *Error {
	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	s.mu.Lock()
	if _, busy := s.active[registryID]; busy {
		s.mu.Unlock()
		return acpRegistryErr(acpRegistryRemoveBusyText)
	}
	s.removing[registryID] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.removing, registryID)
		s.mu.Unlock()
	}()

	records, apiErr := s.loadRecords()
	if apiErr != nil {
		return apiErr
	}
	removed := []acpRegistryRecord{}
	ids := []string{}
	for _, rec := range records {
		if rec.RegistryID == registryID {
			removed = append(removed, rec)
			ids = append(ids, rec.CustomAgentID)
		}
	}
	remove := func(ctx context.Context) error {
		for _, rec := range removed {
			if err := s.store.removeGeneration(rec.Generation); err != nil {
				return err
			}
		}
		updated := make([]acpRegistryRecord, 0, len(records))
		for _, rec := range records {
			if rec.RegistryID == registryID {
				rec.Removed = true
			}
			updated = append(updated, rec)
		}
		return s.store.write(updated)
	}
	var err error
	if s.deps.WithRuntimeRemoval != nil {
		err = s.deps.WithRuntimeRemoval(ctx, ids, remove)
	} else {
		err = remove(ctx)
	}
	if err != nil {
		return acpRegistryOpError(err, nil)
	}
	return nil
}

// --- handlers -----------------------------------------------------------------

var acpRegistryIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

func (s *acpRegistryService) searchHandler(ctx context.Context, req Request) (Result, error) {
	query, apiErr := decodeACPRegistryQuery(req.Body)
	if apiErr != nil {
		return Result{}, apiErr
	}
	body, apiErr := s.search(ctx, query)
	if apiErr != nil {
		return Result{}, apiErr
	}
	return Result{Status: http.StatusOK, Body: body}, nil
}

func (s *acpRegistryService) installedHandler(ctx context.Context, req Request) (Result, error) {
	if apiErr := decodeACPRegistryIgnoredBody(req.Body); apiErr != nil {
		return Result{}, apiErr
	}
	body, apiErr := s.installed(ctx)
	if apiErr != nil {
		return Result{}, apiErr
	}
	return Result{Status: http.StatusOK, Body: body}, nil
}

func (s *acpRegistryService) statusHandler(ctx context.Context, req Request) (Result, error) {
	if apiErr := decodeACPRegistryIgnoredBody(req.Body); apiErr != nil {
		return Result{}, apiErr
	}
	return Result{Status: http.StatusOK, Body: s.statusSnapshot()}, nil
}

func (s *acpRegistryService) installHandler(ctx context.Context, req Request) (Result, error) {
	input, apiErr := decodeACPRegistryInstall(req.Body)
	if apiErr != nil {
		return Result{}, apiErr
	}
	body, apiErr := s.install(ctx, input)
	if apiErr != nil {
		return Result{}, apiErr
	}
	return Result{Status: http.StatusOK, Body: body}, nil
}

func (s *acpRegistryService) cancelHandler(ctx context.Context, req Request) (Result, error) {
	registryID, apiErr := decodeACPRegistryID(req.Body)
	if apiErr != nil {
		return Result{}, apiErr
	}
	s.cancel(registryID)
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

func (s *acpRegistryService) removeHandler(ctx context.Context, req Request) (Result, error) {
	registryID, apiErr := decodeACPRegistryID(req.Body)
	if apiErr != nil {
		return Result{}, apiErr
	}
	if apiErr := s.uninstall(ctx, registryID); apiErr != nil {
		return Result{}, apiErr
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// --- body decoders (acp-registry-boundary.ts) ---------------------------------

// decodeACPRegistryIgnoredBody accepts an absent body or any valid
// JSON value: the Bun installed/status routes read the body and
// ignore it. Malformed JSON is the readJson 400 before the switch.
func decodeACPRegistryIgnoredBody(body json.RawMessage) *Error {
	if len(body) == 0 {
		return nil
	}
	if !json.Valid(body) {
		return errInvalid("request body must be valid JSON")
	}
	return nil
}

func decodeACPRegistryObject(body json.RawMessage) (map[string]json.RawMessage, bool) {
	if len(body) == 0 {
		return nil, false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return nil, false
	}
	return raw, true
}

// decodeACPRegistryQuery mirrors parseRegistryQuery: a string of at
// most 256 units (JS .length).
func decodeACPRegistryQuery(body json.RawMessage) (string, *Error) {
	raw, ok := decodeACPRegistryObject(body)
	if !ok {
		return "", acpRegistryErr(acpRegistryParseQueryText)
	}
	var query string
	if err := json.Unmarshal(raw["query"], &query); err != nil || utf16Len(query) > 256 {
		return "", acpRegistryErr(acpRegistryParseQueryText)
	}
	return query, nil
}

var acpRegistryIDErr = acpRegistryErr(acpRegistryParseIDText)

// decodeACPRegistryID mirrors parseRegistryId.
func decodeACPRegistryID(body json.RawMessage) (string, *Error) {
	raw, ok := decodeACPRegistryObject(body)
	if !ok {
		return "", acpRegistryIDErr
	}
	var id string
	if err := json.Unmarshal(raw["registryId"], &id); err != nil || !acpRegistryIDPattern.MatchString(id) {
		return "", acpRegistryIDErr
	}
	return id, nil
}

// decodeACPRegistryInstall mirrors parseRegistryInstall: object with
// a valid customAgentId, optional non-blank name ≤80, optional
// distribution oneOf, and a registryId passing parseRegistryId.
func decodeACPRegistryInstall(body json.RawMessage) (acpRegistryInstallInput, *Error) {
	raw, ok := decodeACPRegistryObject(body)
	if !ok {
		return acpRegistryInstallInput{}, acpRegistryErr(acpRegistryParseInstallText)
	}
	var input acpRegistryInstallInput
	var customAgentID string
	if err := json.Unmarshal(raw["customAgentId"], &customAgentID); err != nil || !acpIsCustomAgentID(customAgentID) {
		return acpRegistryInstallInput{}, acpRegistryErr(acpRegistryParseInstallText)
	}
	input.CustomAgentID = customAgentID
	if encoded, present := raw["name"]; present {
		var name string
		if err := json.Unmarshal(encoded, &name); err != nil || strings.TrimSpace(name) == "" || utf16Len(name) > 80 {
			return acpRegistryInstallInput{}, acpRegistryErr(acpRegistryParseInstallText)
		}
		input.Name = name
		input.HasName = true
	}
	if encoded, present := raw["distribution"]; present {
		var distribution string
		if err := json.Unmarshal(encoded, &distribution); err != nil ||
			(distribution != acp.RegistryDistributionBinary && distribution != acp.RegistryDistributionNpx && distribution != acp.RegistryDistributionUvx) {
			return acpRegistryInstallInput{}, acpRegistryErr(acpRegistryParseInstallText)
		}
		input.Distribution = distribution
		input.HasDistribution = true
	}
	var registryID string
	if err := json.Unmarshal(raw["registryId"], &registryID); err != nil || !acpRegistryIDPattern.MatchString(registryID) {
		return acpRegistryInstallInput{}, acpRegistryIDErr
	}
	input.RegistryID = registryID
	return input, nil
}
