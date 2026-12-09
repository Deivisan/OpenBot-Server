package connectors

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/account"
	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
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

// pendingGrant is an issued CentralAuth connect page waiting for
// completion: the grant nonce, the P-256 private key that opens the
// sealed grant, and the expiry (15 minutes, Bun parity). The private
// key never leaves memory.
type pendingGrant struct {
	platform   Platform
	nonce      string
	privateKey *ecdh.PrivateKey
	expiresAt  time.Time
}

// Authorizer is the CentralAuth side of messaging connect: the
// authorize calls that mint Slack/Discord connect-page URLs and the
// Telegram link creation. The *account.Client implements it; the
// coordinator wires it when the daemon has an account client. A nil
// Authorizer means the host has no account: Connect answers the
// honest 400 below.
type Authorizer interface {
	AuthorizeSlack(ctx context.Context, hostNonce, hostPublicKey string) (string, error)
	AuthorizeDiscord(ctx context.Context, hostNonce, hostPublicKey string) (string, error)
	CreateTelegramLink(ctx context.Context) (botUsername, code string, err error)
}

// relayUnavailableText is the Bun user-facing text for a connect
// attempt with no signed-in account (error.messaging.*RelayUnavailable
// in the i18n catalog, English source text byte-for-byte). The Bun
// answers these as a 500 from the route; this host answers the honest
// 400 below instead — the account is a precondition, not a host
// failure.
var relayUnavailableText = map[Platform]string{
	PlatformSlack:    "OpenBot cannot receive Slack events on this computer. Sign in, give this computer a name, and try again.",
	PlatformDiscord:  "OpenBot cannot receive Discord events on this computer. Sign in, give this computer a name, and try again.",
	PlatformTelegram: "OpenBot cannot reach Telegram on this computer. Sign in, give this computer a name, and try again.",
}

// pendingPage is an issued connect page waiting for completion.
type pendingPage struct {
	platform  Platform
	place     string
	expiresAt time.Time
}

