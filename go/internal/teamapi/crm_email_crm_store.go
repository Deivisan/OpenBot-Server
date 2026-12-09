package teamapi

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// CRM SQLite store: the crm_* tables of Bun migration 0063-crm.ts
// in the shared userData database, and the CrmStore/CrmWrite
// semantics of src/backend/crm/crm-store.ts ported operation by
// operation. The enabled flag lives in openbot-crm-v1.json
// (PreferenceStore {version:1, enabled}, crm-preference-store.ts).
// Stripe source rows are read (overview.sources, source-owned
// edit refusals) but never written here — the source routes are
// deferred in crm_email.go.

// crmSchemaDDL is migration 0063 verbatim, one statement per
// entry (the Bun text is exec'd whole; the Go driver runs them
// singly). IF NOT EXISTS throughout, because the same text is
// the migration and the tail of the latest schema.
var crmSchemaDDL = []string{
	`CREATE TABLE IF NOT EXISTS crm_counters (
		name TEXT NOT NULL PRIMARY KEY CHECK(name IN ('customer', 'payment')),
		value INTEGER NOT NULL CHECK(value >= 0)
	)`,
	`CREATE TABLE IF NOT EXISTS crm_statuses (
		status_id TEXT NOT NULL PRIMARY KEY
		  CHECK(length(status_id) = 32 OR status_id IN ('lead', 'customer', 'former')),
		label TEXT COLLATE NOCASE UNIQUE CHECK(label IS NULL OR length(label) BETWEEN 1 AND 80),
		tone TEXT NOT NULL
		  CHECK(tone IN ('info-light', 'secondary', 'outline', 'warning-light', 'success-light', 'primary-light')),
		position INTEGER NOT NULL CHECK(position >= 0),
		created_at TEXT NOT NULL,
		CHECK((status_id IN ('lead', 'customer', 'former')) = (label IS NULL))
	)`,
	`INSERT OR IGNORE INTO crm_statuses (status_id, label, tone, position, created_at) VALUES
		('lead', NULL, 'info-light', 0, '1970-01-01T00:00:00.000Z')`,
	`INSERT OR IGNORE INTO crm_statuses (status_id, label, tone, position, created_at) VALUES
		('customer', NULL, 'secondary', 1, '1970-01-01T00:00:00.000Z')`,
	`INSERT OR IGNORE INTO crm_statuses (status_id, label, tone, position, created_at) VALUES
		('former', NULL, 'outline', 2, '1970-01-01T00:00:00.000Z')`,
	`CREATE TABLE IF NOT EXISTS crm_sources (
		source_id TEXT NOT NULL PRIMARY KEY CHECK(length(source_id) = 32),
		kind TEXT NOT NULL UNIQUE CHECK(kind IN ('stripe')),
		test_mode INTEGER NOT NULL CHECK(test_mode IN (0, 1)),
		account_label TEXT NOT NULL DEFAULT '' CHECK(length(account_label) <= 200),
		key_hint TEXT NOT NULL CHECK(length(key_hint) <= 8),
		state TEXT NOT NULL CHECK(state IN ('syncing', 'ok', 'error')),
		error_code TEXT CHECK(error_code IS NULL OR error_code IN ('invalid-key', 'permission', 'rate-limited',
		  'network', 'stripe')),
		synced_at TEXT,
		skipped_json TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(skipped_json)),
		connected_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS crm_source_ignored (
		source_ref TEXT NOT NULL PRIMARY KEY CHECK(length(source_ref) BETWEEN 1 AND 255)
	) WITHOUT ROWID`,
	`CREATE TABLE IF NOT EXISTS crm_customers (
		customer_id TEXT NOT NULL PRIMARY KEY CHECK(length(customer_id) = 32),
		number INTEGER NOT NULL UNIQUE CHECK(number >= 1),
		name TEXT NOT NULL CHECK(length(name) BETWEEN 1 AND 200),
		status_id TEXT NOT NULL REFERENCES crm_statuses(status_id),
		owner_agent_id TEXT CHECK(owner_agent_id IS NULL OR length(owner_agent_id) BETWEEN 1 AND 255),
		method TEXT CHECK(method IS NULL OR method IN ('stripe', 'transfer', 'crypto', 'paypal', 'cash')),
		currency TEXT NOT NULL CHECK(length(currency) = 3 AND currency GLOB '[A-Z][A-Z][A-Z]'),
		contact_name TEXT NOT NULL DEFAULT '' CHECK(length(contact_name) <= 500),
		contact_email TEXT NOT NULL DEFAULT '' CHECK(length(contact_email) <= 500),
		phone TEXT NOT NULL DEFAULT '' CHECK(length(phone) <= 500),
		billing_email TEXT NOT NULL DEFAULT '' CHECK(length(billing_email) <= 500),
		domain TEXT NOT NULL DEFAULT '' CHECK(length(domain) <= 500),
		tax_id TEXT NOT NULL DEFAULT '' CHECK(length(tax_id) <= 500),
		address TEXT NOT NULL DEFAULT '' CHECK(length(address) <= 500),
		stripe_customer_id TEXT NOT NULL DEFAULT '' CHECK(length(stripe_customer_id) <= 500),
		notes TEXT NOT NULL DEFAULT '' CHECK(length(notes) <= 4000),
		search_text TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(search_text)),
		source_id TEXT REFERENCES crm_sources(source_id) ON DELETE SET NULL,
		source_ref TEXT CHECK(source_ref IS NULL OR length(source_ref) BETWEEN 1 AND 255),
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		revision INTEGER NOT NULL DEFAULT 1 CHECK(revision >= 1)
	)`,
	`CREATE INDEX IF NOT EXISTS crm_customers_status ON crm_customers(status_id)`,
	`CREATE INDEX IF NOT EXISTS crm_customers_stripe ON crm_customers(stripe_customer_id) WHERE stripe_customer_id <> ''`,
	`CREATE UNIQUE INDEX IF NOT EXISTS crm_customers_source ON crm_customers(source_ref) WHERE source_ref IS NOT NULL`,
	`CREATE TABLE IF NOT EXISTS crm_tags (
		tag_id TEXT NOT NULL PRIMARY KEY CHECK(length(tag_id) = 32),
		label TEXT NOT NULL COLLATE NOCASE UNIQUE CHECK(length(label) BETWEEN 1 AND 40),
		created_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS crm_customer_tags (
		customer_id TEXT NOT NULL REFERENCES crm_customers(customer_id) ON DELETE CASCADE,
		tag_id TEXT NOT NULL REFERENCES crm_tags(tag_id) ON DELETE CASCADE,
		PRIMARY KEY (customer_id, tag_id)
	) WITHOUT ROWID`,
	`CREATE INDEX IF NOT EXISTS crm_customer_tags_tag ON crm_customer_tags(tag_id)`,
	`CREATE TABLE IF NOT EXISTS crm_plans (
		plan_id TEXT NOT NULL PRIMARY KEY CHECK(length(plan_id) = 32),
		customer_id TEXT NOT NULL REFERENCES crm_customers(customer_id) ON DELETE CASCADE,
		name TEXT NOT NULL CHECK(length(name) BETWEEN 1 AND 80),
		amount_minor INTEGER NOT NULL CHECK(amount_minor BETWEEN 0 AND 1000000000000),
		every TEXT NOT NULL CHECK(every IN ('month', 'quarter', 'year', 'once')),
		starts_on TEXT NOT NULL CHECK(starts_on GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
		ends_on TEXT CHECK(ends_on IS NULL OR (ends_on GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'
		  AND ends_on >= starts_on)),
		source_id TEXT REFERENCES crm_sources(source_id) ON DELETE SET NULL,
		source_ref TEXT CHECK(source_ref IS NULL OR length(source_ref) BETWEEN 1 AND 255),
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS crm_plans_customer ON crm_plans(customer_id)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS crm_plans_source ON crm_plans(source_ref) WHERE source_ref IS NOT NULL`,
	`CREATE TABLE IF NOT EXISTS crm_payments (
		payment_id TEXT NOT NULL PRIMARY KEY CHECK(length(payment_id) = 32),
		number INTEGER NOT NULL UNIQUE CHECK(number >= 1),
		customer_id TEXT NOT NULL REFERENCES crm_customers(customer_id) ON DELETE CASCADE,
		plan_id TEXT REFERENCES crm_plans(plan_id) ON DELETE SET NULL,
		label TEXT NOT NULL CHECK(length(label) BETWEEN 1 AND 80),
		amount_minor INTEGER NOT NULL CHECK(amount_minor BETWEEN 0 AND 1000000000000),
		due_on TEXT NOT NULL CHECK(due_on GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
		paid_at TEXT CHECK(paid_at IS NULL OR length(paid_at) BETWEEN 1 AND 64),
		method TEXT CHECK(method IS NULL OR method IN ('stripe', 'transfer', 'crypto', 'paypal', 'cash')),
		source_id TEXT REFERENCES crm_sources(source_id) ON DELETE SET NULL,
		source_ref TEXT CHECK(source_ref IS NULL OR length(source_ref) BETWEEN 1 AND 255),
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS crm_payments_source ON crm_payments(source_ref) WHERE source_ref IS NOT NULL`,
	`CREATE INDEX IF NOT EXISTS crm_payments_open ON crm_payments(due_on, number) WHERE paid_at IS NULL`,
	`CREATE INDEX IF NOT EXISTS crm_payments_paid ON crm_payments(paid_at, number) WHERE paid_at IS NOT NULL`,
	`CREATE INDEX IF NOT EXISTS crm_payments_customer ON crm_payments(customer_id, due_on)`,
	`CREATE INDEX IF NOT EXISTS crm_payments_plan ON crm_payments(plan_id) WHERE plan_id IS NOT NULL`,
	`CREATE TABLE IF NOT EXISTS crm_activity (
		activity_id TEXT NOT NULL PRIMARY KEY CHECK(length(activity_id) = 32),
		customer_id TEXT NOT NULL REFERENCES crm_customers(customer_id) ON DELETE CASCADE,
		actor_kind TEXT NOT NULL CHECK(actor_kind IN ('person', 'agent', 'source')),
		actor_id TEXT CHECK(actor_id IS NULL OR length(actor_id) BETWEEN 1 AND 255),
		actor_name TEXT CHECK(actor_name IS NULL OR length(actor_name) <= 200),
		kind TEXT NOT NULL CHECK(length(kind) BETWEEN 1 AND 48),
		details_json TEXT NOT NULL CHECK(json_valid(details_json)),
		proposed_by TEXT CHECK(proposed_by IS NULL OR length(proposed_by) BETWEEN 1 AND 255),
		created_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS crm_activity_customer ON crm_activity(customer_id, created_at DESC, activity_id DESC)`,
	`CREATE TABLE IF NOT EXISTS crm_proposals (
		proposal_id TEXT NOT NULL PRIMARY KEY CHECK(length(proposal_id) = 32),
		agent_id TEXT NOT NULL CHECK(length(agent_id) BETWEEN 1 AND 255),
		customer_id TEXT REFERENCES crm_customers(customer_id) ON DELETE CASCADE,
		thread_id TEXT CHECK(thread_id IS NULL OR length(thread_id) BETWEEN 1 AND 255),
		reason TEXT NOT NULL CHECK(length(reason) <= 1000),
		change_json TEXT NOT NULL CHECK(json_valid(change_json)),
		state TEXT NOT NULL DEFAULT 'pending' CHECK(state IN ('pending', 'approved', 'rejected')),
		created_at TEXT NOT NULL,
		decided_at TEXT,
		decided_by_id TEXT,
		decided_by_name TEXT,
		CHECK((state = 'pending') = (decided_at IS NULL))
	)`,
	`CREATE INDEX IF NOT EXISTS crm_proposals_pending ON crm_proposals(created_at DESC, proposal_id DESC)
		WHERE state = 'pending'`,
	`CREATE INDEX IF NOT EXISTS crm_proposals_agent ON crm_proposals(agent_id) WHERE state = 'pending'`,
	`CREATE INDEX IF NOT EXISTS crm_proposals_customer ON crm_proposals(customer_id) WHERE customer_id IS NOT NULL`,
	`CREATE TABLE IF NOT EXISTS crm_private_fields (
		field TEXT NOT NULL PRIMARY KEY CHECK(field IN ('name', 'contactName', 'contactEmail', 'phone',
		  'billingEmail', 'domain', 'taxId', 'address', 'stripeCustomerId', 'notes', 'amounts', 'dates', 'status',
		  'tags', 'plans', 'method', 'owner'))
	)`,
	`CREATE TABLE IF NOT EXISTS crm_agent_access (
		agent_id TEXT NOT NULL PRIMARY KEY CHECK(length(agent_id) BETWEEN 1 AND 255),
		granted_at TEXT NOT NULL
	)`,
}

