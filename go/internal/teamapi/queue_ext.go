// Queue extensions (lane queue2): the pin snapshot route
// GET /v1/agents/{id}/queue with the queue-window-v1 trim, the
// pin sidebar-layout routes over the extras layout store, and the
// agent-creation decoder/seam the welcome delivery hangs off.
//
// Pin evidence (fork Deivisan/openbot @ 5221b9a222):
//
//   - queue-window-v1 (literal, current.ts:372) gates queueResponse
//     (src/main/team-api/route-agent-queue.ts:49-55): protocol >= 7
//     and the peer claimed the capability, the snapshot is trimmed by
//     queueWindow (:165-193) — active deliveries (queued/starting/
//     running) always stay, then newest non-completed, then completed
//     newest-first capped at 100, all inside a byte budget of
//     min(floor(2MiB*0.75), floor(1MiB*0.75)) = 786432 (the WebRTC
//     frame budget vs 75% of SYNC_LIMITS.rowBytes). The same
//     queueResponse wraps the queue/edit answers (the `snapshot()`
//     helper at :63), so the edit handler gets the window wrap too.
//   - The GET snapshot itself (route-agent-queue.ts:79-81 ->
//     agents.listQueue -> MailboxSync.queueSnapshot,
//     backend/agent/mailbox-sync.ts:243-251) carries the hold (withHold)
//     and the welcome flag (mailbox-store.ts:984-999). Both are
//     peer-gated projections that already exist here
//     (ApplyQueueHoldForPeer in queue_hold.go, ApplyQueueWelcomeForPeer
//     in welcome_naming.go); this file composes them on the route.
//   - sidebar-layout (literal, current.ts:667): GET /v1/sidebar-layout
//     answers sidebarLayout.getSnapshot() and POST
//     /v1/sidebar-layout/actions mutates it (route-agents.ts:210-219).
//     This host already serves the SAME layout store at the
//     sidebar-folders paths (extras, cap sidebar-folders-v1 — the
//     precedent baseline_caps_ext.go recorded while deferring the
//     literal), so the pin routes delegate to the extras dispatch on
//     those paths instead of growing a second store.
//   - Agent creation (POST /v1/agents, route-agents.ts:256-264) is the
//     caller queue-hold/welcome lacked: agentCreate decodes the input
//     (request-helpers.ts:504-531), the welcome flag rides the claimed
//     agent-welcome-v1 capability, and createAgent enqueues the initial
//     message (agent-service.ts:4070-4077). No Go writer owns the
//     agent record yet (Bun persists via database.replaceAgents,
//     agent-store.ts:1638-1663 — there is no equivalent writer here),
//     so this file ships the decoder + the creator seam ONLY: creating
//     agents stays deferred to the lane that owns the record writer,
//     and agent-welcome-v1 / queue-welcome-v1 /
//     agent-create-operation-v1 stay unannounced until that caller
//     lands (WithAgentWelcome flips the first two; see
//     QueueExtDeps.WelcomeDriver).
//   - member-leave-v1 (POST /v1/team/leave, route-team.ts:71-74)
//     removes the requesting member from the team store. This host has
//     no writable member store (identity is read from the account
//     client), so the capability stays unannounced: the manifest entry
//     is ensured with its pin route and nothing more.
//
// Announcement policy (repo invariant: route + real producer + test):
// queue-window-v1 announces when a QueueExtSource is wired (the
// runtime snapshot is the producer); sidebar-layout announces when
// the extras service is wired (its layout store is the producer).
// queue-hold-v1 / queue-hold-sign-in-v1 do NOT announce here: the
// setters and state now exist (queue.SetSignInHold next to the
// pre-existing SetRestart) and the delivery gate always applied, but
// no production lifecycle calls a setter yet — announcing would
// advertise a hold that can never appear (the queue_hold.go header
// decision). The coordinator flips them when a provider-restart /
// sign-in lifecycle lands (see docs/lanes/queue2.md).
package teamapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
)

