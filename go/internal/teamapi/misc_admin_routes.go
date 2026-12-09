// Routes and producers for the misc-admin settings cluster (lane
// misc_admin): model-visibility-v1, model-visibility-kept-v1,
// model-steering-v1, prompt-cache-ttl-v1 (+prompt-cache-ttl-pi-v1),
// context-compaction-sizes-v1 and cache-expiry-compaction-v1. The
// route registration (WithMiscAdminCapabilities) and the gated
// custom-agents / near-wallet seams live in misc_admin_caps.go; the
// preference stores live in misc_admin_store.go.
//
// Wire shapes follow the pinned contracts
// (team-protocol/model-visibility-v1.ts, model-visibility-kept-v1.ts,
// model-steering-v1.ts, prompt-cache-ttl-v1.ts,
// context-compaction-sizes-v1.ts, cache-expiry-compaction-v1.ts)
// and the Bun route files in src/main/team-api/ (route-model-
// visibility.ts, route-prompt-cache-ttl.ts,
// route-cache-expiry-compaction.ts, route-context-compaction-
// sizes.ts, and routeModelSteering in route-agent-admin.ts:386).
//
// Member gating mirrors Bun: the admin/host settings routes are
// Admin (requireAdmin); model-visibility listing/kept and
// model-steering are member routes (no requireAdmin in Bun).
//
// Model producers are seams, because this host has no model catalog
// yet (the fast/speed models seam in agent_settings2.go is nil for
// the same reason): MiscAdminDeps.Models feeds visibility settings
// and the picker behind listing/kept/steering, and
// MiscAdminDeps.SteeringModels feeds steering. While a seam is nil
// the handlers answer the Bun gated 400 (modelVisibilityUnsupported,
// the text both Bun routes throw when their dependency is absent)
// and the capability stays unannounced — announcing it would
// advertise a picker that always fails. The picker projection
// itself is faithful to Bun ModelVisibility.#picker minus the
// release-catalog defaultShown step (ModelReleaseCatalog over the
// opencode models.json cache): that step needs a catalog producer
// this host does not have, so the seam carries each model's
// listing ("new"/"older"/"") precomputed by whoever owns the
// catalog, and the picker applies the Bun hidden/in-use rules on
// top (hidden+in-use = kept, hidden otherwise dropped, older+in-use
// loses its listing). When the catalog lane lands, the coordinator
// computes defaultShown there and either keeps the seam listing or
// extends MiscAdminModel with a release date.
package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
)

// Capability names (the pinned *-v1 contracts).
const (
	ModelVisibilityCapability        = "model-visibility-v1"
	ModelVisibilityKeptCapability    = "model-visibility-kept-v1"
	ModelSteeringCapability          = "model-steering-v1"
	PromptCacheTtlCapability         = "prompt-cache-ttl-v1"
	PromptCacheTtlPICapability       = "prompt-cache-ttl-pi-v1"
	ContextCompactionSizesCapability = "context-compaction-sizes-v1"
	CacheExpiryCompactionCapability  = "cache-expiry-compaction-v1"
	CustomAgentsCapability           = "custom-agents-v1"
	NearWalletCapability             = "near-wallet-v1"
)

// Bun refusal texts (packages/i18n/src/messages/en/error/team.ts and
// error/provider.ts), answered 400 by the gated Bun routes before
// any admin/body check.
const (
	modelVisibilityUnsupportedMessage        = "The model list is not supported by this connection."
	promptCacheTtlUnsupportedMessage         = "The prompt cache time is not supported by this connection."
	contextCompactionSizesUnsupportedMessage = "This connection does not support the compaction size for this provider."
	cacheExpiryCompactionUnsupportedMessage  = "This connection does not support compaction before the cache expires."
	customAgentsUnavailableMessage           = "This server cannot change its custom agents. Update OpenBot on it."
	nearWalletUnsupportedMessage             = "This server cannot open its Vault from here. Update OpenBot on the host."
)

// MiscAdminModel is one catalog model the visibility/steering
// producers need (Bun agents.listModels() rows). Listing is the
// catalog-computed listing ("", "new" or "older"); "kept" is a
// picker output, never a seam input.
type MiscAdminModel struct {
	Provider string
	ID       string
	Name     string
	Listing  string
}

