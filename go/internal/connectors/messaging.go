package connectors

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Platform is a messaging platform the connectors-v1 contract speaks.
// WhatsApp is not one of them: it has its own contract
// (whatsapp-connector-v1) and its own service in whatsapp.go.
type Platform string

const (
	PlatformSlack    Platform = "slack"
	PlatformDiscord  Platform = "discord"
	PlatformTelegram Platform = "telegram"
)

// ValidPlatform reports whether p is a connectors-v1 messaging platform.
func ValidPlatform(p string) bool {
	switch Platform(p) {
	case PlatformSlack, PlatformDiscord, PlatformTelegram:
		return true
	}
	return false
}

// MessagingConnection is the connectors-v1 messaging connection shape.
type MessagingConnection struct {
	WorkspaceID         string   `json:"workspaceId"`
	Platform            Platform `json:"platform"`
	Enabled             bool     `json:"enabled"`
	State               string   `json:"state"`
	WorkspaceName       string   `json:"workspaceName"`
	BotUserID           *string  `json:"botUserId"`
	MissingScopes       []string `json:"missingScopes"`
	RetryAt             *string  `json:"retryAt"`
	Credentials         string   `json:"credentials"`
	OrchestratorAgentID *string  `json:"orchestratorAgentId"`
}

// MessagingPage is the connectors-v1 connect-page shape: the URL the
// app opens for the user to authorize, plus the nonce the completion
// must present. The host never opens the URL itself.
type MessagingPage struct {
	URL   *string `json:"url"`
	Nonce *string `json:"nonce"`
}

// OutgoingMessage is one message sent through a driver.
type OutgoingMessage struct {
	// To is the destination on the platform: a channel, chat, or user
	// id, depending on the driver.
	To string
	// Text is the message body.
	Text string
	// ReplyTo, when set, threads the message under another message.
	ReplyTo string
}

// IncomingMessage is one message received from a platform, delivered
// by the central relay (ingress). The host routes it to a channel and
// then to an agent; it never invents ingress itself.
type IncomingMessage struct {
	Platform    Platform
	WorkspaceID string
	ChannelID   string
	SenderID    string
	SenderName  string
	Text        string
	Timestamp   time.Time
}

// Driver sends messages to one messaging platform. A driver with no
// credentials reports that honestly on Send instead of pretending the
// message went out.
type Driver interface {
	Platform() Platform
	// Send delivers msg and returns the platform message id.
	Send(ctx context.Context, msg OutgoingMessage) (string, error)
	// Connection returns the driver's connection shape for the
	// overview. A driver with no credentials reports state
	// "disconnected".
	Connection() MessagingConnection
}

// WebhookDriver is the stdlib HTTP driver: it POSTs the message as JSON
// to a configured endpoint (an incoming webhook URL or a relay URL) and
// returns the message id from the answer, or a generated one when the
// answer carries none. Payload shapes the request body per platform;
// the default sends {text, channel, reply_to}.
// The endpoint URL is a credential: it is stored by the host, never
// logged, and never returned by any route.
type WebhookDriver struct {
	platform Platform
	endpoint string
	// HTTP is the transport; nil uses a default client with the 30s
	// per-request timeout.
	HTTP HTTPDoer
	// Payload builds the request body; nil uses the default shape.
	Payload func(msg OutgoingMessage) any
	// Workspace is the connection shape this driver reports.
	Workspace MessagingConnection
}

// NewWebhookDriver builds a driver for a platform and endpoint URL.
// An empty endpoint means the driver is unconfigured: Send answers an
// honest error.
func NewWebhookDriver(platform Platform, endpoint string, workspace MessagingConnection) *WebhookDriver {
	workspace.Platform = platform
	if workspace.MissingScopes == nil {
		workspace.MissingScopes = []string{}
	}
	return &WebhookDriver{platform: platform, endpoint: endpoint, Workspace: workspace}
}

func (d *WebhookDriver) Platform() Platform { return d.platform }

func (d *WebhookDriver) http() HTTPDoer {
	if d.HTTP != nil {
		return d.HTTP
	}
	return &http.Client{Timeout: githubRequestTimeout}
}

func (d *WebhookDriver) Connection() MessagingConnection {
	ws := d.Workspace
	if d.endpoint == "" {
		ws.State = "disconnected"
		ws.Credentials = "none"
	} else if ws.State == "" {
		ws.State = "connected"
		ws.Credentials = "webhook"
	}
	return ws
}

