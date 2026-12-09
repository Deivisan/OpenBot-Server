// Package account is the Go CentralAuth client: the account session and
// host identity the app writes into userData, the machine-token register,
// the Signal ticket, and the client-ticket verification the Signal bridge
// needs before it trusts a phone.
//
// Flow (mirrors the Rust blueprint
// rust/openbot-headlessd/crates/openbot-headlessd/src/remote.rs and the
// Bun host packages/server-headless/src/headless-remote-host.ts):
//  1. Load reads <userData>/openbot-central-auth-v1.bin (base64 of an
//     obk1 envelope) and <userData>/openbot-team-server-v2.json.
//  2. Register POSTs /v2/remote/hosts/register (idempotent; the machine
//     token is persisted back into the session file, TS parity).
//  3. IssueTicket POSTs /v2/remote/hosts/{id}/ticket and returns the
//     Signal URL + ticket.
//  4. VerifyClientTicket verifies a phone's remote-session ticket: ES256
//     JWT against {api}/.well-known/jwks.json, audience "openbot-remote"
//     (central-auth-manager.ts verifyRemoteSessionTicket; the Rust
//     signal.rs verify_ticket_jwt does the same despite its stale
//     "without verifying" comment).
//
// No token is ever logged: session token, machine token, bearer and
// ticket stay out of errors and logs (errors carry a status and at most
// a 200-char truncated response prefix).
package account

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// File names, mirroring the app and the Rust blueprint.
const (
	// SessionFileName is the obk1-sealed account session (base64 text).
	SessionFileName = "openbot-central-auth-v1.bin"
	// TeamFileName is the team store (plain JSON).
	TeamFileName = "openbot-team-server-v2.json"
	// DefaultAPIURL is the CentralAuth base when OPENBOT_AUTH_API_URL is unset.
	DefaultAPIURL = "https://api.openbot.run"
	// RequestTimeout caps one CentralAuth request (Rust parity: 15s).
	RequestTimeout = 15 * time.Second
	// JWKSTimeout caps one JWKS fetch (TS parity: 10s).
	JWKSTimeout = 10 * time.Second
)

var (
	// ErrSignedOut is returned when the account is not signed in (no
	// session file or no session token). It is a state, never a panic.
	ErrSignedOut = errors.New("account: not signed in")
	// ErrNoMachineToken is returned when register answers without a
	// machine token and none is stored.
	ErrNoMachineToken = errors.New("account: register returned no machine token")
	// ErrNoIdentity is returned when the team store has no usable host.
	ErrNoIdentity = errors.New("account: no host identity")
)

// Client is the CentralAuth client for one userData dir. Load it once at
// startup; it is safe for concurrent use.
type Client struct {
	userData string
	apiURL   string
	cipher   *store.Cipher

	// HTTP is the transport; nil means a default client with
	// RequestTimeout. Tests inject an httptest-backed client.
	HTTP *http.Client

	mu            sync.Mutex
	sessionToken  string
	machineTokens map[string]string // lowercased hostId -> machine token
	rawSession    map[string]any    // session JSON, kept to re-save unknown fields
	identity      *identity
	jwks          *jwksDocument
}

type identity struct {
	hostID    string
	name      string
	ownerID   string // owner membership id
	publicKey string // SPKI PEM from the store (may be "")
	secretPEM string // PKCS#8 PEM Ed25519 private key
}

// apiURLFromEnv mirrors the Rust load_session: OPENBOT_AUTH_API_URL,
// else the default, without a trailing slash.
func apiURLFromEnv(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	apiURL := strings.TrimSpace(getenv("OPENBOT_AUTH_API_URL"))
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	return strings.TrimRight(apiURL, "/")
}

// Load reads the session and the team store from userData. A missing
// session file (or an empty session token) is signed out, not an error:
// the host simply is not published. A present-but-corrupt session file
// or team store is an error — the data is damaged, fail loudly. The
// obk1 key file is created when missing (store.EnsureCipher), exactly
// like the other sealed stores: a signed-out host still owns its key.
func Load(userData string) (*Client, error) {
	cipher, err := store.EnsureCipher(store.KeyPath(userData))
	if err != nil {
		return nil, fmt.Errorf("account: cipher: %w", err)
	}
	c := &Client{
		userData:      userData,
		apiURL:        apiURLFromEnv(os.Getenv),
		cipher:        cipher,
		machineTokens: map[string]string{},
	}
	if err := c.loadSession(); err != nil {
		return nil, err
	}
	if err := c.loadIdentity(); err != nil {
		return nil, err
	}
	return c, nil
}

