package connectors

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// WhatsApp Agent connector — whatsapp-agent-connector-v1: the three
// admin routes over the WhatsApp Cloud API "Agent" platform (a Bearer
// API token per connection, polled over GET /agent/v1/updates), NOT
// over the linked-number whatsmeow engine (whatsapp_engine.go,
// platform "whatsapp", QR pairing). The two platforms share only the
// MessagingConnection wire shape; routing a token connect through the
// whatsmeow engine would fabricate a producer Bun does not have.
//
// Pinned contract (fork Deivisan/openbot @ 5221b9a222,
// packages/contracts/src/team-protocol/whatsapp-agent-connector-v1.ts):
//
//   - overview:   POST /v1/admin/connectors/whatsapp-agent/overview
//     empty body -> {connections: [connection]} (connection shape is
//     the connectors-v1 MessagingConnection with platform pinned to
//     "whatsapp-agent").
//   - connect:    POST .../connect {token: string(2048),
//     agentId: identifier, replaceWorkspaceId?: identifier|null}
//     -> {workspaceId}.
//   - disconnect: POST .../disconnect {workspaceId} -> {}.
//
// Bun producers mirrored here (src/backend/messaging/
// messaging-service.ts:542-649, src/main/team-api/
// route-whatsapp-agent-connector.ts, src/main/ipc/
// messaging-inputs.ts:121-133, packages/contracts/src/
// ipc-messaging.ts:371,387-393):
//
//   - Connect requires the runtime/driver first (else the honest
//     unsupported failure), then an existing agent (its trimmed name,
//     capped at 256 UTF-16 units, becomes workspaceName/chatTitle,
//     empty -> "WhatsApp"). The target workspace is the workspace of
//     an existing connection holding the same token, else the
//     replaceWorkspaceId connection when it exists, else
//     "wa-" + sha256(token) hex [:24]. At most 5 other connections
//     may exist (WHATSAPP_AGENT_LIMIT). The token is probed with
//     updates(null, 0) BEFORE anything is saved: a refused token
//     (invalid_token class) and an unreachable API are distinct
//     honest failures, and a failed probe leaves any previous
//     connection untouched (Bun stops it first and restarts it on
//     error; with no live transport here the net state is the same).
//     The poll offset seeds from the probe page, or from the earlier
//     record when the token is unchanged; the earlier owner id is
//     preserved. Credentials seal under the Bun value keys
//     (whatsappAgentToken/whatsappAgentWorkspaceId/chatTitle/
//     whatsappAgentOffset/whatsappAgentOwnerId) in the existing
//     MessagingCredentialStore (openbot-messaging-credentials-v1.json).
//   - Disconnect clears the credentials and drops the connection;
//     the overview then omits it (Bun keeps a disabled row whose
//     credentials are missing, which #overview filters out — same
//     observable answer). Unknown workspaces answer the Bun
//     whatsappNotConnected text as 404.
//   - Overview lists stored connections with saved credentials;
//     state is the live state when a transport reports one, else the
//     stored last-error state, else "connecting" (Bun #summary).
//     This host has no WhatsApp Agent polling transport yet, so the
//     honest state after a connect/restore is "connecting" — never
//     a fabricated "connected". An empty overview is 200
//     {connections: []}, never a 500.
//
// Go differences, all deliberate:
//
//   - orchestratorAgentId and workspaceName ride the credential
//     values (Bun keeps them on the connections row; the Go host's
//     durable connections table is the Registry's, and this platform
//     is not a connectors-v1 ValidPlatform). The Bun row keys are
//     kept verbatim so a Bun-written credential record restores here.
//   - The token is kept in memory for the same-token comparison
//     (like Registry.tokens for Slack) and sealed in the credential
//     store; it is never logged, never returned by a route, and a
//     driver error is logged only by its mapped class, never raw.
//   - Announcement: this file announces nothing. Routes are served
//     only once the coordinator appends WhatsAppAgentRoutes (or
//     calls WithWhatsAppAgent) and adds the manifest def in teamapi;
//     announcing whatsapp-agent-connector-v1 before a real polling
//     transport producer exists would advertise message delivery
//     this host cannot do. The exact wiring lines are in
//     docs/lanes/whatsapp_agent.md.