// Send delivers msg to the configured endpoint. It fails honestly when
// the driver has no endpoint.
func (d *WebhookDriver) Send(ctx context.Context, msg OutgoingMessage) (string, error) {
	if d.endpoint == "" {
		return "", errUnsupported(fmt.Sprintf("%s driver is not configured on this host", d.platform))
	}
	if strings.TrimSpace(msg.Text) == "" {
		return "", errInvalid("message text must not be empty")
	}
	payload := any(map[string]any{
		"text":     msg.Text,
		"channel":  msg.To,
		"reply_to": msg.ReplyTo,
	})
	if d.Payload != nil {
		payload = d.Payload(msg)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.endpoint, strings.NewReader(string(body)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.http().Do(req)
	if err != nil {
		return "", flowError(FlowUnreachable, err.Error())
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", flowError(FlowUnexpected, fmt.Sprintf("HTTP %d", resp.StatusCode))
	}
	var answered struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &answered) == nil && answered.ID != "" {
		return answered.ID, nil
	}
	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		return "", err
	}
	return "msg-" + hex.EncodeToString(id), nil
}

// pendingPage is an issued connect page waiting for completion.
type pendingPage struct {
	platform  Platform
	place     string
	expiresAt time.Time
}

// Registry owns the messaging connections and drivers: overview,
// connect (page URL + nonce), complete (grant), disconnect, reconnect,
// enabled, and the orchestrator assignment. Connect pages are issued
// against the central relay (RelayBaseURL); with no relay configured,
// Connect answers an honest 400 — the host cannot mint an
// authorization URL by itself. Grants are kept in memory only and
// expire with the page: the token exchange happens when the relay is
// configured, and a restart drops the pending grant. No connection is
// created from a grant until that exchange runs.
//
// NOTE on the relay: there is NO relay base URL in the Bun host.
// Connect pages there ride CentralAuth: the Slack/Discord authorize
// endpoints (/v2/slack/authorize, /v2/discord/authorize) plus
// SignalIngress route issuance (issueSlackRoute / issueDiscordRoute /
// issueTelegramRoute), all requiring a signed-in account and a host
// credential (packages/server-headless/src/main.ts:792-860, fork pin
// e65d5921e7). This host's RelayBaseURL is a placeholder with no Bun
// counterpart: it stays empty in production (the daemon never sets
// it), so Connect keeps answering an honest 400 until a lane adds the
// CentralAuth authorize + route-issuance calls to the account client.
// Announcing connectors-v1 does not promise working connect — the Bun
// announces the capability with no signed-in account too, and its
// authorize fails with relayUnavailable in that state.
type Registry struct {
	// RelayBaseURL is the central relay base for connect pages, e.g.
	// https://relay.example/connect. Empty means unconfigured. See
	// the NOTE above: no such URL exists in Bun; the field stays
	// empty until the CentralAuth authorize lane lands.
	RelayBaseURL string
	// Now returns the current time; nil uses time.Now.
	Now func() time.Time

	mu          sync.Mutex
	connections map[Platform]map[string]*MessagingConnection
	drivers     map[Platform]map[string]Driver
	pages       map[string]pendingPage
	grants      map[string]string
}

// NewRegistry builds an empty registry.
func NewRegistry() *Registry {
	return &Registry{
		connections: map[Platform]map[string]*MessagingConnection{},
		drivers:     map[Platform]map[string]Driver{},
		pages:       map[string]pendingPage{},
		grants:      map[string]string{},
	}
}

func (r *Registry) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// RegisterDriver attaches a driver for a platform workspace. The
// connection shape the driver reports is what the overview shows.
func (r *Registry) RegisterDriver(workspaceID string, driver Driver) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := driver.Platform()
	if r.drivers[p] == nil {
		r.drivers[p] = map[string]Driver{}
	}
	r.drivers[p][workspaceID] = driver
	conn := driver.Connection()
	if r.connections[p] == nil {
		r.connections[p] = map[string]*MessagingConnection{}
	}
	r.connections[p][workspaceID] = &conn
}

// Overview returns the connections of one platform (an empty list,
// never null, when the platform has none).
func (r *Registry) Overview(platform Platform) []MessagingConnection {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []MessagingConnection{}
	for _, conn := range r.connections[platform] {
		out = append(out, *conn)
	}
	return out
}

