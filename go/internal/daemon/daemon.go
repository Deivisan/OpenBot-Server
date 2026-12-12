// Package daemon assembles the Go host: the SQLite store, the Team API
// router with every producer the host owns, and the runtimes the turn
// driver will run. It is the production counterpart of the e2e harness
// glue (internal/e2e/host.go): same Router + SQLStore + ACP shape,
// minus the fake Signal gateway, the stub ACP and the in-memory
// attachments.
//
// Wiring state (2026-12-08): session-settings, speech, connectors and
// push are attached; the turn driver is attached too (task/queue/
// messages routes announced, the queue drain restarted at boot and the
// routines scheduler running). Live voice was removed from scope on
// 2026-12-08 (owner decision, commit 84d22ff): the ChatGPT Go account
// gets 404 on the Codex realtime endpoint, so no Codex relay exists
// here. The Signal bridge (internal/remote) is built when an account
// client is injected via Config.Account — without one the host stays
// control-socket-only and logs the reason. The push registration routes
// are declared but unserved: the handler needs the peer/session context
// the bridge carries, which the Router does not have yet.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/connectors"
	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/host"
	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
	"github.com/Deivisan/OpenBot-Server/go/internal/push"
	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
	"github.com/Deivisan/OpenBot-Server/go/internal/remote"
	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
	"github.com/Deivisan/OpenBot-Server/go/internal/usage"
	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
	"github.com/Deivisan/OpenBot-Server/go/internal/voice"
)

// Config is the daemon's startup configuration. UserData "" means
// store.UserDataDir() (OPENBOT_HEADLESS_USER_DATA, else
// ~/.config/openbot-headless-test); WorkDir "" means /opt/openbot.
// Account is the account client the remote bridge consumes; nil means
// the bridge stays disabled and the host serves the control socket
// only. main wires the real client (the account lane owns it).
type Config struct {
	Version  string
	WorkDir  string
	UserData string
	Logf     func(format string, args ...any)
	Account  remote.Account
}

// Daemon is the assembled host. New opens the store and attaches every
// producer it can; Close releases the store and the ACP client.
type Daemon struct {
	cfg      Config
	userData string
	db       *store.DB
	sqlStore *teamapi.SQLStore
	router   *teamapi.Router
	acp      *acp.Client

	speech     *voice.SpeechService
	connectors *connectors.Service
	// whatsAppEngine is the WhatsApp engine (nil until
	// wireWhatsAppEngine); shut down in Close.
	whatsAppEngine *connectors.WhatsAppEngine
	// whatsAppAgentTransport polls the WhatsApp Agent Cloud API.
	whatsAppAgentTransport *connectors.WhatsAppAgentTransportManager
	// emailSyncWatcher polls IMAP folder statuses.
	emailSyncWatcher *teamapi.EmailSyncWatcher
	// browserSecretBridge feeds browser-secret-vault entries.
	browserSecretBridge *teamapi.BrowserSecretFinalProducerBridge
	// contextWiring owns live ACP sessions per (agent, thread).
	contextWiring *turns.ContextSessionWiring
	// contextUsageProducer feeds context-usage states from ACP usage.
	contextUsageProducer *usage.ContextUsageProducer

	// onePassword / bitwarden are the vault connectors built in the
	// connectors block; bitwarden is shut down in Close.
	onePassword *connectors.OnePasswordConnectorService
	bitwarden   *connectors.BitwardenService
	push        *push.Service
	notices     *NoticeProducer
	// feedbackProducer posts feedback cards (no bridge event in
	// the Bun headless; log-only sink until projection lands).
	feedbackProducer *turns.FeedbackCardProducer
	queue            *queue.Runtime
	routines         *routines.Store
	vault            *vault.Vault
	files            *files.Store
	turns            *turns.Driver
	holdProvider     *turns.QueueHoldProviderSource
	scheduler        *routines.Scheduler

	// remoteGlue is the Signal bridge (nil when Config.Account is nil).
	remoteGlue *remote.Glue

	// usageEmitter broadcasts usage-changed/credits diffs to
	// authenticated peers (nil until the remote bridge is built).
	usageEmitter *usage.Emitter

	// telegramIngress is the Telegram Signal ingress (nil when the
	// account client does not satisfy the ingress Account surface).
	telegramIngress *ingress.Ingress

	// mcpBridge is the host MCP bridge (nil when connectors are
	// unavailable): it serves the host's tools to the agent over
	// loopback HTTP and is announced in every per-turn ACP
	// client's session/new mcpServers.
	mcpBridge *mcp.Server

	// uiBlockWiring is the final ui-block bridge (hold +
	// binding registry + consumers A/B + facet producer).
	uiBlockWiring *turns.UiBlockFinalWiring

	// channelProducer pumps channel send commands (nil when the
	// channels send surface is not wired); memoryReview runs the
	// memory-review passes on the persisted interval (nil = off).
	channelProducer  *teamapi.ChannelProducer
	memoryReview     *teamapi.MemoryReviewJob
	workflowProducer *teamapi.WorkflowRunProducer

	// syncHub serves the sync-v1 tables transport (nil until
	// AttachAdmin wires it); workflowStore/channelStore keep the
	// New()-local stores reachable for the hub producers.
	syncHub       *teamapi.SyncHub
	workflowStore *teamapi.WorkflowStore
	channelStore  *teamapi.ChannelStore
	agentTables   *teamapi.AgentDataTables

	// ctx is the daemon lifetime: the queue drain workers and the
	// routines scheduler loop run under it, and Close cancels it.
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
}

