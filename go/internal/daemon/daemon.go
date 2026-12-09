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
	"errors"
	"fmt"
	"log"
	"os"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/connectors"
	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
	"github.com/Deivisan/OpenBot-Server/go/internal/push"
	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
	"github.com/Deivisan/OpenBot-Server/go/internal/remote"
	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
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
	push       *push.Service
	notices    *NoticeProducer
	queue      *queue.Runtime
	routines   *routines.Store
	vault      *vault.Vault
	files      *files.Store
	turns      *turns.Driver
	scheduler  *routines.Scheduler

	// remoteGlue is the Signal bridge (nil when Config.Account is nil).
	remoteGlue *remote.Glue

	// telegramIngress is the Telegram Signal ingress (nil when the
	// account client does not satisfy the ingress Account surface).
	telegramIngress *ingress.Ingress

	// mcpBridge is the host MCP bridge (nil when connectors are
	// unavailable): it serves the host's tools to the agent over
	// loopback HTTP and is announced in every per-turn ACP
	// client's session/new mcpServers.
	mcpBridge *mcp.Server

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
	d.router = teamapi.NewRouter(d.sqlStore, cfg.Version)

	// ACP client (shared, long-lived): the session-settings producer
	// reads its configOptions snapshot and applies overrides through
	// it. It spawns nothing until first use.
	d.acp = acp.NewFromEnv(cfg.Version)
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
	if svc, err := newConnectors(userData); err != nil {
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
		d.mcpBridge = mcp.New("openbot", cfg.Version, svc.Messaging.MessagingMCPTools(), d.logf)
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
			svc.Messaging.SlackReady = ing.SlackAvailable
			svc.Messaging.DiscordReady = ing.DiscordAvailable
			svc.Messaging.DiscordCall = ing.DiscordCall
			svc.Messaging.DiscordCallWithFile = ing.DiscordCallWithFile
			ing.OnSlackDelivery = func(d ingress.SlackDelivery) ingress.SlackAnswer {
				return svc.Messaging.HandleSlackDelivery(context.Background(), d)
			}
			ing.OnDiscordDelivery = func(d ingress.DiscordDelivery) {
				go svc.Messaging.HandleDiscordDelivery(context.Background(), d)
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
	}

	// Push: registrations persist in userData; sends go through the
	// central relay. BaseURL comes from OPENBOT_CENTRAL_RELAY_URL;
	// empty means sends fail honestly (the Bun "credential is
	// unavailable" shape) until the account client supplies the
	// machine token. The registration routes are served via
	// WithPushRegistration; session/member come from the authenticated
	// peer, never from the request body.
	if svc, err := newPushWithAccount(userData, d.logf, cfg.Account); err != nil {
		d.logf("daemon: push unavailable: %v", err)
	} else {
		d.push = svc
		d.router.WithPushRegistration(svc)
		d.router.WithPushThreads(svc)
	}

	// Queue runtime (SQLite mirror) and routines store.
	d.queue = queue.NewRuntime(queue.NewMirror(db))
	d.routines = routines.NewStore(db, func(ctx context.Context, id string) (bool, error) {
		_, found, err := d.sqlStore.Agent(ctx, id)
		return found, err
	})
	d.router.WithRoutinesOnce(d.routines, d.emitRoutinesChanged)

	// File-transfer store, before the turn driver: the driver resolves
	// attachment drafts for turns with files.
	d.files = files.New(userData)

	// Turn driver: one ACP turn per agent, serving the task, queue and
	// messages routes, the queue drain worker (Runner) and the routines
	// scheduler (Executor). The daemon never blocks boot on a turn:
	// the driver starts turns in goroutines and the drain/scheduler run
	// in the background. Driver events go to the remote bridge when it
	// exists (built below, once the files store is ready); until then
	// they go to the log.
	d.ctx, d.cancel = context.WithCancel(context.Background())
	// Thread notices: turn-completed events become push notices
	// (Bun parity, gate on threadReplies in the push service). The
	// producer is a no-op when push or the store is nil.
	d.notices = NewNoticeProducer(d.push, d.sqlStore, d.logf)
	d.turns = turns.New(turns.Options{
		Version: cfg.Version,
		WorkDir: cfg.WorkDir,
		Store:   d.sqlStore,
		Files:   d.files,
		// Every turn runs on its own ACP client: install the
		// pending-approval hook on each one, so a Telegram card
		// is posted when a turn waits on the user. The daemon's
		// long-lived d.acp never runs turns, so hooking it alone
		// would never fire — and answering must go through the
		// request's own client (PendingRequest.Respond), never
		// d.acp.
		NewClient: func() *acp.Client {
			c := acp.NewFromEnv(cfg.Version)
			if d.mcpBridge != nil {
				c.WithMCPServers(d.mcpBridge.Servers())
			}
			if d.connectors != nil {
				c.OnPending = d.connectors.Messaging.HandlePendingApproval
			}
			return c
		},
		Emit: func(ev turns.Event) {
			if d.notices != nil {
				d.notices.OnTurnEvent(d.ctx, ev)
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
					d.remoteGlue.EmitMap(errEv)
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
	d.scheduler.OnChanged = d.emitRoutinesChanged
	d.router.WithRoutinesTest(d.scheduler)
	go d.scheduler.Loop(d.ctx)

	// Vault (obk1 local store). Its admin routes do not exist in the
	// Router yet; the admin dispatcher lane serves them. The
	// file-transfer store was built above, for the turn driver.
	if v, err := vault.New(userData); err != nil {
		d.logf("daemon: vault unavailable: %v", err)
	} else {
		d.vault = v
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
		})
		if d.remoteGlue != nil {
			d.remoteGlue.Start()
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
		if d.mcpBridge != nil {
			_ = d.mcpBridge.Close()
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
func newConnectors(userData string) (*connectors.Service, error) {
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
	whatsapp := connectors.NewWhatsAppService()
	return &connectors.Service{
		GitHub:    github,
		Messaging: registry,
		WhatsApp:  whatsapp,
		Channels:  connectors.NewChannelRouter(registry, whatsapp),
	}, nil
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