const (
	// CapabilityWhatsAppAgent is the whatsapp-agent-connector-v1
	// capability name (route-table label; not announced by this file).
	CapabilityWhatsAppAgent = "whatsapp-agent-connector-v1"

	// PlatformWhatsAppAgent is the messaging platform string the
	// contract pins (oneOf "whatsapp-agent"). It is deliberately not
	// added to ValidPlatform: that gate is connectors-v1's
	// slack/discord/telegram set.
	PlatformWhatsAppAgent Platform = "whatsapp-agent"

	// whatsappAgentMaxConnections is WHATSAPP_AGENT_LIMIT (ipc-messaging.ts:371).
	whatsappAgentMaxConnections = 5

	// whatsappAgentCredentialKey is the credential-store key prefix
	// (messagingConnectionID shape: "<platform>:<workspaceId>").
	whatsappAgentCredentialKey = "whatsappAgentToken"
)

// Bun user-facing texts (packages/i18n/src/messages/en/error/
// messaging.ts, verbatim).
const (
	whatsappAgentUnsupportedText = "This computer cannot connect a WhatsApp agent."
	whatsappAgentMissingText     = "This agent does not exist now. Pick another agent."
	whatsappAgentRefusedText     = "WhatsApp did not accept this API key. Copy the key again from WhatsApp → Settings → Agents, or make a new key."
	whatsappAgentUnreachableText = "OpenBot cannot reach WhatsApp now. Check the internet connection, and try again."
	whatsappAgentLimitText       = "WhatsApp allows up to 5 agents. Disconnect one here, then connect the new key."
)

// ErrWhatsAppAgentTokenRefused marks a probe failure where WhatsApp
// refused the token (Bun MessagingConnectionError "invalid_token").
// Driver implementations wrap it (errors.Is) so Connect can answer
// the token-refused text instead of the unreachable one.
var ErrWhatsAppAgentTokenRefused = errors.New("whatsapp-agent token refused")

// WhatsAppAgentProbeFace is the driver seam: it validates a token the
// way Bun's first updates(null, 0) poll does and reports the poll
// offset to seed from (nil when the API answered 204 / no page).
// Implementations return an error wrapping
// ErrWhatsAppAgentTokenRefused for a refused token; any other error
// reads as unreachable. The token rides only the Authorization
// header of the probe call; implementations must never log it.
type WhatsAppAgentProbeFace interface {
	Probe(ctx context.Context, token string) (nextOffset *int64, err error)
}

// WhatsAppAgentOptions are the service seams. Driver is required for
// Connect (nil answers the Bun unsupported failure); AgentName is
// required to resolve the orchestrator agent (nil answers the same
// unsupported failure, like a host with no agent list wired).
// Credentials nil means memory-only: a restart drops every agent
// connection.
type WhatsAppAgentOptions struct {
	// Driver probes tokens before a connect saves anything.
	Driver WhatsAppAgentProbeFace
	// Credentials persists the sealed connection records.
	Credentials MessagingCredentialStore
	// AgentName resolves an agent id to its display name; ok=false
	// is the Bun agent-missing failure.
	AgentName func(ctx context.Context, agentID string) (name string, ok bool)
	// Logf logs best-effort failures by mapped class only (never a
	// token, never a raw driver error). Nil means silent.
	Logf func(format string, args ...any)
}

// whatsappAgentConn is one stored WhatsApp Agent connection. Guarded
// by WhatsAppAgentService.mu. The token is held for the same-token
// comparison and the probe; it never leaves the process except into
// the sealed credential store and the probe's Authorization header.
type whatsappAgentConn struct {
	workspaceID    string
	workspaceName  string
	orchestratorID string
	enabled        bool
	state          string // stored/last state; "" reads as "connecting"
	token          string
	offset         *int64
	ownerID        string
}

// WhatsAppAgentService owns the whatsapp-agent connections: the
// overview projection, connect (probe -> seal -> store), disconnect,
// and the boot restore from the credential store. A nil receiver
// answers the honest empty shapes (empty overview, unsupported
// connect, not-found disconnect) so routes wired before the service
// never crash. Contexts are never stored on the service.
type WhatsAppAgentService struct {
	driver      WhatsAppAgentProbeFace
	credentials MessagingCredentialStore
	agentName   func(ctx context.Context, agentID string) (string, bool)
	logf        func(format string, args ...any)

	mu    sync.Mutex
	conns map[string]*whatsappAgentConn
}

