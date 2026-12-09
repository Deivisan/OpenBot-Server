package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Bitwarden connector (bitwarden-connector-v1), mirroring the Bun
// host's API-key flow (bitwarden-connector-service.ts +
// route-bitwarden-connector.ts + bitwarden-connector-store.ts in the
// fork, pin 5221b9a):
//
//   - POST connect validates the server address and credentials. An
//     absent/invalid value answers 200 with state "disconnected" and
//     the vernacular hostInput error (the Bun service sets #error and
//     returns status; it does not throw). A valid attempt disconnects
//     any previous connection, answers state "connecting"
//     immediately, and unlocks in the background: bw status →
//     (config server + login --apikey when unauthenticated or on the
//     wrong server) → unlock --passwordenv → sync → list folders,
//     requiring exactly one folder named "Shared with OpenBot". Only
//     then is the record sealed into the store and the state flips
//     to "connected"; a failure records the per-step vernacular
//     error, drops the session and removes the bw data directory.
//   - status() is "connected" when a session folder is open or a
//     record is stored (Bun #ready unlocks lazily for vault reads,
//     which are outside this capability), "connecting" while an
//     attempt runs (which wins over connected, like the Bun wire
//     mapping), else "disconnected".
//   - disconnect cancels any attempt, waits for it to settle, then
//     clears the store and removes the bw data directory.
//
// Secrets (clientId, clientSecret, masterPassword, session key)
// travel only in per-call environment entries, never in argv, and
// never reach a status, an error or a log line: wire errors are the
// fixed vernacular texts below, passed through a redactor as defence
// in depth. The managed CLI installer (download of a pinned bw
// archive, bitwarden-cli-installer.ts) is NOT implemented here; the
// BitwardenCLIInstaller seam is the activation point, and with no
// installer a missing bw answers the honest cliMissing text.
const (
	// CapabilityBitwarden is the bitwarden-connector-v1 capability
	// name (route-table label; see WithBitwarden for announcement).
	CapabilityBitwarden = "bitwarden-connector-v1"

	bitwardenFolderName = "Shared with OpenBot"

	bitwardenURLLimit      = 2048
	bitwardenKeyLimit      = 256
	bitwardenPasswordLimit = 1024
	bitwardenErrorLimit    = 2000
)

// Vernacular status texts, verbatim from the EN connector messages
// (packages/i18n/src/messages/en/error/connector.ts:83-102, fork pin
// 5221b9a). The Bun hostError mapping preserves install/cannot-start/
// outdated/sign-in/unlock/folder-missing texts and folds everything
// else into hostFailed; the finder-miss case here deliberately
// surfaces cliMissing instead of the generic fold, because this host
// has no installer to attempt — see BitwardenCLIInstaller.
const (
	bitwardenTextHostInput      = "Enter an HTTPS server address, the API key client_id and client_secret, and the master password."
	bitwardenTextHostFailed     = "Could not open Bitwarden on this server. Check the server address, the API key and the master password, and make sure that one folder is named Shared with OpenBot. Then connect again."
	bitwardenTextSignInFailed   = "Could not sign in to Bitwarden on this server. Check the server address and the API key, then connect again."
	bitwardenTextUnlockFailed   = "Could not unlock Bitwarden on this server. Check the master password, then connect again."
	bitwardenTextFolderMissing  = "Bitwarden must have exactly one folder named Shared with OpenBot. Create it or remove the extra one, then connect again."
	bitwardenTextCLIMissing     = "OpenBot cannot find the Bitwarden CLI. Install bw, make sure that it works in a new terminal, then connect again."
	bitwardenTextCLIOutdated    = "Bitwarden refused the Bitwarden CLI on this server because it is too old. Update OpenBot on this server, then connect again. If you installed bw on this server yourself, update it too."
	bitwardenTextCLIInstallFail = "Could not install the Bitwarden CLI on this server. Check its network connection, then connect again."
)

// BitwardenStatus is the bitwarden-connector-v1 status shape:
// {state, serverUrl|null, error|null} (bitwarden-connector-v1.ts).
type BitwardenStatus struct {
	State     string  `json:"state"`
	ServerURL *string `json:"serverUrl"`
	Error     *string `json:"error"`
}

// BitwardenConnectInput is the connect request shape.
type BitwardenConnectInput struct {
	ServerURL      string
	ClientID       string
	ClientSecret   string
	MasterPassword string
}

