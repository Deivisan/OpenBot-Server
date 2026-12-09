// Routine/hosted-site conversation markers, the near-payment
// projection and the provider-profile markers (lane
// routines_markers; fork pin 5221b9a222).
//
// Decision table (producer = what actually writes the stamped
// values; "marker" = conversation itemType, never a bridge event;
// "profile" = client-chosen event codec version):
//
//   - routine-event-markers: MARKER. Bun producer appends a system
//     message `routine-event:<created|updated|deleted>:<routineId>`
//     (text = routine name) inside the routine mutation transaction
//     (routine-scheduler.ts:1531). Go: the routines scheduler/store
//     never append conversation messages and the conversation
//     projection hides system rows, so no Go producer exists.
//   - routine-run-event-markers: MARKER. Bun producer is
//     #appendRunTransition (routine-scheduler.ts:1423): a system
//     message `routine-run-event:<status>:<routineId>:<runId>` on
//     every run transition except "queued". Go: scheduler.execute
//     only writes run rows. No producer.
//   - setting-link-markers-v1: MARKER. Bun producer is the agent's
//     show_setting tool (openbot-tool-router.ts:2954 posts a
//     `setting-link:<id>` system card). Go has no tool-card
//     producer (rout_ext.go/turns_ext.go already record this); the
//     id/scope helpers live in rout_ext.go and are reused here.
//   - hosted-site-event-markers: MARKER. Bun producer is
//     hosted-site-coordinator.ts:459 appending
//     `hosted-site-event:<publish|replace|delete>:<status>:<opId>`
//     with a JSON details text. Go has no hosted-sites producer at
//     all (hosted-sites-v1 routes absent). No producer.
//   - near-payment-v1: PROJECTION only (no own routes, no event).
//     withNearPayments/addNearPayments copy a validated
//     ConversationNearPayment from the source value onto encoded
//     nodes carrying the same message id (near-payment-v1.ts;
//     applied team-api-server.ts:2137,3244 and
//     team-webrtc-host-peer.ts:1120,1541 only when the peer claimed
//     the capability). Go has no near-wallet producer and the wire
//     ConversationMessage carries no nearPayment field. The pure
//     projection below mirrors the contract for the wallet lane.
//   - opencode / local-providers / local-providers-v2 /
//     local-providers-v3 / open-providers-v1: PROFILE markers
//     (eventProtocol 4/5/6/7/8, team-api-server.ts:4140-4144). The
//     host's provider really is opencode-only (the ACP layer
//     resolves the opencode binary, internal/acp/path.go), but the
//     capability semantics are "the host encodes events and HTTP
//     answers with this profile's codec" — and this host has no
//     provider-aware codec selection (peerProtocol is a fixed
//     maximum, internal/remote/peer.go; the encoder never branches
//     on claimed provider markers). The v2/v3/open profiles are
//     additionally false on the provider set itself (cursor/cline,
//     pi/muse, arbitrary open providers: none exist here). Bun
//     headless announces all five by fallthrough (no
//     #servedCapabilities case) because its encoder does select
//     per claimed profile; announcing here would claim encoding
//     this host does not perform.
//
// Announce policy (repo invariant: announcement only with route +
// real producer + hermetic test): WithRoutineMarkerCapabilities
// ensures a manifest entry for every marker above and announces
// NONE. Eight defs already exist (baseline_caps_ext.go deferred
// list; setting-link in rout_ext.go) — ensureCapabilityDefLocked
// merges idempotently; near-payment-v1 is the one new entry.
// Activation conditions, per family: (a) routine markers — the
// routines scheduler persists routines.MarkerMessage rows AND the
// conversation projection projects them peer-gated via
// RoutinesMarkersMarkerSupported; (b) setting-link — a Go
// tool-card producer posts setting-link rows; (c) hosted-site —
// the hosted-sites producer lands; (d) near-payment — the
// near-wallet lane stamps payments into message values and the
// event/HTTP encoders apply the projection for claiming peers;
// (e) provider profiles — provider-aware codec selection lands in
// the encoders, after which the Bun-headless announced set
// (all five) may be announced. Until then every marker stays
// declared and unannounced, exactly like the baseline lane left
// them, now with the pure seams (builders in internal/routines,
// parsers/gate/projection here) ready for the wiring batch.
package teamapi

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

