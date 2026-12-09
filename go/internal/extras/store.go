package extras

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// File names, mirroring the Bun host (packages/server-headless/src/main.ts
// and the backend stores): one JSON file per surface in userData.
const (
	DashboardFileName      = "openbot-dashboard-v1.json"
	LibraryFoldersFileName = "openbot-library-folders-v1.json"
	SidebarLayoutFileName  = "openbot-sidebar-layout-v1.json"
	SidebarPinsFileName    = "openbot-sidebar-pins-v1.json"
	StagedImportsFileName  = "openbot-imports-staged-v1.json"
)

// readVersioned reads a versioned JSON file into target. A missing file
// returns os.ErrNotExist (the caller treats it as empty). A version
// mismatch or a parse error is returned.
func readVersioned(path string, version int, target any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	versionBytes, ok := raw["version"]
	if !ok {
		return errInvalid("versioned store has no version")
	}
	var fileVersion int
	if err := json.Unmarshal(versionBytes, &fileVersion); err != nil {
		return err
	}
	if fileVersion != version {
		return errInvalid("versioned store version mismatch")
	}
	// Decode the body without the "version" key.
	delete(raw, "version")
	body, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, target)
}

// writeVersioned writes target as a versioned JSON file atomically.
func writeVersioned(path string, version int, target any) error {
	body, err := json.Marshal(target)
	if err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return err
	}
	raw["version"] = json.RawMessage(strconv.Itoa(version))
	return store.WriteJSONAtomic(path, raw, 0o644)
}

// ---------------------------------------------------------------------------
// Dashboard store
// ---------------------------------------------------------------------------

// DashboardStore is the persisted dashboard snapshot.
type DashboardStore struct {
	path     string
	snapshot DashboardSnapshot
}

// LoadDashboard loads the dashboard store. A missing file yields the
// empty snapshot with a nil error; a corrupt file yields the empty
// snapshot and the error (the caller warns and serves empty, exactly
// like the Bun host).
func LoadDashboard(userData string) (*DashboardStore, error) {
	path := filepath.Join(userData, DashboardFileName)
	s := &DashboardStore{path: path, snapshot: EmptyDashboard}
	var snapshot DashboardSnapshot
	if err := readVersioned(path, 1, &snapshot); err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return s, err
	}
	if err := DecodeDashboardSnapshot(snapshot); err != nil {
		return s, err
	}
	s.snapshot = snapshot
	return s, nil
}

// Snapshot returns a copy of the current snapshot.
func (s *DashboardStore) Snapshot() DashboardSnapshot {
	cards := make([]DashboardCard, len(s.snapshot.Cards))
	copy(cards, s.snapshot.Cards)
	return DashboardSnapshot{Revision: s.snapshot.Revision, Cards: cards}
}

// Mutate applies a change and persists the result. A no-op change does
// not write.
func (s *DashboardStore) Mutate(change DashboardChange, now string) (DashboardSnapshot, error) {
	next, err := ApplyDashboardChange(s.snapshot, change, now)
	if err != nil {
		return DashboardSnapshot{}, err
	}
	if next.Revision == s.snapshot.Revision {
		return s.Snapshot(), nil
	}
	if err := writeVersioned(s.path, 1, SnapshotView(next)); err != nil {
		return DashboardSnapshot{}, err
	}
	s.snapshot = next
	return s.Snapshot(), nil
}

// ---------------------------------------------------------------------------
// Sidebar pins store
// ---------------------------------------------------------------------------

// PinsStore is the persisted per-member sidebar pins.
type PinsStore struct {
	path    string
	members map[string]SidebarPinsSnapshot
}

// LoadPins loads the pins store. Missing file yields empty; corrupt
// file yields empty plus the error.
func LoadPins(userData string) (*PinsStore, error) {
	path := filepath.Join(userData, SidebarPinsFileName)
	s := &PinsStore{path: path, members: map[string]SidebarPinsSnapshot{}}
	var body struct {
		Members map[string]SidebarPinsSnapshot `json:"members"`
	}
	if err := readVersioned(path, 1, &body); err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return s, err
	}
	for member, snapshot := range body.Members {
		if err := DecodeSidebarPins(snapshot); err != nil {
			return s, err
		}
		s.members[member] = snapshot
	}
	return s, nil
}

// Get returns a member's pins (empty when the member has none).
func (s *PinsStore) Get(member string) SidebarPinsSnapshot {
	if snapshot, ok := s.members[member]; ok {
		items := append([]SidebarPin{}, snapshot.Items...)
		folderItems := append([]SidebarPin{}, snapshot.FolderItems...)
		return SidebarPinsSnapshot{Items: items, FolderItems: folderItems, UpdatedAt: snapshot.UpdatedAt}
	}
	return EmptySidebarPins
}