// MiscAdminModelRef is one {provider, id} pair (steering rows and
// in-use rows).
type MiscAdminModelRef struct {
	Provider string
	ID       string
}

// MiscAdminModelsFunc is the model catalog seam (Bun
// ModelVisibility listModels). Nil disables the visibility family:
// handlers answer the gated 400 and nothing is announced.
type MiscAdminModelsFunc func(ctx context.Context) ([]MiscAdminModel, error)

// MiscAdminSteeringModelsFunc is the steering-models seam (Bun
// agentHost.listSteeringModels: catalog rows with steersTurns).
// Nil disables model-steering-v1 the same way.
type MiscAdminSteeringModelsFunc func(ctx context.Context) ([]MiscAdminModelRef, error)

// MiscAdminModelsInUseFunc is the models-in-use seam (Bun
// ModelVisibility modelsInUse over the agent roster: each agent's
// model, usage-limit return, pending runtime and backup models).
// Nil means no model is in use: hidden models drop out of the
// picker and kept is always empty.
type MiscAdminModelsInUseFunc func(ctx context.Context) ([]MiscAdminModelRef, error)

// MiscAdminDeps is everything the misc-admin routes need. Dir is
// userData (the preference files live there under their Bun names);
// with an empty Dir the settings families are not attached (the
// gated custom-agents/near-wallet routes still are). Models,
// SteeringModels and InUse are the producer seams above.
type MiscAdminDeps struct {
	Dir            string
	Models         MiscAdminModelsFunc
	SteeringModels MiscAdminSteeringModelsFunc
	InUse          MiscAdminModelsInUseFunc
}

type miscAdminService struct {
	deps        MiscAdminDeps
	promptTtl   *PromptCacheTtlStore
	cacheExpiry *CacheExpiryCompactionStore
	sizes       *ContextCompactionSizesStore
	visibility  *ModelVisibilityStore
}

func newMiscAdminService(deps MiscAdminDeps) *miscAdminService {
	svc := &miscAdminService{deps: deps}
	if deps.Dir != "" {
		svc.promptTtl = &PromptCacheTtlStore{Path: filepath.Join(deps.Dir, promptCacheTtlPreferenceFile)}
		svc.cacheExpiry = &CacheExpiryCompactionStore{Path: filepath.Join(deps.Dir, cacheExpiryCompactionPreferenceFile)}
		svc.sizes = &ContextCompactionSizesStore{
			Path:   filepath.Join(deps.Dir, contextCompactionSizesPreferenceFile),
			Claude: &ClaudeCompactWindowStore{Path: filepath.Join(deps.Dir, claudeCompactWindowPreferenceFile)},
		}
		svc.visibility = &ModelVisibilityStore{Path: filepath.Join(deps.Dir, modelVisibilityPreferenceFile)}
	}
	return svc
}

// --- sanitizers and the picker -----------------------------------------------

// sanitizeMiscAdminModels projects seam rows onto the wire: a row
// needs a providerRef provider, a valid model id and a name within
// the codec bound (an empty name falls back to the id, the row the
// picker would show); an unknown listing reads as unlisted. Rows
// are deduped on (provider, id), first wins, capped at the codec
// list bound. Entries outside the codec are dropped, never repaired.
func sanitizeMiscAdminModels(models []MiscAdminModel) []MiscAdminModel {
	out := make([]MiscAdminModel, 0, len(models))
	seen := make(map[string]bool, len(models))
	for _, model := range models {
		if !miscAdminProviderRef(model.Provider) || !IsValidUsageModel(model.ID) {
			continue
		}
		name := model.Name
		if name == "" {
			name = model.ID
		}
		if utf16Len(name) > miscAdminModelVisibilityNameMaxUTF16 {
			continue
		}
		key := model.Provider + "\x00" + model.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		listing := ""
		if model.Listing == "new" || model.Listing == "older" {
			listing = model.Listing
		}
		out = append(out, MiscAdminModel{Provider: model.Provider, ID: model.ID, Name: name, Listing: listing})
		if len(out) >= miscAdminModelVisibilityListCap {
			break
		}
	}
	return out
}

