package vault

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// pmFakeDriver is a programmable PasswordManagerDriver for the
// registry tests (no CLI, no network).
type pmFakeDriver struct {
	id     PasswordManagerID
	mu     sync.Mutex
	status PasswordManagerStatus
	hosts  []string

	listeners  []func(PasswordManagerStatus)
	connectErr error
	calls      int
	lastMethod ConnectMethod
}

func newPMFakeDriver(id PasswordManagerID, st PasswordManagerStatus) *pmFakeDriver {
	return &pmFakeDriver{id: id, status: st}
}

func (f *pmFakeDriver) ID() PasswordManagerID { return f.id }

func (f *pmFakeDriver) Status() PasswordManagerStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *pmFakeDriver) setStatus(st PasswordManagerStatus) {
	f.mu.Lock()
	f.status = st
	listeners := append([]func(PasswordManagerStatus){}, f.listeners...)
	f.mu.Unlock()
	for _, l := range listeners {
		l(st)
	}
}

func (f *pmFakeDriver) Connect(ctx context.Context, m ConnectMethod) (PasswordManagerStatus, error) {
	f.mu.Lock()
	f.calls++
	f.lastMethod = m
	f.mu.Unlock()
	if f.connectErr != nil {
		return PasswordManagerStatus{}, f.connectErr
	}
	return f.Status(), nil
}

func (f *pmFakeDriver) Cancel(ctx context.Context) (PasswordManagerStatus, error) {
	return f.Status(), nil
}

func (f *pmFakeDriver) Disconnect(ctx context.Context) (PasswordManagerStatus, error) {
	return f.Status(), nil
}

func (f *pmFakeDriver) SignInHosts() []string { return append([]string(nil), f.hosts...) }

func (f *pmFakeDriver) OnChanged(listener func(PasswordManagerStatus)) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listeners = append(f.listeners, listener)
	return func() {}
}

func TestPMServiceDuplicateDrivers(t *testing.T) {
	st := DisconnectedManager(ManagerProtonPass)
	_, err := NewPasswordManagersService([]PasswordManagerDriver{
		newPMFakeDriver(ManagerProtonPass, st),
		newPMFakeDriver(ManagerProtonPass, st),
	})
	if err == nil {
		t.Fatal("duplicate driver ids: want error, got nil")
	}
}

func TestPMServiceRefusal(t *testing.T) {
	proton := newPMFakeDriver(ManagerProtonPass, PasswordManagerStatus{
		Manager: ManagerProtonPass, State: ManagerDisconnected,
		Methods: []string{"browser", "key"}, VaultNames: []string{},
	})
	svc, err := NewPasswordManagersService([]PasswordManagerDriver{proton})
	if err != nil {
		t.Fatal(err)
	}
	key := ConnectMethod{Kind: "key", Key: "k"}
	extra := ConnectMethod{Kind: "extra-password", Password: "p"}
	browserOnly := ConnectMethod{Kind: "browser"}

	tests := []struct {
		name    string
		manager string
		method  *ConnectMethod
		want    string
	}{
		{name: "unknown id", manager: "nope", method: nil, want: PMMsgUnknownManager},
		{name: "known id without driver", manager: "onepassword", method: nil, want: PMMsgUnknownManager},
		{name: "registered no method", manager: "protonpass", method: nil, want: ""},
		{name: "key offered", manager: "protonpass", method: &key, want: ""},
		{name: "extra-password rides browser", manager: "protonpass", method: &extra, want: ""},
		{name: "browser offered", manager: "protonpass", method: &browserOnly, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := svc.Refusal(tt.manager, tt.method); got != tt.want {
				t.Errorf("Refusal(%q) = %q, want %q", tt.manager, got, tt.want)
			}
		})
	}

	// A driver that offers only "key" must refuse browser AND
	// extra-password (which maps to browser).
	keyOnly := newPMFakeDriver(ManagerBitwarden, PasswordManagerStatus{
		Manager: ManagerBitwarden, State: ManagerDisconnected,
		Methods: []string{"key"}, VaultNames: []string{},
	})
	svc2, err := NewPasswordManagersService([]PasswordManagerDriver{keyOnly})
	if err != nil {
		t.Fatal(err)
	}
	if got := svc2.Refusal("bitwarden", &browserOnly); got != PMMsgMethodUnsupported {
		t.Errorf("browser on key-only = %q, want %q", got, PMMsgMethodUnsupported)
	}
	if got := svc2.Refusal("bitwarden", &extra); got != PMMsgMethodUnsupported {
		t.Errorf("extra-password on key-only = %q, want %q", got, PMMsgMethodUnsupported)
	}
	if got := svc2.Refusal("bitwarden", &key); got != "" {
		t.Errorf("key on key-only = %q, want allowed", got)
	}
}

