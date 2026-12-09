// Agent admin final capabilities (lane agent_admin_final): real
// producers for the five capabilities the parity inventory still
// listed MISSING — agent-turn-retry-v1, agent-usage-limit-v1,
// agent-profile-generation, agent-duplication and
// agent-publish-v1 — plus the consolidated attach
// WithAgentAdminFinalCapabilities. Entry point follows the
// established With* pattern: ensure the manifest def
// idempotently, upsert the routes this lane owns or upgrades, and
// announce ONLY with route + real producer + hermetic test.
//
// Per-capability state at the fork pin (5221b9a222; contracts in
// packages/contracts/src/team-protocol/{agent-turn-retry-v1,
// agent-usage-limit-v1,agent-publish-v1}.ts, ipc-agent-profile.ts,
// team-api-routes.ts) and in this host:
//
//   - agent-turn-retry-v1: routes live in turn_retry.go behind the
//     TurnRetryDriver seam (the daemon wires nil). This lane ships
//     the producer (AgentAdminFinalRetryDriver): it recovers the
//     failed turn's prompt from the projection (the user message
//     of the turn, with no completed assistant answer and the
//     turn no longer active on its thread), optionally applies
//     the /model override to the agent (the switcher below,
//     reasoning effort preserved), and re-runs the prompt through
//     the starter seam (the daemon closes it over
//     turns.Driver.StartTurn — non-blocking, like the Bun
//     requeue). A turn with nothing failed to re-run answers
//     ErrRetryUnavailable, never a fabricated fresh message.
//   - agent-usage-limit-v1: routes live in
//     agent_settings_routes.go behind the AgentUsageLimitSwitcher
//     seam. This lane ships the producer
//     (AgentAdminFinalModelSwitcher): it writes
//     provider/model/reasoningEffort/providerAccountId into the
//     agent's agent_json plus the model column the turn driver
//     reads every turn (SQLStore.AgentModel → SetModel), so the
//     switch is effective on the next turn. The list snapshot
//     stays the honest empty one: this host has no usage-gate
//     producer, so there are never holds to report; a snapshot
//     func may still be passed in deps when one lands.
//   - agent-profile-generation: POST /v1/agents/profile/generate
//     and /save (team-api-routes.ts agents.generateProfile/
//     saveProfile; shapes ipc-agent-profile.ts). Neither route
//     existed. This lane adds both: generate decodes the Bun
//     input, calls the model seam (the daemon closes it over
//     turns.Driver.PromptToolless — ephemeral, tool-less, nothing
//     persisted) under a single-flight gate (the Bun
//     profileGenerationBusy), and strictly decodes the returned
//     AgentProfileDraft; save persists the reviewed draft (create
//     through AgentCreateStore, or update the profile fields of
//     an existing agent), dedupes by operationId, assigns the
//     sidebar layout best-effort and answers {agent, layout}.
//     Announced only with BOTH producers wired (the Bun route
//     gates the pair on the capability).
//   - agent-duplication: route live in agent_tail_caps.go behind
//     the AgentTailDuplicator seam. This lane ships the producer
//     (AgentAdminFinalDuplicator): workspace copy under
//     AgentsRoot, name uniquification against the roster,
//     profile insert through AgentCreateStore with the source's
//     provider/model/effort/avatar, layout assign + snapshot,
//     operation dedupe through the create registry. Copy
//     failures roll the workspace back and answer the Bun
//     duplication-failed 409.
//   - agent-publish-v1: routes live in extras behind Publisher;
//     the gated adapter from lane agent_marketplace already
//     exists (AgentMarketplacePublisher over RemotePublish
//     funcs). There is still NO remote marketplace source in
//     this host (the account client exposes no authorized
//     agent-template request), so this lane only passes the
//     coordinator's remote funcs through and re-decides the
//     existing announce gate. Without funcs it stays gated and
//     unannounced — no local shareUrl is fabricated.
//
// Announce rule (repo invariant): a capability is announced only
// when its routes exist (handler non-nil) and its producer is
// real. Call WithAgentAdminFinalCapabilities once at startup
// AFTER AddAdminRoutes and the attaches that own the routes it
// upgrades (WithAgentTailCapabilities, WithAnnounceAuditCapabilities,
// the agent_marketplace wiring, WithAgentCreateCapabilities) —
// this attach runs last and its handler replacements win. It
// returns the capability names it announced, for the daemon to
// log. Idempotent: a second call re-decides the same gates.
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

// Route paths this lane owns (team-api-routes.ts).
const (
	AgentAdminFinalProfileGenerateRoute = "/v1/agents/profile/generate"
	AgentAdminFinalProfileSaveRoute     = "/v1/agents/profile/save"
)

// Unsupported / failure texts (fork i18n error.team/error.agent at
// the pin; the host-side unsupported text follows the import-v2
// precedent).
const (
	agentAdminFinalProfileUnsupportedClient = "Profile generation is not supported by this client."
	agentAdminFinalProfileUnsupportedHost   = "profile generation is not supported by this host"
	agentAdminFinalProfileInvalidDraft      = "The generated profile is invalid. Try revising your prompt."
	agentAdminFinalProfileGenerateInvalid   = "Provide a valid profile prompt and draft."
	agentAdminFinalProfileSaveInvalid       = "Provide a valid reviewed profile and initial message."
)

// agentAdminFinalTitleMaxUTF16 is INPUT_LIMITS.agentTitle.
const agentAdminFinalTitleMaxUTF16 = 120

// agentAdminFinalIdentifierMaxUTF16 is INPUT_LIMITS.identifier,
// the isIdentifier bound (ipc-bounded-values.ts).
const agentAdminFinalIdentifierMaxUTF16 = 128

// agentAdminFinalUUIDv4Pattern is UUID_V4_PATTERN (validation.ts).
var agentAdminFinalUUIDv4Pattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// ---------------------------------------------------------------------
// Store seam + *SQLStore verbs (new methods, this file only)
// ---------------------------------------------------------------------

// AgentAdminFinalStore is the persistence surface the producers in
// this file need: the creation store plus the model/profile/
// failed-turn verbs below. *SQLStore implements it; tests may
// substitute a fake. A typed-nil *SQLStore reads as absent.
type AgentAdminFinalStore interface {
	AgentCreateStore
	// AgentAdminFinalSetModel writes the runtime model fields:
	// provider/model always, reasoningEffort when non-empty (empty
	// preserves the stored effort — the retry/model precedent),
	// providerAccountId when non-nil (nil leaves the stored value).
	AgentAdminFinalSetModel(ctx context.Context, agentID, provider, model, effort string, account *string) error
	// AgentAdminFinalFailedTurn recovers the re-runnable prompt of
	// a failed turn: the user message persisted for turnID on a
	// thread of agentID, when the turn has no completed assistant
	// answer and is no longer the thread's active turn.
	AgentAdminFinalFailedTurn(ctx context.Context, agentID, turnID string) (threadID, text string, found bool, err error)
	// AgentAdminFinalSetProfile writes the draft profile fields
	// (name/title/description/avatarSeed/avatarHue) of an agent.
	AgentAdminFinalSetProfile(ctx context.Context, agentID string, draft AgentAdminFinalProfileDraft) error
	// AgentAdminFinalNames lists the roster names (the duplicate
	// uniquifier input).
	AgentAdminFinalNames(ctx context.Context) ([]string, error)
}

// agentAdminFinalIsNil reports whether v is nil or a typed nil
// pointer/map/etc. (the agent_create_attach_wiring precedent).
func agentAdminFinalIsNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func, reflect.Chan:
		return rv.IsNil()
	}
	return false
}

