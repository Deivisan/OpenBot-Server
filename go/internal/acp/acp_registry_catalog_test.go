package acp

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --- catalog parsing ----------------------------------------------------------

func TestACPRegistryParseCatalogValidAndSkips(t *testing.T) {
	raw := `{"agents":[
		{"id":"demo-agent","name":"Demo","version":"1.2.3","description":"A demo agent",
		 "website":"https://example.com/demo","license":"MIT",
		 "distribution":{"npx":{"package":"@scope/demo@1.2.3"}}},
		{"id":"Bad_ID","name":"Bad","version":"1.0.0","description":"x","distribution":{}},
		{"id":"demo-agent","name":"Dupe","version":"9.9.9","description":"dup","distribution":{}},
		{"id":"uv-agent","name":"UV","version":"0.1.0","description":"uv one",
		 "distribution":{"uvx":{"package":"uvp@0.1.0"}}}
	]}`
	entries, err := ParseRegistryCatalog([]byte(raw))
	if err != nil {
		t.Fatalf("ParseRegistryCatalog: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2 (invalid id + dupe skipped): %+v", len(entries), entries)
	}
	if entries[0].ID != "demo-agent" || entries[0].Version != "1.2.3" {
		t.Fatalf("first entry = %+v, want demo-agent 1.2.3", entries[0])
	}
	if got := DistributionsFor(entries[0], "linux-x86_64"); len(got) != 1 || got[0] != RegistryDistributionNpx {
		t.Fatalf("distributions = %v, want [npx]", got)
	}
	if got := DistributionsFor(entries[1], "linux-x86_64"); len(got) != 1 || got[0] != RegistryDistributionUvx {
		t.Fatalf("distributions = %v, want [uvx]", got)
	}
}

func TestACPRegistryParseCatalogInvalidEnvelope(t *testing.T) {
	for name, raw := range map[string]string{
		"not json":   `nope`,
		"no agents":  `{"other":[]}`,
		"agents obj": `{"agents":{}}`,
	} {
		if _, err := ParseRegistryCatalog([]byte(raw)); !errors.Is(err, ErrRegistryInvalid) {
			t.Errorf("%s: err = %v, want ErrRegistryInvalid", name, err)
		}
	}
	// Over the 1000-entry raw cap the whole envelope is invalid.
	var b strings.Builder
	b.WriteString(`{"agents":[`)
	for i := 0; i <= registryCatalogMaxAgents; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"id":"a%d","name":"A","version":"1.0.0","description":"d","distribution":{}}`, i)
	}
	b.WriteString(`]}`)
	if _, err := ParseRegistryCatalog([]byte(b.String())); !errors.Is(err, ErrRegistryInvalid) {
		t.Fatalf("over-cap catalog err = %v, want ErrRegistryInvalid", err)
	}
}

func TestACPRegistryTargetMapping(t *testing.T) {
	cases := []struct{ goos, goarch, want string }{
		{"linux", "arm64", "linux-aarch64"},
		{"linux", "amd64", "linux-x86_64"},
		{"darwin", "arm64", "darwin-aarch64"},
		{"windows", "amd64", "windows-x86_64"},
		{"linux", "riscv64", "linux-riscv64"},
	}
	for _, tc := range cases {
		if got := RegistryTarget(tc.goos, tc.goarch); got != tc.want {
			t.Errorf("RegistryTarget(%q,%q) = %q, want %q", tc.goos, tc.goarch, got, tc.want)
		}
	}
}

func TestACPRegistryFilterAgents(t *testing.T) {
	entries := []RegistryAgent{
		{ID: "demo-agent", Name: "Demo", Description: "A demo agent"},
		{ID: "other", Name: "Other", Description: "unrelated"},
	}
	if got := FilterRegistryAgents(entries, " DEMO "); len(got) != 1 || got[0].ID != "demo-agent" {
		t.Fatalf("filter DEMO = %+v, want demo-agent only", got)
	}
	if got := FilterRegistryAgents(entries, ""); len(got) != 2 {
		t.Fatalf("filter empty = %d, want 2", len(got))
	}
	if got := FilterRegistryAgents(entries, "zzz"); len(got) != 0 {
		t.Fatalf("filter zzz = %d, want 0", len(got))
	}
}

// --- HTTP catalog (TLS test server, no real network) --------------------------

func TestACPRegistryHTTPCatalog(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/registry.json", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"agents":[{"id":"demo-agent","name":"Demo","version":"1.0.0","description":"d","distribution":{}}]}`))
	})
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) {
		w.Write(bytes.Repeat([]byte("x"), registryCatalogMaxBytes+1))
	})
	mux.HandleFunc("/missing", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()

	catalog := &HTTPCatalog{URL: srv.URL + "/registry.json", Client: srv.Client()}
	entries, err := catalog.Catalog(context.Background())
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if len(entries) != 1 || entries[0].ID != "demo-agent" {
		t.Fatalf("entries = %+v, want demo-agent", entries)
	}

	big := &HTTPCatalog{URL: srv.URL + "/big", Client: srv.Client()}
	if _, err := big.Catalog(context.Background()); !errors.Is(err, ErrRegistryInvalid) {
		t.Fatalf("oversize err = %v, want ErrRegistryInvalid", err)
	}
	missing := &HTTPCatalog{URL: srv.URL + "/missing", Client: srv.Client()}
	if _, err := missing.Catalog(context.Background()); !errors.Is(err, ErrRegistryUnavailable) {
		t.Fatalf("404 err = %v, want ErrRegistryUnavailable", err)
	}
	// Plain http final URL is refused even when the server answers.
	plain := httptest.NewServer(mux)
	defer plain.Close()
	httpCatalog := &HTTPCatalog{URL: plain.URL + "/registry.json", Client: plain.Client()}
	if _, err := httpCatalog.Catalog(context.Background()); !errors.Is(err, ErrRegistryUnavailable) {
		t.Fatalf("http err = %v, want ErrRegistryUnavailable", err)
	}
}