// GetVisible returns a member's pins with hidden agent pins filtered
// out (channel pins are always visible), mirroring the Bun pins
// store's snapshot(member, hidden). The stored lists are never
// modified by a read: unhiding an agent restores its pins. A nil
// hidden predicate hides nothing.
func (s *PinsStore) GetVisible(member string, hidden func(string) bool) SidebarPinsSnapshot {
	snapshot := s.Get(member)
	if hidden == nil {
		return snapshot
	}
	return SidebarPinsSnapshot{
		Items:       filterVisiblePins(snapshot.Items, hidden),
		FolderItems: filterVisiblePins(snapshot.FolderItems, hidden),
		UpdatedAt:   snapshot.UpdatedAt,
	}
}

// Set replaces a member's pins and persists. now is the RFC3339
// timestamp stamped as updatedAt.
func (s *PinsStore) Set(member string, items, folderItems []SidebarPin, now string) (SidebarPinsSnapshot, error) {
	next, err := SetSidebarPins(s.Get(member), items, folderItems, now)
	if err != nil {
		return SidebarPinsSnapshot{}, err
	}
	s.members[member] = next
	if err := s.save(); err != nil {
		return SidebarPinsSnapshot{}, err
	}
	return s.Get(member), nil
}

// SetVisible replaces a member's pins with hidden-agent filtering
// and persists. Fresh pins for hidden agents are dropped, stored
// pins of hidden agents are kept (so unhiding restores them), and
// the returned snapshot is the visible one. See
// SetSidebarPinsHidden. now is the RFC3339 timestamp stamped as
// updatedAt.
func (s *PinsStore) SetVisible(member string, items, folderItems []SidebarPin, hidden func(string) bool, now string) (SidebarPinsSnapshot, error) {
	next, err := SetSidebarPinsHidden(s.Get(member), items, folderItems, hidden, now)
	if err != nil {
		return SidebarPinsSnapshot{}, err
	}
	s.members[member] = next
	if err := s.save(); err != nil {
		return SidebarPinsSnapshot{}, err
	}
	return s.GetVisible(member, hidden), nil
}

// RemoveMember drops a member's pins (agent/member removal).
func (s *PinsStore) RemoveMember(member string) error {
	if _, ok := s.members[member]; !ok {
		return nil
	}
	delete(s.members, member)
	return s.save()
}

func (s *PinsStore) save() error {
	body := struct {
		Members map[string]SidebarPinsSnapshot `json:"members"`
	}{Members: s.members}
	return writeVersioned(s.path, 1, body)
}

// ---------------------------------------------------------------------------
// Sidebar layout store
// ---------------------------------------------------------------------------

// LayoutStore is the persisted sidebar layout.
type LayoutStore struct {
	path   string
	layout SidebarLayout
}

// LoadLayout loads the layout store (version 2 envelope, mirroring the
// Bun store; version 1 files have no agentOrder and are upgraded with
// an empty agent order).
func LoadLayout(userData string) (*LayoutStore, error) {
	path := filepath.Join(userData, SidebarLayoutFileName)
	s := &LayoutStore{path: path, layout: EmptySidebarLayout}
	var layout SidebarLayout
	if err := readVersioned(path, 2, &layout); err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		// Try the legacy version 1 envelope (no agentOrder).
		var legacy SidebarLayout
		if err2 := readVersioned(path, 1, &legacy); err2 != nil {
			return s, err
		}
		legacy.AgentOrder = []string{}
		layout = legacy
	}
	if err := DecodeSidebarLayout(layout); err != nil {
		return s, err
	}
	s.layout = withFolderTree(layout)
	return s, nil
}

// Layout returns a copy of the current layout.
func (s *LayoutStore) Layout() SidebarLayout {
	return cloneLayout(s.layout)
}

// Mutate applies a layout action and persists the result. A no-op
// action does not write.
func (s *LayoutStore) Mutate(action SidebarLayoutAction, agentExists func(string) bool, knownAgentIDs []string) (SidebarLayout, error) {
	next, err := ApplySidebarLayoutAction(s.layout, action, agentExists, knownAgentIDs)
	if err != nil {
		return SidebarLayout{}, err
	}
	if next.Revision == s.layout.Revision {
		return s.Layout(), nil
	}
	if err := writeVersioned(s.path, 2, next); err != nil {
		return SidebarLayout{}, err
	}
	s.layout = next
	return s.Layout(), nil
}

// ---------------------------------------------------------------------------
// Library folders store
// ---------------------------------------------------------------------------