// loadSession reads openbot-central-auth-v1.bin: base64 text -> obk1
// envelope -> JSON {version, sessionToken, teamHostTokens, ...}. A
// missing file means signed out. Unknown JSON fields are kept in
// rawSession so a later re-save (register persisting a machine token)
// does not drop data the Go host does not manage (mobileConnectLink,
// user, ...).
func (c *Client) loadSession() error {
	path := filepath.Join(c.userData, SessionFileName)
	text, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("account: read session: %w", err)
	}
	plain, err := c.cipher.Open(strings.TrimSpace(string(text)))
	if err != nil {
		return fmt.Errorf("account: open session: %w", err)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(plain), &raw); err != nil {
		return fmt.Errorf("account: session is not JSON: %w", err)
	}
	token, _ := raw["sessionToken"].(string)
	if strings.TrimSpace(token) == "" {
		// No token in a present file: signed out (task brief; the Rust
		// load_session errors here instead — deviation noted in the
		// Progresso entry for this lane).
		return nil
	}
	tokens := map[string]string{}
	if obj, ok := raw["teamHostTokens"].(map[string]any); ok {
		for k, v := range obj {
			if t, ok := v.(string); ok && t != "" {
				tokens[strings.ToLower(k)] = t
			}
		}
	}
	c.sessionToken = token
	c.machineTokens = tokens
	c.rawSession = raw
	return nil
}

// saveSession persists the session JSON (version 2, sessionToken,
// teamHostTokens, plus every unknown field read at Load) re-sealed with
// the same cipher, atomically (temp file 0600 + rename — TS parity).
// The snapshot is taken under the lock so a concurrent Register cannot
// interleave a half-updated map into the file.
func (c *Client) saveSession() error {
	c.mu.Lock()
	raw := map[string]any{}
	for k, v := range c.rawSession {
		raw[k] = v
	}
	raw["version"] = 2
	raw["sessionToken"] = c.sessionToken
	tokens := map[string]any{}
	for k, v := range c.machineTokens {
		tokens[k] = v
	}
	c.mu.Unlock()
	if raw["sessionToken"] == "" {
		// Never overwrite the session file with an empty token; a
		// signed-out client cannot reach here (Register refuses first).
		return errors.New("account: cannot save an empty session")
	}
	raw["teamHostTokens"] = tokens
	plain, err := json.Marshal(raw)
	if err != nil {
		return fmt.Errorf("account: marshal session: %w", err)
	}
	sealed, err := c.cipher.Seal(string(plain))
	if err != nil {
		return fmt.Errorf("account: seal session: %w", err)
	}
	path := filepath.Join(c.userData, SessionFileName)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("account: session dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".openbot-central-auth-v1.bin.*.tmp")
	if err != nil {
		return fmt.Errorf("account: session temp: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.WriteString(sealed); err != nil {
		tmp.Close()
		return fmt.Errorf("account: session write: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("account: session chmod: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("account: session close: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("account: session rename: %w", err)
	}
	return nil
}

// State reports "signed_in" only when a session token and a host
// identity are both loaded; anything else is "signed_out".
func (c *Client) State() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionToken != "" && c.identity != nil {
		return "signed_in"
	}
	return "signed_out"
}

// APIURL is the CentralAuth base URL (no trailing slash).
func (c *Client) APIURL() string { return c.apiURL }

// HostID is the team store host id ("" when no identity loaded).
func (c *Client) HostID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.identity == nil {
		return ""
	}
	return c.identity.hostID
}

// HostName is the team store host name ("" when no identity loaded).
func (c *Client) HostName() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.identity == nil {
		return ""
	}
	return c.identity.name
}

// OwnerID is the owner membership id ("" when no identity loaded).
func (c *Client) OwnerID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.identity == nil {
		return ""
	}
	return c.identity.ownerID
}

