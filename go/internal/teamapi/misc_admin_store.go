// Misc-admin preference stores (lane misc_admin): the file-backed
// settings behind prompt-cache-ttl-v1, cache-expiry-compaction-v1,
// context-compaction-sizes-v1 and model-visibility-v1. Each store is
// one JSON file in userData under its Bun name and shape
// ({version:1, ...}, application-services.ts:622-631 and the Bun
// *-preference-store.ts files in src/main/), so a database written
// by one host reads back in the other. The file is the state: Load
// reads it on demand (a missing, corrupt or wrong-version file reads
// as the Bun default) and Set writes atomically through
// store.WriteJSONAtomic — the host_admin_preferences.go precedent.
//
// Claude compaction tokens live in their own Bun file
// (openbot-claude-compact-window-v1.json): the context-compaction
// sizes control reads/writes claude through it exactly like the Bun
// contextCompactionSizesControl. This lane registers NO
// claude-compact-window routes (providers_gated.go already owns
// those paths in their gated state); it only shares the file, so a
// future claude lane reuses the same store.
package teamapi

import (
	"encoding/json"
	"sort"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Preference file names (application-services.ts).
const (
	promptCacheTtlPreferenceFile         = "openbot-prompt-cache-ttl-v1.json"
	cacheExpiryCompactionPreferenceFile  = "openbot-cache-expiry-compaction-v1.json"
	contextCompactionSizesPreferenceFile = "openbot-context-compaction-sizes-v1.json"
	claudeCompactWindowPreferenceFile    = "openbot-claude-compact-window-v1.json"
	modelVisibilityPreferenceFile        = "openbot-model-visibility-v1.json"
	miscAdminCompactionTokensMin         = 100_000
	miscAdminCompactionTokensMax         = 1_000_000
	miscAdminDefaultCompactionTokens     = 200_000
	miscAdminModelVisibilityListCap      = 10_000
	miscAdminModelVisibilityNameMaxUTF16 = 160
	miscAdminModelVisibilityIDMaxUTF16   = 160
)

// IsValidPromptCacheTtl reports whether ttl is an accepted prompt
// cache TTL choice (ipc-prompt-cache.ts: "5m" or "1h").
func IsValidPromptCacheTtl(ttl string) bool {
	return ttl == "5m" || ttl == "1h"
}

// --- prompt-cache-ttl-v1 (openbot-prompt-cache-ttl-v1.json) ------------------

// PromptCacheTtlStore is the prompt-cache TTL preference
// (prompt-cache-ttl-preference-store.ts). The zero value reads the
// Bun default ("5m") until a valid file is written.
type PromptCacheTtlStore struct {
	Path string
}

type promptCacheTtlFile struct {
	Version int    `json:"version"`
	TTL     string `json:"ttl"`
}

// Load returns the stored TTL: the file value when version 1 carries
// a valid choice, else the Bun default "5m" (DEFAULT_PROMPT_CACHE_TTL).
func (s *PromptCacheTtlStore) Load() string {
	var f promptCacheTtlFile
	if err := store.ReadJSON(s.Path, &f); err != nil || f.Version != 1 || !IsValidPromptCacheTtl(f.TTL) {
		return "5m"
	}
	return f.TTL
}

// Set stores a TTL. An invalid choice is an error; the routes map it
// to 400 before calling.
func (s *PromptCacheTtlStore) Set(ttl string) error {
	if !IsValidPromptCacheTtl(ttl) {
		return errInvalid("Prompt cache time is required.")
	}
	return store.WriteJSONAtomic(s.Path, promptCacheTtlFile{Version: 1, TTL: ttl}, 0o644)
}

// Snapshot is the settings-route answer {ttl}.
func (s *PromptCacheTtlStore) Snapshot() map[string]any {
	return map[string]any{"ttl": s.Load()}
}

// --- cache-expiry-compaction-v1 (openbot-cache-expiry-compaction-v1.json) ----

// CacheExpiryCompactionStore is the cache-expiry compaction
// preference (cache-expiry-compaction-preference-store.ts). The Bun
// default is enabled.
type CacheExpiryCompactionStore struct {
	Path string
}

type cacheExpiryCompactionFile struct {
	Version int   `json:"version"`
	Enabled *bool `json:"enabled"`
}

// Load returns the stored flag: the file value when version 1
// carries a boolean, else the Bun default true
// (DEFAULT_CACHE_EXPIRY_COMPACTION).
func (s *CacheExpiryCompactionStore) Load() bool {
	var f cacheExpiryCompactionFile
	if err := store.ReadJSON(s.Path, &f); err != nil || f.Version != 1 || f.Enabled == nil {
		return true
	}
	return *f.Enabled
}

// Set stores the flag.
func (s *CacheExpiryCompactionStore) Set(enabled bool) error {
	return store.WriteJSONAtomic(s.Path, cacheExpiryCompactionFile{Version: 1, Enabled: &enabled}, 0o644)
}

// Snapshot is the settings-route answer {enabled}.
func (s *CacheExpiryCompactionStore) Snapshot() map[string]any {
	return map[string]any{"enabled": s.Load()}
}

// --- claude-compact-window file (openbot-claude-compact-window-v1.json) ------

// ClaudeCompactWindowStore is the claude compaction window
// preference (claude-compact-window-preference-store.ts). It backs
// the claude row of context-compaction-sizes-v1; the
// claude-compact-window-v1 routes stay with providers_gated.go.
type ClaudeCompactWindowStore struct {
	Path string
}

type claudeCompactWindowFile struct {
	Version int  `json:"version"`
	Tokens  *int `json:"tokens"`
}

// IsValidCompactionTokens reports whether tokens is null or a safe
// integer in 100000..1000000 (ipc-claude-compact-window.ts
// isClaudeCompactWindowTokens, shared by the sizes contract).
func IsValidCompactionTokens(tokens *int) bool {
	return tokens == nil || (*tokens >= miscAdminCompactionTokensMin && *tokens <= miscAdminCompactionTokensMax)
}

// Load returns the stored tokens: the file value when version 1
// carries null or a valid size, else the Bun default 200000
// (DEFAULT_CLAUDE_COMPACT_WINDOW) — a corrupt tokens field decodes
// to null in Bun and the PreferenceStore keeps its default.
func (s *ClaudeCompactWindowStore) Load() *int {
	var raw map[string]json.RawMessage
	if err := store.ReadJSON(s.Path, &raw); err != nil {
		def := miscAdminDefaultCompactionTokens
		return &def
	}
	var version int
	if err := json.Unmarshal(raw["version"], &version); err != nil || version != 1 {
		def := miscAdminDefaultCompactionTokens
		return &def
	}
	encoded, ok := raw["tokens"]
	if !ok {
		def := miscAdminDefaultCompactionTokens
		return &def
	}
	if string(encoded) == "null" {
		return nil
	}
	value, err := decodeHostAdminBoundedInt(encoded, miscAdminCompactionTokensMin, miscAdminCompactionTokensMax, "Invalid Claude compaction size.")
	if err != nil || value == nil {
		def := miscAdminDefaultCompactionTokens
		return &def
	}
	return value
}

// Set stores the tokens (nil = null on the wire).
func (s *ClaudeCompactWindowStore) Set(tokens *int) error {
	if !IsValidCompactionTokens(tokens) {
		return errInvalid("Invalid Claude compaction size.")
	}
	return store.WriteJSONAtomic(s.Path, claudeCompactWindowFile{Version: 1, Tokens: tokens}, 0o644)
}

// --- context-compaction-sizes-v1 (openbot-context-compaction-sizes-v1.json) --

// MiscAdminCompactionSize is one wire sizes[] row
// ({provider, tokens}).
type MiscAdminCompactionSize struct {
	Provider string
	Tokens   *int
}

// MiscAdminCompactionProviders is CONTEXT_COMPACTION_SIZE_PROVIDERS
// (ipc-context-compaction-sizes.ts), in wire order.
var MiscAdminCompactionProviders = []string{
	"claude", "codex", "opencode", "antigravity", "pi", "inception", "deepseek", "openrouter",
}

// IsValidCompactionSizeProvider reports whether provider is one of
// the eight compaction-size providers.
func IsValidCompactionSizeProvider(provider string) bool {
	for _, known := range MiscAdminCompactionProviders {
		if provider == known {
			return true
		}
	}
	return false
}

// ContextCompactionSizesStore is the compaction-sizes preference
// (context-compaction-sizes-preference-store.ts). The sizes file
// never carries claude (Bun decodeSavedSizes excludes it); the
// claude row reads/writes Claude.
type ContextCompactionSizesStore struct {
	Path   string
	Claude *ClaudeCompactWindowStore
}

type contextCompactionSizesFile struct {
	Version int             `json:"version"`
	Sizes   map[string]*int `json:"sizes"`
}

// loadSaved returns the saved non-claude sizes. A missing, corrupt
// or wrong-version file reads as empty (the Bun default); entries
// with an unknown provider or an invalid tokens value are dropped
// (decodeSavedSizes), null is kept.
func (s *ContextCompactionSizesStore) loadSaved() map[string]*int {
	var raw map[string]json.RawMessage
	out := map[string]*int{}
	if err := store.ReadJSON(s.Path, &raw); err != nil {
		return out
	}
	var version int
	if err := json.Unmarshal(raw["version"], &version); err != nil || version != 1 {
		return out
	}
	var saved map[string]json.RawMessage
	if err := json.Unmarshal(raw["sizes"], &saved); err != nil {
		return out
	}
	for provider, encoded := range saved {
		if provider == "claude" || !IsValidCompactionSizeProvider(provider) {
			continue
		}
		if string(encoded) == "null" {
			out[provider] = nil
			continue
		}
		value, err := decodeHostAdminBoundedInt(encoded, miscAdminCompactionTokensMin, miscAdminCompactionTokensMax, "Invalid context compaction size.")
		if err != nil || value == nil {
			continue
		}
		out[provider] = value
	}
	return out
}

// Size returns one provider's effective tokens (Bun
// contextCompactionSizesControl.size): claude reads its own store;
// any other known provider reads its saved value, or the 200000
// default when unset (DEFAULT_CONTEXT_COMPACTION_SIZE).
func (s *ContextCompactionSizesStore) Size(provider string) *int {
	if provider == "claude" {
		if s.Claude != nil {
			return s.Claude.Load()
		}
		def := miscAdminDefaultCompactionTokens
		return &def
	}
	if saved, ok := s.loadSaved()[provider]; ok {
		return saved
	}
	def := miscAdminDefaultCompactionTokens
	return &def
}

// Sizes returns the settings snapshot rows in wire order.
func (s *ContextCompactionSizesStore) Sizes() []MiscAdminCompactionSize {
	out := make([]MiscAdminCompactionSize, 0, len(MiscAdminCompactionProviders))
	for _, provider := range MiscAdminCompactionProviders {
		out = append(out, MiscAdminCompactionSize{Provider: provider, Tokens: s.Size(provider)})
	}
	return out
}

// Set stores one provider's tokens (nil = null). Claude writes its
// own file; the others merge into the sizes file.
func (s *ContextCompactionSizesStore) Set(provider string, tokens *int) error {
	if !IsValidCompactionSizeProvider(provider) || !IsValidCompactionTokens(tokens) {
		return errInvalid("Invalid context compaction size.")
	}
	if provider == "claude" {
		if s.Claude == nil {
			return errInvalid("Invalid context compaction size.")
		}
		return s.Claude.Set(tokens)
	}
	saved := s.loadSaved()
	saved[provider] = tokens
	return store.WriteJSONAtomic(s.Path, contextCompactionSizesFile{Version: 1, Sizes: saved}, 0o644)
}

// Snapshot is the settings-route answer {sizes: [{provider, tokens}]}.
func (s *ContextCompactionSizesStore) Snapshot() map[string]any {
	sizes := make([]any, 0, len(MiscAdminCompactionProviders))
	for _, row := range s.Sizes() {
		var tokens any
		if row.Tokens != nil {
			tokens = *row.Tokens
		}
		sizes = append(sizes, map[string]any{"provider": row.Provider, "tokens": tokens})
	}
	return map[string]any{"sizes": sizes}
}

// --- model-visibility-v1 (openbot-model-visibility-v1.json) ------------------

// ModelVisibilityStore is the hidden-models preference
// (model-visibility.ts encodeHidden/decodeHidden):
// {version:1, providers:{provider:{hidden:[ids]}}}. Only providers
// with at least one hidden model are stored.
type ModelVisibilityStore struct {
	Path string
}

type modelVisibilityFile struct {
	Version   int                             `json:"version"`
	Providers map[string]modelVisibilityEntry `json:"providers"`
}

type modelVisibilityEntry struct {
	Hidden []string `json:"hidden"`
}

// LoadHidden returns the hidden model ids per provider. A missing,
// corrupt or wrong-version file reads as empty (the Bun load keeps
// the empty map); malformed entries and non-string ids are dropped.
func (s *ModelVisibilityStore) LoadHidden() map[string][]string {
	out := map[string][]string{}
	var f modelVisibilityFile
	if err := store.ReadJSON(s.Path, &f); err != nil || f.Version != 1 {
		return out
	}
	for provider, entry := range f.Providers {
		ids := sanitizeModelIDs(entry.Hidden)
		if len(ids) > 0 {
			out[provider] = ids
		}
	}
	return out
}

// SaveHidden persists the hidden map atomically: empty sets are
// dropped, ids are deduped and validated, providers and ids are
// sorted so the file is deterministic.
func (s *ModelVisibilityStore) SaveHidden(hidden map[string][]string) error {
	providers := map[string]modelVisibilityEntry{}
	names := make([]string, 0, len(hidden))
	for provider := range hidden {
		names = append(names, provider)
	}
	sort.Strings(names)
	for _, provider := range names {
		ids := sanitizeModelIDs(hidden[provider])
		if len(ids) == 0 {
			continue
		}
		sort.Strings(ids)
		providers[provider] = modelVisibilityEntry{Hidden: ids}
	}
	return store.WriteJSONAtomic(s.Path, modelVisibilityFile{Version: 1, Providers: providers}, 0o644)
}

// sanitizeModelIDs keeps valid model ids (codec: string(160) and
// the AgentModelId pattern), deduped in first-seen order, capped at
// the codec list bound.
func sanitizeModelIDs(ids []string) []string {
	out := []string{}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !IsValidUsageModel(id) || utf16Len(id) > miscAdminModelVisibilityIDMaxUTF16 {
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
		if len(out) >= miscAdminModelVisibilityListCap {
			break
		}
	}
	return out
}
