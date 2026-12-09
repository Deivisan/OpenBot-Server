// Baseline capability literals (the Bun-proposed set): the
// uncapabilitied baseline markers the Bun headless host proposes in
// /v1/compatibility and the Go host did not announce
// (docs/bun-proposed-capabilities.md, "baseline/literal/other").
// WithBaselineCapsExt ensures a manifest entry for every literal
// below (the With* pattern: append routes, ensureCapabilityDefLocked,
// setAnnouncedLocked) and announces only the ones with a complete
// producer in this host today. Entry points and tests live here;
// the daemon wiring is a coordinator line.
//
// Pin evidence (fork Deivisan/openbot @ 5221b9a222): the literals
// are registered in packages/contracts/src/team-protocol/current.ts
// (TEAM_CAPABILITY_REGISTRY, lines 659-695 for the literal group and
// the TEAM_*_CAPABILITY consts at 357-372), filtered by
// #servedCapabilities (src/main/team-api-server.ts:3595) against the
// headless options (packages/server-headless/src/main.ts:1088).
// A literal with no switch case falls through to announced; the
// only literal below with a case is remote-desktop-setup
// (team-api-server.ts:3610-3611, gated on remoteScreen checkSetup +
// test, which the headless host never passes).
//
// Announced here (8, each with route/producer + hermetic test):
//
//   - conversation-pagination: the v1 codec's GET conversation-page
//     route (v1.ts:1102 contract, team-api-server.ts:4246 maps the
//     conversation-page event to this capability; the event wraps a
//     GET conversation-page-shaped page, v1.ts:226-228). The Go host
//     serves that route in the core table (tasks.go:
//     GET /v1/agents/{id}/conversation-page, handler non-nil), so
//     the capability announces only when the route is present with
//     a handler at attach time.
//   - conversation-unread: POST /v1/agents/{id}/conversation/unread
//     (TEAM_API_ROUTES.agent.conversationUnread,
//     team-api-routes.ts:112; route-agent-conversation.ts:81-88
//     gates on protocol >= 3 + the capability and answers the read
//     state of markConversationUnread with no fromMessageId, which
//     in ConversationReadStore.markUnreadForThread
//     (conversation-read-store.ts:168-170) saves a null cursor:
//     everything becomes unread). The Go store could only move the
//     cursor forward (MarkRead), so this file adds the producer:
//     SQLStore.BaselineMarkConversationUnread (null-cursor upsert,
//     same member resolution as MarkConversationUnreadFrom) and the
//     route handler. Announced only when the store implements the
//     seam (*SQLStore does).
//   - Attachment acceptance literals (eml-attachments,
//     media-attachments [mp3/mov], zip-attachments,
//     mp4-attachments, svg-attachments, any-file-attachments):
//     these gate which file extensions the host accepts on upload
//     (attachment-handlers.ts:167-178 choose dialog filters and
//     :567-606 assertRemoteAttachmentSupport over the extension
//     sets in contracts attachment-files.ts:3,7,9,11). The Go
//     producer is the files bridge REF: POST /v1/attachments
//     served by internal/remote (rpc.go REF) over files.Store,
//     whose open() validates name/mime/size/hash only — no
//     extension gate (files/files.go open) — so every extension,
//     including eml/mp3/mov/zip/mp4/svg and arbitrary files, is
//     accepted, staged, saved and resolvable into a turn. The
//     upload/download REF lives outside the Router table, so the
//     defs are the zero-route shape (the WithAttachmentBinaryREF
//     precedent in bridge_binary_facts.go); the coordinator calls
//     this only in the batch that keeps that REF wired.
//
// Deferred (manifest entry ensured, NEVER announced — no complete
// producer in this host today; each entry keeps the pin route set
// so the deferral is explicit, mirror of
// deferredUsageCreditsCapabilities):
//
//   - direct-messages: GET /v1/direct/threads, POST
//     /v1/direct/messages, GET /v1/direct/conversations/{memberId}
//     (+/page, POST /read) (team-api-routes.ts:40-46,
//     route-direct.ts). No direct-chat store exists here; the Bun
//     headless host itself passes no chat option, so its routes
//     answer "Direct messages are unavailable." (#requireChat,
//     team-api-server.ts:3106-3108) while the capability still
//     announces by fallthrough. No Go producer, no announcement.
//   - sidebar-layout: GET /v1/sidebar-layout + POST
//     /v1/sidebar-layout/actions (team-api-routes.ts:82-85;
//     team-api-server.ts:4244 maps sidebar-layout-changed events
//     here). The Go host serves the same layout snapshot at the
//     sidebar-folders paths (extras, cap sidebar-folders-v1) and
//     the sidebar-layout.v1 sync collection, but neither the pin
//     HTTP routes nor a sidebar-layout-changed emitter exists, so
//     the baseline capability stays unannounced until the pin
//     routes (or an alias attach) land.
//   - agent-activity: event marker for turn-progress events
//     (team-api-server.ts:4242). The Go turn driver emits
//     turn-started/chunks/turn-completed; no turn-progress
//     producer exists. No routes.
//   - agent-analytics: GET /v1/agents/{id}/analytics, gated on the
//     capability (route-agents.ts:274; producer
//     agents.getAnalytics). No analytics producer or route here.
//   - host-analytics: GET /v1/analytics, gated on the capability
//     (route-agents.ts:140-158; producer agents.getHostAnalytics).
//     Same absence here.
//   - agent-runtime-snapshots: event marker (runtime-snapshot
//     events and runtime-snapshot-request client frames,
//     team-api-server.ts:4243 and the client-event handling;
//     v1.ts:11). The Go host emits no runtime snapshots (the sync
//     bridge explicitly leaves runtime-snapshot-request to other
//     transports). No routes.
//   - agent-duplication: POST /v1/agents/{id}/duplicate
//     (v8.ts duplicateRoute; route-agents.ts duplicateAgent). No
//     duplicate producer or route here.
//   - opencode, local-providers, local-providers-v2,
//     local-providers-v3, open-providers-v1: provider-profile
//     markers that select the client event codec version
//     (eventProtocol: team-api-server.ts:4141-4144 — opencode=4,
//     local-providers=5, local-providers-v2=6, v3=7,
//     open-providers-v1=8; consts v5.ts:12, v7.ts:13, v8.ts:12).
//     This host serves exactly one provider (opencode, owner
//     decision) and implements no provider-aware codec selection
//     on its event stream, so announcing a profile would mislead
//     the client's codec choice. No routes of their own.
//   - agent-create-model: codec flag on POST /v1/agents create
//     (request-helpers.ts:335 decodeRequest agentCreateModel). No
//     POST /v1/agents route exists in this host (agent creation
//     has no producer here), so the model-on-create surface is
//     absent with it.
//   - agent-profile-generation: POST /v1/agents/profile/generate
//     and /save, gated on the capability (route-agents.ts:165;
//     producers generateProfile/saveProfile). No routes here.
//   - model-scoped-usage: gates per-agent usage
//     (GET /v1/agents/{id}/usage; without it the client answers
//     {limits: []} locally, ipc agent-handlers.ts:561). Neither
//     usage route is served by this host yet (the providers-lane
//     follow-up recorded in usage_credits.go), so no producer.
//   - installed-skills: semantic-tags marker
//     (TEAM_SEMANTIC_TAGS_CAPABILITY, current.ts:357;
//     supportsTeamSemanticTags preserves skill tags when encoding
//     conversation payloads) with HTTP face GET
//     /v1/agents/{id}/skills (route-agents.ts, listInstalledForChatTags).
//     This host has neither the route nor a semantic-tags
//     producer in its conversation encoding.
//   - queue-window-v1: gates queueWindow snapshot trimming to a
//     byte budget (route-agent-queue.ts:54 queueResponse, :165
//     queueWindow) on the queue snapshot routes (pin GET
//     /v1/agents/{id}/queue). Go snapshots are untrimmed and the
//     pin GET route is not served (the POST
//     /v1/agent-thread-queue/list producer rides
//     agent-thread-queue-v1), so no window producer exists.
//   - remote-desktop: v1 marker (v1.ts:16) for the desktop
//     upgrade/channel surface (TEAM_API_ROUTES.remoteDesktopUpgrade
//     /v1/remote-desktop, team-api-routes.ts:20). Screen/desktop
//     streaming is a vendored desktop facility the headless host
//     gates off (docs/go-parity-inventory.md:562); this host's
//     bridge refuses desktop egress. No producer.
//   - browser-control: event marker for browser-changed /
//     browser-control-changed events (team-api-server.ts:4245).
//     The Go browser surface is the honest-empty query producer
//     (browser_empty.go, caps browser-navigation etc.); it emits
//     no browser-changed events. No routes of its own.
//   - hosted-site-event-markers, routine-event-markers,
//     routine-run-event-markers: conversation-payload itemType
//     markers (request-helpers.ts:213-226 markerSupported;
//     team-api-server.ts:2490-2495 filters conversation events by
//     peer caps). This host has no markerSupported equivalent and
//     no producer emitting hosted-site items (hosted-sites
//     producer absent); routine runs here do not stamp
//     routine-event/routine-run itemTypes. Announcing acceptance
//     semantics the host does not implement would be fabricated.
//   - member-leave-v1: POST /v1/team/leave removes the requesting
//     member and answers 204 (route-team.ts:71); the client picks
//     it over logout only when the host claims the capability
//     (remote-server-manager.ts:1684-1685). This host has no team
//     member store writer (identity is read from the account
//     client), so no producer.
//   - file-request-id-v1: framing marker (webrtc-framing.ts:5,
//     registry V10 current.ts:1020): file results carry the RPC
//     requestId when the peer claimed it
//     (team-webrtc-host-peer.ts:971 files.sendStream requestId).
//     The Go FileMeta has no requestId field and its file-result
//     REF correlates by transferId only. No routes.
//   - remote-desktop-setup: POST /v1/remote-screen/setup and
//     /test (route-remote-screen.ts:41-53), gated in
//     #servedCapabilities on remoteScreen checkSetup+test
//     (team-api-server.ts:3610-3611) — an option the Bun headless
//     host never passes, so Bun headless does NOT propose it. No
//     Sunshine/remote-screen producer exists here either.
//
// Coordinator follow-ups when a deferred producer lands: flip its
// entry in the announce block below in the same batch (sidebar-layout
// pin routes, analytics producers, provider-aware codec selection,
// turn-progress/runtime-snapshot emitters, direct-chat store,
// usage routes, agent create/duplicate/profile routes, queue
// windowing, desktop/browser event emitters, marker filtering,
// member writer, FileMeta requestId, remote-screen gateway).
package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Baseline capability names (the pinned baseline literals).
const (
	// Announced by WithBaselineCapsExt (see the file header).
	ConversationPaginationCapability = "conversation-pagination"
	ConversationUnreadCapability     = "conversation-unread"
	MediaAttachmentsCapability       = "media-attachments"
	EmlAttachmentsCapability         = "eml-attachments"
	ZipAttachmentsCapability         = "zip-attachments"
	Mp4AttachmentsCapability         = "mp4-attachments"
	SvgAttachmentsCapability         = "svg-attachments"
	AnyFileAttachmentsCapability     = "any-file-attachments"

	// Deferred: manifest entries ensured, never announced here.
	DirectMessagesCapability         = "direct-messages"
	SidebarLayoutCapability          = "sidebar-layout"
	AgentActivityCapability          = "agent-activity"
	AgentAnalyticsCapability         = "agent-analytics"
	HostAnalyticsCapability          = "host-analytics"
	AgentRuntimeSnapshotsCapability  = "agent-runtime-snapshots"
	AgentDuplicationCapability       = "agent-duplication"
	OpenCodeCapability               = "opencode"
	LocalProvidersCapability         = "local-providers"
	LocalProvidersV2Capability       = "local-providers-v2"
	LocalProvidersV3Capability       = "local-providers-v3"
	OpenProvidersV1Capability        = "open-providers-v1"
	AgentCreateModelCapability       = "agent-create-model"
	AgentProfileGenerationCapability = "agent-profile-generation"
	ModelScopedUsageCapability       = "model-scoped-usage"
	InstalledSkillsCapability        = "installed-skills"
	QueueWindowCapability            = "queue-window-v1"
	RemoteDesktopCapability          = "remote-desktop"
	BrowserControlCapability         = "browser-control"
	HostedSiteEventMarkersCapability = "hosted-site-event-markers"
	RoutineEventMarkersCapability    = "routine-event-markers"
	RoutineRunEventMarkersCapability = "routine-run-event-markers"
	MemberLeaveCapability            = "member-leave-v1"
	FileRequestIDCapability          = "file-request-id-v1"
	RemoteDesktopSetupCapability     = "remote-desktop-setup"
)

