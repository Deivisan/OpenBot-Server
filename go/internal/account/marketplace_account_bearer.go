// Marketplace bearer export (lane marketplace_account): exposes the
// account access bearer the CentralAuth marketplace client rides on
// (internal/teamapi/marketplace_remote_client.go), without editing
// account.go. The exchange itself is the existing fetchBearer
// (POST /v1/auth/access-token with the session token, falling back to
// the session token on any failure — Rust fetch_bearer parity, and
// the Bun requestAuthorized shape: no session token means no request
// leaves the host).
//
// Security: the returned value is a credential. Callers must send it
// only in an Authorization header — never log it, never put it in an
// error (the client and this method both keep it out; errors here
// carry no token material at all).
package account

import (
	"context"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// BearerToken returns the current account access bearer: the
// access-token exchange result, or the session token when the
// exchange fails (fetchBearer semantics). ErrSignedOut when no
// session token is loaded (including a nil client) — no network call
// is made in that state, so a signed-out host never probes
// CentralAuth for a marketplace request. A nil context reads as
// context.Background().
func (c *Client) BearerToken(ctx context.Context) (string, error) {
	if c == nil {
		return "", ErrSignedOut
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	signedOut := strings.TrimSpace(c.sessionToken) == ""
	c.mu.Unlock()
	if signedOut {
		return "", ErrSignedOut
	}
	token := c.fetchBearer(ctx)
	if strings.TrimSpace(token) == "" {
		// fetchBearer falls back to the (non-empty, checked above)
		// session token, so this is unreachable today; fail closed
		// rather than hand an empty credential to a caller.
		return "", ErrSignedOut
	}
	return token, nil
}

// *Client is the teamapi marketplace token source (BearerToken +
// APIURL + State — the compile-time contract the lane
// marketplace_remote defined; this package already imports teamapi,
// and teamapi never imports account, so there is no cycle).
var _ teamapi.MarketplaceRemoteTokenSource = (*Client)(nil)
