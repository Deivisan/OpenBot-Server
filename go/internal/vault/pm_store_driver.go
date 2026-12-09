package vault

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Proton Pass driver: the Go port of ProtonPassDriver
// (src/main/password-managers/proton-pass-driver.ts, pin 5221b9a) over
// an injectable CLI runner. The runner seam mirrors Bun's
// ProtonPassCliRunner: executable + argv (never a shell), env map,
// timeout, streaming onOutput. Secrets (access token, session
// encryption key, extra password) travel only via env/pipe/file —
// never argv, never an error string, never a log (this package has no
// logger; failures surface as the fixed EN messages below).
//
// Deferred vs. Bun (documented, not faked): the agent fill path
// (#logins index, #agentCall, loginsFor/secretFor behind
// password-vault-router) is not part of the password-managers-v1
// routes; status therefore reports loginCount null (Bun fills it from
// the fill-path index) and Load performs no background refresh. The
// signInHosts/vault exposure for the fill router lands with that lane.

// EN catalog texts (error.connector.protonPass*), verbatim.
const (
	PMMsgProtonFailed          = "Could not connect Proton Pass. Connect again."
	PMMsgProtonCLIInstall      = "Could not install the Proton Pass CLI. Check the network connection, then connect again."
	PMMsgProtonPlanMissing     = "Your Proton plan does not include the Proton Pass CLI. It needs a Proton plan that includes Pass Plus. Change the plan, then connect again."
	PMMsgProtonExpired         = "The Proton Pass access ended. Connect again."
	PMMsgProtonKeyInvalid      = "Enter a Proton Pass access key that starts with pst_."
	PMMsgProtonExtraWrong      = "The extra password is not correct. Enter it again."
	PMMsgProtonExtraNotAsked   = "Proton Pass did not ask for an extra password."
	PMMsgProtonFileUnreadable  = "The Proton Pass connection file is unreadable."
	PMMsgProtonSignInTimeout   = "The Proton sign-in took too long. Connect again."
	PMMsgProtonSetupFailed     = "Could not make the vault Shared with OpenBot or its access key in Proton Pass. Connect again."
	pmProtonSharedVault        = "Shared with OpenBot"
	pmProtonTokenVariable      = "PROTON_PASS_PERSONAL_ACCESS_TOKEN"
	pmProtonReadReason         = "OpenBot fills this login in its browser."
	pmProtonAgentExpiration    = "1y"
	pmProtonAgentLifetime      = 365 * 24 * time.Hour
	pmProtonCommandTimeout     = 60 * time.Second
	pmProtonSignOutTimeout     = 10 * time.Second
	pmProtonSignInTimeoutLimit = 11 * time.Minute
	pmProtonMaxOutputBytes     = 8 * 1024 * 1024
	pmProtonPipePollInterval   = 500 * time.Millisecond
)

var pmProtonSignInHosts = []string{"account.proton.me"}

var (
	pmProtonAccessKeyPattern = regexp.MustCompile(`^pst_[^\s:]+::\S+$`)
	pmProtonExpiredPattern   = regexp.MustCompile(`(?i)invalid or expired personal access token|invalid, expired or has been deleted`)
	pmProtonExtraPattern     = regexp.MustCompile(`(?i)incorrect extra password`)
	pmProtonURLPattern       = regexp.MustCompile(`https://[^\s"'<>]+`)
	pmProtonTokenInText      = regexp.MustCompile(`pst_[^\s:"]+::[^\s"]+`)
)

// ProtonPassRecord is protonPassRecordSchema: the sealed connection
// record. Token/EncryptionKey are secrets and exist in plaintext only
// in memory and inside the CLI session env.
type ProtonPassRecord struct {
	Token         string   `json:"token"`
	EncryptionKey string   `json:"encryptionKey"`
	AgentName     *string  `json:"agentName"`
	VaultNames    []string `json:"vaultNames"`
	Method        string   `json:"method"` // "browser" | "key"
	ExpiresAt     *int64   `json:"expiresAt"`
	ConnectedAt   int64    `json:"connectedAt"`
}

// ProtonPassCLIResult mirrors ProtonPassCliResult; Code is -1 when the
// process produced no exit code (killed/timeout), like Bun's null.
type ProtonPassCLIResult struct {
	Code   int
	Stdout string
	Stderr string
}

