package connectors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Driver seams for the 1Password connector, mirroring the Bun
// service's injectables (OnePasswordConnectorServiceOptions:
// findCli, runCli, createClient — onepassword-connector-service.ts
// in the fork, pin 5221b9a222). The headless wire routes only ever
// talk to a vault client (vaults.list + items.list to build the
// login index); the Electron-only paths (CLI account envelopes,
// SDK item reads for autofill) stay out of this lane.
//
// Two real producers ship here:
//
//   - OnePasswordCLIDriver: shells out to the `op` CLI with the
//     service-account token in OP_SERVICE_ACCOUNT_TOKEN (env only,
//     never argv, never logs). A missing or too-old binary is a
//     hard error — connect never reports success without it.
//   - OnePasswordHTTPDriver: the 1Password Connect HTTP API
//     (GET /v1/vaults/, GET /v1/vaults/{id}/items/, Bearer token)
//     for Connect deployments. Injectable base URL + client, so
//     tests run it against httptest with zero network.
//
// Tests inject fakes for both (fake runner / httptest server); no
// real `op` binary and no real 1Password endpoint is ever touched.

// OnePasswordVault is one vault as the index needs it (Bun SDK:
// {id, title}; op CLI: {id, name} — the driver normalizes).
type OnePasswordVault struct {
	ID    string
	Title string
}

// OnePasswordItem is one vault item reduced to the fields the
// login index reads (Bun SDK items.list: {id, title, category}).
type OnePasswordItem struct {
	ID       string
	Title    string
	Category string
}

// OnePasswordVaultClient is the read surface the connector index
// is built from. Implementations must never include the token in
// errors.
type OnePasswordVaultClient interface {
	ListVaults(ctx context.Context) ([]OnePasswordVault, error)
	ListItems(ctx context.Context, vaultID string) ([]OnePasswordItem, error)
}

// OnePasswordClientFactory builds a vault client for a
// service-account token (Bun: createClient).
type OnePasswordClientFactory func(ctx context.Context, token string) (OnePasswordVaultClient, error)

// ErrOnePasswordCLIMissing marks "no usable op binary on this
// host". Connect surfaces it as an honest status error; it never
// becomes a successful connection.
var ErrOnePasswordCLIMissing = errors.New("onepassword: 1Password CLI (op) not found")

// ErrOnePasswordNoVault marks a token that can read zero vaults
// (Bun #save: an empty vault list refuses the save).
var ErrOnePasswordNoVault = errors.New("onepassword: service account cannot read a vault")

// OnePasswordCLIError is a failed `op` invocation reduced to its
// last stderr line (Bun OnePasswordCliError: detail + forbidden
// flag). Detail is scrubbed of the token by the caller before it
// reaches any user-visible text.
type OnePasswordCLIError struct {
	Detail         string
	Forbidden      bool
	AppUnreachable bool
}

func (e *OnePasswordCLIError) Error() string {
	if e.Detail == "" {
		return "onepassword: 1Password CLI failed"
	}
	return "onepassword: 1Password CLI failed: " + e.Detail
}

var (
	onePasswordAppUnreachableRe = regexp.MustCompile(`(?i)cannot connect to 1Password app`)
	onePasswordForbiddenRe      = regexp.MustCompile(`(?i)\(403\)|\bforbidden\b`)
)

// OnePasswordCLIRunner executes the CLI binary (Bun runCli). The
// default is exec.CommandContext with separate argv — never a
// shell.
type OnePasswordCLIRunner func(ctx context.Context, path string, args []string, env []string) ([]byte, error)

// OnePasswordCLIDriver resolves and runs the `op` binary. The
// zero value is usable via NewOnePasswordCLIDriver; tests set
// Binary/SearchDirs/Run.
type OnePasswordCLIDriver struct {
	// Binary pins the executable path (empty: search).
	Binary string
	// SearchDirs overrides the discovery dirs (empty: $PATH +
	// /opt/homebrew/bin + /usr/local/bin, like Bun
	// findCliExecutables).
	SearchDirs []string
	// Run overrides command execution (nil: exec.CommandContext).
	Run OnePasswordCLIRunner
	// Timeout bounds each CLI call when > 0 (Bun caps setup
	// checks at 15s and other calls at 2min; the service passes
	// the request ctx, so 0 leaves it unbounded here).
	Timeout time.Duration

	mu          sync.Mutex
	resolved    string
	resolvedErr error
	checked     bool
}