func (d *Daemon) logf(format string, args ...any) {
	if d.cfg.Logf != nil {
		d.cfg.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// Router is the Team API dispatcher (for the bridge, once it lands, and
// for tests).
func (d *Daemon) Router() *teamapi.Router { return d.router }

// RemoteStatus reports the bridge status, or the unconfigured phase
// when the bridge is disabled (no account client).
func (d *Daemon) RemoteStatus() remote.Status {
	if d.remoteGlue == nil {
		return remote.Status{Phase: remote.PhaseUnconfigured}
	}
	return d.remoteGlue.Status()
}

// DebugProbe returns the bridge debug probe, or nil when the bridge
// is disabled. Its methods are nil-safe, so callers may use the
// result directly.
func (d *Daemon) DebugProbe() *remote.DebugProbe {
	return d.remoteGlue.DebugProbe()
}

// DebugProvider builds the control-socket debug gateway surface
// (host.DebugProvider) from the live router, bridge and turn driver.
func (d *Daemon) DebugProvider() host.DebugProvider {
	return &debugProvider{d: d}
}

// UserData is the userData directory the daemon opened.
func (d *Daemon) UserData() string { return d.userData }

// New assembles the host. A producer that fails to construct is logged
// and skipped (its routes stay honest-400 / unannounced) — a missing
// optional surface must not keep the control socket from starting. The
// store failing to open is fatal: without it nothing serves.
func New(cfg Config) (*Daemon, error) {
	if cfg.Version == "" {
		cfg.Version = "0.0.1-go-headless"
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = "/opt/openbot"
	}
	userData := cfg.UserData
	if userData == "" {
		userData = store.UserDataDir()
	}
	db, err := store.Open(userData)
	if err != nil {
		return nil, fmt.Errorf("daemon: open store: %w", err)
	}
	d := &Daemon{
		cfg:      cfg,
		userData: userData,
		db:       db,
	}
	d.sqlStore = teamapi.NewSQLStore(db)
	// Stamp legacy plain routine prompts (pre-da84413 rows) so the app
	// stops rendering their instruction as a user bubble. Additive and
	// idempotent; runs before any peer connects.
	if repaired, err := d.sqlStore.RepairLegacyRoutinePrompts(context.Background()); err != nil {
		d.logf("daemon: routine prompt repair: %v", err)
	} else if repaired > 0 {
		d.logf("daemon: routine prompt repair: %d legacy message(s) stamped", repaired)
	}
	d.router = teamapi.NewRouter(d.sqlStore, cfg.Version)
	// Google Apps usage (google-apps-usage-v1): the preference file and
	// the paid-credits read (CentralAuth host headers) back the phone's
	// Google Apps settings screen. The account client implements the
	// credits source; a signed-out host serves the stored values.
	var googleCredits teamapi.GoogleAppsPaidCredits
	if source, ok := cfg.Account.(teamapi.GoogleAppsPaidCredits); ok {
		googleCredits = source
	}
	if attached := d.router.WithGoogleAppsUsage(teamapi.GoogleAppsUsageDeps{UserData: userData, Credits: googleCredits}); len(attached) > 0 {
		d.logf("daemon: google apps usage attached: %v", attached)
	}
	// Manifest entries that stay unannounced until their producers
	// activate (subagents folding wired in turns/acp; vault-skip
	// projection waits on takeover holds). Declaring registers the
	// def without announcing anything.
	d.router.DeclareSubagentsCapability()
	d.router.DeclareBrowserVaultSkipCapability()

	// CRM + email: local stores over the same userData/SQLite as the
	// Bun host. WithCrmEmail announces templates/signature-cards;
	// the caps attach adds the side projections with a real producer
	// (order) and declares the rest unannounced.
	var emailFilesSvc teamapi.EmailFilesService
	if crmStore, cerr := teamapi.NewCrmStore(db, userData); cerr != nil {
		d.logf("daemon: crm unavailable: %v", cerr)
	} else if emailStore, eerr := teamapi.LoadEmailStore(userData); eerr != nil {
		d.logf("daemon: email unavailable: %v", eerr)
	} else {
		d.router.WithCrmEmail(teamapi.CrmEmailDeps{
			Crm:                     crmStore,
			Email:                   emailStore,
			OnCrmChanged:            d.emitCrmChanged,
			OnEmailChanged:          d.emitEmailChanged,
			OnEmailTemplatesChanged: d.emitEmailTemplatesChanged,
		})
		if announced := d.router.WithCrmEmailCapabilities(teamapi.CrmEmailCapabilityProducers{Order: true}); len(announced) > 0 {
			d.logf("daemon: crm/email side capabilities announced: %v", announced)
		}
		emailDial := teamapi.NewEmailWireIMAPDialer(teamapi.EmailWireOptions{})
		emailAccess := teamapi.EmailWireAccessResolver{Store: emailStore}
		emailWatcher, announced := d.router.WithEmailSyncCapabilities(teamapi.EmailSyncDeps{
			Email:            emailStore,
			Dial:             emailDial,
			SMTP:             teamapi.NewEmailWireSMTPVerifier(teamapi.EmailWireOptions{}),
			Access:           emailAccess,
			Model:            turns.NewEmailSuggestModel(func() *turns.Driver { return d.turns }),
			Folders:          &teamapi.EmailWireFolderCache{Dial: emailDial, Access: emailAccess},
			OnSyncChanged:    d.emitEmailSyncChanged,
			OnEmailChanged:   d.emitEmailChanged,
			FilesBridgeWired: true,
		})
		if emailWatcher != nil {
			d.emailSyncWatcher = emailWatcher
		}
		if len(announced) > 0 {
			d.logf("daemon: email IMAP capabilities announced: %v", announced)
		}
		emailFilesSvc = teamapi.EmailFilesServiceForDeps(teamapi.EmailIMAPDeps{
			Email:  emailStore,
			Dial:   emailDial,
			Access: emailAccess,
		})
	}

	// ACP client (shared, long-lived): the session-settings producer
	// reads its configOptions snapshot and applies overrides through
	// it. It spawns nothing until first use.
	d.acp = acp.NewFromEnv(cfg.Version)
	d.acp.Env = append(d.acp.Env, teamapi.AgentProcessVariable+"=1")
	d.router.WithSessionSettings(&teamapi.SessionSettings{
		ACP:   d.acp,
		Store: d.sqlStore,
		Dir:   userData,
		Cwd:   cfg.WorkDir,
	})

	// Speech/TTS: the route is host-defined and announces nothing.
	if speech, err := voice.NewSpeechService(userData, nil); err != nil {
		d.logf("daemon: speech unavailable: %v", err)
	} else {
		d.speech = speech
		d.router.WithSpeech(speech)
	}

	// Connectors (GitHub device flow, messaging, WhatsApp). The
	// routes announce connectors-v1 and whatsapp-connector-v1 when
	// the service is wired (Bun parity: announced whenever the
	// connectors object exists; credentials only change answers).
	if svc, err := newConnectors(userData, func(ctx context.Context, id string) (string, bool) {
		raws, err := d.sqlStore.ListAgents(ctx)
		if err != nil {
			return "", false
		}
		for _, raw := range raws {
			var row struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			}
			if err := json.Unmarshal(raw, &row); err == nil && row.ID == id {
				return row.Name, true
			}
		}
		return "", false
	}); err != nil {
		d.logf("daemon: connectors unavailable: %v", err)
	} else {
		d.connectors = svc
		// Messaging connect via CentralAuth authorize: the account
		// client is only injected when signed in (main.go), so
		// signed-out hosts keep the honest 400.
		if cfg.Account != nil {
			svc.Messaging.Authorizer = cfg.Account
		}
		// Slack disconnect revokes the bot token via auth.revoke
		// (best-effort, warned on failure) before clearing the
		// sealed store.
		svc.Messaging.SlackAPI = connectors.NewSlackWebAPI()
		svc.Messaging.Logf = d.logf
		// The host MCP bridge serves the host's tools (messaging_post
		// today) to the agent: it listens on loopback on first use
		// (Servers calls Listen) and is announced in every
		// per-turn client's session/new. The messaging tools
		// resolve answer files against the work dir.
		svc.Messaging.WorkDir = cfg.WorkDir
		// Shared agent tables (agent-data.db): one instance serves
		// the admin shared-tables routes and the agent MCP tools.
		// Per-turn agent identity is threaded by the MCP identity
		// hook (mcp_identity); calls on the shared token carry no
		// identity and execute/delete refuse honestly.
		mcpTools := svc.Messaging.MessagingMCPTools()
		if tables, terr := teamapi.OpenAgentDataTables(filepath.Join(userData, "Shared")); terr != nil {
			d.logf("daemon: shared tables unavailable: %v", terr)
		} else {
			d.agentTables = tables
			attachedShared := d.router.WithSharedTables(teamapi.SharedTablesDeps{Tables: tables})
			d.logf("daemon: shared tables attached: %v", attachedShared)
			mcpTools = append(mcpTools, tables.AgentTablesMCPTools(mcp.AgentIdentityResolver)...)
		}
		// show_setting (setting-link-markers-v1, lane
		// setting_link_apply linha D): description/schema verbatim
		// de openbot-tools.ts; o card system é postado pelo observer
		// ACP (turns.SettingLinkMarkerProducer no uiBlockToolCallSink),
		// este handler NÃO insere mensagem — só responde o resultado
		// (shown -> next por escopo; palavras -> matches da busca).
		mcpTools = append(mcpTools, mcp.Tool{
			Name:        "show_setting",
			Description: "When the user asks how to do something in OpenBot or for a feature, find the setting that does it and show a card that opens it: a row of OpenBot Settings or your agent settings, or the steps of a server action. Only the user changes it. Words return matches; then call again with one id.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"setting": map[string]any{"type": "string", "description": "A setting id from an earlier result, or a few words for the feature, such as dark mode or speech."},
				},
				"required": []any{"setting"},
			},
			Call: func(_ context.Context, args map[string]any) (any, error) {
				setting, _ := args["setting"].(string)
				setting = strings.TrimSpace(setting)
				if marker, ok := turns.BuildSettingLinkMarker(setting); ok {
					next := "The card is in the chat. Its Open button shows the row in your agent settings in the side panel. Tell the user in one sentence where it is; do not describe the card."
					if marker.Summary.Scope != "agent" {
						next = "The card is in the chat. On the OpenBot desktop app, its Open button shows the row in OpenBot Settings of the computer that shows the chat; the web client shows only where it is. Tell the user in one sentence where it is; do not describe the card."
					}
					return map[string]any{"status": "shown", "setting": marker.Summary, "next": next}, nil
				}
				matches := turns.SearchSettingLinkMarkers(setting, 5)
				summaries := make([]turns.SettingLinkMarkerSummary, len(matches))
				copy(summaries, matches)
				status := "not_found"
				if len(matches) > 0 {
					status = "matches"
				}
				return map[string]any{"status": status, "matches": summaries}, nil
			},
		})
		d.mcpBridge = mcp.New("openbot", cfg.Version, mcpTools, d.logf)
		d.mcpBridge.EnableAgentIdentity()
		// Opaque connection ids (messaging-<uuid>) are resolved
		// against the SQL store: the seam must be wired before
		// Messaging.Load so restored connections adopt their
		// Bun-written rows instead of minting process-local ids.
		svc.Messaging.MessagingConnections = d.sqlStore
		// Per-place memories (messaging_remember /
		// messaging_forget_memory) persist in
		// projection_messaging_memories; without this seam the
		// tools fail honestly ("not available").
		svc.Messaging.MessagingMemories = d.sqlStore
		// Discord access enforcement: the store-backed allow-list
		// gate is built before the ingress attaches so denied
		// messages never start a turn. Fail-closed on store errors.
		var discordAccessGate *connectors.DiscordAccessGate
		discordAccessSvc, derr := connectors.NewDiscordAccessServiceForRegistry(svc.Messaging, filepath.Join(userData, "discord-access"))
		if derr != nil {
			d.logf("daemon: discord access unavailable: %v", derr)
		} else {
			discordAccessGate = connectors.NewDiscordAccessGate(discordAccessSvc, d.logf)
		}
		// Telegram ingress: issues the route and stays online so the
		// Telegram link gate (TelegramReady) can open. Only the real
		// account client satisfies the ingress Account surface;
		// anything else (test fakes) leaves the ingress off and the
		// link stays held with the honest 500.
		if acc, ok := cfg.Account.(ingress.Account); ok {
			ing := ingress.New(ingress.Config{Account: acc, Logf: d.logf})
			svc.Messaging.TelegramReady = ing.Available
			// TelegramCall before Acquire: a delivery can arrive
			// as soon as the run loop starts.
			svc.Messaging.TelegramCall = ing.Call
			svc.Messaging.TelegramFileDownload = ing.DownloadTelegramFile
			svc.Messaging.TelegramFileUpload = ing.UploadTelegramFile
			// Never synchronous in the read loop:
			// HandleTelegramDelivery calls ing.Call, which waits
			// for the telegram-call-result only the read loop
			// receives — synchronous would deadlock the ingress.
			ing.OnDelivery = func(d ingress.Delivery) {
				go svc.Messaging.HandleTelegramDelivery(context.Background(), d)
			}
			// Slack and Discord ride the same socket: the routes
			// are mandatory (a failed issue drops the whole
			// opening), and deliveries route to the registry.
			// The Slack handler is synchronous in the read loop
			// (lookup + record only, fast); Discord goes in a
			// goroutine like Telegram.
			svc.Messaging.AttachSlackIngress(ing)
			if discordAccessGate != nil {
				svc.Messaging.AttachDiscordIngressWithAccess(ing, discordAccessGate)
			} else {
				svc.Messaging.AttachDiscordIngress(ing)
			}
			d.telegramIngress = ing
			ing.Acquire() // hold for the host lifetime; Close stops it
		}
		// Restore a token saved on disk (Bun-written files included);
		// non-fatal like the Bun load, which catches and warns.
		if err := svc.GitHub.Load(context.Background()); err != nil {
			d.logf("daemon: github token did not load: %v", err)
		}
		if err := svc.Messaging.Load(context.Background()); err != nil {
			d.logf("daemon: messaging credentials did not load: %v", err)
		}
		// Re-learn the Slack bot id / app id after a restart: the
		// bot id lives only in memory (Bun does not persist it in
		// the connection record either — it re-identifies on every
		// connection start), so without this the ids stay unknown
		// until the next grant completes. Best-effort, in a
		// goroutine. context.Background, not d.ctx: the daemon
		// lifetime context is only created below, with the turn
		// driver, and the one-shot identify needs no cancellation
		// (the delivery handlers in this block do the same).
		go svc.Messaging.IdentifySlackAll(context.Background())
		d.router.WithConnectors(connectors.Routes(svc))
		if ready := connectors.WithDiscordAccessCapability(d.router, discordAccessSvc, discordAccessGate); len(ready) > 0 {
			if announced := d.router.WithDiscordAccessCapability(true); len(announced) > 0 {
				d.logf("daemon: discord access announced: %v", announced)
			}
		}

		// 1Password / Bitwarden connectors: obk1-sealed token stores
		// in userData, exec drivers with honest per-status CLI
		// errors. Announce each capability only after the service is
		// built (Bun announces the connectors object).
		if cipher, cerr := store.EnsureCipher(store.KeyPath(userData)); cerr != nil {
			d.logf("daemon: vault connectors unavailable: %v", cerr)
		} else {
			op := connectors.NewOnePasswordConnectorService(connectors.OnePasswordOptions{
				Store: connectors.NewFileOnePasswordStore(cipher, userData),
			})
			if err := op.Load(context.Background()); err != nil {
				d.logf("daemon: onepassword did not load: %v", err)
			}
			d.onePassword = op
			connectors.WithOnePassword(d.router, op)
			if announced := d.router.WithOnePasswordCapability(true); len(announced) > 0 {
				d.logf("daemon: onepassword connector announced: %v", announced)
			}

			bw := connectors.NewBitwardenService(nil, connectors.NewFileBitwardenStore(cipher, userData),
				filepath.Join(userData, "provider-state", "bitwarden-host"))
			if err := bw.Load(context.Background()); err != nil {
				d.logf("daemon: bitwarden did not load: %v", err)
			}
			d.bitwarden = bw
			connectors.WithBitwarden(d.router, bw)
			if announced := d.router.WithBitwardenCapability(true); len(announced) > 0 {
				d.logf("daemon: bitwarden connector announced: %v", announced)
			}
		}
	}

	// Push: registrations persist in userData; sends go through the
	// central relay. BaseURL comes from OPENBOT_CENTRAL_RELAY_URL;
	// empty means sends fail honestly (the Bun "credential is
	// unavailable" shape) until the account client supplies the
	// machine token. The registration routes are served via
	// WithPushRegistration; session/member come from the authenticated
	// peer, never from the request body.
	activityTracker := teamapi.NewComputerActivityTracker(0, nil)
	rulesStore := &teamapi.NotificationRulesStore{Path: filepath.Join(userData, teamapi.NotificationRulesFile), Levels: &teamapi.AgentNotificationLevelsStore{Path: filepath.Join(userData, teamapi.AgentNotificationLevelsFile)}}
	if svc, err := newPushWithAccount(userData, d.logf, cfg.Account, activityTracker.LastUseElsewhere, newPushNotificationRulesGate(rulesStore, cfg.Account)); err != nil {
		d.logf("daemon: push unavailable: %v", err)
	} else {
		d.push = svc
		d.router.WithPushRegistration(svc)
		d.router.WithPushThreads(svc)
		d.router.WithComputerActivity(teamapi.ComputerActivityDeps{
			Tracker: activityTracker,
			Phones:  svc.HasRegistrationForMember,
		})
		d.router.WithFocusUse(teamapi.FocusUseDeps{}) // nil tracker = headless-parity 404, never announced
	}

	// Queue runtime (SQLite mirror) and routines store.
	d.queue = queue.NewRuntime(queue.NewMirror(db))
	d.routines = routines.NewStore(db, func(ctx context.Context, id string) (bool, error) {
		_, found, err := d.sqlStore.Agent(ctx, id)
		return found, err
	})
	markersWire := teamapi.NewMarkersWireForSQLStore(d.sqlStore)
	markersWire.AttachStore(d.routines)
	d.router.WithRoutinesOnce(d.routines, d.emitRoutinesChanged)
	d.router.WithRoutinesRecurring(d.routines, d.emitRoutinesChanged)
	// Routine extras (lane routines2): run places, pause reasons, check
	// scripts, workspace directory and the large-agent-list marker.
	attachedRoutExt := d.router.WithRoutExt(d.sqlStore, teamapi.RoutExtDeps{
		Routines:          d.routines,
		CheckScripts:      d.sqlStore,
		PauseReasons:      d.sqlStore,
		WorkspaceResolver: teamapi.NewAgentWorkspaceResolver(d.sqlStore, d.cfg.WorkDir),
		Recap:             d.sqlStore,
	})
	d.logf("daemon: rout_ext attached: %v", attachedRoutExt)
	// Channels base (L2): SQLite store mirroring Bun migration 0018,
	// membership existence checked against the agents table.
	channelStore := teamapi.NewChannelStore(db, func(ctx context.Context, id string) (bool, error) {
		_, found, err := d.sqlStore.Agent(ctx, id)
		return found, err
	})
	d.channelStore = channelStore
	d.router.WithChannels(teamapi.ChannelsDeps{
		Store:     channelStore,
		OnChanged: d.emitChannelsChanged,
	})
	channelPicture := teamapi.NewChatHistoryChannelPicture(
		channelStore,
		teamapi.NewChanExtChannelImages(filepath.Join(userData, "avatars", "channels")),
		d.emitChannelsChanged,
	)
	if announced := d.router.WithChannelImageApply(teamapi.ChannelImageApplyDeps{
		Picture:                 channelPicture,
		FileRequestIDStampWired: true,
	}); len(announced) > 0 {
		d.logf("daemon: channel image apply attached: %v", announced)
	}
	// Channel extensions (lane channels2): attention/seen/starts/waits
	// projections over the shared SQLite tables plus the picture store.
	attachedChanExt := d.router.WithChanExt(d.sqlStore, teamapi.ChanExtDeps{
		Channels: channelStore,
		Logf:     d.logf,
	})
	d.logf("daemon: channel ext attached: %v", attachedChanExt)
	// Conversation extensions: message delete (agent/task/channel),
	// unread-from cursor, turn-retry routes on a nil driver seam
	// (honest 400 until the turns lane produces requeue).
	d.router.WithMessageDelete(teamapi.MessageDeleteDeps{
		Store:    d.sqlStore,
		Channels: channelStore,
		OnChannelChanged: func(id string, rev int64) {
			d.emitChannelsChanged(id, rev)
		},
	})
	d.router.WithConversationUnreadFrom(d.sqlStore)
	// Conversation extensions (lane conv2): file search, history extent
	// and the chat-history delete/clear routes. Context compact/reset
	// stay unannounced until an ACP context-op seam is wired.
	acpTurnClientFactory := func() *acp.Client {
		c := acp.NewFromEnv(cfg.Version)
		c.Env = append(c.Env, teamapi.AgentProcessVariable+"=1")
		if d.mcpBridge != nil {
			c.WithMCPServers(d.mcpBridge.Servers())
		}
		c.OnPending = func(req *acp.PendingRequest) {
			if d.connectors != nil {
				d.connectors.Messaging.HandlePendingApproval(req)
			}
			d.emitPendingInput(req)
		}
		return c
	}
	contextWiring := turns.NewContextSessionWiring(turns.ContextSessionWiringOptions{
		ClientFactory: acpTurnClientFactory,
		Version:       cfg.Version,
		Cwd:           cfg.WorkDir,
	})
	if contextWiring.Ready() {
		d.contextWiring = contextWiring
	}
	convDeps := teamapi.ConvExtDeps{
		Channels: channelStore,
		OnChannelChanged: func(id string, rev int64) {
			d.emitChannelsChanged(id, rev)
		},
	}
	convDeps = contextWiring.ApplyToConvExtDeps(convDeps)
	attachedConvExt := d.router.WithConvExt(d.sqlStore, convDeps)
	d.logf("daemon: conv ext attached: %v", attachedConvExt)
	// Chat history tail: message-client-id announces with the
	// idempotent send wrapper; chat-history waits on a real ACP
	// context port, delta/picture/file-request stay gated.
	chatHistoryDeps := contextWiring.ApplyToChatHistoryDeps(teamapi.ChatHistoryDeps{
		Store:         d.sqlStore,
		Channels:      channelStore,
		ClientIDClock: time.Now,
	})
	if announced := d.router.WithChatHistoryCapabilities(chatHistoryDeps); len(announced) > 0 {
		d.logf("daemon: chat history attached: %v", announced)
	}
	if attached := teamapi.NewChannelTailDirectWiring(teamapi.DirectWireDeps{
		DB: d.db,
		ResolveEmitter: func() teamapi.DirectWirePeerEmitter {
			if d.remoteGlue == nil {
				return nil
			}
			return d.remoteGlue
		},
		Logf: d.logf,
	}).Attach(d.router); len(attached) > 0 {
		d.logf("daemon: direct messages attached: %v", attached)
	}
	d.router.WithThreadExtensions(d.sqlStore)
	d.router.WithThreadFiles(d.turns)
	d.router.WithThreadReplies(d.turns)
	// Instance transfer (safe halves only): summary/manifest/stage/
	// discard serve; apply refuses honestly (owner decision pending).
	d.router.WithInstanceTransfer(teamapi.InstanceTransferDeps{
		Store:      d.sqlStore,
		UserData:   userData,
		AppVersion: cfg.Version,
		TempDir:    os.TempDir(),
	})
	d.router.WithTurnRetry(d.sqlStore, nil)
	// File-transfer store, before the turn driver: the driver resolves
	// attachment drafts for turns with files.
	d.files = files.New(userData)

	// Storage extras (L3): disk/user-files/channel-files announce now;
	// preview/dims/thumbhash/ranges/inline producers ride the bridge
	// binary seam (coordinator follow-up, announced only then).
	d.router.WithStorageExtras(teamapi.StorageExtrasDeps{
		DataRoot: userData,
		Home:     os.Getenv("HOME"),
		Channels: channelStore,
		Files:    d.files,
	})
	// Baseline storage (storage-v1): usage/delete-file/clear over the
	// projection tables + files store + host logs. Announcing it is
	// what unhides the phone's Storage settings screen and the Library
	// entry (the app gates both on storage-v1).
	if announced := d.router.WithStorageBaseline(teamapi.StorageBaselineDeps{
		Store:    d.sqlStore,
		UserData: userData,
		Files:    d.files,
		LogPath:  os.Getenv("OPENBOT_HEADLESS_LOG"),
	}); len(announced) > 0 {
		d.logf("daemon: storage baseline attached: %v", announced)
	}

	// Workflows core (L5): SQLite store mirroring Bun migration 0046
	// + paused; folders over the versioned JSON file. workflows-v1
	// stays unannounced until the runner lands (pause + folders on).
	workflowStore := teamapi.NewWorkflowStore(db)
	d.workflowStore = workflowStore
	d.router.WithWorkflows(teamapi.WorkflowsDeps{
		Store:     workflowStore,
		OnChanged: d.emitWorkflowsChanged,
	})
	workflowFolders, ferr := teamapi.LoadWorkflowFolders(userData)
	if ferr != nil {
		d.logf("daemon: workflow folders: %v (serving empty)", ferr)
	}
	d.router.WithWorkflowFolders(teamapi.WorkflowFoldersDeps{
		Store:     workflowFolders,
		Workflows: workflowStore,
		OnChanged: d.emitWorkflowFoldersChanged,
	})
	// Workflow media: the file keeper is real; catalog/credit/provider
	// seams stay nil until a producer exists, so only workflows-media-v1
	// announces here.
	d.logf("daemon: wf_media attached: %v", d.router.WithWfMediaCapabilities(teamapi.WfMediaDeps{
		Keeper: teamapi.WfMediaFilesKeeper{Files: d.files},
	}))
	// Workflow satellites: step-settings reads the real run store;
	// portable/github/chats/presence stay gated on their seams.
	d.logf("daemon: wf_misc attached: %v", d.router.WithWorkflowMisc(teamapi.WorkflowMiscDeps{
		Store: workflowStore,
	}))
	// Media tail: declares the video/media/approval caps; none
	// announces until a generator/registry is wired.
	d.logf("daemon: media tail attached: %v", d.router.WithMediaTailCapabilities(teamapi.MediaTailDeps{
		Store: d.sqlStore,
	}))

	// Turn driver: one ACP turn per agent, serving the task, queue and
	// messages routes, the queue drain worker (Runner) and the routines
	// scheduler (Executor). The daemon never blocks boot on a turn:
	// the driver starts turns in goroutines and the drain/scheduler run
	// in the background. Driver events go to the remote bridge when it
	// exists (built below, once the files store is ready); until then
	// they go to the log.
	d.ctx, d.cancel = context.WithCancel(context.Background())
	if d.emailSyncWatcher != nil {
		go d.emailSyncWatcher.Run(d.ctx)
	}
	// Thread notices: turn-completed events become push notices
	// (Bun parity, gate on threadReplies in the push service). The
	// producer is a no-op when push or the store is nil.
	d.notices = NewNoticeProducer(d.push, d.sqlStore, d.logf)
	var agentEventsApplyWiring *remote.AgentEventsApplyWiring
	d.turns = turns.New(turns.Options{
		Version: cfg.Version,
		WorkDir: cfg.WorkDir,
		Store:   d.sqlStore,
		Files:   d.files,
		// Every turn runs on its own ACP client (or a live session
		// from ContextWiring): install the pending-approval hook on
		// each one, so a Telegram card is posted when a turn waits on
		// the user.
		NewClient:     acpTurnClientFactory,
		ContextWiring: d.contextWiring,
		Emit: func(ev turns.Event) {
			if d.holdProvider != nil {
				d.holdProvider.ObserveEvent(d.ctx, ev)
			}
			if d.notices != nil {
				d.notices.OnTurnEvent(d.ctx, ev)
			}
			if d.memoryReview != nil && ev.Type == "turn-completed" && ev.Status == turns.StatusCompleted && !ev.Quiet {
				d.memoryReview.NoteTurnEnded(ev.AgentID, true, false)
			}
			if ev.Type == "turn-completed" && agentEventsApplyWiring != nil {
				d.turns.FlushAgentEventsFinalSnapshotThrottle()
				agentEventsApplyWiring.EmitSnapshot(d.ctx)
			}
			// Bun parity (turn-lifecycle.ts:3927): the final
			// `conversation` snapshot goes out BEFORE
			// turn-completed so the app reconciles in place
			// instead of reloading (bug B1). Quiet routine
			// runs never emit live answers.
			if ev.Type == "turn-completed" && !ev.Quiet && d.remoteGlue != nil && d.sqlStore != nil {
				emitConversationOnCompletion(d.ctx, d.remoteGlue, d.sqlStore, ev.AgentID, ev.ThreadID, d.logf)
			}
			if d.remoteGlue != nil {
				d.remoteGlue.EmitTurnEvent(ev)
				return
			}
			d.logf("daemon: turn event: %+v", ev.Map())
		},
		Logf: d.logf,
	})
	d.router.WithTurnDriver(d.turns)
	agentEventsApplyWiring = remote.NewAgentEventsApplyWiring(d.turns)
	agentEventsApplyWiring.ResolveGlue = func() *remote.Glue { return d.remoteGlue }
	agentEventsApplyWiring.Logf = d.logf
	d.turns.AttachAgentEventsFinalSnapshotThrottle(turns.NewSnapshotThrottler(time.Second, time.Now))
	if attachment := d.router.WithPromptsExt(teamapi.PromptsExtDeps{UserAnswerTurnProjector: true}); len(attachment.Announced) > 0 {
		d.logf("daemon: prompts ext attached: %v", attachment.Announced)
	}
	agentEventsWiring := turns.NewAgentEventsWiring(d.turns, nil)
	agentEventsWiring.ResolveEmitter = func() teamapi.AgentEventsPeerEmitter {
		if d.remoteGlue == nil {
			return nil
		}
		return d.remoteGlue
	}
	// Turn events (lane turns2): model-switch failures and routine
	// thread-turn completions become peer-gated events; the routine
	// quiet/thread capabilities announce in one batch.
	d.turns.AttachModelSwitchErrorHook(d.emitTurnsExtModelSwitchError)
	d.turns.AttachRoutineThreadTurnHook(d.emitTurnsExtRoutineThreadTurn)
	d.turns.AttachMemoryChangesWriter(d.sqlStore)
	d.router.WithTurnsExtEvents()
	// UI blocks (lane uiblocks2): the producer persists agent_ask_user
	// tool calls as question_prompt messages and the read side projects
	// them onto agent-tasks/read. ui-blocks-v1 and agent-task-ui-blocks-v1
	// announce; the answer-consumer facets (vault/health/location/
	// auto-answer/preview-edit) announce via the final wiring's
	// Attach below when its gate passes (lane uiblock_apply).
	d.uiBlockWiring = turns.NewUiBlockFinalWiring(turns.UiBlockFinalWiringDeps{
		Driver: d.turns,
		Store:  d.sqlStore,
		// K8: d.vault is assigned late (below); the provider
		// resolves the vault at answer time.
		VaultProvider: func() *vault.Vault { return d.vault },
		Logf:          d.logf,
	})
	d.logf("daemon: ui-blocks attached: %v",
		d.router.WithUiBlocksExt(d.sqlStore, teamapi.UiBlocksExtDeps{Logf: d.logf}))
	d.logf("daemon: ui-block final attached: %v",
		d.uiBlockWiring.Attach(d.router, d.mcpBridge))
	d.router.WithWelcomeNaming(d.turns)
	d.router.WithSideQuestions(d.turns, d.sqlStore)
	if announced := d.router.WithChatFinalMessageClientID(nil); len(announced) > 0 {
		d.logf("daemon: message client id attached: %v", announced)
	}
	// Workflow runner: the toolless text driver only exists after the
	// turns driver, so the run routes are attached here (llm and
	// condition-rule steps use Text; image/output stay on their
	// seams).
	finishedWiring := teamapi.NewWorkflowFinishedWiring(teamapi.FinishedAttachDeps{
		PushService:      d.push,
		Store:            workflowStore,
		Router:           d.router,
		LiveActivityPath: filepath.Join(d.userData, "openbot-live-activity-push-v1.json"),
		Logf:             d.logf,
	})
	if workflowCipher, cerr := store.EnsureCipher(store.KeyPath(userData)); cerr != nil {
		d.logf("daemon: workflow runner unavailable: %v", cerr)
	} else {
		d.workflowProducer = d.router.WithWorkflowRuns(teamapi.WorkflowRunsDeps{
			Store: workflowStore,
			Runner: teamapi.NewWorkflowSatelliteRunner(teamapi.WorkflowSatelliteDeps{
				Agent:   workflowTurnAdapter{driver: d.turns},
				Text:    d.turns,
				Answers: teamapi.NewWorkflowStoreAnswerSource(workflowStore),
				Outputs: teamapi.NewWorkflowStoreOutputPoster(teamapi.WorkflowStoreOutputPosterDeps{Store: workflowStore}),
				TitleOf: func(workflowID string) string {
					detail, found, err := workflowStore.Detail(context.Background(), workflowID)
					if err != nil || !found {
						return ""
					}
					return detail.Summary.Title
				},
			}),
			Cipher:             workflowCipher,
			OnChanged:          d.emitWorkflowsChanged,
			OnWorkflowFinished: finishedWiring.OnWorkflowFinished(),
			Logf:               d.logf,
		})
		if attached := finishedWiring.Attach(d.router); attached.Attached {
			d.logf("daemon: workflow finished push attached: workflows=%v live=%v",
				attached.AnnouncedWorkflows, attached.LiveActivityAnnounced)
		}
	}
	var githubToken teamapi.WorkflowWireGitHubTokenSource
	var routineResultSource teamapi.WorkflowWireRoutineResultSource
	if d.connectors != nil {
		githubToken = connectors.WorkflowGitHubTokenSource(d.connectors.GitHub)
		routineResultSource = connectors.WorkflowRoutineResultSource(d.connectors.Messaging)
	}
	workflowWiring := teamapi.NewWorkflowDaemonWiring(teamapi.WorkflowDaemonWiringDeps{
		WorkflowStore:  workflowStore,
		Router:         d.router,
		SQLStore:       d.sqlStore,
		Channels:       channelStore,
		Files:          d.files,
		GitHubToken:    githubToken,
		RoutineResults: routineResultSource,
		Runs:           d.workflowProducer,
		AppVersion:     cfg.Version,
		Presence:       cfg.Account != nil,
	})
	d.logf("daemon: workflow producers attached: %v", workflowWiring.Attach(d.router))
	d.router.AnnounceSubagents()
	d.turns.AttachThreadReadsChangedHook(d.emitThreadReadsChanged)
	d.turns.AttachSyncMessageAppendedHook(d.emitSyncMessageAppended)
	d.turns.AttachPlanChangedHook(d.emitPlanConversation)
	d.turns.AttachAgentChangedHook(d.emitAgentsChanged)
	d.router.WithThreadReadsEvents(d.sqlStore, teamapi.CombineThreadReadsObservers(
		d.turns,
		teamapi.NewSyncConversationReadsObserver(d.syncChanged),
	))
	d.feedbackProducer = turns.NewFeedbackCardProducer(d.sqlStore)
	d.feedbackProducer.AttachFeedbackCardHook(d.emitFeedbackCard)
	// Setting-link markers (setting-link-markers-v1): producer real
	// sobre o store SQL, alimentado pelo observer no sink ACP de
	// tool calls (uiblocks_ext.go); o anúncio vem abaixo, gated.
	settingLinkMarkerProducer := turns.NewSettingLinkMarkerProducer(d.sqlStore)
	settingLinkMarkerProducer.AttachSettingLinkMarkerHook(func(agentID, threadID, messageID string) {
		d.logf("daemon: setting-link marker posted agent=%s thread=%s message=%s", agentID, threadID, messageID)
	})
	d.turns.AttachSettingLinkMarkerProducer(settingLinkMarkerProducer)
	if d.mcpBridge != nil {
		d.turns.AttachMCPIdentityHook(d.mcpBridge.TurnMCPIdentityHook())
	}
	d.router.WithQueueHoldGate()
	// Channels send producer: pumps channel commands through the
	// turns driver on the channel-thread seam; announces
	// channel-chats-v1 only with the runner plugged (here).
	d.router.WithChannelSettings(teamapi.ChannelSettingsDeps{
		Store:             channelStore,
		OnMemoriesChanged: d.emitChannelMemoriesChanged,
		OnRoutinesChanged: d.emitChannelRoutinesChanged,
	})
	d.channelProducer = d.router.WithChannelsSend(teamapi.ChannelsSendDeps{
		Store:     channelStore,
		Runner:    channelTurnRunner{driver: d.turns},
		OnChanged: d.emitChannelsChanged,
		Logf:      d.logf,
	})
	// Pending inputs (pending-approval-v1 / pending-prompts-v1): the
	// turns driver aggregates the per-turn ACP holds; appearances emit
	// approval/prompt events (same chain as the client OnPending) and
	// answers emit agent-input-resolved.
	// Usage/credits: the OpenCode Go reader is the real snapshot
	// producer (lane usage3), so the two usage routes, the limits[]
	// projections, usage-credits-v1 and model-scoped-usage all announce
	// with a producer behind them. The reader resolves credentials from
	// the opencode auth.json/DB and the env, exactly like the Bun host.
	opencodeUsageSnapshot := usage.NewReader(usage.Options{}).Snapshot
	d.router.WithUsageCredits(teamapi.UsageCreditsDeps{
		Dir:     d.userData,
		Credits: teamapi.UsageCreditsFuncFromSnapshot(opencodeUsageSnapshot, false),
	})
	// Context/prompt family: ensure the eight manifest entries. Only
	// reasoning-efforts would be announced, and only once the legacy
	// per-peer projector is applied at every encode point; until then
	// it stays unannounced (false).
	d.logf("daemon: context prompts attached: %v",
		d.router.WithContextPromptCapabilities(teamapi.ContextPromptsDeps{LegacyReasoningProjector: true}))
	if announced := d.router.WithReasoningApply(teamapi.NewReasoningApply(true)); len(announced) > 0 {
		d.logf("daemon: reasoning apply attached: %v", announced)
	}
	if announced := d.router.WithPromptsFinalCapabilities(teamapi.PromptsFinalDeps{
		DetailProjector: true, MultiSelectProjector: true,
	}); len(announced) > 0 {
		d.logf("daemon: prompts final attached: %v", announced)
	}
	d.router.WithUsageExt(d.sqlStore, teamapi.UsageExtDeps{
		Dir:      d.userData,
		Snapshot: opencodeUsageSnapshot,
	})
	d.logf("daemon: model-scoped-usage attached: %v",
		d.router.WithModelScopedUsage(opencodeUsageSnapshot, nil))
	// Providers/MCP gated (L4): parity with Bun headless — 400 named
	// refusals under the opencode-only lock; model-sources announced.
	d.router.WithProvidersGated(teamapi.ProvidersGatedDeps{})
	d.router.WithProvidersTailCapabilities()
	if announced := d.router.WithProvidersPartialCapabilities(); len(announced) > 0 {
		d.logf("daemon: providers partial capabilities announced: %v", announced)
	}
	if announced := d.router.WithProviderMarkers(teamapi.ProviderMarkersDeps{}); len(announced) > 0 {
		d.logf("daemon: provider markers announced: %v", announced)
	}
	d.router.WithMCPAdmin(teamapi.MCPAdminDeps{})
	// MCP sign-in OAuth wire stays detached: the CRUD producer would
	// announce mcp-servers-v1, but with no Launcher and no injection
	// of saved servers into ACP sessions the settings would save
	// servers that never reach the agent (a working-looking button
	// that does nothing). The gated WithMCPAdmin refusal above is
	// the honest Bun-headless shape until both land. Reattach via
	// WithMCPSigninOAuth once Launcher + session injection exist.
	d.logf("daemon: mcp wire unavailable (gated): no launcher/injection yet")
	d.router.WithPendingInputs(d.turns,
		func(req *acp.PendingRequest) {
			if d.connectors != nil {
				d.connectors.Messaging.HandlePendingApproval(req)
			}
			d.emitPendingInput(req)
		},
		func(kind string, id json.RawMessage, agentID string) {
			d.emitAgentInputResolved(kind, id, agentID)
		})
	mediaMuted := &teamapi.WebhookMiscCreditAsksMutedStore{
		Path: filepath.Join(d.userData, teamapi.WebhookMiscCreditAsksMutedFile),
	}
	mediaRegistry := teamapi.NewFeedbackFinalMediaRegistry(d.turns, &teamapi.WebhookMiscMediaMuted{Muted: mediaMuted})
	if announced := d.router.WithFeedbackFinalCapabilities(teamapi.FeedbackFinalDeps{
		Store:                        d.sqlStore,
		MediaApproval:                mediaRegistry,
		MemoryChangesWriter:          d.sqlStore,
		MemoryChangesProjectionWired: true,
	}); len(announced) > 0 {
		d.logf("daemon: feedback final attached: %v", announced)
	}
	// Attention queue (misc L5): waits from the same pending holds +
	// finished-unread threads from the store.
	d.router.WithAttentionQueue(teamapi.AttentionQueueDeps{Store: d.sqlStore, Pending: d.turns})
	// Voice transcription (voice-transcription-v1): the service reads
	// cloud keys from userData; model/language come from env until a
	// voice-preference loader exists (Bun defaults mirrored). Without
	// keys the service still constructs and answers named 409s.
	voiceModel := os.Getenv("OPENBOT_VOICE_MODEL_ID")
	if voiceModel == "" {
		voiceModel = "parakeet-tdt-0.6b-v3"
	}
	voiceLang := os.Getenv("OPENBOT_VOICE_LANGUAGE")
	if voiceLang == "" {
		voiceLang = "automatic"
	}
	if vsvc, err := voice.NewService(voice.ServiceConfig{UserData: d.userData, ModelID: voiceModel, Language: voiceLang}, nil); err != nil {
		d.logf("daemon: voice transcription unavailable: %v", err)
	} else {
		d.router.WithVoiceTranscription(vsvc)
	}
	// Browser honest-empty (L6): queries serve empty shapes, actions
	// refuse with the headless host's exact texts (Bun parity).
	d.router.WithBrowserEmpty()
	if announced := d.router.WithBrowserControlCapabilities(teamapi.BrowserControlOptions{}); len(announced) > 0 {
		d.logf("daemon: browser control capability announced: %v", announced)
	}
	// Browser tail: remote-chat-content announces with its preference
	// store; the secret-vault seam and vault-skip producer stay off
	// until the pending-secret/takeover registry lands.
	browserTailStore := teamapi.NewBrowserTailRemoteChatContentStore(
		filepath.Join(d.userData, "openbot-remote-chat-content-v1.json"))
	browserTailStore.OnChange(d.emitRemoteChatContent)
	browserTailOpts := teamapi.BrowserTailOptions{RemoteChatContent: browserTailStore}
	if announced := d.router.WithBrowserTailCapabilities(browserTailOpts); len(announced) > 0 {
		d.logf("daemon: browser tail capabilities announced: %v", announced)
	}
	// Baseline literals (lane baseline): ensure the Bun-proposed
	// baseline capability defs and announce the ones whose producer
	// is complete (conversation paging/unread and the attachment
	// literals).
	if announced := d.router.WithBaselineCapsExt(d.sqlStore); len(announced) > 0 {
		d.logf("daemon: baseline capabilities announced: %v", announced)
	}
	// Routine/provider markers: defs only; no producer is wired, so
	// none is announced.
	d.router.WithRoutineMarkerCapabilities()
	if announced := d.router.WithMarkersWire(teamapi.MarkersWireDeps{Wire: markersWire}); len(announced) > 0 {
		d.logf("daemon: routine markers attached: %v", announced)
	}
	// Setting-link markers: anuncia só com a fonte completa — o
	// bridge MCP existe (a tool show_setting foi registrada nele
	// acima) e o producer tem store. Sem connectors não há bridge
	// e o agente nunca chamaria a tool: source nil = só o def.
	var settingLinkSource teamapi.SettingLinkMarkerSource
	if d.mcpBridge != nil {
		settingLinkSource = settingLinkMarkerProducer
	}
	if announced := d.router.WithSettingLinkMarkerCapabilities(teamapi.SettingLinkMarkerDeps{Source: settingLinkSource}); len(announced) > 0 {
		d.logf("daemon: setting-link markers attached: %v", announced)
	}
	if announced := d.router.WithHostTailFinalCapabilities(); len(announced) > 0 {
		d.logf("daemon: host tail capabilities announced: %v", announced)
	}
	// Analytics (lane analytics2): agent/host usage reports over the
	// Bun-written agent_usage_* tables. Announces only when the
	// schema (migration v15) is present in the shared DB.
	if announced := agentEventsWiring.Attach(d.router, d.sqlStore); len(announced) > 0 {
		d.logf("daemon: agent events attached: %v", announced)
	}
	if attached := agentEventsApplyWiring.Attach(d.router, nil, d.sqlStore); len(attached.Announced) > 0 {
		d.logf("daemon: agent events apply attached: %v", attached.Announced)
	}
	// Arm the todowrite plan-change snapshot: without the hook the
	// plan feed folds state silently and the app never sees
	// mid-turn plan updates (only the turn-completed snapshot).
	d.turns.AttachAgentEventsFinalSnapshotHook(agentEventsApplyWiring.SnapshotHook())
	if announced := d.router.WithAnalyticsSchema(d.sqlStore); len(announced) > 0 {
		d.logf("daemon: analytics capabilities announced: %v", announced)
	}
	// Telegram transport: inbound messages run one orchestrator
	// turn through the driver. Connectors are wired before the
	// turns exist in New, so this assignment lives here.
	if d.connectors != nil {
		// Inbound Telegram files land in the file store as
		// drafts and ride the turn; nil seams keep the old
		// names-only degraded mode.
		d.connectors.Messaging.Files = d.files
		d.connectors.Messaging.TurnRunner = func(ctx context.Context, agentID, text string, draftIDs []string) (string, string, string, error) {
			turnID, status, reply, err := d.turns.SendMessageWithFiles(ctx, agentID, text, draftIDs, 0)
			return turnID, reply, status, err
		}
		// Per-chat threads: the transport resolves (agent, key)
		// to a thread in the link store and runs the turn on it.
		d.connectors.Messaging.MessagingThreads = d.sqlStore
		d.connectors.Messaging.TurnRunnerToThread = func(ctx context.Context, agentID, threadID, text string, draftIDs []string) (string, string, string, error) {
			turnID, status, reply, err := d.turns.SendMessageToThreadWithFiles(ctx, agentID, threadID, text, draftIDs, 0)
			return turnID, reply, status, err
		}
		// The Stop button on the Telegram "working" status post
		// interrupts the agent's in-flight turn.
		d.connectors.Messaging.TurnInterrupt = func(ctx context.Context, agentID string) bool {
			return d.turns.Interrupt(agentID)
		}
		// WhatsApp Agent (Cloud API) polling transport: same turn
		// runner as the registry. Announce only with a live transport.
		announcedWA, managerWA := connectors.WithWhatsAppAgentTransport(d.ctx, nil, d.connectors.WhatsAppAgent, connectors.WhatsAppAgentTransportOptions{
			Runner: d.connectors.Messaging.TurnRunner,
			Logf:   d.logf,
		})
		if managerWA != nil {
			d.whatsAppAgentTransport = managerWA
		}
		d.router.WithWhatsAppAgentCapabilities(len(announcedWA) > 0)
		if len(announcedWA) > 0 {
			d.logf("daemon: whatsapp-agent transport live: %v", announcedWA)
		}
		// WhatsApp engine: same seams as the messaging registry
		// above, built here because the turn driver did not exist
		// when newConnectors ran. Load restores linked sessions.
		d.wireWhatsAppEngine(d.connectors, d.connectors.WhatsApp)
		if announced := d.router.WithWhatsAppExtraCapabilities(d.whatsAppEngine != nil); len(announced) > 0 {
			d.logf("daemon: whatsapp extra capabilities announced: %v", announced)
		}
		// Status reactions have a live producer once the engine is
		// built (the ingress gate reads the sealed preference);
		// working-message still has no status-post producer in Go.
		if announced := d.router.WithWhatsAppStatusCapabilities(d.whatsAppEngine != nil, false); len(announced) > 0 {
			d.logf("daemon: whatsapp status capabilities announced: %v", announced)
		}
		if announced := connectors.WithWhatsAppWorkingApply(d.router, d.whatsAppEngine.WhatsAppWorkingProducer()); len(announced) > 0 {
			d.logf("daemon: whatsapp working-message capability announced: %v", announced)
		}
	}
	d.turns.AttachQueue(d.queue, func(agentID string) queue.Hooks {
		return queue.Hooks{
			Runner:   d.turns,
			TurnLock: d.turns.TurnLock(agentID),
			OnQueueChanged: func(ctx context.Context, agentID string, snap queue.Snapshot) {
				d.emitQueueChanged(agentID, snap)
			},
			// The worker only calls this when the turn did NOT report
			// its own failure (a timed-out turn): the driver already
			// emitted `turn-completed`, so only the `error` retry
			// frame is missing — the bridge sends it when it exists,
			// else it is logged.
			OnTurnFailure: func(ctx context.Context, agentID string, entry queue.Entry, turnID, threadID string) {
				errEv, _ := queue.FailureEvents(agentID, entry, turnID, threadID)
				if d.remoteGlue != nil {
					// Per-peer projection like EmitTurnEvent: peers
					// without agent-turn-retry-v1 must not receive
					// the retry offer card (Bun withAgentTurnRetry).
					d.remoteGlue.EmitMapForPeers(errEv, func(payload map[string]any, peer teamapi.PeerContext) map[string]any {
						if _, hasRetry := payload["retry"]; hasRetry && !teamapi.TurnsExtPeerHasCapability(peer, "agent-turn-retry-v1") {
							delete(payload, "retry")
						}
						return payload
					})
					return
				}
				d.logf("daemon: turn failed agent=%s turn=%s: %+v", agentID, turnID, errEv)
			},
			ResolveThread: func(ctx context.Context, agentID string) string {
				threadID, err := d.sqlStore.RequireAgent(ctx, agentID)
				if err != nil {
					return ""
				}
				return threadID
			},
		}
	})
	// Restart the drain for every agent with mirrored deliveries, so a
	// restart resumes the line instead of leaving it parked.
	for _, agentID := range d.queue.MirrorAgentIDs(d.ctx) {
		d.turns.EnsureQueueWorker(d.ctx, agentID)
	}

	// Routines scheduler (tick 30s, the Rust cadence): due routines run
	// their instruction as a normal agent turn through the driver.
	d.scheduler = routines.NewScheduler(d.routines, d.turns)
	markersWire.AttachScheduler(d.scheduler)
	d.scheduler.OnChanged = d.emitRoutinesChanged
	// Routine markers persist as visible system rows: flush the
	// agent's conversation sets so sync subscribers converge (Bun
	// persistConversationChanges parity).
	d.scheduler.OnConversationChanged = d.emitSyncMessageAppended
	d.router.WithRoutinesTest(d.scheduler)
	if cipher, cerr := store.EnsureCipher(store.KeyPath(userData)); cerr != nil {
		d.logf("daemon: routines webhook events unavailable: %v", cerr)
	} else {
		webhookStore := routines.NewWebhookStore(d.routines, cipher, nil, d.turns, d.emitRoutinesChanged)
		tester := teamapi.NewRoutinesEventTester(d.scheduler, webhookStore)
		d.router.WithEventsRoutines(teamapi.EventsRoutinesDeps{
			Webhooks: webhookStore, Schedules: d.routines, Tester: tester,
		})
		routinesWiring := teamapi.NewRoutinesRestWiring(teamapi.RoutinesWireDeps{
			Store:          d.sqlStore,
			Settings:       d.sqlStore,
			Routines:       d.routines,
			Webhook:        webhookStore,
			OnFlowsChanged: d.emitRoutineFlowsChanged,
			UserData:       userData,
		})
		if announced := routinesWiring.Attach(d.router); len(announced) > 0 {
			d.logf("daemon: routines rest attached: %v", announced)
		}
		webhookDomain := teamapi.WebhookMiscDomainInDir(userData, nil)
		if announced := d.router.WithWebhookMiscCapabilities(teamapi.WebhookMiscDeps{
			Store: webhookStore, Domain: webhookDomain,
		}); len(announced) > 0 {
			d.logf("daemon: webhook misc capabilities announced: %v", announced)
		}
	}
	go d.scheduler.Loop(d.ctx)

	// Memory-review job: interval-counted background review passes
	// over agent memories (runner = quiet one-shot turns).
	memoryLimitStore := teamapi.MemoryLimitStoreInDir(userData)
	d.memoryReview = teamapi.NewMemoryReviewJob(teamapi.MemoryReviewJobDeps{
		Runner: teamapi.MemoryReviewRunnerFunc(func(ctx context.Context, agentID, prompt string) (string, error) {
			return d.turns.RunOnceAgent(ctx, agentID, prompt, turns.RunOptions{Quiet: true})
		}),
		Memories:          d.sqlStore,
		Store:             d.sqlStore,
		ReviewStore:       teamapi.MemoryReviewIntervalStore(userData),
		Limit:             func() int { return memoryLimitStore.Load() },
		OnMemoriesChanged: d.emitMemoriesChanged,
		OnMemoryChanges: func(ctx context.Context, threadID, turnID string, changes []teamapi.RoutExtConversationMemoryChange) {
			if err := d.sqlStore.WriteMemoryChangesMessage(ctx, threadID, turnID, changes); err != nil {
				d.logf("daemon: memory changes message: %v", err)
			}
		},
		Logf: d.logf,
	})
	if err := d.memoryReview.Start(d.ctx); err != nil {
		d.logf("daemon: memory review job: %v", err)
	}

	// Vault (obk1 local store). Its admin routes do not exist in the
	// Router yet; the admin dispatcher lane serves them. The
	// file-transfer store was built above, for the turn driver.
	if v, err := vault.New(userData); err != nil {
		d.logf("daemon: vault unavailable: %v", err)
	} else {
		d.vault = v
		d.vault.OnChanged(d.emitVaultChanged)
		// Browser secret bridge needs the vault, which is built
		// after the browser routes; the headless producer never
		// announces (no Electron browser here).
		d.browserSecretBridge = teamapi.NewBrowserSecretFinalBridgeWithVault(v,
			teamapi.BrowserSecretFinalHeadlessProducer{}, teamapi.BrowserSecretRegistryOptions{})
		if announced := d.router.WithBrowserSecretVaultFinal(d.browserSecretBridge); len(announced) > 0 {
			d.logf("daemon: browser secret vault announced: %v", announced)
		}
	}

	// Remote bridge: built when an account client is injected. Without
	// one the host stays control-socket-only (the driver Emit above
	// keeps logging). Start never blocks boot: the Signal run loop
	// takes its ticket and connects in its own goroutine.
	if cfg.Account != nil {
		d.remoteGlue = remote.NewGlue(remote.Config{
			Account: cfg.Account,
			Router:  d.router,
			Files:   d.files,
			Push:    d.push,
			Logf:    d.logf,
			WorkDir: cfg.WorkDir,
		})
		if d.remoteGlue != nil {
			d.remoteGlue.SetPeerCapabilitiesHook(d.turns.NoteClientCapabilities)
			conversationDelta := turns.NewConversationDeltaTracker(remote.ConversationDeltaSink(d.remoteGlue), d.sqlStore)
			conversationDelta.SetTaskResolver(func(ctx context.Context, threadID string) (string, bool, error) {
				return d.sqlStore.TurnsExtTaskIDForThread(ctx, threadID)
			})
			d.turns.AttachConversationDeltaTracker(conversationDelta)
			if announced := d.router.WithConversationDeltaSource(d.remoteGlue, conversationDelta); len(announced) > 0 {
				d.logf("daemon: conversation delta attached: %v", announced)
			}
			agentEventsApplyWiring.AttachGlue(d.remoteGlue)
			d.remoteGlue.SetInstanceBinary(d.router.InstanceTransferSvc())
			d.remoteGlue.ChannelImageApplyWirePicture(channelPicture, d.router)
			if emailFilesSvc != nil {
				d.remoteGlue.SetEmailFilesService(emailFilesSvc)
			}
			d.remoteGlue.Start()

			// Usage events: the reader is a real producer for the
			// base usage-changed snapshot. Context states and the
			// runtime-snapshot base still have no producer, so the
			// emitter is built without those seams and the
			// context-usage/credits-event capabilities stay
			// unannounced until they exist.
			d.contextUsageProducer = usage.NewContextUsageProducer(usage.ContextUsageProducerDeps{
				Store:   d.sqlStore,
				Driver:  d.turns,
				Pending: d.turns,
			})
			emitter, announcedUsage := d.contextUsageProducer.Attach(d.router, usage.EmitterOptions{
				Snapshot: opencodeUsageSnapshot,
				Sink:     d.remoteGlue,
			})
			d.usageEmitter = emitter
			if len(announcedUsage) > 0 {
				d.logf("daemon: context usage attached: %v", announcedUsage)
			}
			go func() {
				ticker := time.NewTicker(5 * time.Minute)
				defer ticker.Stop()
				for {
					select {
					case <-d.ctx.Done():
						return
					case <-ticker.C:
						if _, err := d.usageEmitter.Poll(d.ctx); err != nil {
							d.logf("daemon: usage poll: %v", err)
						}
					}
				}
			}()
		}
	} else {
		d.logf("daemon: remote bridge disabled: no account client")
	}

	// Admin dispatcher (skills/vault/extras): exactly once — a second
	// call would duplicate the routes.
	if err := d.AttachAdmin(); err != nil {
		d.logf("daemon: admin unavailable: %v", err)
	}

	return d, nil
}