// Registry owns the messaging connections and drivers: overview,
// connect (page URL + nonce), complete (grant), disconnect, reconnect,
// enabled, and the orchestrator assignment.
//
// Connect pages ride CentralAuth when Authorizer is set (the
// production path): Slack/Discord authorize
// (/v2/slack/authorize, /v2/discord/authorize) with a fresh P-256
// grant keypair and nonce, Telegram link creation
// (POST /v2/remote/hosts/{id}/telegram-link) with the t.me URL built
// from the answer. With no Authorizer the relay fallback below
// applies; with neither, Connect answers an honest 400 — the host
// cannot mint an authorization URL by itself. Grants are kept in
// memory only and expire with the page (15 minutes, Bun parity); a
// restart drops the pending grant. Complete opens the sealed grant
// with the pending private key and creates the connection; the Slack
// bot token is sealed into the credential store with it
// (openbot-messaging-credentials-v1.json, Bun envelope shape) and
// restored on boot by Load — Discord stores no token in Bun (only
// guildId/guildName/appId, which the host has no threads store to
// restore from), and Telegram stores no secret either.
//
// NOTE on the relay: there is NO relay base URL in the Bun host.
// RelayBaseURL is a placeholder with no Bun counterpart: it stays
// empty in production (the daemon never sets it) and only exists so
// tests and local drivers can mint pages without an account. The
// CentralAuth authorize + route-issuance calls live in the account
// client (AuthorizeSlack/AuthorizeDiscord/CreateTelegramLink,
// IssueSlackRoute/IssueDiscordRoute/IssueTelegramRoute); the route
// tickets have no Go consumer yet — the Signal ingress drivers that
// would use them are a follow-up. Announcing connectors-v1 does not
// promise working connect — the Bun announces the capability with no
// signed-in account too, and its authorize fails with
// relayUnavailable in that state.
type Registry struct {
	// Authorizer is the CentralAuth side of connect. Nil means the
	// host has no account client: Connect falls back to RelayBaseURL
	// or the honest 400.
	Authorizer Authorizer
	// RelayBaseURL is the central relay base for connect pages, e.g.
	// https://relay.example/connect. Empty means unconfigured. See
	// the NOTE above: no such URL exists in Bun.
	RelayBaseURL string
	// CredentialStore persists messaging credentials (Slack bot
	// tokens). Nil means memory-only: Complete keeps the token for
	// the process lifetime and a restart drops the connection.
	CredentialStore MessagingCredentialStore
	// SlackAPI is the Slack Web API client used to revoke the bot
	// token on disconnect (Bun: auth.revoke, best-effort, before the
	// credentials are cleared). Nil means no revoke attempt:
	// Disconnect only deletes locally.
	SlackAPI *SlackWebAPI
	// Logf logs best-effort failures the way Bun warns on a failed
	// revoke. Nil means silent.
	Logf func(format string, args ...any)
	// WorkDir is the daemon work dir (the turns cwd, "/opt/openbot"
	// by default). The messaging_post MCP tool resolves the agent's
	// file paths inside it (see resolveMessagingPostFile); empty
	// means no file resolves — the tool then refuses any files.
	WorkDir string
	// TelegramReady reports whether the telegram ingress is ready:
	// the Signal socket is online and the server granted the
	// telegram capability (Bun: SignalIngress.telegram.available()).
	// Nil means no telegram ingress exists on this host, so the
	// Telegram link is never issued (see Connect). The daemon wires
	// the live ingress check here (internal/ingress).
	TelegramReady func() bool
	// TelegramCall performs one Telegram Bot API call through the
	// ingress relay (Bun: ingress.telegram.call). The daemon wires
	// it from ingress.Ingress.Call; nil means getMe (on link) and
	// leaveChat (on disconnect) are skipped — a getMe failure is
	// swallowed in Bun too, so nil behaves like a failed getMe.
	TelegramCall func(ctx context.Context, botID, method string, params json.RawMessage) (json.RawMessage, error)
	// TelegramSleep waits out a Telegram 429 retry-after for the
	// driver (Bun Effect.sleep in TelegramAdapter.#call). Nil means
	// the real wait, cancelled by ctx; tests set it to record the
	// wait and return at once. The daemon leaves it nil.
	TelegramSleep func(ctx context.Context, d time.Duration) error
	// TurnRunner runs one agent turn for an inbound Telegram message
	// and returns the turn id, reply text and final status. draftIDs are
	// attachment drafts from the file store (downloaded inbound
	// files, Bun #download); they ride the prompt like /messages
	// drafts. The daemon wires it to the turn driver
	// (SendMessageWithFiles: the agent's first task thread, default
	// timeout). It is the fallback when the per-chat threads are
	// not wired; nil means inbound Telegram messages are dropped
	// with a warning unless TurnRunnerToThread serves them. A
	// turn-busy failure surfaces as the teamapi turn_busy error,
	// and the transport posts the busy text for it. The turn id
	// lets a transport collect the turn's answer files from the
	// persisted messages (Bun MessagingThreads.#finished).
	TurnRunner func(ctx context.Context, agentID, text string, draftIDs []string) (turnID, reply, status string, err error)
	// TurnRunnerToThread runs one agent turn on a specific thread
	// and returns the turn id, reply text and final status. draftIDs are
	// attachment drafts from the file store. The daemon wires it
	// to the turn driver (SendMessageToThreadWithFiles, default
	// timeout) together with MessagingThreads: the transport
	// resolves the per-chat link thread and runs the turn on it.
	// Nil means the transport falls back to TurnRunner.
	TurnRunnerToThread func(ctx context.Context, agentID, threadID, text string, draftIDs []string) (turnID, reply, status string, err error)
	// Files stages downloaded inbound Telegram files as attachment
	// drafts (Bun MessagingService.#download staging). Nil means
	// the transport cannot stage files: inbound files stay names
	// in the text, as before. The daemon wires the host file store
	// here.
	Files *files.Store
	// TelegramFileDownload fetches one Telegram file from the
	// Signal relay into dest (Bun ingress.telegram.download). Nil
	// means no download: files stay names in the text. The daemon
	// wires it from ingress.Ingress.DownloadTelegramFile.
	TelegramFileDownload func(ctx context.Context, fileToken, dest string, maxBytes int64) error
	// TelegramFileUpload sends one Telegram file to the Signal
	// relay (Bun ingress.telegram.upload) and reports the posted
	// message id. Nil means no upload: answer files are skipped
	// honestly. The daemon wires it from
	// ingress.Ingress.UploadTelegramFile, next to the download.
	TelegramFileUpload func(ctx context.Context, uploadToken, path string) (int64, error)
	// SlackReady reports whether Slack deliveries can arrive:
	// the Signal socket is online and the hello carried a slack
	// route ticket (Bun: the slack route is what enables
	// deliveries; there is no server capability for Slack).
	// Nil means no slack ingress exists on this host. The daemon
	// wires the live ingress check here (internal/ingress).
	SlackReady func() bool
	// DiscordReady reports whether Discord calls can run: the
	// socket is online, the hello carried a discord route ticket
	// and a discord-session arrived. Nil means no discord ingress
	// exists on this host. The daemon wires the live ingress
	// check here (internal/ingress).
	DiscordReady func() bool
	// DiscordCall performs one Discord API call through the relay
	// (Bun: ingress.discord). The daemon wires it from
	// ingress.Ingress.DiscordCall; nil means no Discord call path
	// exists and the driver fails every call.
	DiscordCall func(ctx context.Context, request json.RawMessage) (json.RawMessage, error)
	// DiscordCallWithFile performs one Discord API call carrying a
	// file through the relay (Bun: ingress.discord with its file
	// argument — the request JSON rides the `request` part, the
	// file the `file` part). The daemon wires it from
	// ingress.Ingress.DiscordCallWithFile; nil means no Discord
	// file-call path exists and the driver fails every upload
	// honestly.
	DiscordCallWithFile func(ctx context.Context, request json.RawMessage, file ingress.DiscordUploadFile) (json.RawMessage, error)
	// DiscordDownloadClient performs Discord CDN attachment
	// downloads (tests point it at a fake origin); nil uses the
	// driver's default manual-redirect client. DiscordDownloadBaseURL
	// overrides the CDN trust check the same way ("" means the
	// production cdn.discordapp.com / media.discordapp.net). The
	// daemon leaves both unset.
	DiscordDownloadClient  *http.Client
	DiscordDownloadBaseURL string
	// MessagingThreads is the threads store the Telegram transport
	// resolves per-chat threads against (Bun MessagingStore).
	// The daemon wires it to the teamapi SQLStore; nil means the
	// transport runs every message on the first task thread via
	// TurnRunner, as before.
	MessagingThreads MessagingThreads
	// MessagingConnections is the durable connections table the
	// connection-id mapping lives in (Bun MessagingStore,
	// connection half — see connection_ids.go). The daemon wires
	// it to the teamapi SQLStore, before Load, so restored
	// connections adopt their stored rows at boot; nil means the
	// mapping is process-local only.
	MessagingConnections MessagingConnectionStore
	// MessagingMemories is the durable facts table the
	// messaging_remember / messaging_forget_memory MCP tools save
	// to (Bun MessagingMemoryStore over
	// projection_messaging_memories — see messaging_memory.go).
	// The daemon wires it to the teamapi SQLStore; nil means the
	// tools fail honestly instead of saving anywhere.
	MessagingMemories MessagingMemories
	// memoryTurn is the ambient link of the messaging turn running
	// now (see messaging_memory.go): the connection its facts
	// belong to and whether the chat is direct. One slot for the
	// whole registry — a second turn takes it, and an end only
	// clears the slot its own turn set.
	memoryTurn *messagingMemoryTurn
	// connectionIDs is the in-memory connection-id mapping:
	// (platform + NUL + workspace) → opaque `messaging-<uuid>`
	// id, and back. The durable table is the source of truth;
	// these maps are only the cache (see connection_ids.go).
	connectionIDs     map[string]string
	connectionIDToKey map[string]string
	// ApprovalResponder answers a held ACP permission request
	// (Bun MessagingAgents.respondToApproval). The daemon wires it
	// to the ACP client; nil means callback approvals cannot
	// resolve and every tap edits the card with the inactive text.
	ApprovalResponder func(ctx context.Context, requestID json.RawMessage, decision string) error
	// TurnInterrupt cancels the agent's in-flight Telegram turn
	// (Bun MessagingThreads.stop for a running turn). The daemon
	// wires it to the turn driver (Driver.Interrupt); nil means a
	// Stop tap cannot interrupt anything and is dropped with a
	// warning.
	TurnInterrupt func(ctx context.Context, agentID string) bool
	// Now returns the current time; nil uses time.Now.
	Now func() time.Time

	mu            sync.Mutex
	connections   map[Platform]map[string]*MessagingConnection
	drivers       map[Platform]map[string]Driver
	pages         map[string]pendingPage
	grants        map[string]string
	pendingGrants map[string]pendingGrant
	// tokens holds the Slack bot tokens opened from grants, by
	// platform and workspace id. A driver reads them through the
	// registry; the sealed credential store is the durable copy.
	tokens map[Platform]map[string]string
	// telegramDeliveries is the bounded record of telegram updates
	// received on the ingress socket (see NoteTelegramDelivery):
	// the last 10, newest last. The update bodies are never kept.
	telegramDeliveries []TelegramDeliveryRecord
	// slackDeliveries is the bounded record of Slack deliveries
	// received on the ingress socket (see HandleSlackDelivery):
	// the last 10, newest last. The delivery bodies are never kept.
	slackDeliveries []SlackDeliveryRecord
	// discordDeliveries is the bounded record of Discord
	// deliveries received on the ingress socket (see
	// HandleDiscordDelivery): the last 10, newest last. The
	// delivery bodies are never kept.
	discordDeliveries []DiscordDeliveryRecord
	// telegramLinkLease is the pending Telegram link (code + expiry),
	// minted by connect and ended by a successful link or by expiry
	// (see telegram_link.go). A single slot, like Bun's
	// #telegramLinkLease: a new connect ends any previous lease.
	telegramLinkLease *telegramLinkLease
	// telegramChats is the per-chat transport state (title, bot
	// username, remembered names and reply chains, recent update ids
	// for dedup) — see telegram_transport.go. Memory-only.
	telegramChats map[string]*telegramChatState
	// telegramApprovals is the pending-approval registry (Bun
	// MessagingService.#approvals): callback tokens minted for
	// approval cards, both tokens of one card naming the same
	// entry. Memory-only; entries expire 600s after mint.
	telegramApprovals map[string]*telegramPendingApproval
	// telegramStops is the pending-stop registry (Bun
	// MessagingService.#stops): callback tokens minted for working
	// status posts, one token per running turn. Memory-only;
	// entries live until the turn settles, or 600s after mint.
	telegramStops map[string]*telegramPendingStop
	// telegramTurnOrigins remembers where each running Telegram
	// turn started, keyed by agent + thread (Bun
	// MessagingThreads.runningOrigin): the chat and thread the card
	// goes to, and the user allowed to answer it. Memory-only.
	telegramTurnOrigins map[string]telegramTurnOrigin
	// slackBotIDs holds the Slack bot id (B...) of each workspace,
	// learned by IdentifySlack from auth.test (Bun identity via
	// SlackAdapter.identify): the grant never carries it. The
	// transport parses messages addressed to the bot by this id
	// through it. Memory-only; a workspace without one parses as
	// if the bot id were unknown.
	slackBotIDs map[string]string
	// slackIdentifyRetries holds one pending identify retry per
	// workspace (Bun's 30s setTimeout in #startConnection): the
	// cancel stops the wait. Memory-only; a workspace has at most
	// one (see slack_identify_retry.go).
	slackIdentifyRetries map[string]*slackIdentifyRetry
	// slackIdentifySleep waits out the identify retry delay; nil
	// means the real ctx-aware wait. Tests set it to drive the
	// timer without sleeping 30s. The daemon leaves it nil.
	slackIdentifySleep func(ctx context.Context, d time.Duration) error
	// slackAppIDs holds the Slack app id of each workspace, opened
	// from the grant and restored from the credential store (Bun
	// identity.appId): the transport checks interactivity payloads
	// against it. Memory-only; a workspace without one skips the
	// check.
	slackAppIDs map[string]string
	// slackUserNames caches Slack display names per workspace+user
	// (Bun SlackAdapter.#names): users.info answers, kept for the
	// registry lifetime — no TTL. Keys are workspace + "\x00" +
	// user. Memory-only.
	slackUserNames map[string]string
	// slackPlaceNames caches Slack channel names per workspace+channel
	// (Bun SlackAdapter.#places): conversations.info answers, kept
	// for the registry lifetime — no TTL. Keys are workspace +
	// "\x00" + channel. Memory-only.
	slackPlaceNames map[string]string
	// discordAppIDs holds the Discord app id of each guild, opened
	// from the grant (Bun identity.appId, and DiscordAdapter
	// #identify reports it as the bot user id). Memory-only; a
	// guild without one reports no bot user id. Unlike Slack the
	// Discord grant saves no sealed record, so a restart drops
	// the guild — and its app id — until the grant is completed
	// again (pre-existing gap, see Load).
	discordAppIDs map[string]string
	// slackTurnOrigins remembers where each running Slack turn
	// started, keyed by agent + thread (Bun
	// MessagingThreads.runningOrigin): the workspace, channel and
	// thread the card goes to, and the user allowed to answer it.
	// Memory-only.
	slackTurnOrigins map[string]slackTurnOrigin
	// slackStops is the pending-stop registry (Bun
	// MessagingService.#stops): block-action tokens minted for
	// working status posts, one token per running turn.
	// Memory-only; entries live until the turn settles, or 600s
	// after mint.
	slackStops map[string]*slackPendingStop
	// slackSeen is the dedup set for Slack event ids (Bun
	// SlackEventsTransport.#seen, last 2_000): keys are
	// team + "\x00" + event_id, oldest first in slackSeenOrder.
	// Memory-only.
	slackSeen      map[string]struct{}
	slackSeenOrder []string
	// discordTurnOrigins remembers where each running Discord turn
	// started, keyed by agent + thread (Bun
	// MessagingThreads.runningOrigin): the guild, channel and
	// thread the card goes to, and the user allowed to answer it.
	// Memory-only.
	discordTurnOrigins map[string]discordTurnOrigin
	// discordStops is the pending-stop registry (Bun
	// MessagingService.#stops): button tokens minted for working
	// status posts, one token per running turn.
	// Memory-only; entries live until the turn settles, or 600s
	// after mint.
	discordStops map[string]*discordPendingStop
	// discordSeen is the dedup set for Discord event ids (Bun
	// DiscordTransport.#seen, last 2_000): keys are
	// guild + "\x00" + "message|interaction" + ":" + id, oldest
	// first in discordSeenOrder. Memory-only.
	discordSeen      map[string]struct{}
	discordSeenOrder []string
	// discordGiven is the set of Discord message ids whose files
	// already rode a turn. The link historyCursor is the
	// persisted form of that coverage — it is advanced to the
	// current message when its turn starts, and History filters
	// by it — while this set guards this process when the link
	// store is not wired. Keys are guild + "\x00" + channel +
	// "\x00" + message id, oldest first in discordGivenOrder,
	// capped like discordSeen. Memory-only.
	discordGiven      map[string]struct{}
	discordGivenOrder []string
}