// NewWhatsAppAgentService builds the service over opts.
func NewWhatsAppAgentService(opts WhatsAppAgentOptions) *WhatsAppAgentService {
	return &WhatsAppAgentService{
		driver:      opts.Driver,
		credentials: opts.Credentials,
		agentName:   opts.AgentName,
		logf:        opts.Logf,
		conns:       map[string]*whatsappAgentConn{},
	}
}

func (s *WhatsAppAgentService) logf2(format string, args ...any) {
	if s != nil && s.logf != nil {
		s.logf(format, args...)
	}
}

// whatsappAgentWorkspaceID derives the workspace id for a token
// (Bun whatsAppAgentWorkspaceId: "wa-" + sha256 hex [:24]).
func whatsappAgentWorkspaceID(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "wa-" + hex.EncodeToString(sum[:])[:24]
}

// parseWhatsAppAgentToken mirrors parseWhatsAppAgentToken
// (ipc-messaging.ts:389-393): trim, then 16-2048 printable ASCII
// (\x21-\x7e — no spaces inside). "" means invalid.
func parseWhatsAppAgentToken(value string) string {
	token := strings.TrimSpace(value)
	if len(token) < 16 || len(token) > 2048 {
		return ""
	}
	for i := 0; i < len(token); i++ {
		if token[i] < 0x21 || token[i] > 0x7e {
			return ""
		}
	}
	return token
}