// --- installer: binary distributions ------------------------------------------

func registryZipBytes(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func registryBinaryAgent(archiveURL, sha string) RegistryAgent {
	return RegistryAgent{
		ID: "demo-agent", Name: "Demo", Version: "1.0.0", Description: "d",
		Distribution: RegistryDistributions{
			Binary: map[string]RegistryBinaryDistribution{
				"linux-x86_64": {Archive: archiveURL, Cmd: "bin/agent", SHA256: sha, Args: []string{"--serve"}},
			},
		},
	}
}

func TestACPRegistryPrepareBinaryZip(t *testing.T) {
	zipBytes := registryZipBytes(t, map[string]string{"bin/agent": "#!/bin/sh\necho demo\n"})
	sum := sha256.Sum256(zipBytes)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(zipBytes)
	}))
	defer srv.Close()

	installer := &RealRegistryInstaller{Client: srv.Client(), Target: "linux-x86_64"}
	agent := registryBinaryAgent(srv.URL+"/agent.zip", hex.EncodeToString(sum[:]))
	folder := t.TempDir()
	prepared, err := installer.Prepare(context.Background(), agent, RegistryDistributionBinary, folder)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	wantCommand := filepath.Join(folder, "runtime", "bin", "agent")
	// EvalSymlinks on macOS /tmp differs; compare suffix + content.
	if !strings.HasSuffix(prepared.Command, filepath.Join("runtime", "bin", "agent")) {
		t.Fatalf("command = %q, want .../runtime/bin/agent", prepared.Command)
	}
	content, err := os.ReadFile(wantCommand)
	if err != nil {
		t.Fatalf("read prepared (want path %s): %v", wantCommand, err)
	}
	if !strings.Contains(string(content), "echo demo") {
		t.Fatalf("prepared content = %q", content)
	}
	info, err := os.Stat(wantCommand)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("prepared mode = %v, want owner-exec", info.Mode())
	}
	if len(prepared.Args) != 1 || prepared.Args[0] != "--serve" {
		t.Fatalf("args = %v, want [--serve]", prepared.Args)
	}
	_ = prepared
	_ = wantCommand
}

func TestACPRegistryPrepareBinaryChecksumMismatch(t *testing.T) {
	zipBytes := registryZipBytes(t, map[string]string{"bin/agent": "x"})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(zipBytes)
	}))
	defer srv.Close()
	installer := &RealRegistryInstaller{Client: srv.Client(), Target: "linux-x86_64"}
	agent := registryBinaryAgent(srv.URL+"/agent.zip", strings.Repeat("0", 64))
	_, err := installer.Prepare(context.Background(), agent, RegistryDistributionBinary, t.TempDir())
	if !errors.Is(err, ErrNativeChecksum) {
		t.Fatalf("err = %v, want ErrNativeChecksum", err)
	}
}

func TestACPRegistryPrepareBinaryRejectsTraversal(t *testing.T) {
	zipBytes := registryZipBytes(t, map[string]string{"../evil": "x", "bin/agent": "x"})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(zipBytes)
	}))
	defer srv.Close()
	installer := &RealRegistryInstaller{Client: srv.Client(), Target: "linux-x86_64"}
	agent := registryBinaryAgent(srv.URL+"/agent.zip", "")
	_, err := installer.Prepare(context.Background(), agent, RegistryDistributionBinary, t.TempDir())
	if !errors.Is(err, ErrNativeArchiveInvalid) {
		t.Fatalf("err = %v, want ErrNativeArchiveInvalid", err)
	}
}

