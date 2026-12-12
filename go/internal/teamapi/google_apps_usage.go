package teamapi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Google Apps usage (google-apps-usage-v1.ts): POST
// /v1/admin/host/google-apps-usage and .../limit.
//
// The Bun host backs this from GoogleAppsAllowance
// (src/main/google-apps-allowance.ts): a per-month preference file
// (openbot-google-apps-usage-v1.json) with the Google MCP call counts,
// the paid credits reconciled with CentralAuth, and the monthly credit
// limit. The same file shape is used here, so a Bun-written file is
// read as-is (and vice versa).
//
// What this host can back honestly: the preference state, the limit
// update and the paid credits read (CentralAuth GET
// /v1/google-apps/credits, host headers). The host itself performs no
// Gmail/Calendar/Drive calls — there is no Google MCP connector here —
// so the call counters stay at whatever the file holds (zero unless a
// connector writes them). Stop states (limit/credits) are not produced
// because credits are never spent by this host.
//
// Announcement is required for the phone's Google Apps settings screen
// (the app gates the row on google-apps-usage-v1 and additionally hides
// it until googleAppsCharged(month), i.e. 2027-04, when Google app calls
// start being charged).

// GoogleAppsUsageCapability is the google-apps-usage-v1 capability.
const GoogleAppsUsageCapability = "google-apps-usage-v1"

// Google Apps routes (google-apps-usage-v1.ts GOOGLE_APPS_USAGE_ROUTES).
const (
	GoogleAppsUsageRoute      = "/v1/admin/host/google-apps-usage"
	GoogleAppsUsageLimitRoute = "/v1/admin/host/google-apps-usage/limit"
)

// Contract constants (packages/contracts/src/google-apps-usage.ts).
const (
	googleAppsFreeCalls      = 500
	googleAppsCallsPerCredit = 50
	googleAppsLimitMax       = 100_000
	googleAppsDefaultLimit   = 500
	googleAppsPreferenceFile = "openbot-google-apps-usage-v1.json"
)

// GoogleAppsPaidCredits reads the month's paid credits from CentralAuth
// for this host. Implemented by *account.Client.
type GoogleAppsPaidCredits interface {
	GoogleAppsPaidCredits(ctx context.Context, month string) (int, error)
}

// GoogleAppsUsageDeps wires the Google Apps usage service.
type GoogleAppsUsageDeps struct {
	// UserData is the userData directory that holds the preference file.
	UserData string
	// Credits is optional: nil serves the stored paid credits only
	// (signed-out or test wiring).
	Credits GoogleAppsPaidCredits
	// Now is a test seam.
	Now func() time.Time
}

type googleAppsCalls struct {
	Gmail    int `json:"gmail"`
	Calendar int `json:"calendar"`
	Drive    int `json:"drive"`
}

type googleAppsState struct {
	Version      int             `json:"version"`
	Month        string          `json:"month"`
	Calls        googleAppsCalls `json:"calls"`
	PaidCredits  int             `json:"paidCredits"`
	LimitCredits *int            `json:"limitCredits"`
	Receipt      *string         `json:"receipt"`
	ReceiptPaid  int             `json:"receiptPaid"`
}

type googleAppsUsageService struct {
	path    string
	credits GoogleAppsPaidCredits
	now     func() time.Time

	mu sync.Mutex
}

func defaultGoogleAppsState() googleAppsState {
	limit := googleAppsDefaultLimit
	return googleAppsState{Version: 1, LimitCredits: &limit}
}

// WithGoogleAppsUsage attaches the google-apps-usage-v1 routes and
// announces the capability. Call once at startup.
func (r *Router) WithGoogleAppsUsage(deps GoogleAppsUsageDeps) []string {
	if r == nil || deps.UserData == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == GoogleAppsUsageCapability {
			return nil
		}
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	svc := &googleAppsUsageService{
		path:    filepath.Join(deps.UserData, googleAppsPreferenceFile),
		credits: deps.Credits,
		now:     now,
	}
	refs := []RouteRef{
		{Method: "POST", Path: GoogleAppsUsageRoute},
		{Method: "POST", Path: GoogleAppsUsageLimitRoute},
	}
	r.routes = append(r.routes,
		Route{Method: "POST", Pattern: GoogleAppsUsageRoute, Capability: GoogleAppsUsageCapability, Handler: svc.handleUsage, Admin: true},
		Route{Method: "POST", Pattern: GoogleAppsUsageLimitRoute, Capability: GoogleAppsUsageCapability, Handler: svc.handleLimit, Admin: true},
	)
	r.ensureCapabilityDefLocked(GoogleAppsUsageCapability, refs)
	r.setAnnouncedLocked(GoogleAppsUsageCapability)
	return []string{GoogleAppsUsageCapability}
}

// googleAppsClaimCheck mirrors the Bun `capabilities.has(...)` guard: a
// peer that did not claim google-apps-usage-v1 gets the honest 400.
func googleAppsClaimCheck(req Request) error {
	if req.Peer.Capabilities != nil && !PromptsExtPeerHasCapability(req.Peer, GoogleAppsUsageCapability) {
		return errUnsupported("Google apps usage unsupported.")
	}
	return nil
}

func (s *googleAppsUsageService) month() string {
	return s.now().UTC().Format("2006-01")
}

func googleAppsMonthEndMillis(month string) int64 {
	t, err := time.Parse("2006-01", month)
	if err != nil {
		return 0
	}
	return time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
}

