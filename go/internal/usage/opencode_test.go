package usage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Hermetic tests for the OpenCode Go reader (lane usage3):
// credentials resolve from temp homes (auth.json / opencode.db),
// an injected env map and httptest servers only. No real
// userData, no real keys, no external network.

const usageTestBody = `{"usage":{"rolling":{"percent":42,"resetsAt":"2026-12-09T16:00:00Z"},"weekly":{"percent":10,"resetsAt":"2026-12-12T00:00:00Z"},"monthly":{"percent":80,"resetsAt":"2027-01-01T00:00:00Z"}}}`

func usageTestEnv(values map[string]string) Env {
	return func(key string) string { return values[key] }
}

func usageTestDataDir(t *testing.T, home string) string {
	t.Helper()
	dir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func usageWriteAuth(t *testing.T, home, authJSON string) {
	t.Helper()
	if authJSON == "" {
		return
	}
	dir := usageTestDataDir(t, home)
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(authJSON), 0o644); err != nil {
		t.Fatal(err)
	}
}

type usageDBRow struct {
	id          int64
	integration string
	active      int64
	created     int64
	value       string
}

func usageWriteDB(t *testing.T, home string, rows []usageDBRow) {
	t.Helper()
	path := filepath.Join(usageTestDataDir(t, home), "opencode.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE credential (
		id INTEGER PRIMARY KEY, integration_id TEXT, active INTEGER,
		time_created INTEGER, value TEXT)`); err != nil {
		t.Fatal(err)
	}
	stmt, err := db.Prepare(`INSERT INTO credential (id, integration_id, active, time_created, value)
		VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	for _, row := range rows {
		if _, err := stmt.Exec(row.id, row.integration, row.active, row.created, row.value); err != nil {
			t.Fatal(err)
		}
	}
}

type usageRequests struct {
	mu   sync.Mutex
	auth []string
	org  []string
}

func (r *usageRequests) record(req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.auth = append(r.auth, req.Header.Get("Authorization"))
	r.org = append(r.org, req.Header.Get("x-opencode-org-id"))
}

func (r *usageRequests) snapshot() (auth, org []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.auth...), append([]string(nil), r.org...)
}

func usageNewServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *usageRequests) {
	t.Helper()
	rec := &usageRequests{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rec.record(req)
		handler(w, req)
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func usageTokens(credentials []Credential) []string {
	tokens := make([]string, 0, len(credentials))
	for _, credential := range credentials {
		tokens = append(tokens, credential.Token)
	}
	return tokens
}

func usageEqualStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestSnapshotFallsThrough401ToNextCredential200(t *testing.T) {
	home := t.TempDir()
	usageWriteAuth(t, home, `{
		"opencode-go": {"type": "api", "key": "go-key"},
		"opencode": {"type": "api", "key": "console-key", "metadata": {"server": "https://opencode.ai/console"}}
	}`)
	srv, rec := usageNewServer(t, func(w http.ResponseWriter, req *http.Request) {
		switch req.Header.Get("Authorization") {
		case "Bearer go-key":
			w.WriteHeader(http.StatusUnauthorized)
		case "Bearer console-key":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, usageTestBody)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	reader := NewReader(Options{
		Env:      usageTestEnv(nil),
		Home:     home,
		UsageURL: srv.URL,
	})
	usageResult, err := reader.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot error: %v", err)
	}
	if got, want := rec.snapshotAuths(t), []string{"Bearer go-key", "Bearer console-key"}; !usageEqualStrings(got, want) {
		t.Fatalf("attempted auths = %v, want %v", got, want)
	}
	if len(usageResult.Limits) != 1 {
		t.Fatalf("limits = %+v, want exactly one limit", usageResult.Limits)
	}
	limit := usageResult.Limits[0]
	if limit.ID != ProviderOpenCode || limit.ReadFailed {
		t.Fatalf("limit = %+v, want an opencode reading", limit)
	}
	if limit.Primary == nil || limit.Primary.UsedPercent != 42 ||
		limit.Primary.WindowDurationMins == nil || *limit.Primary.WindowDurationMins != 300 {
		t.Fatalf("primary = %+v, want rolling 42%%/300m", limit.Primary)
	}
	// Binding window: monthly (80) beats weekly (10); weekly rides tertiary.
	if limit.Secondary == nil || limit.Secondary.UsedPercent != 80 ||
		limit.Secondary.WindowDurationMins == nil || *limit.Secondary.WindowDurationMins != 43200 {
		t.Fatalf("secondary = %+v, want monthly 80%%/43200m", limit.Secondary)
	}
	if limit.Tertiary == nil || limit.Tertiary.UsedPercent != 10 {
		t.Fatalf("tertiary = %+v, want weekly 10%%", limit.Tertiary)
	}
}

func (r *usageRequests) snapshotAuths(t *testing.T) []string {
	t.Helper()
	auth, org := r.snapshot()
	if len(org) != len(auth) {
		t.Fatalf("recorded org headers misaligned")
	}
	for _, workspace := range org {
		if workspace != "" {
			t.Fatalf("unexpected workspace header %q for key credentials", workspace)
		}
	}
	return auth
}

func TestSnapshotAllRejectedReadFailed(t *testing.T) {
	home := t.TempDir()
	srv, _ := usageNewServer(t, func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	reader := NewReader(Options{
		Env:      usageTestEnv(map[string]string{"OPENCODE_API_KEY": "bad-key"}),
		Home:     home,
		UsageURL: srv.URL,
	})
	usageResult, err := reader.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot error: %v", err)
	}
	if len(usageResult.Limits) != 1 {
		t.Fatalf("limits = %+v, want one readFailed row", usageResult.Limits)
	}
	row := usageResult.Limits[0]
	if row.ID != ProviderOpenCode || !row.ReadFailed || row.ReadFailedReason != nil ||
		row.Primary != nil || row.Secondary != nil || row.Tertiary != nil {
		t.Fatalf("row = %+v, want {id:opencode primary:null secondary:null readFailed:true}", row)
	}
	raw, marshalErr := json.Marshal(usageResult)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if strings.Contains(string(raw), "bad-key") {
		t.Fatalf("snapshot leaked the token: %s", raw)
	}
}

func TestSnapshotTimeoutReadFailed(t *testing.T) {
	home := t.TempDir()
	srv, _ := usageNewServer(t, func(w http.ResponseWriter, req *http.Request) {
		select {
		case <-req.Context().Done():
		case <-time.After(2 * time.Second):
			fmt.Fprint(w, usageTestBody)
		}
	})
	reader := NewReader(Options{
		Env:      usageTestEnv(map[string]string{"OPENCODE_API_KEY": "slow-key"}),
		Home:     home,
		UsageURL: srv.URL,
		Timeout:  25 * time.Millisecond,
	})
	usageResult, err := reader.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot error: %v", err)
	}
	if len(usageResult.Limits) != 1 || !usageResult.Limits[0].ReadFailed {
		t.Fatalf("limits = %+v, want one readFailed row", usageResult.Limits)
	}
}

func TestSnapshotTerminalFailures(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantFailed bool
	}{
		{name: "http 500", status: 500, body: `{}`, wantFailed: true},
		{name: "http 429", status: 429, body: `{}`, wantFailed: true},
		{name: "invalid json", status: 200, body: `not json`, wantFailed: true},
		{name: "trailing json value", status: 200, body: `{} {}`, wantFailed: true},
		{name: "empty usage object", status: 200, body: `{"usage":{}}`, wantFailed: false},
		{name: "no usage key", status: 200, body: `{}`, wantFailed: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			srv, _ := usageNewServer(t, func(w http.ResponseWriter, req *http.Request) {
				w.WriteHeader(tt.status)
				fmt.Fprint(w, tt.body)
			})
			reader := NewReader(Options{
				Env:      usageTestEnv(map[string]string{"OPENCODE_API_KEY": "k"}),
				Home:     home,
				UsageURL: srv.URL,
			})
			usageResult, err := reader.Snapshot(context.Background())
			if err != nil {
				t.Fatalf("Snapshot error: %v", err)
			}
			if tt.wantFailed {
				if len(usageResult.Limits) != 1 || !usageResult.Limits[0].ReadFailed {
					t.Fatalf("limits = %+v, want one readFailed row", usageResult.Limits)
				}
				return
			}
			if usageResult.Limits == nil || len(usageResult.Limits) != 0 {
				t.Fatalf("limits = %+v, want honest empty snapshot", usageResult.Limits)
			}
		})
	}
}