// ConversationUnreadRoute is POST /v1/agents/{id}/conversation/unread
// (the conversation-unread literal's only HTTP route).
const ConversationUnreadRoute = "/v1/agents/{id}/conversation/unread"

// baselineConversationPaginationRefs is the conversation-pagination
// route set: the v1 GET conversation-page contract route.
var baselineConversationPaginationRefs = []RouteRef{
	{Method: "GET", Path: "/v1/agents/{id}/conversation-page"},
}

// baselineAttachmentCapabilities is the attachment-acceptance
// literal group, in pin registry order (current.ts:362-368). They
// are served by the files REF (see the file header) and carry no
// Router routes, so their defs are the zero-route shape.
var baselineAttachmentCapabilities = []string{
	MediaAttachmentsCapability,
	EmlAttachmentsCapability,
	ZipAttachmentsCapability,
	Mp4AttachmentsCapability,
	SvgAttachmentsCapability,
	AnyFileAttachmentsCapability,
}

// baselineDeferredCapability is one deferred literal: its name and
// the pin route set it would own (nil for pure event/framing/
// profile markers).
type baselineDeferredCapability struct {
	Name string
	Refs []RouteRef
}

// deferredBaselineCapabilities lists every literal with no complete
// producer in this host yet (see the file header for the per-literal
// evidence). They stay unannounced — with their pin route sets
// recorded in the manifest — so the deferral is explicit in code
// instead of a silent omission.
func deferredBaselineCapabilities() []baselineDeferredCapability {
	return []baselineDeferredCapability{
		{Name: DirectMessagesCapability, Refs: []RouteRef{
			{Method: "GET", Path: "/v1/direct/threads"},
			{Method: "POST", Path: "/v1/direct/messages"},
			{Method: "GET", Path: "/v1/direct/conversations/{memberId}"},
			{Method: "GET", Path: "/v1/direct/conversations/{memberId}/page"},
			{Method: "POST", Path: "/v1/direct/conversations/{memberId}/read"},
		}},
		{Name: SidebarLayoutCapability, Refs: []RouteRef{
			{Method: "GET", Path: "/v1/sidebar-layout"},
			{Method: "POST", Path: "/v1/sidebar-layout/actions"},
		}},
		{Name: AgentActivityCapability},
		{Name: AgentAnalyticsCapability, Refs: []RouteRef{
			{Method: "GET", Path: "/v1/agents/{id}/analytics"},
		}},
		{Name: HostAnalyticsCapability, Refs: []RouteRef{
			{Method: "GET", Path: "/v1/analytics"},
		}},
		{Name: AgentRuntimeSnapshotsCapability},
		{Name: AgentDuplicationCapability, Refs: []RouteRef{
			{Method: "POST", Path: "/v1/agents/{id}/duplicate"},
		}},
		{Name: OpenCodeCapability},
		{Name: LocalProvidersCapability},
		{Name: LocalProvidersV2Capability},
		{Name: LocalProvidersV3Capability},
		{Name: OpenProvidersV1Capability},
		{Name: AgentCreateModelCapability, Refs: []RouteRef{
			{Method: "POST", Path: "/v1/agents"},
		}},
		{Name: AgentProfileGenerationCapability, Refs: []RouteRef{
			{Method: "POST", Path: "/v1/agents/profile/generate"},
			{Method: "POST", Path: "/v1/agents/profile/save"},
		}},
		{Name: ModelScopedUsageCapability, Refs: []RouteRef{
			{Method: "GET", Path: "/v1/agents/usage"},
			{Method: "GET", Path: "/v1/agents/{id}/usage"},
		}},
		{Name: InstalledSkillsCapability, Refs: []RouteRef{
			{Method: "GET", Path: "/v1/agents/{id}/skills"},
		}},
		{Name: QueueWindowCapability, Refs: []RouteRef{
			{Method: "GET", Path: "/v1/agents/{id}/queue"},
		}},
		{Name: RemoteDesktopCapability, Refs: []RouteRef{
			{Method: "GET", Path: "/v1/remote-desktop"},
		}},
		{Name: BrowserControlCapability},
		{Name: HostedSiteEventMarkersCapability},
		{Name: RoutineEventMarkersCapability},
		{Name: RoutineRunEventMarkersCapability},
		{Name: MemberLeaveCapability, Refs: []RouteRef{
			{Method: "POST", Path: "/v1/team/leave"},
		}},
		{Name: FileRequestIDCapability},
		{Name: RemoteDesktopSetupCapability, Refs: []RouteRef{
			{Method: "POST", Path: "/v1/remote-screen/setup"},
			{Method: "POST", Path: "/v1/remote-screen/test"},
		}},
	}
}