type bitwardenAttempt struct {
	serverURL string
	cancel    context.CancelFunc
	done      chan struct{}
}

// BitwardenService owns the Bitwarden connection state (connecting
// attempt, open session folder, cached record, last error). The
// zero-ready constructor is NewBitwardenService; a nil receiver
// answers the honest disconnected shape instead of panicking.
type BitwardenService struct {
	// Installer, when non-nil, is consulted when the finder misses
	// (the managed-download seam; nil in this lane).
	Installer BitwardenCLIInstaller
	// Now returns the current time for connectedAt; nil uses time.Now.
	Now func() time.Time

	cli     BitwardenCLI
	store   BitwardenStore
	dataDir string

	root       context.Context
	rootStop   context.CancelFunc
	mu         sync.Mutex
	connecting *bitwardenAttempt
	record     *BitwardenConnectorRecord
	folderID   string
	sessionURL string
	lastErr    *string
	secrets    []string
}

// NewBitwardenService builds the service over an injected CLI driver
// (nil selects the real exec driver), an injected store (nil selects
// the in-memory store) and the bw data directory (the Bun host's
// <userData>/provider-state/bitwarden-host; "" disables both the
// BITWARDENCLI_APPDATA_DIR override and the directory cleanup).
// The host calls Load once at startup to restore a stored record.
func NewBitwardenService(cli BitwardenCLI, store BitwardenStore, dataDir string) *BitwardenService {
	if cli == nil {
		cli = ExecBitwardenCLI{}
	}
	if store == nil {
		store = &MemoryBitwardenStore{}
	}
	root, stop := context.WithCancel(context.Background())
	return &BitwardenService{cli: cli, store: store, dataDir: dataDir, root: root, rootStop: stop}
}

// Shutdown cancels any running attempt. The host calls it at teardown.
func (s *BitwardenService) Shutdown() {
	if s == nil {
		return
	}
	s.rootStop()
}

func (s *BitwardenService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// bitwardenServerAddress mirrors serverAddress in
// bitwarden-connector-service.ts: https only, no credentials, no
// query; the origin plus the path with trailing slashes removed.
// The Go URL preserves an explicit :443 port where JS URL.origin
// drops it, so the default port is normalized away here.
func bitwardenServerAddress(value string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(value))
	if err != nil || u == nil || !strings.EqualFold(u.Scheme, "https") {
		return "", false
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Hostname() == "" {
		return "", false
	}
	host := u.Hostname()
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" && port != "443" {
		host += ":" + port
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	return "https://" + host + path, true
}

// bitwardenTruncateUTF16 caps s at max UTF-16 units (the wire limit
// unit, JS .length), never splitting a surrogate pair.
func bitwardenTruncateUTF16(s string, max int) string {
	if utf16Len(s) <= max {
		return s
	}
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > max {
			return s[:i]
		}
		units += w
	}
	return s
}

// bitwardenRedact replaces every occurrence of each non-empty secret
// with "***". The wire errors are fixed texts that never embed a
// secret; this pass guards any future free-form error that reaches
// a status.
func bitwardenRedact(text string, secrets []string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		text = strings.ReplaceAll(text, secret, "***")
	}
	return text
}

func bitwardenSecretsOf(rec *BitwardenConnectorRecord) []string {
	if rec == nil {
		return nil
	}
	return []string{rec.ClientID, rec.ClientSecret, rec.MasterPassword}
}

