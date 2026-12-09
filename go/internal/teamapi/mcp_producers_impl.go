// MCP producers (lane mcp_producers): the store-backed
// implementations of the mcp_tail producer seams. The persistent
// store and the Bun semantics live in mcp_producers_store.go; the
// injected seams (launcher/OAuth), constructors and the
// WithMCPProducers attach live in mcp_producers_attach.go.
//
// Visibility is producer-side per the mcp_tail contract: every
// method receives the caller and returns only what that caller
// may see (level none = hidden, use = masked secrets, manage =
// full config). A member mutation of a row it does not manage
// answers ErrMCPProducersNotYours (403), mirroring
// requireOwnMcpServer / requireOwnMcpSignIn.
package teamapi

import (
	"context"
	"fmt"
	"strings"
)

// mcpProducersRoles resolves the agent-access roles for level
// computation (the daemon closes it over AgentAccessStore.Load).
// A nil func means "no custom roles": levels come from everyone
// and ownership only.
type mcpProducersRolesFunc func() []AgentAccessRole

func (f mcpProducersRolesFunc) roles() []AgentAccessRole {
	if f == nil {
		return nil
	}
	return f()
}

// ---------------------------------------------------------------------
// Servers producer (mcp-servers-v1)
// ---------------------------------------------------------------------

// MCPProducersServersProducer is the real MCPTailServersProducer:
// CRUD over the persistent store with Bun validation, masking and
// owner records. Test delegates to the injected launcher seam; a
// nil launcher answers an honest error result, never a fabricated
// tool count.
type MCPProducersServersProducer struct {
	store    *MCPProducersStore
	launcher MCPProducersLauncher
	roles    mcpProducersRolesFunc
}

var _ MCPTailServersProducer = (*MCPProducersServersProducer)(nil)

