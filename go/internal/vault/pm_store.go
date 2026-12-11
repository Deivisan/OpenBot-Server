package vault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Password-manager registry/service + encrypted record store, mirroring
// src/main/password-managers/password-managers-service.ts,
// encrypted-record-store.ts and driver.ts in the Bun fork (pin 5221b9a),
// plus the wire limits of
// packages/contracts/src/team-protocol/password-managers-v1.ts.
//
// The concrete driver (ProtonPass, exec-based) lives in pm_store_driver.go.
// In the Bun host (native and headless alike) this service registers ONLY
// the Proton Pass driver; 1Password and Bitwarden are separate connector
// services with their own routes (connectors/onepassword|bitwarden), so
// List() here reports only registered drivers — never a fake connected
// state for a manager with no driver.

// Wire limits from password-managers-v1.ts.
const (
	// PMCapability is PASSWORD_MANAGERS_CAPABILITY.
	PMCapability = "password-managers-v1"
	// PMRouteList is PASSWORD_MANAGERS_ROUTES.list.
	PMRouteList = "/v1/admin/password-managers/list"
	// PMRouteConnect is PASSWORD_MANAGERS_ROUTES.connect.
	PMRouteConnect = "/v1/admin/password-managers/connect"
	// PMRouteCancel is PASSWORD_MANAGERS_ROUTES.cancel.
	PMRouteCancel = "/v1/admin/password-managers/cancel"
	// PMRouteDisconnect is PASSWORD_MANAGERS_ROUTES.disconnect.
	PMRouteDisconnect = "/v1/admin/password-managers/disconnect"

	// PasswordManagersIDLimit is PASSWORD_MANAGERS_ID_LIMIT (64).
	PasswordManagersIDLimit = 64
	// PasswordManagersLimit is PASSWORD_MANAGERS_LIMIT (32): max statuses
	// the list route returns.
	PasswordManagersLimit = 32
	// PasswordManagersKeyLimit is PASSWORD_MANAGERS_KEY_LIMIT (4096).
	PasswordManagersKeyLimit = 4096
	// PasswordManagersPasswordLimit is PASSWORD_MANAGERS_PASSWORD_LIMIT (1024).
	PasswordManagersPasswordLimit = 1024
	// PasswordManagersURLLimit is PASSWORD_MANAGERS_URL_LIMIT (8192).
	PasswordManagersURLLimit = 8192
	// PasswordManagersVaultLimit is PASSWORD_MANAGERS_VAULT_LIMIT (500).
	PasswordManagersVaultLimit = 500
	// PasswordManagersVaultNameLimit is PASSWORD_MANAGERS_VAULT_NAME_LIMIT (1024).
	PasswordManagersVaultNameLimit = 1024
	// PMErrorLimit is ERROR_LIMIT in route-password-managers.ts (2000).
	PMErrorLimit = 2000
	// PMMaxEnvelopeBytes is MAX_ENVELOPE_BYTES in encrypted-record-store.ts.
	PMMaxEnvelopeBytes = 64 * 1024
	// PMRecordStoreVersion is the envelope version (1).
	PMRecordStoreVersion = 1
)

// PasswordManagerStep is one of PASSWORD_MANAGER_STEPS (ipc-password-managers.ts).
type PasswordManagerStep string

const (
	// PMStepBrowser is the "browser" step (waiting for the sign-in page).
	PMStepBrowser PasswordManagerStep = "browser"
	// PMStepExtraPassword is the "extra-password" step (CLI asked for it).
	PMStepExtraPassword PasswordManagerStep = "extra-password"
	// PMStepSetup is the "setup" step (storing the connection record).
	PMStepSetup PasswordManagerStep = "setup"
)

