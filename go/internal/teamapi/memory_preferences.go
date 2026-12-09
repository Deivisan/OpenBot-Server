package teamapi

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Memory preference stores: the host-wide settings behind
// agent-memory-limit-v1, browsing-memory-v1 and memory-review-v1.
// Each is one JSON file in userData with the Bun names and shapes
// ({version:1, ...}, application-services.ts), so a database written
// by one host reads back in the other. The file is the state: Load
// reads it on demand (a missing, corrupt or wrong-shaped file reads
// as the default, like the Bun stores) and Set writes it atomically
// through store.WriteJSONAtomic. Only validated choices are written;
// the routes validate before Set and the stores re-validate.

// MemoryLimitStore is the agent-memory-limit preference
// (openbot-agent-memory-limit-v1.json).
type MemoryLimitStore struct {
	Path string
}

type memoryLimitFile struct {
	Version int `json:"version"`
	Limit   int `json:"limit"`
}

// Load returns the saved limit, or the default when none was saved
// (or the file is unusable).
func (s *MemoryLimitStore) Load() int {
	var f memoryLimitFile
	if err := store.ReadJSON(s.Path, &f); err != nil {
		return DefaultAgentMemoryLimit
	}
	if f.Version != 1 || !IsAgentMemoryLimit(f.Limit) {
		return DefaultAgentMemoryLimit
	}
	return f.Limit
}

// Set saves a limit. An invalid choice is an error; the routes map
// it to 400 before calling.
func (s *MemoryLimitStore) Set(limit int) (int, error) {
	if !IsAgentMemoryLimit(limit) {
		return 0, errInvalid("agent memory limit is invalid")
	}
	if err := store.WriteJSONAtomic(s.Path, memoryLimitFile{Version: 1, Limit: limit}, 0o644); err != nil {
		return 0, err
	}
	return limit, nil
}

// Snapshot is the settings-route answer {limit, choices}.
func (s *MemoryLimitStore) Snapshot() map[string]any {
	return map[string]any{
		"limit":   s.Load(),
		"choices": append([]int{}, AgentMemoryLimits...),
	}
}

// BrowsingMemoryStore is the browsing-memory preference
// (openbot-browsing-memory-v1.json): whether the agent learns
// memories from browsing. The preference itself is the whole
// contract surface (browsing-memory-v1); recording browsing steps
// needs the browser host, which this host does not have yet.
type BrowsingMemoryStore struct {
	Path string
}

type browsingMemoryFile struct {
	Version int  `json:"version"`
	Enabled bool `json:"enabled"`
}

// Load returns the saved flag (default false).
func (s *BrowsingMemoryStore) Load() bool {
	var f browsingMemoryFile
	if err := store.ReadJSON(s.Path, &f); err != nil {
		return false
	}
	if f.Version != 1 {
		return false
	}
	return f.Enabled
}

// Set saves the flag.
func (s *BrowsingMemoryStore) Set(enabled bool) (bool, error) {
	if err := store.WriteJSONAtomic(s.Path, browsingMemoryFile{Version: 1, Enabled: enabled}, 0o644); err != nil {
		return false, err
	}
	return enabled, nil
}

// MemoryReviewStore is the memory-review preference
// (openbot-memory-review-v1.json): how many turns between automatic
// memory reviews. The review job itself (an LLM pass over the
// memories, memory-review-prompt.ts / memory-review.ts in Bun) has
// no producer in this host yet, so the settings routes are served
// but the capability stays unannounced (see agent_memories_routes.go).
type MemoryReviewStore struct {
	Path string
}

type memoryReviewFile struct {
	Version  int `json:"version"`
	Interval int `json:"interval"`
}

// Load returns the saved interval (default 20).
func (s *MemoryReviewStore) Load() int {
	var f memoryReviewFile
	if err := store.ReadJSON(s.Path, &f); err != nil {
		return DefaultMemoryReviewInterval
	}
	if f.Version != 1 || !IsMemoryReviewInterval(f.Interval) {
		return DefaultMemoryReviewInterval
	}
	return f.Interval
}

// Set saves an interval; an invalid choice is an error.
func (s *MemoryReviewStore) Set(interval int) (int, error) {
	if !IsMemoryReviewInterval(interval) {
		return 0, errInvalid("memory review interval is invalid")
	}
	if err := store.WriteJSONAtomic(s.Path, memoryReviewFile{Version: 1, Interval: interval}, 0o644); err != nil {
		return 0, err
	}
	return interval, nil
}

// Snapshot is the settings-route answer {interval, choices}.
func (s *MemoryReviewStore) Snapshot() map[string]any {
	return map[string]any{
		"interval": s.Load(),
		"choices":  append([]int{}, MemoryReviewIntervals...),
	}
}
