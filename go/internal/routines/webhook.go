package routines

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Webhook triggers for routines: the management surface behind the four
// misc/webhooks capabilities (webhook-agent-secret-v1,
// webhook-domain-v1, webhook-sender-secret-v1, webhook-tests-v1 in
// docs/go-parity-inventory.md §6), ported from the Bun host
// (src/main/host-events-service.ts, src/backend/routine-store.ts
// saveRecord/receiveWebhookRow,
// src/backend/webhook-route-store.ts, migration
// 0030-routine-webhooks.ts).
//
// Storage (same shapes the Bun host writes, created lazily):
//
//   - the routine row stays in `projection_agent_routines` (agent
//     owners only: this host has no channel store, so a channel owner
//     answers `not_found`, the ResolveOwner rule);
//   - a webhook routine has NO row in `projection_routine_triggers`
//     and one row in `projection_routine_webhooks` (route_id, url,
//     event_type, filters_json, secret_ciphertext). Because the
//     recurring list needs a trigger row (RoutineFromRow) and
//     DueRoutines JOINs the triggers table, a webhook routine never
//     appears as a schedule routine and never fires from the tick —
//     it only runs when ReceiveWebhook (webhook_receive.go) delivers
//     an authenticated event to it;
//   - receipts live in `projection_webhook_receipts` (7-day dedup,
//     the events activity feed).
//
// Execution gap, precisely: the Bun host receives webhook requests
// through the Signal ingress relay (hooks.openbot.run -> relay ->
// ingress socket -> HostEventsService.receive); it serves no HTTP
// trigger route of its own. This Go host's ingress does not serve
// webhooks (see internal/ingress/doc.go) and there is no relay
// registration, so no external sender can reach a Go webhook routine
// yet, and `url` stays null until a relay exists. What IS wired
// honestly here: the full management surface, HMAC verification
// (webhook_security.go), dedup/mismatch/receipts and run execution
// through the Executor (ReceiveWebhook / SendWebhookTest) — the
// in-process seam a future ingress delivery plugs into. Saving a
// schedule trigger over a webhook routine (or deleting one through
// the recurring Store) still needs the coordinator to add the Bun
// revokeRoutineWebhooks call to SaveRoutine/DeleteRoutine in
// store.go; until then a stale webhook row can outlive a converted
// routine (LoadWebhookRoutine joins the routine row, so a schedule
// save that leaves the row behind would resurrect the webhook —
// coordinator line, see the lane report).
//
// Secrets: plaintext exists only transiently — generated, sealed
// with store.Cipher (the obk1 envelope, the same credential pattern
// as the vault/provider stores), returned once to the caller
// (create/rotate), and stored only base64-sealed in
// secret_ciphertext. Nothing here logs a secret, a route id is the
// only routable identifier, and receipts never carry a body.
const (
	// WebhookEventTypeMaxLength bounds a routine's eventType and a
	// received event's type (WEBHOOK_EVENT_TYPE_MAX_LENGTH).
	WebhookEventTypeMaxLength = 256
	// WebhookFiltersLimit caps the filters of one trigger
	// (WEBHOOK_FILTERS_LIMIT).
	WebhookFiltersLimit = 128
	// WebhookFilterPointerMaxLength caps a filter JSON Pointer
	// (the contract's string(2_048)).
	WebhookFilterPointerMaxLength = 2048
	// WebhookRoutesLimit caps the webhook routes of a host
	// (WEBHOOK_ROUTES_LIMIT); workflows share the same budget in
	// Bun, and this host has no workflow webhook surface.
	WebhookRoutesLimit = 64
	// WebhookBodyBytesLimit is the delivery body cap
	// (WEBHOOK_DELIVERY_BODY_BYTES_LIMIT, 512 KiB).
	WebhookBodyBytesLimit = 512 * 1024
	// WebhookInlineDataChars is the inline-event threshold
	// (WEBHOOK_INLINE_DATA_CHARS): above it Bun spills `data` to a
	// file on the server. This host has no event-file producer, so
	// delivery stays inline up to the instruction limit instead
	// (see ReceiveWebhook) — the gap is documented, not faked.
	WebhookInlineDataChars = 60_000
	// WebhookInstructionLimit is INPUT_LIMITS.messageText: a run
	// instruction (routine instruction + event envelope) longer
	// than this is too-large.
	WebhookInstructionLimit = 100_000
	// WebhookReceiptRetention is the dedup window (7 days).
	WebhookReceiptRetention = 7 * 24 * time.Hour
	// WebhookTestEventType is the event type of a test event when
	// the routine accepts every type (TEST_EVENT_TYPE).
	WebhookTestEventType = "openbot.test"
)

// WebhookFilter is one trigger filter: a JSON Pointer into the
// event's `data` and the scalar it must equal (EventFilter). Value is
// string, float64 (JSON number), bool or nil — the contract's scalar
// set; anything else is invalid.
type WebhookFilter struct {
	Pointer string `json:"pointer"`
	Value   any    `json:"value"`
}