// Route patterns and byte budget for the queue extensions.
const (
	// QueueExtAgentQueueRoute is GET /v1/agents/{id}/queue (the pin
	// snapshot route of route-agent-queue.ts:79).
	QueueExtAgentQueueRoute = "/v1/agents/{id}/queue"
	// QueueExtSidebarLayoutRoute is the pin GET /v1/sidebar-layout.
	QueueExtSidebarLayoutRoute = "/v1/sidebar-layout"
	// QueueExtSidebarLayoutActionsRoute is the pin POST
	// /v1/sidebar-layout/actions.
	QueueExtSidebarLayoutActionsRoute = "/v1/sidebar-layout/actions"

	queueExtEditPattern = "/v1/agents/{id}/queue/edit"
	// queueExtExtrasLayoutPath / queueExtExtrasLayoutActionsPath are
	// the extras paths the pin sidebar routes delegate to.
	queueExtExtrasLayoutPath        = "/v1/sidebar-folders"
	queueExtExtrasLayoutActionsPath = "/v1/sidebar-folders/actions"
	queueExtWindowCompletedLimit    = 100
	// queueExtWindowBytes is min(floor(2MiB*0.75), floor(1MiB*0.75))
	// (route-agent-queue.ts:160-162).
	queueExtWindowBytes = 786_432
)

// QueueExtSource is the queue snapshot producer the GET route reads:
// the queue runtime's ext snapshot (hold projected under both known
// reasons, gated on a queued delivery). *queue.Runtime implements it.
type QueueExtSource interface {
	SnapshotWithExtHold(ctx context.Context, agentID string) queue.Snapshot
}

// QueueExtDeps is everything WithQueueExt attaches. Every field is
// optional: a nil Queue skips the snapshot route and the window wrap,
// a nil Extras skips the sidebar-layout pin routes, a nil Welcome
// never sets the welcome flag, and a nil WelcomeDriver leaves
// agent-welcome-v1 / queue-welcome-v1 unannounced.
type QueueExtDeps struct {
	Queue         QueueExtSource
	Welcome       WelcomeNamingSource
	WelcomeDriver AgentWelcomeDriver
	Extras        *extras.Service
}

// queueExtService serves the ext routes over the wired producers.
type queueExtService struct {
	queue   QueueExtSource
	welcome WelcomeNamingSource
}