// whatsappAgentSameToken compares tokens in constant time for equal
// lengths (the secrets-in-memory hygiene the security skill asks
// for; the comparison is local, never a remote oracle).
func whatsappAgentSameToken(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// WhatsAppAgentOverview is the overview response shape.
type WhatsAppAgentOverview struct {
	Connections []MessagingConnection `json:"connections"`
}

// Overview returns the stored connections that still hold saved
// credentials (Bun #overview filters credentials.status ===
// "missing"). Sorted by workspace id for a deterministic answer.
// A nil service or an empty store answers {connections: []} — not
// connected is a state, never an error.
func (s *WhatsAppAgentService) Overview() WhatsAppAgentOverview {
	out := WhatsAppAgentOverview{Connections: []MessagingConnection{}}
	if s == nil {
		return out
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.conns))
	for id, conn := range s.conns {
		if conn.token == "" {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		conn := s.conns[id]
		state := conn.state
		switch {
		case !conn.enabled:
			state = "paused"
		case state == "":
			state = "connecting"
		}
		var orchestrator *string
		if conn.orchestratorID != "" {
			orchestrator = &conn.orchestratorID
		}
		out.Connections = append(out.Connections, MessagingConnection{
			WorkspaceID:         conn.workspaceID,
			Platform:            PlatformWhatsAppAgent,
			Enabled:             conn.enabled,
			State:               state,
			WorkspaceName:       conn.workspaceName,
			MissingScopes:       []string{},
			Credentials:         "saved",
			OrchestratorAgentID: orchestrator,
		})
	}
	return out
}

// Load restores connections from the credential store (Bun records
// included: any record carrying whatsappAgentToken +
// whatsappAgentWorkspaceId). Restored connections are enabled and
// read "connecting" until a transport reports otherwise — the honest
// pre-poll state. A record that does not decode is skipped and the
// first such failure is returned alongside the readable ones, like
// Registry.Load. With no credential store this is a no-op. The token
// is never logged.
func (s *WhatsAppAgentService) Load(ctx context.Context) error {
	if s == nil || s.credentials == nil {
		return nil
	}
	stored, err := s.credentials.LoadCredentials(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, values := range stored {
		token := values[whatsappAgentCredentialKey]
		workspaceID := values["whatsappAgentWorkspaceId"]
		if token == "" || workspaceID == "" {
			continue
		}
		name := values["chatTitle"]
		if name == "" {
			name = values["workspaceName"]
		}
		conn := &whatsappAgentConn{
			workspaceID:    workspaceID,
			workspaceName:  name,
			orchestratorID: values["orchestratorAgentId"],
			enabled:        true,
			token:          token,
			ownerID:        values["whatsappAgentOwnerId"],
		}
		if raw := values["whatsappAgentOffset"]; raw != "" {
			if n, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
				conn.offset = &n
			}
		}
		s.conns[workspaceID] = conn
	}
	return err
}

// Connect validates and stores one WhatsApp Agent connection,
// mirroring connectWhatsAppAgent + #linkWhatsAppAgent: driver and
// agent lookup first (honest unsupported / agent-missing), target
// workspace (same token, else replace, else token hash), the
// 5-connection limit over the *other* connections, then the probe.
// Only a successful probe seals credentials and moves memory state,
// so a refused or unreachable probe changes nothing. The returned
// workspace id is the contract's connect answer.
func (s *WhatsAppAgentService) Connect(ctx context.Context, token, agentID string, replaceWorkspaceID *string) (string, error) {
	if s == nil || s.driver == nil || s.agentName == nil {
		return "", errUnsupported(whatsappAgentUnsupportedText)
	}
	token = parseWhatsAppAgentToken(token)
	if token == "" {
		return "", errInvalid(whatsappAgentRefusedText)
	}
	name, ok := s.agentName(ctx, agentID)
	if !ok {
		return "", errInvalid(whatsappAgentMissingText)
	}

	s.mu.Lock()
	// Target workspace: same token wins, then an existing replace
	// workspace, else the token hash (Bun #whatsAppAgentTarget).
	target := ""
	sameToken := false
	for _, conn := range s.conns {
		if conn.token != "" && whatsappAgentSameToken(conn.token, token) {
			sameToken = true
			target = conn.workspaceID
			break
		}
	}
	if target == "" && replaceWorkspaceID != nil && *replaceWorkspaceID != "" {
		if _, exists := s.conns[*replaceWorkspaceID]; exists {
			target = *replaceWorkspaceID
		}
	}
	if target == "" {
		target = whatsappAgentWorkspaceID(token)
	}
	active := 0
	for id, conn := range s.conns {
		if id != target && conn.token != "" {
			active++
		}
	}
	earlier := s.conns[target]
	s.mu.Unlock()
	if active >= whatsappAgentMaxConnections {
		return "", errInvalid(whatsappAgentLimitText)
	}
	// Earlier offset/owner: the in-memory record wins, then a stored
	// record the boot Load has not adopted (defense in depth; Load
	// is the coordinator's boot call).
	var earlierOffset *int64
	var earlierOwner string
	if earlier != nil {
		earlierOffset, earlierOwner = earlier.offset, earlier.ownerID
	}
	if s.credentials != nil {
		if stored, serr := s.credentials.LoadCredentials(ctx); serr == nil {
			if values := stored[messagingConnectionID(PlatformWhatsAppAgent, target)]; values != nil {
				if earlier == nil {
					if raw := values["whatsappAgentOffset"]; raw != "" {
						if n, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
							earlierOffset = &n
						}
					}
					earlierOwner = values["whatsappAgentOwnerId"]
				}
			}
		}
	}

	nextOffset, err := s.driver.Probe(ctx, token)
	if err != nil {
		// Log the mapped class only: a driver error may embed the
		// request (and with it, in a careless implementation, the
		// token) — the raw error never reaches a log line here.
		if errors.Is(err, ErrWhatsAppAgentTokenRefused) {
			s.logf2("connectors: whatsapp-agent probe refused token for agent=%s", agentID)
			return "", errInvalid(whatsappAgentRefusedText)
		}
		s.logf2("connectors: whatsapp-agent probe unreachable for agent=%s", agentID)
		return "", errUnsupported(whatsappAgentUnreachableText)
	}
	workspaceName := truncateUTF16(strings.TrimSpace(name), 256)
	if workspaceName == "" {
		workspaceName = "WhatsApp"
	}
	offset := nextOffset
	if offset == nil && sameToken {
		offset = earlierOffset
	}
	values := map[string]string{
		whatsappAgentCredentialKey: token,
		"whatsappAgentWorkspaceId": target,
		"chatTitle":                workspaceName,
		"workspaceName":            workspaceName,
		"orchestratorAgentId":      agentID,
	}
	if offset != nil {
		values["whatsappAgentOffset"] = strconv.FormatInt(*offset, 10)
	}
	if earlierOwner != "" {
		values["whatsappAgentOwnerId"] = earlierOwner
	}
	if s.credentials != nil {
		if err := s.credentials.SaveCredentials(ctx, messagingConnectionID(PlatformWhatsAppAgent, target), values); err != nil {
			return "", errHost("messaging credential store failed: " + err.Error())
		}
	}

	s.mu.Lock()
	s.conns[target] = &whatsappAgentConn{
		workspaceID:    target,
		workspaceName:  workspaceName,
		orchestratorID: agentID,
		enabled:        true,
		state:          "connecting",
		token:          token,
		offset:         offset,
		ownerID:        earlierOwner,
	}
	s.mu.Unlock()
	return target, nil
}

