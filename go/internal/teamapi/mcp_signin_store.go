// MCP sign-in (lane mcp_signin): the sealed token-record store
// behind the OAuth state machine in mcp_signin_oauth.go. Parity
// target is Bun's McpOAuthStore (src/main/mcp-oauth-store.ts): one
// envelope file {version:1, servers:{resourceKey: sealedRecord}}
// where each record is the JSON OAuth record (client, tokens,
// discovery cache) sealed with the host cipher, so access tokens,
// refresh tokens and dynamic-registration client secrets NEVER
// touch disk in plaintext and never appear in any response shape.
//
// The sibling lane mcp_producers already persists sign-in FLAGS
// and sign-in APPS (clientId + sealed secret) in
// openbot-mcp-producers-v1.json; this store is the token half that
// lane deliberately left behind the MCPProducersOAuth seam. The
// two files share the obk1 cipher derivation (daemon: one key per
// userData) but not state: a sign-out here drops tokens while the
// producers store keeps the saved app, exactly like Bun (forge
// in McpOAuthAuthority.signOut keeps the app record).
//
// Posture, fail-closed:
//   - Dir set + cipher set: records persist sealed (0600 atomic).
//   - Dir empty: memory-only store (tests, ephemeral hosts). The
//     machine still works; a restart simply signs out honestly.
//   - Dir set + cipher nil: load error — persisting tokens without
//     sealing is refused, never silently downgraded to plaintext.
//   - Corrupt envelope/version: load error (the attach then wires
//     OAuth=nil and sign-ins stay gated; saved tokens are never
//     silently discarded into a half-loaded state). A single
//     undecryptable ENTRY is dropped (Bun preserves such entries
//     verbatim; divergence documented here — our file is written
//     only by this store, so an unreadable entry means corruption
//     or a rotated key, and the honest projection is signed-out
//     for that one resource).
package teamapi

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// MCPSigninStoreFileName is the sealed sign-in envelope file
// (userData), the token half of the producers store split.
const MCPSigninStoreFileName = "openbot-mcp-signin-v1.json"

// mcpSigninStoreMaxBytes mirrors Bun's MAX_ENVELOPE_BYTES guard.
const mcpSigninStoreMaxBytes = 256 * 1024

// mcpSigninDiscovery is the cached authorization-server discovery
// (Bun OAuthDiscoveryState + endpoint metadata): enough to skip
// re-discovery on later flows and to revoke without network
// discovery on sign-out.
type mcpSigninDiscovery struct {
	AuthorizationServerURL string   `json:"authorizationServerUrl"`
	Resource               string   `json:"resource,omitempty"`
	AuthorizationEndpoint  string   `json:"authorizationEndpoint,omitempty"`
	TokenEndpoint          string   `json:"tokenEndpoint,omitempty"`
	RegistrationEndpoint   string   `json:"registrationEndpoint,omitempty"`
	RevocationEndpoint     string   `json:"revocationEndpoint,omitempty"`
	ScopesSupported        []string `json:"scopesSupported,omitempty"`
	ResourceScopes         []string `json:"resourceScopes,omitempty"`
	TokenAuthMethods       []string `json:"tokenAuthMethods,omitempty"`
}

// mcpSigninRecord is one resource-key's sealed OAuth record. The
// ClientSecret field is plaintext ONLY inside the sealed blob;
// the file on disk carries Seal(JSON(record)) like Bun's
// cipher.encrypt(JSON.stringify(record)) envelope entries.
type mcpSigninRecord struct {
	ClientID     string              `json:"clientId,omitempty"`
	ClientSecret string              `json:"clientSecret,omitempty"`
	RedirectURI  string              `json:"redirectUri,omitempty"`
	Discovery    *mcpSigninDiscovery `json:"discovery,omitempty"`

	AccessToken  string `json:"accessToken,omitempty"`
	TokenType    string `json:"tokenType,omitempty"`
	RefreshToken string `json:"refreshToken,omitempty"`
	Scope        string `json:"scope,omitempty"`
	// ExpiresAt is unix seconds (0 = server issued no expiry).
	ExpiresAt  int64 `json:"expiresAt,omitempty"`
	ObtainedAt int64 `json:"obtainedAt,omitempty"`
}

