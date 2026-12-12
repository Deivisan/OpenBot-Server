// Command openbot-go-hostd is the Go front of the OpenBot headless host.
//
// Full host replacement candidate, same contract as the shipped Bun host
// (control socket, Team API, Signal/WebRTC, ACP, SQLite stores) — selectable
// via `openbot-host-mode go`. Migration brief, phases and exit criteria:
// docs/go-migration-prompt.md (the living progress log lives there too).
//
// P0 serves the control socket only: /v1/status, /v1/health, /v1/metrics,
// /v1/models and /v1/logs. The socket lifecycle mirrors the archived Rust
// host: refuse a socket a live host owns, drop a stale one, write the pidfile
// the controller reads, remove both on shutdown.
package main

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/Deivisan/OpenBot-Server/go/internal/account"
	"github.com/Deivisan/OpenBot-Server/go/internal/daemon"
	"github.com/Deivisan/OpenBot-Server/go/internal/host"
	"github.com/Deivisan/OpenBot-Server/go/internal/remote"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

const usage = `openbot-go-hostd — the OpenBot headless host (Go front)

Usage:
  openbot-go-hostd            run the host (normally started by openbot-headless)
  openbot-go-hostd --version  print the version and exit
  openbot-go-hostd --help     print this help and exit

Environment:
  OPENBOT_HEADLESS_CONTROL_DIR  socket + pidfile dir   (/run/openbot-headless)
  OPENBOT_HEADLESS_WORKDIR      cwd for the agent, must exist (/opt/openbot)
  OPENBOT_HEADLESS_ACP_BIN      agent binary            (opencode)
  OPENBOT_HEADLESS_LOG          log file for /v1/logs   (unset)
  OPENBOT_HEADLESS_VERSION      version reported        (build stamp from go/VERSION)

Routes: /v1/status /v1/health /v1/metrics /v1/models /v1/logs
`

func envOr(key, def string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return def
}

// version is the release stamp (go/VERSION). CI and scripts/go-phone-build.sh
// inject it with -ldflags "-X main.version=..."; a plain `go build` reports
// "dev". The controller's OPENBOT_HEADLESS_VERSION still wins at runtime.
var version = "dev"

func main() {
	// Arguments are handled before anything binds: --version used to start a
	// daemon and steal the default control socket from a live Bun host.
	if v := os.Getenv("OPENBOT_HEADLESS_VERSION"); v != "" {
		version = v
	}
	for _, arg := range os.Args[1:] {
		switch arg {
		case "--version", "-V":
			fmt.Printf("openbot-go-hostd %s\n", version)
			return
		case "--help", "-h":
			fmt.Print(usage)
			return
		case "--dump-capabilities":
			if err := dumpCapabilities(version); err != nil {
				fmt.Fprintf(os.Stderr, "openbot-go-hostd: %v\n", err)
				os.Exit(1)
			}
			return
		default:
			if arg != "" {
				fmt.Fprintf(os.Stderr, "openbot-go-hostd: unknown argument: %s\n\n%s", arg, usage)
				os.Exit(2)
			}
		}
	}
	if err := run(version); err != nil {
		fmt.Fprintf(os.Stderr, "openbot-go-hostd: %v\n", err)
		os.Exit(1)
	}
}

// looksLikeHost reports whether pid is a headless host process. /proc/<pid>
// existing is not enough: PIDs are reused, and a pidfile left behind by
// SIGKILL/LMK must not block the next start.
func looksLikeHost(pid int) bool {
	comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err == nil {
		name := strings.TrimSpace(string(comm))
		if strings.HasPrefix(name, "openbot-headles") || strings.HasPrefix(name, "openbot-go-host") {
			return true
		}
	}
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return false
	}
	text := string(cmdline)
	return strings.Contains(text, "openbot-headlessd") ||
		strings.Contains(text, "openbot-go-hostd") ||
		strings.Contains(text, "server-headless/src/main.ts")
}

// dumpCapabilities assembles the daemon's Team API router with the
// current environment and prints the announced capabilities, one per
// line. It binds nothing: the parity audit uses it to measure coverage
// against the Bun-proposed set after each wave.
func dumpCapabilities(version string) error {
	workdir := envOr("OPENBOT_HEADLESS_WORKDIR", "/opt/openbot")
	d, err := daemon.New(daemon.Config{Version: version, WorkDir: workdir})
	if err != nil {
		return err
	}
	defer d.Close()
	// Fail closed: an announced capability whose route has no handler is a
	// broken promise to the app. Validate the real daemon graph before
	// printing anything, so the dump cannot silently shrink.
	if err := d.Router().Validate(); err != nil {
		return fmt.Errorf("capability dump: %w", err)
	}
	caps := d.Router().Capabilities()
	sort.Strings(caps)
	for _, name := range caps {
		fmt.Println(name)
	}
	return nil
}