// TelegramDeliveryRecord is the registry's record of one telegram
// update received on the ingress socket. It carries no update body
// and no link code — only the fact that a delivery arrived, where,
// and whether it carried a /start link.
type TelegramDeliveryRecord struct {
	ChatID      string    `json:"chatId"`
	BotID       string    `json:"botId"`
	Linked      bool      `json:"linked"`
	HasLinkCode bool      `json:"hasLinkCode"`
	Title       string    `json:"title"`
	ReceivedAt  time.Time `json:"receivedAt"`
}

// NewRegistry builds an empty registry.
func NewRegistry() *Registry {
	return &Registry{
		connections:          map[Platform]map[string]*MessagingConnection{},
		drivers:              map[Platform]map[string]Driver{},
		pages:                map[string]pendingPage{},
		grants:               map[string]string{},
		pendingGrants:        map[string]pendingGrant{},
		tokens:               map[Platform]map[string]string{},
		telegramChats:        map[string]*telegramChatState{},
		telegramApprovals:    map[string]*telegramPendingApproval{},
		telegramStops:        map[string]*telegramPendingStop{},
		telegramTurnOrigins:  map[string]telegramTurnOrigin{},
		slackBotIDs:          map[string]string{},
		slackIdentifyRetries: map[string]*slackIdentifyRetry{},
		slackAppIDs:          map[string]string{},
		slackUserNames:       map[string]string{},
		slackPlaceNames:      map[string]string{},
		connectionIDs:        map[string]string{},
		connectionIDToKey:    map[string]string{},
		discordAppIDs:        map[string]string{},
		slackTurnOrigins:     map[string]slackTurnOrigin{},
		slackStops:           map[string]*slackPendingStop{},
		slackSeen:            map[string]struct{}{},
		discordTurnOrigins:   map[string]discordTurnOrigin{},
		discordStops:         map[string]*discordPendingStop{},
		discordSeen:          map[string]struct{}{},
		discordGiven:         map[string]struct{}{},
	}
}

