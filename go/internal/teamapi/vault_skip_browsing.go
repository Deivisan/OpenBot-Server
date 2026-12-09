package teamapi

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Vault-skip projection (browser-vault-skip-v1.ts) and the browsing
// recording store/seam (browsing-memory-v1.ts recording half). Both
// surfaces were deferred with named producers; this file ships the
// pure projections and the store, and is explicit about what is still
// producer-blocked here. No fake steps or fake takeovers are invented.
//
// --- browser-vault-skip-v1 ---------------------------------------------------
//
// Wire shape (ipc-approvals.ts BrowserTakeoverRequest): a takeover
// request {requestId, agentId, threadId, turnId, tabId,
// secret?, reason?, vaultSkip?} rides two surfaces, both restored by
// mapBrowserTakeoverRequests (browser-secret-v1.ts):
//   - the {type:"browser-takeover-requested", request} event, and
//   - runtime-snapshot events, snapshot.pendingBrowserTakeovers[]
//     (matched back by requestId).
// vaultSkip is one of agent-script|field-kind|login-choice|no-secret|
// vault-unreadable. The Bun producer (attention-registry.ts
// #fillFromVault) sets it on the pending request when the shared
// vault fill is skipped for a card-worthy reason (scripted origin
// after a loginId call, non-fillable field kind, several saved
// logins without a loginId, chosen login without the secret, or an
// unreadable password manager), and deletes it when the secret is
// answered before re-emitting the takeover. Other skip reasons
// (other-username, unknown-login without other logins, no-code,
// agent-scripted without a loginId) only set the internal
// vaultSkipped note for the agent, never the card field.
//
// Encode/decode gating (v8-base-adapter.ts): the field leaves the
// host only when the peer claimed browser-vault-skip-v1
// (options.browserVaultSkip); on decode the restore always runs and
// an unknown reason invalidates the event. RestoreBrowserVaultSkip
// below mirrors that, with RestoreBrowserVaultSkipForPeer as the
// encode-side gate.
//
// Announcement (verified in the fork, src/main/team-api-server.ts
// #servedCapabilities): browser-vault-skip-v1 has NO special gate —
// it falls through to `return true`, unlike
// browser-secret-vault-v1/vault-v1..v4, which require the vault
// option. Its only condition is protocol visibility (V9 in
// current.ts), which this host's floor (protocol minimum 9) already
// satisfies. So the Bun announcement condition, when a producer
// exists, is unconditional — no vault/browser gate to mirror.
//
// Go producer state: NOT live. acp.PendingRequest carries no tabId,
// secret or vaultSkip (internal/acp/pending.go) and WirePendingPrompt
// hardcodes isSecret false (pending_inputs.go), and the browser host
// is honest-empty (browser_empty.go refuses every takeover). So
// PendingBrowserTakeovers over today's holds is always empty, and
// the capability stays UNANNOUNCED (DeclareBrowserVaultSkipCapability
// registers the manifest entry only, the queue-hold/uiblocks
// precedent): announcing a marker that can never appear would break
// the repo invariant and TestBrowserEmptyAnnouncesServedOnly.
// Activation, precisely: (1) the acp/browser lane gives its holds a
// tabId+secret+vaultSkip and BrowserTakeoverWire() (see
// BrowserTakeoverWireSource), (2) the takeover event/snapshot encode
// path passes through RestoreBrowserVaultSkipForPeer, (3) the
// coordinator flips the one manifest entry to announced. Until then
// the projection is ready and tested, the wire never carries it.
//
// --- browsing-memory recording -------------------------------------------------
//
// Bun semantics (src/backend/user-browsing-log.ts, browser-host.ts
// #bindUserBrowsing/#recordUserStep, application-services.ts):
//   - Recorded steps are page views and clicks ONLY — never form
//     fills, typed text or input values. A page step is
//     {kind:"page", host, path, title?} on did-finish-load /
//     page-title-updated / did-navigate-in-page (main frame); a
//     click step is {kind:"click", host, path, role?, name?} from
//     the click target at the press point. host/path come from
//     stepPlace over the scrubbed URL (http/https only, code-like
//     path segments collapsed to ":id"); title/name are scrubbed and
//     collapsed to 80 UTF-16 units by the producer (stepText), the
//     stored schema caps every text field at 120.
//   - Gating, all required: preference enabled; tab has an owner
//     agent, is not secret/private/destroyed; tab is a takeover or
//     user-control tab; the agent's builtin memory is active; and no
//     teach recording owns the tab (teach takes precedence).
//     BrowsingStepAllowed is that predicate.
//   - Caps: 80 steps per agent (tail kept); a page step repeating
//     the last page step's host+path coalesces (title-only update
//     replaces the last step, identical replays are no-ops).
//   - Retention: 30 days. Expired steps prune on load/change and
//     pending() only returns unexpired ones. reviewed(through)
//     drops steps at or before the watermark the memory-review job
//     consumed; forgetAgent drops one agent; turning the preference
//     off clears the whole log and deletes the file
//     (openbot-browsing-steps-v1.json in userData).
//
// Go producer state: the preference surface already exists
// (BrowsingMemoryStore, admin routes) but there is NO step source:
// the Go browser host is honest-empty and emits no navigations or
// clicks, so recording has nothing to record. This file therefore
// ships UserBrowsingLogStore (record/append/prune/review/clear with
// the Bun caps, persisted in the Bun file shape) plus the gate, and
// synthesizes nothing. Activation, precisely: a real browser host
// that owns tabs with ownerAgentId + scrubbed URL/title + click
// targets calls Record through BrowsingStepAllowed +
// BrowsingMemoryStore.Load(), the memory-review lane consumes
// Pending/Reviewed, and disabling the preference calls Clear().
// Deviations from Bun, noted: a corrupt or non-v1 steps file reads
// as empty and the next write replaces it (Bun also keeps a newer
// version's file untouched); load-time pruning is applied in memory
// and persisted on the next mutation instead of at load.