// AgentAdminFinalSetModel implements the switcher write over
// agent_json + the model column. Unknown agent answers
// ErrAgentNotFound.
func (s *SQLStore) AgentAdminFinalSetModel(ctx context.Context, agentID, provider, model, effort string, account *string) error {
	if s == nil || s.db == nil {
		return errUnsupported("agent model store unavailable")
	}
	rows, err := s.db.Query(ctx,
		"SELECT agent_json FROM projection_agents WHERE agent_id = ? LIMIT 1", agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return ErrAgentNotFound
		}
		return err
	}
	if len(rows) == 0 {
		return ErrAgentNotFound
	}
	agent := map[string]json.RawMessage{}
	if raw := rowString(rows[0], "agent_json"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &agent); err != nil {
			return err
		}
	}
	set := func(key, value string) error {
		encoded, err := json.Marshal(value)
		if err != nil {
			return err
		}
		agent[key] = encoded
		return nil
	}
	if err := set("provider", provider); err != nil {
		return err
	}
	if err := set("model", model); err != nil {
		return err
	}
	if effort != "" {
		if err := set("reasoningEffort", effort); err != nil {
			return err
		}
	}
	if account != nil {
		if err := set("providerAccountId", *account); err != nil {
			return err
		}
	}
	encoded, err := json.Marshal(agent)
	if err != nil {
		return err
	}
	res, err := s.db.Exec(ctx,
		"UPDATE projection_agents SET agent_json = ?, model = ?, updated_at = ? WHERE agent_id = ?",
		string(encoded), model, nowRFC3339Millis(), agentID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrAgentNotFound
	}
	return nil
}

// AgentAdminFinalFailedTurn implements the failed-turn lookup.
// A missing projection table reads as not found (the ListMessages
// precedent); a user message whose text cannot be recovered is
// also not found — there is nothing honest to re-run.
func (s *SQLStore) AgentAdminFinalFailedTurn(ctx context.Context, agentID, turnID string) (string, string, bool, error) {
	if s == nil || s.db == nil {
		return "", "", false, errUnsupported("agent model store unavailable")
	}
	rows, err := s.db.Query(ctx,
		`SELECT m.thread_id, m.message_json FROM projection_thread_messages m
		   JOIN projection_threads t ON t.thread_id = m.thread_id
		  WHERE m.turn_id = ? AND m.author = 'user' AND t.agent_id = ?
		  ORDER BY m.ordinal ASC LIMIT 1`, turnID, agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return "", "", false, nil
		}
		return "", "", false, err
	}
	if len(rows) == 0 {
		return "", "", false, nil
	}
	threadID := rowString(rows[0], "thread_id")
	// A completed assistant answer means the turn did not fail.
	answered, err := s.db.Query(ctx,
		`SELECT COUNT(*) AS n FROM projection_thread_messages
		  WHERE turn_id = ? AND author = 'assistant' AND status = 'completed'`, turnID)
	if err != nil {
		if isNoSuchTable(err) {
			return "", "", false, nil
		}
		return "", "", false, err
	}
	if len(answered) > 0 {
		if n := rowInt(answered[0], "n"); n > 0 {
			return "", "", false, nil
		}
	}
	// Still the thread's active turn means still running: a retry
	// must not double-run it.
	active, err := s.db.Query(ctx,
		"SELECT active_turn_id FROM projection_threads WHERE thread_id = ? LIMIT 1", threadID)
	if err != nil {
		if isNoSuchTable(err) {
			return "", "", false, nil
		}
		return "", "", false, err
	}
	if len(active) > 0 && rowString(active[0], "active_turn_id") == turnID {
		return "", "", false, nil
	}
	var msg struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(rowString(rows[0], "message_json")), &msg); err != nil || msg.Text == "" {
		return "", "", false, nil
	}
	return threadID, msg.Text, true, nil
}

// AgentAdminFinalSetProfile implements the profile-save update
// over agent_json. Unknown agent answers ErrAgentNotFound.
func (s *SQLStore) AgentAdminFinalSetProfile(ctx context.Context, agentID string, draft AgentAdminFinalProfileDraft) error {
	if s == nil || s.db == nil {
		return errUnsupported("agent profile store unavailable")
	}
	rows, err := s.db.Query(ctx,
		"SELECT agent_json FROM projection_agents WHERE agent_id = ? LIMIT 1", agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return ErrAgentNotFound
		}
		return err
	}
	if len(rows) == 0 {
		return ErrAgentNotFound
	}
	agent := map[string]json.RawMessage{}
	if raw := rowString(rows[0], "agent_json"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &agent); err != nil {
			return err
		}
	}
	set := func(key string, value any) error {
		encoded, err := json.Marshal(value)
		if err != nil {
			return err
		}
		agent[key] = encoded
		return nil
	}
	if err := set("name", draft.Name); err != nil {
		return err
	}
	if err := set("title", draft.Title); err != nil {
		return err
	}
	if err := set("description", draft.Description); err != nil {
		return err
	}
	if err := set("avatarSeed", draft.AvatarSeed); err != nil {
		return err
	}
	if draft.AvatarHue == nil {
		agent["avatarHue"] = json.RawMessage("null")
	} else if err := set("avatarHue", *draft.AvatarHue); err != nil {
		return err
	}
	encoded, err := json.Marshal(agent)
	if err != nil {
		return err
	}
	res, err := s.db.Exec(ctx,
		"UPDATE projection_agents SET agent_json = ?, updated_at = ? WHERE agent_id = ?",
		string(encoded), nowRFC3339Millis(), agentID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrAgentNotFound
	}
	return nil
}

// AgentAdminFinalNames lists the roster names. A missing table
// reads as an empty roster.
func (s *SQLStore) AgentAdminFinalNames(ctx context.Context) ([]string, error) {
	if s == nil || s.db == nil {
		return nil, errUnsupported("agent roster store unavailable")
	}
	rows, err := s.db.Query(ctx,
		"SELECT agent_json FROM projection_agents ORDER BY sort_order ASC, agent_id ASC")
	if err != nil {
		if isNoSuchTable(err) {
			return nil, nil
		}
		return nil, err
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		var head struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal([]byte(rowString(row, "agent_json")), &head); err == nil && head.Name != "" {
			names = append(names, head.Name)
		}
	}
	return names, nil
}

// ---------------------------------------------------------------------
// Model switcher (agent-usage-limit-v1) + retry model application
// ---------------------------------------------------------------------

// AgentAdminFinalModelSwitcher is the real usage-limit switcher:
// it applies the model choice to the agent row (the same write
// the retry/model form needs, effort preserved there).
type AgentAdminFinalModelSwitcher struct {
	Store AgentAdminFinalStore
}

var _ AgentUsageLimitSwitcher = (*AgentAdminFinalModelSwitcher)(nil)

// NewAgentAdminFinalModelSwitcher builds the switcher; a nil (or
// typed-nil) store builds nil so nothing is announced on a
// producer that does not exist.
func NewAgentAdminFinalModelSwitcher(store AgentAdminFinalStore) *AgentAdminFinalModelSwitcher {
	if agentAdminFinalIsNil(store) {
		return nil
	}
	return &AgentAdminFinalModelSwitcher{Store: store}
}

// SwitchAgentUsageLimit implements AgentUsageLimitSwitcher.
func (s *AgentAdminFinalModelSwitcher) SwitchAgentUsageLimit(ctx context.Context, req AgentUsageLimitSwitchRequest) error {
	if s == nil || agentAdminFinalIsNil(s.Store) {
		return errUnsupported("agent usage limit switching is not available on this host")
	}
	return s.Store.AgentAdminFinalSetModel(ctx, req.AgentID, req.Provider, req.Model, req.ReasoningEffort, req.ProviderAccountID)
}