// Status returns the wire status. Connecting wins over connected,
// mirroring the Bun wireStatus mapping.
func (s *BitwardenService) Status() BitwardenStatus {
	if s == nil {
		return BitwardenStatus{State: "disconnected"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := BitwardenStatus{State: "disconnected"}
	if s.lastErr != nil {
		msg := bitwardenTruncateUTF16(bitwardenRedact(*s.lastErr, s.secrets), bitwardenErrorLimit)
		st.Error = &msg
	}
	switch {
	case s.connecting != nil:
		st.State = "connecting"
		u := bitwardenTruncateUTF16(s.connecting.serverURL, bitwardenURLLimit)
		st.ServerURL = &u
	case s.folderID != "" || s.record != nil:
		st.State = "connected"
		raw := s.sessionURL
		if s.record != nil {
			raw = s.record.ServerURL
		}
		if raw != "" {
			u := bitwardenTruncateUTF16(raw, bitwardenURLLimit)
			st.ServerURL = &u
		}
	}
	return st
}

func (s *BitwardenService) secretsLocked() []string {
	out := make([]string, len(s.secrets))
	copy(out, s.secrets)
	return out
}

// Load restores the stored record, if any. A read failure is
// returned for the host to log (non-fatal, like the Bun load, which
// warns and continues disconnected) and leaves the status
// disconnected with no wire error.
func (s *BitwardenService) Load(ctx context.Context) error {
	if s == nil {
		return nil
	}
	rec, err := s.store.Load(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.record = rec
	s.secrets = bitwardenSecretsOf(rec)
	s.mu.Unlock()
	return nil
}

// Connect starts an API-key connection. Invalid input returns the
// current status with the hostInput error (200, the Bun service
// behaviour) and leaves any existing connection untouched. A valid
// attempt tears down the previous connection, then answers the
// "connecting" status while the unlock runs in the background.
func (s *BitwardenService) Connect(ctx context.Context, input BitwardenConnectInput) (BitwardenStatus, error) {
	if s == nil {
		return BitwardenStatus{}, errUnsupported("bitwarden connector is not configured on this host")
	}
	serverURL, ok := bitwardenServerAddress(input.ServerURL)
	clientID := strings.TrimSpace(input.ClientID)
	clientSecret := strings.TrimSpace(input.ClientSecret)
	if !ok || clientID == "" || clientSecret == "" || input.MasterPassword == "" {
		s.mu.Lock()
		msg := bitwardenTextHostInput
		s.lastErr = &msg
		s.mu.Unlock()
		return s.Status(), nil
	}
	if err := s.teardown(ctx); err != nil {
		return BitwardenStatus{}, errHost("bitwarden connect failed")
	}
	rec := &BitwardenConnectorRecord{
		ServerURL:      serverURL,
		ClientID:       clientID,
		ClientSecret:   clientSecret,
		MasterPassword: input.MasterPassword,
		ConnectedAt:    s.now().UnixMilli(),
	}
	attCtx, cancel := context.WithCancel(s.root)
	att := &bitwardenAttempt{serverURL: serverURL, cancel: cancel, done: make(chan struct{})}
	s.mu.Lock()
	s.connecting = att
	s.lastErr = nil
	s.secrets = bitwardenSecretsOf(rec)
	s.mu.Unlock()
	go s.runAttempt(att, attCtx, rec)
	return s.Status(), nil
}

// Disconnect cancels any running attempt, waits for it to settle,
// clears the stored record and removes the bw data directory.
func (s *BitwardenService) Disconnect(ctx context.Context) (BitwardenStatus, error) {
	if s == nil {
		return BitwardenStatus{}, errUnsupported("bitwarden connector is not configured on this host")
	}
	if err := s.teardown(ctx); err != nil {
		return BitwardenStatus{}, errHost("bitwarden disconnect failed")
	}
	return s.Status(), nil
}

// teardown performs the shared disconnect work (Bun #stop + store
// clear + dataDir removal). In-memory state is cleared under the
// lock; the wait for the cancelled attempt happens unlocked, so a
// finishing attempt can still take the lock for its (discarded)
// final mutation, and its store write is gated on still being the
// current attempt.
func (s *BitwardenService) teardown(ctx context.Context) error {
	s.mu.Lock()
	att := s.connecting
	s.connecting = nil
	s.folderID = ""
	s.sessionURL = ""
	s.record = nil
	s.lastErr = nil
	if att != nil {
		att.cancel()
	}
	s.mu.Unlock()
	if att != nil {
		select {
		case <-att.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := s.store.Clear(ctx); err != nil {
		return err
	}
	if s.dataDir != "" {
		if err := os.RemoveAll(s.dataDir); err != nil {
			return err
		}
	}
	return nil
}

// runAttempt is the background unlock (Bun connectWithApiKey fork).
// Success saves the record; failure records the mapped error, drops
// the session and removes the data directory. A superseded attempt
// mutates nothing.
func (s *BitwardenService) runAttempt(att *bitwardenAttempt, ctx context.Context, rec *BitwardenConnectorRecord) {
	defer close(att.done)
	folderID, failText := s.bitwardenUnlock(ctx, rec)
	if failText != "" {
		s.mu.Lock()
		if s.connecting != att {
			s.mu.Unlock()
			return
		}
		s.connecting = nil
		s.folderID = ""
		s.sessionURL = ""
		msg := bitwardenRedact(failText, s.secretsLocked())
		s.lastErr = &msg
		s.mu.Unlock()
		if s.dataDir != "" {
			_ = os.RemoveAll(s.dataDir)
		}
		return
	}
	s.mu.Lock()
	current := s.connecting == att
	s.mu.Unlock()
	if !current {
		return
	}
	// Uninterruptible like the Bun store write: the attempt gate is
	// re-checked after the save, and a superseded write is undone.
	if err := s.store.Save(context.Background(), rec); err != nil {
		s.mu.Lock()
		if s.connecting == att {
			s.connecting = nil
			msg := bitwardenTextHostFailed
			s.lastErr = &msg
		}
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	if s.connecting != att {
		s.mu.Unlock()
		_ = s.store.Clear(context.Background())
		return
	}
	cp := *rec
	s.record = &cp
	s.folderID = folderID
	s.sessionURL = rec.ServerURL
	s.connecting = nil
	s.lastErr = nil
	s.secrets = bitwardenSecretsOf(rec)
	s.mu.Unlock()
}

// bitwardenUnlock runs the CLI sequence and returns the
// "Shared with OpenBot" folder id, or the vernacular failure text
// for the step that failed ("" on success) — the Bun #unlock +
// #openFolder + hostError mapping.
func (s *BitwardenService) bitwardenUnlock(ctx context.Context, rec *BitwardenConnectorRecord) (string, string) {
	exe, failText := s.bitwardenFind(ctx)
	if failText != "" {
		return "", failText
	}
	baseEnv := map[string]string{}
	if s.dataDir != "" {
		baseEnv["BITWARDENCLI_APPDATA_DIR"] = s.dataDir
	}
	run := func(args []string, extra map[string]string) (string, error) {
		env := make(map[string]string, len(baseEnv)+len(extra))
		for k, v := range baseEnv {
			env[k] = v
		}
		for k, v := range extra {
			env[k] = v
		}
		return s.cli.Run(ctx, exe, args, env)
	}
	out, err := run([]string{"status"}, nil)
	if err != nil {
		return "", bitwardenMapFailure(err, bitwardenTextHostFailed)
	}
	var cliStatus struct {
		Status    string  `json:"status"`
		ServerURL *string `json:"serverUrl"`
	}
	if err := json.Unmarshal([]byte(out), &cliStatus); err != nil {
		return "", bitwardenTextHostFailed
	}
	if cliStatus.Status == "unauthenticated" || cliStatus.ServerURL == nil || *cliStatus.ServerURL != rec.ServerURL {
		if cliStatus.Status != "unauthenticated" {
			if _, err := run([]string{"logout"}, nil); err != nil {
				return "", bitwardenMapFailure(err, bitwardenTextHostFailed)
			}
		}
		if _, err := run([]string{"config", "server", rec.ServerURL}, nil); err != nil {
			return "", bitwardenMapFailure(err, bitwardenTextHostFailed)
		}
		if _, err := run([]string{"login", "--apikey"}, map[string]string{
			"BW_CLIENTID": rec.ClientID, "BW_CLIENTSECRET": rec.ClientSecret,
		}); err != nil {
			return "", bitwardenMapFailure(err, bitwardenTextSignInFailed)
		}
	}
	key, err := run([]string{"unlock", "--passwordenv", "BW_PASSWORD", "--raw"}, map[string]string{
		"BW_PASSWORD": rec.MasterPassword,
	})
	if errors.Is(err, ErrBitwardenKeyIdBackfill) {
		// The Bun service logs and unlocks once more.
		key, err = run([]string{"unlock", "--passwordenv", "BW_PASSWORD", "--raw"}, map[string]string{
			"BW_PASSWORD": rec.MasterPassword,
		})
	}
	if err != nil {
		return "", bitwardenMapFailure(err, bitwardenTextUnlockFailed)
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return "", bitwardenTextUnlockFailed
	}
	sessionEnv := make(map[string]string, len(baseEnv)+1)
	for k, v := range baseEnv {
		sessionEnv[k] = v
	}
	sessionEnv["BW_SESSION"] = key
	if _, err := run([]string{"sync"}, sessionEnv); err != nil {
		return "", bitwardenMapFailure(err, bitwardenTextHostFailed)
	}
	out, err = run([]string{"list", "folders"}, sessionEnv)
	if err != nil {
		return "", bitwardenMapFailure(err, bitwardenTextHostFailed)
	}
	var folders []struct {
		ID   *string `json:"id"`
		Name string  `json:"name"`
	}
	if err := json.Unmarshal([]byte(out), &folders); err != nil {
		return "", bitwardenTextHostFailed
	}
	var found string
	count := 0
	for _, f := range folders {
		if f.Name != bitwardenFolderName {
			continue
		}
		count++
		if f.ID != nil {
			found = *f.ID
		}
	}
	if count != 1 || found == "" {
		return "", bitwardenTextFolderMissing
	}
	return found, ""
}

func (s *BitwardenService) bitwardenFind(ctx context.Context) (string, string) {
	exe, err := s.cli.Find(ctx, false)
	if err == nil {
		return exe, ""
	}
	if s.Installer != nil {
		exe, ierr := s.Installer.Install(ctx)
		if ierr == nil {
			return exe, ""
		}
		return "", bitwardenTextCLIInstallFail
	}
	if errors.Is(err, ErrBitwardenCLIMissing) {
		return "", bitwardenTextCLIMissing
	}
	return "", bitwardenTextHostFailed
}

// bitwardenMapFailure folds a CLI error into the Bun hostError
// mapping: outdated is preserved at every step of the host flow,
// everything else takes the step's default text.
func bitwardenMapFailure(err error, stepText string) string {
	if errors.Is(err, ErrBitwardenCLIOutdated) {
		return bitwardenTextCLIOutdated
	}
	return stepText
}

// --- Routes ---------------------------------------------------------------

// BitwardenRoutes is the bitwarden-connector-v1 route table (3 POST
// routes, Admin, mirroring the Bun route's requireAdmin gate). A nil
// service yields no routes.
func BitwardenRoutes(svc *BitwardenService) []teamapi.Route {
	if svc == nil {
		return nil
	}
	return []teamapi.Route{
		{Method: "POST", Pattern: "/v1/admin/connectors/bitwarden/status", Capability: CapabilityBitwarden, Handler: bitwardenStatusHandler(svc), Admin: true},
		{Method: "POST", Pattern: "/v1/admin/connectors/bitwarden/connect", Capability: CapabilityBitwarden, Handler: bitwardenConnectHandler(svc), Admin: true},
		{Method: "POST", Pattern: "/v1/admin/connectors/bitwarden/disconnect", Capability: CapabilityBitwarden, Handler: bitwardenDisconnectHandler(svc), Admin: true},
	}
}

// WithBitwarden attaches the Bitwarden routes to r and returns the
// capability name it served. It is a package-level helper (a method
// on *teamapi.Router cannot be declared outside the teamapi
// package): it attaches routes only and announces NOTHING. The
// announcement is coordinator wiring — a manifest def for
// bitwarden-connector-v1 in teamapi, flipped to announced only when
// the daemon wires a real exec driver (see the lane report).
func WithBitwarden(r *teamapi.Router, svc *BitwardenService) []string {
	if r == nil || svc == nil {
		return nil
	}
	r.AddRoutes(BitwardenRoutes(svc))
	return []string{CapabilityBitwarden}
}

func bitwardenStatusHandler(svc *BitwardenService) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		return ok(svc.Status())
	}
}

func bitwardenConnectHandler(svc *BitwardenService) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		serverURL, err := stringField(raw, "serverUrl", bitwardenURLLimit)
		if err != nil {
			return teamapi.Result{}, err
		}
		clientID, err := stringField(raw, "clientId", bitwardenKeyLimit)
		if err != nil {
			return teamapi.Result{}, err
		}
		clientSecret, err := stringField(raw, "clientSecret", bitwardenKeyLimit)
		if err != nil {
			return teamapi.Result{}, err
		}
		masterPassword, err := stringField(raw, "masterPassword", bitwardenPasswordLimit)
		if err != nil {
			return teamapi.Result{}, err
		}
		status, err := svc.Connect(ctx, BitwardenConnectInput{
			ServerURL: serverURL, ClientID: clientID,
			ClientSecret: clientSecret, MasterPassword: masterPassword,
		})
		if err != nil {
			return teamapi.Result{}, err
		}
		return ok(status)
	}
}

func bitwardenDisconnectHandler(svc *BitwardenService) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		status, err := svc.Disconnect(ctx)
		if err != nil {
			return teamapi.Result{}, err
		}
		return ok(status)
	}
}