func (r *Registry) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Load restores connections from the credential store. Every stored
// record with a bot token and a workspace id becomes an enabled,
// connected Slack workspace with its token. Telegram records carry
// no secret (botId, chatId, chatTitle, botUsername) and are restored
// the same way — enabled, connected, with a driver — so a linked
// chat keeps working after a restart; without the restore a restart
// would drop every Telegram connection until the chat re-linked.
// Discord records stay skipped: the Go host has no threads store to
// restore those connections from, and Discord has no transport. A
// record that does not decrypt is skipped and the first such failure
// is returned after the readable ones are applied, like the Bun
// store's load error. With no CredentialStore this is a no-op. The
// host calls it once at startup.
func (r *Registry) Load(ctx context.Context) error {
	if r.CredentialStore == nil {
		return nil
	}
	stored, err := r.CredentialStore.LoadCredentials(ctx)
	r.mu.Lock()
	telegramRestores := []*TelegramDriver{}
	slackRestores := []*SlackDriver{}
	var restored []messagingConnectionRestore
	for _, values := range stored {
		token, workspaceID := values["botToken"], values["workspaceId"]
		if token != "" && workspaceID != "" {
			botUserID := values["botUserId"]
			conn := &MessagingConnection{
				WorkspaceID:   workspaceID,
				Platform:      PlatformSlack,
				Enabled:       true,
				State:         "connected",
				WorkspaceName: values["workspaceName"],
				BotUserID:     &botUserID,
				MissingScopes: []string{},
				Credentials:   "bot",
			}
			if r.connections[PlatformSlack] == nil {
				r.connections[PlatformSlack] = map[string]*MessagingConnection{}
			}
			r.connections[PlatformSlack][workspaceID] = conn
			if r.tokens[PlatformSlack] == nil {
				r.tokens[PlatformSlack] = map[string]string{}
			}
			r.tokens[PlatformSlack][workspaceID] = token
			// The app id rides the same sealed record (Bun
			// identity.appId): the transport checks interactivity
			// payloads against it.
			if appID := values["appId"]; appID != "" {
				if r.slackAppIDs == nil {
					r.slackAppIDs = map[string]string{}
				}
				r.slackAppIDs[workspaceID] = appID
			}
			slackRestores = append(slackRestores, r.slackDriverForLocked(conn))
			restored = append(restored, messagingConnectionRestore{platform: PlatformSlack, workspaceID: workspaceID, workspaceName: values["workspaceName"]})
			continue
		}
		// A Telegram record: botId + chatId, no secret. The key is
		// "telegram:<chatId>" (messagingConnectionID).
		if botID, chatID := values["botId"], values["chatId"]; botID != "" && chatID != "" {
			title := values["chatTitle"]
			if title == "" {
				title = chatID
			}
			conn := &MessagingConnection{
				WorkspaceID:   chatID,
				Platform:      PlatformTelegram,
				Enabled:       true,
				State:         "connected",
				WorkspaceName: title,
				BotUserID:     &botID,
				MissingScopes: []string{},
				Credentials:   "saved",
			}
			if conn.OrchestratorAgentID == nil {
				conn.OrchestratorAgentID = r.platformOrchestratorLocked(PlatformTelegram)
			}
			if r.connections[PlatformTelegram] == nil {
				r.connections[PlatformTelegram] = map[string]*MessagingConnection{}
			}
			r.connections[PlatformTelegram][chatID] = conn
			state := r.telegramChatStateFor(chatID, title)
			state.botUsername = values["botUsername"]
			telegramRestores = append(telegramRestores, NewTelegramDriver(chatID, botID, title, values["botUsername"], conn.OrchestratorAgentID, nil, r.TelegramCall, r.TelegramSleep, r.Logf))
			restored = append(restored, messagingConnectionRestore{platform: PlatformTelegram, workspaceID: chatID, workspaceName: title})
		}
	}
	r.mu.Unlock()
	// The opaque connection ids for the restored connections (Bun
	// ensureConnection at boot): only when the durable store is
	// wired — with no store the ids are minted lazily on first
	// use, so a seam wired after Load still adopts the stored rows
	// instead of finding process-local ids in the cache.
	if r.MessagingConnections != nil {
		for _, c := range restored {
			r.ensureMessagingConnectionID(ctx, c.platform, c.workspaceID, c.workspaceName)
		}
	}
	// RegisterDriver locks, so the drivers register after the lock
	// above is released.
	for _, driver := range telegramRestores {
		r.RegisterDriver(driver.chatID, driver)
	}
	for _, driver := range slackRestores {
		r.RegisterDriver(driver.workspaceID, driver)
	}
	return err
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
// present. The host never opens the URL.
//
// With an Authorizer (the production path) the page rides CentralAuth:
// Slack/Discord mint a fresh P-256 grant keypair and nonce and ask
// /v2/<platform>/authorize for the URL; Telegram asks CentralAuth for
// a link and gets a t.me URL with a null nonce (Telegram has no
// complete step — the chat links through the /start code), but only
// when the telegram ingress is ready (Registry.TelegramReady): Bun
// waits up to 15s for SignalIngress.telegram.available() and fails
// otherwise, and this host holds the link with a 500 host_error when
// the ingress is not ready. Without an Authorizer the relay fallback
// below applies; with neither, it answers an honest 400.
//
// Errors: a signed-out account is the honest 400 with the Bun
// relayUnavailable text; a CentralAuth failure while signed in is a
// 500 host_error (the upstream call failed, not the request).
func (r *Registry) Connect(ctx context.Context, platform Platform, place string) (MessagingPage, error) {
	if !ValidPlatform(string(platform)) {
		return MessagingPage{}, errInvalid("unknown messaging platform")
	}
	if place != "" && place != "group" && place != "direct" {
		return MessagingPage{}, errInvalid("place must be group or direct")
	}
	if r.Authorizer != nil {
		return r.connectCentralAuth(ctx, platform, place)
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

// newConnectNonce mints a grant nonce: 24 random bytes, base64url —
// the Bun SlackConnect/DiscordConnect nonce shape.
func newConnectNonce() (string, error) {
	nonceBytes := make([]byte, 24)
	if _, err := rand.Read(nonceBytes); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(nonceBytes), nil
}

// connectCentralAuth issues a connect page through CentralAuth.
func (r *Registry) connectCentralAuth(ctx context.Context, platform Platform, place string) (MessagingPage, error) {
	switch platform {
	case PlatformSlack, PlatformDiscord:
		priv, pub, err := newGrantKeyPair()
		if err != nil {
			return MessagingPage{}, errHost("messaging connect failed: " + err.Error())
		}
		nonce, err := newConnectNonce()
		if err != nil {
			return MessagingPage{}, errHost("messaging connect failed: " + err.Error())
		}
		var pageURL string
		if platform == PlatformSlack {
			pageURL, err = r.Authorizer.AuthorizeSlack(ctx, nonce, pub)
		} else {
			pageURL, err = r.Authorizer.AuthorizeDiscord(ctx, nonce, pub)
		}
		if err != nil {
			return MessagingPage{}, r.mapAuthorizeError(platform, err)
		}
		r.mu.Lock()
		r.pruneGrantsLocked()
		r.pendingGrants[nonce] = pendingGrant{platform: platform, nonce: nonce, privateKey: priv, expiresAt: r.now().Add(15 * time.Minute)}
		r.mu.Unlock()
		return MessagingPage{URL: &pageURL, Nonce: &nonce}, nil
	case PlatformTelegram:
		// No authorize endpoint and no nonce: the link carries the
		// code, and the chat links through it. The link is created
		// first and only issued when the telegram ingress is ready:
		// Bun runs createLink in parallel with #telegramReady and
		// discards the minted link when readiness fails, so a
		// signed-out account still answers the honest 400 here
		// (mapAuthorizeError below) instead of the not-ready 500.
		// Without the ingress the chat would link on the server
		// but the host would never receive the /start update, so
		// the connection would never appear in the app — the link
		// is held, not issued.
		username, code, err := r.Authorizer.CreateTelegramLink(ctx)
		if err != nil {
			return MessagingPage{}, r.mapAuthorizeError(platform, err)
		}
		// The minted code becomes the pending link (Bun: the lease
		// is armed in connectTelegramChat). A readiness failure
		// ends it again, like Bun's onError lease end.
		r.mintTelegramLinkLease(code)
		if !r.telegramReady() {
			r.endTelegramLinkLease(code)
			return MessagingPage{}, errHost(telegramServiceUnavailableText)
		}
		param := "start"
		if place != "direct" {
			// Bun default: anything but "direct" is a group link.
			param = "startgroup"
		}
		pageURL := (&url.URL{
			Scheme:   "https",
			Host:     "t.me",
			Path:     "/" + username,
			RawQuery: url.Values{param: {code}}.Encode(),
		}).String()
		return MessagingPage{URL: &pageURL, Nonce: nil}, nil
	default:
		return MessagingPage{}, errInvalid("unknown messaging platform")
	}
}

// mapAuthorizeError maps an Authorizer failure to the route error:
// signed out is the honest 400 with the Bun text, anything else is a
// 500 host_error.
// telegramServiceUnavailableText is the Bun text for a Telegram
// connect while the telegram ingress is not ready
// (error.messaging.telegramServiceUnavailable, the
// MessagingService.#telegramReady failure when the host is online
// without the telegram capability): "OpenBot cannot connect
// Telegram now. Try again later."
const telegramServiceUnavailableText = "OpenBot cannot connect Telegram now. Try again later."

// telegramReady reports whether the Telegram link may be issued:
// the telegram ingress must be ready. Nil TelegramReady means no
// ingress exists, so the link is never ready.
func (r *Registry) telegramReady() bool {
	return r.TelegramReady != nil && r.TelegramReady()
}

// NoteTelegramDelivery records one telegram update received on the
// ingress socket. The daemon wires this as the ingress OnDelivery
// handler. The record keeps only the delivery summary (chat, bot,
// linked flag, whether a /start code was present, title, time) and
// never the update body or the link code itself.
//
// This is the "registered/delivered to the registry" step of the
// ingress. Creating the connection from a /start update is
// HandleTelegramDelivery (telegram_link.go): it records here first
// and then links when the update carries a valid code.
func (r *Registry) NoteTelegramDelivery(d ingress.Delivery) {
	r.mu.Lock()
	r.telegramDeliveries = append(r.telegramDeliveries, TelegramDeliveryRecord{
		ChatID:      d.ChatID,
		BotID:       d.BotID,
		Linked:      d.Linked,
		HasLinkCode: d.LinkCode != "",
		Title:       d.Title,
		ReceivedAt:  r.now(),
	})
	if len(r.telegramDeliveries) > 10 {
		r.telegramDeliveries = append([]TelegramDeliveryRecord(nil), r.telegramDeliveries[len(r.telegramDeliveries)-10:]...)
	}
	r.mu.Unlock()
	if r.Logf != nil {
		r.Logf("telegram delivery chat=%s bot=%s linked=%v link=%v", d.ChatID, d.BotID, d.Linked, d.LinkCode != "")
	}
}

// TelegramDeliveries returns the recorded telegram deliveries,
// oldest first.
func (r *Registry) TelegramDeliveries() []TelegramDeliveryRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]TelegramDeliveryRecord, len(r.telegramDeliveries))
	copy(out, r.telegramDeliveries)
	return out
}