// BrowserVaultSkipCapability is the pinned capability name
// (browser-vault-skip-v1.ts).
const BrowserVaultSkipCapability = "browser-vault-skip-v1"

// ErrInvalidBrowserVaultSkipReason mirrors the Bun restore throw.
var ErrInvalidBrowserVaultSkipReason = errors.New("Invalid browser vault skip reason.")

// ErrInvalidBrowserTakeoverReason mirrors restoreBrowserTakeoverReason.
var ErrInvalidBrowserTakeoverReason = errors.New("Invalid browser takeover reason.")

// ErrInvalidBrowserSecretMetadata mirrors restoreRequest's throw
// (browser-secret-v1.ts).
var ErrInvalidBrowserSecretMetadata = errors.New("Invalid secure authentication metadata.")

var browserVaultSkipReasons = []string{
	"agent-script",
	"field-kind",
	"login-choice",
	"no-secret",
	"vault-unreadable",
}

const (
	browserVaultSkipIdentifierLimit = 128
	browserTakeoverReasonSignIn     = "sign-in-blocked"
)

// BrowserVaultSkipReasonList returns the vault-skip reasons
// (a copy; the canonical order is the Bun BROWSER_VAULT_SKIP_REASONS).
func BrowserVaultSkipReasonList() []string {
	out := make([]string, len(browserVaultSkipReasons))
	copy(out, browserVaultSkipReasons)
	return out
}

// IsBrowserVaultSkipReason reports whether reason is a valid
// BrowserVaultSkipReason.
func IsBrowserVaultSkipReason(reason string) bool {
	for _, known := range browserVaultSkipReasons {
		if reason == known {
			return true
		}
	}
	return false
}

// DeclareBrowserVaultSkipCapability registers the
// browser-vault-skip-v1 manifest entry UNANNOUNCED (no HTTP routes:
// the marker is an event side-projection). See the announcement note
// in the file header: Bun announces it unconditionally (fallthrough
// in #servedCapabilities, protocol >= V9), but this host has no
// takeover producer yet, so the coordinator flips it only when the
// producer in the activation note lands.
func (r *Router) DeclareBrowserVaultSkipCapability() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(BrowserVaultSkipCapability, nil)
	return []string{BrowserVaultSkipCapability}
}