// ProtonPassRunOptions mirrors the runner options in proton-pass-driver.ts.
type ProtonPassRunOptions struct {
	Env      map[string]string
	Timeout  time.Duration
	OnOutput func(text string)
}

// ProtonPassCLIRunner runs the CLI with argv separated (no shell).
// Returning an error means the process could not run at all; a nonzero
// exit is a result, not an error.
type ProtonPassCLIRunner func(ctx context.Context, executable string, args []string, opts ProtonPassRunOptions) (ProtonPassCLIResult, error)

// ProtonPassDriverOptions wires the driver. Store/DataDirectory are
// required (injectable dir, defaulting seams for tests). Executable
// wins; else InstallCLI (the managed installer) is consulted; else
// "pass-cli" is looked up on PATH.
type ProtonPassDriverOptions struct {
	Store         *PMRecordStore
	DataDirectory string
	HostName      string
	Executable    string
	InstallCLI    func(ctx context.Context) (string, error)
	RunCLI        ProtonPassCLIRunner
	Now           func() time.Time
	// OpenExtraPasswordPipe opens the extra-password answer pipe;
	// nil uses the FIFO implementation (mkfifo + nonblocking poll).
	OpenExtraPasswordPipe func(directory string, onRead func(answer func(password string) error)) (path string, closeFn func(), err error)
}

// pmFailure is the driver's typed failure (ProtonPassFailure): a fixed
// user message plus an optional wire error code. CLI output text is
// mapped to one of these, never copied into the message.
type pmFailure struct {
	msg  string
	code *string
}

func (f *pmFailure) Error() string { return f.msg }

func pmFail(msg string, code *string) *pmFailure { return &pmFailure{msg: msg, code: code} }

func pmFailureOf(err error) *pmFailure {
	var f *pmFailure
	if errors.As(err, &f) {
		return f
	}
	return pmFail(PMMsgProtonFailed, nil)
}

// pmCLIFailure maps a finished CLI result onto a typed failure
// (cliFailure in the Bun driver).
func pmCLIFailure(res ProtonPassCLIResult) *pmFailure {
	text := res.Stdout + "\n" + res.Stderr
	switch {
	case strings.Contains(text, "not yet allowed to use our CLI"):
		c := string(PMErrorCodePlan)
		return pmFail(PMMsgProtonPlanMissing, &c)
	case pmProtonExpiredPattern.MatchString(text):
		c := string(PMErrorCodeExpired)
		return pmFail(PMMsgProtonExpired, &c)
	case pmProtonExtraPattern.MatchString(text):
		c := string(PMErrorCodeExtraPassword)
		return pmFail(PMMsgProtonExtraWrong, &c)
	default:
		return pmFail(PMMsgProtonFailed, nil)
	}
}

// pmAttempt is one running connect attempt (#attempt in Bun).
type pmAttempt struct {
	ctx       context.Context
	cancel    context.CancelFunc
	step      PasswordManagerStep
	signInURL *string
	answer    func(password string) error
	reads     int
}

// pmAccess is the #store access bundle.
type pmAccess struct {
	token     string
	agentName *string
	method    string
	expiresAt *int64
}

// ProtonPassDriver is the exec-based Proton Pass driver.
type ProtonPassDriver struct {
	opts       ProtonPassDriverOptions
	mu         sync.Mutex
	listeners  []pmListener
	nextID     int
	attempt    *pmAttempt
	record     *ProtonPassRecord
	executable string
	errMsg     *string
	errCode    *string
	wg         sync.WaitGroup
}

// NewProtonPassDriver builds the driver; Store and DataDirectory are
// required.
func NewProtonPassDriver(opts ProtonPassDriverOptions) (*ProtonPassDriver, error) {
	if opts.Store == nil {
		return nil, errors.New("vault: proton pass driver requires a record store")
	}
	if opts.DataDirectory == "" {
		return nil, errors.New("vault: proton pass driver requires a data directory")
	}
	if opts.HostName == "" {
		if h, err := os.Hostname(); err == nil {
			opts.HostName = h
		}
	}
	if opts.RunCLI == nil {
		opts.RunCLI = pmRunProtonPassCLI
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &ProtonPassDriver{opts: opts}, nil
}

// ID returns the protonpass manager id.
func (d *ProtonPassDriver) ID() PasswordManagerID { return ManagerProtonPass }

// SignInHosts returns the Proton sign-in host allowlist.
func (d *ProtonPassDriver) SignInHosts() []string {
	return append([]string(nil), pmProtonSignInHosts...)
}

// OnChanged subscribes to status changes.
func (d *ProtonPassDriver) OnChanged(listener func(PasswordManagerStatus)) func() {
	d.mu.Lock()
	d.nextID++
	id := d.nextID
	d.listeners = append(d.listeners, pmListener{id: id, fn: listener})
	d.mu.Unlock()
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		for i, l := range d.listeners {
			if l.id == id {
				d.listeners = append(d.listeners[:i], d.listeners[i+1:]...)
				break
			}
		}
	}
}