// DevicePublicKey is the host public key from the team store ("" when
// the store carries none; register then sends JSON null, TS parity).
func (c *Client) DevicePublicKey() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.identity == nil {
		return ""
	}
	return c.identity.publicKey
}

// HostPrivateKey parses the PKCS#8 PEM Ed25519 private key from the
// team store (SigningKey::from_pkcs8_pem in the Rust blueprint).
func (c *Client) HostPrivateKey() (ed25519.PrivateKey, error) {
	c.mu.Lock()
	secret := ""
	if c.identity != nil {
		secret = c.identity.secretPEM
	}
	c.mu.Unlock()
	if secret == "" {
		return nil, ErrNoIdentity
	}
	block, _ := pem.Decode([]byte(secret))
	if block == nil {
		return nil, errors.New("account: host private key is not PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("account: host private key is not PKCS#8: %w", err)
	}
	priv, ok := key.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("account: host private key is not Ed25519")
	}
	return priv, nil
}

// HostPublicKeyPEM returns the SPKI PEM public key: the store's
// publicKey when present, else derived from the private key.
func (c *Client) HostPublicKeyPEM() (string, error) {
	if pub := c.DevicePublicKey(); pub != "" {
		return pub, nil
	}
	priv, err := c.HostPrivateKey()
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKIXPublicKey(priv.Public())
	if err != nil {
		return "", fmt.Errorf("account: marshal host public key: %w", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), nil
}

// httpClient returns the configured transport or the default one.
func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: RequestTimeout}
}

// doJSON posts a JSON body with a bearer token and decodes the JSON
// answer into out (nil out skips decoding). A non-2xx status is an
// error carrying the status and at most 200 chars of the body.
func (c *Client) doJSON(ctx context.Context, method, url, bearer string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("account: marshal request: %w", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return fmt.Errorf("account: request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("account: request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return fmt.Errorf("account: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("account: HTTP %d %s", resp.StatusCode, truncateForError(raw))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("account: response is not JSON: %w", err)
	}
	return nil
}

// truncateForError keeps at most 200 runes of a response body for an
// error message (Rust parity: status + 200-char prefix, never a token).
func truncateForError(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if r := []rune(text); len(r) > 200 {
		text = string(r[:200])
	}
	return text
}

// fetchBearer exchanges the session token for an access token
// (POST /v1/auth/access-token); any failure falls back to the session
// token itself (Rust fetch_bearer parity).
func (c *Client) fetchBearer(ctx context.Context) string {
	c.mu.Lock()
	token := c.sessionToken
	apiURL := c.apiURL
	c.mu.Unlock()
	var out struct {
		AccessToken string `json:"accessToken"`
	}
	err := c.doJSON(ctx, http.MethodPost, apiURL+"/v1/auth/access-token", token, nil, &out)
	if err == nil && strings.TrimSpace(out.AccessToken) != "" {
		return out.AccessToken
	}
	return token
}

// MachineToken returns the stored machine token for this host, or
// registers when none is stored.
func (c *Client) MachineToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	token := ""
	if c.identity != nil {
		token = c.machineTokens[strings.ToLower(c.identity.hostID)]
	}
	c.mu.Unlock()
	if token != "" {
		return token, nil
	}
	return c.Register(ctx)
}

// Register POSTs /v2/remote/hosts/register (idempotent) and returns the
// machine token: the response's, else the stored one, else an error.
// A new token is persisted back into the session file (TS parity — the
// Rust blueprint did not persist it). rotateCredential is true only
// when no token is stored (both TS and Rust agree).
func (c *Client) Register(ctx context.Context) (string, error) {
	c.mu.Lock()
	if c.sessionToken == "" || c.identity == nil {
		c.mu.Unlock()
		return "", ErrSignedOut
	}
	id := *c.identity
	stored := c.machineTokens[strings.ToLower(id.hostID)]
	c.mu.Unlock()

	bearer := c.fetchBearer(ctx)
	body := map[string]any{
		"hostId":            id.hostID,
		"name":              id.name,
		"ownerMembershipId": id.ownerID,
		"devicePublicKey":   nil,
		"automatic":         true,
		"rotateCredential":  stored == "",
	}
	if id.publicKey != "" {
		body["devicePublicKey"] = id.publicKey
	}
	if stored != "" {
		body["machineToken"] = stored
	}
	var out struct {
		MachineToken string `json:"machineToken"`
	}
	if err := c.doJSON(ctx, http.MethodPost, c.apiURL+"/v2/remote/hosts/register", bearer, body, &out); err != nil {
		return "", fmt.Errorf("account: register failed: %w", err)
	}
	if strings.TrimSpace(out.MachineToken) != "" {
		c.mu.Lock()
		c.machineTokens[strings.ToLower(id.hostID)] = out.MachineToken
		c.mu.Unlock()
		if err := c.saveSession(); err != nil {
			return "", err
		}
		return out.MachineToken, nil
	}
	if stored != "" {
		return stored, nil
	}
	return "", ErrNoMachineToken
}

// urlenc escapes a path segment exactly like the Rust urlenc: unreserved
// ASCII passes through, anything else is %XX uppercase.
func urlenc(s string) string {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		b := s[i]
		switch {
		case b >= 'A' && b <= 'Z', b >= 'a' && b <= 'z', b >= '0' && b <= '9',
			b == '-', b == '_', b == '~', b == '.':
			out.WriteByte(b)
		default:
			fmt.Fprintf(&out, "%%%02X", b)
		}
	}
	return out.String()
}