// BrowserVaultSkipForPeer reports whether a peer may receive the
// vaultSkip field: it claimed browser-vault-skip-v1, or it sent no
// capability list (local socket/tests pass — the pending-inputs and
// queue-hold precedent).
func BrowserVaultSkipForPeer(capabilities []string) bool {
	if capabilities == nil {
		return true
	}
	for _, claimed := range capabilities {
		if claimed == BrowserVaultSkipCapability {
			return true
		}
	}
	return false
}

// BrowserSecretWire is the secret metadata a takeover request may
// carry (ipc-browser-secret.ts BrowserSecretRequest). Only the
// metadata ever rides the wire projection; the secret value itself
// travels the separate respond routes.
type BrowserSecretWire struct {
	Method         string `json:"method"`
	Origin         string `json:"origin"`
	Digits         int    `json:"digits"`
	RequiresReload bool   `json:"requiresReload,omitempty"`
}

// BrowserTakeoverRequestWire is one BrowserTakeoverRequest
// (ipc-approvals.ts) as a future takeover producer would emit it.
type BrowserTakeoverRequestWire struct {
	RequestID json.RawMessage
	AgentID   string
	ThreadID  string
	TurnID    string
	TabID     string
	Secret    *BrowserSecretWire
	// Reason is "" or "sign-in-blocked".
	Reason string
	// VaultSkip is "" or one of BrowserVaultSkipReasonList().
	VaultSkip string
}

// BrowserTakeoverWireSource is the seam a hold implements once a
// producer can fill a takeover request (today no hold does:
// acp.PendingRequest has no tab/secret/vault fields). Pending-
// BrowserTakeovers asserts it per hold; the acp lane adding this
// method is activation step (1) in the header.
type BrowserTakeoverWireSource interface {
	BrowserTakeoverWire() (BrowserTakeoverRequestWire, bool)
}

func isBrowserVaultSkipIdentifier(value string) bool {
	return value != "" && utf16Len(value) <= browserVaultSkipIdentifierLimit
}

// validBrowserSecretWire mirrors isBrowserSecretRequest: method
// password|otp|authenticator, digits 4..12, origin an https URL
// equal to its own origin and at most 2048 units, requiresReload
// only ever true (the wire struct cannot express false).
func validBrowserSecretWire(secret *BrowserSecretWire) bool {
	if secret == nil {
		return false
	}
	switch secret.Method {
	case "password", "otp", "authenticator":
	default:
		return false
	}
	if secret.Digits < 4 || secret.Digits > 12 {
		return false
	}
	if utf16Len(secret.Origin) > 2048 {
		return false
	}
	parsed, err := url.Parse(secret.Origin)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return false
	}
	return secret.Origin == parsed.Scheme+"://"+parsed.Host
}

// WireBrowserTakeoverRequest renders one takeover request wire map,
// validating it the way isBrowserTakeoverRequest does (identifiers
// at most 128 UTF-16 units, requestId string|number bounded, secret
// metadata valid when present, reason/vaultSkip in their enums).
// Optional keys are omitted when unset, exactly like the contract.
func WireBrowserTakeoverRequest(req BrowserTakeoverRequestWire) (map[string]any, error) {
	requestID, err := decodePendingRequestID(req.RequestID)
	if err != nil {
		return nil, err
	}
	for _, id := range []string{req.AgentID, req.ThreadID, req.TurnID, req.TabID} {
		if !isBrowserVaultSkipIdentifier(id) {
			return nil, errInvalid("browser takeover request is invalid")
		}
	}
	if req.Secret != nil && !validBrowserSecretWire(req.Secret) {
		return nil, ErrInvalidBrowserSecretMetadata
	}
	if req.Reason != "" && req.Reason != browserTakeoverReasonSignIn {
		return nil, ErrInvalidBrowserTakeoverReason
	}
	if req.VaultSkip != "" && !IsBrowserVaultSkipReason(req.VaultSkip) {
		return nil, ErrInvalidBrowserVaultSkipReason
	}
	wire := map[string]any{
		"requestId": json.RawMessage(requestID),
		"agentId":   req.AgentID,
		"threadId":  req.ThreadID,
		"turnId":    req.TurnID,
		"tabId":     req.TabID,
	}
	if req.Secret != nil {
		secret := map[string]any{
			"method": req.Secret.Method,
			"origin": req.Secret.Origin,
			"digits": req.Secret.Digits,
		}
		if req.Secret.RequiresReload {
			secret["requiresReload"] = true
		}
		wire["secret"] = secret
	}
	if req.Reason != "" {
		wire["reason"] = req.Reason
	}
	if req.VaultSkip != "" {
		wire["vaultSkip"] = req.VaultSkip
	}
	return wire, nil
}