// LibraryFoldersStore is the persisted library folders snapshot.
type LibraryFoldersStore struct {
	path     string
	snapshot LibraryFoldersSnapshot
	// turnsExtOnChanged, when set, fires after a persisted mutation
	// (turns_ext.go, library-folders-events-v1).
	turnsExtOnChanged func()
}

// LoadLibraryFolders loads the library folders store.
func LoadLibraryFolders(userData string) (*LibraryFoldersStore, error) {
	path := filepath.Join(userData, LibraryFoldersFileName)
	s := &LibraryFoldersStore{path: path, snapshot: EmptyLibraryFolders}
	var snapshot LibraryFoldersSnapshot
	if err := readVersioned(path, 1, &snapshot); err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return s, err
	}
	if err := DecodeLibraryFoldersSnapshot(snapshot); err != nil {
		return s, err
	}
	s.snapshot = normalizeLibraryFolders(snapshot)
	return s, nil
}

// Snapshot returns a copy of the current snapshot.
func (s *LibraryFoldersStore) Snapshot() LibraryFoldersSnapshot {
	return cloneLibrarySnapshot(s.snapshot)
}

// Mutate applies a library-folder action and persists the result.
func (s *LibraryFoldersStore) Mutate(action LibraryFolderAction, ctx LibraryFolderContext) (LibraryFoldersSnapshot, error) {
	next, err := ApplyLibraryFolderAction(s.snapshot, action, ctx)
	if err != nil {
		return LibraryFoldersSnapshot{}, err
	}
	if next.Revision == s.snapshot.Revision {
		return s.Snapshot(), nil
	}
	if err := writeVersioned(s.path, 1, next); err != nil {
		return LibraryFoldersSnapshot{}, err
	}
	s.snapshot = next
	s.turnsExtNotifyChanged()
	return s.Snapshot(), nil
}

// RemoveAgent drops an agent's folders (agent removal).
func (s *LibraryFoldersStore) RemoveAgent(agentID string) error {
	next := RemoveAgentFolders(s.snapshot, agentID)
	if next.Revision == s.snapshot.Revision {
		return nil
	}
	if err := writeVersioned(s.path, 1, next); err != nil {
		return err
	}
	s.snapshot = next
	s.turnsExtNotifyChanged()
	return nil
}

// ---------------------------------------------------------------------------
// Staged imports store
// ---------------------------------------------------------------------------

// StagedImport is one staged import preview, keyed by its token.
type StagedImport struct {
	Kind      string          `json:"kind"` // "agent" | "hermes"
	Preview   json.RawMessage `json:"preview"`
	CreatedAt time.Time       `json:"createdAt"`
}

// StagedImportsStore persists staged import previews (agent-import and
// Hermes) by token, so a host restart does not lose a staged import.
type StagedImportsStore struct {
	path   string
	staged map[string]StagedImport
}

// LoadStagedImports loads the staged imports store.
func LoadStagedImports(userData string) (*StagedImportsStore, error) {
	path := filepath.Join(userData, StagedImportsFileName)
	s := &StagedImportsStore{path: path, staged: map[string]StagedImport{}}
	var body struct {
		Staged map[string]StagedImport `json:"staged"`
	}
	if err := readVersioned(path, 1, &body); err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return s, err
	}
	s.staged = body.Staged
	if s.staged == nil {
		s.staged = map[string]StagedImport{}
	}
	return s, nil
}

// Get returns a staged import by token.
func (s *StagedImportsStore) Get(token string) (StagedImport, bool) {
	staged, ok := s.staged[token]
	return staged, ok
}

// Put stages a preview under its token.
func (s *StagedImportsStore) Put(token, kind string, preview any) error {
	raw, err := json.Marshal(preview)
	if err != nil {
		return err
	}
	s.staged[token] = StagedImport{Kind: kind, Preview: raw, CreatedAt: time.Now().UTC()}
	return s.save()
}

// Delete drops a staged import (after apply or discard).
func (s *StagedImportsStore) Delete(token string) error {
	if _, ok := s.staged[token]; !ok {
		return nil
	}
	delete(s.staged, token)
	return s.save()
}

// Prune drops staged imports older than maxAge.
func (s *StagedImportsStore) Prune(maxAge time.Duration) error {
	cutoff := time.Now().UTC().Add(-maxAge)
	changed := false
	for token, staged := range s.staged {
		if staged.CreatedAt.Before(cutoff) {
			delete(s.staged, token)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return s.save()
}

func (s *StagedImportsStore) save() error {
	body := struct {
		Staged map[string]StagedImport `json:"staged"`
	}{Staged: s.staged}
	return writeVersioned(s.path, 1, body)
}
