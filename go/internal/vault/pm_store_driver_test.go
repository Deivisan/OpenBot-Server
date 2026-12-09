package vault

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// pmFakeCLI is a scripted ProtonPassCLIRunner: no processes, no network.
type pmFakeCLI struct {
	mu      sync.Mutex
	calls   []pmFakeCall
	handler func(call pmFakeCall) (ProtonPassCLIResult, error)
}

type pmFakeCall struct {
	Exe  string
	Args []string
	Env  map[string]string
	Opts ProtonPassRunOptions
}

func (f *pmFakeCLI) run(ctx context.Context, exe string, args []string, opts ProtonPassRunOptions) (ProtonPassCLIResult, error) {
	call := pmFakeCall{Exe: exe, Args: append([]string(nil), args...), Env: opts.Env, Opts: opts}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	return f.handler(call)
}

func (f *pmFakeCLI) snapshot() []pmFakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pmFakeCall(nil), f.calls...)
}

func (f *pmFakeCLI) find(args ...string) []pmFakeCall {
	var out []pmFakeCall
	for _, c := range f.snapshot() {
		if strings.Join(c.Args, " ") == strings.Join(args, " ") {
			out = append(out, c)
		}
	}
	return out
}

var pmTestNow = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

func newPMTestDriver(t *testing.T, cli *pmFakeCLI) (*ProtonPassDriver, string, *PMRecordStore) {
	t.Helper()
	return newPMTestDriverOpts(t, cli, nil)
}

func newPMTestDriverOpts(t *testing.T, cli *pmFakeCLI, mutate func(*ProtonPassDriverOptions)) (*ProtonPassDriver, string, *PMRecordStore) {
	t.Helper()
	dir := t.TempDir()
	storePath := filepath.Join(dir, "openbot-protonpass-connector-v1.json")
	recStore := NewPMRecordStore(storePath, pmTestCipher(t, dir))
	opts := ProtonPassDriverOptions{
		Store:         recStore,
		DataDirectory: filepath.Join(dir, "provider-state", "protonpass-host"),
		HostName:      "testhost",
		Executable:    "pass-cli-fake",
		RunCLI:        cli.run,
		Now:           func() time.Time { return pmTestNow },
		OpenExtraPasswordPipe: func(directory string, onRead func(answer func(password string) error)) (string, func(), error) {
			return filepath.Join(directory, "extra-password"), func() {}, nil
		},
	}
	if mutate != nil {
		mutate(&opts)
	}
	d, err := NewProtonPassDriver(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Dispose(context.Background()) })
	return d, dir, recStore
}