// NewOnePasswordCLIDriver builds the default CLI driver.
func NewOnePasswordCLIDriver() *OnePasswordCLIDriver {
	return &OnePasswordCLIDriver{}
}

// Factory adapts the driver to the service's client factory.
func (d *OnePasswordCLIDriver) Factory() OnePasswordClientFactory {
	return d.client
}

func (d *OnePasswordCLIDriver) client(_ context.Context, token string) (OnePasswordVaultClient, error) {
	return &onePasswordCLIClient{driver: d, token: token}, nil
}

func (d *OnePasswordCLIDriver) runner() OnePasswordCLIRunner {
	if d.Run != nil {
		return d.Run
	}
	return onePasswordExecRunner
}

func onePasswordExecRunner(ctx context.Context, path string, args []string, env []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, &OnePasswordCLIError{
			Detail:         strings.TrimSpace(stderr.String()),
			Forbidden:      onePasswordForbiddenRe.MatchString(stderr.String()),
			AppUnreachable: onePasswordAppUnreachableRe.MatchString(stderr.String()),
		}
	}
	return out, nil
}

func onePasswordBinaryName() string {
	if runtime.GOOS == "windows" {
		return "op.exe"
	}
	return "op"
}

func (d *OnePasswordCLIDriver) searchDirs() []string {
	if d.SearchDirs != nil {
		return d.SearchDirs
	}
	dirs := []string{}
	if path := os.Getenv("PATH"); path != "" {
		dirs = append(dirs, filepath.SplitList(path)...)
	}
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	seen := map[string]bool{}
	out := dirs[:0]
	for _, dir := range dirs {
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		out = append(out, dir)
	}
	return out
}

func onePasswordExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode().Perm()&0o111 != 0
}

// resolve finds the binary and checks its version once (cached,
// like the Bun service's #cliPath from checkSetup). Version
// < 2.18 cannot use service-account tokens (Bun MIN_CLI_VERSION)
// and is an error, never a silent pass.
func (d *OnePasswordCLIDriver) resolve(ctx context.Context) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.checked {
		return d.resolved, d.resolvedErr
	}
	d.checked = true
	path := d.Binary
	if path == "" {
		name := onePasswordBinaryName()
		for _, dir := range d.searchDirs() {
			candidate := filepath.Join(dir, name)
			if onePasswordExecutableFile(candidate) {
				path = candidate
				break
			}
		}
	}
	if path == "" {
		d.resolvedErr = ErrOnePasswordCLIMissing
		return "", d.resolvedErr
	}
	d.resolved = path
	version, err := d.versionRun(ctx, path)
	if err != nil {
		d.resolvedErr = err
		return "", err
	}
	if !onePasswordCLIVersionSupported(version) {
		d.resolvedErr = &OnePasswordCLIError{
			Detail: fmt.Sprintf("1Password CLI version %s is too old (2.18 or newer is required)", version),
		}
		return "", d.resolvedErr
	}
	return path, nil
}

func (d *OnePasswordCLIDriver) versionRun(ctx context.Context, path string) (string, error) {
	runCtx, cancel := d.callCtx(ctx)
	defer cancel()
	out, err := d.runner()(runCtx, path, []string{"--version"}, onePasswordCLIEnv(""))
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", onePasswordCLIAsError(err, "")
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) == 0 {
		return "", &OnePasswordCLIError{Detail: "1Password CLI printed no version"}
	}
	return fields[0], nil
}