// CRM constants (ipc-crm.ts CRM_LIMITS and friends).
const (
	crmLimitName             = 200
	crmLimitText             = 500
	crmLimitNotes            = 4000
	crmLimitLabel            = 80
	crmLimitTag              = 40
	crmLimitStatuses         = 50
	crmLimitTags             = 500
	crmLimitCustomerTags     = 50
	crmLimitCustomerPlans    = 50
	crmLimitAgents           = 500
	crmLimitPage             = 500
	crmLimitPaymentIDs       = 500
	crmLimitSplitParts       = 24
	crmLimitPendingProposals = 500
	crmLimitAmountMinor      = 1_000_000_000_000
	crmActivityPageSize      = 100
	// crmSettingsFileName is the Bun CRM_PREFERENCE_FILE.
	crmSettingsFileName = "openbot-crm-v1.json"
)

var crmTextFields = []string{
	"name", "contactName", "contactEmail", "phone", "billingEmail",
	"domain", "taxId", "address", "stripeCustomerId", "notes",
}

var crmTextColumns = map[string]string{
	"name":             "name",
	"contactName":      "contact_name",
	"contactEmail":     "contact_email",
	"phone":            "phone",
	"billingEmail":     "billing_email",
	"domain":           "domain",
	"taxId":            "tax_id",
	"address":          "address",
	"stripeCustomerId": "stripe_customer_id",
	"notes":            "notes",
}

var crmPrivateFields = []string{
	"name", "contactName", "contactEmail", "phone", "billingEmail",
	"domain", "taxId", "address", "stripeCustomerId", "notes",
	"amounts", "dates", "status", "tags", "plans", "method", "owner",
}

var crmTones = []string{"info-light", "secondary", "outline", "warning-light", "success-light", "primary-light"}

func crmOneOf(value string, choices ...string) bool {
	for _, c := range choices {
		if value == c {
			return true
		}
	}
	return false
}

func crmIsMethod(v string) bool {
	return crmOneOf(v, "stripe", "transfer", "crypto", "paypal", "cash")
}

func crmIsEvery(v string) bool { return crmOneOf(v, "month", "quarter", "year", "once") }

var crmBuiltinStatuses = map[string]bool{"lead": true, "customer": true, "former": true}

// crmRefusal is a CrmError (crm-handle.ts): code "missing" maps
// to HTTP 404, "refused" to 400 (route-crm.ts run()).
type crmRefusal struct {
	missing bool
	message string
}

func (e *crmRefusal) Error() string { return e.message }

func crmMissing(message string) error { return &crmRefusal{missing: true, message: message} }
func crmRefused(message string) error { return &crmRefusal{message: message} }
func crmCustomerMissing() error       { return crmMissing("customer not found") }
func crmPlanMissing() error           { return crmMissing("plan not found") }
func crmPaymentMissing() error        { return crmMissing("payment not found") }
func crmStatusMissing() error         { return crmMissing("status not found") }
func crmTagMissing() error            { return crmMissing("tag not found") }
func crmProposalMissing() error       { return crmMissing("proposal not found") }
func crmSourceOwned() error           { return crmRefused("row is owned by a connected source") }
func crmInvalidChange() error         { return crmRefused("invalid CRM change") }
func crmBadCursor() error             { return crmRefused("invalid CRM cursor") }

// crmHTTPError maps a refusal (or a wrapped one) to the wire
// error: missing -> 404 not_found, refused -> 400
// invalid_request (route-crm.ts: error.code === "missing" ? 404
// : 400).
func crmHTTPError(err error) error {
	var refusal *crmRefusal
	if errors.As(err, &refusal) {
		if refusal.missing {
			return errNotFound(refusal.message)
		}
		return errInvalid(refusal.message)
	}
	return err
}

// Wire shapes (ipc-crm.ts).

type CrmStatus struct {
	ID    string  `json:"id"`
	Label *string `json:"label"`
	Tone  string  `json:"tone"`
}

type CrmTag struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type CrmPlan struct {
	ID          string  `json:"id"`
	CustomerID  string  `json:"customerId"`
	Name        string  `json:"name"`
	AmountMinor int64   `json:"amountMinor"`
	Every       string  `json:"every"`
	StartsOn    string  `json:"startsOn"`
	EndsOn      *string `json:"endsOn"`
	Source      *string `json:"source"`
}

type CrmCustomer struct {
	Name             string    `json:"name"`
	ContactName      string    `json:"contactName"`
	ContactEmail     string    `json:"contactEmail"`
	Phone            string    `json:"phone"`
	BillingEmail     string    `json:"billingEmail"`
	Domain           string    `json:"domain"`
	TaxID            string    `json:"taxId"`
	Address          string    `json:"address"`
	StripeCustomerID string    `json:"stripeCustomerId"`
	Notes            string    `json:"notes"`
	ID               string    `json:"id"`
	Number           int64     `json:"number"`
	StatusID         string    `json:"statusId"`
	OwnerAgentID     *string   `json:"ownerAgentId"`
	Method           *string   `json:"method"`
	Currency         string    `json:"currency"`
	TagIDs           []string  `json:"tagIds"`
	Plans            []CrmPlan `json:"plans"`
	CreatedAt        string    `json:"createdAt"`
	UpdatedAt        string    `json:"updatedAt"`
	Revision         int64     `json:"revision"`
	PaidMinor        int64     `json:"paidMinor"`
	OpenMinor        int64     `json:"openMinor"`
	LateMinor        int64     `json:"lateMinor"`
	NextDueOn        *string   `json:"nextDueOn"`
	LastPaidAt       *string   `json:"lastPaidAt"`
	Source           *string   `json:"source"`
}

type CrmPayment struct {
	ID          string  `json:"id"`
	Number      int64   `json:"number"`
	CustomerID  string  `json:"customerId"`
	PlanID      *string `json:"planId"`
	Label       string  `json:"label"`
	AmountMinor int64   `json:"amountMinor"`
	Currency    string  `json:"currency"`
	DueOn       string  `json:"dueOn"`
	PaidAt      *string `json:"paidAt"`
	Method      *string `json:"method"`
	Source      *string `json:"source"`
}

type CrmActor struct {
	Kind string  `json:"kind"`
	ID   *string `json:"id"`
	Name *string `json:"name"`
}

type CrmActivity struct {
	ID         string         `json:"id"`
	CustomerID string         `json:"customerId"`
	Actor      CrmActor       `json:"actor"`
	Kind       string         `json:"kind"`
	Details    map[string]any `json:"details"`
	ProposedBy *string        `json:"proposedBy"`
	CreatedAt  string         `json:"createdAt"`
}

type CrmProposal struct {
	ID         string          `json:"id"`
	AgentID    string          `json:"agentId"`
	CustomerID *string         `json:"customerId"`
	ThreadID   *string         `json:"threadId"`
	Reason     string          `json:"reason"`
	Change     json.RawMessage `json:"change"`
	CreatedAt  string          `json:"createdAt"`
}

type CrmSource struct {
	ID           string  `json:"id"`
	Kind         string  `json:"kind"`
	TestMode     bool    `json:"testMode"`
	AccountLabel string  `json:"accountLabel"`
	KeyHint      string  `json:"keyHint"`
	State        string  `json:"state"`
	ErrorCode    *string `json:"errorCode"`
	SyncedAt     *string `json:"syncedAt"`
	ConnectedAt  string  `json:"connectedAt"`
	Skipped      struct {
		Currency int64 `json:"currency"`
		Interval int64 `json:"interval"`
		Limit    int64 `json:"limit"`
	} `json:"skipped"`
}

type CrmOverview struct {
	Statuses      []CrmStatus   `json:"statuses"`
	Tags          []CrmTag      `json:"tags"`
	PrivateFields []string      `json:"privateFields"`
	AgentIDs      []string      `json:"agentIds"`
	Proposals     []CrmProposal `json:"proposals"`
	Sources       []CrmSource   `json:"sources"`
}

// CrmApplyResult is {ok:true,id} or {ok:false,conflict:"revision"}
// (ipc-crm.ts isCrmApplyResult requires the id key present on
// the ok branch, null included).
type CrmApplyResult struct {
	OK       bool    `json:"ok"`
	ID       *string `json:"id"`
	Conflict string  `json:"conflict,omitempty"`
}

// Internal records.

type crmCustomerRecord struct {
	Name, ContactName, ContactEmail, Phone, BillingEmail string
	Domain, TaxID, Address, StripeCustomerID, Notes      string
	ID                                                   string
	Number                                               int64
	StatusID                                             string
	OwnerAgentID                                         *string
	Method                                               *string
	Currency                                             string
	CreatedAt, UpdatedAt                                 string
	Revision                                             int64
	SourceID                                             *string
	SourceRef                                            *string
}

func (r *crmCustomerRecord) text(field string) string {
	switch field {
	case "name":
		return r.Name
	case "contactName":
		return r.ContactName
	case "contactEmail":
		return r.ContactEmail
	case "phone":
		return r.Phone
	case "billingEmail":
		return r.BillingEmail
	case "domain":
		return r.Domain
	case "taxId":
		return r.TaxID
	case "address":
		return r.Address
	case "stripeCustomerId":
		return r.StripeCustomerID
	case "notes":
		return r.Notes
	}
	return ""
}

func (r *crmCustomerRecord) setText(field, value string) {
	switch field {
	case "name":
		r.Name = value
	case "contactName":
		r.ContactName = value
	case "contactEmail":
		r.ContactEmail = value
	case "phone":
		r.Phone = value
	case "billingEmail":
		r.BillingEmail = value
	case "domain":
		r.Domain = value
	case "taxId":
		r.TaxID = value
	case "address":
		r.Address = value
	case "stripeCustomerId":
		r.StripeCustomerID = value
	case "notes":
		r.Notes = value
	}
}

type crmPaymentRecord struct {
	CrmPayment
	SourceID *string
}

// CrmStore is the CRM SQLite store plus the settings flag.
type CrmStore struct {
	db           *store.DB
	now          func() time.Time
	settingsPath string

	mu      sync.Mutex
	enabled bool
}

// NewCrmStore builds the store over the shared database and
// loads openbot-crm-v1.json (missing/corrupt reads as disabled,
// the PreferenceStore default).
func NewCrmStore(db *store.DB, userData string) (*CrmStore, error) {
	s := &CrmStore{db: db, now: time.Now, settingsPath: filepath.Join(userData, crmSettingsFileName)}
	data, err := os.ReadFile(s.settingsPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return s, fmt.Errorf("crm settings: %w", err)
		}
		return s, nil
	}
	var file struct {
		Version *int64 `json:"version"`
		Enabled *bool  `json:"enabled"`
	}
	if json.Unmarshal(data, &file) == nil && file.Version != nil && *file.Version == 1 &&
		file.Enabled != nil {
		s.enabled = *file.Enabled
	}
	return s, nil
}