func run(version string) error {
	controlDir := envOr("OPENBOT_HEADLESS_CONTROL_DIR", "/run/openbot-headless")
	workdir := envOr("OPENBOT_HEADLESS_WORKDIR", "/opt/openbot")
	acpBin := envOr("OPENBOT_HEADLESS_ACP_BIN", "opencode")
	logPath := os.Getenv("OPENBOT_HEADLESS_LOG")
	socketPath := filepath.Join(controlDir, "control.sock")
	pidfile := filepath.Join(controlDir, "openbot.pid")

	if err := os.MkdirAll(controlDir, 0o700); err != nil {
		return err
	}

	// Refuse to take a socket from a live host: the pidfile first, then a real
	// connect. A stale socket (nobody listening) is removed and replaced.
	if text, err := os.ReadFile(pidfile); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(text))); err == nil {
			if pid != os.Getpid() && looksLikeHost(pid) {
				return fmt.Errorf("another host is running (pid %d, %s); stop it first", pid, pidfile)
			}
		}
	}
	if _, err := os.Stat(socketPath); err == nil {
		if conn, err := net.Dial("unix", socketPath); err == nil {
			conn.Close()
			return fmt.Errorf("another host is already listening on %s; refusing to replace it", socketPath)
		}
		_ = os.Remove(socketPath)
	}
	if info, err := os.Stat(workdir); err != nil || !info.IsDir() {
		fmt.Fprintf(os.Stderr, "openbot-go-hostd: warning: OPENBOT_HEADLESS_WORKDIR %s is not a directory; the agent session will fail\n", workdir)
	}

	app := host.New(version, acpBin, logPath)
	// Account client (CentralAuth): Load succeeds even with no session
	// file (State() is then "signed_out"), so only inject a signed-in
	// client — otherwise the bridge stays disabled and the host serves
	// the control socket only. Any other load failure is a warning,
	// not fatal — the host must still serve locally.
	var acct remote.Account
	if c, err := account.Load(store.UserDataDir()); err == nil && c.State() == "signed_in" {
		acct = c
		fmt.Fprintf(os.Stderr, "openbot-go-hostd: account %s (%s), remote bridge enabled\n", c.HostID(), c.HostName())
	} else if err != nil && !errors.Is(err, account.ErrSignedOut) {
		fmt.Fprintf(os.Stderr, "openbot-go-hostd: warning: account client unavailable: %v\n", err)
	}
	// The daemon assembles the Team API producers (store, router,
	// session-settings, speech, connectors, push, queue/routines
	// runtimes, remote bridge when an account is signed in). A store
	// failure is fatal — without it nothing serves; a single producer
	// failing degrades inside New.
	d, err := daemon.New(daemon.Config{Version: version, WorkDir: workdir, Account: acct})
	if err != nil {
		return err
	}
	defer d.Close()
	// Overlay the daemon's live account/remote state on the control
	// answer: without it the P0 stub reports account=signed_out and no
	// remote phase while the bridge is actually online.
	app.SetRuntime(func() host.RuntimeStatus {
		status := host.RuntimeStatus{
			Account:      "signed_out",
			RemotePhase:  "unconfigured",
			RemoteSignal: "offline",
		}
		if acct != nil {
			status.Account = acct.State()
			status.HostID = acct.HostID()
		}
		agentState, models, configLoaded, model := d.AgentStatus()
		status.AgentState = agentState
		status.Models = models
		status.ConfigLoaded = configLoaded
		status.Model = model
		remoteStatus := d.RemoteStatus()
		if remoteStatus.Phase != "" {
			status.RemotePhase = string(remoteStatus.Phase)
		}
		if remoteStatus.SignalReady {
			status.RemoteSignal = "ready"
		}
		status.RemotePeers = remoteStatus.Peers
		status.RemoteMessage = remoteStatus.Message
		return status
	})
	app.SetDebugProvider(d.DebugProvider())
	fmt.Fprintf(os.Stderr, "openbot-go-hostd: daemon userData %s, %d capabilities announced\n", d.UserData(), len(d.Router().Capabilities()))
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return err
	}
	_ = os.Chmod(socketPath, 0o600)
	// The controller's stop/watchdog read this file; without it
	// `openbot-headless stop` cannot find this process.
	pid := os.Getpid()
	if err := os.WriteFile(pidfile, []byte(fmt.Sprintf("%d\n", pid)), 0o644); err != nil {
		listener.Close()
		return err
	}

	fmt.Fprintf(os.Stderr, "openbot-go-hostd %s listening on %s (agent: %s acp, pid %d)\n", version, socketPath, acpBin, pid)

	server := &http.Server{Handler: app.Handler()}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	select {
	case err := <-serveErr:
		_ = os.Remove(socketPath)
		_ = os.Remove(pidfile)
		if err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	case <-signals:
		_ = server.Close()
		_ = os.Remove(socketPath)
		_ = os.Remove(pidfile)
		return nil
	}
}