func TestPMServiceListWireClamp(t *testing.T) {
	longURL := "https://" + strings.Repeat("a", PasswordManagersURLLimit)
	longErr := strings.Repeat("e", PMErrorLimit+100)
	names := make([]string, PasswordManagersVaultLimit+10)
	for i := range names {
		names[i] = strings.Repeat("v", PasswordManagersVaultNameLimit+5)
	}
	st := PasswordManagerStatus{
		Manager: ManagerProtonPass, State: ManagerSigningIn,
		SignInURL: &longURL, VaultNames: names, Error: &longErr,
	}
	d := newPMFakeDriver(ManagerProtonPass, st)
	svc, err := NewPasswordManagersService([]PasswordManagerDriver{d})
	if err != nil {
		t.Fatal(err)
	}
	list := svc.List()
	if len(list) != 1 {
		t.Fatalf("List len = %d, want 1", len(list))
	}
	got := list[0]
	if got.SignInURL != nil {
		t.Errorf("over-limit signInUrl must clamp to nil")
	}
	if got.Methods == nil {
		t.Errorf("methods must be [] not nil")
	}
	if len(got.VaultNames) != PasswordManagersVaultLimit {
		t.Errorf("vaultNames = %d, want %d", len(got.VaultNames), PasswordManagersVaultLimit)
	}
	if n := len([]rune(got.VaultNames[0])); n != PasswordManagersVaultNameLimit {
		t.Errorf("vault name runes = %d, want %d", n, PasswordManagersVaultNameLimit)
	}
	if got.Error == nil || len([]rune(*got.Error)) != PMErrorLimit {
		t.Errorf("error must clamp to %d runes", PMErrorLimit)
	}

	// Cap at PasswordManagersLimit statuses.
	drivers := make([]PasswordManagerDriver, 0, PasswordManagersLimit+1)
	for i := 0; i < PasswordManagersLimit+1; i++ {
		id := PasswordManagerID("m" + string(rune('a'+i%26)) + string(rune('0'+i/26)))
		drivers = append(drivers, newPMFakeDriver(id, DisconnectedManager(ManagerProtonPass)))
	}
	svc2, err := NewPasswordManagersService(drivers)
	if err != nil {
		t.Fatal(err)
	}
	if got := svc2.List(); len(got) != PasswordManagersLimit {
		t.Errorf("capped List = %d, want %d", len(got), PasswordManagersLimit)
	}
}

func TestPMServiceConnectRefused(t *testing.T) {
	d := newPMFakeDriver(ManagerProtonPass, PasswordManagerStatus{
		Manager: ManagerProtonPass, State: ManagerDisconnected,
		Methods: []string{"browser"}, VaultNames: []string{},
	})
	svc, err := NewPasswordManagersService([]PasswordManagerDriver{d})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.Connect(context.Background(), "protonpass", ConnectMethod{Kind: "key", Key: "k"})
	if !errors.Is(err, ErrPMRefused) {
		t.Fatalf("err = %v, want ErrPMRefused", err)
	}
	if !strings.Contains(err.Error(), PMMsgMethodUnsupported) {
		t.Errorf("err must carry the refusal text: %v", err)
	}
	d.mu.Lock()
	calls := d.calls
	d.mu.Unlock()
	if calls != 0 {
		t.Errorf("driver Connect called %d times on refusal, want 0", calls)
	}

	_, err = svc.Disconnect(context.Background(), "onepassword")
	if !errors.Is(err, ErrPMRefused) || !strings.Contains(err.Error(), PMMsgUnknownManager) {
		t.Errorf("disconnect unknown err = %v, want ErrPMRefused + unknown text", err)
	}
}