// baselineUnreadMarker is the seam the conversation-unread route
// needs. *SQLStore implements it (BaselineMarkConversationUnread
// below); other Store implementations answer honest 400 and the
// capability stays unannounced.
type baselineUnreadMarker interface {
	BaselineMarkConversationUnread(ctx context.Context, taskID, threadID, memberID string) (ReadState, error)
}

// WithBaselineCapsExt appends the conversation-unread route,
// ensures the manifest entry of every baseline literal (with its
// pin route set), and announces the ones whose producer is
// complete in this host (see the file header): conversation-
// pagination when its core route carries a handler,
// conversation-unread when the store implements the seam, and the
// six attachment-acceptance literals (served by the files REF the
// coordinator wires alongside). Call it once at startup, after
// NewRouter and after the producers it announces are attached. It
// returns the capability names it announced, for the daemon to log.
func (r *Router) WithBaselineCapsExt(store Store) []string {
	unreadRoute := Route{
		Method:     "POST",
		Pattern:    ConversationUnreadRoute,
		Capability: ConversationUnreadCapability,
		Handler:    baselineConversationUnread(store),
	}
	_, hasUnreadSeam := store.(baselineUnreadMarker)

	r.mu.Lock()
	defer r.mu.Unlock()

	// Append the unread route once (re-attaching replaces its
	// handler instead of duplicating the table entry).
	found := false
	for i := range r.routes {
		if r.routes[i].Method == unreadRoute.Method && r.routes[i].Pattern == unreadRoute.Pattern {
			r.routes[i].Handler = unreadRoute.Handler
			r.routes[i].Capability = unreadRoute.Capability
			found = true
		}
	}
	if !found {
		r.routes = append(r.routes, unreadRoute)
	}

	r.ensureCapabilityDefLocked(ConversationPaginationCapability, baselineConversationPaginationRefs)
	r.ensureCapabilityDefLocked(ConversationUnreadCapability,
		[]RouteRef{{Method: "POST", Path: ConversationUnreadRoute}})
	for _, name := range baselineAttachmentCapabilities {
		r.ensureCapabilityDefLocked(name, nil)
	}
	for _, deferred := range deferredBaselineCapabilities() {
		r.ensureCapabilityDefLocked(deferred.Name, deferred.Refs)
	}

	announced := []string{}
	if r.baselineRouteServedLocked("GET", "/v1/agents/{id}/conversation-page") {
		r.setAnnouncedLocked(ConversationPaginationCapability)
		announced = append(announced, ConversationPaginationCapability)
	}
	if hasUnreadSeam {
		r.setAnnouncedLocked(ConversationUnreadCapability)
		announced = append(announced, ConversationUnreadCapability)
	}
	for _, name := range baselineAttachmentCapabilities {
		r.setAnnouncedLocked(name)
		announced = append(announced, name)
	}
	return announced
}