// RoutinesMarkersNearPaymentCapability is TEAM_NEAR_PAYMENT_CAPABILITY
// (near-payment-v1.ts). The other nine markers reuse their existing
// constants: RoutineEventMarkersCapability,
// RoutineRunEventMarkersCapability,
// HostedSiteEventMarkersCapability, OpenCodeCapability,
// LocalProvidersCapability, LocalProvidersV2Capability,
// LocalProvidersV3Capability, OpenProvidersV1Capability
// (baseline_caps_ext.go) and RoutExtSettingLinkMarkersCapability
// (rout_ext.go) — declared there, not redeclared here.
const RoutinesMarkersNearPaymentCapability = "near-payment-v1"

// Conversation marker itemType prefixes (ipc-conversation-events.ts;
// setting-link reuses RoutExtSettingLinkItemTypePrefix).
const (
	RoutinesMarkersRoutineEventPrefix    = "routine-event:"
	RoutinesMarkersRoutineRunEventPrefix = "routine-run-event:"
	RoutinesMarkersHostedSiteEventPrefix = "hosted-site-event:"
	routinesMarkersMarketplacePrefix     = "marketplace-suggestion:"
	routinesMarkersIdentifierLimit       = 128
	routinesMarkersRoutineNameLimit      = 80
	routinesMarkersHostedTitleLimit      = 120
	routinesMarkersHostedHostnameLimit   = 253
	routinesMarkersHostedURLLimit        = 8192
	routinesMarkersNearPaymentMaxDepth   = 12
	routinesMarkersNearAmountLimit       = 80
	routinesMarkersNearSymbolLimit       = 160
	routinesMarkersNearReasonLimit       = 500
	routinesMarkersNearDetailLimit       = 1000
)

// routinesMarkersCapabilities lists every marker this lane decides,
// in pin registry order (current.ts:663-677 for the literals).
func routinesMarkersCapabilities() []string {
	return []string{
		HostedSiteEventMarkersCapability,
		RoutineEventMarkersCapability,
		RoutineRunEventMarkersCapability,
		RoutExtSettingLinkMarkersCapability,
		RoutinesMarkersNearPaymentCapability,
		OpenCodeCapability,
		LocalProvidersCapability,
		LocalProvidersV2Capability,
		LocalProvidersV3Capability,
		OpenProvidersV1Capability,
	}
}

// WithRoutineMarkerCapabilities ensures the manifest entry of every
// marker above (zero-route marker shape; the eight pre-existing
// defs merge as no-ops) and announces none of them — no marker has
// a complete producer in this host yet (see the file header). It
// returns the announced names (always empty today), for the daemon
// to log. Call it once at startup; it is idempotent.
func (r *Router) WithRoutineMarkerCapabilities() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range routinesMarkersCapabilities() {
		r.ensureCapabilityDefLocked(name, nil)
	}
	return []string{}
}

// --- marker gate (Bun markerSupported, lane families) -----------------------

// RoutinesMarkersMarkerSupported mirrors markerSupported
// (request-helpers.ts) for this lane's marker families: a peer may
// only receive a message whose itemType belongs to a family it
// claimed. Unknown itemTypes are supported (true). The Bun gate
// also maps the marketplace-suggestion prefix onto
// routine-event-markers; mirrored here. A nil capability list is
// the empty set (local socket/tests): every marker family is then
// unsupported, unknown itemTypes still pass.
func RoutinesMarkersMarkerSupported(itemType string, capabilities []string) bool {
	claimed := make(map[string]bool, len(capabilities))
	for _, capability := range capabilities {
		claimed[capability] = true
	}
	switch {
	case strings.HasPrefix(itemType, RoutinesMarkersRoutineRunEventPrefix):
		return claimed[RoutineRunEventMarkersCapability]
	case strings.HasPrefix(itemType, RoutinesMarkersRoutineEventPrefix),
		strings.HasPrefix(itemType, routinesMarkersMarketplacePrefix):
		return claimed[RoutineEventMarkersCapability]
	case strings.HasPrefix(itemType, RoutinesMarkersHostedSiteEventPrefix):
		return claimed[HostedSiteEventMarkersCapability]
	case strings.HasPrefix(itemType, RoutExtSettingLinkItemTypePrefix):
		return claimed[RoutExtSettingLinkMarkersCapability]
	default:
		return true
	}
}

