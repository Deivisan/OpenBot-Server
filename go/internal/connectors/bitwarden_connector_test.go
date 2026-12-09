package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Fake credentials: obviously synthetic, hermetic-suite only.
const (
	fakeBitwardenClientID     = "fake-client-id"
	fakeBitwardenClientSecret = "fake-client-secret-xyz"
	fakeBitwardenPassword     = "fake-master-password-xyz"
	fakeBitwardenSessionKey   = "fake-session-key"
	fakeBitwardenServer       = "https://vault.example.com"
)

type bitwardenFakeCall struct {
	args []string
	env  map[string]string
}

// bitwardenFakeCLI is a scripted BitwardenCLI: no real bw binary, no
// network. Find/Run behaviour is programmed per test; every call is
// recorded (args + env) for sequence and secrecy assertions.
type bitwardenFakeCLI struct {
	mu sync.Mutex

	findErr error
	findExe string

	statusOut  string
	statusErr  error
	loginErr   error
	unlockErr  []error
	unlockOut  string
	syncErr    error
	foldersOut string

	onLogin func()
	gate    chan struct{} // when non-nil, unlock blocks until closed or ctx ends

	calls []bitwardenFakeCall
}

func newBitwardenFakeCLI() *bitwardenFakeCLI {
	return &bitwardenFakeCLI{
		findExe:    "/fake/bw",
		statusOut:  `{"status":"unauthenticated","serverUrl":null}`,
		unlockOut:  fakeBitwardenSessionKey + "\n",
		foldersOut: `[{"id":"folder-1","name":"Shared with OpenBot"}]`,
	}
}

func (f *bitwardenFakeCLI) Find(context.Context, bool) (string, error) {
	if f.findErr != nil {
		return "", f.findErr
	}
	return f.findExe, nil
}

func (f *bitwardenFakeCLI) Run(ctx context.Context, _ string, args []string, env map[string]string) (string, error) {
	f.mu.Lock()
	cpEnv := make(map[string]string, len(env))
	for k, v := range env {
		cpEnv[k] = v
	}
	f.calls = append(f.calls, bitwardenFakeCall{args: append([]string(nil), args...), env: cpEnv})
	f.mu.Unlock()

	switch {
	case len(args) == 0:
		return "", ErrBitwardenCLIFailed
	case args[0] == "status":
		if f.statusErr != nil {
			return "", f.statusErr
		}
		return f.statusOut, nil
	case args[0] == "login":
		if f.onLogin != nil {
			f.onLogin()
		}
		if f.loginErr != nil {
			return "", f.loginErr
		}
		return "", nil
	case args[0] == "unlock":
		if f.gate != nil {
			select {
			case <-f.gate:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.unlockErr) > 0 {
			err := f.unlockErr[0]
			f.unlockErr = f.unlockErr[1:]
			return "", err
		}
		return f.unlockOut, nil
	case args[0] == "sync":
		if f.syncErr != nil {
			return "", f.syncErr
		}
		return "", nil
	case args[0] == "list":
		return f.foldersOut, nil
	default: // logout, config
		return "", nil
	}
}

func (f *bitwardenFakeCLI) callLog() []bitwardenFakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bitwardenFakeCall(nil), f.calls...)
}

func (f *bitwardenFakeCLI) joinedArgs() []string {
	var out []string
	for _, c := range f.callLog() {
		out = append(out, strings.Join(c.args, " "))
	}
	return out
}

type bitwardenFakeInstaller struct {
	exe string
	err error
}

func (i *bitwardenFakeInstaller) Install(context.Context) (string, error) {
	if i.err != nil {
		return "", i.err
	}
	return i.exe, nil
}

func bitwardenTestService(t *testing.T, fake *bitwardenFakeCLI) (*BitwardenService, *FileBitwardenStore, string, string) {
	t.Helper()
	userData := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(userData))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	fileStore := NewFileBitwardenStore(cipher, userData)
	dataDir := filepath.Join(userData, "provider-state", "bitwarden-host")
	svc := NewBitwardenService(fake, fileStore, dataDir)
	t.Cleanup(svc.Shutdown)
	return svc, fileStore, userData, dataDir
}