func onePasswordCLIVersionSupported(version string) bool {
	parts := strings.Split(version, ".")
	major, minor := 0, 0
	if len(parts) > 0 {
		major, _ = strconv.Atoi(parts[0])
	}
	if len(parts) > 1 {
		minor, _ = strconv.Atoi(parts[1])
	}
	return major > 2 || (major == 2 && minor >= 18)
}

func (d *OnePasswordCLIDriver) callCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if d.Timeout <= 0 {
		return ctx, func() {}
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d.Timeout)
}

// onePasswordCLIEnv builds the child env: inherited identity
// vars stripped (Bun CLI_IDENTITY_VARIABLES), then the explicit
// service-account token when one is supplied.
func onePasswordCLIEnv(token string) []string {
	env := []string{}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "OP_SERVICE_ACCOUNT_TOKEN", "OP_CONNECT_TOKEN", "OP_CONNECT_HOST":
			continue
		}
		env = append(env, entry)
	}
	if token != "" {
		env = append(env, "OP_SERVICE_ACCOUNT_TOKEN="+token)
	}
	return env
}

// onePasswordCLIAsError normalizes a runner failure into a
// *OnePasswordCLIError whose Detail is the last stderr line,
// scrubbed of the token.
func onePasswordCLIAsError(err error, token string) error {
	var cliErr *OnePasswordCLIError
	if errors.As(err, &cliErr) {
		cliErr.Detail = onePasswordRedact(onePasswordLastLine(cliErr.Detail), token)
		return cliErr
	}
	text := err.Error()
	return &OnePasswordCLIError{
		Detail:         onePasswordRedact(onePasswordLastLine(text), token),
		Forbidden:      onePasswordForbiddenRe.MatchString(text),
		AppUnreachable: onePasswordAppUnreachableRe.MatchString(text),
	}
}

func onePasswordLastLine(text string) string {
	text = strings.TrimSpace(text)
	if idx := strings.LastIndexByte(text, '\n'); idx >= 0 {
		return strings.TrimSpace(text[idx+1:])
	}
	return text
}

func onePasswordRedact(text string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	return text
}

type onePasswordCLIClient struct {
	driver *OnePasswordCLIDriver
	token  string
}

func (c *onePasswordCLIClient) ListVaults(ctx context.Context) ([]OnePasswordVault, error) {
	out, err := c.run(ctx, []string{"vault", "list", "--format", "json"})
	if err != nil {
		return nil, err
	}
	var raw []struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, &OnePasswordCLIError{Detail: onePasswordRedact("1Password CLI output is not JSON", c.token)}
	}
	vaults := make([]OnePasswordVault, 0, len(raw))
	for _, entry := range raw {
		if entry.ID == "" {
			return nil, &OnePasswordCLIError{Detail: "1Password CLI listed a vault without an id"}
		}
		title := entry.Name
		if title == "" {
			title = entry.Title
		}
		vaults = append(vaults, OnePasswordVault{ID: entry.ID, Title: title})
	}
	return vaults, nil
}