// --- routine-event-markers --------------------------------------------------

// RoutinesMarkersRoutineEvent is the parsed routine-event marker
// (contracts RoutineConversationEvent without the message text).
type RoutinesMarkersRoutineEvent struct {
	Action    string
	RoutineID string
}

func routinesMarkersIsRoutineAction(action string) bool {
	switch action {
	case "created", "updated", "deleted":
		return true
	default:
		return false
	}
}

// BuildRoutinesMarkersRoutineEventItemType mirrors
// routineConversationEventItemType: it fails (ok=false) for an
// unknown action, a non-identifier routine id, or an itemType over
// INPUT_LIMITS.identifier UTF-16 units.
func BuildRoutinesMarkersRoutineEventItemType(action, routineID string) (string, bool) {
	if !routinesMarkersIsRoutineAction(action) || !routinesMarkersIsIdentifier(routineID) {
		return "", false
	}
	itemType := RoutinesMarkersRoutineEventPrefix + action + ":" + routineID
	if utf16Len(itemType) > routinesMarkersIdentifierLimit {
		return "", false
	}
	return itemType, true
}

// ParseRoutinesMarkersRoutineEventItemType mirrors
// parseRoutineConversationEventItemType: the action is the segment
// before the first separator after the prefix; the remainder is
// the routine id (identifiers may themselves contain ":").
func ParseRoutinesMarkersRoutineEventItemType(itemType string) (RoutinesMarkersRoutineEvent, bool) {
	if !strings.HasPrefix(itemType, RoutinesMarkersRoutineEventPrefix) {
		return RoutinesMarkersRoutineEvent{}, false
	}
	rest := itemType[len(RoutinesMarkersRoutineEventPrefix):]
	separator := strings.Index(rest, ":")
	if separator < 0 {
		return RoutinesMarkersRoutineEvent{}, false
	}
	action, routineID := rest[:separator], rest[separator+1:]
	if !routinesMarkersIsRoutineAction(action) || !routinesMarkersIsIdentifier(routineID) {
		return RoutinesMarkersRoutineEvent{}, false
	}
	return RoutinesMarkersRoutineEvent{Action: action, RoutineID: routineID}, true
}

// RoutinesMarkersRoutineEventFromText mirrors
// routineConversationEvent's text rule over an already-parsed
// system message: the trimmed text is the routine name and must be
// non-empty and at most INPUT_LIMITS.routineName UTF-16 units.
func RoutinesMarkersRoutineEventFromText(itemType, text string) (RoutinesMarkersRoutineEvent, string, bool) {
	event, ok := ParseRoutinesMarkersRoutineEventItemType(itemType)
	if !ok {
		return RoutinesMarkersRoutineEvent{}, "", false
	}
	name := strings.TrimSpace(text)
	if name == "" || utf16Len(name) > routinesMarkersRoutineNameLimit {
		return RoutinesMarkersRoutineEvent{}, "", false
	}
	return event, name, true
}

// --- routine-run-event-markers ----------------------------------------------

var routinesMarkersRunStatuses = []string{
	"running", "needs-attention", "succeeded", "failed", "interrupted", "cancelled",
}

// RoutinesMarkersRoutineRunEvent is the parsed routine-run marker
// (contracts RoutineRunConversationEvent without the message text).
type RoutinesMarkersRoutineRunEvent struct {
	Status    string
	RoutineID string
	RunID     string
}

func routinesMarkersIsRunStatus(status string) bool {
	for _, allowed := range routinesMarkersRunStatuses {
		if status == allowed {
			return true
		}
	}
	return false
}

// BuildRoutinesMarkersRoutineRunEventItemType mirrors
// routineRunConversationEventItemType ("queued" never stamps).
func BuildRoutinesMarkersRoutineRunEventItemType(status, routineID, runID string) (string, bool) {
	if !routinesMarkersIsRunStatus(status) || !routinesMarkersIsIdentifier(routineID) || !routinesMarkersIsIdentifier(runID) {
		return "", false
	}
	itemType := RoutinesMarkersRoutineRunEventPrefix + status + ":" + routineID + ":" + runID
	if utf16Len(itemType) > routinesMarkersIdentifierLimit {
		return "", false
	}
	return itemType, true
}

