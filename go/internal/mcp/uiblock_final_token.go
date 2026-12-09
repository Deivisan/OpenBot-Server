package mcp

import (
	"context"
	"net/http"
)

// Per-turn token in the bridge request context (lane
// uiblock_final, closing the K7 seam of uiblock_bridge /
// uiblock_wire).
//
// The structural gap, restated: the identity handler
// (mcp_identity.go serveWithAgentIdentity) resolves a per-turn
// bearer token to its agent and injects ONLY the agent id into
// the tool-call context. turns' ui-block bridge needs the
// (agent, thread, turn) binding for the call, and resolving it
// agent-side is ambiguous when two turns of one agent are live
// (turns.UiBlockBindingRegistry fail-closed). The bridge token
// itself is the unambiguous key — the host minted it for exactly
// one turn (ServersForAgent) — but the handler discards it after
// the lookup, so the Surface hook can never present it to the
// registry.
//
// This file completes that last inch without touching shared
// files:
//
//   - WithUiBlockToken / UiBlockTokenFromContext carry the
//     presented per-turn token in ctx (unexported key, the
//     agent-identity precedent). The token is a credential: it
//     is never logged anywhere (this file formats no token), and
//     an empty token is a no-op that never clears a token
//     already present.
//   - (*Server).UiBlockFinalHandler is a superset of
//     identityHandler: a bearer token the registry resolves is
//     rewritten to the shared token with BOTH the agent id and
//     the presented token injected; every other request
//     (shared token, unknown/revoked token, no identity
//     registry) delegates untouched, preserving the Server's
//     401/404/405 behavior byte for byte. The token and agent
//     come only from the host-side registry: no header, body
//     field, or tool argument the agent sends is consulted.
//
// Coordinator anchor (one line, mcp.go Listen): serve
// s.UiBlockFinalHandler() instead of s.identityHandler(). Until
// that line lands, UiBlockTokenFromContext is always "" on the
// HTTP path and turns' final Surface hook transparently falls
// back to the agent-keyed binding (unique-per-agent, fail-closed
// when ambiguous) — degraded, never forged. Direct Tool.Call
// invocations (tests, in-process callers) can inject the token
// with WithUiBlockToken today.

// uiBlockTokenContextKey is the unexported context key for the
// presented per-turn bridge token.
type uiBlockTokenContextKey struct{}

// WithUiBlockToken returns ctx carrying token as the per-turn
// bridge token the caller presented. An empty token or a nil ctx
// (falling back to Background) never clears a token already
// present — a buggy caller cannot silently downgrade a
// token-bound call to anonymous by passing "".
func WithUiBlockToken(ctx context.Context, token string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if token == "" {
		return ctx
	}
	return context.WithValue(ctx, uiBlockTokenContextKey{}, token)
}

// UiBlockTokenFromContext returns the per-turn bridge token the
// handler resolved for this call, or "" when none was injected
// (the shared-token path, a direct Tool.Call without injection,
// or a nil context). Callers must never log the returned value.
func UiBlockTokenFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	token, _ := ctx.Value(uiBlockTokenContextKey{}).(string)
	return token
}

// UiBlockFinalHandler is the HTTP handler Listen should serve
// once the coordinator applies its one line (see the file
// header): identityHandler's behavior plus token injection for
// turns' ui-block Surface resolution. Safe before or after
// Listen (the registry is consulted per request, exactly like
// identityHandler).
func (s *Server) UiBlockFinalHandler() http.Handler {
	return http.HandlerFunc(s.serveWithAgentAndUiBlockToken)
}

// serveWithAgentAndUiBlockToken mirrors serveWithAgentIdentity
// and additionally injects the presented per-turn token, so the
// tool Call's context can resolve its exact turn binding.
func (s *Server) serveWithAgentAndUiBlockToken(w http.ResponseWriter, r *http.Request) {
	if registry := s.IdentityRegistry(); registry != nil {
		token := bearerTokenValue(r.Header.Get("Authorization"))
		if agentID := registry.Resolve(token); agentID != "" {
			ctx := WithAgentIdentity(r.Context(), agentID)
			ctx = WithUiBlockToken(ctx, token)
			forwarded := r.Clone(ctx)
			forwarded.Header.Set("Authorization", "Bearer "+s.sharedToken())
			s.ServeHTTP(w, forwarded)
			return
		}
	}
	s.ServeHTTP(w, r)
}