// baselineRouteServedLocked reports whether method+path resolves to
// a route with a handler. The caller holds r.mu.
func (r *Router) baselineRouteServedLocked(method, path string) bool {
	route, _, _ := r.lookupLocked(method, path)
	return route.Pattern != "" && route.Handler != nil
}

// baselineMarkUnreadUnsupportedText is the Bun gate text
// (error.team.markUnreadUnsupported).
const baselineMarkUnreadUnsupportedText = "This client does not support marking conversations unread."

// baselineConversationUnread serves POST
// /v1/agents/{id}/conversation/unread: mark the agent's current
// conversation unread for the requesting member and answer the
// resulting read state. Mirrors route-agent-conversation.ts:81-88:
// protocol >= 3 and the capability claim gate first (the Go-frame
// adaptation skips the claim check for peers without a capability
// list, like browserEmptyCapGate), then the agent must exist (404
// agent_not_found), then the null-cursor write. Without the store
// seam the route answers honest 400 `unsupported` and the
// capability stays unannounced. The answer is this host's
// ReadState shape (with taskId, the agent-threads/read precedent);
// the Bun wire state is the same fields minus taskId.
func baselineConversationUnread(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := browserEmptyCapGate(req, ConversationUnreadCapability, baselineMarkUnreadUnsupportedText); err != nil {
			return Result{}, err
		}
		if req.Peer.Protocol != 0 && req.Peer.Protocol < 3 {
			return Result{}, errUnsupported(baselineMarkUnreadUnsupportedText)
		}
		if store == nil {
			return Result{}, errUnsupported("route not served by this host")
		}
		if err := baselineJSONObject(req.Body); err != nil {
			return Result{}, err
		}
		agentID := req.Params["id"]
		threadID, err := store.RequireAgent(ctx, agentID)
		if err != nil {
			return Result{}, err
		}
		marker, ok := store.(baselineUnreadMarker)
		if !ok {
			return Result{}, errUnsupported("route not served by this host")
		}
		taskID := threadID
		if threadID != "" {
			resolved, err := store.CanonicalTaskID(ctx, threadID, threadID)
			if err != nil {
				return Result{}, err
			}
			taskID = resolved
		}
		state, err := marker.BaselineMarkConversationUnread(ctx, taskID, threadID, convMemberID(req))
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: state}, nil
	}
}