// ApplyRetryModel applies a retry model override, preserving the
// agent's stored reasoning effort (the Bun rule: the override
// carries no effort; the agent's effort survives when the new
// model supports it — this host applies models at turn start and
// a refused effort surfaces as a turn failure, never silently).
func (s *AgentAdminFinalModelSwitcher) ApplyRetryModel(ctx context.Context, agentID string, choice *RetryModelChoice) error {
	if s == nil || agentAdminFinalIsNil(s.Store) || choice == nil {
		return errUnsupported("agent usage limit switching is not available on this host")
	}
	return s.Store.AgentAdminFinalSetModel(ctx, agentID, choice.Provider, choice.Model, "", choice.ProviderAccountID)
}

// ---------------------------------------------------------------------
// Turn-retry driver (agent-turn-retry-v1)
// ---------------------------------------------------------------------

// AgentAdminFinalTurnStarter starts one turn without blocking on
// its completion (the requeue). The daemon closes it over
// turns.Driver.StartTurn — internal/teamapi cannot import
// internal/turns (the driver imports this package), so the
// concrete driver is named only at the coordinator's call site.
type AgentAdminFinalTurnStarter func(ctx context.Context, agentID, threadID, text string) error

// AgentAdminFinalRetryDeps bundles the retry producer inputs.
type AgentAdminFinalRetryDeps struct {
	Store     AgentAdminFinalStore
	Switcher  *AgentAdminFinalModelSwitcher // nil derives from Store
	StartTurn AgentAdminFinalTurnStarter
	// ModelAvailable, when set, refuses a retry model the host
	// does not offer (ErrRetryModelUnavailable). Nil applies the
	// codec-validated choice directly (this host has no model
	// catalogue producer; a refused model surfaces at turn start).
	ModelAvailable func(provider, model string) bool
}

// AgentAdminFinalRetryDriver is the TurnRetryDriver producer:
// failed-turn lookup → optional model apply → starter re-run.
type AgentAdminFinalRetryDriver struct {
	store          AgentAdminFinalStore
	switcher       *AgentAdminFinalModelSwitcher
	startTurn      AgentAdminFinalTurnStarter
	modelAvailable func(provider, model string) bool
}

var _ TurnRetryDriver = (*AgentAdminFinalRetryDriver)(nil)

// NewAgentAdminFinalRetryDriver builds the driver; a nil store
// or a nil starter builds nil (no producer is fabricated).
func NewAgentAdminFinalRetryDriver(deps AgentAdminFinalRetryDeps) *AgentAdminFinalRetryDriver {
	if agentAdminFinalIsNil(deps.Store) || deps.StartTurn == nil {
		return nil
	}
	switcher := deps.Switcher
	if switcher == nil {
		switcher = NewAgentAdminFinalModelSwitcher(deps.Store)
	}
	return &AgentAdminFinalRetryDriver{
		store:          deps.Store,
		switcher:       switcher,
		startTurn:      deps.StartTurn,
		modelAvailable: deps.ModelAvailable,
	}
}

// RetryTurn implements TurnRetryDriver.
func (d *AgentAdminFinalRetryDriver) RetryTurn(ctx context.Context, agentID, turnID string, model *RetryModelChoice) error {
	if d == nil {
		return ErrRetryUnavailable
	}
	threadID, text, found, err := d.store.AgentAdminFinalFailedTurn(ctx, agentID, turnID)
	if err != nil {
		return err
	}
	if !found {
		return ErrRetryUnavailable
	}
	if model != nil {
		if d.modelAvailable != nil && !d.modelAvailable(model.Provider, model.Model) {
			return ErrRetryModelUnavailable
		}
		if err := d.switcher.ApplyRetryModel(ctx, agentID, model); err != nil {
			return err
		}
	}
	return d.startTurn(ctx, agentID, threadID, text)
}

// ---------------------------------------------------------------------
// Profile draft shapes + pure decoders (ipc-agent-profile.ts)
// ---------------------------------------------------------------------

// AgentAdminFinalProfileDraft is AgentProfileDraft.
type AgentAdminFinalProfileDraft struct {
	Name        string  `json:"name"`
	Title       string  `json:"title"`
	Description string  `json:"description"`
	AvatarSeed  string  `json:"avatarSeed"`
	AvatarHue   *int64  `json:"avatarHue"`
	SectionID   *string `json:"sectionId"`
}

// agentAdminFinalIsIdentifier is isIdentifier: a bounded string
// (128 UTF-16 units), non-empty. No charset gate (the Bun rule).
func agentAdminFinalIsIdentifier(value string) bool {
	return value != "" && utf16Len(value) <= agentAdminFinalIdentifierMaxUTF16
}

// agentAdminFinalProfileObject decodes a JSON object body; any
// other shape is an error carrying errText.
func agentAdminFinalProfileObject(body json.RawMessage, errText string) (map[string]json.RawMessage, error) {
	var raw map[string]json.RawMessage
	if len(body) == 0 || json.Unmarshal(body, &raw) != nil || raw == nil {
		return nil, errInvalid(errText)
	}
	return raw, nil
}

// agentAdminFinalDraftField reads one required string field of a
// draft object (present-but-non-string is invalid).
func agentAdminFinalDraftField(raw map[string]json.RawMessage, key string) (string, bool) {
	encoded, present := raw[key]
	if !present || len(encoded) == 0 || encoded[0] != '"' {
		return "", false
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return "", false
	}
	return value, true
}

// agentAdminFinalBoundedDraftFields validates the bounded half of
// isBoundedProfileDraft over already-decoded field values.
func agentAdminFinalBoundedDraftFields(name, title, description, seed string, hue *int64, section *string) bool {
	if utf16Len(name) > agentCreateNameMaxUTF16 || utf16Len(title) > agentAdminFinalTitleMaxUTF16 ||
		utf16Len(description) > agentCreateDescriptionMaxUTF16 {
		return false
	}
	if !agentCreateAvatarSeedPattern.MatchString(seed) {
		return false
	}
	if hue != nil && !agentCreateAvatarHues[*hue] {
		return false
	}
	if section != nil && !agentAdminFinalIsIdentifier(*section) {
		return false
	}
	return true
}

// agentAdminFinalDecodeDraftObject decodes one AgentProfileDraft
// object. full applies the isAgentProfileDraft half (name and
// description non-empty once trimmed); bounded-only is the
// isBoundedProfileDraft half used for the generate input's
// optional draft. Hue/sectionId keys must be present (null
// allowed) — a missing key fails the Bun validators too.
func agentAdminFinalDecodeDraftObject(raw map[string]json.RawMessage, full bool) (AgentAdminFinalProfileDraft, bool) {
	name, okName := agentAdminFinalDraftField(raw, "name")
	title, okTitle := agentAdminFinalDraftField(raw, "title")
	description, okDesc := agentAdminFinalDraftField(raw, "description")
	seed, okSeed := agentAdminFinalDraftField(raw, "avatarSeed")
	hueRaw, huePresent := raw["avatarHue"]
	sectionRaw, sectionPresent := raw["sectionId"]
	if !okName || !okTitle || !okDesc || !okSeed || !huePresent || !sectionPresent {
		return AgentAdminFinalProfileDraft{}, false
	}
	var hue *int64
	if string(hueRaw) != "null" {
		var num float64
		if err := json.Unmarshal(hueRaw, &num); err != nil || num != float64(int64(num)) || !agentCreateAvatarHues[int64(num)] {
			return AgentAdminFinalProfileDraft{}, false
		}
		value := int64(num)
		hue = &value
	}
	var section *string
	if string(sectionRaw) != "null" {
		value, ok := agentAdminFinalDraftField(raw, "sectionId")
		if !ok || !agentAdminFinalIsIdentifier(value) {
			return AgentAdminFinalProfileDraft{}, false
		}
		section = &value
	}
	if !agentAdminFinalBoundedDraftFields(name, title, description, seed, hue, section) {
		return AgentAdminFinalProfileDraft{}, false
	}
	draft := AgentAdminFinalProfileDraft{
		Name: name, Title: title, Description: description,
		AvatarSeed: seed, AvatarHue: hue, SectionID: section,
	}
	if full {
		if strings.TrimSpace(draft.Name) == "" || strings.TrimSpace(draft.Description) == "" {
			return AgentAdminFinalProfileDraft{}, false
		}
	}
	return draft, true
}