func (r mcpSigninRecord) empty() bool {
	return r.ClientID == "" && r.AccessToken == "" && r.RefreshToken == "" &&
		r.Discovery == nil && r.ClientSecret == ""
}

func (r *mcpSigninRecord) clearTokens() {
	r.AccessToken, r.TokenType, r.RefreshToken, r.Scope = "", "", "", ""
	r.ExpiresAt, r.ObtainedAt = 0, 0
}

// mcpSigninEnvelope is the on-disk shape (Bun envelopeSchema).
type mcpSigninEnvelope struct {
	Version int               `json:"version"`
	Servers map[string]string `json:"servers"`
}

// mcpSigninTokenStore is the sealed record store. Safe for
// concurrent use; each mutation persists atomically (0600) before
// it becomes visible, mirroring the producers store contract.
type mcpSigninTokenStore struct {
	path   string // "" in memory-only mode
	cipher *store.Cipher

	mu      sync.Mutex
	records map[string]mcpSigninRecord
}

func loadMCPSigninTokenStore(dir string, cipher *store.Cipher) (*mcpSigninTokenStore, error) {
	if dir == "" {
		return &mcpSigninTokenStore{cipher: cipher, records: map[string]mcpSigninRecord{}}, nil
	}
	if cipher == nil {
		return nil, fmt.Errorf("mcp_signin: a cipher is required to persist sign-in tokens in %s", MCPSigninStoreFileName)
	}
	s := &mcpSigninTokenStore{
		path:    dir + string(os.PathSeparator) + MCPSigninStoreFileName,
		cipher:  cipher,
		records: map[string]mcpSigninRecord{},
	}
	var env mcpSigninEnvelope
	if err := store.ReadJSON(s.path, &env); err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("mcp_signin: load %s: %w", MCPSigninStoreFileName, err)
	}
	if env.Version != 1 {
		return nil, fmt.Errorf("mcp_signin: load %s: foreign version %d", MCPSigninStoreFileName, env.Version)
	}
	if len(env.Servers) > 0 {
		// Size guard on the raw envelope bytes, like Bun.
		if info, err := os.Stat(s.path); err == nil && info.Size() > mcpSigninStoreMaxBytes {
			return nil, fmt.Errorf("mcp_signin: load %s: envelope too large", MCPSigninStoreFileName)
		}
	}
	failures := 0
	for key, sealed := range env.Servers {
		plain, err := cipher.Open(sealed)
		if err != nil {
			failures++
			continue
		}
		var rec mcpSigninRecord
		if err := json.Unmarshal([]byte(plain), &rec); err != nil {
			failures++
			continue
		}
		if !rec.empty() {
			s.records[key] = rec
		}
	}
	if failures > 0 && len(s.records) == 0 {
		return nil, fmt.Errorf("mcp_signin: load %s: %d record(s) unreadable", MCPSigninStoreFileName, failures)
	}
	return s, nil
}

func (s *mcpSigninTokenStore) get(key string) (mcpSigninRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[key]
	return rec, ok
}

// put persists rec for key; an empty record deletes the entry
// (Bun write() drops records with nothing left in them).
func (s *mcpSigninTokenStore) put(key string, rec mcpSigninRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec.empty() {
		delete(s.records, key)
	} else {
		s.records[key] = rec
	}
	return s.persistLocked()
}

func (s *mcpSigninTokenStore) persistLocked() error {
	if s.path == "" {
		return nil // memory-only
	}
	if len(s.records) == 0 {
		if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("mcp_signin: persist: %w", err)
		}
		return nil
	}
	env := mcpSigninEnvelope{Version: 1, Servers: make(map[string]string, len(s.records))}
	for key, rec := range s.records {
		plainBytes, err := json.Marshal(rec)
		plain := string(plainBytes)
		if err != nil {
			return fmt.Errorf("mcp_signin: persist: %w", err)
		}
		sealed, err := s.cipher.Seal(plain)
		if err != nil {
			return fmt.Errorf("mcp_signin: seal record: %w", err)
		}
		env.Servers[key] = sealed
	}
	if err := store.WriteJSONAtomic(s.path, env, 0o600); err != nil {
		return fmt.Errorf("mcp_signin: persist: %w", err)
	}
	return nil
}