func (d *ProtonPassDriver) notify() {
	st := d.Status()
	d.mu.Lock()
	listeners := make([]func(PasswordManagerStatus), 0, len(d.listeners))
	for _, l := range d.listeners {
		listeners = append(listeners, l.fn)
	}
	d.mu.Unlock()
	for _, l := range listeners {
		l(st)
	}
}

// Load reads the sealed record; an unreadable file is returned as an
// error for the caller to log (Bun logs and continues disconnected),
// an expired record becomes the failed/expired status. No CLI runs at
// load (the Bun background index refresh belongs to the fill lane).
func (d *ProtonPassDriver) Load(ctx context.Context) error {
	if err := d.opts.Store.Load(); err != nil {
		d.mu.Lock()
		d.record = nil
		d.mu.Unlock()
		return err
	}
	raw := d.opts.Store.Read()
	if raw == nil {
		d.mu.Lock()
		d.record = nil
		d.mu.Unlock()
		return nil
	}
	var rec ProtonPassRecord
	if err := json.Unmarshal(raw, &rec); err != nil || (rec.Method != "browser" && rec.Method != "key") {
		d.mu.Lock()
		d.record = nil
		d.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrPMUnreadable, PMMsgProtonFileUnreadable)
	}
	d.mu.Lock()
	d.record = &rec
	expired := rec.ExpiresAt != nil && *rec.ExpiresAt <= d.nowMs()
	d.mu.Unlock()
	if expired {
		c := string(PMErrorCodeExpired)
		d.setError(pmFail(PMMsgProtonExpired, &c))
	}
	return nil
}

// Dispose aborts any attempt and waits for its goroutine.
func (d *ProtonPassDriver) Dispose(ctx context.Context) error {
	d.stop()
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Status mirrors ProtonPassDriver.status: signing-in (with step and,
// on the browser step, the sign-in URL) while an attempt runs;
// connected from a live record; failed with the stored failure;
// otherwise disconnected offering browser+key. loginCount stays null
// (fill-path index deferred, see file header).
func (d *ProtonPassDriver) Status() PasswordManagerStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.statusLocked()
}

func (d *ProtonPassDriver) statusLocked() PasswordManagerStatus {
	failMsg, failCode := d.errMsg, d.errCode
	switch {
	case d.attempt != nil:
		st := pmDisconnectedBase()
		st.Error, st.ErrorCode = failMsg, failCode
		st.State = ManagerSigningIn
		step := string(d.attempt.step)
		st.Step = &step
		if d.attempt.step == PMStepBrowser && d.attempt.signInURL != nil {
			u := *d.attempt.signInURL
			st.SignInURL = &u
		}
		return st
	case d.record != nil && d.connectedLocked():
		st := pmDisconnectedBase()
		st.State = ManagerConnected
		st.VaultNames = pmSharedVaultFirst(d.record.VaultNames)
		st.ExpiresAt = d.record.ExpiresAt
		return st
	case failMsg != nil:
		st := pmDisconnectedBase()
		st.Error, st.ErrorCode = failMsg, failCode
		st.State = ManagerFailed
		return st
	default:
		return pmDisconnectedBase()
	}
}

func pmDisconnectedBase() PasswordManagerStatus {
	st := DisconnectedManager(ManagerProtonPass)
	st.Methods = []string{PMMethodBrowser, PMMethodKey}
	return st
}

func (d *ProtonPassDriver) connectedLocked() bool {
	if d.attempt != nil || d.record == nil {
		return false
	}
	if d.errCode != nil && (*d.errCode == string(PMErrorCodeExpired) || *d.errCode == string(PMErrorCodePlan)) {
		return false
	}
	return true
}

// Connected reports whether a live record exists (driver.connected).
func (d *ProtonPassDriver) Connected() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.connectedLocked()
}