func bitwardenValidInput() BitwardenConnectInput {
	return BitwardenConnectInput{
		ServerURL:      fakeBitwardenServer + "/",
		ClientID:       fakeBitwardenClientID,
		ClientSecret:   fakeBitwardenClientSecret,
		MasterPassword: fakeBitwardenPassword,
	}
}

func bitwardenWaitState(t *testing.T, svc *BitwardenService, want string) BitwardenStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := svc.Status()
		if st.State == want {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("state = %q (error %v), want %q within 5s", st.State, st.Error, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBitwardenServerAddress(t *testing.T) {
	tests := []struct {
		name  string
		in    string
		want  string
		valid bool
	}{
		{name: "plain https", in: "https://vault.example.com", want: "https://vault.example.com", valid: true},
		{name: "trailing slash dropped", in: "https://vault.example.com/", want: "https://vault.example.com", valid: true},
		{name: "path kept, trailing slashes dropped", in: "https://vault.example.com/base///", want: "https://vault.example.com/base", valid: true},
		{name: "default port dropped", in: "https://vault.example.com:443/", want: "https://vault.example.com", valid: true},
		{name: "custom port kept", in: "https://vault.example.com:8443/", want: "https://vault.example.com:8443", valid: true},
		{name: "surrounding space trimmed", in: "  https://vault.example.com  ", want: "https://vault.example.com", valid: true},
		{name: "http rejected", in: "http://vault.example.com"},
		{name: "userinfo rejected", in: "https://user:pass@vault.example.com"},
		{name: "query rejected", in: "https://vault.example.com/?x=1"},
		{name: "empty rejected", in: ""},
		{name: "no host rejected", in: "https:///path"},
		{name: "garbage rejected", in: "::not a url::"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := bitwardenServerAddress(tt.in)
			if ok != tt.valid {
				t.Fatalf("ok = %v, want %v (got %q)", ok, tt.valid, got)
			}
			if tt.valid && got != tt.want {
				t.Fatalf("address = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestBitwardenRoutesTable(t *testing.T) {
	fake := newBitwardenFakeCLI()
	svc, _, _, _ := bitwardenTestService(t, fake)
	routes := BitwardenRoutes(svc)
	if len(routes) != 3 {
		t.Fatalf("routes = %d, want 3", len(routes))
	}
	want := map[string]bool{
		"/v1/admin/connectors/bitwarden/status":     true,
		"/v1/admin/connectors/bitwarden/connect":    true,
		"/v1/admin/connectors/bitwarden/disconnect": true,
	}
	for _, r := range routes {
		if r.Method != "POST" || r.Capability != CapabilityBitwarden || !r.Admin || r.Handler == nil {
			t.Fatalf("route = %+v, want POST Admin bitwarden-connector-v1 with handler", r)
		}
		if !want[r.Pattern] {
			t.Fatalf("unexpected pattern %q", r.Pattern)
		}
	}
	if got := BitwardenRoutes(nil); got != nil {
		t.Fatalf("nil service routes = %v, want nil", got)
	}
	if got := WithBitwarden(nil, svc); got != nil {
		t.Fatalf("WithBitwarden(nil router) = %v, want nil", got)
	}
	if got := WithBitwarden(nil, nil); got != nil {
		t.Fatalf("WithBitwarden(nil, nil) = %v, want nil", got)
	}
}

func TestBitwardenStatusDisconnected(t *testing.T) {
	fake := newBitwardenFakeCLI()
	svc, _, _, _ := bitwardenTestService(t, fake)
	st := svc.Status()
	if st.State != "disconnected" || st.ServerURL != nil || st.Error != nil {
		t.Fatalf("status = %+v, want disconnected with nils", st)
	}
	if err := svc.Load(context.Background()); err != nil {
		t.Fatalf("Load empty: %v", err)
	}
	if st := svc.Status(); st.State != "disconnected" {
		t.Fatalf("status after empty load = %+v", st)
	}
}

func TestBitwardenConnectInvalidInput(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(in *BitwardenConnectInput)
	}{
		{name: "http server", mutate: func(in *BitwardenConnectInput) { in.ServerURL = "http://vault.example.com" }},
		{name: "empty client id", mutate: func(in *BitwardenConnectInput) { in.ClientID = "  " }},
		{name: "empty client secret", mutate: func(in *BitwardenConnectInput) { in.ClientSecret = "" }},
		{name: "empty master password", mutate: func(in *BitwardenConnectInput) { in.MasterPassword = "" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newBitwardenFakeCLI()
			svc, fileStore, _, _ := bitwardenTestService(t, fake)
			in := bitwardenValidInput()
			tt.mutate(&in)
			st, err := svc.Connect(context.Background(), in)
			if err != nil {
				t.Fatalf("Connect invalid input: %v, want status-only answer", err)
			}
			if st.State != "disconnected" || st.Error == nil || *st.Error != bitwardenTextHostInput {
				t.Fatalf("status = %+v, want disconnected + hostInput text", st)
			}
			if n := len(fake.callLog()); n != 0 {
				t.Fatalf("driver calls = %d, want 0 on invalid input", n)
			}
			if rec, err := fileStore.Load(context.Background()); err != nil || rec != nil {
				t.Fatalf("stored record = %+v, %v; want none", rec, err)
			}
		})
	}
}

func TestBitwardenConnectSuccess(t *testing.T) {
	fake := newBitwardenFakeCLI()
	fake.gate = make(chan struct{})
	svc, fileStore, userData, dataDir := bitwardenTestService(t, fake)

	st, err := svc.Connect(context.Background(), bitwardenValidInput())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	// The unlock is gated, so the attempt must still be in flight.
	if st.State != "connecting" || st.ServerURL == nil || *st.ServerURL != fakeBitwardenServer {
		t.Fatalf("immediate status = %+v, want connecting at normalized server", st)
	}
	close(fake.gate)
	st = bitwardenWaitState(t, svc, "connected")
	if st.Error != nil || st.ServerURL == nil || *st.ServerURL != fakeBitwardenServer {
		t.Fatalf("connected status = %+v", st)
	}

	// CLI sequence: status → config server → login --apikey → unlock → sync → list folders.
	wantSeq := []string{
		"status",
		"config server " + fakeBitwardenServer,
		"login --apikey",
		"unlock --passwordenv BW_PASSWORD --raw",
		"sync",
		"list folders",
	}
	gotSeq := fake.joinedArgs()
	if strings.Join(gotSeq, "|") != strings.Join(wantSeq, "|") {
		t.Fatalf("cli sequence = %v, want %v", gotSeq, wantSeq)
	}
	calls := fake.callLog()
	for i, c := range calls {
		if c.env["BITWARDENCLI_APPDATA_DIR"] != dataDir {
			t.Fatalf("call %d env appdata = %q, want %q", i, c.env["BITWARDENCLI_APPDATA_DIR"], dataDir)
		}
		for _, secret := range []string{fakeBitwardenClientID, fakeBitwardenClientSecret, fakeBitwardenPassword, fakeBitwardenSessionKey} {
			if strings.Contains(strings.Join(c.args, " "), secret) {
				t.Fatalf("call %d argv carries a secret: %v", i, c.args)
			}
		}
	}
	if got := calls[2].env["BW_CLIENTID"]; got != fakeBitwardenClientID {
		t.Fatalf("login BW_CLIENTID = %q", got)
	}
	if got := calls[2].env["BW_CLIENTSECRET"]; got != fakeBitwardenClientSecret {
		t.Fatalf("login BW_CLIENTSECRET = %q", got)
	}
	if got := calls[3].env["BW_PASSWORD"]; got != fakeBitwardenPassword {
		t.Fatalf("unlock BW_PASSWORD = %q", got)
	}
	if got := calls[4].env["BW_SESSION"]; got != fakeBitwardenSessionKey {
		t.Fatalf("sync BW_SESSION = %q", got)
	}
	if got := calls[5].env["BW_SESSION"]; got != fakeBitwardenSessionKey {
		t.Fatalf("list BW_SESSION = %q", got)
	}

	// Record sealed at rest: no plaintext secret in the file, Load round-trips.
	raw, err := os.ReadFile(filepath.Join(userData, bunBitwardenConnectorFile))
	if err != nil {
		t.Fatalf("read store file: %v", err)
	}
	for _, secret := range []string{fakeBitwardenClientSecret, fakeBitwardenPassword} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("store file contains plaintext secret %q", secret)
		}
	}
	rec, err := fileStore.Load(context.Background())
	if err != nil || rec == nil {
		t.Fatalf("Load after connect = %+v, %v", rec, err)
	}
	if rec.ServerURL != fakeBitwardenServer || rec.ClientID != fakeBitwardenClientID ||
		rec.ClientSecret != fakeBitwardenClientSecret || rec.MasterPassword != fakeBitwardenPassword || rec.ConnectedAt <= 0 {
		t.Fatalf("stored record = %+v", rec)
	}
}

func TestBitwardenConnectSkipsLoginWhenAlreadyConfigured(t *testing.T) {
	fake := newBitwardenFakeCLI()
	fake.statusOut = `{"status":"unlocked","serverUrl":"` + fakeBitwardenServer + `"}`
	svc, _, _, _ := bitwardenTestService(t, fake)
	in := bitwardenValidInput()
	in.ServerURL = fakeBitwardenServer
	if _, err := svc.Connect(context.Background(), in); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	st := bitwardenWaitState(t, svc, "connected")
	if st.Error != nil {
		t.Fatalf("connected status error = %q", *st.Error)
	}
	want := []string{"status", "unlock --passwordenv BW_PASSWORD --raw", "sync", "list folders"}
	if got := fake.joinedArgs(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("cli sequence = %v, want %v (no login dance)", got, want)
	}
}

func TestBitwardenConnectFailures(t *testing.T) {
	tests := []struct {
		name       string
		configure  func(f *bitwardenFakeCLI)
		wantErr    string
		checkCalls func(t *testing.T, calls []bitwardenFakeCall)
	}{
		{
			name: "login refused",
			configure: func(f *bitwardenFakeCLI) {
				f.loginErr = ErrBitwardenCLIFailed
			},
			wantErr: bitwardenTextSignInFailed,
		},
		{
			name: "outdated cli preserved at login",
			configure: func(f *bitwardenFakeCLI) {
				f.loginErr = ErrBitwardenCLIOutdated
			},
			wantErr: bitwardenTextCLIOutdated,
		},
		{
			name: "unlock refused",
			configure: func(f *bitwardenFakeCLI) {
				f.unlockErr = []error{ErrBitwardenCLIFailed}
			},
			wantErr: bitwardenTextUnlockFailed,
		},
		{
			name: "unlock empty key",
			configure: func(f *bitwardenFakeCLI) {
				f.unlockOut = "  \n"
			},
			wantErr: bitwardenTextUnlockFailed,
		},
		{
			name: "no shared folder",
			configure: func(f *bitwardenFakeCLI) {
				f.foldersOut = `[{"id":"f-1","name":"Other"}]`
			},
			wantErr: bitwardenTextFolderMissing,
		},
		{
			name: "two shared folders",
			configure: func(f *bitwardenFakeCLI) {
				f.foldersOut = `[{"id":"f-1","name":"Shared with OpenBot"},{"id":"f-2","name":"Shared with OpenBot"}]`
			},
			wantErr: bitwardenTextFolderMissing,
		},
		{
			name: "null folder id",
			configure: func(f *bitwardenFakeCLI) {
				f.foldersOut = `[{"id":null,"name":"Shared with OpenBot"}]`
			},
			wantErr: bitwardenTextFolderMissing,
		},
		{
			name: "status call fails",
			configure: func(f *bitwardenFakeCLI) {
				f.statusErr = ErrBitwardenCLIFailed
			},
			wantErr: bitwardenTextHostFailed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newBitwardenFakeCLI()
			svc, fileStore, _, dataDir := bitwardenTestService(t, fake)
			tt.configure(fake)
			// Plant CLI state the failure path must clean up.
			fake.onLogin = func() {
				_ = os.MkdirAll(dataDir, 0o755)
				_ = os.WriteFile(filepath.Join(dataDir, "state.json"), []byte(fakeBitwardenClientSecret), 0o600)
			}
			if _, err := svc.Connect(context.Background(), bitwardenValidInput()); err != nil {
				t.Fatalf("Connect: %v", err)
			}
			st := bitwardenWaitState(t, svc, "disconnected")
			if st.Error == nil || *st.Error != tt.wantErr {
				t.Fatalf("status = %+v, want error %q", st, tt.wantErr)
			}
			for _, secret := range []string{fakeBitwardenClientID, fakeBitwardenClientSecret, fakeBitwardenPassword} {
				if strings.Contains(*st.Error, secret) {
					t.Fatalf("status error leaks secret %q: %q", secret, *st.Error)
				}
			}
			if rec, err := fileStore.Load(context.Background()); err != nil || rec != nil {
				t.Fatalf("stored record after failure = %+v, %v; want none", rec, err)
			}
			if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
				t.Fatalf("dataDir still exists after failure (err=%v)", err)
			}
		})
	}
}

func TestBitwardenUnlockBackfillRetry(t *testing.T) {
	fake := newBitwardenFakeCLI()
	fake.unlockErr = []error{ErrBitwardenKeyIdBackfill}
	svc, _, _, _ := bitwardenTestService(t, fake)
	if _, err := svc.Connect(context.Background(), bitwardenValidInput()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	bitwardenWaitState(t, svc, "connected")
	unlocks := 0
	for _, c := range fake.joinedArgs() {
		if strings.HasPrefix(c, "unlock") {
			unlocks++
		}
	}
	if unlocks != 2 {
		t.Fatalf("unlock calls = %d, want 2 (backfill retry)", unlocks)
	}
}

func TestBitwardenCLIMissingHonest(t *testing.T) {
	fake := newBitwardenFakeCLI()
	fake.findErr = ErrBitwardenCLIMissing
	svc, fileStore, _, _ := bitwardenTestService(t, fake)
	if _, err := svc.Connect(context.Background(), bitwardenValidInput()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	st := bitwardenWaitState(t, svc, "disconnected")
	if st.Error == nil || *st.Error != bitwardenTextCLIMissing {
		t.Fatalf("status = %+v, want cliMissing text", st)
	}
	if n := len(fake.callLog()); n != 0 {
		t.Fatalf("driver run calls = %d, want 0 when CLI missing", n)
	}
	if rec, _ := fileStore.Load(context.Background()); rec != nil {
		t.Fatalf("stored record = %+v, want none", rec)
	}
}

func TestBitwardenInstallerSeam(t *testing.T) {
	t.Run("installs when finder misses", func(t *testing.T) {
		fake := newBitwardenFakeCLI()
		fake.findErr = ErrBitwardenCLIMissing
		svc, _, _, _ := bitwardenTestService(t, fake)
		svc.Installer = &bitwardenFakeInstaller{exe: "/fake/installed-bw"}
		if _, err := svc.Connect(context.Background(), bitwardenValidInput()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		bitwardenWaitState(t, svc, "connected")
		if n := len(fake.callLog()); n == 0 {
			t.Fatal("expected CLI calls after install")
		}
	})
	t.Run("installer failure is honest", func(t *testing.T) {
		fake := newBitwardenFakeCLI()
		fake.findErr = ErrBitwardenCLIMissing
		svc, _, _, _ := bitwardenTestService(t, fake)
		svc.Installer = &bitwardenFakeInstaller{err: errors.New("download failed")}
		if _, err := svc.Connect(context.Background(), bitwardenValidInput()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		st := bitwardenWaitState(t, svc, "disconnected")
		if st.Error == nil || *st.Error != bitwardenTextCLIInstallFail {
			t.Fatalf("status = %+v, want install-failed text", st)
		}
	})
}

func TestBitwardenDisconnectClears(t *testing.T) {
	fake := newBitwardenFakeCLI()
	svc, fileStore, userData, dataDir := bitwardenTestService(t, fake)
	if _, err := svc.Connect(context.Background(), bitwardenValidInput()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	bitwardenWaitState(t, svc, "connected")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("plant dataDir: %v", err)
	}

	st, err := svc.Disconnect(context.Background())
	if err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if st.State != "disconnected" || st.ServerURL != nil || st.Error != nil {
		t.Fatalf("status after disconnect = %+v", st)
	}
	if rec, err := fileStore.Load(context.Background()); err != nil || rec != nil {
		t.Fatalf("stored record after disconnect = %+v, %v", rec, err)
	}
	if _, err := os.Stat(filepath.Join(userData, bunBitwardenConnectorFile)); !os.IsNotExist(err) {
		t.Fatalf("store file still exists (err=%v)", err)
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("dataDir still exists (err=%v)", err)
	}
	// Disconnecting again is a clean no-op shape.
	if st, err := svc.Disconnect(context.Background()); err != nil || st.State != "disconnected" {
		t.Fatalf("second disconnect = %+v, %v", st, err)
	}
}

func TestBitwardenDisconnectWhileConnecting(t *testing.T) {
	fake := newBitwardenFakeCLI()
	fake.gate = make(chan struct{})
	svc, fileStore, _, _ := bitwardenTestService(t, fake)
	if _, err := svc.Connect(context.Background(), bitwardenValidInput()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if st := svc.Status(); st.State != "connecting" {
		t.Fatalf("state = %q, want connecting", st.State)
	}
	st, err := svc.Disconnect(context.Background())
	if err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if st.State != "disconnected" || st.Error != nil {
		t.Fatalf("status = %+v, want disconnected without error", st)
	}
	if rec, _ := fileStore.Load(context.Background()); rec != nil {
		t.Fatalf("stored record = %+v, want none (superseded attempt must not save)", rec)
	}
}

func TestBitwardenInvalidInputKeepsConnection(t *testing.T) {
	fake := newBitwardenFakeCLI()
	svc, _, _, _ := bitwardenTestService(t, fake)
	if _, err := svc.Connect(context.Background(), bitwardenValidInput()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	bitwardenWaitState(t, svc, "connected")

	in := bitwardenValidInput()
	in.ClientSecret = ""
	st, err := svc.Connect(context.Background(), in)
	if err != nil {
		t.Fatalf("Connect invalid: %v", err)
	}
	if st.State != "connected" || st.Error == nil || *st.Error != bitwardenTextHostInput {
		t.Fatalf("status = %+v, want still connected + hostInput error (Bun parity)", st)
	}
	// A successful disconnect clears the recorded error too.
	st, err = svc.Disconnect(context.Background())
	if err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if st.Error != nil {
		t.Fatalf("error after disconnect = %q, want nil", *st.Error)
	}
}

func TestBitwardenLoadRestoresRecord(t *testing.T) {
	fake := newBitwardenFakeCLI()
	svc, fileStore, userData, dataDir := bitwardenTestService(t, fake)
	rec := &BitwardenConnectorRecord{
		ServerURL: fakeBitwardenServer, ClientID: fakeBitwardenClientID,
		ClientSecret: fakeBitwardenClientSecret, MasterPassword: fakeBitwardenPassword,
		ConnectedAt: 12345,
	}
	if err := fileStore.Save(context.Background(), rec); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// A fresh service over the same store restores "connected"
	// (Bun: connected() is true with a stored record).
	cipher, err := store.EnsureCipher(store.KeyPath(userData))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	restored := NewBitwardenService(fake, NewFileBitwardenStore(cipher, userData), dataDir)
	defer restored.Shutdown()
	if err := restored.Load(context.Background()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	st := restored.Status()
	if st.State != "connected" || st.ServerURL == nil || *st.ServerURL != fakeBitwardenServer || st.Error != nil {
		t.Fatalf("restored status = %+v", st)
	}
	_ = svc

	// A corrupt file loads as an error and stays disconnected, no wire error.
	if err := os.WriteFile(filepath.Join(userData, bunBitwardenConnectorFile), []byte("not json"), 0o600); err != nil {
		t.Fatalf("plant corrupt file: %v", err)
	}
	broken := NewBitwardenService(fake, NewFileBitwardenStore(cipher, userData), dataDir)
	defer broken.Shutdown()
	if err := broken.Load(context.Background()); err == nil {
		t.Fatal("Load corrupt file: want error")
	}
	if st := broken.Status(); st.State != "disconnected" || st.Error != nil {
		t.Fatalf("broken status = %+v, want disconnected without wire error", st)
	}
}

func TestBitwardenRouteHandlers(t *testing.T) {
	fake := newBitwardenFakeCLI()
	svc, _, _, _ := bitwardenTestService(t, fake)
	handlers := map[string]teamapi.Handler{}
	for _, r := range BitwardenRoutes(svc) {
		handlers[r.Pattern] = r.Handler
	}
	ctx := context.Background()
	call := func(pattern, body string) (teamapi.Result, error) {
		return handlers[pattern](ctx, teamapi.Request{Method: "POST", Path: pattern, Body: json.RawMessage(body)})
	}

	res, err := call("/v1/admin/connectors/bitwarden/status", `{}`)
	if err != nil || res.Status != 200 {
		t.Fatalf("status = %v, %v", res, err)
	}
	body, _ := json.Marshal(res.Body)
	if !strings.Contains(string(body), `"state":"disconnected"`) {
		t.Fatalf("status body = %s", body)
	}
	if _, err := call("/v1/admin/connectors/bitwarden/status", `{"unexpected":true}`); err == nil {
		t.Fatal("expected error for non-empty status body")
	} else if te, ok := err.(*teamapi.Error); !ok || te.Code != "invalid_request" {
		t.Fatalf("error = %v, want invalid_request", err)
	}

	// Missing field → invalid_request (codec); present but empty → 200 honest status.
	if _, err := call("/v1/admin/connectors/bitwarden/connect", `{"serverUrl":"https://vault.example.com"}`); err == nil {
		t.Fatal("expected error for missing connect fields")
	} else if te, ok := err.(*teamapi.Error); !ok || te.Code != "invalid_request" {
		t.Fatalf("error = %v, want invalid_request", err)
	}
	longURL := fakeBitwardenServer + strings.Repeat("a", 3000)
	bad, _ := json.Marshal(map[string]string{
		"serverUrl": longURL, "clientId": "x", "clientSecret": "y", "masterPassword": "z",
	})
	if _, err := call("/v1/admin/connectors/bitwarden/connect", string(bad)); err == nil {
		t.Fatal("expected error for over-limit serverUrl")
	}

	res, err = call("/v1/admin/connectors/bitwarden/connect", `{"serverUrl":"https://vault.example.com","clientId":"`+fakeBitwardenClientID+`","clientSecret":"`+fakeBitwardenClientSecret+`","masterPassword":"`+fakeBitwardenPassword+`"}`)
	if err != nil {
		t.Fatalf("connect handler: %v", err)
	}
	// The attempt may already have finished; either way it must not
	// be disconnected-with-error.
	st := bitwardenWaitState(t, svc, "connected")
	if st.Error != nil {
		t.Fatalf("connected error = %q", *st.Error)
	}
	_ = res

	res, err = call("/v1/admin/connectors/bitwarden/disconnect", `{}`)
	if err != nil {
		t.Fatalf("disconnect handler: %v", err)
	}
	body, _ = json.Marshal(res.Body)
	if !strings.Contains(string(body), `"state":"disconnected"`) {
		t.Fatalf("disconnect body = %s", body)
	}
}

func TestBitwardenRedactAndTruncate(t *testing.T) {
	got := bitwardenRedact("token is fake-client-secret-xyz ok", []string{fakeBitwardenClientSecret, ""})
	if got != "token is *** ok" {
		t.Fatalf("redact = %q", got)
	}
	if s := bitwardenTruncateUTF16("😀😀", 3); s != "😀" {
		t.Fatalf("truncate astral = %q, want first emoji only (2 units of 3)", s)
	}
	if s := bitwardenTruncateUTF16("abc😀", 4); s != "abc" {
		t.Fatalf("truncate mixed = %q, want abc (emoji would exceed)", s)
	}
	if s := bitwardenTruncateUTF16("short", 2000); s != "short" {
		t.Fatalf("truncate short = %q", s)
	}
}

func TestBitwardenMemoryStoreRoundTrip(t *testing.T) {
	s := &MemoryBitwardenStore{}
	ctx := context.Background()
	if rec, err := s.Load(ctx); err != nil || rec != nil {
		t.Fatalf("empty load = %+v, %v", rec, err)
	}
	want := &BitwardenConnectorRecord{ServerURL: fakeBitwardenServer, ClientID: "id", ClientSecret: "sec", MasterPassword: "pw", ConnectedAt: 7}
	if err := s.Save(ctx, want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := s.Load(ctx)
	if err != nil || got == nil || *got != *want {
		t.Fatalf("load = %+v, %v", got, err)
	}
	got.ClientSecret = "mutated"
	again, _ := s.Load(ctx)
	if again.ClientSecret != "sec" {
		t.Fatalf("store aliases caller copy: %q", again.ClientSecret)
	}
	if err := s.Clear(ctx); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if rec, _ := s.Load(ctx); rec != nil {
		t.Fatalf("after clear = %+v", rec)
	}
}

func TestBitwardenNilServiceHonest(t *testing.T) {
	var svc *BitwardenService
	if st := svc.Status(); st.State != "disconnected" || st.Error != nil || st.ServerURL != nil {
		t.Fatalf("nil status = %+v", st)
	}
	if _, err := svc.Connect(context.Background(), bitwardenValidInput()); err == nil {
		t.Fatal("nil Connect: want unsupported error")
	} else if te, ok := err.(*teamapi.Error); !ok || te.Code != "unsupported" {
		t.Fatalf("nil Connect error = %v, want unsupported", err)
	}
	if _, err := svc.Disconnect(context.Background()); err == nil {
		t.Fatal("nil Disconnect: want unsupported error")
	}
	svc.Shutdown() // must not panic
}

func TestBitwardenExecDriverMissingCLI(t *testing.T) {
	// PATH pointed at an empty dir: the real finder must answer the
	// honest miss. The fallback dirs (/usr/local/bin etc.) may hold a
	// bw on some hosts, so only the no-crash contract is asserted
	// when a system bw exists.
	t.Setenv("PATH", t.TempDir())
	exe, err := ExecBitwardenCLI{}.Find(context.Background(), false)
	if err == nil {
		if !strings.HasSuffix(exe, "bw") {
			t.Fatalf("found %q, want a bw path", exe)
		}
		return
	}
	if !errors.Is(err, ErrBitwardenCLIMissing) {
		t.Fatalf("Find err = %v, want ErrBitwardenCLIMissing", err)
	}
	// A missing executable through Run is a typed failure, never a panic.
	if _, err := (ExecBitwardenCLI{}).Run(context.Background(), filepath.Join(t.TempDir(), "bw"), []string{"status"}, nil); !errors.Is(err, ErrBitwardenCLIFailed) {
		t.Fatalf("Run missing exe err = %v, want ErrBitwardenCLIFailed", err)
	}
}