func TestPMServiceSignInPageAndChanged(t *testing.T) {
	urlOK := "https://account.proton.me/login"
	d := newPMFakeDriver(ManagerProtonPass, PasswordManagerStatus{Manager: ManagerProtonPass})
	d.hosts = []string{"account.proton.me"}
	svc, err := NewPasswordManagersService([]PasswordManagerDriver{d})
	if err != nil {
		t.Fatal(err)
	}
	st := PasswordManagerStatus{SignInURL: &urlOK}
	if got := svc.SignInPage(ManagerProtonPass, &st); got != urlOK {
		t.Errorf("SignInPage = %q, want %q", got, urlOK)
	}
	bad := "http://account.proton.me/login"
	stBad := PasswordManagerStatus{SignInURL: &bad}
	if got := svc.SignInPage(ManagerProtonPass, &stBad); got != "" {
		t.Errorf("http SignInPage = %q, want empty", got)
	}
	if got := svc.SignInPage(ManagerBitwarden, &st); got != "" {
		t.Errorf("unregistered SignInPage = %q, want empty", got)
	}

	var mu sync.Mutex
	var seen []PasswordManagerStatus
	unsub := svc.OnChanged(func(s PasswordManagerStatus) {
		mu.Lock()
		seen = append(seen, s)
		mu.Unlock()
	})
	d.setStatus(PasswordManagerStatus{Manager: ManagerProtonPass, State: ManagerConnected})
	mu.Lock()
	got := append([]PasswordManagerStatus(nil), seen...)
	mu.Unlock()
	unsub()
	if len(got) != 1 || got[0].State != ManagerConnected {
		t.Errorf("forwarded statuses = %+v, want one connected", got)
	}
}

