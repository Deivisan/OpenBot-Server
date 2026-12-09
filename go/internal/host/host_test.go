package host

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFormatLines(t *testing.T) {
	got := formatLines([]statusLine{
		{"version", "0.0.1-go-headless"},
		{"empty", ""},
		{"message", "first line\nsecond line\r\nthird"},
		{"n", "1"},
	})
	want := "version=0.0.1-go-headless\nmessage=first line second line third\nn=1\n"
	if got != want {
		t.Errorf("formatLines =\n%q\nwant\n%q", got, want)
	}
}

func TestStatusLines(t *testing.T) {
	app := New("0.0.1-go-headless", "opencode", "")
	lines := map[string]string{}
	for _, line := range app.statusLines() {
		lines[line.key] = line.value
	}
	total, available := meminfo()
	want := map[string]string{
		"version":       "0.0.1-go-headless",
		"host_impl":     "go",
		"account":       "signed_out",
		"server":        "online",
		"agent":         "opencode",
		"agent_state":   "starting",
		"config_loaded": "0",
		"models":        "0",
		"memory_level":  memoryLevel(total, available),
		"turn_limit":    fmt.Sprint(turnLimit(total)),
	}
	for key, wantValue := range want {
		if got, ok := lines[key]; !ok {
			t.Errorf("status missing key %q", key)
		} else if got != wantValue {
			t.Errorf("status %s = %q, want %q", key, got, wantValue)
		}
	}
	rendered := formatLines(app.statusLines())
	for _, absent := range []string{"server_message=", "model="} {
		if strings.Contains(rendered, absent) {
			t.Errorf("rendered status should omit empty %q (Bun formatLines semantics)", absent)
		}
	}
	if name := lines["server_name"]; name == "" {
		t.Error("status server_name is empty")
	}
	if uptime := lines["uptime_s"]; uptime == "" {
		t.Error("status uptime_s is empty")
	}
}

func TestReadTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host.log")
	lines := make([]string, 0, 300)
	for i := 0; i < 300; i++ {
		lines = append(lines, fmt.Sprintf("line %03d", i))
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	text, err := readTail(path, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(text, "line 000\n") || !strings.HasSuffix(text, "line 299\n") {
		t.Errorf("readTail kept wrong range: starts %q ends %q", text[:20], text[len(text)-20:])
	}

	// A seek that lands mid-line drops the partial first line.
	big := strings.Repeat("x", 300*1024)
	if err := os.WriteFile(path, []byte(big+"\nline A\nline B\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	text, err = readTail(path, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "xxx") {
		t.Error("readTail kept a partial first line")
	}
	if !strings.HasSuffix(text, "line A\nline B\n") {
		t.Errorf("readTail tail = %q", text)
	}
}

// testServer starts the control handler on a temp Unix socket and returns a
// client that speaks to it like curl --unix-socket does.
func testServer(t *testing.T, app *App) *http.Client {
	t.Helper()
	dir := t.TempDir()
	socketPath := filepath.Join(dir, "control.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	server := &http.Server{Handler: app.Handler()}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", socketPath)
			},
		},
	}
}

func get(t *testing.T, client *http.Client, path string) (int, string, http.Header) {
	t.Helper()
	resp, err := client.Get("http://openbot" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body), resp.Header
}

func TestStatusLinesRuntimeOverlay(t *testing.T) {
	app := New("0.0.1-go-headless", "opencode", "")
	app.SetRuntime(func() RuntimeStatus {
		return RuntimeStatus{
			Account:      "signed_in",
			AgentState:   "idle",
			Models:       862,
			ConfigLoaded: true,
			RemotePhase:  "online",
			RemoteSignal: "ready",
			RemotePeers:  2,
			HostID:       "host-1",
		}
	})
	lines := map[string]string{}
	for _, line := range app.statusLines() {
		lines[line.key] = line.value
	}
	want := map[string]string{
		"account":       "signed_in",
		"agent_state":   "idle",
		"models":        "862",
		"config_loaded": "1",
		"remote_phase":  "online",
		"remote_signal": "ready",
		"remote_peers":  "2",
		"host_id":       "host-1",
	}
	for key, wantValue := range want {
		if got := lines[key]; got != wantValue {
			t.Errorf("status %s = %q, want %q", key, got, wantValue)
		}
	}
	if strings.Contains(formatLines(app.statusLines()), "remote_message=") {
		t.Errorf("empty remote_message should be dropped by formatLines")
	}
}