// baselineJSONObject requires the request body to be a JSON object
// (the Bun readJson on this route). An absent body counts as {}
// (the Go-frame adaptation in browserEmptyObject).
func baselineJSONObject(body json.RawMessage) error {
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return errInvalid("request body must be a JSON object")
	}
	return nil
}

// BaselineMarkConversationUnread saves a null read cursor for the
// thread (Bun markUnreadForThread with fromMessageId == null:
// throughMessageId = null, conversation-read-store.ts:168-170),
// so every visible message becomes unread, and answers the
// resulting read state. The member resolves like
// MarkConversationUnreadFrom: the caller's memberID when given,
// else the store's single-user resolution (memberForThread). An
// empty threadID answers the zero state (Bun emptyReadState for a
// threadless agent). The write is an unconditional upsert, like
// MarkConversationUnreadFrom's: marking unread is allowed to move
// the cursor backwards, unlike MarkRead.
func (s *SQLStore) BaselineMarkConversationUnread(ctx context.Context, taskID, threadID, memberID string) (ReadState, error) {
	if threadID == "" {
		return ReadState{TaskID: taskID}, nil
	}
	if memberID == "" {
		var err error
		memberID, err = s.memberForThread(ctx, threadID)
		if err != nil {
			return ReadState{}, err
		}
	}
	now := nowRFC3339Millis()
	if _, err := s.db.Exec(ctx,
		`INSERT INTO projection_thread_reads (thread_id, member_id, through_message_id, updated_at)
		 VALUES (?, ?, NULL, ?)
		 ON CONFLICT(thread_id, member_id) DO UPDATE SET
		   through_message_id = NULL, updated_at = excluded.updated_at`,
		threadID, memberID, now); err != nil {
		return ReadState{}, fmt.Errorf("store: mark conversation unread: %w", err)
	}
	return s.readStateForThread(ctx, taskID, threadID)
}