// Connect mirrors ProtonPassDriver.connect: key and browser start an
// async attempt and return the fresh status; extra-password answers
// the running attempt's pipe (error when none was asked).
func (d *ProtonPassDriver) Connect(ctx context.Context, method ConnectMethod) (PasswordManagerStatus, error) {
	switch method.Kind {
	case PMMethodExtraPassword:
		d.mu.Lock()
		att := d.attempt
		if att == nil || att.answer == nil {
			d.mu.Unlock()
			return PasswordManagerStatus{}, pmFail(PMMsgProtonExtraNotAsked, nil)
		}
		answer := att.answer
		att.answer = nil
		att.step = PMStepSetup
		d.mu.Unlock()
		d.notify()
		if err := answer(method.Password); err != nil {
			return PasswordManagerStatus{}, err
		}
		return d.Status(), nil
	case PMMethodKey:
		key := pmProtonPassAccessKey(method.Key)
		if key == "" {
			d.stop()
			d.setError(pmFail(PMMsgProtonKeyInvalid, nil))
			return d.Status(), nil
		}
		d.start(PMStepSetup, func(attCtx context.Context, att *pmAttempt) error {
			return d.storeRecord(att, pmAccess{token: key, method: PMMethodKey})
		})
		return d.Status(), nil
	case PMMethodBrowser:
		d.start(PMStepBrowser, d.signIn)
		return d.Status(), nil
	default:
		return PasswordManagerStatus{}, fmt.Errorf("%w: %q", ErrPMInvalidMethod, method.Kind)
	}
}

// Cancel aborts the running attempt, clearing any failure (Bun cancel).
func (d *ProtonPassDriver) Cancel(ctx context.Context) (PasswordManagerStatus, error) {
	d.mu.Lock()
	att := d.attempt
	if att != nil {
		att.cancel()
		d.attempt = nil
		d.errMsg, d.errCode = nil, nil
	}
	d.mu.Unlock()
	if att != nil {
		d.notify()
	}
	return d.Status(), nil
}

// Disconnect stops the attempt, clears the sealed record, waits for
// running CLI work, and removes the data directory (Bun disconnect).
func (d *ProtonPassDriver) Disconnect(ctx context.Context) (PasswordManagerStatus, error) {
	d.stop()
	if err := d.opts.Store.Clear(); err != nil {
		return PasswordManagerStatus{}, err
	}
	d.wg.Wait()
	if err := os.RemoveAll(d.opts.DataDirectory); err != nil {
		return PasswordManagerStatus{}, err
	}
	d.mu.Lock()
	d.record = nil
	d.errMsg, d.errCode = nil, nil
	d.mu.Unlock()
	d.notify()
	return d.Status(), nil
}

func (d *ProtonPassDriver) nowMs() int64 { return d.opts.Now().UnixMilli() }

// start replaces any attempt and forks the work (#start in Bun).
func (d *ProtonPassDriver) start(step PasswordManagerStep, work func(ctx context.Context, att *pmAttempt) error) {
	d.stop()
	ctx, cancel := context.WithCancel(context.Background())
	att := &pmAttempt{ctx: ctx, cancel: cancel, step: step}
	d.mu.Lock()
	d.attempt = att
	d.errMsg, d.errCode = nil, nil
	d.mu.Unlock()
	d.notify()
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer cancel()
		err := work(att.ctx, att)
		d.mu.Lock()
		cur := d.attempt == att
		if cur {
			d.attempt = nil
			if err != nil {
				f := pmFailureOf(err)
				d.errMsg, d.errCode = &f.msg, f.code
			}
		}
		d.mu.Unlock()
		if cur {
			d.notify()
		}
	}()
}

func (d *ProtonPassDriver) stop() {
	d.mu.Lock()
	if d.attempt != nil {
		d.attempt.cancel()
		d.attempt = nil
	}
	d.mu.Unlock()
}

func (d *ProtonPassDriver) setError(f *pmFailure) {
	d.mu.Lock()
	d.errMsg, d.errCode = &f.msg, f.code
	d.mu.Unlock()
	d.notify()
}