// roll resets the month-scoped fields when the stored month differs,
// keeping the limit preference (GoogleAppsAllowance.#roll).
func (s *googleAppsState) roll(month string) {
	if s.Month == month {
		return
	}
	limit := s.LimitCredits
	*s = googleAppsState{Version: 1, Month: month, LimitCredits: limit}
}

// googleAppsMonthOK mirrors GOOGLE_APPS_MONTH_PATTERN.
func googleAppsMonthOK(month string) bool {
	t, err := time.Parse("2006-01", month)
	return err == nil && t.Format("2006-01") == month
}

const googleAppsMaxCalls = 1_000_000_000

func (s *googleAppsUsageService) loadLocked() googleAppsState {
	state := defaultGoogleAppsState()
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return state
	}
	var stored googleAppsState
	if err := json.Unmarshal(raw, &stored); err != nil || stored.Version != 1 {
		return state
	}
	if !googleAppsMonthOK(stored.Month) {
		return state
	}
	for _, calls := range []int{stored.Calls.Gmail, stored.Calls.Calendar, stored.Calls.Drive} {
		if calls < 0 || calls > googleAppsMaxCalls {
			return state
		}
	}
	if stored.PaidCredits < 0 || stored.PaidCredits > googleAppsMaxCalls {
		return state
	}
	if stored.LimitCredits != nil && (*stored.LimitCredits < 0 || *stored.LimitCredits > googleAppsLimitMax) {
		return state
	}
	return stored
}

// saveLocked writes the preference atomically (unique temp file, fsync,
// rename). Errors surface to the caller: a lost limit update must not
// answer 200.
func (s *googleAppsUsageService) saveLocked(state googleAppsState) error {
	state.Version = 1
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), filepath.Base(s.path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, s.path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

func googleAppsStoreError() *Error {
	return &Error{Code: "host_error", Message: "Could not save the Google apps state.", Status: 500}
}

// snapshot builds the wire shape (GoogleAppsAllowance.usage).
func (s *googleAppsUsageService) snapshot(state googleAppsState, month string) map[string]any {
	var limit any
	if state.LimitCredits != nil {
		limit = *state.LimitCredits
	}
	return map[string]any{
		"month":          month,
		"resetsAt":       googleAppsMonthEndMillis(month),
		"freeCalls":      googleAppsFreeCalls,
		"callsPerCredit": googleAppsCallsPerCredit,
		"calls": map[string]any{
			"gmail":    state.Calls.Gmail,
			"calendar": state.Calls.Calendar,
			"drive":    state.Calls.Drive,
		},
		"paidCredits":  state.PaidCredits,
		"limitCredits": limit,
		"stopped":      nil,
	}
}

// refreshCredits reconciles the paid credits with CentralAuth. The
// saved value only grows (GoogleAppsAllowance.#savePaid); a failed read
// keeps the stored value and never fails the route. The network read
// runs outside the mutex; the save re-loads the current state so a
// concurrent /limit update is never overwritten.
func (s *googleAppsUsageService) refreshCredits(ctx context.Context, month string) {
	if s.credits == nil {
		return
	}
	paid, err := s.credits.GoogleAppsPaidCredits(ctx, month)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.loadLocked()
	state.roll(month)
	if paid > state.PaidCredits {
		state.PaidCredits = paid
		_ = s.saveLocked(state) // best effort: the read still answers
	}
}

// handleUsage serves POST /v1/admin/host/google-apps-usage -> snapshot.
func (s *googleAppsUsageService) handleUsage(ctx context.Context, req Request) (Result, error) {
	if _, err := decodeAdminBody(req.Body, nil, nil); err != nil {
		return Result{}, err
	}
	if err := googleAppsClaimCheck(req); err != nil {
		return Result{}, err
	}
	month := s.month()
	s.mu.Lock()
	state := s.loadLocked()
	if state.Month != month {
		state.roll(month)
		if err := s.saveLocked(state); err != nil {
			s.mu.Unlock()
			return Result{}, googleAppsStoreError()
		}
	}
	s.mu.Unlock()
	s.refreshCredits(ctx, month)
	s.mu.Lock()
	snapshot := s.snapshot(s.loadLocked(), month)
	s.mu.Unlock()
	return Result{Status: 200, Body: snapshot}, nil
}

// handleLimit serves POST /v1/admin/host/google-apps-usage/limit
// `{limitCredits: number|null}` -> the new snapshot.
func (s *googleAppsUsageService) handleLimit(ctx context.Context, req Request) (Result, error) {
	if err := googleAppsClaimCheck(req); err != nil {
		return Result{}, err
	}
	raw, err := decodeAdminBody(req.Body, []string{"limitCredits"}, nil)
	if err != nil {
		return Result{}, err
	}
	var limit *int
	if value := raw["limitCredits"]; len(value) > 0 && string(value) != "null" {
		var parsed int
		if err := json.Unmarshal(value, &parsed); err != nil || parsed < 0 || parsed > googleAppsLimitMax {
			return Result{}, errInvalid("limitCredits must be a non-negative integer up to 100000 or null")
		}
		limit = &parsed
	}
	month := s.month()
	s.mu.Lock()
	state := s.loadLocked()
	state.roll(month)
	state.LimitCredits = limit
	if err := s.saveLocked(state); err != nil {
		s.mu.Unlock()
		return Result{}, googleAppsStoreError()
	}
	snapshot := s.snapshot(state, month)
	s.mu.Unlock()
	return Result{Status: 200, Body: snapshot}, nil
}