// WithQueueExt attaches the queue snapshot route (announcing
// queue-window-v1), wraps the queue/edit answers with the same
// window, attaches the pin sidebar-layout routes over the extras
// layout store (announcing sidebar-layout), and ensures the
// queue-hold / member-leave manifest entries WITHOUT announcing
// them (no producer yet — see the file header). When
// deps.WelcomeDriver is non-nil it also flips agent-welcome-v1 and
// queue-welcome-v1 via WithAgentWelcome: pass a driver only together
// with the agent-creation caller that delivers welcomes (the turns
// driver implements the seam; the caller does not exist yet, so the
// coordinator passes nil until the creation lane lands). Call it
// once at startup AFTER WithTurnDriver (the edit wrap needs the
// installed handler) and after WithQueueHoldGate / WithWelcomeNaming
// (so the window wraps outside their gates). It returns the
// capability names it announced, for the daemon to log.
func (r *Router) WithQueueExt(deps QueueExtDeps) []string {
	announced := []string{}
	if deps.WelcomeDriver != nil {
		announced = append(announced, r.WithAgentWelcome(deps.WelcomeDriver)...)
	}
	svc := &queueExtService{queue: deps.Queue, welcome: deps.Welcome}
	newRoutes := []Route{}
	if deps.Queue != nil {
		newRoutes = append(newRoutes, Route{
			Method:     "GET",
			Pattern:    QueueExtAgentQueueRoute,
			Capability: QueueWindowCapability,
			Handler:    svc.queueSnapshot,
		})
	}
	sidebarRefs := []RouteRef{
		{Method: "GET", Path: QueueExtSidebarLayoutRoute},
		{Method: "POST", Path: QueueExtSidebarLayoutActionsRoute},
	}
	if deps.Extras != nil {
		newRoutes = append(newRoutes,
			Route{Method: "GET", Pattern: QueueExtSidebarLayoutRoute, Capability: SidebarLayoutCapability,
				Handler: queueExtSidebarHandler(deps.Extras, "GET", queueExtExtrasLayoutPath)},
			Route{Method: "POST", Pattern: QueueExtSidebarLayoutActionsRoute, Capability: SidebarLayoutCapability,
				Handler: queueExtSidebarHandler(deps.Extras, "POST", queueExtExtrasLayoutActionsPath)},
		)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	// Replace-or-append so a second attach never duplicates a route
	// (the baseline unread-route precedent).
	for _, route := range newRoutes {
		found := false
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				r.routes[i].Handler = route.Handler
				r.routes[i].Capability = route.Capability
				found = true
			}
		}
		if !found {
			r.routes = append(r.routes, route)
		}
	}
	if deps.Queue != nil {
		// The window wraps the queue/edit answers too (Bun
		// queueResponse over the `snapshot()` helper). The wrap is
		// idempotent: trimming an already trimmed snapshot keeps it.
		for i := range r.routes {
			if r.routes[i].Pattern == queueExtEditPattern && r.routes[i].Handler != nil {
				inner := r.routes[i].Handler
				r.routes[i].Handler = wrapWelcomeNamingHandler(inner, func(body any, req Request) any {
					return queueWindowForPeer(body, req.Peer)
				})
			}
		}
	}
	r.ensureCapabilityDefLocked(QueueWindowCapability, []RouteRef{{Method: "GET", Path: QueueExtAgentQueueRoute}})
	r.ensureCapabilityDefLocked(SidebarLayoutCapability, sidebarRefs)
	// Ensured, never announced here: no producer in this host yet
	// (file header). ensureCapabilityDefLocked only merges refs, so
	// the baseline lane's entries keep their state.
	r.ensureCapabilityDefLocked(QueueHoldCapability, nil)
	r.ensureCapabilityDefLocked(QueueHoldSignInCapability, nil)
	r.ensureCapabilityDefLocked(AgentWelcomeCapability, nil)
	r.ensureCapabilityDefLocked(QueueWelcomeCapability, nil)
	r.ensureCapabilityDefLocked(MemberLeaveCapability, []RouteRef{{Method: "POST", Path: "/v1/team/leave"}})
	if deps.Queue != nil {
		r.setAnnouncedLocked(QueueWindowCapability)
		announced = append(announced, QueueWindowCapability)
	}
	if deps.Extras != nil {
		r.setAnnouncedLocked(SidebarLayoutCapability)
		announced = append(announced, SidebarLayoutCapability)
	}
	return announced
}

// queueSnapshot serves GET /v1/agents/{id}/queue: the runtime snapshot
// with the welcome flag and the hold projected per peer, then the
// queue-window trim for a claiming peer. An unknown agent answers the
// empty snapshot (Bun listQueue parity — the route does no existence
// check; hidden agents never reach the handler, the dispatcher 404s
// them). No capability gate on the route itself (Bun parity): the
// window simply does not trim for a peer that did not claim it.
func (s *queueExtService) queueSnapshot(ctx context.Context, req Request) (Result, error) {
	agentID := req.Params["id"]
	if !validIdentifier(agentID) {
		return Result{}, errInvalid("invalid agentId")
	}
	body := any(s.queue.SnapshotWithExtHold(ctx, agentID))
	welcomePending := s.welcome != nil && s.welcome.IsWelcomePending(agentID)
	body = ApplyQueueWelcomeForPeer(body, welcomePending, req.Peer)
	body = ApplyQueueHoldForPeer(body, req.Peer)
	body = queueWindowForPeer(body, req.Peer)
	return Result{Status: http.StatusOK, Body: body}, nil
}