// ParseRoutinesMarkersRoutineRunEventItemType mirrors
// parseRoutineRunConversationEventItemType: exactly three segments
// after the prefix, no extras.
func ParseRoutinesMarkersRoutineRunEventItemType(itemType string) (RoutinesMarkersRoutineRunEvent, bool) {
	if !strings.HasPrefix(itemType, RoutinesMarkersRoutineRunEventPrefix) {
		return RoutinesMarkersRoutineRunEvent{}, false
	}
	parts := strings.Split(itemType[len(RoutinesMarkersRoutineRunEventPrefix):], ":")
	if len(parts) != 3 {
		return RoutinesMarkersRoutineRunEvent{}, false
	}
	if !routinesMarkersIsRunStatus(parts[0]) || !routinesMarkersIsIdentifier(parts[1]) || !routinesMarkersIsIdentifier(parts[2]) {
		return RoutinesMarkersRoutineRunEvent{}, false
	}
	return RoutinesMarkersRoutineRunEvent{Status: parts[0], RoutineID: parts[1], RunID: parts[2]}, true
}

// RoutinesMarkersRoutineRunEventFromText applies the same
// trimmed-name rule as the routine-event projection.
func RoutinesMarkersRoutineRunEventFromText(itemType, text string) (RoutinesMarkersRoutineRunEvent, string, bool) {
	event, ok := ParseRoutinesMarkersRoutineRunEventItemType(itemType)
	if !ok {
		return RoutinesMarkersRoutineRunEvent{}, "", false
	}
	name := strings.TrimSpace(text)
	if name == "" || utf16Len(name) > routinesMarkersRoutineNameLimit {
		return RoutinesMarkersRoutineRunEvent{}, "", false
	}
	return event, name, true
}

// --- hosted-site-event-markers ----------------------------------------------

// RoutinesMarkersHostedSiteDetails is the JSON details text of a
// hosted-site marker (HostedSiteConversationEventDetails).
type RoutinesMarkersHostedSiteDetails struct {
	SiteID   *string `json:"siteId"`
	Title    string  `json:"title"`
	Hostname *string `json:"hostname"`
	URL      *string `json:"url"`
}

// RoutinesMarkersHostedSiteEvent is one parsed hosted-site marker:
// the itemType triple plus its validated details.
type RoutinesMarkersHostedSiteEvent struct {
	Action      string
	Status      string
	OperationID string
	Details     RoutinesMarkersHostedSiteDetails
}

func routinesMarkersIsHostedAction(action string) bool {
	switch action {
	case "publish", "replace", "delete":
		return true
	default:
		return false
	}
}

func routinesMarkersIsHostedStatus(status string) bool {
	switch status {
	case "running", "succeeded", "failed", "interrupted", "cancelled":
		return true
	default:
		return false
	}
}

// BuildRoutinesMarkersHostedSiteItemType mirrors
// hostedSiteConversationEventItemType.
func BuildRoutinesMarkersHostedSiteItemType(action, status, operationID string) (string, bool) {
	if !routinesMarkersIsHostedAction(action) || !routinesMarkersIsHostedStatus(status) || !routinesMarkersIsIdentifier(operationID) {
		return "", false
	}
	itemType := RoutinesMarkersHostedSiteEventPrefix + action + ":" + status + ":" + operationID
	if utf16Len(itemType) > routinesMarkersIdentifierLimit {
		return "", false
	}
	return itemType, true
}

// ParseRoutinesMarkersHostedSiteItemType mirrors
// parseHostedSiteConversationEventItemType.
func ParseRoutinesMarkersHostedSiteItemType(itemType string) (action, status, operationID string, ok bool) {
	if !strings.HasPrefix(itemType, RoutinesMarkersHostedSiteEventPrefix) {
		return "", "", "", false
	}
	parts := strings.Split(itemType[len(RoutinesMarkersHostedSiteEventPrefix):], ":")
	if len(parts) != 3 {
		return "", "", "", false
	}
	if !routinesMarkersIsHostedAction(parts[0]) || !routinesMarkersIsHostedStatus(parts[1]) || !routinesMarkersIsIdentifier(parts[2]) {
		return "", "", "", false
	}
	return parts[0], parts[1], parts[2], true
}