func TestSnapshotNoCredentialsNoHTTP(t *testing.T) {
	home := t.TempDir()
	srv, rec := usageNewServer(t, func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprint(w, usageTestBody)
	})
	reader := NewReader(Options{
		Env:      usageTestEnv(nil),
		Home:     home,
		UsageURL: srv.URL,
	})
	usageResult, err := reader.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot error: %v", err)
	}
	if usageResult.Limits == nil || len(usageResult.Limits) != 0 {
		t.Fatalf("limits = %+v, want honest empty snapshot", usageResult.Limits)
	}
	if auth, _ := rec.snapshot(); len(auth) != 0 {
		t.Fatalf("server saw %d requests without credentials", len(auth))
	}
}

func TestSnapshotExplicitAPIKeyIsSoleCredential(t *testing.T) {
	home := t.TempDir()
	usageWriteAuth(t, home, `{"opencode-go": {"type": "api", "key": "file-key"}}`)
	srv, rec := usageNewServer(t, func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	reader := NewReader(Options{
		APIKey:   "explicit-key",
		Env:      usageTestEnv(map[string]string{"OPENCODE_API_KEY": "env-key"}),
		Home:     home,
		UsageURL: srv.URL,
	})
	usageResult, err := reader.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot error: %v", err)
	}
	auth, _ := rec.snapshot()
	if !usageEqualStrings(auth, []string{"Bearer explicit-key"}) {
		t.Fatalf("attempted auths = %v, want only the explicit key", auth)
	}
	if len(usageResult.Limits) != 1 || !usageResult.Limits[0].ReadFailed {
		t.Fatalf("limits = %+v, want one readFailed row", usageResult.Limits)
	}
}

func TestCredentialsPrecedenceWithDB(t *testing.T) {
	home := t.TempDir()
	usageWriteDB(t, home, []usageDBRow{
		{id: 1, integration: "opencode", active: 1, created: 100,
			value: `{"type":"key","key":"db-console","metadata":{"server":"https://opencode.ai/console"}}`},
		{id: 2, integration: "opencode-go", active: 1, created: 100,
			value: `{"type":"oauth","access":"db-go-oauth","expires":4102444800000,"metadata":{"server":"https://opencode.ai/console","orgID":"org-1"}}`},
	})
	usageWriteAuth(t, home, `{
		"opencode-go": {"type": "api", "key": "auth-go"},
		"opencode": {"type": "api", "key": "auth-console", "metadata": {"server": "https://opencode.ai/console/"}}
	}`)
	reader := NewReader(Options{
		Env:  usageTestEnv(map[string]string{"OPENCODE_API_KEY": "env-key"}),
		Home: home,
		Now:  func() time.Time { return time.Unix(1767225600, 0) },
	})
	credentials := reader.Credentials(context.Background())
	want := []string{"db-console", "db-go-oauth", "auth-go", "auth-console"}
	if got := usageTokens(credentials); !usageEqualStrings(got, want) {
		t.Fatalf("credentials = %v, want %v (DB console, DB go oauth, auth go, auth console)", got, want)
	}
	if credentials[1].Workspace != "org-1" {
		t.Fatalf("oauth workspace = %q, want org-1", credentials[1].Workspace)
	}
	for i, credential := range credentials {
		if i != 1 && credential.Workspace != "" {
			t.Fatalf("credential %d workspace = %q, want empty", i, credential.Workspace)
		}
	}
}