// Close releases the store and the ACP client. The remote bridge stops
// first (Signal socket and peers drop cleanly), then the daemon context
// goes (the scheduler loop and the drain workers stop), then the driver
// interrupts any turn in flight.
func (d *Daemon) Close() {
	d.closeOnce.Do(func() {
		if d.remoteGlue != nil {
			d.remoteGlue.Stop()
		}
		if d.telegramIngress != nil {
			d.telegramIngress.Stop()
		}
		if d.uiBlockWiring != nil {
			d.uiBlockWiring.Close()
		}
		if d.mcpBridge != nil {
			d.mcpBridge.RevokeAllTurnTokens()
			_ = d.mcpBridge.Close()
		}
		if d.channelProducer != nil {
			d.channelProducer.Close()
		}
		if d.memoryReview != nil {
			d.memoryReview.Stop()
		}
		if d.agentTables != nil {
			_ = d.agentTables.Close()
		}
		d.shutdownWhatsAppEngine()
		if d.whatsAppAgentTransport != nil {
			d.whatsAppAgentTransport.Stop()
		}
		if d.bitwarden != nil {
			d.bitwarden.Shutdown()
		}
		if d.contextWiring != nil {
			d.contextWiring.CloseAll()
		}
		if d.cancel != nil {
			d.cancel()
		}
		if d.turns != nil {
			d.turns.Close()
		}
		if d.acp != nil {
			d.acp.Shutdown()
		}
		if d.db != nil {
			_ = d.db.Close()
		}
	})
}