func (s *CrmStore) today() string {
	return s.now().Format("2006-01-02")
}

func (s *CrmStore) timestamp() string {
	return crmISOTime(s.now())
}

// crmISOTime formats t as JS toISOString (UTC, millisecond
// precision, Z suffix).
func crmISOTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000") + "Z"
}

// crmParseTimestamp accepts what JS Date.parse accepts for the
// shapes clients send (ISO 8601) and re-emits toISOString form.
// Returns false for anything else (isCrmTimestamp).
func crmParseTimestamp(value string) (string, bool) {
	if utf16Len(value) > 64 {
		return "", false
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, value); err == nil {
			return crmISOTime(t), true
		}
	}
	return "", false
}

// crmIsDate is isCrmDate: ^\d{4}-\d{2}-\d{2}$ and a real day.
func crmIsDate(value string) bool {
	if len(value) != 10 || value[4] != '-' || value[7] != '-' {
		return false
	}
	for i, c := range value {
		if i == 4 || i == 7 {
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	t, err := time.Parse("2006-01-02", value)
	return err == nil && t.Format("2006-01-02") == value
}

func crmIsCurrency(v string) bool {
	if len(v) != 3 {
		return false
	}
	for _, c := range v {
		if c < 'A' || c > 'Z' {
			return false
		}
	}
	return true
}

func crmIsIdentifier(v string) bool {
	return v != "" && utf16Len(v) <= 128
}

func newCrmID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%x", b[:])
}

// addCrmMonths mirrors addCrmMonths (crm-store.ts): add months
// to a YYYY-MM-DD date, clamping the day to the target month.
func addCrmMonths(date string, months int) (string, bool) {
	year, _ := strconv.Atoi(date[0:4])
	month, _ := strconv.Atoi(date[5:7])
	day, _ := strconv.Atoi(date[8:10])
	total := year*12 + month - 1 + months
	y := total / 12
	m := total%12 + 1
	if y > 9999 {
		return "", false
	}
	lastDay := time.Date(y, time.Month(m)+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if day > lastDay {
		day = lastDay
	}
	return fmt.Sprintf("%04d-%02d-%02d", y, m, day), true
}

// Cursors: base64url(JSON [key, value]) (encodeCrmCursor).

func encodeCrmCursor(key string, number int64) string {
	body, _ := json.Marshal([]any{key, number})
	return base64.RawURLEncoding.EncodeToString(body)
}

func encodeCrmTextCursor(createdAt, id string) string {
	body, _ := json.Marshal([]string{createdAt, id})
	return base64.RawURLEncoding.EncodeToString(body)
}

func decodeCrmCursor(cursor string) (string, any, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		// Tolerate padded input the way Buffer's base64url does.
		raw, err = base64.URLEncoding.DecodeString(cursor)
		if err != nil {
			return "", nil, crmBadCursor()
		}
	}
	var value []any
	if err := json.Unmarshal(raw, &value); err != nil || len(value) != 2 {
		return "", nil, crmBadCursor()
	}
	key, ok := value[0].(string)
	if !ok {
		return "", nil, crmBadCursor()
	}
	return key, value[1], nil
}

func decodeCrmNumberCursor(cursor string) (string, int64, error) {
	key, value, err := decodeCrmCursor(cursor)
	if err != nil {
		return "", 0, err
	}
	f, ok := value.(float64)
	if !ok || f != float64(int64(f)) {
		return "", 0, crmBadCursor()
	}
	return key, int64(f), nil
}

func decodeCrmTextCursor(cursor string) (string, string, error) {
	key, value, err := decodeCrmCursor(cursor)
	if err != nil {
		return "", "", err
	}
	s, ok := value.(string)
	if !ok {
		return "", "", crmBadCursor()
	}
	return key, s, nil
}

// EnsureSchema creates the CRM tables when missing (the
// workflows-store pattern: cheap when present, runs at the
// start of every store method).
func (s *CrmStore) EnsureSchema(ctx context.Context) error {
	for _, ddl := range crmSchemaDDL {
		if _, err := s.db.SQL.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("crm: ensure schema: %w", err)
		}
	}
	return nil
}

// Settings reads the enabled flag; SetSettings persists it
// (always writes the file, like the Bun PreferenceStore, and
// reports whether the value changed).
func (s *CrmStore) Settings() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enabled
}

func (s *CrmStore) SetSettings(enabled bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	body := struct {
		Version int64 `json:"version"`
		Enabled bool  `json:"enabled"`
	}{Version: 1, Enabled: enabled}
	if err := store.WriteJSONAtomic(s.settingsPath, body, 0o644); err != nil {
		return false, fmt.Errorf("crm settings save: %w", err)
	}
	changed := s.enabled != enabled
	s.enabled = enabled
	return changed, nil
}

type crmQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func nullString(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func nullStringArg(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

const crmCustomerColumns = `c.customer_id, c.number, c.name, c.contact_name, c.contact_email,
	c.phone, c.billing_email, c.domain, c.tax_id, c.address, c.stripe_customer_id, c.notes,
	c.status_id, c.owner_agent_id, c.method, c.currency, c.created_at, c.updated_at, c.revision,
	c.source_id, c.source_ref, s.kind AS source_kind,
	(SELECT coalesce(sum(amount_minor), 0) FROM crm_payments WHERE customer_id = c.customer_id AND paid_at IS NOT NULL) AS paid_minor,
	(SELECT coalesce(sum(amount_minor), 0) FROM crm_payments WHERE customer_id = c.customer_id AND paid_at IS NULL) AS open_minor,
	(SELECT coalesce(sum(amount_minor), 0) FROM crm_payments WHERE customer_id = c.customer_id AND paid_at IS NULL AND due_on < ?) AS late_minor,
	(SELECT min(due_on) FROM crm_payments WHERE customer_id = c.customer_id AND paid_at IS NULL) AS next_due_on,
	(SELECT max(paid_at) FROM crm_payments WHERE customer_id = c.customer_id AND paid_at IS NOT NULL) AS last_paid_at`

const crmCustomerFrom = `FROM crm_customers AS c
	LEFT JOIN crm_sources AS s ON s.source_id = c.source_id`

type crmCustomerRow struct {
	rec       crmCustomerRecord
	source    *string
	paidMinor int64
	openMinor int64
	lateMinor int64
	nextDueOn *string
	lastPaid  *string
}

func scanCrmCustomerRow(rows *sql.Rows) (crmCustomerRow, error) {
	var r crmCustomerRow
	var owner, method, sourceID, sourceRef, sourceKind, nextDue, lastPaid sql.NullString
	err := rows.Scan(
		&r.rec.ID, &r.rec.Number, &r.rec.Name, &r.rec.ContactName, &r.rec.ContactEmail,
		&r.rec.Phone, &r.rec.BillingEmail, &r.rec.Domain, &r.rec.TaxID, &r.rec.Address,
		&r.rec.StripeCustomerID, &r.rec.Notes, &r.rec.StatusID, &owner, &method, &r.rec.Currency,
		&r.rec.CreatedAt, &r.rec.UpdatedAt, &r.rec.Revision, &sourceID, &sourceRef, &sourceKind,
		&r.paidMinor, &r.openMinor, &r.lateMinor, &nextDue, &lastPaid,
	)
	if err != nil {
		return r, err
	}
	r.rec.OwnerAgentID = nullString(owner)
	r.rec.Method = nullString(method)
	r.rec.SourceID = nullString(sourceID)
	r.rec.SourceRef = nullString(sourceRef)
	r.source = nullString(sourceKind)
	r.nextDueOn = nullString(nextDue)
	r.lastPaid = nullString(lastPaid)
	return r, nil
}

func (s *CrmStore) customerRecord(ctx context.Context, q crmQuerier, customerID string) (crmCustomerRecord, error) {
	var r crmCustomerRecord
	var owner, method, sourceID, sourceRef sql.NullString
	err := q.QueryRowContext(ctx, `SELECT customer_id, number, name, contact_name, contact_email,
		phone, billing_email, domain, tax_id, address, stripe_customer_id, notes, status_id,
		owner_agent_id, method, currency, created_at, updated_at, revision, source_id, source_ref
		FROM crm_customers WHERE customer_id = ?`, customerID).
		Scan(&r.ID, &r.Number, &r.Name, &r.ContactName, &r.ContactEmail, &r.Phone, &r.BillingEmail,
			&r.Domain, &r.TaxID, &r.Address, &r.StripeCustomerID, &r.Notes, &r.StatusID, &owner,
			&method, &r.Currency, &r.CreatedAt, &r.UpdatedAt, &r.Revision, &sourceID, &sourceRef)
	if errors.Is(err, sql.ErrNoRows) {
		return r, crmCustomerMissing()
	}
	if err != nil {
		return r, err
	}
	r.OwnerAgentID = nullString(owner)
	r.Method = nullString(method)
	r.SourceID = nullString(sourceID)
	r.SourceRef = nullString(sourceRef)
	return r, nil
}

type crmStatusRecord struct {
	CrmStatus
	Position int64
}

func (s *CrmStore) status(ctx context.Context, q crmQuerier, statusID string) (crmStatusRecord, error) {
	var r crmStatusRecord
	var label sql.NullString
	err := q.QueryRowContext(ctx,
		"SELECT status_id, label, tone, position FROM crm_statuses WHERE status_id = ?", statusID).
		Scan(&r.ID, &label, &r.Tone, &r.Position)
	if errors.Is(err, sql.ErrNoRows) {
		return r, crmStatusMissing()
	}
	if err != nil {
		return r, err
	}
	r.Label = nullString(label)
	return r, nil
}

func (s *CrmStore) tag(ctx context.Context, q crmQuerier, tagID string) (CrmTag, error) {
	var t CrmTag
	err := q.QueryRowContext(ctx,
		"SELECT tag_id, label FROM crm_tags WHERE tag_id = ?", tagID).Scan(&t.ID, &t.Label)
	if errors.Is(err, sql.ErrNoRows) {
		return t, crmTagMissing()
	}
	return t, err
}

func (s *CrmStore) plan(ctx context.Context, q crmQuerier, planID string) (CrmPlan, error) {
	var p CrmPlan
	var endsOn, source sql.NullString
	err := q.QueryRowContext(ctx, `SELECT p.plan_id, p.customer_id, p.name, p.amount_minor, p.every,
		p.starts_on, p.ends_on, s.kind FROM crm_plans AS p
		LEFT JOIN crm_sources AS s ON s.source_id = p.source_id WHERE p.plan_id = ?`, planID).
		Scan(&p.ID, &p.CustomerID, &p.Name, &p.AmountMinor, &p.Every, &p.StartsOn, &endsOn, &source)
	if errors.Is(err, sql.ErrNoRows) {
		return p, crmPlanMissing()
	}
	if err != nil {
		return p, err
	}
	p.EndsOn = nullString(endsOn)
	p.Source = nullString(source)
	return p, nil
}

func (s *CrmStore) payment(ctx context.Context, q crmQuerier, paymentID string) (crmPaymentRecord, error) {
	var r crmPaymentRecord
	var planID, paidAt, method, source, currency sql.NullString
	var sourceID sql.NullString
	err := q.QueryRowContext(ctx, `SELECT p.payment_id, p.number, p.customer_id, p.plan_id, p.label,
		p.amount_minor, c.currency, p.due_on, p.paid_at, p.method, s.kind, p.source_id
		FROM crm_payments AS p JOIN crm_customers AS c ON c.customer_id = p.customer_id
		LEFT JOIN crm_sources AS s ON s.source_id = p.source_id WHERE p.payment_id = ?`, paymentID).
		Scan(&r.ID, &r.Number, &r.CustomerID, &planID, &r.Label, &r.AmountMinor, &currency,
			&r.DueOn, &paidAt, &method, &source, &sourceID)
	if errors.Is(err, sql.ErrNoRows) {
		return r, crmPaymentMissing()
	}
	if err != nil {
		return r, err
	}
	r.PlanID = nullString(planID)
	r.PaidAt = nullString(paidAt)
	r.Method = nullString(method)
	r.Source = nullString(source)
	r.Currency = currency.String
	r.SourceID = nullString(sourceID)
	return r, nil
}

// Overview mirrors CrmStore.overview.
func (s *CrmStore) Overview(ctx context.Context) (CrmOverview, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return CrmOverview{}, err
	}
	db := s.db.SQL
	out := CrmOverview{
		Statuses:      []CrmStatus{},
		Tags:          []CrmTag{},
		PrivateFields: []string{},
		AgentIDs:      []string{},
		Proposals:     []CrmProposal{},
		Sources:       []CrmSource{},
	}
	rows, err := db.QueryContext(ctx,
		"SELECT status_id, label, tone FROM crm_statuses ORDER BY position, status_id")
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var st CrmStatus
		var label sql.NullString
		if err := rows.Scan(&st.ID, &label, &st.Tone); err != nil {
			rows.Close()
			return out, err
		}
		st.Label = nullString(label)
		out.Statuses = append(out.Statuses, st)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, "SELECT tag_id, label FROM crm_tags ORDER BY label, tag_id")
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var t CrmTag
		if err := rows.Scan(&t.ID, &t.Label); err != nil {
			rows.Close()
			return out, err
		}
		out.Tags = append(out.Tags, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	present := map[string]bool{}
	rows, err = db.QueryContext(ctx, "SELECT field FROM crm_private_fields")
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			rows.Close()
			return out, err
		}
		if crmOneOf(f, crmPrivateFields...) {
			present[f] = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()
	for _, f := range crmPrivateFields {
		if present[f] {
			out.PrivateFields = append(out.PrivateFields, f)
		}
	}

	rows, err = db.QueryContext(ctx,
		"SELECT agent_id FROM crm_agent_access ORDER BY granted_at, agent_id")
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return out, err
		}
		out.AgentIDs = append(out.AgentIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, `SELECT proposal_id, agent_id, customer_id, thread_id, reason, change_json, created_at
		FROM crm_proposals WHERE state = 'pending' ORDER BY created_at DESC, proposal_id DESC LIMIT ?`,
		crmLimitPendingProposals)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var p CrmProposal
		var customerID, threadID sql.NullString
		var changeJSON string
		if err := rows.Scan(&p.ID, &p.AgentID, &customerID, &threadID, &p.Reason, &changeJSON, &p.CreatedAt); err != nil {
			rows.Close()
			return out, err
		}
		if _, err := decodeCrmProposedChange(json.RawMessage(changeJSON)); err != nil {
			continue
		}
		p.CustomerID = nullString(customerID)
		p.ThreadID = nullString(threadID)
		p.Change = json.RawMessage(changeJSON)
		out.Proposals = append(out.Proposals, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, `SELECT source_id, kind, test_mode, account_label, key_hint,
		state, error_code, synced_at, connected_at, skipped_json FROM crm_sources ORDER BY kind`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var src CrmSource
		var testMode int64
		var errorCode, syncedAt sql.NullString
		var skippedJSON string
		if err := rows.Scan(&src.ID, &src.Kind, &testMode, &src.AccountLabel, &src.KeyHint,
			&src.State, &errorCode, &syncedAt, &src.ConnectedAt, &skippedJSON); err != nil {
			rows.Close()
			return out, err
		}
		src.TestMode = testMode == 1
		src.ErrorCode = nullString(errorCode)
		src.SyncedAt = nullString(syncedAt)
		var skipped map[string]any
		_ = json.Unmarshal([]byte(skippedJSON), &skipped)
		src.Skipped.Currency = crmSkipCount(skipped, "currency")
		src.Skipped.Interval = crmSkipCount(skipped, "interval")
		src.Skipped.Limit = crmSkipCount(skipped, "limit")
		out.Sources = append(out.Sources, src)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()
	return out, nil
}

func crmSkipCount(details map[string]any, key string) int64 {
	if v, ok := details[key].(float64); ok && v == float64(int64(v)) && v >= 0 {
		return int64(v)
	}
	return 0
}

// Customers mirrors CrmStore.customers (page by number).
func (s *CrmStore) Customers(ctx context.Context, after *int64) ([]CrmCustomer, *int64, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, nil, err
	}
	var afterNum int64
	if after != nil {
		afterNum = *after
	}
	rows, err := s.db.SQL.QueryContext(ctx,
		"SELECT "+crmCustomerColumns+" "+crmCustomerFrom+" WHERE c.number > ? ORDER BY c.number LIMIT ?",
		s.today(), afterNum, crmLimitPage+1)
	if err != nil {
		return nil, nil, err
	}
	var page []crmCustomerRow
	for rows.Next() {
		row, err := scanCrmCustomerRow(rows)
		if err != nil {
			rows.Close()
			return nil, nil, err
		}
		page = append(page, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	rows.Close()

	hasMore := len(page) > crmLimitPage
	if hasMore {
		page = page[:crmLimitPage]
	}
	customers, err := s.attachCustomerPlansAndTags(ctx, page)
	if err != nil {
		return nil, nil, err
	}
	var next *int64
	if hasMore && len(customers) > 0 {
		n := customers[len(customers)-1].Number
		next = &n
	}
	return customers, next, nil
}

func (s *CrmStore) attachCustomerPlansAndTags(ctx context.Context, page []crmCustomerRow) ([]CrmCustomer, error) {
	out := make([]CrmCustomer, 0, len(page))
	if len(page) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(page))
	for _, row := range page {
		ids = append(ids, row.rec.ID)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	tagIDs := map[string][]string{}
	rows, err := s.db.SQL.QueryContext(ctx,
		"SELECT ct.customer_id, ct.tag_id FROM crm_customer_tags AS ct "+
			"JOIN crm_tags AS t ON t.tag_id = ct.tag_id "+
			"WHERE ct.customer_id IN ("+placeholders+") ORDER BY ct.customer_id, t.label, t.tag_id", args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var customerID, tagID string
		if err := rows.Scan(&customerID, &tagID); err != nil {
			rows.Close()
			return nil, err
		}
		tagIDs[customerID] = append(tagIDs[customerID], tagID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	plans := map[string][]CrmPlan{}
	rows, err = s.db.SQL.QueryContext(ctx,
		"SELECT p.plan_id, p.customer_id, p.name, p.amount_minor, p.every, p.starts_on, p.ends_on, s.kind "+
			"FROM crm_plans AS p LEFT JOIN crm_sources AS s ON s.source_id = p.source_id "+
			"WHERE p.customer_id IN ("+placeholders+") ORDER BY p.customer_id, p.starts_on, p.created_at, p.plan_id", args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p CrmPlan
		var endsOn, source sql.NullString
		if err := rows.Scan(&p.ID, &p.CustomerID, &p.Name, &p.AmountMinor, &p.Every, &p.StartsOn, &endsOn, &source); err != nil {
			rows.Close()
			return nil, err
		}
		p.EndsOn = nullString(endsOn)
		p.Source = nullString(source)
		plans[p.CustomerID] = append(plans[p.CustomerID], p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	for _, row := range page {
		rec := row.rec
		c := CrmCustomer{
			Name: rec.Name, ContactName: rec.ContactName, ContactEmail: rec.ContactEmail,
			Phone: rec.Phone, BillingEmail: rec.BillingEmail, Domain: rec.Domain,
			TaxID: rec.TaxID, Address: rec.Address, StripeCustomerID: rec.StripeCustomerID,
			Notes: rec.Notes, ID: rec.ID, Number: rec.Number, StatusID: rec.StatusID,
			OwnerAgentID: rec.OwnerAgentID, Method: rec.Method, Currency: rec.Currency,
			TagIDs: tagIDs[rec.ID], Plans: plans[rec.ID],
			CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt, Revision: rec.Revision,
			PaidMinor: row.paidMinor, OpenMinor: row.openMinor, LateMinor: row.lateMinor,
			NextDueOn: row.nextDueOn, LastPaidAt: row.lastPaid, Source: row.source,
		}
		if c.TagIDs == nil {
			c.TagIDs = []string{}
		}
		if c.Plans == nil {
			c.Plans = []CrmPlan{}
		}
		out = append(out, c)
	}
	return out, nil
}

// Payments mirrors CrmStore.payments.
func (s *CrmStore) Payments(ctx context.Context, state string, customerID *string, after *string) ([]CrmPayment, *string, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, nil, err
	}
	open := state == "open"
	where := []string{"p.paid_at IS NULL"}
	if !open {
		where[0] = "p.paid_at IS NOT NULL"
	}
	args := []any{}
	if customerID != nil {
		where = append(where, "p.customer_id = ?")
		args = append(args, *customerID)
	}
	if after != nil {
		key, number, err := decodeCrmNumberCursor(*after)
		if err != nil {
			return nil, nil, err
		}
		if open {
			where = append(where, "(p.due_on, p.number) > (?, ?)")
		} else {
			where = append(where, "(p.paid_at, p.number) < (?, ?)")
		}
		args = append(args, key, number)
	}
	order := "p.due_on, p.number"
	if !open {
		order = "p.paid_at DESC, p.number DESC"
	}
	query := `SELECT p.payment_id, p.number, p.customer_id, p.plan_id, p.label, p.amount_minor,
		c.currency, p.due_on, p.paid_at, p.method, s.kind
		FROM crm_payments AS p JOIN crm_customers AS c ON c.customer_id = p.customer_id
		LEFT JOIN crm_sources AS s ON s.source_id = p.source_id
		WHERE ` + strings.Join(where, " AND ") + " ORDER BY " + order + " LIMIT ?"
	args = append(args, crmLimitPage+1)
	rows, err := s.db.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	var page []CrmPayment
	for rows.Next() {
		var p CrmPayment
		var planID, paidAt, method, source sql.NullString
		if err := rows.Scan(&p.ID, &p.Number, &p.CustomerID, &planID, &p.Label, &p.AmountMinor,
			&p.Currency, &p.DueOn, &paidAt, &method, &source); err != nil {
			rows.Close()
			return nil, nil, err
		}
		p.PlanID = nullString(planID)
		p.PaidAt = nullString(paidAt)
		p.Method = nullString(method)
		p.Source = nullString(source)
		page = append(page, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	rows.Close()
	if page == nil {
		page = []CrmPayment{}
	}
	hasMore := len(page) > crmLimitPage
	var next *string
	if hasMore {
		page = page[:crmLimitPage]
		last := page[len(page)-1]
		key := last.DueOn
		if !open {
			if last.PaidAt != nil {
				key = *last.PaidAt
			} else {
				key = ""
			}
		}
		enc := encodeCrmCursor(key, last.Number)
		next = &enc
	}
	return page, next, nil
}

// Activity mirrors CrmStore.activity (100-row pages).
func (s *CrmStore) Activity(ctx context.Context, customerID string, after *string) ([]CrmActivity, *string, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, nil, err
	}
	if _, err := s.customerRecord(ctx, s.db.SQL, customerID); err != nil {
		return nil, nil, err
	}
	args := []any{customerID}
	cursor := ""
	if after != nil {
		createdAt, activityID, err := decodeCrmTextCursor(*after)
		if err != nil {
			return nil, nil, err
		}
		cursor = "AND (created_at, activity_id) < (?, ?)"
		args = append(args, createdAt, activityID)
	}
	args = append(args, crmActivityPageSize+1)
	rows, err := s.db.SQL.QueryContext(ctx, `SELECT activity_id, customer_id, actor_kind, actor_id,
		actor_name, kind, details_json, proposed_by, created_at FROM crm_activity
		WHERE customer_id = ? `+cursor+` ORDER BY created_at DESC, activity_id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, nil, err
	}
	var page []CrmActivity
	for rows.Next() {
		var a CrmActivity
		var actorID, actorName, proposedBy sql.NullString
		var detailsJSON string
		if err := rows.Scan(&a.ID, &a.CustomerID, &a.Actor.Kind, &actorID, &actorName,
			&a.Kind, &detailsJSON, &proposedBy, &a.CreatedAt); err != nil {
			rows.Close()
			return nil, nil, err
		}
		a.Actor.ID = nullString(actorID)
		a.Actor.Name = nullString(actorName)
		a.ProposedBy = nullString(proposedBy)
		a.Details = crmDecodeDetails(detailsJSON)
		page = append(page, a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	rows.Close()
	if page == nil {
		page = []CrmActivity{}
	}
	hasMore := len(page) > crmActivityPageSize
	var next *string
	if hasMore {
		page = page[:crmActivityPageSize]
		last := page[len(page)-1]
		enc := encodeCrmTextCursor(last.CreatedAt, last.ID)
		next = &enc
	}
	return page, next, nil
}

func crmDecodeDetails(text string) map[string]any {
	out := map[string]any{}
	var value map[string]any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		return out
	}
	for k, item := range value {
		switch item.(type) {
		case nil, string, float64:
			out[k] = item
		}
	}
	return out
}

// Apply mirrors CrmStore.apply for a person actor: one
// transaction, proposal-decide handled with a savepoint (see
// the file header). store must have its schema ensured by the
// caller path below.
func (s *CrmStore) Apply(ctx context.Context, change *crmChange, actor CrmActor) (CrmApplyResult, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return CrmApplyResult{}, err
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return CrmApplyResult{}, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	at := s.timestamp()
	if change.Kind == "proposal-decide" {
		result, postErr, err := s.decideProposal(ctx, tx, change, actor, at)
		if err != nil {
			return CrmApplyResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return CrmApplyResult{}, err
		}
		if postErr != nil {
			return CrmApplyResult{}, postErr
		}
		return result, nil
	}
	w := &crmWrite{store: s, tx: tx, actor: actor, at: at, touched: map[string]bool{}}
	result, err := w.apply(ctx, change)
	if err != nil {
		return CrmApplyResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return CrmApplyResult{}, err
	}
	return result, nil
}

// decideProposal ports CrmStore#decide. Returns the result, a
// post-commit error (rejection already persisted), or a fatal
// error (caller rolls back).
func (s *CrmStore) decideProposal(ctx context.Context, tx *sql.Tx, change *crmChange, actor CrmActor, at string) (CrmApplyResult, error, error) {
	var proposalID, agentID string
	var customerID sql.NullString
	var changeJSON, reason string
	err := tx.QueryRowContext(ctx, `SELECT proposal_id, agent_id, customer_id, reason, change_json
		FROM crm_proposals WHERE proposal_id = ? AND state = 'pending'`, change.ProposalID).
		Scan(&proposalID, &agentID, &customerID, &reason, &changeJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return CrmApplyResult{}, nil, crmProposalMissing()
	}
	if err != nil {
		return CrmApplyResult{}, nil, err
	}
	decide := func(state string) error {
		_, err := tx.ExecContext(ctx, `UPDATE crm_proposals SET state = ?, decided_at = ?,
			decided_by_id = ?, decided_by_name = ? WHERE proposal_id = ?`,
			state, at, nullStringArg(actor.ID), nullStringArg(actor.Name), proposalID)
		return err
	}
	reject := func() error {
		if err := decide("rejected"); err != nil {
			return err
		}
		if !customerID.Valid {
			return nil
		}
		kind := any(nil)
		var probe struct {
			Kind *string `json:"kind"`
		}
		if json.Unmarshal([]byte(changeJSON), &probe) == nil && probe.Kind != nil {
			kind = *probe.Kind
		}
		w := &crmWrite{store: s, tx: tx, actor: actor, proposedBy: &agentID, at: at, touched: map[string]bool{}}
		return w.log(ctx, customerID.String, "proposal-rejected", map[string]any{"change": kind, "reason": reason})
	}
	proposed, decodeErr := decodeCrmProposedChange(json.RawMessage(changeJSON))
	if !change.Approve || decodeErr != nil {
		if err := reject(); err != nil {
			return CrmApplyResult{}, nil, err
		}
		id := (*string)(nil)
		result := CrmApplyResult{OK: true, ID: id}
		if change.Approve {
			return result, crmProposalMissing(), nil
		}
		return result, nil, nil
	}
	if s.sourceOwns(ctx, tx, proposed) {
		if err := reject(); err != nil {
			return CrmApplyResult{}, nil, err
		}
		return CrmApplyResult{OK: true}, crmSourceOwned(), nil
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT crm_decide"); err != nil {
		return CrmApplyResult{}, nil, err
	}
	w := &crmWrite{store: s, tx: tx, actor: actor, proposedBy: &agentID, at: at, touched: map[string]bool{}}
	result, applyErr := w.apply(ctx, proposed)
	if applyErr != nil {
		var refusal *crmRefusal
		if _, rbErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT crm_decide"); rbErr != nil {
			return CrmApplyResult{}, nil, rbErr
		}
		if _, relErr := tx.ExecContext(ctx, "RELEASE SAVEPOINT crm_decide"); relErr != nil {
			return CrmApplyResult{}, nil, relErr
		}
		if errors.As(applyErr, &refusal) && !refusal.missing {
			return CrmApplyResult{}, nil, applyErr
		}
		if err := reject(); err != nil {
			return CrmApplyResult{}, nil, err
		}
		return CrmApplyResult{OK: true}, applyErr, nil
	}
	if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT crm_decide"); err != nil {
		return CrmApplyResult{}, nil, err
	}
	if err := decide("approved"); err != nil {
		return CrmApplyResult{}, nil, err
	}
	return result, nil, nil
}

// sourceOwns mirrors CrmStore.sourceOwns; any read error reads
// as false (#sourceOwnsOrGone).
func (s *CrmStore) sourceOwns(ctx context.Context, q crmQuerier, change *crmChange) bool {
	owns, err := s.sourceOwnsErr(ctx, q, change)
	if err != nil {
		return false
	}
	return owns
}

func (s *CrmStore) sourceOwnsErr(ctx context.Context, q crmQuerier, change *crmChange) (bool, error) {
	switch change.Kind {
	case "plan-update", "plan-end":
		p, err := s.plan(ctx, q, change.PlanID)
		return p.Source != nil, err
	case "payment-update", "payment-split":
		p, err := s.payment(ctx, q, change.PaymentID)
		return p.Source != nil, err
	case "payment-paid":
		for _, id := range change.PaymentIDs {
			p, err := s.payment(ctx, q, id)
			if err != nil {
				return false, err
			}
			if p.Source != nil {
				return true, nil
			}
		}
		return false, nil
	case "customer-update":
		rec, err := s.customerRecord(ctx, q, change.CustomerID)
		if err != nil {
			return false, err
		}
		return crmLinkedIDChange(rec, change.Patch), nil
	}
	return false, nil
}

func crmLinkedIDChange(customer crmCustomerRecord, patch *crmCustomerPatch) bool {
	if patch == nil {
		return false
	}
	v, ok := patch.Text["stripeCustomerId"]
	return customer.SourceID != nil && ok && v != customer.StripeCustomerID
}

// crmWrite ports CrmWrite: one apply inside one transaction,
// activity logging, revision bumps on finish.
type crmWrite struct {
	store      *CrmStore
	tx         *sql.Tx
	actor      CrmActor
	proposedBy *string
	at         string
	touched    map[string]bool
	order      []string
}

func (w *crmWrite) apply(ctx context.Context, change *crmChange) (CrmApplyResult, error) {
	if change.Kind == "customer-update" && change.BaseRevision != nil {
		rec, err := w.store.customerRecord(ctx, w.tx, change.CustomerID)
		if err != nil {
			return CrmApplyResult{}, err
		}
		if rec.Revision != *change.BaseRevision {
			return CrmApplyResult{OK: false, Conflict: "revision"}, nil
		}
	}
	id, err := w.dispatch(ctx, change)
	if err != nil {
		return CrmApplyResult{}, err
	}
	if err := w.finish(ctx); err != nil {
		return CrmApplyResult{}, err
	}
	return CrmApplyResult{OK: true, ID: id}, nil
}

func (w *crmWrite) finish(ctx context.Context) error {
	for _, customerID := range w.order {
		if _, err := w.tx.ExecContext(ctx,
			"UPDATE crm_customers SET revision = revision + 1, updated_at = ? WHERE customer_id = ?",
			w.at, customerID); err != nil {
			return err
		}
	}
	w.touched = map[string]bool{}
	w.order = nil
	return nil
}

func (w *crmWrite) log(ctx context.Context, customerID, kind string, details map[string]any) error {
	body, err := json.Marshal(details)
	if err != nil {
		return err
	}
	_, err = w.tx.ExecContext(ctx, `INSERT INTO crm_activity (activity_id, customer_id, actor_kind,
		actor_id, actor_name, kind, details_json, proposed_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		newCrmID(), customerID, w.actor.Kind, nullStringArg(w.actor.ID),
		nullStringArg(w.actor.Name), kind, string(body), nullStringArg(w.proposedBy), w.at)
	return err
}

func (w *crmWrite) record(ctx context.Context, customerID, kind string, details map[string]any) error {
	if err := w.log(ctx, customerID, kind, details); err != nil {
		return err
	}
	if !w.touched[customerID] {
		w.touched[customerID] = true
		w.order = append(w.order, customerID)
	}
	return nil
}

func (w *crmWrite) nextNumber(ctx context.Context, name string) (int64, error) {
	var value int64
	err := w.tx.QueryRowContext(ctx, `INSERT INTO crm_counters (name, value) VALUES (?, 1)
		ON CONFLICT(name) DO UPDATE SET value = value + 1 RETURNING value`, name).Scan(&value)
	return value, err
}

func (w *crmWrite) count(ctx context.Context, query string, args ...any) (int64, error) {
	var n int64
	err := w.tx.QueryRowContext(ctx, query, args...).Scan(&n)
	return n, err
}

func (w *crmWrite) dispatch(ctx context.Context, change *crmChange) (*string, error) {
	switch change.Kind {
	case "customer-create":
		return w.createCustomer(ctx, change.Customer)
	case "customer-update":
		rec, err := w.store.customerRecord(ctx, w.tx, change.CustomerID)
		if err != nil {
			return nil, err
		}
		return nil, w.updateCustomer(ctx, rec, change.Patch)
	case "customer-tags":
		return nil, w.setTags(ctx, change.CustomerID, change.TagIDs)
	case "customer-delete":
		rec, err := w.store.customerRecord(ctx, w.tx, change.CustomerID)
		if err != nil {
			return nil, err
		}
		if rec.SourceRef != nil {
			if _, err := w.tx.ExecContext(ctx,
				"INSERT OR IGNORE INTO crm_source_ignored (source_ref) VALUES (?)", *rec.SourceRef); err != nil {
				return nil, err
			}
		}
		_, err = w.tx.ExecContext(ctx, "DELETE FROM crm_customers WHERE customer_id = ?", rec.ID)
		return nil, err
	case "plan-create":
		return w.createPlan(ctx, change.Plan)
	case "plan-update":
		return nil, w.updatePlan(ctx, change.PlanID, change.PatchPlan)
	case "plan-end":
		return nil, w.endPlan(ctx, change.PlanID, change.EndsOn)
	case "plan-delete":
		return nil, w.deletePlan(ctx, change.PlanID)
	case "payment-create":
		return w.createPayment(ctx, change.Payment)
	case "payment-update":
		return nil, w.updatePayment(ctx, change.PaymentID, change.PatchPayment)
	case "payment-paid":
		for _, paymentID := range change.PaymentIDs {
			if err := w.markPaid(ctx, paymentID, change.PaidAt); err != nil {
				return nil, err
			}
		}
		return nil, nil
	case "payment-split":
		return nil, w.split(ctx, change.PaymentID, change.Parts)
	case "payment-delete":
		payment, err := w.store.payment(ctx, w.tx, change.PaymentID)
		if err != nil {
			return nil, err
		}
		if payment.Source != nil {
			return nil, crmSourceOwned()
		}
		if _, err := w.tx.ExecContext(ctx, "DELETE FROM crm_payments WHERE payment_id = ?", payment.ID); err != nil {
			return nil, err
		}
		return nil, w.record(ctx, payment.CustomerID, "payment-deleted", map[string]any{
			"number": payment.Number, "label": payment.Label,
			"amountMinor": payment.AmountMinor, "currency": payment.Currency,
			"paidAt": nullableAny(payment.PaidAt),
		})
	case "tag-create":
		return w.createTag(ctx, change.Label)
	case "tag-delete":
		return nil, w.deleteTag(ctx, change.TagID)
	case "status-create":
		return w.createStatus(ctx, change.Label)
	case "status-rename":
		return nil, w.renameStatus(ctx, change.StatusID, change.Label)
	case "status-delete":
		return nil, w.deleteStatus(ctx, change.StatusID, change.ReplaceWith)
	case "private-fields":
		if _, err := w.tx.ExecContext(ctx, "DELETE FROM crm_private_fields"); err != nil {
			return nil, err
		}
		for _, field := range change.Fields {
			if _, err := w.tx.ExecContext(ctx,
				"INSERT INTO crm_private_fields (field) VALUES (?)", field); err != nil {
				return nil, err
			}
		}
		return nil, nil
	case "agent-access":
		return nil, w.setAgentAccess(ctx, change.AgentIDs)
	case "proposal-decide":
		return nil, crmInvalidChange()
	}
	return nil, crmInvalidChange()
}

func nullableAny(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

func (w *crmWrite) setAgentAccess(ctx context.Context, agentIDs []string) error {
	rows, err := w.tx.QueryContext(ctx, "SELECT agent_id FROM crm_agent_access")
	if err != nil {
		return err
	}
	existing := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		existing[id] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	wanted := map[string]bool{}
	for _, id := range agentIDs {
		wanted[id] = true
	}
	for id := range existing {
		if !wanted[id] {
			if _, err := w.tx.ExecContext(ctx, "DELETE FROM crm_agent_access WHERE agent_id = ?", id); err != nil {
				return err
			}
			delete(existing, id)
		}
	}
	for _, id := range agentIDs {
		if !existing[id] {
			if _, err := w.tx.ExecContext(ctx,
				"INSERT OR IGNORE INTO crm_agent_access (agent_id, granted_at) VALUES (?, ?)", id, w.at); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *crmWrite) createCustomer(ctx context.Context, input *crmCustomerInput) (*string, error) {
	statusID := "lead"
	if input.StatusID != nil {
		statusID = *input.StatusID
	}
	if _, err := w.store.status(ctx, w.tx, statusID); err != nil {
		return nil, err
	}
	tagIDs := input.TagIDs
	for _, tagID := range tagIDs {
		if _, err := w.store.tag(ctx, w.tx, tagID); err != nil {
			return nil, err
		}
	}
	text := map[string]string{
		"name": input.Name, "contactName": "", "contactEmail": "", "phone": "",
		"billingEmail": "", "domain": "", "taxId": "", "address": "",
		"stripeCustomerId": "", "notes": "",
	}
	for _, field := range crmTextFields {
		if field == "name" {
			continue
		}
		if v, ok := input.Text[field]; ok {
			text[field] = v
		}
	}
	customerID := newCrmID()
	number, err := w.nextNumber(ctx, "customer")
	if err != nil {
		return nil, err
	}
	_, err = w.tx.ExecContext(ctx, `INSERT INTO crm_customers (customer_id, number, name, status_id,
		owner_agent_id, method, currency, contact_name, contact_email, phone, billing_email, domain,
		tax_id, address, stripe_customer_id, notes, search_text, created_at, updated_at, revision)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`,
		customerID, number, text["name"], statusID, nullStringArg(input.OwnerAgentID),
		nullStringArg(input.Method), input.Currency, text["contactName"], text["contactEmail"],
		text["phone"], text["billingEmail"], text["domain"], text["taxId"], text["address"],
		text["stripeCustomerId"], text["notes"], crmSearchText(text), w.at, w.at)
	if err != nil {
		return nil, err
	}
	for _, tagID := range tagIDs {
		if _, err := w.tx.ExecContext(ctx,
			"INSERT INTO crm_customer_tags (customer_id, tag_id) VALUES (?, ?)", customerID, tagID); err != nil {
			return nil, err
		}
	}
	if err := w.log(ctx, customerID, "customer-created", map[string]any{"number": number}); err != nil {
		return nil, err
	}
	return &customerID, nil
}

func (w *crmWrite) updateCustomer(ctx context.Context, customer crmCustomerRecord, patch *crmCustomerPatch) error {
	if crmLinkedIDChange(customer, patch) {
		return crmSourceOwned()
	}
	sets := []string{}
	args := []any{}
	set := func(column string, value any) {
		sets = append(sets, column+" = ?")
		args = append(args, value)
	}
	text := map[string]string{}
	for _, field := range crmTextFields {
		text[field] = customer.text(field)
	}
	textChanged := false
	for _, field := range crmTextFields {
		value, ok := patch.Text[field]
		if !ok || value == customer.text(field) {
			continue
		}
		set(crmTextColumns[field], value)
		text[field] = value
		textChanged = true
		if err := w.record(ctx, customer.ID, "field-changed", map[string]any{
			"field": field, "from": customer.text(field), "to": value,
		}); err != nil {
			return err
		}
	}
	if textChanged {
		set("search_text", crmSearchText(text))
	}
	if patch.StatusSet && patch.StatusID != customer.StatusID {
		from, err := w.store.status(ctx, w.tx, customer.StatusID)
		if err != nil {
			return err
		}
		to, err := w.store.status(ctx, w.tx, patch.StatusID)
		if err != nil {
			return err
		}
		set("status_id", to.ID)
		if err := w.record(ctx, customer.ID, "status-changed", map[string]any{
			"from": from.ID, "to": to.ID,
			"fromLabel": nullableAny(from.Label), "toLabel": nullableAny(to.Label),
		}); err != nil {
			return err
		}
	}
	if patch.OwnerSet && !crmPtrEqual(patch.OwnerAgentID, customer.OwnerAgentID) {
		set("owner_agent_id", nullStringArg(patch.OwnerAgentID))
		if err := w.record(ctx, customer.ID, "field-changed", map[string]any{
			"field": "ownerAgentId", "from": nullableAny(customer.OwnerAgentID),
			"to": nullableAny(patch.OwnerAgentID),
		}); err != nil {
			return err
		}
	}
	if patch.MethodSet && !crmPtrEqual(patch.Method, customer.Method) {
		set("method", nullStringArg(patch.Method))
		if err := w.record(ctx, customer.ID, "field-changed", map[string]any{
			"field": "method", "from": nullableAny(customer.Method),
			"to": nullableAny(patch.Method),
		}); err != nil {
			return err
		}
	}
	if patch.CurrencySet && patch.Currency != customer.Currency {
		plans, err := w.count(ctx, "SELECT count(*) FROM crm_plans WHERE customer_id = ?", customer.ID)
		if err != nil {
			return err
		}
		payments, err := w.count(ctx, "SELECT count(*) FROM crm_payments WHERE customer_id = ?", customer.ID)
		if err != nil {
			return err
		}
		if plans+payments > 0 {
			return crmRefused("currency is in use by plans or payments")
		}
		set("currency", patch.Currency)
		if err := w.record(ctx, customer.ID, "field-changed", map[string]any{
			"field": "currency", "from": customer.Currency, "to": patch.Currency,
		}); err != nil {
			return err
		}
	}
	if len(sets) == 0 {
		return nil
	}
	args = append(args, customer.ID)
	_, err := w.tx.ExecContext(ctx,
		"UPDATE crm_customers SET "+strings.Join(sets, ", ")+" WHERE customer_id = ?", args...)
	return err
}

func crmPtrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (w *crmWrite) labelList(ctx context.Context, tagIDs []string) (*string, error) {
	if len(tagIDs) == 0 {
		return nil, nil
	}
	labels := make([]string, 0, len(tagIDs))
	for _, tagID := range tagIDs {
		tag, err := w.store.tag(ctx, w.tx, tagID)
		if err != nil {
			return nil, err
		}
		labels = append(labels, tag.Label)
	}
	joined := strings.Join(labels, ", ")
	return &joined, nil
}

func (w *crmWrite) setTags(ctx context.Context, customerID string, tagIDs []string) error {
	if _, err := w.store.customerRecord(ctx, w.tx, customerID); err != nil {
		return err
	}
	for _, tagID := range tagIDs {
		if _, err := w.store.tag(ctx, w.tx, tagID); err != nil {
			return err
		}
	}
	current := []string{}
	rows, err := w.tx.QueryContext(ctx,
		"SELECT tag_id FROM crm_customer_tags WHERE customer_id = ?", customerID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		current = append(current, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	currentSet := map[string]bool{}
	for _, id := range current {
		currentSet[id] = true
	}
	wanted := map[string]bool{}
	for _, id := range tagIDs {
		wanted[id] = true
	}
	added := []string{}
	for _, id := range tagIDs {
		if !currentSet[id] {
			added = append(added, id)
		}
	}
	removed := []string{}
	for _, id := range current {
		if !wanted[id] {
			removed = append(removed, id)
		}
	}
	if len(added) == 0 && len(removed) == 0 {
		return nil
	}
	addedLabels, err := w.labelList(ctx, added)
	if err != nil {
		return err
	}
	removedLabels, err := w.labelList(ctx, removed)
	if err != nil {
		return err
	}
	for _, tagID := range removed {
		if _, err := w.tx.ExecContext(ctx,
			"DELETE FROM crm_customer_tags WHERE customer_id = ? AND tag_id = ?", customerID, tagID); err != nil {
			return err
		}
	}
	for _, tagID := range added {
		if _, err := w.tx.ExecContext(ctx,
			"INSERT INTO crm_customer_tags (customer_id, tag_id) VALUES (?, ?)", customerID, tagID); err != nil {
			return err
		}
	}
	return w.record(ctx, customerID, "tags-changed", map[string]any{
		"added": nullableAny(addedLabels), "removed": nullableAny(removedLabels),
	})
}

func (w *crmWrite) insertPayment(ctx context.Context, customerID string, planID *string, label string,
	amountMinor int64, dueOn string, paidAt *string, method *string) (string, int64, error) {
	id := newCrmID()
	number, err := w.nextNumber(ctx, "payment")
	if err != nil {
		return "", 0, err
	}
	_, err = w.tx.ExecContext(ctx, `INSERT INTO crm_payments (payment_id, number, customer_id, plan_id,
		label, amount_minor, due_on, paid_at, method, source_id, source_ref, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, ?, ?)`,
		id, number, customerID, nullStringArg(planID), label, amountMinor, dueOn,
		nullStringArg(paidAt), nullStringArg(method), w.at, w.at)
	return id, number, err
}

func (w *crmWrite) createPlan(ctx context.Context, input *crmPlanInput) (*string, error) {
	customer, err := w.store.customerRecord(ctx, w.tx, input.CustomerID)
	if err != nil {
		return nil, err
	}
	count, err := w.count(ctx, "SELECT count(*) FROM crm_plans WHERE customer_id = ?", customer.ID)
	if err != nil {
		return nil, err
	}
	if count >= crmLimitCustomerPlans {
		return nil, crmRefused("too many plans for customer")
	}
	planID := newCrmID()
	if _, err := w.tx.ExecContext(ctx, `INSERT INTO crm_plans (plan_id, customer_id, name, amount_minor,
		every, starts_on, ends_on, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, NULL, ?, ?)`,
		planID, customer.ID, input.Name, input.AmountMinor, input.Every, input.StartsOn, w.at, w.at); err != nil {
		return nil, err
	}
	_, number, err := w.insertPayment(ctx, customer.ID, &planID, input.Name,
		input.AmountMinor, input.StartsOn, nil, customer.Method)
	if err != nil {
		return nil, err
	}
	if err := w.record(ctx, customer.ID, "plan-created", map[string]any{
		"plan": input.Name, "amountMinor": input.AmountMinor, "currency": customer.Currency,
		"every": input.Every, "startsOn": input.StartsOn, "payment": number,
	}); err != nil {
		return nil, err
	}
	return &planID, nil
}

func (w *crmWrite) updatePlan(ctx context.Context, planID string, patch *crmPlanPatch) error {
	plan, err := w.store.plan(ctx, w.tx, planID)
	if err != nil {
		return err
	}
	if plan.Source != nil {
		return crmSourceOwned()
	}
	customer, err := w.store.customerRecord(ctx, w.tx, plan.CustomerID)
	if err != nil {
		return err
	}
	changed := func(field string, from any, to any) error {
		return w.record(ctx, plan.CustomerID, "plan-changed", map[string]any{
			"plan": plan.Name, "field": field, "from": from, "to": to, "currency": customer.Currency,
		})
	}
	if patch.Name != nil && *patch.Name != plan.Name {
		if _, err := w.tx.ExecContext(ctx,
			"UPDATE crm_plans SET name = ?, updated_at = ? WHERE plan_id = ?", *patch.Name, w.at, planID); err != nil {
			return err
		}
		if err := changed("name", plan.Name, *patch.Name); err != nil {
			return err
		}
	}
	if patch.AmountMinor != nil && *patch.AmountMinor != plan.AmountMinor {
		if _, err := w.tx.ExecContext(ctx,
			"UPDATE crm_plans SET amount_minor = ?, updated_at = ? WHERE plan_id = ?",
			*patch.AmountMinor, w.at, planID); err != nil {
			return err
		}
		if _, err := w.tx.ExecContext(ctx, `UPDATE crm_payments SET amount_minor = ?, updated_at = ?
			WHERE plan_id = ? AND paid_at IS NULL AND amount_minor = ?`,
			*patch.AmountMinor, w.at, planID, plan.AmountMinor); err != nil {
			return err
		}
		if err := changed("amountMinor", plan.AmountMinor, *patch.AmountMinor); err != nil {
			return err
		}
	}
	if patch.Every != nil && *patch.Every != plan.Every {
		if _, err := w.tx.ExecContext(ctx,
			"UPDATE crm_plans SET every = ?, updated_at = ? WHERE plan_id = ?", *patch.Every, w.at, planID); err != nil {
			return err
		}
		if err := changed("every", plan.Every, *patch.Every); err != nil {
			return err
		}
	}
	return nil
}

func (w *crmWrite) removeOpenPayments(ctx context.Context, planID string, after *string) (int64, error) {
	var res sql.Result
	var err error
	if after == nil {
		res, err = w.tx.ExecContext(ctx,
			"DELETE FROM crm_payments WHERE plan_id = ? AND paid_at IS NULL", planID)
	} else {
		res, err = w.tx.ExecContext(ctx,
			"DELETE FROM crm_payments WHERE plan_id = ? AND paid_at IS NULL AND due_on > ?", planID, *after)
	}
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return n, err
}

func (w *crmWrite) endPlan(ctx context.Context, planID, endsOn string) error {
	plan, err := w.store.plan(ctx, w.tx, planID)
	if err != nil {
		return err
	}
	if plan.Source != nil {
		return crmSourceOwned()
	}
	if endsOn < plan.StartsOn {
		return crmRefused("plan ends before it starts")
	}
	if plan.EndsOn != nil && endsOn == *plan.EndsOn {
		return nil
	}
	if _, err := w.tx.ExecContext(ctx,
		"UPDATE crm_plans SET ends_on = ?, updated_at = ? WHERE plan_id = ?", endsOn, w.at, planID); err != nil {
		return err
	}
	removed, err := w.removeOpenPayments(ctx, planID, &endsOn)
	if err != nil {
		return err
	}
	return w.record(ctx, plan.CustomerID, "plan-ended", map[string]any{
		"plan": plan.Name, "endsOn": endsOn, "removedPayments": removed,
	})
}

func (w *crmWrite) deletePlan(ctx context.Context, planID string) error {
	plan, err := w.store.plan(ctx, w.tx, planID)
	if err != nil {
		return err
	}
	if plan.Source != nil {
		return crmSourceOwned()
	}
	removed, err := w.removeOpenPayments(ctx, planID, nil)
	if err != nil {
		return err
	}
	if _, err := w.tx.ExecContext(ctx, "DELETE FROM crm_plans WHERE plan_id = ?", planID); err != nil {
		return err
	}
	return w.record(ctx, plan.CustomerID, "plan-deleted", map[string]any{
		"plan": plan.Name, "removedPayments": removed,
	})
}

func (w *crmWrite) createPayment(ctx context.Context, input *crmPaymentInput) (*string, error) {
	customer, err := w.store.customerRecord(ctx, w.tx, input.CustomerID)
	if err != nil {
		return nil, err
	}
	var paidAt *string
	if input.PaidAt != nil {
		normalized, ok := crmParseTimestamp(*input.PaidAt)
		if !ok {
			return nil, crmInvalidChange()
		}
		paidAt = &normalized
	}
	method := customer.Method
	if input.MethodSet {
		method = input.Method
	}
	id, number, err := w.insertPayment(ctx, customer.ID, nil, input.Label,
		input.AmountMinor, input.DueOn, paidAt, method)
	if err != nil {
		return nil, err
	}
	if err := w.record(ctx, customer.ID, "payment-created", map[string]any{
		"number": number, "label": input.Label, "amountMinor": input.AmountMinor,
		"currency": customer.Currency, "dueOn": input.DueOn, "paidAt": nullableAny(paidAt),
	}); err != nil {
		return nil, err
	}
	return &id, nil
}

func (w *crmWrite) updatePayment(ctx context.Context, paymentID string, patch *crmPaymentPatch) error {
	payment, err := w.store.payment(ctx, w.tx, paymentID)
	if err != nil {
		return err
	}
	if payment.Source != nil {
		return crmSourceOwned()
	}
	type fieldChange struct {
		field  string
		column string
		from   any
		to     any
		set    bool
	}
	changes := []fieldChange{}
	if patch.Label != nil && *patch.Label != payment.Label {
		changes = append(changes, fieldChange{"label", "label", payment.Label, *patch.Label, true})
	}
	if patch.AmountMinor != nil && *patch.AmountMinor != payment.AmountMinor {
		changes = append(changes, fieldChange{"amountMinor", "amount_minor", payment.AmountMinor, *patch.AmountMinor, true})
	}
	if patch.DueOn != nil && *patch.DueOn != payment.DueOn {
		changes = append(changes, fieldChange{"dueOn", "due_on", payment.DueOn, *patch.DueOn, true})
	}
	if patch.MethodSet && !crmPtrEqual(patch.Method, payment.Method) {
		changes = append(changes, fieldChange{"method", "method",
			nullableAny(payment.Method), nullableAny(patch.Method), true})
	}
	for _, c := range changes {
		if !c.set {
			continue
		}
		arg := c.to
		if s, ok := arg.(string); ok && c.column == "method" {
			arg = s
		}
		if c.column == "method" {
			// nullableAny already produced string-or-nil.
			arg = c.to
		}
		if _, err := w.tx.ExecContext(ctx,
			"UPDATE crm_payments SET "+c.column+" = ?, updated_at = ? WHERE payment_id = ?",
			arg, w.at, paymentID); err != nil {
			return err
		}
		if err := w.record(ctx, payment.CustomerID, "payment-changed", map[string]any{
			"number": payment.Number, "field": c.field, "from": c.from, "to": c.to,
			"currency": payment.Currency,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (w *crmWrite) markPaid(ctx context.Context, paymentID string, paidAt *string) error {
	payment, err := w.store.payment(ctx, w.tx, paymentID)
	if err != nil {
		return err
	}
	if payment.Source != nil {
		return crmSourceOwned()
	}
	update := func(value *string) error {
		_, err := w.tx.ExecContext(ctx,
			"UPDATE crm_payments SET paid_at = ?, updated_at = ? WHERE payment_id = ?",
			nullStringArg(value), w.at, paymentID)
		return err
	}
	if paidAt == nil {
		if payment.PaidAt == nil {
			return nil
		}
		if err := update(nil); err != nil {
			return err
		}
		return w.record(ctx, payment.CustomerID, "payment-unpaid", map[string]any{
			"number": payment.Number, "label": payment.Label,
		})
	}
	at, ok := crmParseTimestamp(*paidAt)
	if !ok {
		return crmInvalidChange()
	}
	if payment.PaidAt != nil {
		if *payment.PaidAt == at {
			return nil
		}
		if err := update(&at); err != nil {
			return err
		}
		return w.record(ctx, payment.CustomerID, "payment-changed", map[string]any{
			"number": payment.Number, "field": "paidAt", "from": *payment.PaidAt, "to": at,
		})
	}
	if err := update(&at); err != nil {
		return err
	}
	if err := w.record(ctx, payment.CustomerID, "payment-paid", map[string]any{
		"number": payment.Number, "label": payment.Label, "amountMinor": payment.AmountMinor,
		"currency": payment.Currency, "paidAt": at,
	}); err != nil {
		return err
	}
	if payment.PlanID != nil {
		return w.nextPlanPayment(ctx, *payment.PlanID, payment.Method)
	}
	return nil
}

var crmPeriodMonths = map[string]int{"month": 1, "quarter": 3, "year": 12}

func (w *crmWrite) nextPlanPayment(ctx context.Context, planID string, paidMethod *string) error {
	plan, err := w.store.plan(ctx, w.tx, planID)
	if err != nil {
		return err
	}
	if plan.Every == "once" {
		return nil
	}
	open, err := w.count(ctx,
		"SELECT count(*) FROM crm_payments WHERE plan_id = ? AND paid_at IS NULL", planID)
	if err != nil {
		return err
	}
	if open > 0 {
		return nil
	}
	var last sql.NullString
	if err := w.tx.QueryRowContext(ctx,
		"SELECT max(due_on) FROM crm_payments WHERE plan_id = ?", planID).Scan(&last); err != nil {
		return err
	}
	months := crmPeriodMonths[plan.Every]
	dueOn := ""
	found := false
	for step := 1; ; step++ {
		candidate, ok := addCrmMonths(plan.StartsOn, step*months)
		if !ok {
			break
		}
		dueOn = candidate
		found = true
		if !last.Valid || candidate > last.String {
			break
		}
	}
	if !found || (plan.EndsOn != nil && dueOn > *plan.EndsOn) {
		return nil
	}
	customer, err := w.store.customerRecord(ctx, w.tx, plan.CustomerID)
	if err != nil {
		return err
	}
	method := paidMethod
	if method == nil {
		method = customer.Method
	}
	_, number, err := w.insertPayment(ctx, plan.CustomerID, &planID, plan.Name,
		plan.AmountMinor, dueOn, nil, method)
	if err != nil {
		return err
	}
	return w.record(ctx, plan.CustomerID, "payment-created", map[string]any{
		"number": number, "label": plan.Name, "amountMinor": plan.AmountMinor,
		"currency": customer.Currency, "dueOn": dueOn, "paidAt": nil, "plan": plan.Name,
	})
}

func (w *crmWrite) split(ctx context.Context, paymentID string, parts []crmSplitPart) error {
	payment, err := w.store.payment(ctx, w.tx, paymentID)
	if err != nil {
		return err
	}
	if payment.Source != nil {
		return crmSourceOwned()
	}
	if payment.PaidAt != nil {
		return crmRefused("payment is already paid")
	}
	var total int64
	for _, part := range parts {
		total += part.AmountMinor
	}
	if total != payment.AmountMinor {
		return crmRefused("split parts do not add up to the payment amount")
	}
	if len(parts) == 0 {
		return crmInvalidChange()
	}
	first := parts[0]
	if _, err := w.tx.ExecContext(ctx, `UPDATE crm_payments SET amount_minor = ?, due_on = ?,
		updated_at = ? WHERE payment_id = ?`, first.AmountMinor, first.DueOn, w.at, paymentID); err != nil {
		return err
	}
	numbers := []string{strconv.FormatInt(payment.Number, 10)}
	for _, part := range parts[1:] {
		_, number, err := w.insertPayment(ctx, payment.CustomerID, payment.PlanID, payment.Label,
			part.AmountMinor, part.DueOn, nil, payment.Method)
		if err != nil {
			return err
		}
		numbers = append(numbers, strconv.FormatInt(number, 10))
	}
	return w.record(ctx, payment.CustomerID, "payment-split", map[string]any{
		"number": payment.Number, "parts": len(parts), "numbers": strings.Join(numbers, ", "),
		"amountMinor": payment.AmountMinor, "currency": payment.Currency,
	})
}

func (w *crmWrite) createTag(ctx context.Context, label string) (*string, error) {
	count, err := w.count(ctx, "SELECT count(*) FROM crm_tags")
	if err != nil {
		return nil, err
	}
	if count >= crmLimitTags {
		return nil, crmRefused("too many tags")
	}
	var found int
	err = w.tx.QueryRowContext(ctx, "SELECT 1 FROM crm_tags WHERE label = ?", label).Scan(&found)
	if err == nil {
		return nil, crmRefused("tag already exists")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	tagID := newCrmID()
	if _, err := w.tx.ExecContext(ctx,
		"INSERT INTO crm_tags (tag_id, label, created_at) VALUES (?, ?, ?)", tagID, label, w.at); err != nil {
		return nil, err
	}
	return &tagID, nil
}

func (w *crmWrite) deleteTag(ctx context.Context, tagID string) error {
	tag, err := w.store.tag(ctx, w.tx, tagID)
	if err != nil {
		return err
	}
	customers := []string{}
	rows, err := w.tx.QueryContext(ctx,
		"SELECT customer_id FROM crm_customer_tags WHERE tag_id = ?", tagID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		customers = append(customers, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, customerID := range customers {
		if err := w.record(ctx, customerID, "tags-changed", map[string]any{
			"added": nil, "removed": tag.Label,
		}); err != nil {
			return err
		}
	}
	_, err = w.tx.ExecContext(ctx, "DELETE FROM crm_tags WHERE tag_id = ?", tagID)
	return err
}

func (w *crmWrite) labelTaken(ctx context.Context, label string, exceptID *string) (bool, error) {
	var found int
	var err error
	if exceptID == nil {
		err = w.tx.QueryRowContext(ctx,
			"SELECT 1 FROM crm_statuses WHERE label = ?", label).Scan(&found)
	} else {
		err = w.tx.QueryRowContext(ctx,
			"SELECT 1 FROM crm_statuses WHERE label = ? AND status_id IS NOT ?", label, *exceptID).Scan(&found)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (w *crmWrite) createStatus(ctx context.Context, label string) (*string, error) {
	count, err := w.count(ctx, "SELECT count(*) FROM crm_statuses")
	if err != nil {
		return nil, err
	}
	if count >= crmLimitStatuses {
		return nil, crmRefused("too many statuses")
	}
	taken, err := w.labelTaken(ctx, label, nil)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, crmRefused("status label already exists")
	}
	tone := crmTones[count%int64(len(crmTones))]
	statusID := newCrmID()
	if _, err := w.tx.ExecContext(ctx, `INSERT INTO crm_statuses (status_id, label, tone, position, created_at)
		VALUES (?, ?, ?, (SELECT coalesce(max(position), -1) + 1 FROM crm_statuses), ?)`,
		statusID, label, tone, w.at); err != nil {
		return nil, err
	}
	return &statusID, nil
}

func (w *crmWrite) customStatus(ctx context.Context, statusID string) (crmStatusRecord, error) {
	if crmBuiltinStatuses[statusID] {
		return crmStatusRecord{}, crmRefused("built-in statuses cannot be renamed or deleted")
	}
	return w.store.status(ctx, w.tx, statusID)
}

func (w *crmWrite) renameStatus(ctx context.Context, statusID, label string) error {
	if _, err := w.customStatus(ctx, statusID); err != nil {
		return err
	}
	taken, err := w.labelTaken(ctx, label, &statusID)
	if err != nil {
		return err
	}
	if taken {
		return crmRefused("status label already exists")
	}
	_, err = w.tx.ExecContext(ctx, "UPDATE crm_statuses SET label = ? WHERE status_id = ?", label, statusID)
	return err
}

func (w *crmWrite) statusChanged(ctx context.Context, customerID string, from, to crmStatusRecord) error {
	return w.record(ctx, customerID, "status-changed", map[string]any{
		"from": from.ID, "to": to.ID,
		"fromLabel": nullableAny(from.Label), "toLabel": nullableAny(to.Label),
	})
}

func (w *crmWrite) deleteStatus(ctx context.Context, statusID, replaceWith string) error {
	from, err := w.customStatus(ctx, statusID)
	if err != nil {
		return err
	}
	to, err := w.store.status(ctx, w.tx, replaceWith)
	if err != nil {
		return err
	}
	customers := []string{}
	rows, err := w.tx.QueryContext(ctx,
		"SELECT customer_id FROM crm_customers WHERE status_id = ?", statusID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		customers = append(customers, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if _, err := w.tx.ExecContext(ctx,
		"UPDATE crm_customers SET status_id = ? WHERE status_id = ?", to.ID, statusID); err != nil {
		return err
	}
	for _, customerID := range customers {
		if err := w.statusChanged(ctx, customerID, from, to); err != nil {
			return err
		}
	}
	_, err = w.tx.ExecContext(ctx, "DELETE FROM crm_statuses WHERE status_id = ?", statusID)
	return err
}

// crmSearchText is normalizeCrmSearch over the text fields as a
// JSON object (crm-store.ts searchText): NFKD-lite (lowercase,
// strip combining marks, fold the common precomposed Latin
// letters), because golang.org/x/text is not in go.mod.
func crmSearchText(text map[string]string) string {
	normalized := make(map[string]string, len(crmTextFields))
	for _, field := range crmTextFields {
		normalized[field] = normalizeCrmSearch(text[field])
	}
	body, _ := json.Marshal(normalized)
	return string(body)
}

func normalizeCrmSearch(value string) string {
	var b strings.Builder
	for _, r := range value {
		if base, ok := crmFoldRune[r]; ok {
			r = base
		}
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.ToLower(b.String())
}

// crmFoldRune folds the common precomposed Latin letters to
// their base letter (the NFKD decomposition without the
// combining mark, which normalizeCrmSearch then drops).
var crmFoldRune = map[rune]rune{
	'à': 'a', 'á': 'a', 'â': 'a', 'ã': 'a', 'ä': 'a', 'å': 'a', 'ā': 'a', 'ă': 'a', 'ą': 'a',
	'À': 'A', 'Á': 'A', 'Â': 'A', 'Ã': 'A', 'Ä': 'A', 'Å': 'A', 'Ā': 'A', 'Ă': 'A', 'Ą': 'A',
	'æ': 'a', 'Æ': 'A',
	'ç': 'c', 'ć': 'c', 'ĉ': 'c', 'ċ': 'c', 'č': 'c',
	'Ç': 'C', 'Ć': 'C', 'Ĉ': 'C', 'Ċ': 'C', 'Č': 'C',
	'ď': 'd', 'đ': 'd', 'ð': 'd', 'Ď': 'D', 'Đ': 'D', 'Ð': 'D',
	'è': 'e', 'é': 'e', 'ê': 'e', 'ë': 'e', 'ē': 'e', 'ĕ': 'e', 'ė': 'e', 'ę': 'e', 'ě': 'e',
	'È': 'E', 'É': 'E', 'Ê': 'E', 'Ë': 'E', 'Ē': 'E', 'Ĕ': 'E', 'Ė': 'E', 'Ę': 'E', 'Ě': 'E',
	'ĝ': 'g', 'ğ': 'g', 'ġ': 'g', 'ģ': 'g', 'Ĝ': 'G', 'Ğ': 'G', 'Ġ': 'G', 'Ģ': 'G',
	'ĥ': 'h', 'ħ': 'h', 'Ĥ': 'H', 'Ħ': 'H',
	'ì': 'i', 'í': 'i', 'î': 'i', 'ï': 'i', 'ĩ': 'i', 'ī': 'i', 'ĭ': 'i', 'į': 'i', 'ı': 'i',
	'Ì': 'I', 'Í': 'I', 'Î': 'I', 'Ï': 'I', 'Ĩ': 'I', 'Ī': 'I', 'Ĭ': 'I', 'Į': 'I', 'İ': 'I',
	'ĵ': 'j', 'Ĵ': 'J',
	'ķ': 'k', 'Ķ': 'K',
	'ĺ': 'l', 'ļ': 'l', 'ľ': 'l', 'ŀ': 'l', 'ł': 'l',
	'Ĺ': 'L', 'Ļ': 'L', 'Ľ': 'L', 'Ŀ': 'L', 'Ł': 'L',
	'ñ': 'n', 'ń': 'n', 'ņ': 'n', 'ň': 'n', 'ŋ': 'n',
	'Ñ': 'N', 'Ń': 'N', 'Ņ': 'N', 'Ň': 'N', 'Ŋ': 'N',
	'ò': 'o', 'ó': 'o', 'ô': 'o', 'õ': 'o', 'ö': 'o', 'ø': 'o', 'ō': 'o', 'ŏ': 'o', 'ő': 'o',
	'Ò': 'O', 'Ó': 'O', 'Ô': 'O', 'Õ': 'O', 'Ö': 'O', 'Ø': 'O', 'Ō': 'O', 'Ŏ': 'O', 'Ő': 'O',
	'œ': 'o', 'Œ': 'O',
	'ŕ': 'r', 'ŗ': 'r', 'ř': 'r', 'Ŕ': 'R', 'Ŗ': 'R', 'Ř': 'R',
	'ś': 's', 'ŝ': 's', 'ş': 's', 'š': 's', 'ș': 's', 'ß': 's',
	'Ś': 'S', 'Ŝ': 'S', 'Ş': 'S', 'Š': 'S', 'Ș': 'S', 'ẞ': 'S',
	'ţ': 't', 'ť': 't', 'ŧ': 't', 'ț': 't', 'Ţ': 'T', 'Ť': 'T', 'Ŧ': 'T', 'Ț': 'T',
	'ù': 'u', 'ú': 'u', 'û': 'u', 'ü': 'u', 'ũ': 'u', 'ū': 'u', 'ŭ': 'u', 'ů': 'u', 'ű': 'u', 'ų': 'u',
	'Ù': 'U', 'Ú': 'U', 'Û': 'U', 'Ü': 'U', 'Ũ': 'U', 'Ū': 'U', 'Ŭ': 'U', 'Ů': 'U', 'Ű': 'U', 'Ų': 'U',
	'ý': 'y', 'ÿ': 'y', 'Ý': 'Y',
	'ź': 'z', 'ż': 'z', 'ž': 'z', 'Ź': 'Z', 'Ż': 'Z', 'Ž': 'Z',
}