func (r *Registry) mapAuthorizeError(platform Platform, err error) error {
	if errors.Is(err, account.ErrSignedOut) {
		return errUnsupported(relayUnavailableText[platform])
	}
	return errHost(err.Error())
}

// pruneGrantsLocked drops expired pending grants; call with r.mu held.
func (r *Registry) pruneGrantsLocked() {
	now := r.now()
	for nonce, pending := range r.pendingGrants {
		if !now.Before(pending.expiresAt) {
			delete(r.pendingGrants, nonce)
		}
	}
}

// Complete accepts a connect grant: the nonce must match an issued,
// unexpired page for the same platform, and the grant must be
// non-empty. A CentralAuth grant is opened with the pending private
// key and creates the connection (Slack keeps its bot token in the
// sealed credential store); a relay grant is recorded by nonce,
// pending exchange — no connection is created until the relay
// exchanges it for tokens (the workspace identity only comes from
// the exchange). It returns accepted=true when the grant was
// accepted. Bun parity (SlackConnect.complete / DiscordConnect.complete
// + MessagingService.completeSlackWorkspace/completeDiscordGuild): a
// nonce with no pending entry — unknown, expired (pruned first),
// already used (deleted before the open), or issued for another
// platform (each platform has its own pending map) — answers
// accepted=false with no error, so the route stays 200
// {accepted:false} and the app silently drops the install instead of
// showing an error toast. A grant that does not open is a 500
// host_error: in Bun the open failure is an Effect failure that the
// dispatcher does not list among the expected errors, so it answers
// 500 error.team.requestFailed; Go renders the same status through
// the host_error frame. A credential-store failure is also a 500:
// the connection is not created, so a retry with a fresh page is safe.
func (r *Registry) Complete(ctx context.Context, platform Platform, nonce, grant string) (bool, error) {
	if !ValidPlatform(string(platform)) {
		return false, errInvalid("unknown messaging platform")
	}
	if strings.TrimSpace(grant) == "" {
		return false, errInvalid("grant must not be empty")
	}
	r.mu.Lock()
	r.pruneGrantsLocked()
	pending, ok := r.pendingGrants[nonce]
	if ok {
		if pending.platform != platform {
			// Another platform's pending map has no such nonce —
			// Bun answers accepted=false, not an error.
			r.mu.Unlock()
			return false, nil
		}
		delete(r.pendingGrants, nonce)
	}
	r.mu.Unlock()
	if ok {
		return r.completeGrant(ctx, platform, pending, grant)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	page, ok := r.pages[nonce]
	if !ok || page.platform != platform || !r.now().Before(page.expiresAt) {
		return false, nil
	}
	delete(r.pages, nonce)
	r.grants[nonce] = grant
	return true, nil
}

// completeGrant opens a sealed CentralAuth grant and creates the
// connection from it, enabled and connected. The Slack bot token is
// sealed into the credential store before the in-memory state moves,
// so a store failure leaves no half-created connection.
func (r *Registry) completeGrant(ctx context.Context, platform Platform, pending pendingGrant, grant string) (bool, error) {
	var conn MessagingConnection
	var token string
	var grantValues map[string]string
	var discordAppID string
	switch platform {
	case PlatformSlack:
		opened, err := openSlackGrant(pending.privateKey, pending.nonce, grant)
		if err != nil {
			return false, errHost("invalid connect grant")
		}
		botUserID := opened.BotUserID
		conn = MessagingConnection{
			WorkspaceID:   opened.WorkspaceID,
			Platform:      platform,
			Enabled:       true,
			State:         "connected",
			WorkspaceName: opened.WorkspaceName,
			BotUserID:     &botUserID,
			MissingScopes: []string{},
			Credentials:   "bot",
		}
		token = opened.BotToken
		grantValues = slackCredentialValues(opened)
	case PlatformDiscord:
		opened, err := openDiscordGrant(pending.privateKey, pending.nonce, grant)
		if err != nil {
			return false, errHost("invalid connect grant")
		}
		conn = MessagingConnection{
			WorkspaceID:   opened.GuildID,
			Platform:      platform,
			Enabled:       true,
			State:         "connected",
			WorkspaceName: opened.GuildName,
			MissingScopes: []string{},
			Credentials:   "grant",
		}
		discordAppID = opened.AppID
	default:
		return false, errInvalid("unknown messaging platform")
	}
	if grantValues != nil && r.CredentialStore != nil {
		if err := r.CredentialStore.SaveCredentials(ctx, messagingConnectionID(platform, conn.WorkspaceID), grantValues); err != nil {
			return false, errHost("messaging credential store failed: " + err.Error())
		}
	}
	r.mu.Lock()
	if r.connections[platform] == nil {
		r.connections[platform] = map[string]*MessagingConnection{}
	}
	r.connections[platform][conn.WorkspaceID] = &conn
	if token != "" {
		if r.tokens[platform] == nil {
			r.tokens[platform] = map[string]string{}
		}
		r.tokens[platform][conn.WorkspaceID] = token
	}
	// The Slack app id rides the grant (Bun identity.appId): the
	// transport checks interactivity payloads against it. The
	// driver registers here too, so Registry.Send can post to the
	// workspace right after the connect. The Discord app id rides
	// the grant the same way (Bun identity.appId, and the driver's
	// bot user id); its driver registers here too.
	var slackDriver *SlackDriver
	var discordDriver *DiscordDriver
	if platform == PlatformSlack {
		if appID := grantAppID(grantValues); appID != "" {
			if r.slackAppIDs == nil {
				r.slackAppIDs = map[string]string{}
			}
			r.slackAppIDs[conn.WorkspaceID] = appID
		}
		slackDriver = r.slackDriverForLocked(&conn)
	}
	if platform == PlatformDiscord {
		if discordAppID != "" {
			if r.discordAppIDs == nil {
				r.discordAppIDs = map[string]string{}
			}
			r.discordAppIDs[conn.WorkspaceID] = discordAppID
		}
		discordDriver = r.discordDriverForLocked(&conn)
	}
	r.mu.Unlock()
	// The opaque connection id lives in the durable connections
	// table (Bun ensureConnection at grant open): adopt the stored
	// row or mint one. Best-effort — the connection works without
	// it, it is only unreachable by opaque id.
	r.ensureMessagingConnectionID(ctx, platform, conn.WorkspaceID, conn.WorkspaceName)
	if slackDriver != nil {
		r.RegisterDriver(conn.WorkspaceID, slackDriver)
	}
	if discordDriver != nil {
		r.RegisterDriver(conn.WorkspaceID, discordDriver)
	}
	// Learn the bot id and app id from Slack (Bun identify at
	// connection start): the grant never carries the bot id, and
	// without it messages addressed to the bot by id never reach
	// an agent. A transient failure arms the 30s retry and reports
	// "reconnecting" (Bun #startConnection); a terminal auth error
	// reports "invalid_token" with no retry.
	if platform == PlatformSlack {
		if _, err := r.IdentifySlack(ctx, conn.WorkspaceID); err != nil {
			if r.Logf != nil {
				r.Logf("slack identify for workspace=%s failed: %v", conn.WorkspaceID, err)
			}
			r.handleSlackIdentifyFailure(conn.WorkspaceID, err)
		}
	}
	return true, nil
}

// grantAppID reads the app id out of a Slack grant's credential
// values ("" when the grant carries none).
func grantAppID(values map[string]string) string {
	if values == nil {
		return ""
	}
	return values["appId"]
}

// Disconnect removes a workspace connection, its driver, its token
// and its sealed credentials. For Slack the bot token is revoked at
// Slack first (auth.revoke, best-effort like the Bun: a revoke
// failure only warns and never aborts the disconnect), while the
// token is still known. For Telegram the bot leaves the chat through
// the ingress first (leaveChat, best-effort like the Bun). The store
// entry goes next: a store failure aborts the disconnect (like the
// GitHub disconnect), so a token on disk cannot outlive the
// connection in memory.
func (r *Registry) Disconnect(ctx context.Context, platform Platform, workspaceID string) error {
	r.mu.Lock()
	conn, ok := r.connections[platform][workspaceID]
	token := r.tokens[platform][workspaceID]
	r.mu.Unlock()
	if !ok {
		return errNotFound("messaging workspace not found")
	}
	if platform == PlatformSlack && token != "" && r.SlackAPI != nil {
		if err := r.SlackAPI.RevokeToken(ctx, token); err != nil && r.Logf != nil {
			r.Logf("connectors: slack auth.revoke failed: %v", err)
		}
	}
	if platform == PlatformTelegram && conn.BotUserID != nil && *conn.BotUserID != "" {
		r.leaveTelegramChat(ctx, *conn.BotUserID, workspaceID)
	}
	if r.CredentialStore != nil {
		if err := r.CredentialStore.DeleteCredentials(ctx, messagingConnectionID(platform, workspaceID)); err != nil {
			return errHost("messaging credential store failed: " + err.Error())
		}
	}
	r.mu.Lock()
	connectionID := r.connectionIDs[messagingConnectionKey(platform, workspaceID)]
	delete(r.connections[platform], workspaceID)
	delete(r.drivers[platform], workspaceID)
	delete(r.tokens[platform], workspaceID)
	delete(r.slackAppIDs, workspaceID)
	// The bot id was learned from the revoked token: it goes with
	// the connection, so a later re-connect re-identifies instead
	// of trusting a stale id. A pending identify retry goes too —
	// its next wake would find no connection and exit, but
	// cancelling here stops the wait at once instead of in 30s.
	delete(r.slackBotIDs, workspaceID)
	r.cancelSlackIdentifyRetryLocked(workspaceID)
	r.mu.Unlock()
	// The durable row stays, flipped to disabled (Bun
	// updateConnection {enabled: false} on disconnect): the id
	// keeps resolving, but with no live connection the post
	// answers not-running. Best-effort — a store failure only
	// logs; the disconnect itself already happened.
	if connectionID != "" {
		r.dropMessagingConnectionID(platform, workspaceID, connectionID)
		if r.MessagingConnections != nil {
			enabled := false
			if err := r.MessagingConnections.UpdateMessagingConnection(ctx, connectionID, teamapi.MessagingConnectionChanges{Enabled: &enabled, ClearLastErrorCode: true}); err != nil && r.Logf != nil {
				r.Logf("connectors: messaging connection %s disable failed: %v", connectionID, err)
			}
		}
	}
	return nil
}

// Reconnect issues a fresh connect page for an existing workspace.
func (r *Registry) Reconnect(ctx context.Context, platform Platform, workspaceID string) (MessagingPage, error) {
	r.mu.Lock()
	_, ok := r.connections[platform][workspaceID]
	r.mu.Unlock()
	if !ok {
		return MessagingPage{}, errNotFound("messaging workspace not found")
	}
	return r.Connect(ctx, platform, "")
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
// A Telegram workspace must be live (enabled and not removed): a
// removed chat keeps its record but has no transport, so the send
// fails honestly instead of going out through a stale driver.
func (r *Registry) Send(ctx context.Context, platform Platform, workspaceID string, msg OutgoingMessage) (string, error) {
	if platform == PlatformTelegram {
		r.mu.Lock()
		conn, ok := r.connections[platform][workspaceID]
		live := ok && conn.Enabled && conn.State != "removed"
		r.mu.Unlock()
		if !live {
			return "", errUnsupported("no live telegram driver is configured for this workspace")
		}
	}
	r.mu.Lock()
	driver, ok := r.drivers[platform][workspaceID]
	r.mu.Unlock()
	if !ok {
		return "", errUnsupported(fmt.Sprintf("no %s driver is configured for this workspace", platform))
	}
	return driver.Send(ctx, msg)
}