func (d *ProtonPassDriver) isCurrent(att *pmAttempt) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.attempt == att
}

func (d *ProtonPassDriver) setStep(att *pmAttempt, step PasswordManagerStep) {
	d.mu.Lock()
	changed := d.attempt == att && att.step != step
	if d.attempt == att {
		att.step = step
	}
	d.mu.Unlock()
	if changed {
		d.notify()
	}
}

// cli resolves the executable (#cli): explicit path, then the managed
// installer, then PATH. Failures are the install-failed message.
func (d *ProtonPassDriver) cli(ctx context.Context) (string, error) {
	d.mu.Lock()
	if d.executable != "" {
		exe := d.executable
		d.mu.Unlock()
		return exe, nil
	}
	d.mu.Unlock()
	var exe string
	switch {
	case d.opts.Executable != "":
		exe = d.opts.Executable
	case d.opts.InstallCLI != nil:
		p, err := d.opts.InstallCLI(ctx)
		if err != nil || p == "" {
			return "", pmFail(PMMsgProtonCLIInstall, nil)
		}
		exe = p
	default:
		p, err := exec.LookPath("pass-cli")
		if err != nil {
			return "", pmFail(PMMsgProtonCLIInstall, nil)
		}
		exe = p
	}
	d.mu.Lock()
	d.executable = exe
	d.mu.Unlock()
	return exe, nil
}

func (d *ProtonPassDriver) call(ctx context.Context, exe string, args []string, env map[string]string, timeout time.Duration, onOutput func(string)) (ProtonPassCLIResult, error) {
	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return d.opts.RunCLI(runCtx, exe, args, ProtonPassRunOptions{Env: env, Timeout: timeout, OnOutput: onOutput})
}

func (d *ProtonPassDriver) sessionDirectory() string {
	return filepath.Join(d.opts.DataDirectory, "session")
}

func (d *ProtonPassDriver) sessionEnv(record *ProtonPassRecord, withToken bool) map[string]string {
	env := map[string]string{
		"PROTON_PASS_SESSION_DIR":    d.sessionDirectory(),
		"PROTON_PASS_KEY_PROVIDER":   "env",
		"PROTON_PASS_ENCRYPTION_KEY": record.EncryptionKey,
		"PROTON_PASS_AGENT_REASON":   pmProtonReadReason,
	}
	if withToken {
		env[pmProtonTokenVariable] = record.Token
	}
	return env
}

// storeRecord is #store: session login, vault list, sealed write gated
// on the attempt still being current.
func (d *ProtonPassDriver) storeRecord(att *pmAttempt, access pmAccess) error {
	d.setStep(att, PMStepSetup)
	encKey, err := pmRandomHex(32)
	if err != nil {
		return err
	}
	record := &ProtonPassRecord{
		Token:         access.token,
		EncryptionKey: encKey,
		AgentName:     access.agentName,
		VaultNames:    []string{},
		Method:        access.method,
		ExpiresAt:     access.expiresAt,
		ConnectedAt:   d.nowMs(),
	}
	exe, err := d.cli(att.ctx)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(d.sessionDirectory()); err != nil {
		return err
	}
	login, err := d.call(att.ctx, exe, []string{"login"}, d.sessionEnv(record, true), pmProtonCommandTimeout, nil)
	if err != nil {
		return err
	}
	if login.Code != 0 {
		return pmCLIFailure(login)
	}
	vaults, err := d.call(att.ctx, exe, []string{"vault", "list", "--output", "json"}, d.sessionEnv(record, false), pmProtonCommandTimeout, nil)
	if err != nil {
		return err
	}
	if vaults.Code != 0 {
		return pmCLIFailure(vaults)
	}
	names, err := pmProtonVaultNames(vaults.Stdout)
	if err != nil {
		return pmFail(PMMsgProtonFailed, nil)
	}
	stored := *record
	if len(names) > PasswordManagersVaultLimit {
		names = names[:PasswordManagersVaultLimit]
	}
	stored.VaultNames = names
	data, err := json.Marshal(&stored)
	if err != nil {
		return err
	}
	kept, err := d.opts.Store.Write(data, func() bool {
		return d.isCurrent(att) && att.ctx.Err() == nil
	})
	if err != nil {
		return err
	}
	if !kept {
		return pmFail(PMMsgProtonFailed, nil)
	}
	d.mu.Lock()
	if d.attempt == att {
		d.attempt = nil
	}
	d.record = &stored
	d.errMsg, d.errCode = nil, nil
	d.mu.Unlock()
	d.notify()
	return nil
}

