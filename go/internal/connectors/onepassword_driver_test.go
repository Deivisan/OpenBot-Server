package connectors

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// Hermetic driver coverage: a fake CLI runner and local
// httptest servers only — no real `op` binary, no network, fake
// tokens only.

func writeFakeOpBinary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "op")
	if err := os.WriteFile(path, []byte("fake op binary (never executed in tests)\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func fixedOnePasswordRunner(version string, calls *atomic.Int32) OnePasswordCLIRunner {
	return func(_ context.Context, _ string, args []string, _ []string) ([]byte, error) {
		calls.Add(1)
		if len(args) == 1 && args[0] == "--version" {
			return []byte(version + "\n"), nil
		}
		return nil, fmt.Errorf("unexpected args %v", args)
	}
}

// TestOnePasswordCLIDriverMissingBinary: no executable `op` in
// the search dirs ⇒ ErrOnePasswordCLIMissing, and the runner is
// never invoked.
func TestOnePasswordCLIDriverMissingBinary(t *testing.T) {
	var calls atomic.Int32
	driver := &OnePasswordCLIDriver{
		SearchDirs: []string{t.TempDir()},
		Run:        fixedOnePasswordRunner("2.24.0", &calls),
	}
	client, err := driver.Factory()(context.Background(), "ops_fake-token")
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListVaults(context.Background())
	if !errors.Is(err, ErrOnePasswordCLIMissing) {
		t.Fatalf("ListVaults err = %v, want ErrOnePasswordCLIMissing", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("runner called %d times with no binary", calls.Load())
	}
}

// TestOnePasswordCLIDriverOldVersion: op < 2.18 refuses honestly.
func TestOnePasswordCLIDriverOldVersion(t *testing.T) {
	var calls atomic.Int32
	driver := &OnePasswordCLIDriver{
		SearchDirs: []string{writeFakeOpBinary(t)},
		Run:        fixedOnePasswordRunner("2.17.3", &calls),
	}
	client, err := driver.Factory()(context.Background(), "ops_fake-token")
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListVaults(context.Background())
	var cliErr *OnePasswordCLIError
	if !errors.As(err, &cliErr) {
		t.Fatalf("ListVaults err = %v, want *OnePasswordCLIError", err)
	}
	if !strings.Contains(cliErr.Detail, "too old") {
		t.Fatalf("detail = %q, want a too-old explanation", cliErr.Detail)
	}
}

// TestOnePasswordCLIDriverListVaultsAndItems: scripted runner —
// version, vault list (name and title spellings), item list —
// and the env contract: the token rides OP_SERVICE_ACCOUNT_TOKEN
// exactly once, inherited OP_CONNECT_HOST / OP_SERVICE_ACCOUNT_TOKEN
// are stripped, and the token never appears in argv.
func TestOnePasswordCLIDriverListVaultsAndItems(t *testing.T) {
	t.Setenv("OP_CONNECT_HOST", "https://connect.invalid")
	t.Setenv("OP_SERVICE_ACCOUNT_TOKEN", "ops_fake-inherited")
	var versionCalls atomic.Int32
	var sawArgs [][]string
	var sawEnv []string
	runner := func(_ context.Context, _ string, args []string, env []string) ([]byte, error) {
		sawArgs = append(sawArgs, append([]string{}, args...))
		sawEnv = env
		for _, arg := range args {
			if strings.Contains(arg, "ops_fake") {
				t.Errorf("token leaked into argv: %v", args)
			}
		}
		switch {
		case len(args) == 1 && args[0] == "--version":
			versionCalls.Add(1)
			return []byte("2.24.0\n"), nil
		case len(args) == 4 && args[0] == "vault" && args[1] == "list":
			return []byte(`[{"id":"v1","name":"Shared with OpenBot"},{"id":"v2","title":"Titled"}]`), nil
		case len(args) == 6 && args[0] == "item" && args[1] == "list" && args[2] == "--vault" && args[3] == "v1":
			return []byte(`[{"id":"i1","title":"Login A","category":"LOGIN"},{"id":"i2","title":"Note","category":"NOTE"}]`), nil
		}
		return nil, fmt.Errorf("unexpected args %v", args)
	}
	driver := &OnePasswordCLIDriver{SearchDirs: []string{writeFakeOpBinary(t)}, Run: runner}
	client, err := driver.Factory()(context.Background(), "ops_fake-driver-token")
	if err != nil {
		t.Fatal(err)
	}

	vaults, err := client.ListVaults(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(vaults) != 2 || vaults[0] != (OnePasswordVault{ID: "v1", Title: "Shared with OpenBot"}) || vaults[1].Title != "Titled" {
		t.Fatalf("vaults = %+v", vaults)
	}
	items, err := client.ListItems(context.Background(), "v1")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Category != "LOGIN" {
		t.Fatalf("items = %+v", items)
	}
	if versionCalls.Load() != 1 {
		t.Fatalf("--version calls = %d, want 1 (resolved once)", versionCalls.Load())
	}
	tokenEntries, connectHost := 0, false
	for _, entry := range sawEnv {
		if strings.HasPrefix(entry, "OP_SERVICE_ACCOUNT_TOKEN=") {
			tokenEntries++
			if entry != "OP_SERVICE_ACCOUNT_TOKEN=ops_fake-driver-token" {
				t.Fatalf("env token entry = %q", entry)
			}
		}
		if strings.HasPrefix(entry, "OP_CONNECT_HOST=") {
			connectHost = true
		}
	}
	if tokenEntries != 1 {
		t.Fatalf("OP_SERVICE_ACCOUNT_TOKEN entries = %d, want exactly 1", tokenEntries)
	}
	if connectHost {
		t.Fatal("inherited OP_CONNECT_HOST leaked into the CLI env")
	}
	if len(sawArgs) != 3 {
		t.Fatalf("runner saw %d calls, want version+vaults+items", len(sawArgs))
	}
}

// TestOnePasswordCLIDriverFailureRedaction: the last stderr
// line becomes the detail with the token scrubbed; forbidden
// detection rides along.
func TestOnePasswordCLIDriverFailureRedaction(t *testing.T) {
	runner := func(_ context.Context, _ string, args []string, _ []string) ([]byte, error) {
		if len(args) == 1 && args[0] == "--version" {
			return []byte("2.24.0\n"), nil
		}
		return nil, &OnePasswordCLIError{
			Detail:    "some noise\n[403] Forbidden: token ops_FAKELEAK was rejected",
			Forbidden: true,
		}
	}
	driver := &OnePasswordCLIDriver{SearchDirs: []string{writeFakeOpBinary(t)}, Run: runner}
	client, err := driver.Factory()(context.Background(), "ops_FAKELEAK")
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListVaults(context.Background())
	var cliErr *OnePasswordCLIError
	if !errors.As(err, &cliErr) {
		t.Fatalf("err = %v, want *OnePasswordCLIError", err)
	}
	if !cliErr.Forbidden {
		t.Fatal("Forbidden = false, want true")
	}
	if cliErr.Detail != "[403] Forbidden: token [redacted] was rejected" {
		t.Fatalf("detail = %q, want last line with token scrubbed", cliErr.Detail)
	}
	if strings.Contains(err.Error(), "ops_FAKELEAK") {
		t.Fatalf("err.Error() leaks the token: %q", err.Error())
	}
}

// TestOnePasswordCLIDriverAppUnreachableRetries: the Bun #run
// retry — 3 retries with backoff, then the typed error (the
// service maps it to the app-unreachable text).
func TestOnePasswordCLIDriverAppUnreachableRetries(t *testing.T) {
	var vaultCalls atomic.Int32
	runner := func(_ context.Context, _ string, args []string, _ []string) ([]byte, error) {
		if len(args) == 1 && args[0] == "--version" {
			return []byte("2.24.0\n"), nil
		}
		vaultCalls.Add(1)
		return nil, &OnePasswordCLIError{Detail: "cannot connect to 1Password app", AppUnreachable: true}
	}
	driver := &OnePasswordCLIDriver{SearchDirs: []string{writeFakeOpBinary(t)}, Run: runner}
	client, err := driver.Factory()(context.Background(), "ops_fake-token")
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListVaults(context.Background())
	var cliErr *OnePasswordCLIError
	if !errors.As(err, &cliErr) || !cliErr.AppUnreachable {
		t.Fatalf("err = %v, want app-unreachable *OnePasswordCLIError", err)
	}
	if got := vaultCalls.Load(); got != 4 {
		t.Fatalf("vault list attempts = %d, want 4 (1 + 3 retries)", got)
	}
}

// TestOnePasswordHTTPDriver: the Connect API producer against a
// local httptest server — Bearer auth, vault/item parsing, and
// status-coded errors that never carry the token.
func TestOnePasswordHTTPDriver(t *testing.T) {
	var lastAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/vaults/":
			fmt.Fprint(w, `[{"id":"v1","name":"Shared"},{"id":"v2","name":"Work"}]`)
		case r.URL.Path == "/v1/vaults/v1/items/":
			fmt.Fprint(w, `[{"id":"i1","title":"Login A","category":"LOGIN"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	driver := NewOnePasswordHTTPDriver(server.URL, server.Client())
	client, err := driver.Factory()(context.Background(), "ops_fake-http-token")
	if err != nil {
		t.Fatal(err)
	}
	vaults, err := client.ListVaults(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(vaults) != 2 || vaults[0].Title != "Shared" {
		t.Fatalf("vaults = %+v", vaults)
	}
	if lastAuth != "Bearer ops_fake-http-token" {
		t.Fatalf("Authorization = %q", lastAuth)
	}
	items, err := client.ListItems(context.Background(), "v1")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Title != "Login A" {
		t.Fatalf("items = %+v", items)
	}
}

func TestOnePasswordHTTPDriverErrors(t *testing.T) {
	for _, status := range []int{401, 403, 429, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				fmt.Fprint(w, `{"message":"ops_fake-http-token must never surface"}`)
			}))
			defer server.Close()
			driver := NewOnePasswordHTTPDriver(server.URL, server.Client())
			client, err := driver.Factory()(context.Background(), "ops_fake-http-token")
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.ListVaults(context.Background())
			var httpErr *OnePasswordHTTPError
			if !errors.As(err, &httpErr) || httpErr.StatusCode != status {
				t.Fatalf("err = %v, want *OnePasswordHTTPError{%d}", err, status)
			}
			if strings.Contains(err.Error(), "ops_fake-http-token") {
				t.Fatalf("err leaks the token: %q", err.Error())
			}
		})
	}
}