// RoutinesMarkersHostedSiteDetailsValid mirrors
// isHostedSiteConversationEventDetails: an identifier-or-null site
// id, a non-blank title of at most 120 UTF-16 units, a
// *.openbot.site hostname-or-null, a matching URL-or-null, and no
// URL without a hostname.
func RoutinesMarkersHostedSiteDetailsValid(details RoutinesMarkersHostedSiteDetails) bool {
	if details.SiteID != nil && !routinesMarkersIsIdentifier(*details.SiteID) {
		return false
	}
	if utf16Len(details.Title) > routinesMarkersHostedTitleLimit || strings.TrimSpace(details.Title) == "" {
		return false
	}
	if details.Hostname != nil && !routinesMarkersIsHostedHostname(*details.Hostname) {
		return false
	}
	if details.URL != nil {
		if details.Hostname == nil || !routinesMarkersIsHostedURL(*details.URL, *details.Hostname) {
			return false
		}
	}
	return true
}

// RoutinesMarkersHostedSiteEventText mirrors
// hostedSiteConversationEventText: the details as JSON, or
// ok=false when the details are invalid.
func RoutinesMarkersHostedSiteEventText(details RoutinesMarkersHostedSiteDetails) (string, bool) {
	if !RoutinesMarkersHostedSiteDetailsValid(details) {
		return "", false
	}
	encoded, err := json.Marshal(details)
	if err != nil {
		return "", false
	}
	return string(encoded), true
}

// RoutinesMarkersHostedSiteEventFromText mirrors
// hostedSiteConversationEvent(message): parse the itemType, decode
// the JSON details text, validate both, and require the details to
// match the event (a non-succeeded publish carries no site yet;
// every other event names its site).
func RoutinesMarkersHostedSiteEventFromText(itemType, text string) (RoutinesMarkersHostedSiteEvent, bool) {
	action, status, operationID, ok := ParseRoutinesMarkersHostedSiteItemType(itemType)
	if !ok {
		return RoutinesMarkersHostedSiteEvent{}, false
	}
	var details RoutinesMarkersHostedSiteDetails
	if err := json.Unmarshal([]byte(text), &details); err != nil {
		return RoutinesMarkersHostedSiteEvent{}, false
	}
	if !RoutinesMarkersHostedSiteDetailsValid(details) {
		return RoutinesMarkersHostedSiteEvent{}, false
	}
	if action == "publish" && status != "succeeded" {
		if details.SiteID != nil || details.Hostname != nil || details.URL != nil {
			return RoutinesMarkersHostedSiteEvent{}, false
		}
	} else if details.SiteID == nil {
		return RoutinesMarkersHostedSiteEvent{}, false
	}
	return RoutinesMarkersHostedSiteEvent{
		Action: action, Status: status, OperationID: operationID, Details: details,
	}, true
}

func routinesMarkersIsHostedHostname(value string) bool {
	if value == "" || utf16Len(value) > routinesMarkersHostedHostnameLimit || value != strings.ToLower(value) {
		return false
	}
	if !strings.HasSuffix(value, ".openbot.site") {
		return false
	}
	parsed, err := url.Parse("https://" + value)
	if err != nil {
		return false
	}
	return parsed.Hostname() == value && parsed.Port() == "" &&
		(parsed.Path == "" || parsed.Path == "/") &&
		parsed.RawQuery == "" && parsed.Fragment == "" && parsed.User == nil
}