// AgentAdminFinalDecodeProfileDraft mirrors
// decodeAgentProfileDraft: the full draft, name/title/
// description trimmed. Any failure answers the Bun text.
func AgentAdminFinalDecodeProfileDraft(body json.RawMessage) (AgentAdminFinalProfileDraft, error) {
	raw, err := agentAdminFinalProfileObject(body, agentAdminFinalProfileInvalidDraft)
	if err != nil {
		return AgentAdminFinalProfileDraft{}, err
	}
	draft, ok := agentAdminFinalDecodeDraftObject(raw, true)
	if !ok {
		return AgentAdminFinalProfileDraft{}, errInvalid(agentAdminFinalProfileInvalidDraft)
	}
	draft.Name = strings.TrimSpace(draft.Name)
	draft.Title = strings.TrimSpace(draft.Title)
	draft.Description = strings.TrimSpace(draft.Description)
	return draft, nil
}

// AgentAdminFinalGenerateProfileInput is GenerateAgentProfileInput
// after parseGenerateAgentProfile (prompt trimmed).
type AgentAdminFinalGenerateProfileInput struct {
	Prompt  string
	AgentID string // "" when absent
	Draft   *AgentAdminFinalProfileDraft
}

// AgentAdminFinalParseGenerateProfile mirrors
// parseGenerateAgentProfile: prompt bounded (100_000 UTF-16) and
// non-blank once trimmed (the trimmed value propagates), agentId
// an identifier when present, draft bounded-only when present.
// Unknown keys are tolerated, like the Bun parser.
func AgentAdminFinalParseGenerateProfile(body json.RawMessage) (AgentAdminFinalGenerateProfileInput, error) {
	fail := func() (AgentAdminFinalGenerateProfileInput, error) {
		return AgentAdminFinalGenerateProfileInput{}, errInvalid(agentAdminFinalProfileGenerateInvalid)
	}
	raw, err := agentAdminFinalProfileObject(body, agentAdminFinalProfileGenerateInvalid)
	if err != nil {
		return fail()
	}
	prompt, ok := agentAdminFinalDraftField(raw, "prompt")
	if !ok || utf16Len(prompt) > agentCreateMessageMaxUTF16 || strings.TrimSpace(prompt) == "" {
		return fail()
	}
	in := AgentAdminFinalGenerateProfileInput{Prompt: strings.TrimSpace(prompt)}
	if encoded, present := raw["agentId"]; present {
		var agentID string
		if len(encoded) == 0 || encoded[0] != '"' || json.Unmarshal(encoded, &agentID) != nil || !agentAdminFinalIsIdentifier(agentID) {
			return fail()
		}
		in.AgentID = agentID
	}
	if encoded, present := raw["draft"]; present {
		var draftRaw map[string]json.RawMessage
		if json.Unmarshal(encoded, &draftRaw) != nil || draftRaw == nil {
			return fail()
		}
		draft, ok := agentAdminFinalDecodeDraftObject(draftRaw, false)
		if !ok {
			return fail()
		}
		in.Draft = &draft
	}
	return in, nil
}

// AgentAdminFinalSaveProfileInput is SaveAgentProfileInput after
// parseSaveAgentProfile (draft decoded/trimmed).
type AgentAdminFinalSaveProfileInput struct {
	OperationID    string
	AgentID        string // "" when absent
	Draft          AgentAdminFinalProfileDraft
	InitialMessage string // "" when absent
}

// AgentAdminFinalParseSaveProfile mirrors parseSaveAgentProfile:
// operationId bounded (36) + uuid v4, draft the full profile
// draft, agentId an identifier when present, initialMessage
// bounded when present, and an initial message is required when
// no agentId is given. Every failure answers the one Bun text.
func AgentAdminFinalParseSaveProfile(body json.RawMessage) (AgentAdminFinalSaveProfileInput, error) {
	fail := func() (AgentAdminFinalSaveProfileInput, error) {
		return AgentAdminFinalSaveProfileInput{}, errInvalid(agentAdminFinalProfileSaveInvalid)
	}
	raw, err := agentAdminFinalProfileObject(body, agentAdminFinalProfileSaveInvalid)
	if err != nil {
		return fail()
	}
	operationID, ok := agentAdminFinalDraftField(raw, "operationId")
	if !ok || utf16Len(operationID) > 36 || !agentAdminFinalUUIDv4Pattern.MatchString(operationID) {
		return fail()
	}
	draftEnc, present := raw["draft"]
	if !present {
		return fail()
	}
	draft, err := AgentAdminFinalDecodeProfileDraft(draftEnc)
	if err != nil {
		return fail()
	}
	in := AgentAdminFinalSaveProfileInput{OperationID: operationID, Draft: draft}
	if encoded, present := raw["agentId"]; present {
		var agentID string
		if len(encoded) == 0 || encoded[0] != '"' || json.Unmarshal(encoded, &agentID) != nil || !agentAdminFinalIsIdentifier(agentID) {
			return fail()
		}
		in.AgentID = agentID
	}
	if encoded, present := raw["initialMessage"]; present {
		var message string
		if len(encoded) == 0 || encoded[0] != '"' || json.Unmarshal(encoded, &message) != nil || utf16Len(message) > agentCreateMessageMaxUTF16 {
			return fail()
		}
		in.InitialMessage = message
	}
	if in.AgentID == "" && strings.TrimSpace(in.InitialMessage) == "" {
		return fail()
	}
	return in, nil
}

// ---------------------------------------------------------------------
// Profile generation (model seam)
// ---------------------------------------------------------------------

// AgentAdminFinalProfileModel is the one-shot text model seam
// behind profile generation. The daemon closes it over
// turns.Driver.PromptToolless (ephemeral session, tool-less
// instruction, nothing persisted); tests substitute a fake.
type AgentAdminFinalProfileModel func(ctx context.Context, system, prompt string) (string, error)

// ErrAgentAdminFinalProfileBusy marks a generation refused
// because one is already running (Bun
// error.agent.profileGenerationBusy).
var ErrAgentAdminFinalProfileBusy = &Error{Code: "profile_generation_busy", Message: "Profile generation is busy. Try again shortly.", Status: http.StatusConflict}

// agentAdminFinalProfileSystem is the generation instruction.
// The Bun prompt lives in the desktop profile-generation module
// (not in the pinned fork), so this host authors its own: strict
// JSON-only output in the AgentProfileDraft shape.
const agentAdminFinalProfileSystem = "You generate an AI assistant profile draft from the user's description. " +
	"Reply with ONLY a JSON object (no prose, no code fences) with exactly these keys: " +
	"name (short name, required), title (short role/title, may be empty), " +
	"description (what the assistant does, required), avatarSeed (lowercase letters, digits, colons or dashes, 1-128 chars), " +
	"avatarHue (one of 0, 30, 55, 100, 150, 185, 215, 245, 280, 320, or null), " +
	"sectionId (null unless a section id was supplied). " +
	"Do not call any tools."

// AgentAdminFinalProfileGenerator is the generate producer:
// single-flight, model call, strict draft decode.
type AgentAdminFinalProfileGenerator struct {
	Model AgentAdminFinalProfileModel
	mu    sync.Mutex
}

// NewAgentAdminFinalProfileGenerator builds the generator; a nil
// model builds nil.
func NewAgentAdminFinalProfileGenerator(model AgentAdminFinalProfileModel) *AgentAdminFinalProfileGenerator {
	if model == nil {
		return nil
	}
	return &AgentAdminFinalProfileGenerator{Model: model}
}