func TestEndpoints(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "host.log")
	logLines := []string{"boot", "listening", "turn 1", "turn 2"}
	if err := os.WriteFile(logPath, []byte(strings.Join(logLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	app := New("0.0.1-go-headless", "opencode", logPath)
	client := testServer(t, app)

	code, body, header := get(t, client, "/v1/status")
	if code != http.StatusOK {
		t.Fatalf("GET /v1/status = %d, want 200", code)
	}
	if ctype := header.Get("Content-Type"); !strings.HasPrefix(ctype, "text/plain") {
		t.Errorf("/v1/status content-type = %q, want text/plain", ctype)
	}
	for _, want := range []string{"version=0.0.1-go-headless\n", "host_impl=go\n", "account=signed_out\n", "server=online\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("/v1/status body missing %q in:\n%s", want, body)
		}
	}

	code, body, _ = get(t, client, "/v1/health")
	if code != http.StatusOK {
		t.Fatalf("GET /v1/health = %d, want 200", code)
	}
	var health struct {
		OK      bool   `json:"ok"`
		Version string `json:"version"`
		UptimeS uint64 `json:"uptime_s"`
	}
	if err := json.Unmarshal([]byte(body), &health); err != nil {
		t.Fatalf("/v1/health is not JSON: %v", err)
	}
	if !health.OK || health.Version != "0.0.1-go-headless" {
		t.Errorf("/v1/health = %+v", health)
	}

	code, body, _ = get(t, client, "/v1/metrics")
	if code != http.StatusOK {
		t.Fatalf("GET /v1/metrics = %d, want 200", code)
	}
	var metrics map[string]any
	if err := json.Unmarshal([]byte(body), &metrics); err != nil {
		t.Fatalf("/v1/metrics is not JSON: %v", err)
	}
	for _, key := range []string{"pid", "host_impl", "rss_mb", "threads", "uptime_s", "ram_total_mb", "ram_available_mb", "load1", "cores", "version", "agent", "config_loaded"} {
		if _, ok := metrics[key]; !ok {
			t.Errorf("/v1/metrics missing key %q", key)
		}
	}
	if metrics["host_impl"] != "go" {
		t.Errorf("/v1/metrics host_impl = %v, want go", metrics["host_impl"])
	}
	if pid, ok := metrics["pid"].(float64); !ok || int(pid) != os.Getpid() {
		t.Errorf("/v1/metrics pid = %v, want %d", metrics["pid"], os.Getpid())
	}
	if metrics["config_loaded"] != false {
		t.Errorf("/v1/metrics config_loaded = %v, want false", metrics["config_loaded"])
	}

	code, body, _ = get(t, client, "/v1/models")
	if code != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Errorf("GET /v1/models = %d %q, want 200 []", code, body)
	}

	code, body, _ = get(t, client, "/v1/logs")
	if code != http.StatusOK || body != "boot\nlistening\nturn 1\nturn 2\n" {
		t.Errorf("GET /v1/logs = %d %q", code, body)
	}
	code, body, _ = get(t, client, "/v1/logs?n=2")
	if code != http.StatusOK || body != "turn 1\nturn 2\n" {
		t.Errorf("GET /v1/logs?n=2 = %d %q", code, body)
	}

	code, _, _ = get(t, client, "/v1/unknown")
	if code != http.StatusNotFound {
		t.Errorf("GET /v1/unknown = %d, want 404", code)
	}
	resp, err := client.Post("http://openbot/v1/status", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /v1/status = %d, want 405", resp.StatusCode)
	}
}

func TestLogsWithoutLogFile(t *testing.T) {
	app := New("0.0.1-go-headless", "opencode", "")
	client := testServer(t, app)
	code, body, _ := get(t, client, "/v1/logs")
	if code != http.StatusNotFound || !strings.Contains(body, "no log configured") {
		t.Errorf("GET /v1/logs without log = %d %q, want 404 no log configured", code, body)
	}
}