func TestStoredCredentialRules(t *testing.T) {
	fixedNow := func() time.Time { return time.Unix(1767225600, 0) } // 2026-01-01
	tests := []struct {
		name string
		rows []usageDBRow
		auth string
		want []string
	}{
		{
			name: "expired oauth skipped",
			rows: []usageDBRow{{id: 1, integration: "opencode-go", active: 1, created: 1,
				value: `{"type":"oauth","access":"expired","expires":1000,"metadata":{"server":"https://opencode.ai/console","orgID":"org-1"}}`}},
			auth: `{"opencode-go": {"type": "api", "key": "auth-go"}}`,
			want: []string{"auth-go"},
		},
		{
			name: "oauth without org skipped",
			rows: []usageDBRow{{id: 1, integration: "opencode-go", active: 1, created: 1,
				value: `{"type":"oauth","access":"no-org","expires":4102444800000,"metadata":{"server":"https://opencode.ai/console"}}`}},
			want: nil,
		},
		{
			name: "non-console db key skipped",
			rows: []usageDBRow{{id: 1, integration: "opencode", active: 1, created: 1,
				value: `{"type":"key","key":"db-other","metadata":{"server":"https://example.com/console"}}`}},
			want: nil,
		},
		{
			name: "newest row wins",
			rows: []usageDBRow{
				{id: 1, integration: "opencode-go", active: 1, created: 100,
					value: `{"type":"key","key":"old-key","metadata":{"server":"https://opencode.ai/console"}}`},
				{id: 2, integration: "opencode-go", active: 1, created: 200,
					value: `{"type":"key","key":"new-key","metadata":{"server":"https://opencode.ai/console"}}`},
			},
			want: []string{"new-key"},
		},
		{
			name: "blank db key skipped",
			rows: []usageDBRow{{id: 1, integration: "opencode-go", active: 1, created: 1,
				value: `{"type":"key","key":"   ","metadata":{"server":"https://opencode.ai/console"}}`}},
			auth: `{"opencode-go": {"type": "api", "key": "auth-go"}}`,
			want: []string{"auth-go"},
		},
		{
			name: "malformed stored value skipped",
			rows: []usageDBRow{{id: 1, integration: "opencode-go", active: 1, created: 1, value: `not json`}},
			auth: `{"opencode-go": {"type": "api", "key": "auth-go"}}`,
			want: []string{"auth-go"},
		},
		{
			name: "inactive row ignored",
			rows: []usageDBRow{{id: 1, integration: "opencode-go", active: 0, created: 1,
				value: `{"type":"key","key":"inactive-key","metadata":{"server":"https://opencode.ai/console"}}`}},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			usageWriteDB(t, home, tt.rows)
			usageWriteAuth(t, home, tt.auth)
			reader := NewReader(Options{
				Env:  usageTestEnv(nil),
				Home: home,
				Now:  fixedNow,
			})
			if got := usageTokens(reader.Credentials(context.Background())); !usageEqualStrings(got, tt.want) {
				t.Fatalf("credentials = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCredentialsAuthAndEnvRules(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		auth string
		rows []usageDBRow
		want []string
	}{
		{
			name: "env key trimmed",
			env:  map[string]string{"OPENCODE_API_KEY": "  env-key  "},
			want: []string{"env-key"},
		},
		{
			name: "non-console opencode auth key excluded",
			auth: `{"opencode": {"type": "api", "key": "other-server", "metadata": {"server": "https://example.com/console"}}}`,
			want: nil,
		},
		{
			name: "opencode auth key without metadata served",
			auth: `{"opencode": {"type": "api", "key": "console-key"}}`,
			want: []string{"console-key"},
		},
		{
			name: "non-api opencode-go entry falls back to env",
			env:  map[string]string{"OPENCODE_API_KEY": "env-key"},
			auth: `{"opencode-go": {"type": "oauth", "access": "ignored"}}`,
			want: []string{"env-key"},
		},
		{
			name: "blank auth go key shadows env",
			env:  map[string]string{"OPENCODE_API_KEY": "env-key"},
			auth: `{"opencode-go": {"type": "api", "key": "   "}}`,
			want: nil,
		},
		{
			name: "duplicate tokens deduplicated",
			auth: `{
				"opencode-go": {"type": "api", "key": "same-key"},
				"opencode": {"type": "api", "key": "same-key"}
			}`,
			want: []string{"same-key"},
		},
		{
			name: "invalid auth json yields env fallback",
			env:  map[string]string{"OPENCODE_API_KEY": "env-key"},
			auth: `{broken`,
			want: []string{"env-key"},
		},
		{
			name: "inline auth replaces file and db",
			env: map[string]string{
				"OPENCODE_AUTH_CONTENT": `{"opencode-go": {"type": "api", "key": "inline-key"}}`,
				"OPENCODE_API_KEY":      "env-key",
			},
			auth: `{"opencode-go": {"type": "api", "key": "file-key"}}`,
			rows: []usageDBRow{{id: 1, integration: "opencode-go", active: 1, created: 1,
				value: `{"type":"key","key":"db-key","metadata":{"server":"https://opencode.ai/console"}}`}},
			want: []string{"inline-key"},
		},
		{
			name: "memory db disables stored credentials",
			env:  map[string]string{"OPENCODE_DB": ":memory:", "OPENCODE_API_KEY": "env-key"},
			rows: []usageDBRow{{id: 1, integration: "opencode-go", active: 1, created: 1,
				value: `{"type":"key","key":"db-key","metadata":{"server":"https://opencode.ai/console"}}`}},
			want: []string{"env-key"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			if tt.rows != nil {
				usageWriteDB(t, home, tt.rows)
			}
			usageWriteAuth(t, home, tt.auth)
			reader := NewReader(Options{
				Env:  usageTestEnv(tt.env),
				Home: home,
			})
			if got := usageTokens(reader.Credentials(context.Background())); !usageEqualStrings(got, tt.want) {
				t.Fatalf("credentials = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDataDirectoryAndDatabasePath(t *testing.T) {
	home := "/home/tester"
	if got, want := OpenCodeDataDirectory(usageTestEnv(nil), home), filepath.Join(home, ".local", "share", "opencode"); got != want {
		t.Fatalf("data dir = %q, want %q", got, want)
	}
	xdgEnv := usageTestEnv(map[string]string{"XDG_DATA_HOME": " /xdg "})
	if got, want := OpenCodeDataDirectory(xdgEnv, home), filepath.Join("/xdg", "opencode"); got != want {
		t.Fatalf("xdg data dir = %q, want %q", got, want)
	}
	if path, ok := OpenCodeDatabasePath(usageTestEnv(nil), home); !ok ||
		path != filepath.Join(home, ".local", "share", "opencode", "opencode.db") {
		t.Fatalf("db path = %q,%v", path, ok)
	}
	if _, ok := OpenCodeDatabasePath(usageTestEnv(map[string]string{"OPENCODE_DB": ":memory:"}), home); ok {
		t.Fatalf(":memory: db must resolve to no database")
	}
	abs := filepath.Join(t.TempDir(), "custom.db")
	if path, ok := OpenCodeDatabasePath(usageTestEnv(map[string]string{"OPENCODE_DB": abs}), home); !ok || path != abs {
		t.Fatalf("absolute OPENCODE_DB = %q,%v, want %q", path, ok, abs)
	}
}

func TestRedaction(t *testing.T) {
	const secret = "super-secret-token-123"
	cred := Credential{Token: secret, Workspace: "org-x"}
	rendered := fmt.Sprintf("%v|%s|%#v|%+v|%s", cred, cred, cred, cred, []Credential{cred})
	if strings.Contains(rendered, secret) {
		t.Fatalf("redacted rendering leaked the token: %s", rendered)
	}

	home := t.TempDir()
	srv, _ := usageNewServer(t, func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprint(w, usageTestBody)
	})
	reader := NewReader(Options{
		Env:      usageTestEnv(map[string]string{"OPENCODE_API_KEY": secret}),
		Home:     home,
		UsageURL: srv.URL,
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := reader.Snapshot(ctx); err == nil {
		t.Fatalf("cancelled Snapshot must error")
	} else if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked the token: %v", err)
	}
}
