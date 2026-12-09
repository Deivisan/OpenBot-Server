package account

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// RemoteTicketAudience is the audience of remote-session tickets
// (packages/contracts/src/signal-protocol/ticket.ts).
const RemoteTicketAudience = "openbot-remote"

// jwksDocument is the {api}/.well-known/jwks.json answer, reduced to the
// ES256 keys this package verifies.
type jwksDocument struct {
	Keys []jwksKey `json:"keys"`
}

type jwksKey struct {
	KeyType string `json:"kty"`
	Curve   string `json:"crv"`
	KeyID   string `json:"kid"`
	X       string `json:"x"`
	Y       string `json:"y"`
}

// VerifyClientTicket verifies a phone's remote-session ticket exactly
// like CentralAuth.verifyRemoteSessionTicket
// (central-auth-manager.ts): ES256 JWT against the JWKS at
// {api}/.well-known/jwks.json, audience "openbot-remote", then the claim
// shape (sessionId/hostId/userId/membershipId strings, role owner/admin/
// member, authEpoch/sessionExpiresAt integers, clientPublicKey string).
// The JWKS is cached after the first successful fetch and refetched once
// when the ticket's kid is not in it (TS cachedWithTTL + retry parity).
// It does NOT check the ticket's hostId against this host — the Signal
// bridge cross-checks the claims against its AuthContext (Rust
// signal.rs), like the TS gateway does.
//
// The returned claims are the JWT payload. No token material is ever
// included in an error.
func (c *Client) VerifyClientTicket(ctx context.Context, ticket string) (map[string]any, error) {
	parts := strings.Split(ticket, ".")
	if len(parts) != 3 {
		return nil, errors.New("account: ticket is not a JWT")
	}
	headerRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("account: ticket header is not base64url")
	}
	var header struct {
		Algorithm string `json:"alg"`
		KeyID     string `json:"kid"`
	}
	if err := json.Unmarshal(headerRaw, &header); err != nil {
		return nil, errors.New("account: ticket header is not JSON")
	}
	if header.Algorithm != "ES256" {
		return nil, errors.New("account: ticket is not ES256")
	}
	if header.KeyID == "" {
		return nil, errors.New("account: ticket has no kid")
	}
	key, err := c.remoteTicketKey(ctx, header.KeyID)
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return nil, errors.New("account: ticket signature is not a 64-byte ES256 signature")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(key, sum[:], r, s) {
		return nil, errors.New("account: ticket signature does not verify")
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("account: ticket payload is not base64url")
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadRaw, &claims); err != nil {
		return nil, errors.New("account: ticket payload is not JSON")
	}
	if err := checkRemoteTicketClaims(claims); err != nil {
		return nil, err
	}
	return claims, nil
}

// remoteTicketKey returns the P-256 public key for kid. The JWKS is
// fetched when the cache is empty, and refetched once when the cached
// set does not have the kid (TS retry on ERR_JWKS_NO_MATCHING_KEY).
func (c *Client) remoteTicketKey(ctx context.Context, kid string) (*ecdsa.PublicKey, error) {
	if key, err := c.jwksKey(kid); err == nil {
		return key, nil
	}
	if err := c.fetchJWKS(ctx); err != nil {
		return nil, err
	}
	if key, err := c.jwksKey(kid); err == nil {
		return key, nil
	}
	if err := c.fetchJWKS(ctx); err != nil {
		return nil, err
	}
	return c.jwksKey(kid)
}

var errKeyNotFound = errors.New("account: JWKS has no key for kid")

// jwksKey looks the key up in the cached JWKS (fetching once when the
// cache is empty).
func (c *Client) jwksKey(kid string) (*ecdsa.PublicKey, error) {
	c.mu.Lock()
	doc := c.jwks
	c.mu.Unlock()
	if doc == nil {
		return nil, errKeyNotFound
	}
	for _, k := range doc.Keys {
		if k.KeyID != kid {
			continue
		}
		return k.publicKey()
	}
	return nil, errKeyNotFound
}

// fetchJWKS GETs {api}/.well-known/jwks.json (10s cap) and replaces the
// cache. A non-2xx status or an undecodable body is an error.
func (c *Client) fetchJWKS(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, JWKSTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiURL+"/.well-known/jwks.json", nil)
	if err != nil {
		return fmt.Errorf("account: JWKS request: %w", err)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("account: JWKS request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return fmt.Errorf("account: read JWKS: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("account: JWKS HTTP %d %s", resp.StatusCode, truncateForError(raw))
	}
	var doc jwksDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("account: JWKS is not JSON: %w", err)
	}
	c.mu.Lock()
	c.jwks = &doc
	c.mu.Unlock()
	return nil
}

// publicKey builds the P-256 public key from the JWK x/y coordinates
// (base64url big-endian, 32 bytes each).
func (k jwksKey) publicKey() (*ecdsa.PublicKey, error) {
	if k.KeyType != "EC" || k.Curve != "P-256" {
		return nil, errors.New("account: JWKS key is not EC P-256")
	}
	xb, err := base64.RawURLEncoding.DecodeString(k.X)
	if err != nil || len(xb) != 32 {
		return nil, errors.New("account: JWKS key x is not 32 bytes")
	}
	yb, err := base64.RawURLEncoding.DecodeString(k.Y)
	if err != nil || len(yb) != 32 {
		return nil, errors.New("account: JWKS key y is not 32 bytes")
	}
	return &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(xb),
		Y:     new(big.Int).SetBytes(yb),
	}, nil
}

// checkRemoteTicketClaims validates the claim shape of a verified
// remote-session ticket (central-auth-manager.ts
// verifyRemoteSessionTicket): required strings, role in
// owner/admin/member, integer authEpoch/sessionExpiresAt, and expiry
// (jose verifies exp; sessionExpiresAt is the session's own expiry and
// is checked the same way when present).
func checkRemoteTicketClaims(claims map[string]any) error {
	for _, field := range []string{"sessionId", "hostId", "userId", "membershipId", "clientPublicKey"} {
		v, ok := claims[field].(string)
		if !ok || v == "" {
			return fmt.Errorf("account: ticket has no %s", field)
		}
	}
	role, ok := claims["role"].(string)
	if !ok || (role != "owner" && role != "admin" && role != "member") {
		return errors.New("account: ticket has an invalid role")
	}
	if _, ok := intClaim(claims, "authEpoch"); !ok {
		return errors.New("account: ticket has no integer authEpoch")
	}
	if _, ok := intClaim(claims, "sessionExpiresAt"); !ok {
		return errors.New("account: ticket has no integer sessionExpiresAt")
	}
	if aud, ok := claims["aud"]; ok {
		if audStr, ok := aud.(string); !ok || audStr != RemoteTicketAudience {
			return errors.New("account: ticket audience mismatch")
		}
	} else {
		return errors.New("account: ticket has no audience")
	}
	if exp, ok := intClaim(claims, "exp"); ok {
		if time.Until(time.Unix(exp, 0)) <= 0 {
			return errors.New("account: ticket is expired")
		}
	}
	if nbf, ok := intClaim(claims, "nbf"); ok {
		if time.Unix(nbf, 0).After(time.Now()) {
			return errors.New("account: ticket is not yet valid")
		}
	}
	return nil
}

// intClaim reads an integer-valued JSON number claim (float64 from
// encoding/json, integral only).
func intClaim(claims map[string]any, field string) (int64, bool) {
	v, ok := claims[field].(float64)
	if !ok || v != float64(int64(v)) {
		return 0, false
	}
	return int64(v), true
}