// Disconnect drops one connection: the sealed credentials go first
// (a store failure aborts with the honest 500 and keeps the in-memory
// connection, like Registry.Disconnect), then the memory record —
// token included — is dropped. Unknown workspaces answer the Bun
// whatsappNotConnected text as 404.
func (s *WhatsAppAgentService) Disconnect(ctx context.Context, workspaceID string) error {
	if s == nil {
		return errNotFound(whatsappNotConnectedText)
	}
	s.mu.Lock()
	_, ok := s.conns[workspaceID]
	s.mu.Unlock()
	if !ok {
		return errNotFound(whatsappNotConnectedText)
	}
	if s.credentials != nil {
		if err := s.credentials.DeleteCredentials(ctx, messagingConnectionID(PlatformWhatsAppAgent, workspaceID)); err != nil {
			return errHost("messaging credential store failed: " + err.Error())
		}
	}
	s.mu.Lock()
	delete(s.conns, workspaceID)
	s.mu.Unlock()
	return nil
}

// --- HTTP probe driver ----------------------------------------------

// whatsappAgentDefaultOrigin is WHATSAPP_AGENT_API_ORIGIN
// (whatsapp-agent-api.ts:9).
const whatsappAgentDefaultOrigin = "https://api.whatsapp.com"

// WhatsAppAgentHTTPProbe is the production WhatsAppAgentProbeFace:
// GET {origin}/agent/v1/updates?limit=100&timeout=0 with the Bearer
// token, mirroring WhatsAppAgentApi.updates(offset=null, 0) — the
// exact call Bun's connect probe makes (whatsapp-agent-api.ts:
// 136-169,287-297). A 204 answers no offset; a 200 page must carry
// next_offset. Refused-class answers (401, error code 190, or 400 +
// code 100 on this operation) wrap ErrWhatsAppAgentTokenRefused;
// everything else is a plain unreachable error. The request body and
// error envelope are never echoed into errors, and the token rides
// only the Authorization header. This probe validates a token; it is
// not the polling transport (see the file header).
type WhatsAppAgentHTTPProbe struct {
	Origin string
	HTTP   *http.Client
}

