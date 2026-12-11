package host

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// App is the state the control endpoints read. The static answer is the
// honest pre-P1 one (account=signed_out, agent_state=starting,
// config_loaded=0, models=0); the daemon overlays the live account and
// remote-bridge state through SetRuntime once it is assembled.
type App struct {
	Version  string
	AgentBin string // OPENBOT_HEADLESS_ACP_BIN, default "opencode"
	LogPath  string // OPENBOT_HEADLESS_LOG, "" when unset
	started  time.Time

	runtimeMu sync.RWMutex
	runtime   func() RuntimeStatus

	debugMu       sync.RWMutex
	debugProvider DebugProvider
}

// RuntimeStatus is the live state the daemon reports for the control
// socket. Zero values keep the static defaults (the P0 answer).
type RuntimeStatus struct {
	Account       string // "signed_in" / "signed_out"
	AgentState    string // overrides the static "starting" when set
	Models        int    // announced ACP models (0 keeps "0")
	Model         string // current ACP model id ("" keeps the empty line)
	ConfigLoaded  bool
	RemotePhase   string // remote.Phase value: idle/connecting/online/error
	RemoteSignal  string // "ready" when the Signal socket answered ready
	RemotePeers   int
	RemoteMessage string
	HostID        string
}

// SetRuntime installs the live-state source. Called once, before the
// server starts serving.
func (a *App) SetRuntime(fn func() RuntimeStatus) {
	a.runtimeMu.Lock()
	a.runtime = fn
	a.runtimeMu.Unlock()
}

func (a *App) runtimeStatus() *RuntimeStatus {
	a.runtimeMu.RLock()
	fn := a.runtime
	a.runtimeMu.RUnlock()
	if fn == nil {
		return nil
	}
	status := fn()
	return &status
}

// SetDebugProvider installs the debug-gateway live-state source
// (nil = debug routes answer 503). Called once, before serving.
func (a *App) SetDebugProvider(p DebugProvider) {
	a.debugMu.Lock()
	a.debugProvider = p
	a.debugMu.Unlock()
}

func (a *App) debugProviderNow() DebugProvider {
	a.debugMu.RLock()
	p := a.debugProvider
	a.debugMu.RUnlock()
	return p
}

// New returns an App whose uptime counts from now.
func New(version, agentBin, logPath string) *App {
	return &App{Version: version, AgentBin: agentBin, LogPath: logPath, started: time.Now()}
}

func (a *App) uptimeS() uint64 {
	return uint64(time.Since(a.started).Seconds())
}

// statusLine is one key=value pair of the /v1/status answer.
type statusLine struct {
	key, value string
}

// statusLines builds the /v1/status answer in Bun dialect order: the Bun
// ServerMode fields first, then the Rust host extras the controller and the
// panel already read (host_impl, agent, agent_state, config_loaded, models,
// model, uptime_s). Empty values are dropped by formatLines, Bun semantics.
func (a *App) statusLines() []statusLine {
	total, available := meminfo()
	account := "signed_out"
	agentState := "starting"
	models := "0"
	model := ""
	configLoaded := "0"
	extra := make([]statusLine, 0, 5)
	rt := a.runtimeStatus()
	if rt != nil {
		if rt.Account != "" {
			account = rt.Account
		}
		if rt.AgentState != "" {
			agentState = rt.AgentState
		}
		if rt.Models > 0 {
			models = strconv.Itoa(rt.Models)
		}
		model = rt.Model
		if rt.ConfigLoaded {
			configLoaded = "1"
		}
		extra = append(extra,
			statusLine{"remote_phase", rt.RemotePhase},
			statusLine{"remote_signal", rt.RemoteSignal},
			statusLine{"remote_peers", strconv.Itoa(rt.RemotePeers)},
			statusLine{"remote_message", rt.RemoteMessage},
			statusLine{"host_id", rt.HostID},
		)
	}
	lines := []statusLine{
		{"version", a.Version},
		{"host_impl", "go"},
		{"account", account},
		{"server", "online"},
		{"server_name", hostname()},
		{"server_message", ""},
		{"memory_level", memoryLevel(total, available)},
		{"memory_limit", strconv.FormatUint(total, 10)},
		{"memory_available", strconv.FormatUint(available, 10)},
		{"turn_limit", strconv.FormatUint(uint64(turnLimit(total)), 10)},
		{"agent", a.AgentBin},
		{"agent_state", agentState},
		{"config_loaded", configLoaded},
		{"models", models},
		{"model", model},
		{"uptime_s", strconv.FormatUint(a.uptimeS(), 10)},
	}
	return append(lines, extra...)
}

var lineBreaks = regexp.MustCompile(`[\r\n]+`)