func TestACPRegistryPrepareTarRejectsSymlink(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "bin/agent", Mode: 0o755, Size: 1, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(buf.Bytes())
	}))
	defer srv.Close()
	installer := &RealRegistryInstaller{Client: srv.Client(), Target: "linux-x86_64"}
	agent := registryBinaryAgent(srv.URL+"/agent.tar.gz", "")
	_, err := installer.Prepare(context.Background(), agent, RegistryDistributionBinary, t.TempDir())
	if !errors.Is(err, ErrNativeArchiveInvalid) {
		t.Fatalf("err = %v, want ErrNativeArchiveInvalid", err)
	}
}

// --- installer: package distributions via fake runner -------------------------

type fakePackageRunner struct {
	run func(name string, args []string, dir string, env map[string]string) error
}

func (f fakePackageRunner) Run(ctx context.Context, name string, args []string, dir string, env map[string]string) error {
	return f.run(name, args, dir, env)
}

func TestACPRegistryPrepareNpxViaFakeRunner(t *testing.T) {
	runner := fakePackageRunner{run: func(name string, args []string, dir string, env map[string]string) error {
		if name != "npm" {
			return fmt.Errorf("tool = %s, want npm", name)
		}
		prefix := ""
		for i, arg := range args {
			if arg == "--prefix" && i+1 < len(args) {
				prefix = args[i+1]
			}
		}
		if prefix == "" {
			return errors.New("no --prefix")
		}
		manifestDir := filepath.Join(prefix, "node_modules", ".bin")
		if err := os.MkdirAll(manifestDir, 0o755); err != nil {
			return err
		}
		pkgDir := filepath.Join(prefix, "node_modules", "@scope", "demo")
		if err := os.MkdirAll(pkgDir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"bin":{"demo":"cli.js"}}`), 0o644); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(manifestDir, "demo"), []byte("#!/bin/sh\n"), 0o755)
	}}
	installer := &RealRegistryInstaller{Runner: runner, Target: "linux-x86_64"}
	agent := RegistryAgent{
		ID: "demo-agent", Name: "Demo", Version: "1.0.0", Description: "d",
		Distribution: RegistryDistributions{
			Npx: &RegistryPackageDistribution{Package: "@scope/demo@1.2.3"},
		},
	}
	prepared, err := installer.Prepare(context.Background(), agent, RegistryDistributionNpx, t.TempDir())
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if !strings.HasSuffix(prepared.Command, filepath.Join("node_modules", ".bin", "demo")) {
		t.Fatalf("command = %q, want .../node_modules/.bin/demo", prepared.Command)
	}
}

func TestACPRegistryPrepareUvxViaFakeRunner(t *testing.T) {
	runner := fakePackageRunner{run: func(name string, args []string, dir string, env map[string]string) error {
		if name != "uv" {
			return fmt.Errorf("tool = %s, want uv", name)
		}
		binDir := env["UV_TOOL_BIN_DIR"]
		if binDir == "" {
			return errors.New("no UV_TOOL_BIN_DIR")
		}
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			return err
		}
		// The pin must be rewritten @->== for uv.
		last := args[len(args)-1]
		if last != "uvp==0.1.0" {
			return fmt.Errorf("uv pin = %q, want uvp==0.1.0", last)
		}
		return os.WriteFile(filepath.Join(binDir, "uvp"), []byte("#!/bin/sh\n"), 0o755)
	}}
	installer := &RealRegistryInstaller{Runner: runner, Target: "linux-x86_64"}
	agent := RegistryAgent{
		ID: "uv-agent", Name: "UV", Version: "0.1.0", Description: "d",
		Distribution: RegistryDistributions{
			Uvx: &RegistryPackageDistribution{Package: "uvp@0.1.0"},
		},
	}
	prepared, err := installer.Prepare(context.Background(), agent, RegistryDistributionUvx, t.TempDir())
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if !strings.HasSuffix(prepared.Command, filepath.Join("bin", "uvp")) {
		t.Fatalf("command = %q, want .../bin/uvp", prepared.Command)
	}
}

func TestACPRegistryExecRunnerMissingTool(t *testing.T) {
	err := execRunner{}.Run(context.Background(), "openbot-no-such-tool-xyz", nil, t.TempDir(), nil)
	if !errors.Is(err, ErrRegistryPrerequisite) {
		t.Fatalf("err = %v, want ErrRegistryPrerequisite", err)
	}
}

func TestACPRegistrySafeRelativePath(t *testing.T) {
	for value, wantOK := range map[string]bool{
		"bin/agent":     true,
		"./bin/agent":   true,
		"../evil":       false,
		"/abs/path":     false,
		"a//b":          false,
		`a\b`:           false,
		"C:/win":        false,
		"a/./b":         false,
		"":              false,
		"agent\x00name": false,
	} {
		if _, ok := registrySafeRelativePath(value); ok != wantOK {
			t.Errorf("registrySafeRelativePath(%q) ok = %v, want %v", value, ok, wantOK)
		}
	}
}