// PendingBrowserTakeovers projects the live holds of src into
// takeover request wires: only holds implementing
// BrowserTakeoverWireSource contribute, and a hold whose wire fails
// validation is dropped (a malformed marker never leaves the host).
// On today's holds — ACP holds with no tab/secret/vault signal —
// the result is always empty.
func PendingBrowserTakeovers(src PendingInputSource) []map[string]any {
	if src == nil {
		return nil
	}
	out := []map[string]any{}
	for _, hold := range src.PendingRequests() {
		if hold == nil {
			continue
		}
		source, ok := any(hold).(BrowserTakeoverWireSource)
		if !ok {
			continue
		}
		req, ok := source.BrowserTakeoverWire()
		if !ok {
			continue
		}
		wire, err := WireBrowserTakeoverRequest(req)
		if err != nil {
			continue
		}
		out = append(out, wire)
	}
	return out
}

// RestoreBrowserVaultSkip mirrors restoreBrowserVaultSkip over
// decoded JSON values: it copies source's vaultSkip onto the
// matching projected takeover request (the browser-takeover-requested
// event, or each runtime-snapshot pendingBrowserTakeovers entry
// matched by requestId). Non-record shapes pass through unchanged;
// an unknown reason is ErrInvalidBrowserVaultSkipReason (the Bun
// throw that invalidates the event). Inputs are never mutated.
func RestoreBrowserVaultSkip(projected, source any) (any, error) {
	projectedRecord, projectedOK := projected.(map[string]any)
	sourceRecord, sourceOK := source.(map[string]any)
	if !projectedOK || !sourceOK {
		return projected, nil
	}
	if projectedRecord["type"] == "browser-takeover-requested" {
		if _, present := projectedRecord["request"]; !present {
			return projected, nil
		}
		restored, err := restoreVaultSkipOn(projectedRecord["request"], sourceRecord["request"])
		if err != nil {
			return nil, err
		}
		out := make(map[string]any, len(projectedRecord))
		for key, value := range projectedRecord {
			out[key] = value
		}
		out["request"] = restored
		return out, nil
	}
	if projectedRecord["type"] != "runtime-snapshot" {
		return projected, nil
	}
	projectedSnapshot, projectedIsRecord := projectedRecord["snapshot"].(map[string]any)
	sourceSnapshot, sourceIsRecord := sourceRecord["snapshot"].(map[string]any)
	if !projectedIsRecord || !sourceIsRecord {
		return projected, nil
	}
	targets, targetsOK := projectedSnapshot["pendingBrowserTakeovers"].([]any)
	originals, originalsOK := sourceSnapshot["pendingBrowserTakeovers"].([]any)
	if !targetsOK || !originalsOK {
		return projected, nil
	}
	restoredTargets := make([]any, len(targets))
	for i, target := range targets {
		targetRecord, isRecord := target.(map[string]any)
		if !isRecord {
			restoredTargets[i] = target
			continue
		}
		var original any
		for _, candidate := range originals {
			candidateRecord, candidateOK := candidate.(map[string]any)
			if candidateOK && reflect.DeepEqual(candidateRecord["requestId"], targetRecord["requestId"]) {
				original = candidate
				break
			}
		}
		restored, err := restoreVaultSkipOn(target, original)
		if err != nil {
			return nil, err
		}
		restoredTargets[i] = restored
	}
	outSnapshot := make(map[string]any, len(projectedSnapshot))
	for key, value := range projectedSnapshot {
		outSnapshot[key] = value
	}
	outSnapshot["pendingBrowserTakeovers"] = restoredTargets
	out := make(map[string]any, len(projectedRecord))
	for key, value := range projectedRecord {
		out[key] = value
	}
	out["snapshot"] = outSnapshot
	return out, nil
}