// signIn is #signIn: browser login (capturing the allowlisted sign-in
// URL from streamed output), shared-vault ensure, agent create, then
// #store. A deferred logout mirrors Bun's ensuring block.
func (d *ProtonPassDriver) signIn(_ context.Context, att *pmAttempt) error {
	exe, err := d.cli(att.ctx)
	if err != nil {
		return err
	}
	dirSuffix, err := pmRandomHex(6)
	if err != nil {
		return err
	}
	directory := filepath.Join(d.opts.DataDirectory, "sign-in-"+dirSuffix)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(directory) }()

	openPipe := d.opts.OpenExtraPasswordPipe
	if openPipe == nil {
		openPipe = pmOpenExtraPasswordPipe
	}
	pipePath, pipeClose, err := openPipe(directory, func(answer func(password string) error) {
		d.mu.Lock()
		if d.attempt != att {
			d.mu.Unlock()
			return
		}
		att.reads++
		att.answer = answer
		att.step = PMStepExtraPassword
		if att.reads > 1 {
			m := PMMsgProtonExtraWrong
			c := string(PMErrorCodeExtraPassword)
			d.errMsg, d.errCode = &m, &c
		}
		d.mu.Unlock()
		d.notify()
	})
	if err != nil {
		return err
	}
	defer pipeClose()

	encKey, err := pmRandomHex(32)
	if err != nil {
		return err
	}
	env := map[string]string{
		"PROTON_PASS_SESSION_DIR":         filepath.Join(directory, "session"),
		"PROTON_PASS_KEY_PROVIDER":        "env",
		"PROTON_PASS_ENCRYPTION_KEY":      encKey,
		"PROTON_PASS_EXTRA_PASSWORD_FILE": pipePath,
	}
	defer func() {
		// Bun's ensuring logout, on a fresh bounded context.
		signOut := func(args []string) ProtonPassCLIResult {
			ctx, cancel := context.WithTimeout(context.Background(), pmProtonSignOutTimeout)
			defer cancel()
			res, _ := d.opts.RunCLI(ctx, exe, args, ProtonPassRunOptions{Env: env})
			return res
		}
		if res := signOut([]string{"logout"}); res.Code != 0 {
			_ = signOut([]string{"logout", "--force"})
		}
	}()

	call := func(args []string, timeout time.Duration, onOutput func(string)) (ProtonPassCLIResult, error) {
		return d.call(att.ctx, exe, args, env, timeout, onOutput)
	}

	var outMu sync.Mutex
	var outBuf strings.Builder
	onOutput := func(text string) {
		outMu.Lock()
		outBuf.WriteString(text)
		acc := outBuf.String()
		outMu.Unlock()
		d.mu.Lock()
		changed := false
		if d.attempt == att && att.signInURL == nil {
			for _, candidate := range pmProtonURLPattern.FindAllString(acc, -1) {
				if page := AllowedSignInPage(candidate, pmProtonSignInHosts); page != "" {
					att.signInURL = &page
					changed = true
					break
				}
			}
		}
		d.mu.Unlock()
		if changed {
			d.notify()
		}
	}

	login, err := call([]string{"login"}, pmProtonSignInTimeoutLimit, onOutput)
	if err != nil {
		return err
	}
	if login.Code == -1 && att.ctx.Err() == nil {
		return pmFail(PMMsgProtonSignInTimeout, nil)
	}
	if login.Code != 0 {
		return pmCLIFailure(login)
	}
	d.mu.Lock()
	if d.attempt == att {
		att.answer = nil
		att.step = PMStepSetup
		d.errMsg, d.errCode = nil, nil
	}
	d.mu.Unlock()
	d.notify()

	vaults, err := call([]string{"vault", "list", "--output", "json"}, pmProtonCommandTimeout, nil)
	if err != nil {
		return err
	}
	if vaults.Code != 0 {
		return pmCLIFailure(vaults)
	}
	names, err := pmProtonVaultNames(vaults.Stdout)
	if err != nil {
		return pmFail(PMMsgProtonSetupFailed, nil)
	}
	if !pmContainsString(names, pmProtonSharedVault) {
		created, err := call([]string{"vault", "create", "--name", pmProtonSharedVault}, pmProtonCommandTimeout, nil)
		if err != nil {
			return err
		}
		if created.Code != 0 {
			return pmFail(PMMsgProtonSetupFailed, nil)
		}
	}
	suffix, err := pmRandomHex(3)
	if err != nil {
		return err
	}
	hostPart := truncRunes("OpenBot "+d.opts.HostName, 57)
	agentName := hostPart + " " + suffix
	agent, err := call([]string{"agent", "create", agentName, "--expiration", pmProtonAgentExpiration, "--vault", pmProtonSharedVault}, pmProtonCommandTimeout, nil)
	if err != nil {
		return err
	}
	token := ""
	if agent.Code == 0 {
		token = pmCreatedAccessKey(agent.Stdout)
	}
	if token == "" {
		return pmFail(PMMsgProtonSetupFailed, nil)
	}
	expiresAt := d.opts.Now().Add(pmProtonAgentLifetime).UnixMilli()
	return d.storeRecord(att, pmAccess{token: token, agentName: &agentName, method: PMMethodBrowser, expiresAt: &expiresAt})
}

