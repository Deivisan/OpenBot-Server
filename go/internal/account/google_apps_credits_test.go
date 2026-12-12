package account

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGoogleAppsPaidCredits(t *testing.T) {
	fake := &fakeAuth{}
	authHandler := fake.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != GoogleAppsCreditsPath {
			authHandler.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		if got := r.Header.Get(creditMediaHostHeader); got != "host-1" {
			t.Errorf("host header = %q, want host-1", got)
		}
		if got := r.Header.Get(creditMediaHostTokenHeader); got != "machine-1" {
			t.Errorf("token header = %q, want the machine token", got)
		}
		if got := r.URL.Query().Get("month"); got != "2026-12" {
			t.Errorf("month = %q, want 2026-12", got)
		}
		writeJSON(w, http.StatusOK, map[string]any{"month": "2026-12", "paidCredits": 4, "receipt": nil})
	}))
	defer srv.Close()
	c, _ := signedInClient(t, srv, "sess-abc", map[string]string{"host-1": "machine-1"})
	paid, err := c.GoogleAppsPaidCredits(context.Background(), "2026-12")
	if err != nil || paid != 4 {
		t.Fatalf("GoogleAppsPaidCredits = %d, %v; want 4, nil", paid, err)
	}
}

func TestGoogleAppsPaidCreditsErrors(t *testing.T) {
	c, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GoogleAppsPaidCredits(context.Background(), "2026-12"); !errors.Is(err, ErrNoIdentity) {
		t.Fatalf("signed-out err = %v, want ErrNoIdentity", err)
	}
	if _, err := c.GoogleAppsPaidCredits(context.Background(), "2026/12"); err == nil {
		t.Fatal("invalid month accepted")
	}

	// The invalid month must be rejected before any network call.
	fake := &fakeAuth{}
	authHandler := fake.handler()
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != GoogleAppsCreditsPath {
			authHandler.ServeHTTP(w, r)
			return
		}
		requests++
		if got := r.URL.Query().Get("month"); got == "2026/12" {
			t.Errorf("invalid month reached the network: %q", got)
		}
		http.Error(w, "host_unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()
	c2, _ := signedInClient(t, srv, "sess-abc", map[string]string{"host-1": "machine-1"})
	if _, err := c2.GoogleAppsPaidCredits(context.Background(), "2026/12"); err == nil {
		t.Fatal("invalid month accepted")
	}
	if requests != 0 {
		t.Fatalf("invalid month made %d request(s)", requests)
	}
	if _, err := c2.GoogleAppsPaidCredits(context.Background(), "2026-12"); err == nil {
		t.Fatal("401 accepted")
	}
}

func TestGoogleAppsPaidCreditsRefusesRedirect(t *testing.T) {
	leaked := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get(creditMediaHostTokenHeader) != ""
		writeJSON(w, http.StatusOK, map[string]any{"month": "2026-12", "paidCredits": 9, "receipt": nil})
	}))
	defer target.Close()

	fake := &fakeAuth{}
	authHandler := fake.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != GoogleAppsCreditsPath {
			authHandler.ServeHTTP(w, r)
			return
		}
		http.Redirect(w, r, target.URL+"/v1/google-apps/credits?month=2026-12", http.StatusFound)
	}))
	defer srv.Close()
	c, _ := signedInClient(t, srv, "sess-abc", map[string]string{"host-1": "machine-1"})
	if _, err := c.GoogleAppsPaidCredits(context.Background(), "2026-12"); err == nil {
		t.Fatal("redirect was followed")
	}
	if leaked {
		t.Fatal("machine token leaked to the redirect target")
	}
}