// Generate runs one profile generation. A concurrent generation
// answers ErrAgentAdminFinalProfileBusy; a model reply that is
// not a valid draft answers the Bun invalid-draft 400.
func (g *AgentAdminFinalProfileGenerator) Generate(ctx context.Context, in AgentAdminFinalGenerateProfileInput) (AgentAdminFinalProfileDraft, error) {
	if g == nil || g.Model == nil {
		return AgentAdminFinalProfileDraft{}, errUnsupported(agentAdminFinalProfileUnsupportedHost)
	}
	if !g.mu.TryLock() {
		return AgentAdminFinalProfileDraft{}, ErrAgentAdminFinalProfileBusy
	}
	defer g.mu.Unlock()
	prompt := in.Prompt
	if in.Draft != nil {
		if encoded, err := json.Marshal(in.Draft); err == nil {
			prompt += "\n\nRevise this existing draft:\n" + string(encoded)
		}
	}
	reply, err := g.Model(ctx, agentAdminFinalProfileSystem, prompt)
	if err != nil {
		return AgentAdminFinalProfileDraft{}, err
	}
	return AgentAdminFinalDecodeProfileDraft([]byte(agentAdminFinalExtractJSONObject(reply)))
}

// agentAdminFinalExtractJSONObject returns the reply trimmed, or
// the substring from the first '{' to the last '}' when the reply
// wraps the JSON in prose/fences (models do this despite the
// instruction; the strict decode afterwards is the real gate).
func agentAdminFinalExtractJSONObject(reply string) string {
	reply = strings.TrimSpace(reply)
	if strings.HasPrefix(reply, "{") {
		return reply
	}
	start := strings.Index(reply, "{")
	end := strings.LastIndex(reply, "}")
	if start < 0 || end <= start {
		return reply
	}
	return reply[start : end+1]
}

// ---------------------------------------------------------------------
// Profile save (create/update producer)
// ---------------------------------------------------------------------

// AgentAdminFinalProfileSaver persists reviewed drafts.
type AgentAdminFinalProfileSaver struct {
	Store          AgentAdminFinalStore
	Layout         *extras.LayoutStore
	AgentsRoot     string
	StartTurn      AgentAdminFinalTurnStarter // initial-message delivery; nil = created undelivered
	OnLayoutAssign func(agentID string) error
	OnCreated      func(ctx context.Context, agentID string)
	registry       *AgentExtCreateOperationRegistry
}

// NewAgentAdminFinalProfileSaver builds the saver; a nil store
// builds nil.
func NewAgentAdminFinalProfileSaver(store AgentAdminFinalStore, layout *extras.LayoutStore, agentsRoot string) *AgentAdminFinalProfileSaver {
	if agentAdminFinalIsNil(store) {
		return nil
	}
	return &AgentAdminFinalProfileSaver{
		Store: store, Layout: layout, AgentsRoot: agentsRoot,
		registry: NewAgentExtCreateOperationRegistry(),
	}
}

func (s *AgentAdminFinalProfileSaver) opRegistry() *AgentExtCreateOperationRegistry {
	if s.registry != nil {
		return s.registry
	}
	return NewAgentExtCreateOperationRegistry()
}

func (s *AgentAdminFinalProfileSaver) layoutSnapshot() extras.SidebarLayout {
	if s.Layout != nil {
		return s.Layout.Layout()
	}
	return extras.EmptySidebarLayout
}

func (s *AgentAdminFinalProfileSaver) loadSummary(ctx context.Context, agentID string) (json.RawMessage, error) {
	raw, found, err := s.Store.Agent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errAgentNotFound()
	}
	return raw, nil
}

// SaveProfile persists one reviewed draft. created reports the
// create path (201) vs update/committed-replay (200). The
// operationId dedupe mirrors the create lane: a committed replay
// answers the stored agent, an in-flight waiter waits for the
// owner. senderID scopes the dedupe key ("" for the local
// socket, like the create producer).
func (s *AgentAdminFinalProfileSaver) SaveProfile(ctx context.Context, senderID string, in AgentAdminFinalSaveProfileInput) (agent json.RawMessage, layout extras.SidebarLayout, created bool, err error) {
	if s == nil || agentAdminFinalIsNil(s.Store) {
		return nil, extras.SidebarLayout{}, false, errUnsupported(agentAdminFinalProfileUnsupportedHost)
	}
	reg := s.opRegistry()
	op, committedID, duplicate := reg.Begin(senderID, in.OperationID)
	if committedID != "" {
		raw, lerr := s.loadSummary(ctx, committedID)
		return raw, s.layoutSnapshot(), false, lerr
	}
	if duplicate && op != nil {
		agentID, werr := op.Wait(ctx)
		if werr != nil {
			if errors.Is(werr, ErrAgentExtCreateOperationFailed) {
				return nil, extras.SidebarLayout{}, false, &Error{Code: "profile_save_failed", Message: "a concurrent profile save with this operation id failed", Status: http.StatusConflict}
			}
			return nil, extras.SidebarLayout{}, false, werr
		}
		raw, lerr := s.loadSummary(ctx, agentID)
		return raw, s.layoutSnapshot(), false, lerr
	}
	complete := func(agentID string, raw json.RawMessage, wasCreated bool) (json.RawMessage, extras.SidebarLayout, bool, error) {
		if op != nil {
			op.Complete(agentID)
		}
		return raw, s.layoutSnapshot(), wasCreated, nil
	}
	fail := func(cause error) (json.RawMessage, extras.SidebarLayout, bool, error) {
		if op != nil {
			op.Fail()
		}
		return nil, extras.SidebarLayout{}, false, cause
	}

	if in.AgentID != "" {
		if _, found, ferr := s.Store.Agent(ctx, in.AgentID); ferr != nil {
			return fail(ferr)
		} else if !found {
			return fail(errAgentNotFound())
		}
		if err := s.Store.AgentAdminFinalSetProfile(ctx, in.AgentID, in.Draft); err != nil {
			return fail(err)
		}
		raw, lerr := s.loadSummary(ctx, in.AgentID)
		if lerr != nil {
			return fail(lerr)
		}
		return complete(in.AgentID, raw, false)
	}

	agentID := "agent-" + newUUID()
	threadID := "openbot-thread-" + agentID
	workspacePath := filepath.Join("agents", agentID)
	if s.AgentsRoot != "" {
		workspacePath = filepath.Join(s.AgentsRoot, agentID)
		if err := os.MkdirAll(workspacePath, 0o700); err != nil {
			return fail(fmt.Errorf("agent_admin_final: workspace: %w", err))
		}
	}
	// Title is validated but not persisted: InsertCreatedAgent
	// writes title:"" (the agent_create lane's record shape) —
	// the same documented divergence as agent import.
	rec := AgentCreateRecord{
		ID: agentID, Name: in.Draft.Name, Description: in.Draft.Description,
		Provider: "opencode", Model: "opencode/big-pickle", ReasoningEffort: "low",
		AvatarSeed: in.Draft.AvatarSeed, AvatarHue: in.Draft.AvatarHue,
		ThreadID: threadID, WorkspacePath: workspacePath, UpdatedAt: nowRFC3339Millis(),
	}
	if err := s.Store.InsertCreatedAgent(ctx, rec); err != nil {
		if s.AgentsRoot != "" {
			_ = os.RemoveAll(workspacePath)
		}
		return fail(err)
	}
	rollback := func(cause error) (json.RawMessage, extras.SidebarLayout, bool, error) {
		_ = s.Store.DeleteCreatedAgent(ctx, agentID, threadID)
		if s.AgentsRoot != "" {
			_ = os.RemoveAll(workspacePath)
		}
		if s.OnCreated != nil {
			s.OnCreated(ctx, agentID)
		}
		return fail(cause)
	}
	if s.StartTurn != nil {
		if err := s.StartTurn(ctx, agentID, threadID, strings.TrimSpace(in.InitialMessage)); err != nil {
			return rollback(fmt.Errorf("agent_admin_final: deliver initial message: %w", err))
		}
	}
	if s.OnLayoutAssign != nil {
		_ = s.OnLayoutAssign(agentID)
	}
	if s.OnCreated != nil {
		s.OnCreated(ctx, agentID)
	}
	raw, lerr := s.loadSummary(ctx, agentID)
	if lerr != nil {
		return rollback(lerr)
	}
	return complete(agentID, raw, true)
}