// pmProtonPassAccessKey validates/normalizes a personal access token
// (protonPassAccessKey in Bun): trims, strips an optional
// "PROTON_PASS_PERSONAL_ACCESS_TOKEN=" prefix, requires pst_...::...
func pmProtonPassAccessKey(value string) string {
	key := strings.TrimSpace(value)
	if strings.HasPrefix(key, pmProtonTokenVariable+"=") {
		key = strings.TrimSpace(strings.TrimPrefix(key, pmProtonTokenVariable+"="))
	}
	if pmProtonAccessKeyPattern.MatchString(key) {
		return key
	}
	return ""
}

func pmCreatedAccessKey(output string) string {
	var holder struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(output), &holder); err == nil {
		if key := pmProtonPassAccessKey(holder.Token); key != "" {
			return key
		}
	}
	if m := pmProtonTokenInText.FindString(output); m != "" {
		return pmProtonPassAccessKey(m)
	}
	return ""
}

func pmContainsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func pmSharedVaultFirst(names []string) []string {
	out := append([]string(nil), names...)
	for i, n := range out {
		if n == pmProtonSharedVault && i != 0 {
			copy(out[1:i+1], out[:i])
			out[0] = n
			break
		}
	}
	return out
}

func pmRandomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// pmProtonVaultNames parses `vault list --output json` (vaultNames/
// namesIn/vaultsIn in Bun).
func pmProtonVaultNames(output string) ([]string, error) {
	vaults, err := pmVaultRecords(output)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, v := range vaults {
		name := v["name"]
		if name == "" {
			name = v["title"]
		}
		if name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// pmVaultRecords accepts a top-level array, or an object whose first
// array-valued field (in document order, like Object.values in JS)
// holds the records.
func pmVaultRecords(output string) ([]map[string]string, error) {
	trimmed := strings.TrimSpace(output)
	if strings.HasPrefix(trimmed, "[") {
		return pmDecodeVaultArray(json.RawMessage(trimmed))
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return []map[string]string{}, nil
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		_, _ = keyTok.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		if strings.HasPrefix(strings.TrimSpace(string(raw)), "[") {
			return pmDecodeVaultArray(raw)
		}
	}
	return []map[string]string{}, nil
}

func pmDecodeVaultArray(raw json.RawMessage) ([]map[string]string, error) {
	var list []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	out := make([]map[string]string, 0, len(list))
	for _, item := range list {
		rec := map[string]string{}
		for _, field := range []string{"name", "title", "share_id"} {
			if v, ok := item[field]; ok {
				var s string
				if err := json.Unmarshal(v, &s); err == nil {
					rec[field] = s
				}
			}
		}
		out = append(out, rec)
	}
	return out, nil
}

// pmRunProtonPassCLI is the default runner: argv exec with a timeout
// context, an env allowlist plus caller overrides, streamed output
// capture capped at the Bun limit (exceeding it cancels the run).
func pmRunProtonPassCLI(ctx context.Context, executable string, args []string, opts ProtonPassRunOptions) (ProtonPassCLIResult, error) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if opts.Timeout > 0 {
		var timeoutCancel context.CancelFunc
		runCtx, timeoutCancel = context.WithTimeout(ctx, opts.Timeout)
		defer timeoutCancel()
	}
	cmd := exec.CommandContext(runCtx, executable, args...)
	cmd.Env = pmProtonChildEnv(opts.Env)
	stdout := &pmCappedWriter{limit: pmProtonMaxOutputBytes, onExceed: cancel}
	stderr := &pmCappedWriter{limit: pmProtonMaxOutputBytes, onExceed: cancel}
	cmd.Stdout = &pmStreamWriter{w: stdout, onOutput: opts.OnOutput}
	cmd.Stderr = &pmStreamWriter{w: stderr, onOutput: opts.OnOutput}
	err := cmd.Run()
	res := ProtonPassCLIResult{Code: -1, Stdout: stdout.String(), Stderr: stderr.String()}
	if cmd.ProcessState != nil {
		res.Code = cmd.ProcessState.ExitCode()
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return res, nil // ran and exited nonzero: a result, not a runner error
		}
		return res, err
	}
	return res, nil
}