// NewWhatsAppAgentHTTPProbe builds the probe. An empty origin uses
// the WhatsApp API origin; a nil client uses a 15s timeout (Bun's
// poll grace on a 0s long-poll). The origin is host configuration,
// never user input.
func NewWhatsAppAgentHTTPProbe(origin string, client *http.Client) *WhatsAppAgentHTTPProbe {
	if origin == "" {
		origin = whatsappAgentDefaultOrigin
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &WhatsAppAgentHTTPProbe{Origin: strings.TrimRight(origin, "/"), HTTP: client}
}

// Probe implements WhatsAppAgentProbeFace.
func (p *WhatsAppAgentHTTPProbe) Probe(ctx context.Context, token string) (*int64, error) {
	endpoint := p.Origin + "/agent/v1/updates?limit=100&timeout=0"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("whatsapp-agent probe build: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("whatsapp-agent probe request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, whatsappAgentProbeHTTPError(resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("whatsapp-agent probe read: %w", err)
	}
	var page struct {
		NextOffset *int64 `json:"next_offset"`
	}
	if err := json.Unmarshal(raw, &page); err != nil || page.NextOffset == nil {
		return nil, errors.New("whatsapp-agent probe: malformed updates page")
	}
	return page.NextOffset, nil
}

// whatsappAgentProbeHTTPError maps an HTTP failure to the refused
// class Bun maps in apiFailure (whatsapp-agent-api.ts:288-296): 401,
// error code 190 (missing authorization), or 400 + code 100
// (invalid token) on the updates operation. The body is read only
// for the numeric error code and never surfaced.
func whatsappAgentProbeHTTPError(resp *http.Response) error {
	status := resp.StatusCode
	var code *int64
	if raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20)); err == nil {
		var envelope struct {
			Error struct {
				Code *int64 `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &envelope) == nil {
			code = envelope.Error.Code
		}
	}
	if status == http.StatusUnauthorized ||
		(code != nil && *code == 190) ||
		(status == http.StatusBadRequest && code != nil && *code == 100) {
		return fmt.Errorf("whatsapp-agent probe refused: %w", ErrWhatsAppAgentTokenRefused)
	}
	return fmt.Errorf("whatsapp-agent probe http %d", status)
}

// Compile-time seam check.
var _ WhatsAppAgentProbeFace = (*WhatsAppAgentHTTPProbe)(nil)

// --- Routes ----------------------------------------------------------

// WhatsAppAgentRoutes is the route table for
// whatsapp-agent-connector-v1 (all POST, Admin like Bun's
// requireAdmin). The Capability label names the capability for the
// guard; nothing here announces it — the manifest def is the
// coordinator's teamapi batch (see the file header). A nil service
// still serves the table: overview answers empty, connect answers
// unsupported, disconnect answers not-found.
func WhatsAppAgentRoutes(svc *WhatsAppAgentService) []teamapi.Route {
	return []teamapi.Route{
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp-agent/overview", Capability: CapabilityWhatsAppAgent, Handler: whatsappAgentOverview(svc), Admin: true},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp-agent/connect", Capability: CapabilityWhatsAppAgent, Handler: whatsappAgentConnect(svc), Admin: true},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp-agent/disconnect", Capability: CapabilityWhatsAppAgent, Handler: whatsappAgentDisconnect(svc), Admin: true},
	}
}

// WithWhatsAppAgent attaches the WhatsApp Agent routes to router and
// announces nothing: the capability manifest def lives in teamapi
// (the coordinator adds it, gated on a real probe driver plus the
// polling transport producer, in the same batch as the routes).
// It returns nil today to keep the []string announced-names shape of
// the teamapi With* attaches honest — the coordinator's daemon line
// logs the returned names, and an empty return must read as
// "routes served, capability not announced".
func WithWhatsAppAgent(router *teamapi.Router, svc *WhatsAppAgentService) []string {
	if router == nil {
		return nil
	}
	router.AddRoutes(WhatsAppAgentRoutes(svc))
	return nil
}

func whatsappAgentOverview(svc *WhatsAppAgentService) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		return ok(svc.Overview())
	}
}

func whatsappAgentConnect(svc *WhatsAppAgentService) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		tokenRaw, err := stringField(raw, "token", 2048)
		if err != nil {
			return teamapi.Result{}, err
		}
		token := parseWhatsAppAgentToken(tokenRaw)
		if token == "" {
			return teamapi.Result{}, errInvalid(whatsappAgentRefusedText)
		}
		agentID, err := stringField(raw, "agentId", 128)
		if err != nil {
			return teamapi.Result{}, err
		}
		if strings.TrimSpace(agentID) == "" {
			return teamapi.Result{}, errInvalid("request body must carry agentId")
		}
		replaceRaw, err := optionalStringField(raw, "replaceWorkspaceId", 128)
		if err != nil {
			return teamapi.Result{}, err
		}
		var replace *string
		if replaceRaw != "" {
			replace = &replaceRaw
		}
		workspaceID, err := svc.Connect(ctx, token, agentID, replace)
		if err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{"workspaceId": workspaceID})
	}
}

func whatsappAgentDisconnect(svc *WhatsAppAgentService) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := stringField(raw, "workspaceId", 128)
		if err != nil {
			return teamapi.Result{}, err
		}
		if strings.TrimSpace(workspaceID) == "" {
			return teamapi.Result{}, errInvalid("request body must carry workspaceId")
		}
		if err := svc.Disconnect(ctx, workspaceID); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}