// ---------------------------------------------------------------------
// Duplication (workspace copy producer)
// ---------------------------------------------------------------------

const (
	agentAdminFinalCopyMaxFiles = 10_000
	agentAdminFinalCopyMaxBytes = 256 << 20
)

// AgentAdminFinalDuplicator is the AgentTailDuplicator producer:
// roster-name uniquification, workspace copy, profile insert,
// layout assign, operation dedupe.
type AgentAdminFinalDuplicator struct {
	Store          AgentAdminFinalStore
	Layout         *extras.LayoutStore
	AgentsRoot     string
	OnLayoutAssign func(agentID string) error
	OnCreated      func(ctx context.Context, agentID string)
	registry       *AgentExtCreateOperationRegistry
}

var _ AgentTailDuplicator = (*AgentAdminFinalDuplicator)(nil)

// NewAgentAdminFinalDuplicator builds the duplicator. The result
// contract ({agent, layout}) needs a real layout store, and the
// workspace copy needs a root: either missing builds nil.
func NewAgentAdminFinalDuplicator(store AgentAdminFinalStore, layout *extras.LayoutStore, agentsRoot string) *AgentAdminFinalDuplicator {
	if agentAdminFinalIsNil(store) || layout == nil || agentsRoot == "" {
		return nil
	}
	return &AgentAdminFinalDuplicator{
		Store: store, Layout: layout, AgentsRoot: agentsRoot,
		registry: NewAgentExtCreateOperationRegistry(),
	}
}

func (d *AgentAdminFinalDuplicator) opRegistry() *AgentExtCreateOperationRegistry {
	if d.registry != nil {
		return d.registry
	}
	return NewAgentExtCreateOperationRegistry()
}

func (d *AgentAdminFinalDuplicator) loadSummary(ctx context.Context, agentID string) (json.RawMessage, error) {
	raw, found, err := d.Store.Agent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errAgentNotFound()
	}
	return raw, nil
}

// agentAdminFinalSourceAgent is the summary subset duplication
// copies.
type agentAdminFinalSourceAgent struct {
	Name            string `json:"name"`
	Description     string `json:"description"`
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoningEffort"`
	AvatarSeed      string `json:"avatarSeed"`
	AvatarHue       *int64 `json:"avatarHue"`
	WorkspacePath   string `json:"workspacePath"`
}

// agentAdminFinalUniqueName uniquifies the duplicate's name
// against the roster: the source name, then "<name> copy",
// "<name> copy 2", ... (bounded by the 80 UTF-16 name cap; the
// Bun suffix lives outside the pinned fork, this is the host
// rule — documented in the lane report).
func agentAdminFinalUniqueName(base string, taken []string) string {
	seen := make(map[string]bool, len(taken))
	for _, name := range taken {
		seen[name] = true
	}
	base = strings.TrimSpace(base)
	if base == "" {
		base = "Agent"
	}
	if !seen[base] {
		return base
	}
	for n := 1; ; n++ {
		suffix := " copy"
		if n > 1 {
			suffix = fmt.Sprintf(" copy %d", n)
		}
		candidate := base + suffix
		if utf16Len(candidate) > agentCreateNameMaxUTF16 {
			candidate = agentAdminFinalTruncateUTF16(base, agentCreateNameMaxUTF16-utf16Len(suffix)) + suffix
		}
		if !seen[candidate] {
			return candidate
		}
	}
}

// agentAdminFinalTruncateUTF16 truncates to at most max UTF-16
// units without splitting a surrogate pair's rune.
func agentAdminFinalTruncateUTF16(s string, max int) string {
	if max <= 0 {
		return ""
	}
	out := make([]rune, 0, len(s))
	units := 0
	for _, r := range s {
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if units+w > max {
			break
		}
		out = append(out, r)
		units += w
	}
	return string(out)
}

// agentAdminFinalResolveWorkspace locates the source workspace
// directory: the stored path as-is (absolute rows), then under
// the agents root by base name, then the stored relative path
// under the root.
func (d *AgentAdminFinalDuplicator) resolveWorkspace(stored string) (string, bool) {
	if stored == "" {
		return "", false
	}
	candidates := []string{stored}
	if !filepath.IsAbs(stored) {
		candidates = append(candidates,
			filepath.Join(d.AgentsRoot, filepath.Base(stored)),
			filepath.Join(d.AgentsRoot, stored))
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return candidate, true
		}
	}
	return "", false
}