// Connect-method kinds (PasswordManagerMethod / PasswordManagerConnectMethod).
const (
	// PMMethodBrowser is the "browser" connect method.
	PMMethodBrowser = "browser"
	// PMMethodKey is the "key" connect method (personal access token).
	PMMethodKey = "key"
	// PMMethodExtraPassword is the "extra-password" connect method: not a
	// standalone connect, an answer to a running browser attempt. The
	// service refusal maps it to "browser", like the Bun service.
	PMMethodExtraPassword = "extra-password"
)

// PasswordManagerErrorCode is one of PASSWORD_MANAGER_ERROR_CODES.
type PasswordManagerErrorCode string

const (
	// PMErrorCodePlan marks a plan that does not allow the manager CLI.
	PMErrorCodePlan PasswordManagerErrorCode = "plan"
	// PMErrorCodeExpired marks an expired access token/agent.
	PMErrorCodeExpired PasswordManagerErrorCode = "expired"
	// PMErrorCodeExtraPassword marks a wrong extra password.
	PMErrorCodeExtraPassword PasswordManagerErrorCode = "extra-password"
)

// User-facing refusal/failure texts: the EN catalog strings of
// packages/i18n/src/messages/en/error/connector.ts (sourceText keys
// error.connector.*). Secrets never appear in these messages.
const (
	// PMMsgUnknownManager is error.connector.passwordManagerUnknown.
	PMMsgUnknownManager = "OpenBot does not know this password manager."
	// PMMsgMethodUnsupported is error.connector.passwordManagerMethod.
	PMMsgMethodUnsupported = "This password manager cannot connect this way."
)

// Sentinel errors for the registry. ErrPMRefused wraps the refusal text
// (the route layer maps it to HTTP 400, like route-password-managers.ts).
var (
	// ErrPMUnknownManager: no driver registered for the manager id.
	ErrPMUnknownManager = errors.New("vault: unknown password manager")
	// ErrPMMethodUnsupported: the driver does not offer the connect method.
	ErrPMMethodUnsupported = errors.New("vault: password manager method unsupported")
	// ErrPMRefused: a refusal() answer; the message carries the wire text.
	ErrPMRefused = errors.New("vault: password manager refused")
	// ErrPMInvalidMethod: the connect method JSON breaks the wire limits.
	ErrPMInvalidMethod = errors.New("vault: invalid password manager connect method")
	// ErrPMUnreadable: the encrypted record file cannot be read/decoded.
	ErrPMUnreadable = errors.New("vault: password manager record is unreadable")
)

// IsPasswordManagerID reports whether id is one of PASSWORD_MANAGER_IDS
// (isPasswordManagerId in ipc-password-managers.ts).
func IsPasswordManagerID(id string) bool {
	switch PasswordManagerID(id) {
	case ManagerOnePassword, ManagerBitwarden, ManagerProtonPass:
		return true
	}
	return false
}

// ConnectMethod is PasswordManagerConnectMethod: {kind:"browser"} |
// {kind:"key", key} | {kind:"extra-password", password}. Key/Password are
// secrets: they are never logged and never echoed into errors.
type ConnectMethod struct {
	Kind     string `json:"kind"`
	Key      string `json:"key,omitempty"`
	Password string `json:"password,omitempty"`
}

// WireKind returns the method kind the refusal check tests: an
// extra-password answer rides a browser attempt, so it counts as
// "browser" (PasswordManagersService.refusal in the Bun service).
func (m ConnectMethod) WireKind() string {
	if m.Kind == PMMethodExtraPassword {
		return PMMethodBrowser
	}
	return m.Kind
}