// Connect issues a connect page for a platform: the URL the app opens
// for the user to authorize, plus the nonce the completion must
// present. The host never opens the URL. Without a relay configured,
// it answers an honest error.
func (r *Registry) Connect(platform Platform, place string) (MessagingPage, error) {
	if !ValidPlatform(string(platform)) {
		return MessagingPage{}, errInvalid("unknown messaging platform")
	}
	if place != "" && place != "group" && place != "direct" {
		return MessagingPage{}, errInvalid("place must be group or direct")
	}
	if strings.TrimSpace(r.RelayBaseURL) == "" {
		return MessagingPage{}, errUnsupported("messaging connect is not configured on this host (no central relay)")
	}
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return MessagingPage{}, err
	}
	nonce := hex.EncodeToString(nonceBytes)
	pageURL := strings.TrimRight(r.RelayBaseURL, "/") + "/connect/" + string(platform) + "?nonce=" + nonce
	if place != "" {
		pageURL += "&place=" + place
	}
	r.mu.Lock()
	r.pages[nonce] = pendingPage{platform: platform, place: place, expiresAt: r.now().Add(10 * time.Minute)}
	r.mu.Unlock()
	return MessagingPage{URL: &pageURL, Nonce: &nonce}, nil
}

// Complete accepts a connect grant: the nonce must match an issued,
// unexpired page for the same platform, and the grant must be
// non-empty. The grant is recorded by nonce, pending exchange; no
// connection is created until the relay exchanges it for tokens (the
// workspace identity only comes from the exchange). It returns
// accepted=true when the grant was recorded.
func (r *Registry) Complete(platform Platform, nonce, grant string) (bool, error) {
	if !ValidPlatform(string(platform)) {
		return false, errInvalid("unknown messaging platform")
	}
	if strings.TrimSpace(grant) == "" {
		return false, errInvalid("grant must not be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	page, ok := r.pages[nonce]
	if !ok || page.platform != platform || !r.now().Before(page.expiresAt) {
		return false, errInvalid("unknown or expired connect nonce")
	}
	delete(r.pages, nonce)
	r.grants[nonce] = grant
	return true, nil
}

// Disconnect removes a workspace connection and its driver.
func (r *Registry) Disconnect(platform Platform, workspaceID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.connections[platform][workspaceID]; !ok {
		return errNotFound("messaging workspace not found")
	}
	delete(r.connections[platform], workspaceID)
	delete(r.drivers[platform], workspaceID)
	return nil
}

// Reconnect issues a fresh connect page for an existing workspace.
func (r *Registry) Reconnect(platform Platform, workspaceID string) (MessagingPage, error) {
	r.mu.Lock()
	_, ok := r.connections[platform][workspaceID]
	r.mu.Unlock()
	if !ok {
		return MessagingPage{}, errNotFound("messaging workspace not found")
	}
	return r.Connect(platform, "")
}

// SetEnabled flips a workspace connection's enabled flag.
func (r *Registry) SetEnabled(platform Platform, workspaceID string, enabled bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	conn, ok := r.connections[platform][workspaceID]
	if !ok {
		return errNotFound("messaging workspace not found")
	}
	conn.Enabled = enabled
	return nil
}

// Orchestrator returns the agent orchestrating a workspace. With no
// workspace, or no orchestrator assigned, it answers an honest error:
// this host has no agent spawner, so it cannot provision one.
func (r *Registry) Orchestrator(platform Platform, workspaceID string) (agentID string, sectionID *string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if workspaceID == "" {
		return "", nil, errUnsupported("no messaging orchestrator is configured on this host")
	}
	conn, ok := r.connections[platform][workspaceID]
	if !ok || conn.OrchestratorAgentID == nil {
		return "", nil, errUnsupported("no messaging orchestrator is configured for this workspace")
	}
	return *conn.OrchestratorAgentID, nil, nil
}

// SetOrchestrator assigns an orchestrator agent to a workspace.
func (r *Registry) SetOrchestrator(platform Platform, workspaceID, agentID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	conn, ok := r.connections[platform][workspaceID]
	if !ok {
		return errNotFound("messaging workspace not found")
	}
	conn.OrchestratorAgentID = &agentID
	return nil
}

// Send delivers a message through the driver of a platform workspace.
func (r *Registry) Send(ctx context.Context, platform Platform, workspaceID string, msg OutgoingMessage) (string, error) {
	r.mu.Lock()
	driver, ok := r.drivers[platform][workspaceID]
	r.mu.Unlock()
	if !ok {
		return "", errUnsupported(fmt.Sprintf("no %s driver is configured for this workspace", platform))
	}
	return driver.Send(ctx, msg)
}