// sanitizeMiscAdminRefs projects seam refs onto the wire (valid
// providerRef + model id, deduped, capped).
func sanitizeMiscAdminRefs(refs []MiscAdminModelRef) []MiscAdminModelRef {
	out := make([]MiscAdminModelRef, 0, len(refs))
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		if !miscAdminProviderRef(ref.Provider) || !IsValidUsageModel(ref.ID) {
			continue
		}
		key := ref.Provider + "\x00" + ref.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, ref)
		if len(out) >= miscAdminModelVisibilityListCap {
			break
		}
	}
	return out
}

// miscAdminProviderRef reports whether value is an AgentProviderRef
// (agent-providers.ts: a known provider id or a foreign id matching
// ^[a-z][a-z0-9-]{0,63}$ — every known id also matches the pattern,
// so the pattern alone is the check, IsValidUsageProviderID).
func miscAdminProviderRef(provider string) bool {
	return IsValidUsageProviderID(provider)
}

type miscAdminModelKey struct {
	provider string
	id       string
}

// miscAdminInUseSet reads the in-use seam (nil = empty set).
func (s *miscAdminService) miscAdminInUseSet(ctx context.Context) (map[miscAdminModelKey]bool, error) {
	set := map[miscAdminModelKey]bool{}
	if s.deps.InUse == nil {
		return set, nil
	}
	refs, err := s.deps.InUse(ctx)
	if err != nil {
		return nil, err
	}
	for _, ref := range sanitizeMiscAdminRefs(refs) {
		set[miscAdminModelKey{provider: ref.Provider, id: ref.ID}] = true
	}
	return set, nil
}

// miscAdminPicker applies the Bun #picker hidden/in-use rules (see
// the file header for the catalog defaultShown deferral): a hidden
// model survives only while in use, as listing "kept"; an "older"
// model in use loses its listing; "new" passes through. Order is
// the seam's order. The result is never nil.
func (s *miscAdminService) miscAdminPicker(ctx context.Context, models []MiscAdminModel) ([]MiscAdminModel, error) {
	hidden := s.visibility.LoadHidden()
	inUse, err := s.miscAdminInUseSet(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]MiscAdminModel, 0, len(models))
	for _, model := range models {
		used := inUse[miscAdminModelKey{provider: model.Provider, id: model.ID}]
		if containsString(hidden[model.Provider], model.ID) {
			if !used {
				continue
			}
			model.Listing = "kept"
			out = append(out, model)
			continue
		}
		if model.Listing == "older" && used {
			model.Listing = ""
		}
		out = append(out, model)
	}
	return out, nil
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// miscAdminCatalog reads and sanitizes the models seam. A nil seam
// is the gated state: the named Bun 400.
func (s *miscAdminService) miscAdminCatalog(ctx context.Context) ([]MiscAdminModel, error) {
	if s.deps.Models == nil {
		return nil, errUnsupported(modelVisibilityUnsupportedMessage)
	}
	raw, err := s.deps.Models(ctx)
	if err != nil {
		return nil, err
	}
	return sanitizeMiscAdminModels(raw), nil
}

// miscAdminSettingsSnapshot is Bun ModelVisibility.#settings: the
// provider's catalog rows, the shown ids (all but hidden) and
// whether any hidden entry survives for the provider.
func (s *miscAdminService) miscAdminSettingsSnapshot(provider string, catalog []MiscAdminModel) map[string]any {
	hiddenSet := map[string]bool{}
	for _, id := range s.visibility.LoadHidden()[provider] {
		hiddenSet[id] = true
	}
	models := make([]any, 0)
	shown := make([]string, 0)
	for _, model := range catalog {
		if model.Provider != provider {
			continue
		}
		models = append(models, map[string]any{"id": model.ID, "name": model.Name})
		if !hiddenSet[model.ID] {
			shown = append(shown, model.ID)
		}
	}
	return map[string]any{
		"provider": provider,
		"models":   models,
		"shown":    shown,
		"changed":  len(hiddenSet) > 0,
	}
}

// --- decoders ------------------------------------------------------------------

// decodeMiscAdminProvider extracts and validates a providerRef
// (parseProviderModelVisibilityProvider: "Provider is required.").
func decodeMiscAdminProvider(raw map[string]json.RawMessage) (string, error) {
	provider, err := decodeRawString(raw, "provider")
	if err != nil || !miscAdminProviderRef(provider) {
		return "", errInvalid("Provider is required.")
	}
	return provider, nil
}