// DecodeConnectMethod decodes and validates one connect method from its
// wire JSON, mirroring connectMethod in route-password-managers.ts:
// kind is required (≤64); key requires a non-empty string ≤4096;
// extra-password requires a non-empty string ≤1024.
func DecodeConnectMethod(raw json.RawMessage) (ConnectMethod, error) {
	var body struct {
		Kind     *string `json:"kind"`
		Key      *string `json:"key"`
		Password *string `json:"password"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return ConnectMethod{}, fmt.Errorf("%w: %v", ErrPMInvalidMethod, err)
	}
	if body.Kind == nil || *body.Kind == "" || utf16Units(*body.Kind) > PasswordManagersIDLimit {
		return ConnectMethod{}, fmt.Errorf("%w: kind is required", ErrPMInvalidMethod)
	}
	m := ConnectMethod{Kind: *body.Kind}
	switch m.Kind {
	case PMMethodBrowser:
		// No payload.
	case PMMethodKey:
		if body.Key == nil || *body.Key == "" {
			return ConnectMethod{}, fmt.Errorf("%w: key is required", ErrPMInvalidMethod)
		}
		if utf16Units(*body.Key) > PasswordManagersKeyLimit {
			return ConnectMethod{}, fmt.Errorf("%w: key exceeds %d characters", ErrPMInvalidMethod, PasswordManagersKeyLimit)
		}
		m.Key = *body.Key
	case PMMethodExtraPassword:
		if body.Password == nil || *body.Password == "" {
			return ConnectMethod{}, fmt.Errorf("%w: password is required", ErrPMInvalidMethod)
		}
		if utf16Units(*body.Password) > PasswordManagersPasswordLimit {
			return ConnectMethod{}, fmt.Errorf("%w: password exceeds %d characters", ErrPMInvalidMethod, PasswordManagersPasswordLimit)
		}
		m.Password = *body.Password
	default:
		return ConnectMethod{}, fmt.Errorf("%w: %q", ErrPMInvalidMethod, m.Kind)
	}
	return m, nil
}

// PasswordManagerDriver is driver.ts's PasswordManagerDriver: one
// external password manager behind an injectable seam (exec CLI, HTTP,
// or a fake in tests). Status must never expose secrets.
type PasswordManagerDriver interface {
	// ID returns the manager id this driver serves.
	ID() PasswordManagerID
	// Status returns the current wire status.
	Status() PasswordManagerStatus
	// Connect starts (or answers) a connection attempt and returns the
	// status right after, like the Bun drivers (async attempts report
	// "signing-in"; clients poll List).
	Connect(ctx context.Context, method ConnectMethod) (PasswordManagerStatus, error)
	// Cancel aborts a running attempt, if any.
	Cancel(ctx context.Context) (PasswordManagerStatus, error)
	// Disconnect tears the connection down and forgets its record.
	Disconnect(ctx context.Context) (PasswordManagerStatus, error)
	// SignInHosts is the allowlist of https hosts the sign-in page may
	// live on (driver.signInHosts).
	SignInHosts() []string
	// OnChanged subscribes to status changes; the returned func stops it.
	OnChanged(listener func(PasswordManagerStatus)) func()
}

// passwordManagerLoader is the optional load/dispose pair (driver.load /
// driver.dispose in driver.ts).
type passwordManagerLoader interface {
	Load(ctx context.Context) error
	Dispose(ctx context.Context) error
}

// PasswordManagersService is the registry (PasswordManagersService in
// password-managers-service.ts): drivers keyed by id, refusal checks,
// change fan-out. Safe for concurrent use.
type PasswordManagersService struct {
	mu        sync.Mutex
	drivers   map[PasswordManagerID]PasswordManagerDriver
	order     []PasswordManagerID
	listeners []pmListener
	nextID    int
}

// pmListener pairs a subscription id with its callback (funcs are not
// comparable, so they cannot key a map for unsubscribe).
type pmListener struct {
	id int
	fn func(PasswordManagerStatus)
}

// NewPasswordManagersService registers drivers; two drivers with the same
// id are an error (the Bun constructor throws the same way).
func NewPasswordManagersService(drivers []PasswordManagerDriver) (*PasswordManagersService, error) {
	s := &PasswordManagersService{
		drivers: make(map[PasswordManagerID]PasswordManagerDriver, len(drivers)),
	}
	for _, d := range drivers {
		if d == nil {
			return nil, errors.New("vault: nil password manager driver")
		}
		id := d.ID()
		if _, dup := s.drivers[id]; dup {
			return nil, fmt.Errorf("vault: two password manager drivers have the same id %q", id)
		}
		s.drivers[id] = d
		s.order = append(s.order, id)
		d.OnChanged(s.emit)
	}
	return s, nil
}

// Refusal mirrors PasswordManagersService.refusal: an unknown manager (or
// a known id with no registered driver) refuses with PMMsgUnknownManager;
// a method whose wire kind is not in the driver's offered methods
// refuses with PMMsgMethodUnsupported. A nil method skips the method
// check (cancel/disconnect). "" means allowed.
func (s *PasswordManagersService) Refusal(manager string, method *ConnectMethod) string {
	s.mu.Lock()
	driver, ok := s.drivers[PasswordManagerID(manager)]
	s.mu.Unlock()
	if !IsPasswordManagerID(manager) || !ok {
		return PMMsgUnknownManager
	}
	if method == nil {
		return ""
	}
	kind := method.WireKind()
	for _, offered := range driver.Status().Methods {
		if offered == kind {
			return ""
		}
	}
	return PMMsgMethodUnsupported
}

func (s *PasswordManagersService) driverLocked(id PasswordManagerID) (PasswordManagerDriver, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.drivers[id]
	return d, ok
}

// List returns the wire-clamped status of every registered driver, in
// registration order, capped at PasswordManagersLimit (the route slice +
// wireStatus in route-password-managers.ts, applied here so the route
// layer stays thin).
func (s *PasswordManagersService) List() []PasswordManagerStatus {
	s.mu.Lock()
	order := append([]PasswordManagerID(nil), s.order...)
	s.mu.Unlock()
	out := make([]PasswordManagerStatus, 0, len(order))
	for _, id := range order {
		if d, ok := s.driverLocked(id); ok {
			out = append(out, WireStatus(d.Status()))
		}
	}
	if len(out) > PasswordManagersLimit {
		out = out[:PasswordManagersLimit]
	}
	return out
}

// Connect refuses first (ErrPMRefused carrying the wire text), then
// delegates to the driver.
func (s *PasswordManagersService) Connect(ctx context.Context, manager string, method ConnectMethod) (PasswordManagerStatus, error) {
	if refused := s.Refusal(manager, &method); refused != "" {
		return PasswordManagerStatus{}, fmt.Errorf("%w: %s", ErrPMRefused, refused)
	}
	d, _ := s.driverLocked(PasswordManagerID(manager))
	st, err := d.Connect(ctx, method)
	if err != nil {
		return PasswordManagerStatus{}, err
	}
	return WireStatus(st), nil
}

// Cancel aborts the manager's running attempt (refusal-checked).
func (s *PasswordManagersService) Cancel(ctx context.Context, manager string) (PasswordManagerStatus, error) {
	if refused := s.Refusal(manager, nil); refused != "" {
		return PasswordManagerStatus{}, fmt.Errorf("%w: %s", ErrPMRefused, refused)
	}
	d, _ := s.driverLocked(PasswordManagerID(manager))
	st, err := d.Cancel(ctx)
	if err != nil {
		return PasswordManagerStatus{}, err
	}
	return WireStatus(st), nil
}

// Disconnect tears the manager's connection down (refusal-checked).
func (s *PasswordManagersService) Disconnect(ctx context.Context, manager string) (PasswordManagerStatus, error) {
	if refused := s.Refusal(manager, nil); refused != "" {
		return PasswordManagerStatus{}, fmt.Errorf("%w: %s", ErrPMRefused, refused)
	}
	d, _ := s.driverLocked(PasswordManagerID(manager))
	st, err := d.Disconnect(ctx)
	if err != nil {
		return PasswordManagerStatus{}, err
	}
	return WireStatus(st), nil
}

// SignInPage returns the allowed sign-in URL for manager: the driver's
// current status signInUrl (or the supplied status), gated by
// AllowedSignInPage against the driver's hosts. "" when none.
func (s *PasswordManagersService) SignInPage(manager PasswordManagerID, status *PasswordManagerStatus) string {
	d, ok := s.driverLocked(manager)
	if !ok {
		return ""
	}
	st := status
	if st == nil {
		cur := d.Status()
		st = &cur
	}
	if st.SignInURL == nil {
		return ""
	}
	return AllowedSignInPage(*st.SignInURL, d.SignInHosts())
}

// OnChanged subscribes to any driver's status change. The returned func
// unsubscribes.
func (s *PasswordManagersService) OnChanged(listener func(PasswordManagerStatus)) func() {
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	s.listeners = append(s.listeners, pmListener{id: id, fn: listener})
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for i, l := range s.listeners {
			if l.id == id {
				s.listeners = append(s.listeners[:i], s.listeners[i+1:]...)
				break
			}
		}
	}
}

func (s *PasswordManagersService) emit(status PasswordManagerStatus) {
	s.mu.Lock()
	listeners := make([]func(PasswordManagerStatus), 0, len(s.listeners))
	for _, l := range s.listeners {
		listeners = append(listeners, l.fn)
	}
	s.mu.Unlock()
	for _, l := range listeners {
		l(status)
	}
}

// Load calls Load on every driver that implements it, in order.
func (s *PasswordManagersService) Load(ctx context.Context) error {
	for _, id := range s.orderSnapshot() {
		if d, ok := s.driverLocked(id); ok {
			if l, isLoader := d.(passwordManagerLoader); isLoader {
				if err := l.Load(ctx); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Dispose calls Dispose on every driver that implements it, in order.
func (s *PasswordManagersService) Dispose(ctx context.Context) error {
	for _, id := range s.orderSnapshot() {
		if d, ok := s.driverLocked(id); ok {
			if l, isLoader := d.(passwordManagerLoader); isLoader {
				if err := l.Dispose(ctx); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *PasswordManagersService) orderSnapshot() []PasswordManagerID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]PasswordManagerID(nil), s.order...)
}

// WireStatus clamps one status to the wire limits, mirroring wireStatus
// in route-password-managers.ts: signInUrl over the URL limit becomes
// null; vaultNames cap at 500 entries of 1024; error caps at 2000.
// Methods/VaultNames are never nil on the wire.
func WireStatus(st PasswordManagerStatus) PasswordManagerStatus {
	out := st
	if out.SignInURL != nil && utf16Units(*out.SignInURL) > PasswordManagersURLLimit {
		out.SignInURL = nil
	}
	if out.Methods == nil {
		out.Methods = []string{}
	}
	names := out.VaultNames
	if len(names) > PasswordManagersVaultLimit {
		names = names[:PasswordManagersVaultLimit]
	}
	out.VaultNames = make([]string, len(names))
	for i, n := range names {
		out.VaultNames[i] = truncRunes(n, PasswordManagersVaultNameLimit)
	}
	if out.Error != nil {
		e := truncRunes(*out.Error, PMErrorLimit)
		out.Error = &e
	}
	return out
}

// truncRunes caps s at n runes. The TS wire limits count UTF-16 units;
// rune capping is the house style of this package (see vault.go) and is
// stricter for the ASCII-dominated fields clamped here.
func truncRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// AllowedSignInPage mirrors allowedSignInPage in
// password-managers-service.ts: only https URLs with no userinfo and no
// explicit port, on an allowlisted host, are returned (normalized).
func AllowedSignInPage(raw string, hosts []string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return ""
	}
	for _, h := range hosts {
		if u.Hostname() == h {
			return u.String()
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Encrypted record store
// ---------------------------------------------------------------------------

// PMRecordStore is the Go port of EncryptedRecordStore: one sealed JSON
// record in an envelope file {version:1, record:<base64 obk1 of the
// record JSON>}, written atomically (0600) and serialized. The record
// bytes are the caller's marshaled struct; plaintext secrets exist only
// in memory — the file holds only the sealed envelope.
type PMRecordStore struct {
	mu      sync.Mutex
	path    string
	cipher  *store.Cipher
	record  []byte
	loadErr error
}

// pmEnvelope is the on-disk envelope (envelopeSchema in the Bun store).
type pmEnvelope struct {
	Version int    `json:"version"`
	Record  string `json:"record"`
}

// NewPMRecordStore binds a store to path under cipher. Call Load before
// Read.
func NewPMRecordStore(path string, cipher *store.Cipher) *PMRecordStore {
	return &PMRecordStore{path: path, cipher: cipher}
}

// StorePath returns the envelope file path.
func (s *PMRecordStore) StorePath() string { return s.path }

// Load reads and decrypts the envelope. A missing file is an empty store
// (nil record, nil error). A present but unreadable/oversized/wrong-
// version file returns ErrPMUnreadable and leaves the record nil (the
// Bun store returns the error for the caller to log; the driver then
// reports disconnected).
func (s *PMRecordStore) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.record = nil
	s.loadErr = nil
	info, err := os.Stat(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		s.loadErr = fmt.Errorf("%w: %v", ErrPMUnreadable, err)
		return s.loadErr
	}
	if info.Size() > PMMaxEnvelopeBytes {
		s.loadErr = fmt.Errorf("%w: record file too large", ErrPMUnreadable)
		return s.loadErr
	}
	var env pmEnvelope
	if err := store.ReadJSON(s.path, &env); err != nil {
		s.loadErr = fmt.Errorf("%w: %v", ErrPMUnreadable, err)
		return s.loadErr
	}
	if env.Version != PMRecordStoreVersion {
		s.loadErr = fmt.Errorf("%w: unsupported record version %d", ErrPMUnreadable, env.Version)
		return s.loadErr
	}
	plain, err := s.cipher.Open(env.Record)
	if err != nil {
		s.loadErr = fmt.Errorf("%w: %v", ErrPMUnreadable, err)
		return s.loadErr
	}
	s.record = []byte(plain)
	return nil
}

// LoadError returns the last Load failure, or nil.
func (s *PMRecordStore) LoadError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadErr
}

// Read returns a copy of the decrypted record JSON, or nil when the
// store is empty/unreadable.
func (s *PMRecordStore) Read() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.record == nil {
		return nil
	}
	return append([]byte(nil), s.record...)
}

// Write seals recordJSON and persists it, serialized. current is the
// attempt-liveness guard from the Bun store: when it reports false
// before the write, nothing is written; when it turns false mid-write,
// the previous record is restored (or the file removed) and Write
// returns false. Returns true only when recordJSON is the stored record.
func (s *PMRecordStore) Write(recordJSON []byte, current func() bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current != nil && !current() {
		return false, nil
	}
	if err := s.writeFileLocked(recordJSON); err != nil {
		return false, err
	}
	if current != nil && !current() {
		kept := s.record
		if kept == nil {
			_ = os.Remove(s.path)
		} else {
			_ = s.writeFileLocked(kept)
		}
		return false, nil
	}
	s.record = append([]byte(nil), recordJSON...)
	s.loadErr = nil
	return true, nil
}

func (s *PMRecordStore) writeFileLocked(recordJSON []byte) error {
	sealed, err := s.cipher.Seal(string(recordJSON))
	if err != nil {
		return err
	}
	return store.WriteJSONAtomic(s.path, pmEnvelope{Version: PMRecordStoreVersion, Record: sealed}, 0o600)
}

// Clear forgets the record and removes the envelope file (serialized).
func (s *PMRecordStore) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.record = nil
	if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// pmStrPtr is a small local helper for optional wire fields.
func pmStrPtr(s string) *string { return &s }