// IssueTicket POSTs /v2/remote/hosts/{id}/ticket and returns
// (signalURL, ticket). The body always carries signalHome: true (with
// failedSignalUrl when a home died), matching the shipped Bun host:
// issueRemoteHostTicket(id, {}) at boot and renewSignal(failed) on move.
// The server then places the host on a Signal home, stores that home on
// the host row and stamps it into the ticket; client session tickets are
// issued against the stored home, so host and phone meet. Sending
// signalHome: false (the archived Rust host's behavior) instead returns
// the entry URL with no home claim and never stores a home: when the
// stored home is a specific one (e.g. signal1), the phone is directed
// there while this host sits on the entry home — the phone waits in
// host-waiting forever ("Reconectando") although the host is online.
// The signal URL must be wss, or ws only for a loopback host.
func (c *Client) IssueTicket(ctx context.Context, failedSignalURL string) (string, string, error) {
	c.mu.Lock()
	if c.sessionToken == "" || c.identity == nil {
		c.mu.Unlock()
		return "", "", ErrSignedOut
	}
	hostID := c.identity.hostID
	c.mu.Unlock()

	machineToken, err := c.MachineToken(ctx)
	if err != nil {
		return "", "", err
	}
	bearer := c.fetchBearer(ctx)
	body := map[string]any{
		"machineToken": machineToken,
		"signalHome":   true,
	}
	if failedSignalURL != "" {
		body["signalHome"] = true
		body["failedSignalUrl"] = failedSignalURL
	}
	var out struct {
		Ticket    string `json:"ticket"`
		SignalURL string `json:"signalUrl"`
	}
	endpoint := c.apiURL + "/v2/remote/hosts/" + urlenc(hostID) + "/ticket"
	if err := c.doJSON(ctx, http.MethodPost, endpoint, bearer, body, &out); err != nil {
		return "", "", fmt.Errorf("account: ticket failed: %w", err)
	}
	if strings.TrimSpace(out.Ticket) == "" {
		return "", "", errors.New("account: ticket response has no ticket")
	}
	if strings.TrimSpace(out.SignalURL) == "" {
		return "", "", errors.New("account: ticket response has no signalUrl")
	}
	if err := checkSignalURL(out.SignalURL); err != nil {
		return "", "", err
	}
	return out.SignalURL, out.Ticket, nil
}

// checkSignalURL validates the Signal URL: wss, or ws only for a
// loopback host (Rust ticket parity).
func checkSignalURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("account: signal URL is not valid: %w", err)
	}
	host := parsed.Hostname()
	devHost := host == "127.0.0.1" || host == "localhost" || host == "::1"
	if parsed.Scheme == "wss" || (parsed.Scheme == "ws" && devHost) {
		return nil
	}
	return errors.New("account: signal URL is not wss")
}