// agentAdminFinalCopyTree copies one workspace tree (the Bun
// workspace/avatar copy): regular files only, symlinks skipped,
// bounded by file count and total bytes. Any failure is a
// duplication failure.
func agentAdminFinalCopyTree(src, dst string) error {
	var files int64
	var bytes int64
	return filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dst, 0o700)
		}
		target := filepath.Join(dst, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if !entry.Type().IsRegular() {
			return nil // symlinks/devices/sockets are not copied
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		files++
		bytes += info.Size()
		if files > agentAdminFinalCopyMaxFiles || bytes > agentAdminFinalCopyMaxBytes {
			return fmt.Errorf("workspace exceeds copy bounds")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
}

// DuplicateAgent implements AgentTailDuplicator.
func (d *AgentAdminFinalDuplicator) DuplicateAgent(ctx context.Context, agentID, operationID string) (AgentTailDuplicateResult, error) {
	if d == nil || agentAdminFinalIsNil(d.Store) {
		return AgentTailDuplicateResult{}, ErrAgentTailDuplicationFailed
	}
	reg := d.opRegistry()
	// The seam carries no peer, so the dedupe scope is the empty
	// sender (the create lane scopes by member; the duplicate
	// route's seam cannot — documented divergence).
	op, committedID, duplicate := reg.Begin("", operationID)
	if committedID != "" {
		raw, err := d.loadSummary(ctx, committedID)
		if err != nil {
			return AgentTailDuplicateResult{}, err
		}
		return AgentTailDuplicateResult{Agent: raw, Layout: d.Layout.Layout()}, nil
	}
	if duplicate && op != nil {
		newID, err := op.Wait(ctx)
		if err != nil {
			if errors.Is(err, ErrAgentExtCreateOperationFailed) {
				return AgentTailDuplicateResult{}, &Error{Code: "agent_duplication_failed", Message: "a concurrent agent duplication with this operation id failed", Status: http.StatusConflict}
			}
			return AgentTailDuplicateResult{}, err
		}
		raw, err := d.loadSummary(ctx, newID)
		if err != nil {
			return AgentTailDuplicateResult{}, err
		}
		return AgentTailDuplicateResult{Agent: raw, Layout: d.Layout.Layout()}, nil
	}
	fail := func(cause error) (AgentTailDuplicateResult, error) {
		if op != nil {
			op.Fail()
		}
		return AgentTailDuplicateResult{}, cause
	}

	raw, found, err := d.Store.Agent(ctx, agentID)
	if err != nil {
		return fail(err)
	}
	if !found {
		return fail(errAgentNotFound())
	}
	var src agentAdminFinalSourceAgent
	if err := json.Unmarshal(raw, &src); err != nil {
		return fail(fmt.Errorf("agent_admin_final: source summary: %w", err))
	}
	srcDir, ok := d.resolveWorkspace(src.WorkspacePath)
	if !ok {
		return fail(ErrAgentTailDuplicationFailed)
	}
	names, err := d.Store.AgentAdminFinalNames(ctx)
	if err != nil {
		return fail(err)
	}
	newID := "agent-" + newUUID()
	threadID := "openbot-thread-" + newID
	destDir := filepath.Join(d.AgentsRoot, newID)
	if err := os.MkdirAll(d.AgentsRoot, 0o700); err != nil {
		return fail(ErrAgentTailDuplicationFailed)
	}
	if err := agentAdminFinalCopyTree(srcDir, destDir); err != nil {
		_ = os.RemoveAll(destDir)
		return fail(ErrAgentTailDuplicationFailed)
	}
	rec := AgentCreateRecord{
		ID: newID, Name: agentAdminFinalUniqueName(src.Name, names),
		Description: src.Description, Provider: src.Provider, Model: src.Model,
		ReasoningEffort: src.ReasoningEffort, AvatarSeed: src.AvatarSeed,
		AvatarHue: src.AvatarHue, ThreadID: threadID, WorkspacePath: destDir,
		UpdatedAt: nowRFC3339Millis(),
	}
	if err := d.Store.InsertCreatedAgent(ctx, rec); err != nil {
		_ = os.RemoveAll(destDir)
		if errors.Is(err, ErrAgentCreateFull) {
			return fail(err)
		}
		var rpcErr *Error
		if errors.As(err, &rpcErr) {
			return fail(rpcErr)
		}
		return fail(ErrAgentTailDuplicationFailed)
	}
	if d.OnLayoutAssign != nil {
		_ = d.OnLayoutAssign(newID)
	}
	if d.OnCreated != nil {
		d.OnCreated(ctx, newID)
	}
	summary, err := d.loadSummary(ctx, newID)
	if err != nil {
		_ = d.Store.DeleteCreatedAgent(ctx, newID, threadID)
		_ = os.RemoveAll(destDir)
		return fail(err)
	}
	if op != nil {
		op.Complete(newID)
	}
	return AgentTailDuplicateResult{Agent: summary, Layout: d.Layout.Layout()}, nil
}

// ---------------------------------------------------------------------
// Profile routes
// ---------------------------------------------------------------------

// agentAdminFinalGenerateHandler serves
// POST /v1/agents/profile/generate {prompt, agentId?, draft?} ->
// AgentProfileDraft. Gate order mirrors the Bun route: the
// capability claim first, then the producer, then the body.
func agentAdminFinalGenerateHandler(gen *AgentAdminFinalProfileGenerator, store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := browserEmptyCapGate(req, AgentProfileGenerationCapability, agentAdminFinalProfileUnsupportedClient); err != nil {
			return Result{}, err
		}
		if gen == nil {
			return Result{}, errUnsupported(agentAdminFinalProfileUnsupportedHost)
		}
		in, err := AgentAdminFinalParseGenerateProfile(req.Body)
		if err != nil {
			return Result{}, err
		}
		if in.AgentID != "" {
			if req.HiddenAgents[in.AgentID] {
				return Result{}, errAgentNotFound()
			}
			if store != nil {
				if _, found, ferr := store.Agent(ctx, in.AgentID); ferr != nil {
					return Result{}, ferr
				} else if !found {
					return Result{}, errAgentNotFound()
				}
			}
		}
		draft, err := gen.Generate(ctx, in)
		if err != nil {
			if errors.Is(err, ErrAgentAdminFinalProfileBusy) {
				return Result{}, ErrAgentAdminFinalProfileBusy
			}
			var rpcErr *Error
			if errors.As(err, &rpcErr) {
				return Result{}, rpcErr
			}
			return Result{}, &Error{Code: "host_error", Message: "profile generation failed", Status: http.StatusInternalServerError}
		}
		return Result{Status: http.StatusOK, Body: draft}, nil
	}
}

// agentAdminFinalSaveHandler serves POST /v1/agents/profile/save
// {operationId, agentId?, draft, initialMessage?} -> 201 (created)
// or 200 (updated/replayed) {agent, layout}.
func agentAdminFinalSaveHandler(saver *AgentAdminFinalProfileSaver) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := browserEmptyCapGate(req, AgentProfileGenerationCapability, agentAdminFinalProfileUnsupportedClient); err != nil {
			return Result{}, err
		}
		if saver == nil {
			return Result{}, errUnsupported(agentAdminFinalProfileUnsupportedHost)
		}
		in, err := AgentAdminFinalParseSaveProfile(req.Body)
		if err != nil {
			return Result{}, err
		}
		raw, layout, created, err := saver.SaveProfile(ctx, req.Peer.MemberID, in)
		if err != nil {
			return Result{}, err
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		return Result{Status: status, Body: map[string]any{"agent": raw, "layout": layout}}, nil
	}
}

// ---------------------------------------------------------------------
// Attach
// ---------------------------------------------------------------------

// AgentAdminFinalDeps is everything WithAgentAdminFinalCapabilities
// needs. Every field is optional; a nil producer keeps its
// capability unannounced (routes answer honest 400s).
type AgentAdminFinalDeps struct {
	// Store is the daemon's *SQLStore (it satisfies both this
	// lane's store seam and the teamapi Store the handlers ask
	// existence questions through).
	Store  AgentAdminFinalStore
	Extras *extras.Service

	// AgentsRoot backs workspace creation/copy (<root>/<agentId>).
	AgentsRoot string
	// Layout wins over Extras.Layout for the profile-save and
	// duplication layout snapshots.
	Layout *extras.LayoutStore

	// RetryStartTurn closes over turns.Driver.StartTurn (see
	// AgentAdminFinalTurnStarter). Required for the retry
	// producer.
	RetryStartTurn AgentAdminFinalTurnStarter
	// RetryModelAvailable optionally refuses unavailable retry
	// models (see AgentAdminFinalRetryDeps.ModelAvailable).
	RetryModelAvailable func(provider, model string) bool

	// ProfileModel closes over turns.Driver.PromptToolless.
	// Required for the generate producer.
	ProfileModel AgentAdminFinalProfileModel
	// ProfileStartTurn delivers the save path's initial message.
	// Nil falls back to RetryStartTurn; both nil means a created
	// agent stays undelivered on the save path (documented gap,
	// mirroring the creation lane's SendInitial ruling).
	ProfileStartTurn AgentAdminFinalTurnStarter

	// UsageSnapshot, when set, replaces the routes' snapshot
	// producer this attach installs (the honest empty snapshot
	// is the default while no usage gate exists on this host).
	UsageSnapshot AgentUsageLimitSnapshotFunc

	// RemotePublish/RemoteUnpublish are the CentralAuth template
	// calls behind agent-publish-v1 (lane agent_marketplace's
	// shapes). Nil keeps publish gated and unannounced.
	RemotePublish   func(agentID, card string) (extras.TemplatePublication, error)
	RemoteUnpublish func(agentID string) error

	// OnCreated fires after duplication/profile-save creations
	// (daemon: d.emitAgentsChanged).
	OnCreated func(ctx context.Context, agentID string)
}