func routinesMarkersIsHostedURL(value, hostname string) bool {
	if utf16Len(value) > routinesMarkersHostedURLLimit || !routinesMarkersIsHostedHostname(hostname) {
		return false
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.User != nil {
		return false
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return false
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	switch parsed.Scheme {
	case "https":
		return parsed.Hostname() == hostname && parsed.Port() == ""
	case "http":
		label := strings.TrimSuffix(hostname, ".openbot.site")
		port := parsed.Port()
		if port == "" {
			return false
		}
		number, ok := routinesMarkersParsePort(port)
		if !ok || number < 1024 || number > 65535 {
			return false
		}
		return parsed.Hostname() == label+".openbot.localhost"
	default:
		return false
	}
}

func routinesMarkersParsePort(port string) (int, bool) {
	number := 0
	for _, r := range port {
		if r < '0' || r > '9' {
			return 0, false
		}
		number = number*10 + int(r-'0')
		if number > 65535 {
			return 0, false
		}
	}
	return number, port != ""
}

func routinesMarkersIsIdentifier(value string) bool {
	// contracts isIdentifier: non-empty, at most
	// INPUT_LIMITS.identifier UTF-16 units (no charset restriction).
	return value != "" && utf16Len(value) <= routinesMarkersIdentifierLimit
}

// --- near-payment-v1 (pure projection) --------------------------------------

// RoutinesMarkersNearPayment is ConversationNearPayment
// (ipc-near-wallet.ts): one payment fact stamped on a conversation
// message by the (absent) near-wallet producer.
type RoutinesMarkersNearPayment struct {
	Domain          string  `json:"domain"`
	Amount          string  `json:"amount"`
	Symbol          string  `json:"symbol"`
	Reason          string  `json:"reason"`
	State           string  `json:"state"`
	Automatic       bool    `json:"automatic"`
	TransactionHash *string `json:"transactionHash"`
	Detail          *string `json:"detail"`
}

var (
	routinesMarkersNearDomainPattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,63}$`)
	routinesMarkersNearTxHashPattern = regexp.MustCompile(`^[1-9A-HJ-NP-Za-km-z]{32,64}$`)
)

func routinesMarkersNearDomainValid(domain string) bool {
	// isNearRuleDomain also bounds the hostname to 253 first; the
	// Bun lookahead's 1..253 is the same bound (the RE2 pattern
	// above drops the lookahead).
	return utf16Len(domain) <= routinesMarkersHostedHostnameLimit &&
		routinesMarkersNearDomainPattern.MatchString(domain)
}

func routinesMarkersNearPaymentFieldsValid(payment RoutinesMarkersNearPayment) bool {
	switch payment.State {
	case "sending", "paid", "rejected", "failed", "uncertain":
	default:
		return false
	}
	if !routinesMarkersNearDomainValid(payment.Domain) {
		return false
	}
	if utf16Len(payment.Amount) > routinesMarkersNearAmountLimit ||
		utf16Len(payment.Symbol) > routinesMarkersNearSymbolLimit ||
		utf16Len(payment.Reason) > routinesMarkersNearReasonLimit {
		return false
	}
	if payment.TransactionHash != nil && !routinesMarkersNearTxHashPattern.MatchString(*payment.TransactionHash) {
		return false
	}
	if payment.Detail != nil && utf16Len(*payment.Detail) > routinesMarkersNearDetailLimit {
		return false
	}
	return true
}

// RoutinesMarkersIsNearPayment mirrors isConversationNearPayment
// over a JSON-shaped value (map[string]any) or a typed
// RoutinesMarkersNearPayment. Required keys must be present with
// the right types; transactionHash/detail must be present and
// null-or-string, exactly like the Bun validator.
func RoutinesMarkersIsNearPayment(value any) bool {
	_, ok := routinesMarkersNearPaymentFromValue(value)
	return ok
}

func routinesMarkersNearPaymentFromValue(value any) (RoutinesMarkersNearPayment, bool) {
	switch payment := value.(type) {
	case RoutinesMarkersNearPayment:
		if routinesMarkersNearPaymentFieldsValid(payment) {
			return payment, true
		}
		return RoutinesMarkersNearPayment{}, false
	case map[string]any:
		domain, okDomain := payment["domain"].(string)
		amount, okAmount := payment["amount"].(string)
		symbol, okSymbol := payment["symbol"].(string)
		reason, okReason := payment["reason"].(string)
		state, okState := payment["state"].(string)
		automatic, okAutomatic := payment["automatic"].(bool)
		if !okDomain || !okAmount || !okSymbol || !okReason || !okState || !okAutomatic {
			return RoutinesMarkersNearPayment{}, false
		}
		txRaw, hasTx := payment["transactionHash"]
		detailRaw, hasDetail := payment["detail"]
		if !hasTx || !hasDetail {
			return RoutinesMarkersNearPayment{}, false
		}
		parsed := RoutinesMarkersNearPayment{
			Domain: domain, Amount: amount, Symbol: symbol, Reason: reason,
			State: state, Automatic: automatic,
		}
		switch tx := txRaw.(type) {
		case nil:
		case string:
			parsed.TransactionHash = &tx
		default:
			return RoutinesMarkersNearPayment{}, false
		}
		switch detail := detailRaw.(type) {
		case nil:
		case string:
			parsed.Detail = &detail
		default:
			return RoutinesMarkersNearPayment{}, false
		}
		if routinesMarkersNearPaymentFieldsValid(parsed) {
			return parsed, true
		}
		return RoutinesMarkersNearPayment{}, false
	default:
		return RoutinesMarkersNearPayment{}, false
	}
}

func (p RoutinesMarkersNearPayment) wireMap() map[string]any {
	var txHash, detail any
	if p.TransactionHash != nil {
		txHash = *p.TransactionHash
	}
	if p.Detail != nil {
		detail = *p.Detail
	}
	return map[string]any{
		"domain": p.Domain, "amount": p.Amount, "symbol": p.Symbol,
		"reason": p.Reason, "state": p.State, "automatic": p.Automatic,
		"transactionHash": txHash, "detail": detail,
	}
}

// RoutinesMarkersWithNearPayments mirrors withNearPayments over
// JSON-shaped values: collect every valid payment by message id
// from source (depth-capped at 12 like the contract), then stamp a
// fresh copy onto each target node carrying that id and a text.
// Target maps are mutated in place; with no payments collected the
// target is returned untouched. The depth walk and the
// collect-then-apply order match near-payment-v1.ts exactly
// (later duplicates win, children are walked after a stamp).
func RoutinesMarkersWithNearPayments(target, source any) any {
	payments := routinesMarkersCollectNearPayments(source)
	if len(payments) == 0 {
		return target
	}
	routinesMarkersApplyNearPayments(target, payments, 0)
	return target
}

func routinesMarkersCollectNearPayments(source any) map[string]RoutinesMarkersNearPayment {
	payments := make(map[string]RoutinesMarkersNearPayment)
	routinesMarkersCollectWalk(source, payments, 0)
	return payments
}

func routinesMarkersCollectWalk(value any, into map[string]RoutinesMarkersNearPayment, depth int) {
	if depth > routinesMarkersNearPaymentMaxDepth {
		return
	}
	switch node := value.(type) {
	case []any:
		for _, item := range node {
			routinesMarkersCollectWalk(item, into, depth+1)
		}
	case map[string]any:
		if id, ok := node["id"].(string); ok {
			if payment, valid := routinesMarkersNearPaymentFromValue(node["nearPayment"]); valid {
				into[id] = payment
			}
		}
		for _, child := range node {
			routinesMarkersCollectWalk(child, into, depth+1)
		}
	}
}

func routinesMarkersApplyNearPayments(value any, payments map[string]RoutinesMarkersNearPayment, depth int) {
	if depth > routinesMarkersNearPaymentMaxDepth {
		return
	}
	switch node := value.(type) {
	case []any:
		for _, item := range node {
			routinesMarkersApplyNearPayments(item, payments, depth+1)
		}
	case map[string]any:
		id, idOK := node["id"].(string)
		_, textOK := node["text"].(string)
		if idOK && textOK {
			if payment, found := payments[id]; found {
				node["nearPayment"] = payment.wireMap()
			}
		}
		for _, child := range node {
			routinesMarkersApplyNearPayments(child, payments, depth+1)
		}
	}
}

// --- provider-profile markers (decision mirror, not wired) ------------------

// RoutinesMarkersEventProtocol mirrors eventProtocol
// (team-api-server.ts:4140-4144): the client-chosen event codec
// version from the claimed provider markers. It is a pure mirror
// for the wiring batch — this host does not select codecs from it
// yet, which is exactly why none of the five profile markers is
// announced (see the file header).
func RoutinesMarkersEventProtocol(claimed []string) int {
	has := func(marker string) bool {
		for _, capability := range claimed {
			if capability == marker {
				return true
			}
		}
		return false
	}
	switch {
	case has(OpenProvidersV1Capability):
		return 8
	case has(LocalProvidersV3Capability):
		return 7
	case has(LocalProvidersV2Capability):
		return 6
	case has(LocalProvidersCapability):
		return 5
	case has(OpenCodeCapability):
		return 4
	default:
		return 1
	}
}