// restoreVaultSkipOn is the per-request restore: copy vaultSkip
// from the source request when present and valid.
func restoreVaultSkipOn(target, source any) (any, error) {
	targetRecord, targetOK := target.(map[string]any)
	sourceRecord, sourceOK := source.(map[string]any)
	if !targetOK || !sourceOK {
		return target, nil
	}
	raw, present := sourceRecord["vaultSkip"]
	if !present {
		return target, nil
	}
	reason, isString := raw.(string)
	if !isString || !IsBrowserVaultSkipReason(reason) {
		return nil, ErrInvalidBrowserVaultSkipReason
	}
	out := make(map[string]any, len(targetRecord)+1)
	for key, value := range targetRecord {
		out[key] = value
	}
	out["vaultSkip"] = reason
	return out, nil
}

// RestoreBrowserVaultSkipForPeer is the encode-side projection: a
// peer that did not claim browser-vault-skip-v1 receives the
// projected value unchanged (v8-base-adapter encode semantics).
func RestoreBrowserVaultSkipForPeer(projected, source any, capabilities []string) (any, error) {
	if !BrowserVaultSkipForPeer(capabilities) {
		return projected, nil
	}
	return RestoreBrowserVaultSkip(projected, source)
}

// --- browsing-memory recording store/seam -------------------------------------

// BrowsingStepsFileName is the Bun steps file in userData
// (application-services.ts USER_BROWSING_FILE).
const BrowsingStepsFileName = "openbot-browsing-steps-v1.json"

const (
	// BrowsingStepsPerAgent is STEPS_PER_AGENT in user-browsing-log.ts.
	BrowsingStepsPerAgent = 80
	// UserBrowsingTextCharacters is USER_BROWSING_TEXT_CHARACTERS:
	// the producer-side collapse bound for titles/names (stepText).
	UserBrowsingTextCharacters = 80
	// UserBrowsingRetentionMS is USER_BROWSING_RETENTION_MS (30 days).
	UserBrowsingRetentionMS = int64(30 * 24 * 60 * 60 * 1000)

	browsingStepPathCharacters = 120
	browsingStepSchemaMax      = 120
	browsingStepsFileVersion   = 1
)

// UserBrowsingStep is one stored step (StoredStep in
// user-browsing-log.ts). At is epoch milliseconds, stamped by the
// store. Kind is "page" or "click"; Title rides page steps, Role
// and Name ride click steps.
type UserBrowsingStep struct {
	At    int64   `json:"at"`
	Kind  string  `json:"kind"`
	Host  string  `json:"host"`
	Path  string  `json:"path"`
	Title *string `json:"title,omitempty"`
	Role  *string `json:"role,omitempty"`
	Name  *string `json:"name,omitempty"`
}

// UserBrowsingStepInput is a step before the store stamps At. Host,
// Path, Title, Role and Name are expected producer-scrubbed (Bun
// scrubText/stepPlace/stepText at the browser host); the store
// still caps every text field at the 120-unit schema bound.
type UserBrowsingStepInput struct {
	Kind  string
	Host  string
	Path  string
	Title *string
	Role  *string
	Name  *string
}