// queueExtSidebarHandler delegates one pin sidebar-layout route to
// the extras dispatch on the sidebar-folders path (the same layout
// store, the same hidden-agent filtering and 404s).
func queueExtSidebarHandler(svc *extras.Service, method, extrasPath string) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		res := svc.DispatchMember(ctx, method, extrasPath, req.Peer.MemberID, req.Body)
		return Result{Status: res.Status, Body: res.Body}, nil
	}
}

// --- queue-window-v1 trim -------------------------------------------------

// queueWindowActiveStatus mirrors ACTIVE_STATUSES in
// route-agent-queue.ts:163.
func queueWindowActiveStatus(status string) bool {
	switch status {
	case "queued", "starting", "running":
		return true
	}
	return false
}

// queueWindowForPeer applies the Bun queueWindow trim when the peer
// may see it (protocol >= 7 and the queue-window-v1 claim; a nil
// capability list — local socket, tests — counts as claimed, the
// queueHoldPeerHas rule). Any other shape passes through untouched.
func queueWindowForPeer(body any, peer PeerContext) any {
	if peer.Protocol < 7 || !queueHoldPeerHas(peer, QueueWindowCapability) {
		return body
	}
	decoded, ok := decodeJSONObject(body)
	if !ok {
		return body
	}
	deliveries, ok := decoded["deliveries"].([]any)
	if !ok || len(deliveries) == 0 {
		return body
	}
	statusOf := func(delivery any) string {
		if m, ok := delivery.(map[string]any); ok {
			status, _ := m["status"].(string)
			return status
		}
		return ""
	}
	createdOf := func(delivery any) string {
		if m, ok := delivery.(map[string]any); ok {
			created, _ := m["createdAt"].(string)
			return created
		}
		return ""
	}
	// Newest-first non-active deliveries (createdAt desc, then the
	// snapshot index desc — route-agent-queue.ts:166-170).
	type ranked struct {
		index   int
		created string
	}
	rankedList := []ranked{}
	for i, delivery := range deliveries {
		if !queueWindowActiveStatus(statusOf(delivery)) {
			rankedList = append(rankedList, ranked{index: i, created: createdOf(delivery)})
		}
	}
	if len(rankedList) == 0 {
		return body
	}
	sort.SliceStable(rankedList, func(a, b int) bool {
		if rankedList[a].created != rankedList[b].created {
			return rankedList[a].created > rankedList[b].created
		}
		return rankedList[a].index > rankedList[b].index
	})
	// Byte budget: the active-only snapshot is the base (the Bun
	// spreads the snapshot with the active deliveries), each kept
	// delivery adds its JSON length + 1.
	active := []any{}
	for _, delivery := range deliveries {
		if queueWindowActiveStatus(statusOf(delivery)) {
			active = append(active, delivery)
		}
	}
	base := make(map[string]any, len(decoded))
	for key, value := range decoded {
		base[key] = value
	}
	base["deliveries"] = active
	bytes := len(queueExtMarshalJSON(base))
	kept := map[int]bool{}
	keep := func(indexes []int) {
		for _, index := range indexes {
			next := bytes + len(queueExtMarshalJSON(deliveries[index])) + 1
			if next > queueExtWindowBytes {
				return
			}
			bytes = next
			kept[index] = true
		}
	}
	nonCompleted := []int{}
	completed := []int{}
	for _, entry := range rankedList {
		if statusOf(deliveries[entry.index]) == "completed" {
			completed = append(completed, entry.index)
		} else {
			nonCompleted = append(nonCompleted, entry.index)
		}
	}
	keep(nonCompleted)
	if len(completed) > queueExtWindowCompletedLimit {
		completed = completed[:queueExtWindowCompletedLimit]
	}
	keep(completed)
	filtered := make([]any, 0, len(deliveries))
	for i, delivery := range deliveries {
		if queueWindowActiveStatus(statusOf(delivery)) || kept[i] {
			filtered = append(filtered, delivery)
		}
	}
	decoded["deliveries"] = filtered
	return decoded
}

