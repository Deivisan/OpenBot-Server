package connectors

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Discord access store (Bun src/backend/messaging/messaging-store.ts
// allowedRoles/replaceAllowedRoles over the
// projection_messaging_allowed_roles table, fork pin 5221b9a222):
// per Discord guild (workspaceId), the roles allowed to use OpenBot
// in that guild. An empty list means every member may use it (Bun
// #authorAllowed: allowed.length === 0 answers true).
//
// Ordering mirrors the Bun SELECT (ORDER BY created_at, role_name,
// role_id): an upserted role keeps its original created_at (the Bun
// ON CONFLICT clause updates only role_name), a newly added role
// gets the replace batch's timestamp, and a role missing from a
// replace is deleted. The store persists one JSON file
// (discord-access-v1.json) inside an injected directory, written
// atomically (temp file + rename, 0600) under a mutex, like the
// other file stores in this package. An empty directory means an
// in-memory store: nothing persists across restarts.
//
// The workspaceId is only ever a map key here, never a file path,
// so an untrusted id cannot traverse out of the injected directory.
// A corrupt store file is a construction error, never a silent wipe.

const discordAccessStoreFile = "discord-access-v1.json"

type discordAccessStoredRole struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
}

type discordAccessFile struct {
	Version    int                                  `json:"version"`
	Workspaces map[string][]discordAccessStoredRole `json:"workspaces"`
}

type discordAccessStore struct {
	mu   sync.Mutex
	dir  string // "" means memory-only
	path string // "" when memory-only
	now  func() time.Time
	data discordAccessFile
}

// newDiscordAccessStore loads the store from dir ("" = in-memory).
// A missing file is an empty store; a malformed one is an error.
func newDiscordAccessStore(dir string) (*discordAccessStore, error) {
	s := &discordAccessStore{
		dir:  dir,
		now:  time.Now,
		data: discordAccessFile{Version: 1, Workspaces: map[string][]discordAccessStoredRole{}},
	}
	if dir == "" {
		return s, nil
	}
	s.path = filepath.Join(dir, discordAccessStoreFile)
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("discord access store: %w", err)
	}
	if len(raw) == 0 {
		return s, nil
	}
	var data discordAccessFile
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("discord access store: corrupt %s: %w", discordAccessStoreFile, err)
	}
	if data.Workspaces == nil {
		data.Workspaces = map[string][]discordAccessStoredRole{}
	}
	data.Version = 1
	s.data = data
	return s, nil
}

// list returns the stored roles for one workspace in Bun order
// (created_at, name, id), as a fresh slice the caller may mutate.
func (s *discordAccessStore) list(workspaceID string) []DiscordAccessRole {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sortedLocked(workspaceID)
}

func (s *discordAccessStore) sortedLocked(workspaceID string) []DiscordAccessRole {
	stored := append([]discordAccessStoredRole(nil), s.data.Workspaces[workspaceID]...)
	sort.SliceStable(stored, func(i, j int) bool {
		if !stored[i].CreatedAt.Equal(stored[j].CreatedAt) {
			return stored[i].CreatedAt.Before(stored[j].CreatedAt)
		}
		if stored[i].Name != stored[j].Name {
			return stored[i].Name < stored[j].Name
		}
		return stored[i].ID < stored[j].ID
	})
	out := make([]DiscordAccessRole, 0, len(stored))
	for _, r := range stored {
		out = append(out, DiscordAccessRole{ID: r.ID, Name: r.Name})
	}
	return out
}

// replace publishes roles as the workspace's full allow-list (Bun
// replaceAllowedRoles): kept roles retain their created_at (and
// take the new name), new roles get now, absent roles are dropped.
// The roles are assumed already validated by the service layer.
func (s *discordAccessStore) replace(workspaceID string, roles []DiscordAccessRole) ([]DiscordAccessRole, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := map[string]time.Time{}
	for _, r := range s.data.Workspaces[workspaceID] {
		previous[r.ID] = r.CreatedAt
	}
	now := s.now().UTC()
	next := make([]discordAccessStoredRole, 0, len(roles))
	for _, r := range roles {
		createdAt := now
		if kept, ok := previous[r.ID]; ok {
			createdAt = kept
		}
		next = append(next, discordAccessStoredRole{ID: r.ID, Name: r.Name, CreatedAt: createdAt})
	}
	old := s.data.Workspaces[workspaceID]
	if len(next) == 0 {
		delete(s.data.Workspaces, workspaceID)
	} else {
		s.data.Workspaces[workspaceID] = next
	}
	if err := s.persistLocked(); err != nil {
		// Roll back so memory never claims a write disk refused.
		if len(old) == 0 {
			delete(s.data.Workspaces, workspaceID)
		} else {
			s.data.Workspaces[workspaceID] = old
		}
		return nil, err
	}
	return s.sortedLocked(workspaceID), nil
}

// persistLocked writes the whole file atomically (temp + rename,
// 0600). A memory-only store has nothing to write.
func (s *discordAccessStore) persistLocked() error {
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("discord access store: %w", err)
	}
	raw, err := json.Marshal(s.data)
	if err != nil {
		return fmt.Errorf("discord access store: %w", err)
	}
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("discord access store: %w", err)
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("discord access store: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("discord access store: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("discord access store: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("discord access store: %w", err)
	}
	return nil
}