// decodeMiscAdminShown extracts the visibility update's shown list:
// null clears (nil result), otherwise a list of at most 10000 valid
// model ids, deduped (parseProviderModelVisibilityChange).
func decodeMiscAdminShown(encoded json.RawMessage) ([]string, bool, error) {
	if string(encoded) == "null" {
		return nil, true, nil
	}
	var ids []string
	if err := json.Unmarshal(encoded, &ids); err != nil || len(ids) > miscAdminModelVisibilityListCap {
		return nil, false, errInvalid("Invalid model list.")
	}
	for _, id := range ids {
		if !IsValidUsageModel(id) {
			return nil, false, errInvalid("Invalid model list.")
		}
	}
	return sanitizeModelIDs(ids), false, nil
}

// --- prompt-cache-ttl-v1 -------------------------------------------------------

// promptCacheTtlGet serves POST /v1/admin/host/prompt-cache-ttl {} ->
// {ttl}.
func (s *miscAdminService) promptCacheTtlGet(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.promptTtl.Snapshot()}, nil
}

// promptCacheTtlUpdate serves POST /v1/admin/host/prompt-cache-ttl/update
// {ttl} -> {ttl}. Any non-choice ttl answers the Bun 400
// ("Prompt cache time is required.").
func (s *miscAdminService) promptCacheTtlUpdate(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "ttl")
	if err != nil {
		return Result{}, err
	}
	ttl, err := decodeRawString(raw, "ttl")
	if err != nil || !IsValidPromptCacheTtl(ttl) {
		return Result{}, errInvalid("Prompt cache time is required.")
	}
	if err := s.promptTtl.Set(ttl); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.promptTtl.Snapshot()}, nil
}

// --- cache-expiry-compaction-v1 -------------------------------------------------

// cacheExpiryGet serves POST /v1/admin/host/cache-expiry-compaction
// {} -> {enabled}.
func (s *miscAdminService) cacheExpiryGet(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.cacheExpiry.Snapshot()}, nil
}

// cacheExpiryUpdate serves POST
// /v1/admin/host/cache-expiry-compaction/update {enabled} ->
// {enabled}.
func (s *miscAdminService) cacheExpiryUpdate(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "enabled")
	if err != nil {
		return Result{}, err
	}
	enabled, err := decodeBoolField(raw, "enabled")
	if err != nil {
		return Result{}, err
	}
	if err := s.cacheExpiry.Set(enabled); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.cacheExpiry.Snapshot()}, nil
}

// --- context-compaction-sizes-v1 --------------------------------------------------

// contextCompactionSizesGet serves POST
// /v1/admin/host/context-compaction-sizes {} -> {sizes}.
func (s *miscAdminService) contextCompactionSizesGet(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.sizes.Snapshot()}, nil
}

// contextCompactionSizesUpdate serves POST
// /v1/admin/host/context-compaction-sizes/update {provider, tokens}
// -> {sizes}. Any decode failure answers the Bun route's 400 text.
func (s *miscAdminService) contextCompactionSizesUpdate(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "provider", "tokens")
	if err != nil {
		return Result{}, err
	}
	provider, err := decodeRawString(raw, "provider")
	if err != nil || !IsValidCompactionSizeProvider(provider) {
		return Result{}, errInvalid(contextCompactionSizesUnsupportedMessage)
	}
	tokens, err := decodeHostAdminBoundedInt(raw["tokens"], miscAdminCompactionTokensMin, miscAdminCompactionTokensMax, contextCompactionSizesUnsupportedMessage)
	if err != nil {
		return Result{}, err
	}
	if err := s.sizes.Set(provider, tokens); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.sizes.Snapshot()}, nil
}

// --- model-visibility-v1 ---------------------------------------------------------

// modelVisibilitySettings serves POST /v1/admin/host/model-visibility
// {provider} -> {provider, models, shown, changed}.
func (s *miscAdminService) modelVisibilitySettings(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "provider")
	if err != nil {
		return Result{}, err
	}
	provider, err := decodeMiscAdminProvider(raw)
	if err != nil {
		return Result{}, err
	}
	catalog, err := s.miscAdminCatalog(ctx)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.miscAdminSettingsSnapshot(provider, catalog)}, nil
}