func (p *MCPProducersServersProducer) ListMCPTailServers(_ context.Context, caller MCPTailCaller) ([]MCPTailServerConfig, error) {
	if p == nil || p.store == nil {
		return nil, errUnsupported(mcpUnsupportedMessage)
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	return mcpProducersVisible(p.store.file, caller, p.roles.roles()), nil
}

// mcpProducersRequireManage is requireOwnMcpServer under the lock.
func (p *MCPProducersServersProducer) requireManageLocked(f mcpProducersFile, caller MCPTailCaller, serverID string) error {
	if mcpProducersAdminCaller(caller) {
		return nil
	}
	if mcpProducersLevel(f, caller, serverID, p.roles.roles()) != mcpTailLevelManage {
		return ErrMCPProducersNotYours
	}
	return nil
}

// mcpProducersRequireVisibleAddressLocked is
// requireVisibleMcpAddress under the lock: a member must not
// address a URL that belongs (only) to a server hidden from them.
func (p *MCPProducersServersProducer) requireVisibleAddressLocked(f mcpProducersFile, caller MCPTailCaller, rawURL string) error {
	if mcpProducersAdminCaller(caller) {
		return nil
	}
	address := mcpProducersAddressKey(rawURL)
	for _, row := range f.Servers {
		if row.Transport == "http" && mcpProducersAddressKey(row.URL) == address &&
			mcpProducersLevel(f, caller, row.ID, p.roles.roles()) == mcpTailLevelNone {
			return ErrMCPProducersNotYours
		}
	}
	return nil
}

func (p *MCPProducersServersProducer) SaveMCPTailServer(_ context.Context, caller MCPTailCaller, config MCPTailServerConfig) ([]MCPTailServerConfig, error) {
	if p == nil || p.store == nil {
		return nil, errUnsupported(mcpUnsupportedMessage)
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	f := p.store.file

	normalized := mcpProducersNormalizeConfig(config)
	// Owner/visibility checks run on the pre-restore row, like
	// route-mcp.ts (requireOwnMcpServer before restore).
	existingIdx := -1
	if normalized.ID != "" {
		existingIdx = mcpProducersIndexOf(f.Servers, normalized.ID)
	}
	if existingIdx >= 0 {
		if err := p.requireManageLocked(f, caller, normalized.ID); err != nil {
			return nil, err
		}
	} else if normalized.ID != "" {
		// No fixed agent-memory ids exist in this host (see the
		// store header): an unknown non-empty id is gone.
		return nil, errInvalid(mcpProducersGoneText)
	}
	if normalized.Transport == "http" {
		if err := p.requireVisibleAddressLocked(f, caller, normalized.URL); err != nil {
			return nil, err
		}
	}
	// restoreMaskedMcpSecrets happens before the store save in
	// Bun; validation sees the restored secrets.
	restored := mcpProducersRestoreMasked(normalized, f.Servers)
	stored := mcpProducersNormalizeConfig(restored)
	if text := mcpProducersConfigError(stored); text != "" {
		return nil, errInvalid(text)
	}
	if existingIdx < 0 && len(f.Servers) >= mcpProducersServersLimit {
		return nil, errInvalid(mcpProducersLimitText)
	}
	for i, row := range f.Servers {
		if i != existingIdx && row.Name == stored.Name {
			return nil, errInvalid(fmt.Sprintf("An MCP server named %s already exists.", stored.Name))
		}
	}

	next := p.store.cloneLocked()
	if existingIdx >= 0 {
		stored.ID = next.Servers[existingIdx].ID
		next.Servers[existingIdx] = stored
	} else {
		stored.ID = "mcp-" + newUUID()
		next.Servers = append(next.Servers, stored)
		if caller.MemberID != "" {
			next.Owners[stored.ID] = caller.MemberID
		}
	}
	if err := p.store.commitLocked(next); err != nil {
		return nil, err
	}
	return mcpProducersVisible(p.store.file, caller, p.roles.roles()), nil
}

func (p *MCPProducersServersProducer) RemoveMCPTailServer(_ context.Context, caller MCPTailCaller, serverID string) ([]MCPTailServerConfig, error) {
	if p == nil || p.store == nil {
		return nil, errUnsupported(mcpUnsupportedMessage)
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	f := p.store.file
	if err := p.requireManageLocked(f, caller, serverID); err != nil {
		return nil, err
	}
	idx := mcpProducersIndexOf(f.Servers, serverID)
	if idx < 0 {
		// Idempotent like the Bun SQL DELETE.
		return mcpProducersVisible(f, caller, p.roles.roles()), nil
	}
	removed := f.Servers[idx]
	next := p.store.cloneLocked()
	next.Servers = append(next.Servers[:idx], next.Servers[idx+1:]...)
	delete(next.Owners, serverID)
	delete(next.Access, serverID)
	key := mcpProducersSignInKey(removed.URL)
	delete(next.SignIns, key)
	delete(next.SignInApps, key)
	if err := p.store.commitLocked(next); err != nil {
		return nil, err
	}
	return mcpProducersVisible(p.store.file, caller, p.roles.roles()), nil
}

func (p *MCPProducersServersProducer) SetMCPTailServerEnabled(_ context.Context, caller MCPTailCaller, serverID string, enabled bool) ([]MCPTailServerConfig, error) {
	if p == nil || p.store == nil {
		return nil, errUnsupported(mcpUnsupportedMessage)
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	f := p.store.file
	if err := p.requireManageLocked(f, caller, serverID); err != nil {
		return nil, err
	}
	idx := mcpProducersIndexOf(f.Servers, serverID)
	if idx < 0 {
		return nil, errInvalid(mcpProducersGoneText)
	}
	next := p.store.cloneLocked()
	next.Servers[idx].Enabled = enabled
	if err := p.store.commitLocked(next); err != nil {
		return nil, err
	}
	return mcpProducersVisible(p.store.file, caller, p.roles.roles()), nil
}

func (p *MCPProducersServersProducer) TestMCPTailServer(ctx context.Context, caller MCPTailCaller, config MCPTailServerConfig) (MCPTailTestResult, error) {
	if p == nil || p.store == nil {
		return MCPTailTestResult{}, errUnsupported(mcpUnsupportedMessage)
	}
	p.store.mu.Lock()
	f := p.store.file
	roles := p.roles.roles()
	var stored *MCPTailServerConfig
	if config.ID != "" {
		if idx := mcpProducersIndexOf(f.Servers, config.ID); idx >= 0 {
			row := mcpProducersCloneConfig(f.Servers[idx])
			stored = &row
		}
	}
	if !mcpProducersAdminCaller(caller) && stored != nil &&
		mcpProducersLevel(f, caller, stored.ID, roles) == mcpTailLevelNone {
		p.store.mu.Unlock()
		return MCPTailTestResult{}, ErrMCPProducersNotYours
	}
	if config.Transport == "http" {
		if err := p.requireVisibleAddressLocked(f, caller, config.URL); err != nil {
			p.store.mu.Unlock()
			return MCPTailTestResult{}, err
		}
	}
	effective := config
	if stored != nil && !mcpProducersAdminCaller(caller) &&
		mcpProducersLevel(f, caller, stored.ID, roles) != mcpTailLevelManage {
		// mcpTestConfig: a non-manage member probes the stored
		// config (its real secrets stay host-side).
		effective = *stored
	} else {
		effective = mcpProducersNormalizeConfig(mcpProducersRestoreMasked(config, f.Servers))
	}
	p.store.mu.Unlock()

	if p.launcher == nil {
		text := mcpProducersNoTestText
		return MCPTailTestResult{ToolCount: 0, Error: &text}, nil
	}
	if err := ctx.Err(); err != nil {
		return MCPTailTestResult{}, err
	}
	return p.launcher.TestMCPProducersServer(ctx, effective)
}

// ---------------------------------------------------------------------
// Access producer (mcp-access-v1)
// ---------------------------------------------------------------------

// MCPProducersAccessProducer is the real MCPTailAccessProducer:
// revision-checked sets over the store's access map, pruned to
// the servers that still exist.
type MCPProducersAccessProducer struct {
	store *MCPProducersStore
	roles mcpProducersRolesFunc
}

var _ MCPTailAccessProducer = (*MCPProducersAccessProducer)(nil)

// snapshotLocked is mcpAccessSnapshot over the given candidate
// ids (the route layer passes the caller's visible ids). Caller
// holds s.mu.
func (p *MCPProducersAccessProducer) snapshotLocked(f mcpProducersFile, caller MCPTailCaller, serverIDs []string) MCPTailAccessSnapshot {
	roles := p.roles.roles()
	snapshot := MCPTailAccessSnapshot{
		Revision: f.AccessRevision,
		Mine:     map[string]string{},
		Servers:  map[string]MCPTailServerAccess{},
	}
	admin := mcpProducersAdminCaller(caller)
	for _, id := range serverIDs {
		entry, ok := f.Access[id]
		if !ok {
			entry = mcpProducersDefaultAccess()
		}
		if level := mcpProducersLevel(f, caller, id, roles); level != mcpTailLevelNone {
			snapshot.Mine[id] = level
		}
		if admin {
			// Bun: only non-member snapshots carry the servers
			// map; a member caller gets mine only.
			snapshot.Servers[id] = mcpProducersCloneAccess(entry)
		}
	}
	return snapshot
}

func (p *MCPProducersAccessProducer) MCPTailAccessSnapshot(_ context.Context, caller MCPTailCaller, serverIDs []string) (MCPTailAccessSnapshot, error) {
	if p == nil || p.store == nil {
		return MCPTailAccessSnapshot{}, errUnsupported(mcpUnsupportedMessage)
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	return p.snapshotLocked(p.store.file, caller, serverIDs), nil
}

func (p *MCPProducersAccessProducer) SetMCPTailAccess(_ context.Context, caller MCPTailCaller, change MCPTailSetAccess) (MCPTailAccessSnapshot, error) {
	if p == nil || p.store == nil {
		return MCPTailAccessSnapshot{}, errUnsupported(mcpUnsupportedMessage)
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	f := p.store.file
	if change.Revision != f.AccessRevision {
		return MCPTailAccessSnapshot{}, ErrMCPTailAccessStale
	}
	clean, ok := mcpProducersSanitizeAccess(change.Access)
	if !ok {
		return MCPTailAccessSnapshot{}, errInvalid(mcpTailAccessChangeInvalidText)
	}
	next := p.store.cloneLocked()
	// Prune to existing servers, then apply the change (Bun
	// McpAccessStore.set over the existing id set).
	existing := make(map[string]bool, len(next.Servers))
	for _, row := range next.Servers {
		existing[row.ID] = true
	}
	for id := range next.Access {
		if !existing[id] {
			delete(next.Access, id)
		}
	}
	next.Access[change.MCPServerID] = clean
	next.AccessRevision++
	if err := p.store.commitLocked(next); err != nil {
		return MCPTailAccessSnapshot{}, err
	}
	visible := mcpProducersVisible(p.store.file, caller, p.roles.roles())
	ids := make([]string, 0, len(visible))
	for _, cfg := range visible {
		ids = append(ids, cfg.ID)
	}
	return p.snapshotLocked(p.store.file, caller, ids), nil
}

// ---------------------------------------------------------------------
// Sign-ins producer (mcp-sign-in-v1 + mcp-sign-in-app-v1)
// ---------------------------------------------------------------------

// MCPProducersSignInsProducer is the real
// MCPTailSignInsProducer: persisted sign-in flags and sign-in
// apps over the store, per-caller visibility, and the browser
// OAuth flow delegated to the injected OAuth seam (tokens never
// touch this store; the seam owns them, like Bun's McpOAuthStore
// records behind McpHostSignIns).
type MCPProducersSignInsProducer struct {
	store *MCPProducersStore
	oauth MCPProducersOAuth
	roles mcpProducersRolesFunc
}

var _ MCPTailSignInsProducer = (*MCPProducersSignInsProducer)(nil)

// ownAddressLocked is requireOwnMcpAddress: for a member, every
// http row at the same sign-in key must be manage-level.
func (p *MCPProducersSignInsProducer) ownAddressLocked(f mcpProducersFile, caller MCPTailCaller, rawURL string) error {
	if mcpProducersAdminCaller(caller) {
		return nil
	}
	key := mcpProducersSignInKey(rawURL)
	for _, row := range f.Servers {
		if row.Transport == "http" && mcpProducersSignInKey(row.URL) == key &&
			mcpProducersLevel(f, caller, row.ID, p.roles.roles()) != mcpTailLevelManage {
			return ErrMCPProducersNotYours
		}
	}
	return nil
}

// visibleAddressLocked is requireVisibleMcpAddress.
func (p *MCPProducersSignInsProducer) visibleAddressLocked(f mcpProducersFile, caller MCPTailCaller, rawURL string) error {
	if mcpProducersAdminCaller(caller) {
		return nil
	}
	address := mcpProducersAddressKey(rawURL)
	for _, row := range f.Servers {
		if row.Transport == "http" && mcpProducersAddressKey(row.URL) == address &&
			mcpProducersLevel(f, caller, row.ID, p.roles.roles()) == mcpTailLevelNone {
			return ErrMCPProducersNotYours
		}
	}
	return nil
}

// ownSignInLocked is requireOwnMcpSignIn: manage on the row plus
// own-address for http rows.
func (p *MCPProducersSignInsProducer) ownSignInLocked(f mcpProducersFile, caller MCPTailCaller, serverID string) error {
	if mcpProducersAdminCaller(caller) {
		return nil
	}
	if mcpProducersLevel(f, caller, serverID, p.roles.roles()) != mcpTailLevelManage {
		return ErrMCPProducersNotYours
	}
	idx := mcpProducersIndexOf(f.Servers, serverID)
	if idx >= 0 && f.Servers[idx].Transport == "http" {
		return p.ownAddressLocked(f, caller, f.Servers[idx].URL)
	}
	return nil
}

func (p *MCPProducersSignInsProducer) StartMCPTailSignIn(ctx context.Context, caller MCPTailCaller, config MCPTailServerConfig) error {
	if p == nil || p.store == nil {
		return errUnsupported(mcpUnsupportedMessage)
	}
	if p.oauth == nil {
		return errUnsupported(mcpProducersNoSignInText)
	}
	p.store.mu.Lock()
	err := p.ownAddressLocked(p.store.file, caller, config.URL)
	p.store.mu.Unlock()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.oauth.StartMCPProducersSignIn(ctx, config)
}

func (p *MCPProducersSignInsProducer) MCPTailSignInStatus(ctx context.Context, caller MCPTailCaller, url string) (MCPTailSignInStatus, error) {
	if p == nil || p.store == nil {
		return MCPTailSignInStatus{}, errUnsupported(mcpUnsupportedMessage)
	}
	p.store.mu.Lock()
	err := p.visibleAddressLocked(p.store.file, caller, url)
	p.store.mu.Unlock()
	if err != nil {
		return MCPTailSignInStatus{}, err
	}
	if p.oauth == nil {
		text := mcpProducersNoSignInText
		return MCPTailSignInStatus{Result: &MCPTailTestResult{ToolCount: 0, Error: &text}}, nil
	}
	if err := ctx.Err(); err != nil {
		return MCPTailSignInStatus{}, err
	}
	status, err := p.oauth.MCPProducersSignInStatus(ctx, url)
	if err != nil {
		return MCPTailSignInStatus{}, err
	}
	if status.Result != nil && status.Result.Error == nil {
		// A completed flow is a sign-in: persist the flag (the
		// tokens themselves stay with the OAuth seam).
		p.store.mu.Lock()
		next := p.store.cloneLocked()
		key := mcpProducersSignInKey(url)
		if !next.SignIns[key] {
			next.SignIns[key] = true
			if err := p.store.commitLocked(next); err != nil {
				p.store.mu.Unlock()
				return MCPTailSignInStatus{}, err
			}
		}
		p.store.mu.Unlock()
	}
	return status, nil
}

func (p *MCPProducersSignInsProducer) CancelMCPTailSignIn(ctx context.Context, caller MCPTailCaller, url string) error {
	if p == nil || p.store == nil {
		return errUnsupported(mcpUnsupportedMessage)
	}
	p.store.mu.Lock()
	err := p.ownAddressLocked(p.store.file, caller, url)
	p.store.mu.Unlock()
	if err != nil {
		return err
	}
	if p.oauth == nil {
		return errUnsupported(mcpProducersNoSignInText)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.oauth.CancelMCPProducersSignIn(ctx, url)
}

func (p *MCPProducersSignInsProducer) ListMCPTailSignIns(ctx context.Context, caller MCPTailCaller) ([]MCPTailSignInState, error) {
	if p == nil || p.store == nil {
		return nil, errUnsupported(mcpUnsupportedMessage)
	}
	p.store.mu.Lock()
	f := p.store.cloneLocked()
	roles := p.roles.roles()
	p.store.mu.Unlock()

	out := make([]MCPTailSignInState, 0)
	for _, row := range f.Servers {
		if row.Transport != "http" {
			continue
		}
		if !mcpProducersAdminCaller(caller) {
			if mcpProducersLevel(f, caller, row.ID, roles) == mcpTailLevelNone {
				continue
			}
			// seesMcpAddress: another row at this address must
			// not be hidden from the caller.
			hidden := false
			for _, other := range f.Servers {
				if other.Transport == "http" && mcpProducersAddressKey(other.URL) == mcpProducersAddressKey(row.URL) &&
					mcpProducersLevel(f, caller, other.ID, roles) == mcpTailLevelNone {
					hidden = true
					break
				}
			}
			if hidden {
				continue
			}
		}
		signedIn := f.SignIns[mcpProducersSignInKey(row.URL)]
		if p.oauth != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			remote, err := p.oauth.MCPProducersSignedIn(ctx, row)
			if err != nil {
				return nil, err
			}
			signedIn = signedIn || remote
		}
		out = append(out, MCPTailSignInState{MCPServerID: row.ID, SignedIn: signedIn})
	}
	return out, nil
}

func (p *MCPProducersSignInsProducer) SignOutMCPTailServer(ctx context.Context, caller MCPTailCaller, serverID string) ([]MCPTailSignInState, error) {
	if p == nil || p.store == nil {
		return nil, errUnsupported(mcpUnsupportedMessage)
	}
	p.store.mu.Lock()
	f := p.store.file
	if err := p.ownSignInLocked(f, caller, serverID); err != nil {
		p.store.mu.Unlock()
		return nil, err
	}
	var row *MCPTailServerConfig
	if idx := mcpProducersIndexOf(f.Servers, serverID); idx >= 0 && f.Servers[idx].Transport == "http" {
		rowCopy := mcpProducersCloneConfig(f.Servers[idx])
		row = &rowCopy
	}
	p.store.mu.Unlock()

	if row != nil {
		if p.oauth != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := p.oauth.SignOutMCPProducersServer(ctx, *row); err != nil {
				return nil, err
			}
		}
		p.store.mu.Lock()
		next := p.store.cloneLocked()
		delete(next.SignIns, mcpProducersSignInKey(row.URL))
		if err := p.store.commitLocked(next); err != nil {
			p.store.mu.Unlock()
			return nil, err
		}
		p.store.mu.Unlock()
	}
	return p.ListMCPTailSignIns(ctx, caller)
}

// appStateLocked projects the sign-in-app state for one stored
// row (Bun signInApp: http rows only; the redirect URL comes from
// the OAuth authority when present). Caller holds s.mu or works
// on a snapshot; the OAuth redirect lookup is pure (no IO) by
// contract of the seam.
func (p *MCPProducersSignInsProducer) appStateLocked(f mcpProducersFile, row *MCPTailServerConfig) MCPTailSignInAppState {
	var redirect *string
	if p.oauth != nil && row != nil {
		redirect = p.oauth.MCPProducersSignInRedirectURL(*row)
	}
	if row == nil {
		return MCPTailSignInAppState{RedirectURL: redirect}
	}
	record, ok := f.SignInApps[mcpProducersSignInKey(row.URL)]
	if !ok {
		return MCPTailSignInAppState{RedirectURL: redirect}
	}
	return MCPTailSignInAppState{
		RedirectURL: redirect,
		App: &MCPTailSignInApp{
			ClientID:    record.ClientID,
			SecretSaved: record.SecretSealed != "",
			Scope:       record.Scope,
		},
	}
}

func (p *MCPProducersSignInsProducer) httpRowLocked(f mcpProducersFile, serverID string) *MCPTailServerConfig {
	idx := mcpProducersIndexOf(f.Servers, serverID)
	if idx < 0 || f.Servers[idx].Transport != "http" {
		return nil
	}
	row := mcpProducersCloneConfig(f.Servers[idx])
	return &row
}

func (p *MCPProducersSignInsProducer) MCPTailSignInApp(_ context.Context, caller MCPTailCaller, serverID string) (MCPTailSignInAppState, error) {
	if p == nil || p.store == nil {
		return MCPTailSignInAppState{}, errUnsupported(mcpUnsupportedMessage)
	}
	_ = caller // Bun's get carries no own-check (no secret reads back)
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	return p.appStateLocked(p.store.file, p.httpRowLocked(p.store.file, serverID)), nil
}

func (p *MCPProducersSignInsProducer) SaveMCPTailSignInApp(ctx context.Context, caller MCPTailCaller, in MCPTailSaveSignInApp) (MCPTailSignInAppState, error) {
	if p == nil || p.store == nil {
		return MCPTailSignInAppState{}, errUnsupported(mcpUnsupportedMessage)
	}
	if err := ctx.Err(); err != nil {
		return MCPTailSignInAppState{}, err
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	f := p.store.file
	if err := p.ownSignInLocked(f, caller, in.MCPServerID); err != nil {
		return MCPTailSignInAppState{}, err
	}
	row := p.httpRowLocked(f, in.MCPServerID)
	if row == nil {
		return MCPTailSignInAppState{}, errInvalid(mcpProducersAppNoServerText)
	}
	if p.oauth == nil {
		return MCPTailSignInAppState{}, errUnsupported(mcpProducersUnavailableText)
	}
	clientID := strings.TrimSpace(in.ClientID)
	if clientID == "" {
		return MCPTailSignInAppState{}, errInvalid(mcpProducersAppClientIDText)
	}
	key := mcpProducersSignInKey(row.URL)
	record := f.SignInApps[key] // zero value when absent
	record.ClientID = clientID
	record.Scope = strings.TrimSpace(in.Scope)
	if in.ClientSecret != nil {
		if *in.ClientSecret == "" {
			record.SecretSealed = ""
		} else {
			if p.store.cipher == nil {
				return MCPTailSignInAppState{}, errUnsupported(mcpProducersNoSecretText)
			}
			sealed, err := p.store.cipher.Seal(*in.ClientSecret)
			if err != nil {
				return MCPTailSignInAppState{}, fmt.Errorf("mcp_producers: seal sign-in app secret: %w", err)
			}
			record.SecretSealed = sealed
		}
	}
	next := p.store.cloneLocked()
	next.SignInApps[key] = record
	if err := p.store.commitLocked(next); err != nil {
		return MCPTailSignInAppState{}, err
	}
	return p.appStateLocked(p.store.file, row), nil
}

func (p *MCPProducersSignInsProducer) RemoveMCPTailSignInApp(_ context.Context, caller MCPTailCaller, serverID string) (MCPTailSignInAppState, error) {
	if p == nil || p.store == nil {
		return MCPTailSignInAppState{}, errUnsupported(mcpUnsupportedMessage)
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	f := p.store.file
	if err := p.ownSignInLocked(f, caller, serverID); err != nil {
		return MCPTailSignInAppState{}, err
	}
	row := p.httpRowLocked(f, serverID)
	if row == nil {
		return MCPTailSignInAppState{}, errInvalid(mcpProducersAppNoServerText)
	}
	if p.oauth == nil {
		return MCPTailSignInAppState{}, errUnsupported(mcpProducersUnavailableText)
	}
	next := p.store.cloneLocked()
	delete(next.SignInApps, mcpProducersSignInKey(row.URL))
	if err := p.store.commitLocked(next); err != nil {
		return MCPTailSignInAppState{}, err
	}
	return p.appStateLocked(p.store.file, row), nil
}