// queueExtMarshalJSON renders JSON the way the Bun byte accounting
// does (JSON.stringify): no HTML escaping, so the length matches
// Buffer.byteLength(JSON.stringify(value)) for these shapes.
func queueExtMarshalJSON(value any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// --- agent creation decode + seam (deferred route) ------------------------

// Bounds from INPUT_LIMITS (input-limits.ts:15,19,55), in UTF-16
// units like every wire limit.
const (
	queueExtAgentNameLimit        = 80
	queueExtAgentDescriptionLimit = 2_000
	queueExtAgentInitialMax       = 100_000
)

// queueExtAgentProviders is AGENT_PROVIDERS (agent-providers.ts:7-26).
var queueExtAgentProviders = map[string]bool{
	"codex": true, "claude": true, "grok": true, "opencode": true,
	"antigravity": true, "cursor": true, "cline": true, "pi": true,
	"muse": true, "inception": true, "deepseek": true, "openrouter": true,
	"hermes": true, "acp": true, "kimi": true, "devin": true,
	"copilot": true, "mistral": true,
}

// queueExtReasoningEfforts is AGENT_REASONING_EFFORTS
// (ipc-agent-identity.ts:15).
var queueExtReasoningEfforts = map[string]bool{
	"none": true, "minimal": true, "low": true, "medium": true,
	"high": true, "xhigh": true, "max": true, "ultra": true,
}

// queueExtAvatarHues is AVATAR_HUES (ipc-agent-identity.ts:26).
var queueExtAvatarHues = map[int64]bool{
	0: true, 30: true, 55: true, 100: true, 150: true,
	185: true, 215: true, 245: true, 280: true, 320: true,
}

var (
	// AVATAR_SEED_PATTERN (ipc-agent-identity.ts:89).
	queueExtAvatarSeedPattern = regexp.MustCompile(`^[a-z0-9:-]{1,128}$`)
	// isAgentModel (ipc-agent-identity.ts:68-72): the length bound is
	// JS .length (UTF-16 units), checked before the pattern.
	queueExtAgentModelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/\[\],=-]*$`)
)

// QueueExtCreateInput is one decoded POST /v1/agents body (the
// agentCreate decode of request-helpers.ts:504-531). Name and
// InitialMessage are the caller's original strings (Bun returns them
// untrimmed; createAgent trims the initial message). AvatarHue is
// nil for an explicit null. OperationID is "" when absent.
type QueueExtCreateInput struct {
	Name            string
	Description     string
	AvatarSeed      string
	AvatarHue       *int64
	InitialMessage  string
	Provider        string
	Model           string
	ReasoningEffort string
	OperationID     string
}

// QueueExtAgentCreator is the creation producer seam: it owns the
// agent record write (Bun database.replaceAgents + workspace +
// thread), then delivers the initial message — as the hidden welcome
// when welcome is true (the peer claimed agent-welcome-v1), else as a
// normal first message — and answers the created agent summary in
// wire shape. No implementation exists yet: the record writer is the
// deferred half (see the file header), so no route is registered
// here and the welcome capabilities stay unannounced.
type QueueExtAgentCreator interface {
	CreateAgentExt(ctx context.Context, input QueueExtCreateInput, welcome bool) (json.RawMessage, error)
}

// DecodeQueueExtCreate mirrors agentCreate (request-helpers.ts:504)
// field by field, plus the codec-layer operationId decode
// (decodeAgentCreateOperation, via DecodeAgentExtCreateOperation: a
// present operationId must be a UUID v4). Unknown keys are ignored,
// like the Bun destructuring. Error messages keep the Bun texts.
func DecodeQueueExtCreate(body json.RawMessage) (QueueExtCreateInput, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return QueueExtCreateInput{}, errInvalid("request body must be a JSON object")
	}
	var input QueueExtCreateInput
	// avatarSeed: required, isAvatarSeed.
	if err := json.Unmarshal(raw["avatarSeed"], &input.AvatarSeed); err != nil || !queueExtAvatarSeedPattern.MatchString(input.AvatarSeed) {
		return QueueExtCreateInput{}, errInvalid("avatarSeed is invalid.")
	}
	// avatarHue: must be present; null, or one of AVATAR_HUES (the Bun
	// check `avatarHue !== null && !isAvatarHue(avatarHue)` also
	// rejects an absent key, since undefined is not null).
	hueRaw, present := raw["avatarHue"]
	if !present {
		return QueueExtCreateInput{}, errInvalid("avatarHue is invalid.")
	}
	if string(hueRaw) != "null" {
		var hue int64
		if err := json.Unmarshal(hueRaw, &hue); err != nil || !queueExtAvatarHues[hue] {
			return QueueExtCreateInput{}, errInvalid("avatarHue is invalid.")
		}
		input.AvatarHue = &hue
	}
	// description: required string within the limit (empty allowed).
	if err := json.Unmarshal(raw["description"], &input.Description); err != nil {
		return QueueExtCreateInput{}, errInvalid("description is invalid.")
	}
	if utf16Len(input.Description) > queueExtAgentDescriptionLimit {
		return QueueExtCreateInput{}, errInvalid("description is invalid.")
	}
	// provider / model / reasoningEffort: validated when present —
	// an explicit null fails too (Bun: `!== undefined` then the
	// is* check rejects null; unmarshalling null into a string is a
	// no-op, so the empty value fails the membership check below).
	if encoded, ok := raw["provider"]; ok {
		if err := json.Unmarshal(encoded, &input.Provider); err != nil || !queueExtAgentProviders[input.Provider] {
			return QueueExtCreateInput{}, errInvalid("provider is invalid.")
		}
	}
	if encoded, ok := raw["model"]; ok {
		var model string
		if err := json.Unmarshal(encoded, &model); err != nil || model == "" || utf16Len(model) > 160 || !queueExtAgentModelPattern.MatchString(model) {
			return QueueExtCreateInput{}, errInvalid("model is invalid.")
		}
		input.Model = model
	}
	if encoded, ok := raw["reasoningEffort"]; ok {
		if err := json.Unmarshal(encoded, &input.ReasoningEffort); err != nil || !queueExtReasoningEfforts[input.ReasoningEffort] {
			return QueueExtCreateInput{}, errInvalid("reasoningEffort is invalid.")
		}
	}
	name, err := queueExtRequiredCreateText(raw, "name", queueExtAgentNameLimit)
	if err != nil {
		return QueueExtCreateInput{}, err
	}
	input.Name = name
	initial, err := queueExtRequiredCreateText(raw, "initialMessage", queueExtAgentInitialMax)
	if err != nil {
		return QueueExtCreateInput{}, err
	}
	input.InitialMessage = initial
	operationID, _, err := DecodeAgentExtCreateOperation(body)
	if err != nil {
		return QueueExtCreateInput{}, err
	}
	input.OperationID = operationID
	return input, nil
}

// queueExtRequiredCreateText mirrors requiredCreateText: a string,
// non-empty after trim, at most max UTF-16 units (JS .length); the
// original (untrimmed) string is returned.
func queueExtRequiredCreateText(raw map[string]json.RawMessage, field string, max int) (string, error) {
	var value string
	if err := json.Unmarshal(raw[field], &value); err != nil || strings.TrimSpace(value) == "" || utf16Len(value) > max {
		return "", errInvalid(field + " is invalid.")
	}
	return value, nil
}
