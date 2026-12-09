// Agent extensions (lane agents2): the thirteen *-v1 surfaces of the
// agents/voice/vault/sidebar areas that had no route or no producer in
// this host — agent-waits-v1, agent-voices-v1, host-voice-model-v1,
// sidebar-folder-pins-v1 (announced here with real producers),
// agent-import-v1, agent-publish-v1 and agent-turn-retry-v1 (already
// served by extras/turn_retry.go; announced only when their producer
// seam is injected), and the route-less projections agent-background-
// work-v1, agent-plan-steps-v1, agent-error-link-v1,
// agent-create-operation-v1, agent-welcome-v1 and vault-member-save-v1
// (pure projections/seams, deliberately NOT announced — see below).
//
// Evidence (fork pin 5221b9a222, packages/contracts/src/team-protocol/
// and src/main/team-api/):
//
//   - agent-waits-v1: POST /v1/agent-waits/list {agentId} ->
//     {agentId, waits} and /cancel {agentId, waitId} -> {} over the
//     Bun `agent_waits` table (route-agent-waits.ts:13-46,
//     agent-wait-store.ts, migration 0034). This host reads/writes the
//     SAME table (DDL identical, CREATE TABLE IF NOT EXISTS), so waits
//     opened by the Bun host stay listable/cancellable here and vice
//     versa. Opening waits (the agent's openbot.await_event tool) is
//     the turns lane's producer; AgentExtOpenWait is the store half.
//   - agent-voices-v1: POST /v1/agent-voices {} ->
//     {agents:[{agentId, live, spoken}]} and /set {agents:[change]} ->
//     the snapshot (route-agent-voices.ts:17-54). The fields live on
//     the agent record (liveVoice/spokenVoice in agent_json, the
//     agent-appearance precedent). Live names are the 25
//     LIVE_VOICE_NAMES of live-voice-v1 (the preference is stored even
//     though the live-voice relay itself is owner-declined here);
//     spoken names are F1..F5/M1..M5 (voice.IsSpeechVoice).
//   - host-voice-model-v1: POST /v1/admin/host/voice-model {} ->
//     {modelId, models} and /change {action, modelId} -> snapshot
//     (route-host-voice-model.ts:13-42, host-voice-model.ts:25-63).
//     The producer here is the voice-preference.json store (the Bun
//     file, same shape) plus the local model directories under
//     runtimes/: select persists the preference, remove deletes the
//     model directory, cancel is a no-op (this host never downloads),
//     and download answers the snapshot with every local model in the
//     honest error phase — the exact Bun headless answer when the
//     sherpa-onnx runtime addon is absent (main.ts:400-427; the Go
//     voice service likewise refuses local models with
//     runtime-unavailable today). No downloader is fabricated.
//   - sidebar-folder-pins-v1: same three routes as sidebar-pins-v1;
//     the producer (extras PinsStore) already persists folderItems.
//     What was missing is the peer gate: a peer that did not claim
//     sidebar-folder-pins-v1 must neither write folderItems nor read
//     them back (route-sidebar-pins.ts:28-51). WithAgentExt wraps the
//     extras handlers already attached and announces the capability
//     when they are present (Bun gate: sidebarPins option present,
//     team-api-server.ts:3886).
//   - agent-turn-retry-v1: routes exist since turn_retry.go, but the
//     daemon wires a nil driver (no failed-delivery requeue in the
//     Go queue yet). WithAgentExt upgrades the handlers in place and
//     announces only with a non-nil TurnRetryDriver.
//   - agent-publish-v1 / agent-import-v1: routes exist in extras
//     (service.go:115-122) over the Publisher/AgentCreator seams. The
//     Bun headless backs them with a CentralAuth marketplace service
//     and its real agent writer (server-headless main.ts:980-1024);
//     this host has neither producer, so the handlers keep answering
//     honest 400s and the capabilities stay unannounced until the
//     coordinator injects the seams (deps.Publisher/deps.Creator —
//     then they announce here).
//   - agent-background-work-v1 / agent-plan-steps-v1: no HTTP routes;
//     side projections of the runtime-snapshot event
//     (runtime-snapshot.ts:188-239). This host emits no
//     runtime-snapshot events (the turns subagent producer notes the
//     same gap), so the codec transformers ship pure and unannounced
//     for the snapshot producer lane to attach.
//   - agent-error-link-v1: side projection on error events; the Link
//     source in Bun is the Codex accounts.google.com link
//     (turn-lifecycle.ts:294-297,2638), which this opencode-only host
//     never produces. Transformer ships pure, unannounced.
//   - agent-create-operation-v1: the operationId idempotency key on
//     agent creation (agent-handlers.ts:989-1001,
//     agent-service.ts:4021-4038). This host has no creation route
//     yet, so the decoder and the dedupe registry ship as a seam and
//     the capability stays unannounced until creation lands.
//   - agent-welcome-v1: producer and projections already live
//     (turns/welcome_naming.go, welcome_naming.go); announcing still
//     waits for the creation caller (see WithAgentWelcome). This file
//     only guarantees the manifest entry exists.
//   - vault-member-save-v1: producer already live
//     (SaveVaultTypedLoginForMember, vault_import_member_save.go);
//     announcing still waits for the respond-and-save consumer. This
//     file routes the existing WithVaultMemberSave ensure and keeps
//     the capability unannounced.
//
// Announce rule (repo invariant): a capability is announced only when
// its routes exist, its producer is real, and its tests are hermetic.
// Call WithAgentExt once at startup AFTER AddAdminRoutes (the sidebar
// pins wrap needs the extras routes) and after WithTurnRetry (the
// retry upgrade replaces its handlers). It returns the capability
// names it announced, for the daemon to log.
package teamapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
	"github.com/Deivisan/OpenBot-Server/go/internal/voice"
)

// Capability names (the pinned *-v1 contracts).
const (
	AgentExtBackgroundWorkCapability  = "agent-background-work-v1"
	AgentExtCreateOperationCapability = "agent-create-operation-v1"
	AgentExtErrorLinkCapability       = "agent-error-link-v1"
	AgentExtPlanStepsCapability       = "agent-plan-steps-v1"
	AgentWaitsCapability              = "agent-waits-v1"
	AgentWelcomeExtCapability         = "agent-welcome-v1"
	AgentVoicesCapability             = "agent-voices-v1"
	HostVoiceModelCapability          = "host-voice-model-v1"
	SidebarFolderPinsCapability       = "sidebar-folder-pins-v1"
)

// Route paths (the pinned contracts).
const (
	AgentWaitsListRoute   = "/v1/agent-waits/list"
	AgentWaitsCancelRoute = "/v1/agent-waits/cancel"
	AgentVoicesReadRoute  = "/v1/agent-voices"
	AgentVoicesSetRoute   = "/v1/agent-voices/set"

	HostVoiceModelSettingsRoute = "/v1/admin/host/voice-model"
	HostVoiceModelChangeRoute   = "/v1/admin/host/voice-model/change"
)

// Fixed unsupported texts (Bun source texts, error.team.* in
// packages/i18n/src/messages/en/error/team.ts).
const (
	agentWaitsUnsupportedText      = "Open waits are not supported by this connection."
	agentVoicesUnsupportedText     = "Agent voices are not supported by this connection."
	hostVoiceModelUnsupportedText  = "The speech recognition model of the server is not supported by this connection."
	agentExtWaitGoneText           = "This wait is not open. The agent closed it, or someone cancelled it."
	agentExtRuntimeUnavailableText = "Local voice transcription is not available on this platform."
)

// AgentExtDeps is everything WithAgentExt needs. Store (the WithAgentExt
// parameter) doubles as the waits/voices store when it implements the
// AgentExt*Store interfaces (*SQLStore does); the Waits/Voices fields
// override for tests or split stores. Dir is userData (the
// voice-preference.json file lives there under its Bun name); with an
// empty Dir and no VoiceModels seam the host-voice-model surface stays
// unattached. Retry, when non-nil, upgrades the turn-retry routes and
// announces agent-turn-retry-v1. Vault, when non-nil, ensures the
// vault-member-save-v1 manifest entry (still unannounced — see the file
// header). Extras+Publisher/Creator inject the publish/import
// producers into the extras service and announce those capabilities.
type AgentExtDeps struct {
	Dir         string
	Waits       AgentExtWaitsStore
	Voices      AgentExtVoicesStore
	VoiceModels AgentExtVoiceModelService
	Retry       TurnRetryDriver
	Vault       *vault.Vault
	Extras      *extras.Service
	Publisher   extras.Publisher
	Creator     extras.AgentCreator

	// OnWaitsChanged fires after a successful wait cancel with the
	// fresh snapshot (the Bun waits-changed event; the coordinator
	// wires it to the bridge broadcast).
	OnWaitsChanged func(snapshot AgentExtWaitsSnapshot)
	// OnAgentVoicesChanged fires after a successful voices set with
	// the fresh visible snapshot (the Bun agent-voices-changed
	// event).
	OnAgentVoicesChanged func(snapshot AgentExtVoicesSnapshot)
}

