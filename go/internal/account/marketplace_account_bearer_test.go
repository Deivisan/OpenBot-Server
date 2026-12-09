package account

// Lane marketplace_account hermetic tests for the exported
// BearerToken: httptest loopback only (fakeAuth from
// account_test.go), fake local tokens ("sess-abc" / "acc-fake-1"
// are fixtures, never real credentials), zero external network.
// Assertions also prove the signed-out path makes no request.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMarketplaceAccountBearerTokenExchange(t *testing.T) {
	fake := &fakeAuth{
		access: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"accessToken": "acc-fake-1"})
		},
	}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	c, _ := signedInClient(t, srv, "sess-abc", nil)

	got, err := c.BearerToken(context.Background())
	if err != nil {
		t.Fatalf("BearerToken: %v", err)
	}
	if got != "acc-fake-1" {
		t.Fatalf("BearerToken = %q, want the exchanged access token", got)
	}
	req, ok := fake.lastRequest("/v1/auth/access-token")
	if !ok {
		t.Fatal("access-token exchange was not called")
	}
	if req.auth != "Bearer sess-abc" {
		t.Fatalf("exchange auth = %q, want the session token", req.auth)
	}
}

func TestMarketplaceAccountBearerTokenFallbackToSession(t *testing.T) {
	fake := &fakeAuth{
		access: func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "boom"})
		},
	}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	c, _ := signedInClient(t, srv, "sess-abc", nil)

	got, err := c.BearerToken(context.Background())
	if err != nil {
		t.Fatalf("BearerToken: %v", err)
	}
	if got != "sess-abc" {
		t.Fatalf("BearerToken = %q, want the session-token fallback", got)
	}
}

func TestMarketplaceAccountBearerTokenSignedOutMakesNoRequest(t *testing.T) {
	fake := &fakeAuth{}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	t.Setenv("OPENBOT_AUTH_API_URL", srv.URL)

	c, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.State() != "signed_out" {
		t.Fatalf("State = %q, want signed_out", c.State())
	}
	got, err := c.BearerToken(context.Background())
	if got != "" || !errors.Is(err, ErrSignedOut) {
		t.Fatalf("BearerToken signed-out = %q, %v; want \"\", ErrSignedOut", got, err)
	}
	// A nil context still fails closed (signed out), never panics.
	if _, err := c.BearerToken(nil); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("BearerToken(nil ctx) err = %v, want ErrSignedOut", err)
	}
	fake.mu.Lock()
	requests := len(fake.requests)
	fake.mu.Unlock()
	if requests != 0 {
		t.Fatalf("signed-out BearerToken sent %d requests, want none", requests)
	}

	// Nil receiver: ErrSignedOut, no panic (typed-nil account clients
	// must not crash the marketplace gate).
	var nilClient *Client
	if got, err := nilClient.BearerToken(context.Background()); got != "" || !errors.Is(err, ErrSignedOut) {
		t.Fatalf("nil client BearerToken = %q, %v; want \"\", ErrSignedOut", got, err)
	}
}