// WebhookRoutine is one webhook routine at the store layer: the
// routine fields plus its webhook route. It never carries the
// signing secret (only the caller of a create/rotate sees plaintext,
// once).
type WebhookRoutine struct {
	ID           string
	AgentID      string
	Name         string
	Instruction  string
	Active       bool
	Timezone     string
	RouteID      string
	URL          *string
	EventType    *string
	Filters      []WebhookFilter
	LimitPolicy  *string
	MissedPolicy *string
	RunIn        *string
	CreatedAt    *string
	UpdatedAt    *string
}

// routineWireString renders a nullable string for a JSON body map:
// a nil pointer must be an untyped nil (JSON null).
func routineWireString(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

// TriggerWire renders the routine's `trigger` object in the events-v1
// wire shape (`{kind:"webhook", url, eventType, filters}` — the
// routineTrigger codec's webhook variant with the relay-filled url).
func (r WebhookRoutine) TriggerWire() map[string]any {
	filters := r.Filters
	if filters == nil {
		filters = []WebhookFilter{}
	}
	return map[string]any{
		"kind":      "webhook",
		"url":       routineWireString(r.URL),
		"eventType": routineWireString(r.EventType),
		"filters":   filters,
	}
}

// WebhookSaveInput is the create/update body of a webhook routine.
// Pointer fields mean "supplied" (nil keeps the stored value on
// update, mirroring RoutineInput); EventType and Filters are the
// exception — the events triggerInput replaces the whole trigger, so
// a nil EventType stores null (accept every type) and a nil Filters
// stores no filters, on create and update alike.
type WebhookSaveInput struct {
	Name         *string
	Instruction  *string
	Active       *bool
	Timezone     *string
	EventType    *string
	Filters      []WebhookFilter
	LimitPolicy  *string
	MissedPolicy *string
	RunIn        *string
}

// WebhookAgentKeys is the per-agent API-key producer the
// give-secret-to-agent route writes through (Bun: AgentApiKeys via
// hostAgentWebhookKeys). This host has no agent key store yet, so the
// coordinator wires nil until one exists: GiveSecretToAgent then
// refuses honestly BEFORE rotating anything, and rotate/set-secret
// simply skip the key sync (Bun's keep=false path).
type WebhookAgentKeys interface {
	Save(ctx context.Context, agentID, name, value string) error
	Has(ctx context.Context, agentID, name string) (bool, error)
	Remove(ctx context.Context, agentID, name string) error
}

// WebhookStore is the webhook-routines runtime over a *Store: the
// routines tables plus the webhook tables, the obk1 cipher for the
// signing secrets, the optional agent-key producer, the run executor
// ReceiveWebhook fires through (nil = delivery unavailable) and the
// routines-changed hook.
type WebhookStore struct {
	store     *Store
	cipher    *store.Cipher
	keys      WebhookAgentKeys
	exec      Executor
	onChanged func(agentID string)
}

// NewWebhookStore builds a WebhookStore. cipher seals the signing
// secrets (required for save/rotate/receive; nil makes those fail
// honestly instead of storing plaintext). keys and exec may be nil
// (see WebhookAgentKeys and ReceiveWebhook).
func NewWebhookStore(s *Store, cipher *store.Cipher, keys WebhookAgentKeys, exec Executor, onChanged func(agentID string)) *WebhookStore {
	return &WebhookStore{store: s, cipher: cipher, keys: keys, exec: exec, onChanged: onChanged}
}

// KeysWired reports whether an agent-key producer is attached (the
// announce gate for webhook-agent-secret-v1).
func (w *WebhookStore) KeysWired() bool { return w.keys != nil }

// ExecutorWired reports whether a run executor is attached (the
// execution gate: without it ReceiveWebhook answers unavailable and
// the test route cannot start a run).
func (w *WebhookStore) ExecutorWired() bool { return w.exec != nil }

func (w *WebhookStore) changed(agentID string) {
	if w.onChanged != nil && agentID != "" {
		w.onChanged(agentID)
	}
}

// EnsureWebhookSchema creates the webhook tables when missing (the
// Bun 0030 shapes). It is cheap when they exist and runs at the start
// of every webhook method.
func (w *WebhookStore) EnsureWebhookSchema(ctx context.Context) error {
	if err := w.store.EnsureSchema(ctx); err != nil {
		return err
	}
	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS projection_routine_webhooks (
			routine_id TEXT PRIMARY KEY,
			route_id TEXT NOT NULL UNIQUE,
			event_type TEXT,
			filters_json TEXT NOT NULL CHECK(json_valid(filters_json)),
			secret_ciphertext TEXT NOT NULL,
			url TEXT,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			last_event_sequence INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS projection_webhook_receipts (
			receipt_id TEXT PRIMARY KEY,
			owner_kind TEXT NOT NULL CHECK(owner_kind IN ('agent', 'channel')),
			routine_id TEXT NOT NULL,
			delivery_id TEXT NOT NULL,
			event_type TEXT NOT NULL,
			status TEXT NOT NULL CHECK(status IN ('started', 'ignored')),
			reason TEXT CHECK(reason IS NULL OR reason IN ('event-type', 'filter', 'inactive')),
			run_id TEXT,
			received_at TEXT NOT NULL,
			UNIQUE(owner_kind, routine_id, delivery_id)
		)`,
		`CREATE INDEX IF NOT EXISTS webhook_receipts_recent
			ON projection_webhook_receipts(owner_kind, routine_id, received_at DESC, receipt_id)`,
		`CREATE INDEX IF NOT EXISTS webhook_receipts_received
			ON projection_webhook_receipts(received_at)`,
	} {
		if _, err := w.store.db.Exec(ctx, ddl); err != nil {
			return fmt.Errorf("routines: ensure webhook schema: %w", err)
		}
	}
	return nil
}

// GenerateWebhookSecret makes a new signing secret in the Bun
// format: `whsec_` + base64 of 32 random bytes (newWebhookSecret).
func GenerateWebhookSecret() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("routines: webhook secret: %w", err)
	}
	return "whsec_" + base64.StdEncoding.EncodeToString(b[:]), nil
}

// WebhookSecretKeyName is the agent API-key name a routine's secret
// is saved under (webhookSecretKeyName): WEBHOOK_SECRET_ + the
// routine id upper-cased with dashes removed.
func WebhookSecretKeyName(routineID string) string {
	return "WEBHOOK_SECRET_" + strings.ToUpper(strings.ReplaceAll(routineID, "-", ""))
}

func (w *WebhookStore) seal(secret string) (string, error) {
	if w.cipher == nil {
		return "", ErrInvalid("webhook secrets are not available on this host")
	}
	return w.cipher.Seal(secret)
}

// ValidateWebhookTriggerFields is the Bun validateWebhookTrigger: a
// non-null eventType must be non-blank and within the bound, and the
// filter list must fit. Each filter must be a valid JSON Pointer
// with a scalar value (the contract's filter codec).
func ValidateWebhookTriggerFields(eventType *string, filters []WebhookFilter) error {
	if eventType != nil && (strings.TrimSpace(*eventType) == "" || utf16LenOK(*eventType, WebhookEventTypeMaxLength) == false) {
		return ErrInvalid("webhook settings are invalid")
	}
	if len(filters) > WebhookFiltersLimit {
		return ErrInvalid("webhook settings are invalid")
	}
	for _, filter := range filters {
		if !ValidFilterPointer(filter.Pointer) || !IsEventScalar(filter.Value) {
			return ErrInvalid("webhook settings are invalid")
		}
	}
	return nil
}

// ValidFilterPointer reports whether pointer is a JSON Pointer the
// contract accepts: at most 2048 UTF-16 units, either empty or
// starting with `/` and carrying only `~0`/`~1` escapes
// (isEventFilterPointer).
func ValidFilterPointer(pointer string) bool {
	if !utf16LenOK(pointer, WebhookFilterPointerMaxLength) {
		return false
	}
	if pointer == "" {
		return true
	}
	if !strings.HasPrefix(pointer, "/") {
		return false
	}
	for i := 0; i < len(pointer); i++ {
		if pointer[i] == '~' {
			if i+1 >= len(pointer) || (pointer[i+1] != '0' && pointer[i+1] != '1') {
				return false
			}
		}
	}
	return true
}

// IsEventScalar reports whether value is a filter scalar: string,
// finite number, bool or null (isScalar).
func IsEventScalar(value any) bool {
	switch v := value.(type) {
	case nil, string, bool:
		return true
	case float64:
		return !isInfOrNaN(v)
	case int64:
		return true
	case int:
		return true
	case json.Number:
		_, err := v.Float64()
		return err == nil
	default:
		return false
	}
}

func isInfOrNaN(f float64) bool {
	return f != f || f > 1.7976931348623157e308 || f < -1.7976931348623157e308
}

const webhookRowColumns = `r.routine_id, r.agent_id, r.name, r.instruction, r.active, r.timezone,
	r.created_at, r.updated_at, r.limit_policy, r.missed_policy, r.run_in,
	w.route_id, w.url, w.event_type, w.filters_json`

const webhookRowFrom = `FROM projection_agent_routines r
	JOIN projection_routine_webhooks w ON w.routine_id = r.routine_id`

func webhookRoutineFromRow(row map[string]any) (WebhookRoutine, bool) {
	routine := WebhookRoutine{
		ID:           rowString(row, "routine_id"),
		AgentID:      rowString(row, "agent_id"),
		Name:         rowString(row, "name"),
		Instruction:  rowString(row, "instruction"),
		Active:       rowInt(row, "active") != 0,
		Timezone:     rowString(row, "timezone"),
		RouteID:      rowString(row, "route_id"),
		CreatedAt:    rowStringPtr(row, "created_at"),
		UpdatedAt:    rowStringPtr(row, "updated_at"),
		LimitPolicy:  rowStringPtr(row, "limit_policy"),
		MissedPolicy: rowStringPtr(row, "missed_policy"),
		RunIn:        rowStringPtr(row, "run_in"),
	}
	if routine.ID == "" || routine.AgentID == "" || routine.Name == "" || routine.Instruction == "" || routine.Timezone == "" {
		return WebhookRoutine{}, false
	}
	if v := row["url"]; v != nil {
		url := rowString(row, "url")
		routine.URL = &url
	}
	if v := row["event_type"]; v != nil {
		eventType := rowString(row, "event_type")
		routine.EventType = &eventType
	}
	filters, err := ParseWebhookFilters(rowString(row, "filters_json"))
	if err != nil {
		return WebhookRoutine{}, false
	}
	routine.Filters = filters
	return routine, true
}

// ParseWebhookFilters decodes a stored filters_json document
// (parseEventFilters): a JSON array of {pointer, value} filters.
func ParseWebhookFilters(text string) ([]WebhookFilter, error) {
	var filters []WebhookFilter
	if err := json.Unmarshal([]byte(text), &filters); err != nil {
		return nil, fmt.Errorf("routines: stored webhook filters are invalid: %w", err)
	}
	if filters == nil {
		filters = []WebhookFilter{}
	}
	for _, filter := range filters {
		if !ValidFilterPointer(filter.Pointer) || !IsEventScalar(filter.Value) {
			return nil, fmt.Errorf("routines: stored webhook filters are invalid")
		}
	}
	return filters, nil
}

// ListWebhookRoutines returns the agent's webhook routines (the
// events listRoutines filtered to webhook triggers), newest first.
func (w *WebhookStore) ListWebhookRoutines(ctx context.Context, agentID string) ([]WebhookRoutine, error) {
	if err := w.EnsureWebhookSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := w.store.db.Query(ctx,
		`SELECT `+webhookRowColumns+` `+webhookRowFrom+`
		 WHERE r.agent_id = ?
		 ORDER BY r.created_at DESC, r.routine_id DESC`, agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return []WebhookRoutine{}, nil
		}
		return nil, err
	}
	out := make([]WebhookRoutine, 0, len(rows))
	for _, row := range rows {
		if routine, ok := webhookRoutineFromRow(row); ok {
			out = append(out, routine)
		}
	}
	return out, nil
}

// LoadWebhookRoutine returns one webhook routine by owner agent and
// id, or ErrNotFound when unknown or not a webhook routine.
func (w *WebhookStore) LoadWebhookRoutine(ctx context.Context, agentID, routineID string) (WebhookRoutine, error) {
	if err := w.EnsureWebhookSchema(ctx); err != nil {
		return WebhookRoutine{}, err
	}
	rows, err := w.store.db.Query(ctx,
		`SELECT `+webhookRowColumns+` `+webhookRowFrom+`
		 WHERE r.routine_id = ? AND r.agent_id = ? LIMIT 1`, routineID, agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return WebhookRoutine{}, ErrNotFound("routine not found")
		}
		return WebhookRoutine{}, err
	}
	if len(rows) == 0 {
		return WebhookRoutine{}, ErrNotFound("routine not found")
	}
	routine, ok := webhookRoutineFromRow(rows[0])
	if !ok {
		return WebhookRoutine{}, ErrNotFound("routine not found")
	}
	return routine, nil
}

// CountWebhookRoutes reports how many webhook routes exist (the
// host-wide budget behind WEBHOOK_ROUTES_LIMIT; Bun counts routine
// and workflow routes together, this host only has routines).
func (w *WebhookStore) CountWebhookRoutes(ctx context.Context) (int64, error) {
	if err := w.EnsureWebhookSchema(ctx); err != nil {
		return 0, err
	}
	rows, err := w.store.db.Query(ctx, `SELECT COUNT(*) AS routes FROM projection_routine_webhooks`)
	if err != nil {
		if isNoSuchTable(err) {
			return 0, nil
		}
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return rowInt(rows[0], "routes"), nil
}

// SaveWebhookRoutine creates (routineID == "") or updates a webhook
// routine and returns it plus the plaintext signing secret — non-nil
// only when a new route was minted (create, or conversion from a
// schedule trigger), exactly like the Bun saveRoutine result: the
// secret is shown once, then only sealed ciphertext remains.
//
// Conversion rules mirror routine-store saveRecord: saving webhook
// over a schedule deletes the schedule trigger row; saving over an
// existing webhook keeps route_id, url and secret. The agent-key
// sync/drop on conversion is the caller's seam (teamapi events
// surface does it like Bun's #saveRecord #dropAgentKey) — see the
// package doc.
func (w *WebhookStore) SaveWebhookRoutine(ctx context.Context, agentID, routineID string, input WebhookSaveInput) (WebhookRoutine, *string, error) {
	if err := w.EnsureWebhookSchema(ctx); err != nil {
		return WebhookRoutine{}, nil, err
	}
	if _, err := w.store.ResolveOwner(ctx, "agent", agentID); err != nil {
		return WebhookRoutine{}, nil, err
	}
	if err := ValidateWebhookTriggerFields(input.EventType, input.Filters); err != nil {
		return WebhookRoutine{}, nil, err
	}
	isCreate := routineID == ""

	var existing *WebhookRoutine
	var existingSchedule *Routine
	if !isCreate {
		routine, err := w.LoadWebhookRoutine(ctx, agentID, routineID)
		if err != nil {
			if !IsNotFound(err) {
				return WebhookRoutine{}, nil, err
			}
			// A schedule routine being converted: it must exist, and
			// its fields/created_at carry over (Bun's current record).
			scheduleRoutine, loadErr := w.store.LoadRoutine(ctx, agentID, routineID)
			if loadErr != nil {
				return WebhookRoutine{}, nil, loadErr
			}
			existingSchedule = &scheduleRoutine
		} else {
			existing = &routine
		}
	}

	// Field picking mirrors SaveRoutine: supplied wins, stored kept
	// on update; name/instruction/timezone are required effectively.
	pick := func(supplied *string, stored string) string {
		if supplied != nil {
			return strings.TrimSpace(*supplied)
		}
		return stored
	}
	name, instruction, timezone := "", "", ""
	if existing != nil {
		name, instruction, timezone = existing.Name, existing.Instruction, existing.Timezone
	} else if existingSchedule != nil {
		name, instruction, timezone = existingSchedule.Name, existingSchedule.Instruction, existingSchedule.Timezone
	}
	name = pick(input.Name, name)
	instruction = pick(input.Instruction, instruction)
	timezone = pick(input.Timezone, timezone)
	if name == "" {
		return WebhookRoutine{}, nil, ErrInvalid("name is required")
	}
	if utf8.RuneCountInString(name) > RecurringNameLimit {
		return WebhookRoutine{}, nil, ErrInvalid("name is too long")
	}
	if instruction == "" {
		return WebhookRoutine{}, nil, ErrInvalid("instruction is required")
	}
	if utf8.RuneCountInString(instruction) > OnceInstructionLimit {
		return WebhookRoutine{}, nil, ErrInvalid("instruction is too long")
	}
	if timezone == "" {
		return WebhookRoutine{}, nil, ErrInvalid("timezone is required")
	}
	active := true
	if input.Active != nil {
		active = *input.Active
	} else if existing != nil {
		active = existing.Active
	} else if existingSchedule != nil {
		active = existingSchedule.Active
	}
	limitPolicy := LimitPolicyWait
	if input.LimitPolicy != nil {
		limitPolicy = *input.LimitPolicy
	} else if existing != nil && existing.LimitPolicy != nil {
		limitPolicy = *existing.LimitPolicy
	} else if existingSchedule != nil && existingSchedule.LimitPolicy != nil {
		limitPolicy = *existingSchedule.LimitPolicy
	}
	if err := ValidateLimitPolicy(limitPolicy); err != nil {
		return WebhookRoutine{}, nil, err
	}
	missedPolicy := MissedPolicySkip
	if input.MissedPolicy != nil {
		missedPolicy = *input.MissedPolicy
	} else if existing != nil && existing.MissedPolicy != nil {
		missedPolicy = *existing.MissedPolicy
	} else if existingSchedule != nil && existingSchedule.MissedPolicy != nil {
		missedPolicy = *existingSchedule.MissedPolicy
	}
	if err := ValidateMissedPolicy(missedPolicy); err != nil {
		return WebhookRoutine{}, nil, err
	}
	runIn := RunInChat
	if input.RunIn != nil {
		runIn = *input.RunIn
	} else if existing != nil && existing.RunIn != nil {
		runIn = *existing.RunIn
	} else if existingSchedule != nil && existingSchedule.RunIn != nil {
		runIn = *existingSchedule.RunIn
	}
	if err := ValidateRunIn(runIn); err != nil {
		return WebhookRoutine{}, nil, err
	}

	// A new route (create or conversion) mints a secret and needs a
	// free slot in the host budget.
	var secret *string
	var secretCiphertext *string
	if existing == nil {
		count, err := w.CountWebhookRoutes(ctx)
		if err != nil {
			return WebhookRoutine{}, nil, err
		}
		if count >= WebhookRoutesLimit {
			return WebhookRoutine{}, nil, ErrInvalid("webhook route limit (%d) reached", WebhookRoutesLimit)
		}
		plain, err := GenerateWebhookSecret()
		if err != nil {
			return WebhookRoutine{}, nil, err
		}
		sealed, err := w.seal(plain)
		if err != nil {
			return WebhookRoutine{}, nil, err
		}
		secret, secretCiphertext = &plain, &sealed
	}

	eventType := input.EventType
	if eventType != nil {
		trimmed := strings.TrimSpace(*eventType)
		eventType = &trimmed
	}
	filters := input.Filters
	if filters == nil {
		filters = []WebhookFilter{}
	}
	filtersJSON, err := json.Marshal(filters)
	if err != nil {
		return WebhookRoutine{}, nil, ErrInvalid("webhook settings are invalid")
	}

	nowText := nowRFC3339Millis()
	createdAt := nowText
	if existing != nil && existing.CreatedAt != nil {
		createdAt = *existing.CreatedAt
	} else if existingSchedule != nil && existingSchedule.CreatedAt != nil {
		createdAt = *existingSchedule.CreatedAt
	}
	if isCreate {
		routineID = newUUID()
	}
	activeInt := 0
	if active {
		activeInt = 1
	}
	var eventTypeValue any
	if eventType != nil {
		eventTypeValue = *eventType
	}

	tx, err := w.store.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return WebhookRoutine{}, nil, fmt.Errorf("routines: begin: %w", err)
	}
	rollback := func(err error) (WebhookRoutine, *string, error) {
		_ = tx.Rollback()
		return WebhookRoutine{}, nil, err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO projection_agent_routines
			(routine_id, agent_id, name, instruction, active, timezone, created_at, updated_at,
			 last_event_sequence, limit_policy, missed_policy, run_in)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?,
			 COALESCE((SELECT MAX(last_event_sequence) FROM projection_agent_routines), 0) + 1,
			 ?, ?, ?)
		 ON CONFLICT(routine_id) DO UPDATE SET
			name = excluded.name, instruction = excluded.instruction, active = excluded.active,
			timezone = excluded.timezone, updated_at = excluded.updated_at,
			limit_policy = excluded.limit_policy, missed_policy = excluded.missed_policy,
			run_in = excluded.run_in`,
		routineID, agentID, name, instruction, activeInt, timezone, createdAt, nowText,
		limitPolicy, missedPolicy, runIn)
	if err != nil {
		return rollback(fmt.Errorf("routines: save webhook routine: %w", err))
	}
	// No schedule trigger may survive: the tick must never fire a
	// webhook routine as a schedule.
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM projection_routine_triggers WHERE routine_id = ?", routineID); err != nil {
		return rollback(fmt.Errorf("routines: delete trigger: %w", err))
	}
	if existing != nil {
		var secretValue any
		if secretCiphertext != nil {
			secretValue = *secretCiphertext
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE projection_routine_webhooks
			 SET event_type = ?, filters_json = ?,
				 secret_ciphertext = COALESCE(?, secret_ciphertext),
				 updated_at = ?,
				 last_event_sequence = COALESCE((SELECT MAX(last_event_sequence) FROM projection_routine_webhooks), 0) + 1
			 WHERE routine_id = ?`,
			eventTypeValue, string(filtersJSON), secretValue, nowText, routineID)
	} else {
		_, err = tx.ExecContext(ctx,
			`INSERT INTO projection_routine_webhooks
				(routine_id, route_id, event_type, filters_json, secret_ciphertext, url,
				 created_at, updated_at, last_event_sequence)
			 VALUES (?, ?, ?, ?, ?, NULL, ?, ?,
				 COALESCE((SELECT MAX(last_event_sequence) FROM projection_routine_webhooks), 0) + 1)`,
			routineID, newUUID(), eventTypeValue, string(filtersJSON), *secretCiphertext, nowText, nowText)
	}
	if err != nil {
		return rollback(fmt.Errorf("routines: save webhook route: %w", err))
	}
	if err := tx.Commit(); err != nil {
		return rollback(fmt.Errorf("routines: commit: %w", err))
	}
	saved, err := w.LoadWebhookRoutine(ctx, agentID, routineID)
	if err != nil {
		return WebhookRoutine{}, nil, err
	}
	w.changed(agentID)
	return saved, secret, nil
}

// DeleteWebhookRoutine deletes a webhook routine, its route and its
// receipts (Bun's delete with forget:true), and removes the agent
// key when one exists (best effort, like removeWebhookSecretKey: a
// failed key removal never fails the delete). An unknown routine is
// ErrNotFound — unlike the recurring delete, the Bun events delete
// requires the routine to exist.
func (w *WebhookStore) DeleteWebhookRoutine(ctx context.Context, agentID, routineID string) error {
	if err := w.EnsureWebhookSchema(ctx); err != nil {
		return err
	}
	if _, err := w.LoadWebhookRoutine(ctx, agentID, routineID); err != nil {
		return err
	}
	tx, err := w.store.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("routines: begin: %w", err)
	}
	for _, stmt := range []string{
		"DELETE FROM projection_routine_webhooks WHERE routine_id = ?",
		"DELETE FROM projection_webhook_receipts WHERE owner_kind = 'agent' AND routine_id = ?",
		"DELETE FROM projection_agent_routines WHERE routine_id = ? AND agent_id = ?",
	} {
		args := []any{routineID}
		if strings.Contains(stmt, "agent_id") {
			args = append(args, agentID)
		}
		if _, err := tx.ExecContext(ctx, stmt, args...); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("routines: delete webhook routine: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("routines: commit: %w", err)
	}
	w.dropAgentKey(ctx, agentID, routineID)
	w.changed(agentID)
	return nil
}

func (w *WebhookStore) dropAgentKey(ctx context.Context, agentID, routineID string) {
	if w.keys == nil {
		return
	}
	name := WebhookSecretKeyName(routineID)
	has, err := w.keys.Has(ctx, agentID, name)
	if err == nil && has {
		_ = w.keys.Remove(ctx, agentID, name)
	}
}

// routeRow is the stored route behind a routine: its id and sealed
// secret. The plaintext is only ever produced by openRouteSecret.
type routeRow struct {
	routeID          string
	secretCiphertext string
}

func (w *WebhookStore) requireRoute(ctx context.Context, owner Owner, routineID string) (routeRow, error) {
	if err := w.EnsureWebhookSchema(ctx); err != nil {
		return routeRow{}, err
	}
	if owner.Kind != "agent" {
		return routeRow{}, ErrNotFound("channel not found")
	}
	rows, err := w.store.db.Query(ctx,
		`SELECT w.route_id, w.secret_ciphertext `+webhookRowFrom+`
		 WHERE r.routine_id = ? AND r.agent_id = ? LIMIT 1`, routineID, owner.ID)
	if err != nil {
		if isNoSuchTable(err) {
			return routeRow{}, ErrNotFound("routine not found")
		}
		return routeRow{}, err
	}
	if len(rows) == 0 {
		return routeRow{}, ErrNotFound("routine not found")
	}
	return routeRow{
		routeID:          rowString(rows[0], "route_id"),
		secretCiphertext: rowString(rows[0], "secret_ciphertext"),
	}, nil
}

func (w *WebhookStore) openRouteSecret(ciphertext string) (string, error) {
	if w.cipher == nil {
		return "", ErrInvalid("webhook secrets are not available on this host")
	}
	secret, err := w.cipher.Open(ciphertext)
	if err != nil {
		return "", fmt.Errorf("routines: webhook secret unreadable: %w", err)
	}
	return secret, nil
}

// routeSecret decrypts the signing secret of one routine (the test
// route signs with it; delivery verification uses it too). The
// caller must never log or persist the plaintext.
func (w *WebhookStore) routeSecret(ctx context.Context, owner Owner, routineID string) (string, string, error) {
	route, err := w.requireRoute(ctx, owner, routineID)
	if err != nil {
		return "", "", err
	}
	secret, err := w.openRouteSecret(route.secretCiphertext)
	if err != nil {
		return "", "", err
	}
	return route.routeID, secret, nil
}

func (w *WebhookStore) rotateStoredSecret(ctx context.Context, owner Owner, routineID, sealed string) error {
	rows, err := w.store.db.Query(ctx,
		`SELECT r.routine_id FROM projection_agent_routines r
		 JOIN projection_routine_webhooks w ON w.routine_id = r.routine_id
		 WHERE r.routine_id = ? AND r.agent_id = ? LIMIT 1`, routineID, owner.ID)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return ErrNotFound("routine not found")
	}
	_, err = w.store.db.Exec(ctx,
		"UPDATE projection_routine_webhooks SET secret_ciphertext = ?, updated_at = ? WHERE routine_id = ?",
		sealed, nowRFC3339Millis(), routineID)
	if err != nil {
		return fmt.Errorf("routines: rotate webhook secret: %w", err)
	}
	return nil
}

// replaceSecret is Bun's #replaceSecret: seal and store the new
// secret, then sync the agent key when the routine has one (or when
// give is set) — rolling the stored secret back if the key save
// fails, so the agent never holds a dead secret while the route
// holds a different one. On give-to-agent the key save always runs.
func (w *WebhookStore) replaceSecret(ctx context.Context, owner Owner, routineID, secret string, give bool) error {
	old, err := w.requireRoute(ctx, owner, routineID)
	if err != nil {
		return err
	}
	sealed, err := w.seal(secret)
	if err != nil {
		return err
	}
	keep := false
	name := WebhookSecretKeyName(routineID)
	if w.keys != nil && owner.Kind == "agent" {
		if give {
			keep = true
		} else if has, hasErr := w.keys.Has(ctx, owner.ID, name); hasErr == nil && has {
			keep = true
		}
	}
	if err := w.rotateStoredSecret(ctx, owner, routineID, sealed); err != nil {
		return err
	}
	if !keep {
		return nil
	}
	if err := w.keys.Save(ctx, owner.ID, name, secret); err != nil {
		// Roll back to the old sealed secret (best effort, Bun logs
		// and continues when even that fails).
		_ = w.rotateStoredSecret(ctx, owner, routineID, old.secretCiphertext)
		return fmt.Errorf("routines: save webhook secret key: %w", err)
	}
	return nil
}

// RotateWebhookSecret mints a new signing secret for a webhook
// routine and returns the plaintext once (the events rotate-secret
// producer). The old secret stops working immediately; an agent key
// holding the secret is updated in place.
func (w *WebhookStore) RotateWebhookSecret(ctx context.Context, owner Owner, routineID string) (string, error) {
	secret, err := GenerateWebhookSecret()
	if err != nil {
		return "", err
	}
	if err := w.replaceSecret(ctx, owner, routineID, secret, false); err != nil {
		return "", err
	}
	return secret, nil
}

// SetWebhookSecret replaces a routine's signing secret with the
// sender's own (webhook-sender-secret-v1): the trimmed secret must
// match the printable pattern, or the call is invalid_request. The
// previous secret stops working immediately.
func (w *WebhookStore) SetWebhookSecret(ctx context.Context, owner Owner, routineID, secret string) error {
	trimmed := strings.TrimSpace(secret)
	if !senderSecretFullMatch(trimmed) {
		return ErrInvalid("sender secret is invalid")
	}
	return w.replaceSecret(ctx, owner, routineID, trimmed, false)
}

func senderSecretFullMatch(secret string) bool {
	if len(secret) < 16 || len(secret) > 1024 {
		return false
	}
	for i := 0; i < len(secret); i++ {
		if secret[i] < 0x21 || secret[i] > 0x7e {
			return false
		}
	}
	return true
}

// GiveSecretToAgent rotates the routine's secret and saves the new
// one as an API key of the owning agent only (webhook-agent-secret-
// v1): it returns the key name (WEBHOOK_SECRET_<ROUTINEID>), never
// the secret. It refuses honestly — before rotating anything — when
// the owner is not an agent or no agent-key producer is wired.
func (w *WebhookStore) GiveSecretToAgent(ctx context.Context, owner Owner, routineID string) (string, error) {
	if owner.Kind != "agent" || w.keys == nil {
		return "", ErrInvalid("giving the webhook secret to an agent is not available for this routine")
	}
	// The routine must exist and be a webhook routine.
	if _, err := w.requireRoute(ctx, owner, routineID); err != nil {
		return "", err
	}
	secret, err := GenerateWebhookSecret()
	if err != nil {
		return "", err
	}
	if err := w.replaceSecret(ctx, owner, routineID, secret, true); err != nil {
		return "", err
	}
	return WebhookSecretKeyName(routineID), nil
}

// --- receipts --------------------------------------------------------

// WebhookReceipt is one received delivery in the events activity
// wire shape: kind "received", the delivery id, the outcome and the
// receipt time. It never carries a body or a secret.
type WebhookReceipt struct {
	Kind       string  `json:"kind"`
	ID         string  `json:"id"`
	DeliveryID string  `json:"deliveryId"`
	EventType  string  `json:"eventType"`
	Status     string  `json:"status"`
	Reason     *string `json:"reason"`
	RunID      *string `json:"runId"`
	OccurredAt string  `json:"occurredAt"`
}

// ListReceipts returns a routine's receipts, newest first, capped
// at limit (the events activity producer).
func (w *WebhookStore) ListReceipts(ctx context.Context, owner Owner, routineID string, limit int) ([]WebhookReceipt, error) {
	if err := w.EnsureWebhookSchema(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := w.store.db.Query(ctx,
		`SELECT receipt_id, delivery_id, event_type, status, reason, run_id, received_at
		 FROM projection_webhook_receipts
		 WHERE owner_kind = ? AND routine_id = ?
		 ORDER BY received_at DESC, receipt_id LIMIT ?`, owner.Kind, routineID, limit)
	if err != nil {
		if isNoSuchTable(err) {
			return []WebhookReceipt{}, nil
		}
		return nil, err
	}
	out := make([]WebhookReceipt, 0, len(rows))
	for _, row := range rows {
		out = append(out, WebhookReceipt{
			Kind:       "received",
			ID:         rowString(row, "receipt_id"),
			DeliveryID: rowString(row, "delivery_id"),
			EventType:  rowString(row, "event_type"),
			Status:     rowString(row, "status"),
			Reason:     rowStringPtr(row, "reason"),
			RunID:      rowStringPtr(row, "run_id"),
			OccurredAt: rowString(row, "received_at"),
		})
	}
	return out, nil
}

func webhookReceiptCutoff(receivedAt time.Time) time.Time {
	return receivedAt.Add(-WebhookReceiptRetention)
}

func (w *WebhookStore) hasReceipt(ctx context.Context, ownerKind, routineID, deliveryID string, receivedAt time.Time) (bool, error) {
	cutoff := webhookReceiptCutoff(receivedAt).UTC().Format("2006-01-02T15:04:05.000Z")
	rows, err := w.store.db.Query(ctx,
		`SELECT 1 AS found FROM projection_webhook_receipts
		 WHERE owner_kind = ? AND routine_id = ? AND delivery_id = ? AND received_at >= ? LIMIT 1`,
		ownerKind, routineID, deliveryID, cutoff)
	if err != nil {
		return false, err
	}
	return len(rows) > 0, nil
}

func (w *WebhookStore) insertReceipt(ctx context.Context, ownerKind, routineID, deliveryID, eventType, status string, reason, runID *string, receivedAt time.Time) error {
	cutoff := webhookReceiptCutoff(receivedAt).UTC().Format("2006-01-02T15:04:05.000Z")
	if _, err := w.store.db.Exec(ctx,
		"DELETE FROM projection_webhook_receipts WHERE received_at < ?", cutoff); err != nil {
		return err
	}
	var reasonValue, runValue any
	if reason != nil {
		reasonValue = *reason
	}
	if runID != nil {
		runValue = *runID
	}
	_, err := w.store.db.Exec(ctx,
		`INSERT INTO projection_webhook_receipts
			(receipt_id, owner_kind, routine_id, delivery_id, event_type, status, reason, run_id, received_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		newUUID(), ownerKind, routineID, deliveryID, eventType, status, reasonValue, runValue,
		receivedAt.UTC().Format("2006-01-02T15:04:05.000Z"))
	if err != nil {
		return fmt.Errorf("routines: insert webhook receipt: %w", err)
	}
	return nil
}