// WithAgentAdminFinalCapabilities ensures the manifest entries of
// the five lane capabilities, builds the real producers from
// deps, upserts the routes each capability needs (replacing the
// handlers earlier attaches installed with nil producers), and
// announces each capability whose producer is complete:
//
//   - agent-turn-retry-v1: retry driver built (store + starter).
//   - agent-usage-limit-v1: switcher built (store).
//   - agent-duplication: duplicator built (store + layout + root).
//   - agent-profile-generation: generator AND saver built
//     (model func + store).
//   - agent-publish-v1: publisher injected into the extras
//     service, AgentSource wired, and all three template routes
//     served (the existing agent_tail/agent_ext gate).
//
// Call it once at startup AFTER AddAdminRoutes and the attaches
// that own the upgraded routes (see the file header). Idempotent.
// It returns the capability names it announced, for the daemon to
// log.
func (r *Router) WithAgentAdminFinalCapabilities(deps AgentAdminFinalDeps) []string {
	// Publisher injection into the shared extras service (nil
	// fields only — an already-wired producer wins), mirroring
	// WithAgentTailCapabilities.
	if deps.Extras != nil && deps.RemotePublish != nil && deps.Extras.Publisher == nil {
		pub := NewAgentMarketplacePublisher(AgentMarketplaceDeps{
			RemotePublish: deps.RemotePublish, RemoteUnpublish: deps.RemoteUnpublish,
		})
		deps.Extras.Publisher = pub
	}

	// The handlers ask existence questions through the teamapi
	// Store seam; the daemon's *SQLStore satisfies both seams.
	var storeAsStore Store
	if asStore, ok := any(deps.Store).(Store); ok && !agentAdminFinalIsNil(deps.Store) {
		storeAsStore = asStore
	}

	layout := deps.Layout
	if layout == nil && deps.Extras != nil {
		layout = deps.Extras.Layout
	}
	// Layout-assign derivation (the create wiring precedent):
	// extras roster predicates when present, else the store.
	var layoutAssign func(agentID string) error
	if layout != nil {
		var exists func(string) bool
		if deps.Extras != nil && deps.Extras.AgentExists != nil {
			exists = deps.Extras.AgentExists
		} else if !agentAdminFinalIsNil(deps.Store) {
			exists = func(id string) bool {
				_, found, err := deps.Store.Agent(context.Background(), id)
				return err == nil && found
			}
		}
		known := func() []string {
			if deps.Extras != nil {
				return deps.Extras.KnownAgentIDs
			}
			return nil
		}
		layoutAssign = AgentCreateLayoutAssigner(layout, exists, known)
	}

	switcher := NewAgentAdminFinalModelSwitcher(deps.Store)
	retryDriver := NewAgentAdminFinalRetryDriver(AgentAdminFinalRetryDeps{
		Store: deps.Store, Switcher: switcher, StartTurn: deps.RetryStartTurn,
		ModelAvailable: deps.RetryModelAvailable,
	})
	generator := NewAgentAdminFinalProfileGenerator(deps.ProfileModel)
	saver := NewAgentAdminFinalProfileSaver(deps.Store, layout, deps.AgentsRoot)
	if saver != nil {
		saver.StartTurn = deps.ProfileStartTurn
		if saver.StartTurn == nil {
			saver.StartTurn = deps.RetryStartTurn
		}
		saver.OnLayoutAssign = layoutAssign
		saver.OnCreated = deps.OnCreated
	}
	duplicator := NewAgentAdminFinalDuplicator(deps.Store, layout, deps.AgentsRoot)
	if duplicator != nil {
		duplicator.OnLayoutAssign = layoutAssign
		duplicator.OnCreated = deps.OnCreated
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	announced := []string{}
	announce := func(name string) {
		r.setAnnouncedLocked(name)
		announced = append(announced, name)
	}
	routeServed := func(method, pattern string) bool {
		route, _, _ := r.lookupLocked(method, pattern)
		return route.Pattern != "" && route.Handler != nil
	}
	upsertRoute := func(route Route) {
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				r.routes[i].Handler = route.Handler
				r.routes[i].Capability = route.Capability
				r.routes[i].Admin = route.Admin
				return
			}
		}
		r.routes = append(r.routes, route)
	}

	// --- agent-turn-retry-v1 (driver producer) -------------------------
	retryRefs := []RouteRef{
		{Method: "POST", Path: "/v1/agents/{id}/retry-turn"},
		{Method: "POST", Path: "/v1/agents/{id}/retry-turn/model"},
	}
	r.ensureCapabilityDefLocked(TurnRetryCapability, retryRefs)
	var retryDrv TurnRetryDriver
	if retryDriver != nil {
		retryDrv = retryDriver
	}
	upsertRoute(Route{Method: "POST", Pattern: "/v1/agents/{id}/retry-turn", Capability: TurnRetryCapability, Handler: retryTurn(storeAsStore, retryDrv, false)})
	upsertRoute(Route{Method: "POST", Pattern: "/v1/agents/{id}/retry-turn/model", Capability: TurnRetryCapability, Handler: retryTurn(storeAsStore, retryDrv, true)})
	if retryDriver != nil {
		announce(TurnRetryCapability)
	}

	// --- agent-usage-limit-v1 (switcher producer) ----------------------
	r.ensureCapabilityDefLocked(AgentUsageLimitCapability, []RouteRef{
		{Method: "POST", Path: "/v1/agent-usage-limit/list"},
		{Method: "POST", Path: "/v1/agent-usage-limit/switch"},
	})
	snapshot := deps.UsageSnapshot
	if snapshot == nil {
		snapshot = func(context.Context) (AgentUsageLimitSnapshot, error) {
			return AgentUsageLimitSnapshot{}, nil
		}
	}
	var switcherIface AgentUsageLimitSwitcher
	if switcher != nil {
		switcherIface = switcher
	}
	usageSvc := &agentUsageLimitService{deps: AgentUsageLimitDeps{
		Store: storeAsStore, Snapshot: snapshot, Switcher: switcherIface,
	}}
	upsertRoute(Route{Method: "POST", Pattern: "/v1/agent-usage-limit/list", Capability: AgentUsageLimitCapability, Handler: usageSvc.listHandler})
	upsertRoute(Route{Method: "POST", Pattern: "/v1/agent-usage-limit/switch", Capability: AgentUsageLimitCapability, Handler: usageSvc.switchHandler})
	if switcher != nil {
		announce(AgentUsageLimitCapability)
	}

	// --- agent-duplication (workspace-copy producer) -------------------
	r.ensureCapabilityDefLocked(AgentDuplicationCapability,
		[]RouteRef{{Method: "POST", Path: AgentTailDuplicateRoute}})
	var dup AgentTailDuplicator
	if duplicator != nil {
		dup = duplicator
	}
	upsertRoute(Route{Method: "POST", Pattern: AgentTailDuplicateRoute, Capability: AgentDuplicationCapability, Handler: agentTailDuplicateHandler(storeAsStore, dup)})
	if duplicator != nil {
		announce(AgentDuplicationCapability)
	}

	// --- agent-profile-generation (model seam + saver) -----------------
	r.ensureCapabilityDefLocked(AgentProfileGenerationCapability, []RouteRef{
		{Method: "POST", Path: AgentAdminFinalProfileGenerateRoute},
		{Method: "POST", Path: AgentAdminFinalProfileSaveRoute},
	})
	upsertRoute(Route{Method: "POST", Pattern: AgentAdminFinalProfileGenerateRoute, Capability: AgentProfileGenerationCapability, Handler: agentAdminFinalGenerateHandler(generator, storeAsStore)})
	upsertRoute(Route{Method: "POST", Pattern: AgentAdminFinalProfileSaveRoute, Capability: AgentProfileGenerationCapability, Handler: agentAdminFinalSaveHandler(saver)})
	if generator != nil && saver != nil {
		announce(AgentProfileGenerationCapability)
	}

	// --- agent-publish-v1 (remote funcs passthrough gate) --------------
	publishRefs := []RouteRef{
		{Method: "POST", Path: "/v1/admin/agents/template-preview"},
		{Method: "POST", Path: "/v1/admin/agents/template-publish"},
		{Method: "POST", Path: "/v1/admin/agents/template-unpublish"},
	}
	r.ensureCapabilityDefLocked("agent-publish-v1", publishRefs)
	if deps.Extras != nil && deps.Extras.Publisher != nil && deps.Extras.AgentSource != nil {
		served := true
		for _, ref := range publishRefs {
			served = served && routeServed(ref.Method, ref.Path)
		}
		if served {
			announce("agent-publish-v1")
		}
	}

	return announced
}