var pmProtonEnvAllowlist = []string{
	"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "SystemRoot", "TEMP", "TMP", "TMPDIR", "PATH",
}

func pmProtonChildEnv(extra map[string]string) []string {
	env := make(map[string]string)
	for _, name := range pmProtonEnvAllowlist {
		if v, ok := os.LookupEnv(name); ok {
			env[name] = v
		}
	}
	env["PROTON_PASS_NO_UPDATE_CHECK"] = "1"
	env["PROTON_PASS_DISABLE_TELEMETRY"] = "1"
	for k, v := range extra {
		env[k] = v
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

type pmCappedWriter struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	limit    int
	exceeded bool
	onExceed func()
}

func (w *pmCappedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	room := w.limit - w.buf.Len()
	overflow := false
	if room >= len(p) {
		w.buf.Write(p)
	} else {
		if room > 0 {
			w.buf.Write(p[:room])
		}
		overflow = true
	}
	already := w.exceeded
	if overflow {
		w.exceeded = true
	}
	onExceed := w.onExceed
	w.mu.Unlock()
	if overflow && !already && onExceed != nil {
		onExceed()
	}
	return len(p), nil
}

func (w *pmCappedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

type pmStreamWriter struct {
	w        io.Writer
	onOutput func(string)
}

func (w *pmStreamWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if w.onOutput != nil && n > 0 {
		w.onOutput(string(p[:n]))
	}
	return n, err
}

// pmOpenExtraPasswordPipe is the FIFO flavor of extra-password-pipe.ts:
// mkfifo -m 600, then poll-open O_WRONLY|O_NONBLOCK until the CLI
// reader appears, hand the writer to onRead, and let the answer write
// the password and close. Linux/Android only (the Go host's targets);
// the seam in ProtonPassDriverOptions can substitute another transport.
func pmOpenExtraPasswordPipe(directory string, onRead func(answer func(password string) error)) (string, func(), error) {
	path := filepath.Join(directory, "extra-password")
	cmd := exec.Command("mkfifo", "-m", "600", path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", nil, fmt.Errorf("vault: mkfifo: %v", err)
	}
	done := make(chan struct{})
	var mu sync.Mutex
	var writer *os.File
	closed := false
	poll := func() {
		handle, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return
		}
		mu.Lock()
		if closed || writer != nil {
			mu.Unlock()
			_ = handle.Close()
			return
		}
		writer = handle
		mu.Unlock()
		onRead(func(password string) error {
			mu.Lock()
			if writer != handle {
				mu.Unlock()
				return nil
			}
			writer = nil
			mu.Unlock()
			_, _ = handle.WriteString(password)
			return handle.Close()
		})
	}
	go func() {
		ticker := time.NewTicker(pmProtonPipePollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				mu.Lock()
				busy := writer != nil
				mu.Unlock()
				if !busy {
					poll()
				}
			}
		}
	}()
	closeFn := func() {
		mu.Lock()
		if closed {
			mu.Unlock()
			return
		}
		closed = true
		w := writer
		writer = nil
		mu.Unlock()
		close(done)
		if w != nil {
			_ = w.Close()
		}
	}
	return path, closeFn, nil
}