// UserBrowsingRecorder is the seam the future browser host records
// through and the memory-review lane consumes. *UserBrowsingLogStore
// implements it; no other implementation exists on this host.
type UserBrowsingRecorder interface {
	Record(agentID string, step UserBrowsingStepInput) (bool, error)
	Pending(agentID string) []UserBrowsingStep
	Reviewed(agentID string, throughMS int64) error
	ForgetAgent(agentID string) error
	Clear() error
}

var _ UserBrowsingRecorder = (*UserBrowsingLogStore)(nil)

// BrowsingStepText mirrors stepText: whitespace runs collapse to one
// space, the result trims, and a value over limit UTF-16 units is
// cut to limit-1 units plus an ellipsis. A limit below 1 yields "".
func BrowsingStepText(text string, limit int) string {
	if limit < 1 {
		return ""
	}
	line := strings.Join(strings.Fields(text), " ")
	if utf16Len(line) > limit {
		return truncateUTF16(line, limit-1) + "…"
	}
	return line
}

// BrowsingStepPlace mirrors stepPlace: only http/https URLs with a
// hostname yield a place; code-like path segments collapse to
// ":id" so ids/tokens never persist; host and path cap at 120
// units through BrowsingStepText. The caller passes the scrubbed
// URL (secret scrubbing is the browser host's job, as in Bun).
func BrowsingStepPlace(rawURL string) (host, path string, ok bool) {
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return "", "", false
	}
	rawPath := parsed.Path
	if rawPath == "" {
		rawPath = "/"
	}
	segments := strings.Split(rawPath, "/")
	for i, segment := range segments {
		if isBrowsingCodeSegment(segment) {
			segments[i] = ":id"
		}
	}
	return BrowsingStepText(parsed.Hostname(), browsingStepPathCharacters),
		BrowsingStepText(strings.Join(segments, "/"), browsingStepPathCharacters), true
}

// isBrowsingCodeSegment mirrors isCodeSegment: a segment of at
// least 32 units, or a digit-bearing hex/id-like segment
// (/^[0-9a-f-]{8,}$/i), or at least 16 units with a digit and a
// letter and no '-' or '.'.
func isBrowsingCodeSegment(segment string) bool {
	length := utf16Len(segment)
	if length >= 32 {
		return true
	}
	hasDigit, hasLetter, hexLike := false, false, length >= 8
	for _, r := range segment {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F':
			hasLetter = true
		case r >= 'g' && r <= 'z' || r >= 'G' && r <= 'Z':
			hasLetter = true
			hexLike = false
		case r == '-':
		default:
			hexLike = false
		}
	}
	if !hasDigit {
		return false
	}
	if hexLike {
		return true
	}
	return length >= 16 && hasLetter && !strings.ContainsAny(segment, "-.")
}

// BrowsingStepGate carries the tab/agent facts the Bun recording
// gate reads (BrowserHost.#userBrowsingAgent plus the
// application-services record wrapper).
type BrowsingStepGate struct {
	OwnerAgentID          string
	SecretTab             bool
	PrivateTab            bool
	Destroyed             bool
	TakeoverOrUserControl bool
	TeachRecording        bool
	AgentMemoryActive     bool
}

// BrowsingStepAllowed is the recording predicate: preference
// enabled, an owning agent whose builtin memory is active, a
// takeover/user-control tab that is not secret/private/destroyed,
// and no teach recording already owning the tab's steps.
func BrowsingStepAllowed(gate BrowsingStepGate, enabled bool) bool {
	if !enabled || gate.OwnerAgentID == "" {
		return false
	}
	if gate.SecretTab || gate.PrivateTab || gate.Destroyed {
		return false
	}
	if !gate.TakeoverOrUserControl || gate.TeachRecording {
		return false
	}
	return gate.AgentMemoryActive
}

type browsingStepsAgentFile struct {
	AgentID string             `json:"agentId"`
	Steps   []UserBrowsingStep `json:"steps"`
}

type browsingStepsFile struct {
	Version int                      `json:"version"`
	Agents  []browsingStepsAgentFile `json:"agents"`
}