// newConnectors builds the connector service: GitHub device flow with
// the obk1-sealed token file, an empty messaging registry (drivers
// answer honestly without a relay) and the idle WhatsApp service.
func newConnectors(userData string, agentName func(ctx context.Context, id string) (string, bool)) (*connectors.Service, error) {
	cipher, err := store.EnsureCipher(store.KeyPath(userData))
	if err != nil {
		return nil, fmt.Errorf("connectors: cipher: %w", err)
	}
	app := connectors.GitHubAppConfigFromEnv(os.Getenv)
	if app == nil {
		return nil, errors.New("connectors: invalid GitHub app config")
	}
	github := connectors.NewGitHubService(
		&connectors.GitHubClient{ClientID: app.ClientID},
		app,
		connectors.NewFileTokenStore(cipher, userData),
	)
	registry := connectors.NewRegistry()
	registry.CredentialStore = connectors.NewFileMessagingCredentialStore(cipher, userData)
	whatsapp := connectors.NewWhatsAppEngineAdapter(nil)
	svc := &connectors.Service{
		GitHub:    github,
		Messaging: registry,
		WhatsApp:  whatsapp,
		Channels:  connectors.NewChannelRouter(registry, whatsapp),
	}
	// WhatsApp Agent (Cloud API): token connector over the sealed
	// messaging credential store. The polling transport is wired
	// later, once the turn runner exists.
	svc.WhatsAppAgent = connectors.NewWhatsAppAgentService(connectors.WhatsAppAgentOptions{
		Driver:      connectors.NewWhatsAppAgentHTTPProbe("", nil),
		Credentials: registry.CredentialStore,
		AgentName:   agentName,
	})
	_ = svc.WhatsAppAgent.Load(context.Background())
	return svc, nil
}

// pushLogger adapts the daemon log function to push.Logger.
type pushLogger struct {
	logf func(string, ...any)
}

func (l pushLogger) Warn(msg string, args ...any) {
	if l.logf != nil {
		l.logf("push: "+msg, args...)
	}
}