// formatLines renders key=value lines, Bun formatLines semantics: entries
// with an empty value are skipped and CR/LF runs in a value collapse to one
// space, so a free-text value can never break the line protocol.
func formatLines(lines []statusLine) string {
	var b strings.Builder
	for _, line := range lines {
		if line.value == "" {
			continue
		}
		b.WriteString(line.key)
		b.WriteByte('=')
		b.WriteString(lineBreaks.ReplaceAllString(line.value, " "))
		b.WriteByte('\n')
	}
	return b.String()
}

func (a *App) handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, formatLines(a.statusLines()))
}

// health mirrors the Rust /v1/health.
func (a *App) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"version":  a.Version,
		"uptime_s": a.uptimeS(),
	})
}

// metrics mirrors the Rust /v1/metrics JSON field for field.
type metrics struct {
	PID            int    `json:"pid"`
	HostImpl       string `json:"host_impl"`
	RSSMB          uint64 `json:"rss_mb"`
	Threads        uint64 `json:"threads"`
	UptimeS        uint64 `json:"uptime_s"`
	RAMTotalMB     uint64 `json:"ram_total_mb"`
	RAMAvailableMB uint64 `json:"ram_available_mb"`
	Load1          string `json:"load1"`
	Cores          int    `json:"cores"`
	Version        string `json:"version"`
	Agent          string `json:"agent"`
	ConfigLoaded   bool   `json:"config_loaded"`
}

func (a *App) handleMetrics(w http.ResponseWriter, r *http.Request) {
	total, available := meminfo()
	writeJSON(w, http.StatusOK, metrics{
		PID:            os.Getpid(),
		HostImpl:       "go",
		RSSMB:          selfRSSKB() / 1024,
		Threads:        selfThreads(),
		UptimeS:        a.uptimeS(),
		RAMTotalMB:     total / 1024 / 1024,
		RAMAvailableMB: available / 1024 / 1024,
		Load1:          load1(),
		Cores:          runtime.NumCPU(),
		Version:        a.Version,
		Agent:          a.AgentBin,
		ConfigLoaded:   false,
	})
}

// handleModels mirrors the Rust /v1/models: the ACP models value, which is
// an empty array while no ACP session exists (P1 wires the real client).
func (a *App) handleModels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "[]")
}

// readTail returns the last maxBytes of the file, lossily decoded, dropping
// a partial first line when the read started mid-line. Port of the Rust
// read_tail: /v1/logs used to read the whole file, a 100 MB allocation on a
// phone to print 60 lines.
func readTail(path string, maxBytes int64) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	length := info.Size()
	truncated := length > maxBytes
	if truncated {
		if _, err := file.Seek(length-maxBytes, io.SeekStart); err != nil {
			return "", err
		}
	}
	buffer, err := io.ReadAll(io.LimitReader(file, maxBytes))
	if err != nil {
		return "", err
	}
	text := strings.ToValidUTF8(string(buffer), "�")
	if truncated {
		if index := strings.IndexByte(text, '\n'); index >= 0 {
			text = text[index+1:]
		}
	}
	return text, nil
}

// handleLogs mirrors the Rust /v1/logs: ?n= default 60, max 2000, last
// 256 KiB of OPENBOT_HEADLESS_LOG, text/plain. 404 when no log is configured.
func (a *App) handleLogs(w http.ResponseWriter, r *http.Request) {
	if a.LogPath == "" {
		http.Error(w, "no log configured", http.StatusNotFound)
		return
	}
	n := 60
	if raw := r.URL.Query().Get("n"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			n = parsed
		}
	}
	if n > 2000 {
		n = 2000
	}
	if n < 0 {
		n = 0
	}
	text, err := readTail(a.LogPath, 256*1024)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if text == "" {
		lines = nil
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	for _, line := range lines {
		fmt.Fprintln(w, line)
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
}

// Handler routes the control socket. Unknown paths answer 404 in the Bun
// key=value dialect, a wrong method on a known path answers 405.
func (a *App) Handler() http.Handler {
	routes := map[string]http.HandlerFunc{
		"/v1/status":  a.handleStatus,
		"/v1/health":  a.handleHealth,
		"/v1/metrics": a.handleMetrics,
		"/v1/models":  a.handleModels,
		"/v1/logs":    a.handleLogs,
	}
	for path, handler := range DebugRoutes(a.debugProviderNow()) {
		routes[path] = handler
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler, ok := routes[r.URL.Path]
		if !ok {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, "error=not_found\n")
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusMethodNotAllowed)
			fmt.Fprint(w, "error=method_not_allowed\n")
			return
		}
		handler(w, r)
	})
}