// modelVisibilityUpdate serves POST
// /v1/admin/host/model-visibility/update {provider, shown} ->
// snapshot. shown null clears the provider's hidden set; otherwise
// hidden = (previously hidden ids no longer listed) union (listed
// not shown), Bun #set exactly.
func (s *miscAdminService) modelVisibilityUpdate(ctx context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "provider", "shown")
	if err != nil {
		return Result{}, err
	}
	provider, err := decodeMiscAdminProvider(raw)
	if err != nil {
		return Result{}, err
	}
	shown, clear, err := decodeMiscAdminShown(raw["shown"])
	if err != nil {
		return Result{}, err
	}
	catalog, err := s.miscAdminCatalog(ctx)
	if err != nil {
		return Result{}, err
	}
	hidden := s.visibility.LoadHidden()
	if clear {
		delete(hidden, provider)
	} else {
		listed := map[string]bool{}
		for _, model := range catalog {
			if model.Provider == provider {
				listed[model.ID] = true
			}
		}
		on := map[string]bool{}
		for _, id := range shown {
			on[id] = true
		}
		next := map[string]bool{}
		for _, id := range hidden[provider] {
			if !listed[id] {
				next[id] = true
			}
		}
		for id := range listed {
			if !on[id] {
				next[id] = true
			}
		}
		if len(next) > 0 {
			ids := make([]string, 0, len(next))
			for id := range next {
				ids = append(ids, id)
			}
			hidden[provider] = ids
		} else {
			delete(hidden, provider)
		}
	}
	if err := s.visibility.SaveHidden(hidden); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: s.miscAdminSettingsSnapshot(provider, catalog)}, nil
}

// modelVisibilityListing serves POST /v1/model-visibility/listing {}
// -> {models: [{provider, id, listing}]}: the picker rows carrying
// a "new"/"older" listing (Bun listings()).
func (s *miscAdminService) modelVisibilityListing(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	catalog, err := s.miscAdminCatalog(ctx)
	if err != nil {
		return Result{}, err
	}
	picked, err := s.miscAdminPicker(ctx, catalog)
	if err != nil {
		return Result{}, err
	}
	models := make([]any, 0)
	for _, model := range picked {
		if model.Listing == "new" || model.Listing == "older" {
			models = append(models, map[string]any{"provider": model.Provider, "id": model.ID, "listing": model.Listing})
		}
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"models": models}}, nil
}

// modelVisibilityKept serves POST /v1/model-visibility/kept {} ->
// {models: [{provider, id}]}: hidden models kept alive by in-use
// agents (Bun kept()).
func (s *miscAdminService) modelVisibilityKept(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	catalog, err := s.miscAdminCatalog(ctx)
	if err != nil {
		return Result{}, err
	}
	picked, err := s.miscAdminPicker(ctx, catalog)
	if err != nil {
		return Result{}, err
	}
	models := make([]any, 0)
	for _, model := range picked {
		if model.Listing == "kept" {
			models = append(models, map[string]any{"provider": model.Provider, "id": model.ID})
		}
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"models": models}}, nil
}

// --- model-steering-v1 -----------------------------------------------------------

// modelSteeringList serves POST /v1/model-steering/list {} ->
// {models: [{provider, id}]}: the steering seam through the picker
// (Bun routeModelSteering). A nil steering seam answers the same
// gated 400 as a nil catalog seam.
func (s *miscAdminService) modelSteeringList(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	if s.deps.SteeringModels == nil {
		return Result{}, errUnsupported(modelVisibilityUnsupportedMessage)
	}
	// The route is only attached with a Dir, so the visibility
	// store the picker reads is always present here.
	raw, err := s.deps.SteeringModels(ctx)
	if err != nil {
		return Result{}, err
	}
	refs := sanitizeMiscAdminRefs(raw)
	models := make([]MiscAdminModel, 0, len(refs))
	for _, ref := range refs {
		models = append(models, MiscAdminModel{Provider: ref.Provider, ID: ref.ID})
	}
	picked, err := s.miscAdminPicker(ctx, models)
	if err != nil {
		return Result{}, err
	}
	out := make([]any, 0, len(picked))
	for _, model := range picked {
		out = append(out, map[string]any{"provider": model.Provider, "id": model.ID})
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"models": out}}, nil
}