func pmWaitStatus(t *testing.T, d *ProtonPassDriver, what string, pred func(PasswordManagerStatus) bool) PasswordManagerStatus {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		st := d.Status()
		if pred(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s; last status = %+v", what, st)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func pmConnected(st PasswordManagerStatus) bool { return st.State == ManagerConnected }

func pmFailed(st PasswordManagerStatus) bool { return st.State == ManagerFailed }

// keyFlowHandler answers the #store CLI sequence for a key connect.
func pmKeyFlowHandler(vaultListJSON string) func(pmFakeCall) (ProtonPassCLIResult, error) {
	return func(call pmFakeCall) (ProtonPassCLIResult, error) {
		switch strings.Join(call.Args, " ") {
		case "login":
			return ProtonPassCLIResult{Code: 0}, nil
		case "vault list --output json":
			return ProtonPassCLIResult{Code: 0, Stdout: vaultListJSON}, nil
		default:
			return ProtonPassCLIResult{Code: 0}, nil
		}
	}
}

func TestPMProtonKeyConnect(t *testing.T) {
	cli := &pmFakeCLI{handler: pmKeyFlowHandler(`{"vaults":[{"name":"Personal"},{"name":"Shared with OpenBot"}]}`)}
	d, dir, recStore := newPMTestDriver(t, cli)

	st, err := d.Connect(context.Background(), ConnectMethod{Kind: "key", Key: "pst_abc123::def456"})
	if err != nil {
		t.Fatal(err)
	}
	if st.State != ManagerSigningIn {
		t.Fatalf("immediate status state = %q, want signing-in", st.State)
	}
	st = pmWaitStatus(t, d, "connected", pmConnected)
	if len(st.VaultNames) != 2 || st.VaultNames[0] != pmProtonSharedVault {
		t.Errorf("vaultNames = %v, want shared vault first", st.VaultNames)
	}
	if st.LoginCount != nil {
		t.Errorf("loginCount = %v, want nil (fill index deferred)", *st.LoginCount)
	}
	if st.ExpiresAt != nil {
		t.Errorf("key connect expiresAt = %v, want nil", *st.ExpiresAt)
	}
	if st.SignInURL != nil || len(st.Methods) != 2 {
		t.Errorf("connected status = %+v, want no signInUrl and 2 methods", st)
	}

	// Token went via env only, never argv.
	logins := cli.find("login")
	if len(logins) != 1 {
		t.Fatalf("login calls = %d, want 1", len(logins))
	}
	if got := logins[0].Env[pmProtonTokenVariable]; got != "pst_abc123::def456" {
		t.Errorf("login env token = %q, want the access key", got)
	}
	for _, arg := range logins[0].Args {
		if strings.Contains(arg, "pst_") {
			t.Errorf("token leaked into argv: %v", logins[0].Args)
		}
	}

	// Sealed at rest: the file must not contain the token; the
	// decrypted record (in memory only) must.
	raw, err := os.ReadFile(filepath.Join(dir, "openbot-protonpass-connector-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "pst_abc123") {
		t.Fatal("store file contains the plaintext token")
	}
	if err := recStore.Load(); err != nil {
		t.Fatal(err)
	}
	var rec ProtonPassRecord
	if err := json.Unmarshal(recStore.Read(), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Token != "pst_abc123::def456" || rec.Method != "key" || rec.AgentName != nil {
		t.Errorf("record = %+v, want key token, method key, no agent", rec)
	}
	if rec.ConnectedAt != pmTestNow.UnixMilli() {
		t.Errorf("connectedAt = %d, want %d", rec.ConnectedAt, pmTestNow.UnixMilli())
	}
}

func TestPMProtonKeyInvalidAndPrefixed(t *testing.T) {
	cli := &pmFakeCLI{handler: pmKeyFlowHandler(`[]`)}
	d, _, recStore := newPMTestDriver(t, cli)

	st, err := d.Connect(context.Background(), ConnectMethod{Kind: "key", Key: "not-a-key"})
	if err != nil {
		t.Fatal(err)
	}
	if st.State != ManagerFailed || st.Error == nil || *st.Error != PMMsgProtonKeyInvalid {
		t.Errorf("invalid key status = %+v, want failed key-invalid", st)
	}
	if n := len(cli.snapshot()); n != 0 {
		t.Errorf("CLI calls on invalid key = %d, want 0", n)
	}

	// The env-style prefix is stripped (protonPassAccessKey).
	_, err = d.Connect(context.Background(), ConnectMethod{
		Kind: "key",
		Key:  "PROTON_PASS_PERSONAL_ACCESS_TOKEN=pst_prefixed::tok",
	})
	if err != nil {
		t.Fatal(err)
	}
	pmWaitStatus(t, d, "connected after prefixed key", pmConnected)
	if err := recStore.Load(); err != nil {
		t.Fatal(err)
	}
	var rec ProtonPassRecord
	if err := json.Unmarshal(recStore.Read(), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Token != "pst_prefixed::tok" {
		t.Errorf("stored token = %q, want prefix stripped", rec.Token)
	}
}

func TestPMProtonCLIFailureMapping(t *testing.T) {
	tests := []struct {
		name     string
		stderr   string
		wantMsg  string
		wantCode string
	}{
		{name: "plan", stderr: "this plan is not yet allowed to use our CLI", wantMsg: PMMsgProtonPlanMissing, wantCode: "plan"},
		{name: "expired", stderr: "invalid or expired personal access token", wantMsg: PMMsgProtonExpired, wantCode: "expired"},
		{name: "extra", stderr: "Incorrect extra password", wantMsg: PMMsgProtonExtraWrong, wantCode: "extra-password"},
		{name: "generic", stderr: "boom", wantMsg: PMMsgProtonFailed, wantCode: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cli := &pmFakeCLI{handler: func(call pmFakeCall) (ProtonPassCLIResult, error) {
				if strings.Join(call.Args, " ") == "login" {
					return ProtonPassCLIResult{Code: 1, Stderr: tt.stderr}, nil
				}
				return ProtonPassCLIResult{Code: 0}, nil
			}}
			d, _, _ := newPMTestDriver(t, cli)
			if _, err := d.Connect(context.Background(), ConnectMethod{Kind: "key", Key: "pst_a::b"}); err != nil {
				t.Fatal(err)
			}
			st := pmWaitStatus(t, d, "failed", pmFailed)
			if st.Error == nil || *st.Error != tt.wantMsg {
				t.Errorf("error = %v, want %q", st.Error, tt.wantMsg)
			}
			gotCode := ""
			if st.ErrorCode != nil {
				gotCode = *st.ErrorCode
			}
			if gotCode != tt.wantCode {
				t.Errorf("errorCode = %q, want %q", gotCode, tt.wantCode)
			}
			if st.Error != nil && strings.Contains(*st.Error, tt.stderr) {
				t.Errorf("status error leaks raw CLI output")
			}
		})
	}
}

// browserHandler answers the full #signIn scenario; loginSeen records
// whether the pipe file env was set.
func pmBrowserHandler(loginOutput string, onLogin func(call pmFakeCall) error) func(pmFakeCall) (ProtonPassCLIResult, error) {
	return func(call pmFakeCall) (ProtonPassCLIResult, error) {
		joined := strings.Join(call.Args, " ")
		switch {
		case joined == "login" && call.Env["PROTON_PASS_EXTRA_PASSWORD_FILE"] != "":
			if call.Opts.OnOutput != nil && loginOutput != "" {
				call.Opts.OnOutput(loginOutput)
			}
			if onLogin != nil {
				if err := onLogin(call); err != nil {
					return ProtonPassCLIResult{Code: -1}, nil
				}
			}
			return ProtonPassCLIResult{Code: 0}, nil
		case joined == "login":
			// #store session login (token env present).
			return ProtonPassCLIResult{Code: 0}, nil
		case joined == "vault list --output json" && call.Env["PROTON_PASS_EXTRA_PASSWORD_FILE"] != "":
			return ProtonPassCLIResult{Code: 0, Stdout: `[]`}, nil
		case joined == "vault create --name Shared with OpenBot":
			return ProtonPassCLIResult{Code: 0}, nil
		case strings.HasPrefix(joined, "agent create "):
			return ProtonPassCLIResult{Code: 0, Stdout: `{"token":"pst_agent::tok"}`}, nil
		case joined == "logout":
			return ProtonPassCLIResult{Code: 0}, nil
		case joined == "vault list --output json":
			return ProtonPassCLIResult{Code: 0, Stdout: `[{"name":"Shared with OpenBot"},{"name":"Personal"}]`}, nil
		default:
			return ProtonPassCLIResult{Code: 0}, nil
		}
	}
}

func TestPMProtonBrowserConnect(t *testing.T) {
	cli := &pmFakeCLI{handler: pmBrowserHandler("open https://account.proton.me/login?flow=1 now\n", nil)}
	d, _, recStore := newPMTestDriver(t, cli)

	var mu sync.Mutex
	var seen []PasswordManagerStatus
	d.OnChanged(func(s PasswordManagerStatus) {
		mu.Lock()
		seen = append(seen, s)
		mu.Unlock()
	})

	st, err := d.Connect(context.Background(), ConnectMethod{Kind: "browser"})
	if err != nil {
		t.Fatal(err)
	}
	if st.State != ManagerSigningIn || st.Step == nil || *st.Step != "browser" {
		t.Fatalf("immediate browser status = %+v, want signing-in/browser", st)
	}
	st = pmWaitStatus(t, d, "connected", pmConnected)
	if st.ExpiresAt == nil {
		t.Fatalf("browser connect must carry expiresAt")
	}
	wantExp := pmTestNow.Add(365 * 24 * time.Hour).UnixMilli()
	if *st.ExpiresAt != wantExp {
		t.Errorf("expiresAt = %d, want %d", *st.ExpiresAt, wantExp)
	}

	mu.Lock()
	var sawURL bool
	for _, s := range seen {
		if s.State == ManagerSigningIn && s.SignInURL != nil && *s.SignInURL == "https://account.proton.me/login?flow=1" {
			sawURL = true
		}
	}
	mu.Unlock()
	if !sawURL {
		t.Errorf("never observed signing-in with the allowlisted signInUrl; seen=%+v", seen)
	}

	var agentName string
	for _, c := range cli.snapshot() {
		if len(c.Args) >= 2 && c.Args[0] == "agent" && c.Args[1] == "create" {
			if len(c.Args) < 3 {
				t.Fatalf("agent create args = %v", c.Args)
			}
			agentName = c.Args[2]
		}
	}
	if !strings.HasPrefix(agentName, "OpenBot testhost ") {
		t.Errorf("agent name = %q, want %q prefix", agentName, "OpenBot testhost ")
	}
	if n := len(cli.find("vault", "create", "--name", "Shared with OpenBot")); n != 1 {
		t.Errorf("shared vault creates = %d, want 1", n)
	}
	if n := len(cli.find("logout")); n < 1 {
		t.Errorf("logout calls = %d, want >=1 (ensuring)", n)
	}

	if err := recStore.Load(); err != nil {
		t.Fatal(err)
	}
	var rec ProtonPassRecord
	if err := json.Unmarshal(recStore.Read(), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Token != "pst_agent::tok" || rec.Method != "browser" || rec.AgentName == nil || *rec.AgentName != agentName {
		t.Errorf("browser record = %+v, want agent token/browser/agentName", rec)
	}
}

func TestPMProtonBrowserExtraPassword(t *testing.T) {
	answered := make(chan string, 1)
	var pipeMu sync.Mutex
	var pipeOnRead func(answer func(password string) error)

	cli := &pmFakeCLI{handler: func(call pmFakeCall) (ProtonPassCLIResult, error) {
		joined := strings.Join(call.Args, " ")
		if joined == "login" && call.Env["PROTON_PASS_EXTRA_PASSWORD_FILE"] != "" {
			// Simulate the CLI asking for the extra password: fire
			// the driver's pipe callback, then wait for the answer.
			pipeMu.Lock()
			cb := pipeOnRead
			pipeMu.Unlock()
			if cb == nil {
				return ProtonPassCLIResult{Code: 1, Stderr: "pipe callback not captured"}, nil
			}
			cb(func(password string) error {
				answered <- password
				return nil
			})
			select {
			case <-answered:
				return ProtonPassCLIResult{Code: 0}, nil
			case <-time.After(3 * time.Second):
				return ProtonPassCLIResult{Code: -1}, nil
			}
		}
		return pmBrowserHandler("", nil)(call)
	}}
	d, _, _ := newPMTestDriverOpts(t, cli, func(opts *ProtonPassDriverOptions) {
		opts.OpenExtraPasswordPipe = func(directory string, onRead func(answer func(password string) error)) (string, func(), error) {
			pipeMu.Lock()
			pipeOnRead = onRead
			pipeMu.Unlock()
			return filepath.Join(directory, "extra-password"), func() {}, nil
		}
	})

	if _, err := d.Connect(context.Background(), ConnectMethod{Kind: "browser"}); err != nil {
		t.Fatal(err)
	}
	pmWaitStatus(t, d, "extra-password step", func(s PasswordManagerStatus) bool {
		return s.State == ManagerSigningIn && s.Step != nil && *s.Step == "extra-password"
	})
	if _, err := d.Connect(context.Background(), ConnectMethod{Kind: "extra-password", Password: "pw123"}); err != nil {
		t.Fatal(err)
	}
	// The fake login already consumed the answer off the channel.
	pmWaitStatus(t, d, "connected after extra password", pmConnected)
}

func TestPMProtonExtraPasswordNotAsked(t *testing.T) {
	cli := &pmFakeCLI{handler: pmKeyFlowHandler(`[]`)}
	d, _, _ := newPMTestDriver(t, cli)
	_, err := d.Connect(context.Background(), ConnectMethod{Kind: "extra-password", Password: "pw"})
	if err == nil || !strings.Contains(err.Error(), PMMsgProtonExtraNotAsked) {
		t.Fatalf("err = %v, want not-asked failure", err)
	}
}

func TestPMProtonCancel(t *testing.T) {
	release := make(chan struct{})
	cli := &pmFakeCLI{handler: func(call pmFakeCall) (ProtonPassCLIResult, error) {
		if strings.Join(call.Args, " ") == "login" {
			if call.Opts.OnOutput != nil {
				call.Opts.OnOutput("https://account.proton.me/login\n")
			}
			<-release
			return ProtonPassCLIResult{Code: 0}, nil
		}
		return ProtonPassCLIResult{Code: 0}, nil
	}}
	d, _, _ := newPMTestDriver(t, cli)
	if _, err := d.Connect(context.Background(), ConnectMethod{Kind: "browser"}); err != nil {
		t.Fatal(err)
	}
	pmWaitStatus(t, d, "signing-in", func(s PasswordManagerStatus) bool {
		return s.State == ManagerSigningIn && s.SignInURL != nil
	})
	st, err := d.Cancel(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.State != ManagerDisconnected || st.Error != nil || st.ErrorCode != nil {
		t.Errorf("after cancel = %+v, want clean disconnected", st)
	}
	close(release)
	// Let the orphaned goroutine finish before the test ends.
	_ = d.Dispose(context.Background())
}

func TestPMProtonDisconnect(t *testing.T) {
	cli := &pmFakeCLI{handler: pmKeyFlowHandler(`[]`)}
	d, dir, recStore := newPMTestDriver(t, cli)
	if _, err := d.Connect(context.Background(), ConnectMethod{Kind: "key", Key: "pst_a::b"}); err != nil {
		t.Fatal(err)
	}
	pmWaitStatus(t, d, "connected", pmConnected)

	dataDir := filepath.Join(dir, "provider-state", "protonpass-host")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "marker"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := d.Disconnect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.State != ManagerDisconnected {
		t.Errorf("after disconnect state = %q, want disconnected", st.State)
	}
	if _, err := os.Stat(recStore.StorePath()); !os.IsNotExist(err) {
		t.Errorf("record file must be gone, stat err = %v", err)
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Errorf("data dir must be gone, stat err = %v", err)
	}
	// A reconnect with the same key works from the clean slate.
	if _, err := d.Connect(context.Background(), ConnectMethod{Kind: "key", Key: "pst_a::b"}); err != nil {
		t.Fatal(err)
	}
	pmWaitStatus(t, d, "reconnected", pmConnected)
}

func TestPMProtonLoadExpiredRecord(t *testing.T) {
	cli := &pmFakeCLI{handler: pmKeyFlowHandler(`[]`)}
	dir := t.TempDir()
	recStore := NewPMRecordStore(filepath.Join(dir, "openbot-protonpass-connector-v1.json"), pmTestCipher(t, dir))
	past := pmTestNow.Add(-time.Hour).UnixMilli()
	rec := ProtonPassRecord{
		Token: "pst_a::b", EncryptionKey: "k", VaultNames: []string{},
		Method: "key", ExpiresAt: &past, ConnectedAt: pmTestNow.UnixMilli(),
	}
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if kept, err := recStore.Write(data, func() bool { return true }); err != nil || !kept {
		t.Fatalf("seed Write = (%v,%v)", kept, err)
	}
	d, err := NewProtonPassDriver(ProtonPassDriverOptions{
		Store:         recStore,
		DataDirectory: filepath.Join(dir, "data"),
		Executable:    "pass-cli-fake",
		RunCLI:        cli.run,
		Now:           func() time.Time { return pmTestNow },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := d.Status()
	if st.State != ManagerFailed || st.ErrorCode == nil || *st.ErrorCode != string(PMErrorCodeExpired) {
		t.Errorf("expired load status = %+v, want failed/expired", st)
	}
	if d.Connected() {
		t.Errorf("expired record must not report connected")
	}
}

func TestPMProtonPipeOpenClose(t *testing.T) {
	if _, err := exec.LookPath("mkfifo"); err != nil {
		t.Skip("mkfifo not available")
	}
	dir := t.TempDir()
	path, closeFn, err := pmOpenExtraPasswordPipe(dir, func(answer func(password string) error) {})
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		t.Errorf("mode = %v, want named pipe", info.Mode())
	}
	closeFn()
	closeFn() // idempotent
}
