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
// routines scheduler running); live voice attaches asynchronously once
// its Ready probe reports a signed-in ChatGPT account, and its relay
// now delegates to the driver instead of running its own ACP turn; the
// Signal bridge (internal/remote) is built when an account client is
// injected via Config.Account — without one the host stays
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
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/connectors"
	"github.com/Deivisan/OpenBot-Server/go/internal/files"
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
	queue      *queue.Runtime
	routines   *routines.Store
	vault      *vault.Vault
	files      *files.Store
	liveVoice  *voice.LiveVoice
	turns      *turns.Driver
	scheduler  *routines.Scheduler

	// remoteGlue is the Signal bridge (nil when Config.Account is nil).
	remoteGlue *remote.Glue

	// ctx is the daemon lifetime: the queue drain workers and the
	// routines scheduler loop run under it, and Close cancels it.
	ctx    context.Context
	cancel context.CancelFunc

	// liveVoiceDone closes when the Ready probe settles (attached or
	// refused); the daemon never blocks startup on it.
	liveVoiceDone chan struct{}
	closeOnce     sync.Once
}

func (d *Daemon) logf(format string, args ...any) {
	if d.cfg.Logf != nil {
		d.cfg.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// Router is the Team API dispatcher (for the bridge, once it lands, and
// for tests). Live voice routes attach asynchronously; see New.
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

// LiveVoiceReady reports whether the Ready probe settled.
func (d *Daemon) LiveVoiceReady() bool {
	select {
	case <-d.liveVoiceDone:
		return true
	default:
		return false
	}
}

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
		cfg:           cfg,
		userData:      userData,
		db:            db,
		liveVoiceDone: make(chan struct{}),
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
	// capabilities stay unannounced (see teamapi capabilityDefs).
	if svc, err := newConnectors(userData); err != nil {
		d.logf("daemon: connectors unavailable: %v", err)
	} else {
		d.connectors = svc
		d.router.AddRoutes(connectors.Routes(svc))
	}

	// Push: registrations persist in userData; sends go through the
	// central relay. BaseURL comes from OPENBOT_CENTRAL_RELAY_URL;
	// empty means sends fail honestly (the Bun "credential is
	// unavailable" shape) until the account client supplies the
	// machine token. The registration routes stay unserved until the
	// bridge passes peer context.
	if svc, err := newPush(userData, d.logf); err != nil {
		d.logf("daemon: push unavailable: %v", err)
	} else {
		d.push = svc
	}

	// Queue runtime (SQLite mirror) and routines store.
	d.queue = queue.NewRuntime(queue.NewMirror(db))
	d.routines = routines.NewStore(db, func(ctx context.Context, id string) (bool, error) {
		_, found, err := d.sqlStore.Agent(ctx, id)
		return found, err
	})

	// Turn driver: one ACP turn per agent, serving the task, queue and
	// messages routes, the queue drain worker (Runner) and the routines
	// scheduler (Executor). The daemon never blocks boot on a turn:
	// the driver starts turns in goroutines and the drain/scheduler run
	// in the background. Driver events go to the remote bridge when it
	// exists (built below, once the files store is ready); until then
	// they go to the log.
	d.ctx, d.cancel = context.WithCancel(context.Background())
	d.turns = turns.New(turns.Options{
		Version: cfg.Version,
		WorkDir: cfg.WorkDir,
		Store:   d.sqlStore,
		Emit: func(ev turns.Event) {
			if d.remoteGlue != nil {
				d.remoteGlue.EmitTurnEvent(ev)
				return
			}
			d.logf("daemon: turn event: %+v", ev.Map())
		},
		Logf: d.logf,
	})
	d.router.WithTurnDriver(d.turns)
	d.turns.AttachQueue(d.queue, func(agentID string) queue.Hooks {
		return queue.Hooks{
			Runner:   d.turns,
			TurnLock: d.turns.TurnLock(agentID),
			OnQueueChanged: func(ctx context.Context, agentID string, snap queue.Snapshot) {
				d.logf("daemon: queue changed agent=%s deliveries=%d", agentID, len(snap.Deliveries))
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
	go d.scheduler.Loop(d.ctx)

	// Vault (obk1 local store) and the file-transfer store. Their
	// admin routes do not exist in the Router yet; the admin
	// dispatcher lane serves them.
	if v, err := vault.New(userData); err != nil {
		d.logf("daemon: vault unavailable: %v", err)
	} else {
		d.vault = v
	}
	d.files = files.New(userData)

	// Remote bridge: built when an account client is injected. Without
	// one the host stays control-socket-only (the driver Emit above
	// keeps logging). Start never blocks boot: the Signal run loop
	// takes its ticket and connects in its own goroutine.
	if cfg.Account != nil {
		d.remoteGlue = remote.NewGlue(remote.Config{
			Account:     cfg.Account,
			Router:      d.router,
			Files:       d.files,
			UserDataDir: userData,
			Logf:        d.logf,
		})
		if d.remoteGlue != nil {
			d.remoteGlue.Start()
		}
	} else {
		d.logf("daemon: remote bridge disabled: no account client")
	}

	// Live voice: the relay runs one ACP turn per ask_agent call
	// through the turn driver (see acpRelay); events go to the log
	// until the bridge owns the event stream. Ready runs in the
	// background: the routes attach only on a signed-in ChatGPT
	// account, never at startup cost.
	d.liveVoice = voice.NewLiveVoice(voice.LiveVoiceOptions{
		Relay: &acpRelay{driver: d.turns, logf: d.logf},
		Emit: func(ev voice.Event) {
			d.logf("daemon: live-voice event: %+v", ev)
		},
	})
	go d.probeLiveVoice()

	return d, nil
}

// probeLiveVoice runs the Codex Ready probe once (30s cap) and attaches
// the live-voice routes only on success. A missing binary, no account
// or an API-key account all refuse honestly and leave the capability
// unannounced.
func (d *Daemon) probeLiveVoice() {
	defer close(d.liveVoiceDone)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	account, err := d.liveVoice.Ready(ctx)
	if err != nil {
		d.logf("daemon: live voice not ready: %v", err)
		return
	}
	d.router.WithLiveVoice(d.liveVoice, d.sqlStore, d.userData)
	d.logf("daemon: live voice ready (account type %s); routes attached", account.Type)
}

// Close releases the store, the ACP client and the live-voice sessions.
// The remote bridge stops first (Signal socket and peers drop cleanly),
// then the daemon context goes (the scheduler loop and the drain
// workers stop), then the driver interrupts any turn in flight.
func (d *Daemon) Close() {
	d.closeOnce.Do(func() {
		if d.remoteGlue != nil {
			d.remoteGlue.Stop()
		}
		if d.cancel != nil {
			d.cancel()
		}
		if d.turns != nil {
			d.turns.Close()
		}
		if d.liveVoice != nil {
			d.liveVoice.Close()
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
	whatsapp := connectors.NewWhatsAppService()
	return &connectors.Service{
		GitHub:    github,
		Messaging: registry,
		WhatsApp:  whatsapp,
		Channels:  connectors.NewChannelRouter(registry, whatsapp),
	}, nil
}

// newPush builds the push service: the flat registration file plus the
// central relay sender. The machine token comes from the account
// client, which does not exist yet, so sends fail honestly until then.
func newPush(userData string, logf func(string, ...any)) (*push.Service, error) {
	relay := &push.CentralRelay{
		BaseURL: os.Getenv("OPENBOT_CENTRAL_RELAY_URL"),
		MachineToken: func(ctx context.Context, hostID string) (string, error) {
			return "", errors.New("push: machine token unavailable (no account client yet)")
		},
	}
	svc, err := push.New(push.Options{
		Store: push.NewFileStore(filepath.Join(userData, push.PushFileName)),
		Send:  relay,
		HostID: func() string {
			return ""
		},
		Logger: pushLogger{logf: logf},
	})
	if err != nil {
		return nil, err
	}
	svc.Start()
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

// acpRelay is the live-voice ask_agent delegation: one user request
// becomes one ACP turn on the agent, through the turn driver. A relay
// ask is a turn like any other: it takes the agent's turn slot (a busy
// agent answers turn_busy instead of running a second turn), the user
// message and the answer are persisted in the agent's current thread,
// and the turn events go to the daemon log until the bridge owns the
// event stream. The agent must exist in the store; the old relay ran
// the turn even for an unknown agent, the driver does not.
type acpRelay struct {
	driver *turns.Driver
	logf   func(format string, args ...any)
}

func (r *acpRelay) Ask(ctx context.Context, agentID, request string, heard []voice.HeardLine) (string, error) {
	if strings.TrimSpace(request) == "" {
		for i := len(heard) - 1; i >= 0; i-- {
			if heard[i].Role == "user" && strings.TrimSpace(heard[i].Text) != "" {
				request = heard[i].Text
				break
			}
		}
	}
	if strings.TrimSpace(request) == "" {
		return "", errors.New("daemon: empty relay request")
	}
	return r.turn(ctx, agentID, request)
}

func (r *acpRelay) Summarize(ctx context.Context, agentID, prompt string) (string, error) {
	return r.turn(ctx, agentID, prompt)
}

func (r *acpRelay) turn(ctx context.Context, agentID, text string) (string, error) {
	reply, err := r.driver.RunOnceAgent(ctx, agentID, text, turns.RunOptions{})
	if err != nil && r.logf != nil {
		r.logf("daemon: relay turn for agent %s failed: %v", agentID, err)
	}
	return reply, err
}