func (c *onePasswordCLIClient) ListItems(ctx context.Context, vaultID string) ([]OnePasswordItem, error) {
	out, err := c.run(ctx, []string{"item", "list", "--vault", vaultID, "--format", "json"})
	if err != nil {
		return nil, err
	}
	var raw []struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		Category string `json:"category"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, &OnePasswordCLIError{Detail: onePasswordRedact("1Password CLI output is not JSON", c.token)}
	}
	items := make([]OnePasswordItem, 0, len(raw))
	for _, entry := range raw {
		if entry.ID == "" {
			return nil, &OnePasswordCLIError{Detail: "1Password CLI listed an item without an id"}
		}
		items = append(items, OnePasswordItem{ID: entry.ID, Title: entry.Title, Category: entry.Category})
	}
	return items, nil
}

// run executes one op call, retrying only the app-unreachable
// failure (Bun #run: 3 retries, exponential from 250ms).
func (c *onePasswordCLIClient) run(ctx context.Context, args []string) ([]byte, error) {
	path, err := c.driver.resolve(ctx)
	if err != nil {
		return nil, err
	}
	wait := 250 * time.Millisecond
	for attempt := 0; ; attempt++ {
		callCtx, cancel := c.driver.callCtx(ctx)
		out, runErr := c.driver.runner()(callCtx, path, args, onePasswordCLIEnv(c.token))
		cancel()
		if runErr == nil {
			return out, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		cliErr := onePasswordCLIAsError(runErr, c.token)
		var typed *OnePasswordCLIError
		if errors.As(cliErr, &typed) && typed.AppUnreachable && attempt < 3 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
			wait *= 2
			continue
		}
		return nil, cliErr
	}
}

// OnePasswordHTTPError is a failed 1Password Connect request.
// The status code is safe to surface; the body (and obviously
// the token) never is.
type OnePasswordHTTPError struct {
	StatusCode int
}

func (e *OnePasswordHTTPError) Error() string {
	return fmt.Sprintf("onepassword: 1Password Connect request failed with status %d", e.StatusCode)
}

// OnePasswordHTTPDriver is the 1Password Connect API producer:
// GET {base}/v1/vaults/ and GET {base}/v1/vaults/{id}/items/
// with the token as a Bearer credential. It is an alternate
// driver for Connect deployments; the Bun headless host's
// service-account token flow maps to the CLI driver above.
type OnePasswordHTTPDriver struct {
	BaseURL string
	Client  *http.Client
}

// NewOnePasswordHTTPDriver builds the Connect API driver. A nil
// client gets a 30s-timeout default.
func NewOnePasswordHTTPDriver(baseURL string, client *http.Client) *OnePasswordHTTPDriver {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &OnePasswordHTTPDriver{BaseURL: strings.TrimRight(baseURL, "/"), Client: client}
}

// Factory adapts the driver to the service's client factory.
func (d *OnePasswordHTTPDriver) Factory() OnePasswordClientFactory {
	return func(_ context.Context, token string) (OnePasswordVaultClient, error) {
		if d.BaseURL == "" {
			return nil, &OnePasswordHTTPError{StatusCode: 0}
		}
		client := d.Client
		if client == nil {
			client = &http.Client{Timeout: 30 * time.Second}
		}
		return &onePasswordHTTPClient{baseURL: d.BaseURL, token: token, httpClient: client}, nil
	}
}

type onePasswordHTTPClient struct {
	baseURL    string
	token      string
	httpClient *http.Client
}

func (c *onePasswordHTTPClient) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return &OnePasswordHTTPError{StatusCode: resp.StatusCode}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return &OnePasswordHTTPError{StatusCode: resp.StatusCode}
	}
	return nil
}

func (c *onePasswordHTTPClient) ListVaults(ctx context.Context) ([]OnePasswordVault, error) {
	var raw []struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Title string `json:"title"`
	}
	if err := c.get(ctx, "/v1/vaults/", &raw); err != nil {
		return nil, err
	}
	vaults := make([]OnePasswordVault, 0, len(raw))
	for _, entry := range raw {
		if entry.ID == "" {
			return nil, &OnePasswordHTTPError{StatusCode: http.StatusOK}
		}
		title := entry.Name
		if title == "" {
			title = entry.Title
		}
		vaults = append(vaults, OnePasswordVault{ID: entry.ID, Title: title})
	}
	return vaults, nil
}

func (c *onePasswordHTTPClient) ListItems(ctx context.Context, vaultID string) ([]OnePasswordItem, error) {
	var raw []struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		Category string `json:"category"`
	}
	path := "/v1/vaults/" + url.PathEscape(vaultID) + "/items/"
	if err := c.get(ctx, path, &raw); err != nil {
		return nil, err
	}
	items := make([]OnePasswordItem, 0, len(raw))
	for _, entry := range raw {
		if entry.ID == "" {
			return nil, &OnePasswordHTTPError{StatusCode: http.StatusOK}
		}
		items = append(items, OnePasswordItem{ID: entry.ID, Title: entry.Title, Category: entry.Category})
	}
	return items, nil
}
