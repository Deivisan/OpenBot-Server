// Package hidden is the user-hidden agents store: the agents one team
// member hid in the UI, persisted in userData.
//
// The Bun host keeps the same list in AgentService
// (listHiddenAgents/setAgentHidden, capability agent-hidden-v1,
// contract packages/contracts/src/team-protocol/agent-hidden-v1.ts,
// fork pin e65d5921e7). The Go host stores it in its own file — the app
// reads the list through the Team API, never the file — so the file
// format is the host's own: {"version":1,"agents":[{"agentId",
// "hiddenAt"}]}.
//
// A hidden agent is invisible to the viewer: the router answers 404
// `agent_not_found` for it (Bun team-api-server.ts #handle) and drops it
// from GET /v1/agents. Only admins may change the list (Bun
// route-agent-hidden.ts: set requires canAdministerServer, 403
// error.team.membersCannotHideAgents); any member may read it.
package hidden

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
	"unicode/utf8"
)

// Entry is one hidden agent: its id and when it was hidden (RFC3339).
type Entry struct {
	AgentID  string `json:"agentId"`
	HiddenAt string `json:"hiddenAt"`
}

// fileName is the store file inside userData.
const fileName = "openbot-hidden-agents-v1.json"

// Store is the file-backed hidden-agents list. The zero value is an
// empty store; Load reads the file when it exists.
type Store struct {
	path string
	mu   sync.Mutex
	byID map[string]Entry

	// OnChanged, when set, is called after Set changes the
	// membership (an agent is hidden or unhidden) and the new
	// snapshot is persisted. It is not called when Set leaves the
	// membership unchanged (re-hiding an already-hidden agent,
	// unhiding an agent that is not hidden) or when the persist
	// fails. The hook receives the new snapshot (sorted by hiddenAt,
	// then agent id) and runs after the store lock is released, so
	// it must not call back into the store. Set it once at startup,
	// before the first Set — the daemon wires it to the bridge event
	// emitter.
	OnChanged func(snapshot []Entry)
}

// Load opens the store in userData. A missing file is an empty list; a
// corrupt file is also an empty list (the host must not fail boot on
// this file — the next Set rewrites it).
func Load(userData string) *Store {
	s := &Store{path: filepath.Join(userData, fileName), byID: map[string]Entry{}}
	raw, err := os.ReadFile(s.path)
	if err != nil || len(raw) == 0 {
		return s
	}
	var file struct {
		Agents []Entry `json:"agents"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return s
	}
	for _, e := range file.Agents {
		if validAgentID(e.AgentID) && e.HiddenAt != "" {
			s.byID[e.AgentID] = e
		}
	}
	return s
}

// Snapshot returns the hidden agents sorted by hiddenAt ascending,
// then agent id — the Bun order (AgentService.listHiddenAgents:
// hiddenAt.localeCompare, then agentId.localeCompare). hiddenAt is
// RFC3339 UTC, so string order is chronological order. The read
// route and the hidden-agents-changed event both serve this
// snapshot, so they always agree. Returns an empty non-nil slice
// so the wire renders [] instead of null.
func (s *Store) Snapshot() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Entry, 0, len(s.byID))
	for _, e := range s.byID {
		out = append(out, e)
	}
	sortEntries(out)
	return out
}

// sortEntries orders a snapshot the Bun way: by hiddenAt ascending,
// then agent id. The tie-break keeps the order deterministic when
// two agents share a timestamp (RFC3339 is second-precision).
func sortEntries(out []Entry) {
	sort.Slice(out, func(i, j int) bool {
		if out[i].HiddenAt != out[j].HiddenAt {
			return out[i].HiddenAt < out[j].HiddenAt
		}
		return out[i].AgentID < out[j].AgentID
	})
}

// HiddenSet returns the hidden agent ids as a set (a fresh map).
func (s *Store) HiddenSet() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]bool, len(s.byID))
	for id := range s.byID {
		out[id] = true
	}
	return out
}

// IsHidden reports whether the agent is hidden.
func (s *Store) IsHidden(agentID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.byID[agentID]
	return ok
}

// Set hides (hidden=true) or unhides (hidden=false) one agent and
// returns the new snapshot. Hiding an already-hidden agent is a
// no-op — it does not refresh the timestamp (Bun parity:
// AgentService.setAgentHidden returns early when isHidden ==
// input.hidden, and the agent store's setHidden is itself a no-op
// when the flag matches, so hiddenAt is set once at hide time and
// a re-hide never moves the agent in the snapshot order).
// Unhiding an agent that is not hidden is likewise a no-op. The
// snapshot is persisted atomically (temp file + rename) before Set
// returns, only when the membership changed.
func (s *Store) Set(agentID string, hidden bool) ([]Entry, error) {
	if !validAgentID(agentID) {
		return nil, fmt.Errorf("hidden: invalid agent id")
	}
	s.mu.Lock()
	_, exists := s.byID[agentID]
	// The Bun host emits hidden-agents-changed only when the flag
	// actually changes (AgentService.setAgentHidden returns the
	// snapshot without emitting when isHidden == input.hidden), so
	// the hook fires on membership change only. A no-op Set returns
	// the current snapshot without touching the file.
	if hidden == exists {
		snapshot := s.snapshotLocked()
		s.mu.Unlock()
		return snapshot, nil
	}
	if hidden {
		s.byID[agentID] = Entry{AgentID: agentID, HiddenAt: time.Now().UTC().Format(time.RFC3339)}
	} else {
		delete(s.byID, agentID)
	}
	if err := s.saveLocked(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	snapshot := s.snapshotLocked()
	hook := s.OnChanged
	s.mu.Unlock()
	if hook != nil {
		hook(snapshot)
	}
	return snapshot, nil
}

func (s *Store) snapshotLocked() []Entry {
	out := make([]Entry, 0, len(s.byID))
	for _, e := range s.byID {
		out = append(out, e)
	}
	sortEntries(out)
	return out
}

func (s *Store) saveLocked() error {
	raw, err := json.Marshal(struct {
		Version int     `json:"version"`
		Agents  []Entry `json:"agents"`
	}{Version: 1, Agents: s.snapshotLocked()})
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// validAgentID mirrors teamapi.validIdentifier (same rule, duplicated
// so this package does not import teamapi): non-empty, at most 160
// bytes, no whitespace or control runes.
func validAgentID(id string) bool {
	if id == "" || len(id) > 160 {
		return false
	}
	for _, r := range id {
		if r <= ' ' || r == utf8.RuneError {
			return false
		}
	}
	return true
}