// WithAgentExt attaches the agent_ext surfaces and announces each
// capability whose producer is complete (see the file header). Call it
// once at startup, after AddAdminRoutes and WithTurnRetry. It returns
// the capability names it announced, for the daemon to log.
func (r *Router) WithAgentExt(store Store, deps AgentExtDeps) []string {
	// Vault member-save ensure (locks internally; no producer change,
	// capability stays unannounced until its wire consumer lands).
	// The def exists regardless so the deferral is explicit.
	r.ensureCapabilityDefLocked(VaultMemberSaveCapability, nil)
	if deps.Vault != nil {
		r.WithVaultMemberSave(deps.Vault)
	}
	// Publish/import producer injection into the extras service the
	// daemon already built (its routes read these fields per request).
	if deps.Extras != nil {
		if deps.Publisher != nil {
			deps.Extras.Publisher = deps.Publisher
		}
		if deps.Creator != nil {
			deps.Extras.Creator = deps.Creator
		}
	}
	waitsStore := deps.Waits
	if waitsStore == nil && store != nil {
		waitsStore, _ = store.(AgentExtWaitsStore)
	}
	voicesStore := deps.Voices
	if voicesStore == nil && store != nil {
		voicesStore, _ = store.(AgentExtVoicesStore)
	}
	voiceModels := deps.VoiceModels
	if voiceModels == nil && deps.Dir != "" {
		voiceModels = &agentExtBuiltinVoiceModels{
			dir: deps.Dir,
			prefs: &AgentExtVoicePreferenceStore{
				Path: filepath.Join(deps.Dir, AgentExtVoicePreferenceFile),
			},
		}
	}
	svc := &agentExtService{
		store:    store,
		waits:    waitsStore,
		voices:   voicesStore,
		models:   voiceModels,
		onWaits:  deps.OnWaitsChanged,
		onVoices: deps.OnAgentVoicesChanged,
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	attached := []string{}

	// --- agent-waits-v1 ---------------------------------------------------
	r.ensureCapabilityDefLocked(AgentWaitsCapability, []RouteRef{
		{Method: "POST", Path: AgentWaitsListRoute},
		{Method: "POST", Path: AgentWaitsCancelRoute},
	})
	if waitsStore != nil {
		if !r.agentExtHasRouteLocked("POST", AgentWaitsListRoute) {
			r.routes = append(r.routes,
				Route{Method: "POST", Pattern: AgentWaitsListRoute, Capability: AgentWaitsCapability, Handler: svc.waitsList},
				Route{Method: "POST", Pattern: AgentWaitsCancelRoute, Capability: AgentWaitsCapability, Handler: svc.waitsCancel},
			)
		}
		r.setAnnouncedLocked(AgentWaitsCapability)
		attached = append(attached, AgentWaitsCapability)
	}

	// --- agent-voices-v1 --------------------------------------------------
	r.ensureCapabilityDefLocked(AgentVoicesCapability, []RouteRef{
		{Method: "POST", Path: AgentVoicesReadRoute},
		{Method: "POST", Path: AgentVoicesSetRoute},
	})
	if voicesStore != nil {
		if !r.agentExtHasRouteLocked("POST", AgentVoicesReadRoute) {
			r.routes = append(r.routes,
				Route{Method: "POST", Pattern: AgentVoicesReadRoute, Capability: AgentVoicesCapability, Handler: svc.voicesRead},
				Route{Method: "POST", Pattern: AgentVoicesSetRoute, Capability: AgentVoicesCapability, Handler: svc.voicesSet, Admin: true},
			)
		}
		r.setAnnouncedLocked(AgentVoicesCapability)
		attached = append(attached, AgentVoicesCapability)
	}

	// --- host-voice-model-v1 ----------------------------------------------
	r.ensureCapabilityDefLocked(HostVoiceModelCapability, []RouteRef{
		{Method: "POST", Path: HostVoiceModelSettingsRoute},
		{Method: "POST", Path: HostVoiceModelChangeRoute},
	})
	if voiceModels != nil {
		if !r.agentExtHasRouteLocked("POST", HostVoiceModelSettingsRoute) {
			r.routes = append(r.routes,
				Route{Method: "POST", Pattern: HostVoiceModelSettingsRoute, Capability: HostVoiceModelCapability, Handler: svc.voiceModelSettings, Admin: true},
				Route{Method: "POST", Pattern: HostVoiceModelChangeRoute, Capability: HostVoiceModelCapability, Handler: svc.voiceModelChange, Admin: true},
			)
		}
		r.setAnnouncedLocked(HostVoiceModelCapability)
		attached = append(attached, HostVoiceModelCapability)
	}

	// --- sidebar-folder-pins-v1 -------------------------------------------
	// The def exists even without the extras routes, so the deferral is
	// explicit; it announces only once the pins routes are present.
	r.ensureCapabilityDefLocked(SidebarFolderPinsCapability, []RouteRef{
		{Method: "POST", Path: "/v1/sidebar-pins"},
		{Method: "POST", Path: "/v1/sidebar-pins/set"},
		{Method: "POST", Path: "/v1/sidebar-pins/seed"},
	})
	if r.agentExtWrapSidebarPinsLocked() {
		r.setAnnouncedLocked(SidebarFolderPinsCapability)
		attached = append(attached, SidebarFolderPinsCapability)
	}

	// --- agent-turn-retry-v1 (upgrade the turn_retry.go routes) ----------
	retryRefs := []RouteRef{
		{Method: "POST", Path: "/v1/agents/{id}/retry-turn"},
		{Method: "POST", Path: "/v1/agents/{id}/retry-turn/model"},
	}
	r.ensureCapabilityDefLocked(TurnRetryCapability, retryRefs)
	if deps.Retry != nil {
		foundPlain, foundModel := false, false
		for i := range r.routes {
			switch r.routes[i].Pattern {
			case "/v1/agents/{id}/retry-turn":
				r.routes[i].Capability = TurnRetryCapability
				r.routes[i].Handler = retryTurn(store, deps.Retry, false)
				foundPlain = true
			case "/v1/agents/{id}/retry-turn/model":
				r.routes[i].Capability = TurnRetryCapability
				r.routes[i].Handler = retryTurn(store, deps.Retry, true)
				foundModel = true
			}
		}
		if !foundPlain {
			r.routes = append(r.routes, Route{Method: "POST", Pattern: "/v1/agents/{id}/retry-turn", Capability: TurnRetryCapability, Handler: retryTurn(store, deps.Retry, false)})
		}
		if !foundModel {
			r.routes = append(r.routes, Route{Method: "POST", Pattern: "/v1/agents/{id}/retry-turn/model", Capability: TurnRetryCapability, Handler: retryTurn(store, deps.Retry, true)})
		}
		r.setAnnouncedLocked(TurnRetryCapability)
		attached = append(attached, TurnRetryCapability)
	}

	// --- agent-publish-v1 / agent-import-v1 (extras producers) ----------
	r.ensureCapabilityDefLocked("agent-publish-v1", []RouteRef{
		{Method: "POST", Path: "/v1/admin/agents/template-preview"},
		{Method: "POST", Path: "/v1/admin/agents/template-publish"},
		{Method: "POST", Path: "/v1/admin/agents/template-unpublish"},
	})
	r.ensureCapabilityDefLocked("agent-import-v1", []RouteRef{
		{Method: "POST", Path: "/v1/agent-import/stage"},
		{Method: "POST", Path: "/v1/agent-import/apply"},
		{Method: "POST", Path: "/v1/agent-import/discard"},
	})
	if deps.Extras != nil && deps.Extras.Publisher != nil && deps.Extras.AgentSource != nil {
		// Preview needs the roster source too (extras handles it as a
		// 400 when nil); publish/unpublish need the marketplace seam.
		r.setAnnouncedLocked("agent-publish-v1")
		attached = append(attached, "agent-publish-v1")
	}
	if deps.Extras != nil && deps.Extras.Creator != nil {
		r.setAnnouncedLocked("agent-import-v1")
		attached = append(attached, "agent-import-v1")
	}

	// --- route-less projections/seams: manifest entries, unannounced -----
	for _, name := range []string{
		AgentExtBackgroundWorkCapability,
		AgentExtPlanStepsCapability,
		AgentExtErrorLinkCapability,
		AgentExtCreateOperationCapability,
		AgentWelcomeExtCapability,
	} {
		r.ensureCapabilityDefLocked(name, nil)
	}
	return attached
}

// agentExtHasRouteLocked reports whether a route is already attached
// (the caller holds r.mu) — WithAgentExt must be idempotent against a
// second call for the surfaces it appends itself.
func (r *Router) agentExtHasRouteLocked(method, pattern string) bool {
	for _, route := range r.routes {
		if route.Method == method && route.Pattern == pattern {
			return true
		}
	}
	return false
}

type agentExtService struct {
	store  Store
	waits  AgentExtWaitsStore
	voices AgentExtVoicesStore
	models AgentExtVoiceModelService

	onWaits  func(snapshot AgentExtWaitsSnapshot)
	onVoices func(snapshot AgentExtVoicesSnapshot)
}

// agentExtClaimCheck mirrors the Bun capability gate: a bridged peer
// with an explicit capability list must claim the capability; local or
// unclaimed requests (nil list) pass, the house pattern.
func agentExtClaimCheck(req Request, capability, unsupportedText string) error {
	if req.Peer.Capabilities != nil && !hasPeerCapability(req, capability) {
		return errUnsupported(unsupportedText)
	}
	return nil
}

// requireVisibleAgent refuses hidden or unknown agents (Bun
// requireListedAgent + hidden filter): 404 agent_not_found. The
// dispatcher's body check does not cover these prefixes, so the
// handlers check here.
func (s *agentExtService) requireVisibleAgent(ctx context.Context, req Request, agentID string) error {
	if req.HiddenAgents[agentID] {
		return errAgentNotFound()
	}
	if s.store != nil {
		if _, found, err := s.store.Agent(ctx, agentID); err != nil {
			return err
		} else if !found {
			return errAgentNotFound()
		}
	}
	return nil
}

// agentExtCheckWaitID applies the admin-wire identifier cap to a wait
// id (128 UTF-16 units).
func agentExtCheckWaitID(waitID string) error {
	if strings.TrimSpace(waitID) == "" || utf16Len(waitID) > agentWireIdentifierMaxUTF16 {
		return errInvalid("invalid waitId")
	}
	return nil
}

// ======================================================================
// agent-waits-v1
// ======================================================================

// AgentWaitsMaxOpen is INPUT_LIMITS.agentWaits: the open-wait cap per
// agent (the Bun store enforces it on open).
const AgentWaitsMaxOpen = 20

// agentWaitsRequestTextLimit is AGENT_WAITS_REQUEST_TEXT_LIMIT: the
// wire slice the Bun route applies to requestText on list.
const agentWaitsRequestTextLimit = 2_000

// agentWaitsNoteLimit is the codec note bound (string(500)).
const agentWaitsNoteWireLimit = 500

// AgentExtWait is one open wait (AgentWait in ipc-agent-waits.ts).
type AgentExtWait struct {
	ID               string  `json:"id"`
	AgentID          string  `json:"agentId"`
	Note             string  `json:"note"`
	RequestMessageID string  `json:"requestMessageId"`
	RequestText      string  `json:"requestText"`
	RoutineID        *string `json:"routineId"`
	CreatedAt        string  `json:"createdAt"`
	WokenAt          *string `json:"wokenAt"`
	WakeDeliveryID   *string `json:"wakeDeliveryId"`
}

// AgentExtWaitsSnapshot is the agent-waits-v1 answer.
type AgentExtWaitsSnapshot struct {
	AgentID string         `json:"agentId"`
	Waits   []AgentExtWait `json:"waits"`
}

// AgentExtOpenWaitInput is one wait opening (AgentWaitStore.open
// input); the await_event tool producer (turns lane) will call it.
type AgentExtOpenWaitInput struct {
	AgentID          string
	RequestMessageID string
	RequestText      string
	Note             string
	RoutineID        *string
}

// ErrAgentExtWaitLimit marks an open over the per-agent cap (Bun
// AgentWaitLimitError).
var ErrAgentExtWaitLimit = &Error{
	Code:    "agent_wait_limit",
	Message: "This agent already has 20 open waits. Close a wait with openbot.close_wait before you open another one.",
	Status:  409,
}

// errAgentExtWaitGone is the 409 for cancelling a wait that is not
// open (Bun AgentWaitError with error.backend.agentWaitGone).
func errAgentExtWaitGone() *Error {
	return &Error{Code: "agent_wait_gone", Message: agentExtWaitGoneText, Status: 409}
}

// AgentExtWaitsStore is the waits surface the routes need. *SQLStore
// implements it over the Bun agent_waits table; tests may fake it.
type AgentExtWaitsStore interface {
	// AgentExtListWaits lists one agent's open waits (created_at,
	// wait_id order).
	AgentExtListWaits(ctx context.Context, agentID string) ([]AgentExtWait, error)
	// AgentExtDeleteWait deletes one open wait; false when the wait
	// is not open for that agent.
	AgentExtDeleteWait(ctx context.Context, agentID, waitID string) (bool, error)
	// AgentExtOpenWait opens one wait (ErrAgentExtWaitLimit past the
	// cap).
	AgentExtOpenWait(ctx context.Context, in AgentExtOpenWaitInput) (AgentExtWait, error)
}

var _ AgentExtWaitsStore = (*SQLStore)(nil)

// agentExtWaitsSchema is the Bun agent_waits DDL (migration 0034).
// The routine_id foreign key is kept as a plain column here: a Go-only
// database may predate projection_agent_routines, and SQLite fails the
// INSERT when the parent table is missing. A Bun-written table already
// carries the FK and CREATE TABLE IF NOT EXISTS leaves it untouched.
const agentExtWaitsSchema = `
CREATE TABLE IF NOT EXISTS agent_waits (
	wait_id TEXT PRIMARY KEY,
	agent_id TEXT NOT NULL,
	request_delivery_id TEXT NOT NULL,
	request_text TEXT NOT NULL,
	note TEXT NOT NULL,
	routine_id TEXT,
	created_at TEXT NOT NULL,
	woken_at TEXT,
	wake_delivery_id TEXT
);
CREATE INDEX IF NOT EXISTS agent_waits_agent ON agent_waits(agent_id);
CREATE INDEX IF NOT EXISTS agent_waits_routine ON agent_waits(routine_id) WHERE routine_id IS NOT NULL;
`

// ensureAgentExtWaitsSchema creates the waits table on a database that
// predates it (the queue-mirror precedent).
func (s *SQLStore) ensureAgentExtWaitsSchema(ctx context.Context) error {
	if s.tableExists(ctx, "agent_waits") {
		return nil
	}
	_, err := s.db.Exec(ctx, agentExtWaitsSchema)
	return err
}

func agentExtWaitFromRow(row map[string]any) AgentExtWait {
	return AgentExtWait{
		ID:               rowString(row, "wait_id"),
		AgentID:          rowString(row, "agent_id"),
		Note:             rowString(row, "note"),
		RequestMessageID: rowString(row, "request_delivery_id"),
		RequestText:      rowString(row, "request_text"),
		RoutineID:        rowStringPtr(row, "routine_id"),
		CreatedAt:        rowString(row, "created_at"),
		WokenAt:          rowStringPtr(row, "woken_at"),
		WakeDeliveryID:   rowStringPtr(row, "wake_delivery_id"),
	}
}

// AgentExtListWaits lists one agent's open waits in Bun order.
func (s *SQLStore) AgentExtListWaits(ctx context.Context, agentID string) ([]AgentExtWait, error) {
	if err := s.ensureAgentExtWaitsSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT wait_id, agent_id, request_delivery_id, request_text, note,
		        routine_id, created_at, woken_at, wake_delivery_id
		 FROM agent_waits WHERE agent_id = ? ORDER BY created_at ASC, wait_id ASC`, agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return []AgentExtWait{}, nil
		}
		return nil, err
	}
	out := make([]AgentExtWait, 0, len(rows))
	for _, row := range rows {
		out = append(out, agentExtWaitFromRow(row))
	}
	return out, nil
}

// AgentExtDeleteWait deletes one open wait.
func (s *SQLStore) AgentExtDeleteWait(ctx context.Context, agentID, waitID string) (bool, error) {
	if err := s.ensureAgentExtWaitsSchema(ctx); err != nil {
		return false, err
	}
	res, err := s.db.Exec(ctx,
		"DELETE FROM agent_waits WHERE agent_id = ? AND wait_id = ?", agentID, waitID)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// AgentExtOpenWait opens one wait under the per-agent cap (the Bun
// INSERT ... SELECT ... WHERE count < limit shape).
func (s *SQLStore) AgentExtOpenWait(ctx context.Context, in AgentExtOpenWaitInput) (AgentExtWait, error) {
	if err := s.ensureAgentExtWaitsSchema(ctx); err != nil {
		return AgentExtWait{}, err
	}
	waitID := newUUID()
	var routineID any
	if in.RoutineID != nil {
		routineID = *in.RoutineID
	}
	res, err := s.db.Exec(ctx,
		`INSERT INTO agent_waits
		   (wait_id, agent_id, request_delivery_id, request_text, note, routine_id, created_at)
		 SELECT ?, ?, ?, ?, ?, ?, ?
		 WHERE (SELECT COUNT(*) FROM agent_waits WHERE agent_id = ?) < ?`,
		waitID, in.AgentID, in.RequestMessageID, in.RequestText, in.Note, routineID,
		nowRFC3339Millis(), in.AgentID, AgentWaitsMaxOpen)
	if err != nil {
		return AgentExtWait{}, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return AgentExtWait{}, err
	}
	if affected == 0 {
		return AgentExtWait{}, ErrAgentExtWaitLimit
	}
	rows, err := s.db.Query(ctx,
		`SELECT wait_id, agent_id, request_delivery_id, request_text, note,
		        routine_id, created_at, woken_at, wake_delivery_id
		 FROM agent_waits WHERE agent_id = ? AND wait_id = ? LIMIT 1`, in.AgentID, waitID)
	if err != nil {
		return AgentExtWait{}, err
	}
	if len(rows) == 0 {
		return AgentExtWait{}, fmt.Errorf("teamapi: agent_ext wait missing after insert")
	}
	return agentExtWaitFromRow(rows[0]), nil
}

// agentExtWaitsWire projects stored waits onto the wire: requestText
// sliced to the route bound, note capped at the codec bound, list
// capped at the codec cap, never nil.
func agentExtWaitsWire(waits []AgentExtWait) []AgentExtWait {
	out := make([]AgentExtWait, 0, len(waits))
	for _, wait := range waits {
		wait.Note = truncateUTF16(wait.Note, agentWaitsNoteWireLimit)
		wait.RequestText = truncateUTF16(wait.RequestText, agentWaitsRequestTextLimit)
		out = append(out, wait)
		if len(out) >= AgentWaitsMaxOpen {
			break
		}
	}
	return out
}

// waitsList serves POST /v1/agent-waits/list {agentId} -> snapshot.
func (s *agentExtService) waitsList(ctx context.Context, req Request) (Result, error) {
	if err := agentExtClaimCheck(req, AgentWaitsCapability, agentWaitsUnsupportedText); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "agentId")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	if err := checkContractAgentID(agentID); err != nil {
		return Result{}, err
	}
	if err := s.requireVisibleAgent(ctx, req, agentID); err != nil {
		return Result{}, err
	}
	waits, err := s.waits.AgentExtListWaits(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: AgentExtWaitsSnapshot{
		AgentID: agentID,
		Waits:   agentExtWaitsWire(waits),
	}}, nil
}

// waitsCancel serves POST /v1/agent-waits/cancel {agentId, waitId} ->
// {}. A wait that is not open answers the Bun 409.
func (s *agentExtService) waitsCancel(ctx context.Context, req Request) (Result, error) {
	if err := agentExtClaimCheck(req, AgentWaitsCapability, agentWaitsUnsupportedText); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "agentId", "waitId")
	if err != nil {
		return Result{}, err
	}
	agentID, err := decodeStringField(raw, "agentId")
	if err != nil {
		return Result{}, err
	}
	if err := checkContractAgentID(agentID); err != nil {
		return Result{}, err
	}
	waitID, err := decodeStringField(raw, "waitId")
	if err != nil {
		return Result{}, err
	}
	if err := agentExtCheckWaitID(waitID); err != nil {
		return Result{}, err
	}
	if err := s.requireVisibleAgent(ctx, req, agentID); err != nil {
		return Result{}, err
	}
	deleted, err := s.waits.AgentExtDeleteWait(ctx, agentID, waitID)
	if err != nil {
		return Result{}, err
	}
	if !deleted {
		return Result{}, errAgentExtWaitGone()
	}
	if s.onWaits != nil {
		if waits, err := s.waits.AgentExtListWaits(ctx, agentID); err == nil {
			s.onWaits(AgentExtWaitsSnapshot{AgentID: agentID, Waits: agentExtWaitsWire(waits)})
		}
	}
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// ======================================================================
// agent-voices-v1
// ======================================================================

// AgentVoicesListCap is AGENT_VOICES_WIRE_LIMIT (agent-voices-v1.ts).
const AgentVoicesListCap = 1000

// agentExtLiveVoiceNames are LIVE_VOICE_NAMES (live-voice-v1.ts),
// the names the agent-voices codec admits for `live`.
var agentExtLiveVoiceNames = map[string]bool{
	"juniper": true, "maple": true, "spruce": true, "ember": true,
	"vale": true, "breeze": true, "arbor": true, "sol": true,
	"cove": true, "aube": true, "bubbie": true, "haetsal": true,
	"hanul": true, "himari": true, "leher": true, "miko": true,
	"neer": true, "porto": true, "rindo": true, "rio": true,
	"rivage": true, "selva": true, "sonna": true, "tinta": true,
	"viola": true,
}

// IsAgentExtLiveVoiceName reports whether name is a wire live voice
// (agent-voices-v1 `live` values).
func IsAgentExtLiveVoiceName(name string) bool {
	return agentExtLiveVoiceNames[name]
}

// AgentExtVoiceEntry is one agents[] entry of a voices snapshot
// (AgentVoicesWireEntry). A nil Live/Spoken renders JSON null.
type AgentExtVoiceEntry struct {
	AgentID string  `json:"agentId"`
	Live    *string `json:"live"`
	Spoken  *string `json:"spoken"`
}

// AgentExtVoicesSnapshot is the agent-voices-v1 answer.
type AgentExtVoicesSnapshot struct {
	Agents []AgentExtVoiceEntry `json:"agents"`
}

// AgentExtVoicesStore is the voices surface the routes need.
// *SQLStore implements it over agent_json; tests may fake it.
type AgentExtVoicesStore interface {
	// AgentExtAgentVoices reads every agent's live/spoken voice
	// (entries with neither set are omitted, roster order).
	AgentExtAgentVoices(ctx context.Context) ([]AgentExtVoiceEntry, error)
	// AgentExtSetAgentVoice patches one agent's voices: a set field
	// with a nil value deletes the key (Bun null clears). An unknown
	// agent is ErrAgentNotFound.
	AgentExtSetAgentVoice(ctx context.Context, agentID string, live *string, liveSet bool, spoken *string, spokenSet bool) error
}

var _ AgentExtVoicesStore = (*SQLStore)(nil)

// agentExtStoredVoice reads one stored voice field leniently:
// absent, null, non-string or off-list reads as unset (the
// appearance-colors precedent).
func agentExtStoredVoice(agent map[string]json.RawMessage, key string, valid func(string) bool) *string {
	encoded, ok := agent[key]
	if !ok || string(encoded) == "null" {
		return nil
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil || !valid(value) {
		return nil
	}
	return &value
}

// AgentExtAgentVoices reads every agent's voice fields.
func (s *SQLStore) AgentExtAgentVoices(ctx context.Context) ([]AgentExtVoiceEntry, error) {
	rows, err := s.agentAppearanceReadAll(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]AgentExtVoiceEntry, 0, len(rows))
	for _, row := range rows {
		live := agentExtStoredVoice(row.agent, "liveVoice", IsAgentExtLiveVoiceName)
		spoken := agentExtStoredVoice(row.agent, "spokenVoice", voice.IsSpeechVoice)
		if live == nil && spoken == nil {
			continue
		}
		out = append(out, AgentExtVoiceEntry{AgentID: row.id, Live: live, Spoken: spoken})
		if len(out) >= AgentVoicesListCap {
			break
		}
	}
	return out, nil
}

// AgentExtSetAgentVoice patches one agent's liveVoice/spokenVoice
// fields in agent_json (null clears the key, an absent field keeps
// the stored value).
func (s *SQLStore) AgentExtSetAgentVoice(ctx context.Context, agentID string, live *string, liveSet bool, spoken *string, spokenSet bool) error {
	if liveSet && live != nil && !IsAgentExtLiveVoiceName(*live) {
		return errInvalid("Invalid agent voice.")
	}
	if spokenSet && spoken != nil && !voice.IsSpeechVoice(*spoken) {
		return errInvalid("Invalid agent voice.")
	}
	agent, found, err := s.agentAppearanceReadOne(ctx, agentID)
	if err != nil {
		return err
	}
	if !found {
		return ErrAgentNotFound
	}
	patch := func(key string, value *string, set bool) error {
		if !set {
			return nil
		}
		if value == nil {
			delete(agent, key)
			return nil
		}
		encoded, err := json.Marshal(*value)
		if err != nil {
			return err
		}
		agent[key] = encoded
		return nil
	}
	if err := patch("liveVoice", live, liveSet); err != nil {
		return err
	}
	if err := patch("spokenVoice", spoken, spokenSet); err != nil {
		return err
	}
	return s.agentAppearanceWrite(ctx, agentID, agent)
}

// agentExtVoiceChange is one decoded set entry (AgentVoiceChange).
type agentExtVoiceChange struct {
	agentID   string
	live      *string
	liveSet   bool
	spoken    *string
	spokenSet bool
}

// decodeAgentExtVoiceChanges decodes the exact {agents} set body:
// at most AgentVoicesListCap unique agents, each entry carrying only
// agentId/live/spoken with at least one voice field present (the
// codec's exact/uniqueAgents/entry/change decoders).
func decodeAgentExtVoiceChanges(body json.RawMessage) ([]agentExtVoiceChange, error) {
	raw, err := decodeExactBody(body, "agents")
	if err != nil {
		return nil, err
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw["agents"], &entries); err != nil || entries == nil {
		return nil, errInvalid("Invalid agent voices.")
	}
	if len(entries) > AgentVoicesListCap {
		return nil, errInvalid("Invalid agent voices.")
	}
	out := make([]agentExtVoiceChange, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, entryRaw := range entries {
		var entry map[string]json.RawMessage
		if err := json.Unmarshal(entryRaw, &entry); err != nil || entry == nil {
			return nil, errInvalid("Invalid agent voice.")
		}
		for key := range entry {
			if key != "agentId" && key != "live" && key != "spoken" {
				return nil, errInvalid("Invalid agent voice.")
			}
		}
		agentID, err := decodeStringField(entry, "agentId")
		if err != nil {
			return nil, errInvalid("Invalid agent voice.")
		}
		if err := checkContractAgentID(agentID); err != nil {
			return nil, errInvalid("Invalid agent voice.")
		}
		change := agentExtVoiceChange{agentID: agentID}
		if encoded, present := entry["live"]; present {
			change.liveSet = true
			if string(encoded) != "null" {
				var value string
				if err := json.Unmarshal(encoded, &value); err != nil || !IsAgentExtLiveVoiceName(value) {
					return nil, errInvalid("Invalid agent voice.")
				}
				change.live = &value
			}
		}
		if encoded, present := entry["spoken"]; present {
			change.spokenSet = true
			if string(encoded) != "null" {
				var value string
				if err := json.Unmarshal(encoded, &value); err != nil || !voice.IsSpeechVoice(value) {
					return nil, errInvalid("Invalid agent voice.")
				}
				change.spoken = &value
			}
		}
		if !change.liveSet && !change.spokenSet {
			return nil, errInvalid("Invalid agent voice.")
		}
		if seen[agentID] {
			return nil, errInvalid("Invalid agent voices.")
		}
		seen[agentID] = true
		out = append(out, change)
	}
	return out, nil
}

// voicesSnapshot builds the visible snapshot (hidden agents dropped).
func (s *agentExtService) voicesSnapshot(ctx context.Context, hidden map[string]bool) (AgentExtVoicesSnapshot, error) {
	entries, err := s.voices.AgentExtAgentVoices(ctx)
	if err != nil {
		return AgentExtVoicesSnapshot{}, err
	}
	out := make([]AgentExtVoiceEntry, 0, len(entries))
	for _, entry := range entries {
		if hidden[entry.AgentID] {
			continue
		}
		out = append(out, entry)
		if len(out) >= AgentVoicesListCap {
			break
		}
	}
	return AgentExtVoicesSnapshot{Agents: out}, nil
}

// voicesRead serves POST /v1/agent-voices {} -> {agents}.
func (s *agentExtService) voicesRead(ctx context.Context, req Request) (Result, error) {
	if err := agentExtClaimCheck(req, AgentVoicesCapability, agentVoicesUnsupportedText); err != nil {
		return Result{}, err
	}
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	snapshot, err := s.voicesSnapshot(ctx, req.HiddenAgents)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: snapshot}, nil
}

// voicesSet serves POST /v1/agent-voices/set {agents} -> the fresh
// snapshot. Every entry is validated (known + visible agent) before
// any write, mirroring the Bun route; the route itself is Admin
// (Bun requireAgentLevel "manage"; the dispatcher gates remote
// non-admin peers).
func (s *agentExtService) voicesSet(ctx context.Context, req Request) (Result, error) {
	if err := agentExtClaimCheck(req, AgentVoicesCapability, agentVoicesUnsupportedText); err != nil {
		return Result{}, err
	}
	changes, err := decodeAgentExtVoiceChanges(req.Body)
	if err != nil {
		return Result{}, err
	}
	for _, change := range changes {
		if err := s.requireVisibleAgent(ctx, req, change.agentID); err != nil {
			return Result{}, err
		}
	}
	for _, change := range changes {
		if err := s.voices.AgentExtSetAgentVoice(ctx, change.agentID, change.live, change.liveSet, change.spoken, change.spokenSet); err != nil {
			return Result{}, err
		}
	}
	snapshot, err := s.voicesSnapshot(ctx, req.HiddenAgents)
	if err != nil {
		return Result{}, err
	}
	if s.onVoices != nil {
		s.onVoices(snapshot)
	}
	return Result{Status: http.StatusOK, Body: snapshot}, nil
}

// ======================================================================
// host-voice-model-v1
// ======================================================================

// Local voice model IDs (LOCAL_VOICE_MODEL_IDS, ipc-voice.ts) in
// codec order.
var agentExtLocalVoiceModelIDs = []string{
	"parakeet-tdt-0.6b-v3",
	"parakeet-unified-en-0.6b",
	"bark-3.0-plus",
	"whisper-turbo",
	"cohere-transcribe-03-2026",
	"parakeet-ultra",
	"qwen3-asr-0.6b",
	"sense-voice-small",
	"zipformer-thai",
}

// agentExtVoiceModelDirs maps each local model to its runtimes/
// directory under userData (the headless host layout,
// server-headless main.ts modelDirectories).
var agentExtVoiceModelDirs = map[string]string{
	"parakeet-tdt-0.6b-v3":      "parakeet-tdt-0.6b-v3-int8",
	"parakeet-unified-en-0.6b":  "parakeet-unified-en-0.6b-int8",
	"bark-3.0-plus":             "bark-3.0-plus-int8",
	"whisper-turbo":             "whisper-turbo-int8",
	"cohere-transcribe-03-2026": "cohere-transcribe-14-lang-int8",
	"parakeet-ultra":            "parakeet-ultra-int8",
	"qwen3-asr-0.6b":            "qwen3-asr-0.6b-int8-2026-03-25",
	"sense-voice-small":         "sense-voice-small-int8-2024-07-17",
	"zipformer-thai":            "zipformer-thai-2024-06-20",
}

// AgentExtVoicePreferenceFile is the transcription preference file
// under userData (voice-preference.json).
const AgentExtVoicePreferenceFile = "voice-preference.json"

// AgentExtVoiceModelDefault is DEFAULT_VOICE_MODEL_ID.
const AgentExtVoiceModelDefault = "parakeet-tdt-0.6b-v3"

// agentExtAllVoiceModelIDs is every VOICE_MODEL_IDS entry (local +
// cloud) the preference loader admits.
var agentExtAllVoiceModelIDs = map[string]bool{
	"parakeet-tdt-0.6b-v3": true, "parakeet-unified-en-0.6b": true,
	"bark-3.0-plus": true, "whisper-turbo": true,
	"cohere-transcribe-03-2026": true, "parakeet-ultra": true,
	"qwen3-asr-0.6b": true, "sense-voice-small": true,
	"zipformer-thai": true, "elevenlabs-scribe-v2-realtime": true,
	"groq-whisper-large-v3-turbo": true, "groq-whisper-large-v3": true,
}

// agentExtWhisperLanguages is WHISPER_LANGUAGES (ipc-voice.ts).
var agentExtWhisperLanguages = map[string]bool{
	"af": true, "am": true, "ar": true, "az": true, "be": true,
	"bg": true, "bn": true, "bs": true, "ca": true, "cs": true,
	"cy": true, "da": true, "de": true, "el": true, "en": true,
	"es": true, "et": true, "eu": true, "fa": true, "fi": true,
	"fr": true, "gl": true, "gu": true, "he": true, "hi": true,
	"hr": true, "hu": true, "hy": true, "id": true, "is": true,
	"it": true, "ja": true, "jw": true, "ka": true, "kk": true,
	"km": true, "kn": true, "ko": true, "lo": true, "lt": true,
	"lv": true, "mk": true, "ml": true, "mn": true, "mr": true,
	"ms": true, "mt": true, "my": true, "ne": true, "nl": true,
	"no": true, "pa": true, "pl": true, "pt": true, "ro": true,
	"ru": true, "si": true, "sk": true, "sl": true, "sq": true,
	"sr": true, "su": true, "sv": true, "sw": true, "ta": true,
	"te": true, "th": true, "tr": true, "uk": true, "ur": true,
	"uz": true, "vi": true, "yue": true, "zh": true,
}

// IsAgentExtLocalVoiceModelID reports whether id is a local voice
// model (the host-voice-model change codec's modelId set).
func IsAgentExtLocalVoiceModelID(id string) bool {
	_, ok := agentExtVoiceModelDirs[id]
	return ok
}

// AgentExtVoiceSettings is the persisted transcription preference
// (VoiceSettings in ipc-voice.ts).
type AgentExtVoiceSettings struct {
	ModelID            string
	Language           string
	PreferredLanguages []string
}

// AgentExtVoicePreferenceStore is the voice-preference.json store
// (VoicePreferenceStore in the fork): version 1, defaults when the
// file is missing or invalid.
type AgentExtVoicePreferenceStore struct {
	Path string
}

type agentExtVoicePreferenceFile struct {
	Version            int      `json:"version"`
	ModelID            string   `json:"modelId"`
	Language           string   `json:"language"`
	PreferredLanguages []string `json:"preferredLanguages,omitempty"`
}

// AgentExtDefaultVoiceSettings returns DEFAULT_VOICE_SETTINGS.
func AgentExtDefaultVoiceSettings() AgentExtVoiceSettings {
	return AgentExtVoiceSettings{ModelID: AgentExtVoiceModelDefault, Language: "automatic"}
}

// Load reads the preference file: a missing/corrupt file, a wrong
// version, an unknown model id or an invalid language reads as the
// defaults (the Bun loader's null -> defaults shape). Preferred
// languages are sanitized (valid, unique, capped at 8, empty = nil).
func (s *AgentExtVoicePreferenceStore) Load() AgentExtVoiceSettings {
	var raw agentExtVoicePreferenceFile
	if err := store.ReadJSON(s.Path, &raw); err != nil {
		return AgentExtDefaultVoiceSettings()
	}
	langOK := raw.Language == "automatic" || agentExtWhisperLanguages[raw.Language]
	if raw.Version != 1 || !agentExtAllVoiceModelIDs[raw.ModelID] || !langOK {
		return AgentExtDefaultVoiceSettings()
	}
	out := AgentExtVoiceSettings{ModelID: raw.ModelID, Language: raw.Language}
	seen := map[string]bool{}
	for _, lang := range raw.PreferredLanguages {
		if !agentExtWhisperLanguages[lang] || seen[lang] {
			continue
		}
		seen[lang] = true
		out.PreferredLanguages = append(out.PreferredLanguages, lang)
		if len(out.PreferredLanguages) >= 8 {
			break
		}
	}
	return out
}

// SetModelID persists a new selected model, preserving the stored
// language/preferred languages (the Bun select action:
// setSettings({...getSettings(), modelId})).
func (s *AgentExtVoicePreferenceStore) SetModelID(modelID string) error {
	if !agentExtAllVoiceModelIDs[modelID] {
		return errInvalid("invalid voice model")
	}
	current := s.Load()
	return store.WriteJSONAtomic(s.Path, agentExtVoicePreferenceFile{
		Version:            1,
		ModelID:            modelID,
		Language:           current.Language,
		PreferredLanguages: current.PreferredLanguages,
	}, 0o644)
}

// AgentExtVoiceModelStatus is one models[] entry of the snapshot
// (VoiceModelStatus in ipc-voice.ts).
type AgentExtVoiceModelStatus struct {
	ModelID  string  `json:"modelId"`
	Phase    string  `json:"phase"` // missing|downloading|ready|error
	Progress *int    `json:"progress"`
	Message  *string `json:"message"`
}

// AgentExtVoiceModelSnapshot is the host-voice-model-v1 answer.
type AgentExtVoiceModelSnapshot struct {
	ModelID string                     `json:"modelId"`
	Models  []AgentExtVoiceModelStatus `json:"models"`
}

// AgentExtVoiceModelService is the host-voice-model producer seam.
// The built-in implementation (voice-preference.json + runtimes/
// removals + honest runtime-unavailable download) backs the routes
// when Dir is wired; a future downloader lane can replace it whole.
type AgentExtVoiceModelService interface {
	Snapshot(ctx context.Context) (AgentExtVoiceModelSnapshot, error)
	Change(ctx context.Context, action, modelID string) (AgentExtVoiceModelSnapshot, error)
}

type agentExtBuiltinVoiceModels struct {
	dir   string
	prefs *AgentExtVoicePreferenceStore
}

var _ AgentExtVoiceModelService = (*agentExtBuiltinVoiceModels)(nil)

// agentExtLocalStatuses reports every local model in the error phase:
// this host ships no sherpa-onnx runtime, so no local model can run
// or download here (the Bun headless addon-absent answer, and the
// same refusal voice.Service.Status makes).
func agentExtLocalStatuses() []AgentExtVoiceModelStatus {
	out := make([]AgentExtVoiceModelStatus, 0, len(agentExtLocalVoiceModelIDs))
	for _, id := range agentExtLocalVoiceModelIDs {
		message := agentExtRuntimeUnavailableText
		out = append(out, AgentExtVoiceModelStatus{
			ModelID: id,
			Phase:   "error",
			Message: &message,
		})
	}
	return out
}

// Snapshot answers {modelId from preferences, local statuses}.
func (s *agentExtBuiltinVoiceModels) Snapshot(_ context.Context) (AgentExtVoiceModelSnapshot, error) {
	return AgentExtVoiceModelSnapshot{
		ModelID: s.prefs.Load().ModelID,
		Models:  agentExtLocalStatuses(),
	}, nil
}

// Change applies one host-voice-model action and answers the fresh
// snapshot. select persists the preference; remove deletes the model
// directory under runtimes/; download and cancel have no producer on
// this host (no downloader, nothing in flight) and answer the honest
// snapshot unchanged.
func (s *agentExtBuiltinVoiceModels) Change(_ context.Context, action, modelID string) (AgentExtVoiceModelSnapshot, error) {
	switch action {
	case "select":
		if err := s.prefs.SetModelID(modelID); err != nil {
			return AgentExtVoiceModelSnapshot{}, err
		}
	case "remove":
		dir, ok := agentExtVoiceModelDirs[modelID]
		if !ok {
			return AgentExtVoiceModelSnapshot{}, errInvalid("invalid voice model")
		}
		if err := os.RemoveAll(filepath.Join(s.dir, "runtimes", dir)); err != nil {
			return AgentExtVoiceModelSnapshot{}, err
		}
	case "download", "cancel":
		// No model downloader on this host: Bun-without-runtime
		// answers the error-phase snapshot, and cancel with nothing
		// in flight returns the current status. Both are pure
		// snapshots here.
	default:
		return AgentExtVoiceModelSnapshot{}, errInvalid("Request failed.")
	}
	return s.Snapshot(context.Background())
}

// voiceModelSettings serves POST /v1/admin/host/voice-model {} ->
// snapshot.
func (s *agentExtService) voiceModelSettings(ctx context.Context, req Request) (Result, error) {
	if err := agentExtClaimCheck(req, HostVoiceModelCapability, hostVoiceModelUnsupportedText); err != nil {
		return Result{}, err
	}
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	snapshot, err := s.models.Snapshot(ctx)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: snapshot}, nil
}

// voiceModelChange serves POST /v1/admin/host/voice-model/change
// {action, modelId} -> snapshot. An unparseable change answers the
// Bun 400 request-failed text.
func (s *agentExtService) voiceModelChange(ctx context.Context, req Request) (Result, error) {
	if err := agentExtClaimCheck(req, HostVoiceModelCapability, hostVoiceModelUnsupportedText); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "action", "modelId")
	if err != nil {
		return Result{}, err
	}
	action, err := decodeRawString(raw, "action")
	if err != nil {
		return Result{}, errInvalid("Request failed.")
	}
	modelID, err := decodeRawString(raw, "modelId")
	if err != nil {
		return Result{}, errInvalid("Request failed.")
	}
	switch action {
	case "select", "download", "cancel", "remove":
	default:
		return Result{}, errInvalid("Request failed.")
	}
	if !IsAgentExtLocalVoiceModelID(modelID) {
		return Result{}, errInvalid("Request failed.")
	}
	snapshot, err := s.models.Change(ctx, action, modelID)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: snapshot}, nil
}

// ======================================================================
// sidebar-folder-pins-v1 (wrap the extras sidebar-pins routes)
// ======================================================================

// agentExtFolderPinsClaimed reports whether the peer may see/write
// folderItems (a nil capability list — local socket, tests — passes,
// the house pattern; a bridged peer must claim the capability).
func agentExtFolderPinsClaimed(req Request) bool {
	if req.Peer.Capabilities == nil {
		return true
	}
	return hasPeerCapability(req, SidebarFolderPinsCapability)
}

// agentExtStripFolderItemsBody removes the folderItems key from a
// pins set/seed body (a peer without the capability cannot write
// folder pins; the extras store then keeps the stored folderItems).
// A malformed body passes through for the handler to reject.
func agentExtStripFolderItemsBody(body json.RawMessage) json.RawMessage {
	if len(body) == 0 {
		return body
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return body
	}
	if _, present := raw["folderItems"]; !present {
		return body
	}
	delete(raw, "folderItems")
	out, err := json.Marshal(raw)
	if err != nil {
		return body
	}
	return out
}

// agentExtStripFolderItemsValue removes folderItems from a pins
// snapshot value (peerSidebarPins without the capability).
func agentExtStripFolderItemsValue(body any) any {
	decoded, ok := decodeJSONObject(body)
	if !ok {
		return body
	}
	delete(decoded, "folderItems")
	return decoded
}

// agentExtWrapSidebarPinsLocked wraps the extras sidebar-pins handlers
// with the folder-pins peer gate and reports whether any route was
// found. The caller holds r.mu. Call WithAgentExt after
// AddAdminRoutes: without the extras routes there is nothing to wrap
// and the capability stays unannounced.
func (r *Router) agentExtWrapSidebarPinsLocked() bool {
	found := false
	for i := range r.routes {
		switch r.routes[i].Pattern {
		case "/v1/sidebar-pins", "/v1/sidebar-pins/set", "/v1/sidebar-pins/seed":
		default:
			continue
		}
		if r.routes[i].Handler == nil {
			continue
		}
		found = true
		inner := r.routes[i].Handler
		r.routes[i].Handler = func(ctx context.Context, req Request) (Result, error) {
			if agentExtFolderPinsClaimed(req) {
				return inner(ctx, req)
			}
			innerReq := req
			innerReq.Body = agentExtStripFolderItemsBody(req.Body)
			res, err := inner(ctx, innerReq)
			if err == nil && res.Status < 400 {
				res.Body = agentExtStripFolderItemsValue(res.Body)
			}
			return res, err
		}
	}
	return found
}

// ======================================================================
// Route-less projections: agent-background-work-v1, agent-plan-steps-v1,
// agent-error-link-v1
// ======================================================================

// agentExtCapsHas reports whether capabilities claims name.
func agentExtCapsHas(capabilities []string, name string) bool {
	for _, claimed := range capabilities {
		if claimed == name {
			return true
		}
	}
	return false
}

// agentExtIdentifierValue mirrors isIdentifier (non-empty, at most
// 128 UTF-16 units) over a decoded JSON value.
func agentExtIdentifierValue(value any) bool {
	text, ok := value.(string)
	return ok && text != "" && utf16Len(text) <= 128
}

// agentExtFiniteNumber mirrors isNumber + Number.isFinite.
func agentExtFiniteNumber(value any) bool {
	switch n := value.(type) {
	case float64:
		return !math.IsNaN(n) && !math.IsInf(n, 0)
	case float32:
		f := float64(n)
		return !math.IsNaN(f) && !math.IsInf(f, 0)
	case int:
		return true
	case int64:
		return true
	case json.Number:
		_, err := n.Float64()
		return err == nil
	}
	return false
}

// agentExtIntValue reads an integral JSON number.
func agentExtIntValue(value any) (int, bool) {
	switch n := value.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
			return 0, false
		}
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	}
	return 0, false
}

// agentExtValidBackgroundEntry is isV1Entry of
// agent-background-work-v1.ts.
func agentExtValidBackgroundEntry(entry map[string]any) bool {
	if !agentExtIdentifierValue(entry["botId"]) {
		return false
	}
	taskID, present := entry["taskId"]
	if !present || (taskID != nil && !agentExtIdentifierValue(taskID)) {
		return false
	}
	return agentExtFiniteNumber(entry["since"])
}

// agentExtValidPlanStepEntry is isV1Entry of agent-plan-steps-v1.ts
// (CONVERSATION_PLAN_STEP_LIMIT = 100).
func agentExtValidPlanStepEntry(entry map[string]any) bool {
	if !agentExtIdentifierValue(entry["botId"]) || !agentExtIdentifierValue(entry["turnId"]) {
		return false
	}
	current, okCurrent := agentExtIntValue(entry["current"])
	total, okTotal := agentExtIntValue(entry["total"])
	if !okCurrent || !okTotal {
		return false
	}
	return current >= 1 && current <= 100 && total >= 1 && total <= 100 && current <= total
}

// agentExtPickSnapshotEntries mirrors v1Entries: pick ENTRY_KEYS from
// each record entry (non-record entries pass through), then in
// sending mode filter to valid entries. A present non-array value is
// an error, exactly like the codec throw.
func agentExtPickSnapshotEntries(raw any, keys []string, valid func(map[string]any) bool, sending bool, errText string) (any, error) {
	list, ok := raw.([]any)
	if !ok {
		return nil, errInvalid(errText)
	}
	out := make([]any, 0, len(list))
	for _, entry := range list {
		record, isRecord := entry.(map[string]any)
		if !isRecord {
			if sending {
				continue
			}
			out = append(out, entry)
			continue
		}
		picked := make(map[string]any, len(keys))
		for _, key := range keys {
			if value, present := record[key]; present {
				picked[key] = value
			}
		}
		if sending && !valid(picked) {
			continue
		}
		out = append(out, picked)
	}
	return out, nil
}

// agentExtSnapshotFieldEntries applies one snapshot side projection:
// projected must be a runtime-snapshot record and source.snapshot
// must carry field; returns a copy of projected with the projected
// entries in snapshot[field]. Non-matching shapes pass through
// untouched (the codec identity branches).
func agentExtSnapshotFieldEntries(projected, source any, field string, keys []string, valid func(map[string]any) bool, sending bool, errText string) (any, error) {
	projectedRecord, ok := projected.(map[string]any)
	if !ok || projectedRecord["type"] != "runtime-snapshot" {
		return projected, nil
	}
	sourceRecord, ok := source.(map[string]any)
	if !ok {
		return projected, nil
	}
	projectedSnapshot, ok := projectedRecord["snapshot"].(map[string]any)
	if !ok {
		return projected, nil
	}
	sourceSnapshot, ok := sourceRecord["snapshot"].(map[string]any)
	if !ok {
		return projected, nil
	}
	raw, present := sourceSnapshot[field]
	if !present {
		return projected, nil
	}
	entries, err := agentExtPickSnapshotEntries(raw, keys, valid, sending, errText)
	if err != nil {
		return nil, err
	}
	outSnapshot := make(map[string]any, len(projectedSnapshot)+1)
	for key, value := range projectedSnapshot {
		outSnapshot[key] = value
	}
	outSnapshot[field] = entries
	out := make(map[string]any, len(projectedRecord)+1)
	for key, value := range projectedRecord {
		out[key] = value
	}
	out["snapshot"] = outSnapshot
	return out, nil
}

// AgentExtWithRuntimeSnapshotBackgroundWork mirrors
// withRuntimeSnapshotBackgroundWork: copies backgroundWork from the
// source snapshot onto the projected runtime-snapshot, picking
// {botId, taskId, since} per entry (sending mode also drops invalid
// entries). Inputs are never mutated. The capability stays
// unannounced until a runtime-snapshot producer exists on this host.
func AgentExtWithRuntimeSnapshotBackgroundWork(projected, source any, sending bool) (any, error) {
	return agentExtSnapshotFieldEntries(projected, source, "backgroundWork",
		[]string{"botId", "taskId", "since"}, agentExtValidBackgroundEntry, sending,
		"Invalid background work.")
}

// AgentExtWithRuntimeSnapshotBackgroundWorkForPeer is the encode-side
// projection: a peer that did not claim agent-background-work-v1
// receives the projected value unchanged (sending mode).
func AgentExtWithRuntimeSnapshotBackgroundWorkForPeer(projected, source any, capabilities []string) (any, error) {
	if capabilities != nil && !agentExtCapsHas(capabilities, AgentExtBackgroundWorkCapability) {
		return projected, nil
	}
	return AgentExtWithRuntimeSnapshotBackgroundWork(projected, source, true)
}

// AgentExtWithRuntimeSnapshotPlanSteps mirrors
// withRuntimeSnapshotPlanSteps: copies planSteps from the source
// snapshot, picking {botId, turnId, current, total} per entry
// (sending mode also drops invalid entries). Unannounced until a
// runtime-snapshot producer exists on this host.
func AgentExtWithRuntimeSnapshotPlanSteps(projected, source any, sending bool) (any, error) {
	return agentExtSnapshotFieldEntries(projected, source, "planSteps",
		[]string{"botId", "turnId", "current", "total"}, agentExtValidPlanStepEntry, sending,
		"Invalid plan steps.")
}

// AgentExtWithRuntimeSnapshotPlanStepsForPeer is the encode-side
// projection for agent-plan-steps-v1.
func AgentExtWithRuntimeSnapshotPlanStepsForPeer(projected, source any, capabilities []string) (any, error) {
	if capabilities != nil && !agentExtCapsHas(capabilities, AgentExtPlanStepsCapability) {
		return projected, nil
	}
	return AgentExtWithRuntimeSnapshotPlanSteps(projected, source, true)
}

// agentExtErrorLinkMaxUTF16 is MAX_ERROR_LINK_LENGTH
// (agent-error-link-v1.ts).
const agentExtErrorLinkMaxUTF16 = 8192

// IsValidAgentExtErrorLink mirrors isAgentErrorLink: a string of at
// most 8192 UTF-16 units that parses as an https URL.
func IsValidAgentExtErrorLink(value string) bool {
	if value == "" || utf16Len(value) > agentExtErrorLinkMaxUTF16 {
		return false
	}
	parsed, err := url.Parse(value)
	return err == nil && parsed.Scheme == "https" && parsed.Host != ""
}

// AgentExtWithErrorLink mirrors withAgentErrorLink: on an error
// event, copy a valid source link onto the projected event. In
// sending mode an invalid link drops silently; otherwise it is an
// error (the Bun throw). Inputs are never mutated. Unannounced until
// an error producer carries a link on this host.
func AgentExtWithErrorLink(projected, source any, sending bool) (any, error) {
	projectedRecord, ok := projected.(map[string]any)
	if !ok || projectedRecord["type"] != "error" {
		return projected, nil
	}
	sourceRecord, ok := source.(map[string]any)
	if !ok {
		return projected, nil
	}
	link, present := sourceRecord["link"]
	if !present {
		return projected, nil
	}
	if text, isString := link.(string); isString && IsValidAgentExtErrorLink(text) {
		out := make(map[string]any, len(projectedRecord)+1)
		for key, value := range projectedRecord {
			out[key] = value
		}
		out["link"] = text
		return out, nil
	}
	if sending {
		return projected, nil
	}
	return nil, errInvalid("Invalid agent error link.")
}

// AgentExtWithErrorLinkForPeer is the encode-side projection for
// agent-error-link-v1 (sending mode for claiming peers).
func AgentExtWithErrorLinkForPeer(projected, source any, capabilities []string) (any, error) {
	if capabilities != nil && !agentExtCapsHas(capabilities, AgentExtErrorLinkCapability) {
		return projected, nil
	}
	return AgentExtWithErrorLink(projected, source, true)
}

// ======================================================================
// agent-create-operation-v1: decoder + idempotency registry seam
// ======================================================================

// agentExtUUIDv4Pattern is UUID_V4_PATTERN (validation.ts).
var agentExtUUIDv4Pattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// IsAgentExtUUIDv4 reports whether value is a UUID v4 string.
func IsAgentExtUUIDv4(value string) bool {
	return agentExtUUIDv4Pattern.MatchString(value)
}

// DecodeAgentExtCreateOperation mirrors decodeAgentCreateOperation:
// an absent operationId decodes as ("", false); a present one must
// be a UUID v4 string or it is a 400.
func DecodeAgentExtCreateOperation(body json.RawMessage) (string, bool, error) {
	if len(body) == 0 {
		return "", false, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return "", false, nil
	}
	encoded, present := raw["operationId"]
	if !present {
		return "", false, nil
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil || !IsAgentExtUUIDv4(value) {
		return "", false, errInvalid("Invalid operation id.")
	}
	return value, true, nil
}

// ErrAgentExtCreateOperationFailed marks a create operation whose
// owner failed: waiting duplicates answer it and may retry the
// creation as a fresh owner (the Bun failed() release).
var ErrAgentExtCreateOperationFailed = errors.New("agent_ext: agent create operation failed")

type agentExtCreatePending struct {
	done    chan struct{}
	agentID string
	failed  bool
}

// AgentExtCreateOperationRegistry is the in-process half of the Bun
// createOperation dedupe (#pendingAgentCreates + mailbox receipt):
// the first caller for a (sender, operationId) key owns the creation,
// concurrent duplicates wait on the handle, and later duplicates
// replay the committed agent id. Commitment is in-process only —
// the durable receipt belongs to the future creation store (Bun:
// mailbox.receiptForKey inside the retry window).
type AgentExtCreateOperationRegistry struct {
	mu        sync.Mutex
	pending   map[string]*agentExtCreatePending
	committed map[string]string
}

// NewAgentExtCreateOperationRegistry builds an empty registry.
func NewAgentExtCreateOperationRegistry() *AgentExtCreateOperationRegistry {
	return &AgentExtCreateOperationRegistry{
		pending:   map[string]*agentExtCreatePending{},
		committed: map[string]string{},
	}
}

// agentExtCreateOperationKey is agentCreateKey: sha256 hex of the
// JSON pair [senderId|null, operationId].
func agentExtCreateOperationKey(senderID, operationID string) string {
	var sender any
	if senderID != "" {
		sender = senderID
	}
	encoded, _ := json.Marshal([]any{sender, operationID})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// AgentExtCreateOperation is one caller's handle on a create
// operation. The owner (duplicate=false from Begin) must call
// Complete or Fail exactly once; waiters call Wait.
type AgentExtCreateOperation struct {
	registry *AgentExtCreateOperationRegistry
	key      string
	entry    *agentExtCreatePending
	owner    bool
}

// Begin claims (senderID, operationID) for creation. It returns a
// committed agent id (duplicate=true, handle nil) when the operation
// already created an agent, a waiter handle (duplicate=true) when
// another caller owns it in flight, or the owner handle
// (duplicate=false). An empty operationId is a no-op claim (nil
// handle, duplicate=false): callers without an operation proceed
// unguarded, exactly like the Bun operation-less create.
func (r *AgentExtCreateOperationRegistry) Begin(senderID, operationID string) (*AgentExtCreateOperation, string, bool) {
	if operationID == "" {
		return nil, "", false
	}
	key := agentExtCreateOperationKey(senderID, operationID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if agentID, ok := r.committed[key]; ok {
		return nil, agentID, true
	}
	if entry, ok := r.pending[key]; ok {
		return &AgentExtCreateOperation{registry: r, key: key, entry: entry}, "", true
	}
	entry := &agentExtCreatePending{done: make(chan struct{})}
	r.pending[key] = entry
	return &AgentExtCreateOperation{registry: r, key: key, entry: entry, owner: true}, "", false
}

// Wait blocks a duplicate caller until the owner completes or fails
// (or ctx ends): it answers the created agent id, or
// ErrAgentExtCreateOperationFailed when the owner failed.
func (op *AgentExtCreateOperation) Wait(ctx context.Context) (string, error) {
	if op == nil || op.entry == nil {
		return "", ErrAgentExtCreateOperationFailed
	}
	select {
	case <-op.entry.done:
		if op.entry.failed {
			return "", ErrAgentExtCreateOperationFailed
		}
		return op.entry.agentID, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Complete commits the created agent id and releases waiters
// (owner only; a no-op for waiters, nil handles, and repeat calls).
func (op *AgentExtCreateOperation) Complete(agentID string) {
	if op == nil || !op.owner || op.entry == nil {
		return
	}
	r := op.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	if current, ok := r.pending[op.key]; !ok || current != op.entry {
		return
	}
	op.entry.agentID = agentID
	r.committed[op.key] = agentID
	delete(r.pending, op.key)
	close(op.entry.done)
}

// Fail releases the claim without committing (owner only): waiters
// answer ErrAgentExtCreateOperationFailed and a later Begin may own
// a fresh attempt. Repeat calls are no-ops.
func (op *AgentExtCreateOperation) Fail() {
	if op == nil || !op.owner || op.entry == nil {
		return
	}
	r := op.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	if current, ok := r.pending[op.key]; !ok || current != op.entry {
		return
	}
	op.entry.failed = true
	delete(r.pending, op.key)
	close(op.entry.done)
}