// UserBrowsingLogStore is the browsing-steps log
// (openbot-browsing-steps-v1.json): per-agent page/click steps with
// the Bun caps (80/agent, 30-day retention) and coalescing. The
// zero value is usable once Path is set; Now overrides the clock
// (epoch millis) for tests. It is safe for concurrent use.
type UserBrowsingLogStore struct {
	Path string
	Now  func() int64

	mu     sync.Mutex
	loaded bool
	steps  map[string][]UserBrowsingStep
}

func (s *UserBrowsingLogStore) nowMS() int64 {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UnixMilli()
}

// ensureLoadedLocked reads the file once. A missing, corrupt or
// non-v1 file reads as an empty log (deviation noted in the header:
// Bun additionally preserves a newer version's file untouched).
// Expired steps prune in memory here; the prune persists on the
// next mutation.
func (s *UserBrowsingLogStore) ensureLoadedLocked() {
	if s.loaded {
		return
	}
	s.loaded = true
	s.steps = map[string][]UserBrowsingStep{}
	if s.Path == "" {
		return
	}
	var f browsingStepsFile
	if err := store.ReadJSON(s.Path, &f); err != nil || f.Version != browsingStepsFileVersion {
		return
	}
	for _, agent := range f.Agents {
		if agent.AgentID == "" || len(agent.Steps) == 0 {
			continue
		}
		steps := make([]UserBrowsingStep, len(agent.Steps))
		for i, step := range agent.Steps {
			steps[i] = cloneBrowsingStep(step)
		}
		s.steps[agent.AgentID] = steps
	}
	s.pruneLocked()
}

func cloneBrowsingStep(step UserBrowsingStep) UserBrowsingStep {
	clone := step
	if step.Title != nil {
		value := *step.Title
		clone.Title = &value
	}
	if step.Role != nil {
		value := *step.Role
		clone.Role = &value
	}
	if step.Name != nil {
		value := *step.Name
		clone.Name = &value
	}
	return clone
}

func cloneBrowsingText(ptr *string) *string {
	if ptr == nil {
		return nil
	}
	value := truncateUTF16(*ptr, browsingStepSchemaMax)
	return &value
}

// pruneLocked drops steps at or before the retention cutoff across
// every agent, deleting emptied agents. It reports whether anything
// changed.
func (s *UserBrowsingLogStore) pruneLocked() bool {
	since := s.nowMS() - UserBrowsingRetentionMS
	changed := false
	for agentID, steps := range s.steps {
		kept := make([]UserBrowsingStep, 0, len(steps))
		for _, step := range steps {
			if step.At > since {
				kept = append(kept, step)
			}
		}
		if len(kept) == len(steps) {
			continue
		}
		changed = true
		if len(kept) == 0 {
			delete(s.steps, agentID)
		} else {
			s.steps[agentID] = kept
		}
	}
	return changed
}

// persistLocked writes the whole log (agents in id order for a
// deterministic file). The in-memory state stays authoritative when
// the write fails, like Bun's warn-and-keep going.
func (s *UserBrowsingLogStore) persistLocked() error {
	if s.Path == "" {
		return errors.New("user browsing log: empty path")
	}
	ids := make([]string, 0, len(s.steps))
	for agentID := range s.steps {
		ids = append(ids, agentID)
	}
	sort.Strings(ids)
	agents := make([]browsingStepsAgentFile, 0, len(ids))
	for _, agentID := range ids {
		steps := make([]UserBrowsingStep, len(s.steps[agentID]))
		for i, step := range s.steps[agentID] {
			steps[i] = cloneBrowsingStep(step)
		}
		agents = append(agents, browsingStepsAgentFile{AgentID: agentID, Steps: steps})
	}
	return store.WriteJSONAtomic(s.Path, browsingStepsFile{
		Version: browsingStepsFileVersion,
		Agents:  agents,
	}, 0o644)
}