func TestPMDecodeConnectMethod(t *testing.T) {
	secretKey := strings.Repeat("SECRETKEY", 600) // > 4096
	tests := []struct {
		name    string
		raw     string
		wantErr bool
		kind    string
	}{
		{name: "browser", raw: `{"kind":"browser"}`, kind: "browser"},
		{name: "key", raw: `{"kind":"key","key":"pst_a::b"}`, kind: "key"},
		{name: "key empty", raw: `{"kind":"key","key":""}`, wantErr: true},
		{name: "key missing", raw: `{"kind":"key"}`, wantErr: true},
		{name: "key too long", raw: `{"kind":"key","key":"` + secretKey + `"}`, wantErr: true},
		{name: "extra", raw: `{"kind":"extra-password","password":"pw"}`, kind: "extra-password"},
		{name: "extra missing", raw: `{"kind":"extra-password"}`, wantErr: true},
		{name: "extra too long", raw: `{"kind":"extra-password","password":"` + strings.Repeat("p", PasswordManagersPasswordLimit+1) + `"}`, wantErr: true},
		{name: "unknown kind", raw: `{"kind":"smoke-signals"}`, wantErr: true},
		{name: "missing kind", raw: `{}`, wantErr: true},
		{name: "not json", raw: `{`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, err := DecodeConnectMethod(json.RawMessage(tt.raw))
			if tt.wantErr {
				if !errors.Is(err, ErrPMInvalidMethod) {
					t.Fatalf("err = %v, want ErrPMInvalidMethod", err)
				}
				if strings.Contains(err.Error(), "SECRETKEY") {
					t.Errorf("error leaks the secret key: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if m.Kind != tt.kind {
				t.Errorf("kind = %q, want %q", m.Kind, tt.kind)
			}
		})
	}
}

func pmTestCipher(t *testing.T, dir string) *store.Cipher {
	t.Helper()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	return cipher
}

func TestPMRecordStoreRoundTripNoPlaintext(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "openbot-protonpass-connector-v1.json")
	s := NewPMRecordStore(path, pmTestCipher(t, dir))
	record := []byte(`{"token":"pst_secret_do_not_leak","method":"key"}`)
	kept, err := s.Write(record, func() bool { return true })
	if err != nil || !kept {
		t.Fatalf("Write = (%v, %v), want (true, nil)", kept, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "pst_secret_do_not_leak") {
		t.Fatal("store file contains the plaintext token")
	}
	var env pmEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if env.Version != 1 || env.Record == "" || strings.Contains(env.Record, "pst_") {
		t.Fatalf("envelope = %+v, want sealed v1 without plaintext", env)
	}

	s2 := NewPMRecordStore(path, pmTestCipher(t, dir))
	if err := s2.Load(); err != nil {
		t.Fatal(err)
	}
	if got := string(s2.Read()); got != string(record) {
		t.Errorf("round-trip = %s, want %s", got, record)
	}
	if err := s2.Clear(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("after Clear file must be gone, stat err = %v", err)
	}
	if got := s2.Read(); got != nil {
		t.Errorf("after Clear Read = %s, want nil", got)
	}
}

func TestPMRecordStoreUnreadable(t *testing.T) {
	dir := t.TempDir()
	cipher := pmTestCipher(t, dir)

	t.Run("garbage file", func(t *testing.T) {
		path := filepath.Join(dir, "garbage.json")
		if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		s := NewPMRecordStore(path, cipher)
		if err := s.Load(); !errors.Is(err, ErrPMUnreadable) {
			t.Errorf("Load err = %v, want ErrPMUnreadable", err)
		}
		if s.Read() != nil {
			t.Errorf("unreadable store must read nil")
		}
	})
	t.Run("wrong version", func(t *testing.T) {
		path := filepath.Join(dir, "v2.json")
		sealed, err := cipher.Seal(`{}`)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.WriteJSONAtomic(path, pmEnvelope{Version: 2, Record: sealed}, 0o600); err != nil {
			t.Fatal(err)
		}
		s := NewPMRecordStore(path, cipher)
		if err := s.Load(); !errors.Is(err, ErrPMUnreadable) {
			t.Errorf("Load err = %v, want ErrPMUnreadable", err)
		}
	})
	t.Run("oversized", func(t *testing.T) {
		path := filepath.Join(dir, "big.json")
		if err := os.WriteFile(path, []byte(strings.Repeat("x", PMMaxEnvelopeBytes+1)), 0o600); err != nil {
			t.Fatal(err)
		}
		s := NewPMRecordStore(path, cipher)
		if err := s.Load(); !errors.Is(err, ErrPMUnreadable) {
			t.Errorf("Load err = %v, want ErrPMUnreadable", err)
		}
	})
	t.Run("missing is empty", func(t *testing.T) {
		s := NewPMRecordStore(filepath.Join(dir, "absent.json"), cipher)
		if err := s.Load(); err != nil {
			t.Errorf("missing Load err = %v, want nil", err)
		}
		if s.Read() != nil {
			t.Errorf("missing store must read nil")
		}
	})
}

func TestPMRecordStoreWriteCurrentGuard(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rec.json")
	s := NewPMRecordStore(path, pmTestCipher(t, dir))

	// current false up front: nothing written.
	kept, err := s.Write([]byte(`{"v":1}`), func() bool { return false })
	if err != nil || kept {
		t.Fatalf("Write(false) = (%v,%v), want (false,nil)", kept, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file must not exist after refused write, stat err = %v", err)
	}

	// current flips mid-write with no prior record: file removed again.
	calls := 0
	flip := func() bool { calls++; return calls == 1 }
	kept, err = s.Write([]byte(`{"v":2}`), flip)
	if err != nil || kept {
		t.Fatalf("Write(flip) = (%v,%v), want (false,nil)", kept, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file must be rolled back, stat err = %v", err)
	}

	// A good write, then a flipping write must restore the good record.
	if kept, err := s.Write([]byte(`{"v":3}`), func() bool { return true }); err != nil || !kept {
		t.Fatalf("good Write = (%v,%v)", kept, err)
	}
	calls = 0
	if kept, err := s.Write([]byte(`{"v":4}`), flip); err != nil || kept {
		t.Fatalf("Write(flip2) = (%v,%v), want (false,nil)", kept, err)
	}
	s2 := NewPMRecordStore(path, pmTestCipher(t, dir))
	if err := s2.Load(); err != nil {
		t.Fatal(err)
	}
	if got := string(s2.Read()); got != `{"v":3}` {
		t.Errorf("restored record = %s, want {\"v\":3}", got)
	}
}

func TestPMAllowedSignInPage(t *testing.T) {
	hosts := []string{"account.proton.me"}
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "ok", raw: "https://account.proton.me/login?x=1", want: "https://account.proton.me/login?x=1"},
		{name: "http", raw: "http://account.proton.me/login", want: ""},
		{name: "userinfo", raw: "https://user:pass@account.proton.me/", want: ""},
		{name: "port", raw: "https://account.proton.me:8443/", want: ""},
		{name: "other host", raw: "https://evil.example/login", want: ""},
		{name: "subdomain trick", raw: "https://account.proton.me.evil.example/", want: ""},
		{name: "garbage", raw: "://nope", want: ""},
		{name: "empty", raw: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := AllowedSignInPage(tt.raw, hosts); got != tt.want {
				t.Errorf("AllowedSignInPage(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}