// Record appends one page/click step for agentID, applying the Bun
// coalescing rule (a page step repeating the last page step's
// host+path with no new title is a no-op; with a new title it
// replaces the last step's title and timestamp), the 80-step tail
// cap and retention pruning. It reports whether the log changed.
// Invalid steps (unknown kind, blank agent, empty host/path after
// the schema cap) are an error and change nothing.
func (s *UserBrowsingLogStore) Record(agentID string, in UserBrowsingStepInput) (bool, error) {
	if in.Kind != "page" && in.Kind != "click" {
		return false, errInvalid("invalid browsing step kind")
	}
	if strings.TrimSpace(agentID) == "" {
		return false, errInvalid("invalid browsing step agent")
	}
	host := truncateUTF16(in.Host, browsingStepSchemaMax)
	path := truncateUTF16(in.Path, browsingStepSchemaMax)
	if host == "" || path == "" {
		return false, errInvalid("invalid browsing step place")
	}
	step := UserBrowsingStep{
		Kind:  in.Kind,
		Host:  host,
		Path:  path,
		Title: cloneBrowsingText(in.Title),
		Role:  cloneBrowsingText(in.Role),
		Name:  cloneBrowsingText(in.Name),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	now := s.nowMS()
	steps := s.steps[agentID]
	last := UserBrowsingStep{}
	hasLast := len(steps) > 0
	if hasLast {
		last = steps[len(steps)-1]
	}
	changed := false
	if step.Kind == "page" && hasLast && last.Kind == "page" && last.Host == step.Host && last.Path == step.Path {
		if step.Title == nil || (last.Title != nil && *last.Title == *step.Title) {
			// Identical replay: no change (prune may still fire below).
		} else {
			steps[len(steps)-1] = UserBrowsingStep{
				At: now, Kind: last.Kind, Host: last.Host, Path: last.Path,
				Title: cloneBrowsingText(step.Title),
				Role:  last.Role,
				Name:  last.Name,
			}
			changed = true
		}
	} else {
		step.At = now
		steps = append(steps, step)
		changed = true
	}
	if changed {
		if len(steps) > BrowsingStepsPerAgent {
			steps = append([]UserBrowsingStep(nil), steps[len(steps)-BrowsingStepsPerAgent:]...)
		}
		s.steps[agentID] = steps
	}
	pruned := s.pruneLocked()
	if !changed && !pruned {
		return false, nil
	}
	if err := s.persistLocked(); err != nil {
		return changed, err
	}
	return changed, nil
}

// Pending returns the agent's unexpired steps (a defensive copy) —
// what the memory-review lane consumes while the preference is on.
func (s *UserBrowsingLogStore) Pending(agentID string) []UserBrowsingStep {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	since := s.nowMS() - UserBrowsingRetentionMS
	out := []UserBrowsingStep{}
	for _, step := range s.steps[agentID] {
		if step.At > since {
			out = append(out, cloneBrowsingStep(step))
		}
	}
	return out
}

// Reviewed drops the agent's steps at or before throughMS (the
// watermark the memory-review job consumed), deleting the agent
// entry when nothing remains.
func (s *UserBrowsingLogStore) Reviewed(agentID string, throughMS int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	steps, ok := s.steps[agentID]
	if !ok {
		return nil
	}
	kept := make([]UserBrowsingStep, 0, len(steps))
	for _, step := range steps {
		if step.At > throughMS {
			kept = append(kept, step)
		}
	}
	if len(kept) == len(steps) {
		return nil
	}
	if len(kept) == 0 {
		delete(s.steps, agentID)
	} else {
		s.steps[agentID] = kept
	}
	return s.persistLocked()
}

// ForgetAgent drops every step of one agent.
func (s *UserBrowsingLogStore) ForgetAgent(agentID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	if _, ok := s.steps[agentID]; !ok {
		return nil
	}
	delete(s.steps, agentID)
	return s.persistLocked()
}

// Clear wipes the whole log and deletes the file — the preference-
// disabled transition (Bun browsingMemory.onChange).
func (s *UserBrowsingLogStore) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	s.steps = map[string][]UserBrowsingStep{}
	if s.Path == "" {
		return nil
	}
	if err := os.Remove(s.Path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
