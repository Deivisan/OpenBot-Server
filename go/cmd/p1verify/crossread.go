package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Fixture layout (see README.md). The fixture root holds the SQLite
// database, the obk1 key file, the sealed JSON stores under stores/ and a
// manifest describing the expected content:
//
//	<fixture>/
//	  openbot.db            SQLite projections database (Bun-written or Go-written)
//	  secret-storage.key    obk1 file key (base64 of 32 bytes + "\n", 0600)
//	  stores/*.json         JSON stores; sealed values are base64 obk1 envelopes
//	  manifest.json         expected content (see fixtureManifest)

const (
	manifestName = "manifest.json"
	storesDir    = "stores"
	probeStore   = "stores/p1-probe.json"
	probeTable   = "p1_probe"
)

// fixtureManifest is the machine-readable description of a fixture. The
// "sealed" section maps a store file to dot-paths inside it and the
// plaintext each sealed value must decrypt to — that is the content proof,
// beyond "it decrypts".
type fixtureManifest struct {
	Format    string                       `json:"format"` // "openbot-p1-fixture"
	Version   int                          `json:"version"`
	WrittenBy string                       `json:"writtenBy"` // "bun" | "go"
	CreatedAt string                       `json:"createdAt"` // RFC3339
	Files     []string                     `json:"files"`
	DB        *manifestDB                  `json:"db,omitempty"`
	Sealed    map[string]map[string]string `json:"sealed,omitempty"`
}

type manifestDB struct {
	UserVersion int            `json:"userVersion"`
	Tables      map[string]int `json:"tables"` // table -> row count
}

type checkResult struct {
	Name   string `json:"name"`
	Status string `json:"status"` // "pass" | "fail" | "warn"
	Detail string `json:"detail"`
}

type directionReport struct {
	Direction string        `json:"direction"` // "bun-to-go" | "go-to-bun"
	Fixture   string        `json:"fixture"`
	Checks    []checkResult `json:"checks"`
	Passed    bool          `json:"passed"`
}

type crossreadOptions struct {
	fixture         string
	out             string
	requireManifest bool
	force           bool
	jsonOut         bool
}

func runCrossreadCmd(args []string) error {
	fs := flag.NewFlagSet("crossread", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: p1verify crossread --fixture DIR --out DIR [--require-manifest] [--force] [--json]\n")
		fs.PrintDefaults()
	}
	opts := crossreadOptions{}
	fs.StringVar(&opts.fixture, "fixture", "", "Bun-written fixture directory (required)")
	fs.StringVar(&opts.out, "out", "", "directory to write the Go fixture into (required)")
	fs.BoolVar(&opts.requireManifest, "require-manifest", false, "fail when the Bun fixture has no manifest.json")
	fs.BoolVar(&opts.force, "force", false, "overwrite a non-empty --out directory")
	fs.BoolVar(&opts.jsonOut, "json", false, "print the reports as JSON")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil // usage already printed
		}
		return err
	}
	if strings.TrimSpace(opts.fixture) == "" {
		return fmt.Errorf("--fixture is required")
	}
	if strings.TrimSpace(opts.out) == "" {
		return fmt.Errorf("--out is required")
	}

	bun := checkBunFixture(opts.fixture, opts.requireManifest)
	goFix := writeGoFixture(opts.out, opts.force)

	if opts.jsonOut {
		data, err := json.MarshalIndent([]directionReport{bun, goFix}, "", "  ")
		if err != nil {
			return fmt.Errorf("encode reports: %w", err)
		}
		fmt.Println(string(data))
	} else {
		printReport(bun)
		printReport(goFix)
	}

	if !bun.Passed || !goFix.Passed {
		return fmt.Errorf("cross-read NOT proven: bun-to-go passed=%v, go-to-bun passed=%v (see checks above)", bun.Passed, goFix.Passed)
	}
	return nil
}

func printReport(r directionReport) {
	status := "PASS"
	if !r.Passed {
		status = "FAIL"
	}
	fmt.Printf("== %s (%s): %s ==\n", r.Direction, r.Fixture, status)
	for _, c := range r.Checks {
		fmt.Printf("  [%s] %s: %s\n", c.Status, c.Name, c.Detail)
	}
}

// checkBunFixture reads a Bun-written fixture with the Go store. It never
// invents fixture content: a missing directory, database or key file is a
// failure naming exactly what the orchestrator must provide.
func checkBunFixture(dir string, requireManifest bool) directionReport {
	report := directionReport{Direction: "bun-to-go", Fixture: dir, Passed: true}
	fail := func(name, detail string) {
		report.Checks = append(report.Checks, checkResult{name, "fail", detail})
		report.Passed = false
	}
	warn := func(name, detail string) {
		report.Checks = append(report.Checks, checkResult{name, "warn", detail})
	}
	pass := func(name, detail string) {
		report.Checks = append(report.Checks, checkResult{name, "pass", detail})
	}

	fi, err := os.Stat(dir)
	if err != nil {
		fail("fixture-dir", fmt.Sprintf("fixture directory %q does not exist (%v) — the orchestrator must provide a Bun-written fixture: copy a test userData dir (openbot.db, secret-storage.key, JSON stores) plus manifest.json; see README.md", dir, err))
		return report
	}
	if !fi.IsDir() {
		fail("fixture-dir", fmt.Sprintf("%q is not a directory", dir))
		return report
	}

	// SQLite: open read-only, refuse a newer schema, list every table and
	// prove each one reads (row counts).
	dbPath := store.DBPath(dir)
	if _, err := os.Stat(dbPath); err != nil {
		fail("bun-db", fmt.Sprintf("SQLite database not found at %q — the fixture must contain the Bun host's openbot.db (see README.md)", dbPath))
	} else {
		db, err := store.OpenReadOnly(dir)
		if err != nil {
			fail("bun-db", fmt.Sprintf("cannot open %q read-only: %v", dbPath, err))
		} else {
			defer db.Close()
			ctx := context.Background()
			version, verr := db.UserVersion(ctx)
			if verr != nil {
				fail("bun-db-version", fmt.Sprintf("cannot read user_version: %v", verr))
			} else if err := db.CheckSchemaVersion(ctx); err != nil {
				fail("bun-db-version", fmt.Sprintf("schema check failed (user_version %d): %v", version, err))
			} else {
				tables, terr := listTables(db, ctx)
				if terr != nil {
					fail("bun-db-tables", fmt.Sprintf("cannot list tables: %v", terr))
				} else if len(tables) == 0 {
					warn("bun-db-tables", fmt.Sprintf("database %q (user_version %d) has no tables — readable but empty; is this the Bun host's database?", dbPath, version))
				} else {
					counts := map[string]int{}
					bad := ""
					for _, table := range tables {
						n, err := countRows(db, ctx, table)
						if err != nil {
							bad = fmt.Sprintf("table %q unreadable: %v", table, err)
							break
						}
						counts[table] = n
					}
					if bad != "" {
						fail("bun-db-tables", bad)
					} else {
						pass("bun-db", fmt.Sprintf("%q readable: user_version %d, %d table(s) %s", dbPath, version, len(tables), formatCounts(counts)))
					}
				}
			}
		}
	}

	// obk1 key file: the same key the Bun host used to seal the stores.
	keyPath := store.KeyPath(dir)
	var cipher *store.Cipher
	if _, err := os.Stat(keyPath); err != nil {
		fail("bun-key", fmt.Sprintf("key file not found at %q — the fixture must contain the Bun host's secret-storage.key (same userData as openbot.db)", keyPath))
	} else if c, err := store.NewCipher(keyPath); err != nil {
		fail("bun-key", fmt.Sprintf("key file %q is not a valid obk1 key: %v", keyPath, err))
	} else {
		cipher = c
		pass("bun-key", fmt.Sprintf("key file %q loads (32-byte file key)", keyPath))
	}

	// Sealed JSON stores: every *.json under the fixture (except the
	// manifest) is scanned for base64 obk1 envelopes and each one is
	// decrypted with the fixture key.
	decrypted := map[string]map[string]string{} // file -> dot-path -> plaintext
	storeFiles, err := findJSONStores(dir)
	if err != nil {
		fail("bun-stores", fmt.Sprintf("cannot scan fixture for JSON stores: %v", err))
	} else if len(storeFiles) == 0 {
		warn("bun-stores", "no *.json store files found in the fixture — nothing sealed to verify")
	} else if cipher == nil {
		fail("bun-stores", "cannot verify sealed values: no valid key file (see bun-key)")
	} else {
		total, okCount, bad := 0, 0, ""
		for _, file := range storeFiles {
			var value any
			if err := store.ReadJSON(file, &value); err != nil {
				bad = fmt.Sprintf("store %q unreadable: %v", file, err)
				break
			}
			rel, _ := filepath.Rel(dir, file)
			found := []sealedValue{}
			findSealed(value, "", &found)
			decrypted[rel] = map[string]string{}
			for _, sealed := range found {
				total++
				plain, err := cipher.Open(sealed.Raw)
				if err != nil {
					bad = fmt.Sprintf("store %q value at %q does not decrypt with the fixture key: %v", rel, sealed.Path, err)
					break
				}
				decrypted[rel][sealed.Path] = plain
				okCount++
			}
			if bad != "" {
				break
			}
		}
		if bad != "" {
			fail("bun-stores", bad)
		} else {
			pass("bun-stores", fmt.Sprintf("%d store file(s), %d sealed value(s) decrypted with the fixture key", len(storeFiles), okCount))
		}
	}

	// Manifest: when present, the decrypted values must match the expected
	// plaintexts — the content proof, beyond "it decrypts".
	manifestPath := filepath.Join(dir, manifestName)
	manifestData, err := os.ReadFile(manifestPath)
	if err != nil {
		if requireManifest {
			fail("bun-manifest", fmt.Sprintf("manifest.json not found at %q (--require-manifest is set) — the fixture must describe its expected content; see README.md", manifestPath))
		} else {
			warn("bun-manifest", fmt.Sprintf("no manifest.json at %q — sealed values were proven decryptable but not compared against expected plaintexts (pass --require-manifest to enforce)", manifestPath))
		}
	} else {
		var manifest fixtureManifest
		if err := json.Unmarshal(manifestData, &manifest); err != nil {
			fail("bun-manifest", fmt.Sprintf("manifest.json at %q does not parse: %v", manifestPath, err))
		} else if len(manifest.Sealed) == 0 {
			warn("bun-manifest", "manifest.json has no sealed expectations — nothing to compare")
		} else {
			mismatch := ""
			checked := 0
			for file, expected := range manifest.Sealed {
				got, ok := decrypted[file]
				if !ok {
					mismatch = fmt.Sprintf("manifest expects sealed values in %q but no such store was verified", file)
					break
				}
				for path, want := range expected {
					checked++
					if got[path] != want {
						mismatch = fmt.Sprintf("manifest mismatch in %q at %q: decrypted value does not equal the expected plaintext", file, path)
						break
					}
				}
				if mismatch != "" {
					break
				}
			}
			if mismatch != "" {
				fail("bun-manifest", mismatch)
			} else {
				pass("bun-manifest", fmt.Sprintf("%d expected sealed value(s) match the decrypted content", checked))
			}
		}
	}

	return report
}

// writeGoFixture writes a Go fixture for the Bun host to read: a fresh test
// key, a sealed probe JSON store, a SQLite database with a probe table and
// a manifest describing the expected content. The values are obviously
// fake test values, never real secrets.
func writeGoFixture(outDir string, force bool) directionReport {
	report := directionReport{Direction: "go-to-bun", Fixture: outDir, Passed: true}
	fail := func(name, detail string) {
		report.Checks = append(report.Checks, checkResult{name, "fail", detail})
		report.Passed = false
	}
	pass := func(name, detail string) {
		report.Checks = append(report.Checks, checkResult{name, "pass", detail})
	}

	if fi, err := os.Stat(outDir); err == nil && fi.IsDir() {
		entries, _ := os.ReadDir(outDir)
		if len(entries) > 0 && !force {
			fail("go-out", fmt.Sprintf("output directory %q is not empty — refusing to overwrite (pass --force to replace it)", outDir))
			return report
		}
	}
	if err := os.MkdirAll(filepath.Join(outDir, storesDir), 0o755); err != nil {
		fail("go-out", fmt.Sprintf("cannot create %q: %v", outDir, err))
		return report
	}

	// Fresh test key (0600, created atomically by the store).
	cipher, err := store.EnsureCipher(store.KeyPath(outDir))
	if err != nil {
		fail("go-key", fmt.Sprintf("cannot create key file in %q: %v", outDir, err))
		return report
	}
	pass("go-key", fmt.Sprintf("fresh test key written to %q (0600)", store.KeyPath(outDir)))

	// Sealed probe store with known test plaintexts.
	probePlain := map[string]string{
		"probe.apiKey": "p1-probe-api-key-001",
		"probe.token":  "p1-probe-token-002",
		"probe.secret": "p1-probe-secret-003",
	}
	probeDoc := map[string]any{"probe": map[string]any{}, "note": "p1-verify probe fixture — test values only, not real secrets"}
	probeSection := probeDoc["probe"].(map[string]any)
	for path, plain := range probePlain {
		sealed, err := cipher.Seal(plain)
		if err != nil {
			fail("go-store", fmt.Sprintf("cannot seal probe value at %q: %v", path, err))
			return report
		}
		probeSection[strings.TrimPrefix(path, "probe.")] = sealed
	}
	probePath := filepath.Join(outDir, probeStore)
	if err := store.WriteJSONAtomic(probePath, probeDoc, 0o600); err != nil {
		fail("go-store", fmt.Sprintf("cannot write %q: %v", probePath, err))
		return report
	}
	pass("go-store", fmt.Sprintf("sealed probe store written to %q (3 sealed test values)", probePath))

	// SQLite database with a probe table the Bun side can query.
	db, err := store.Open(outDir)
	if err != nil {
		fail("go-db", fmt.Sprintf("cannot create database in %q: %v", outDir, err))
		return report
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.CheckSchemaVersion(ctx); err != nil {
		fail("go-db", fmt.Sprintf("cannot stamp schema version: %v", err))
		return report
	}
	if _, err := db.Exec(ctx, "CREATE TABLE IF NOT EXISTS "+probeTable+" (key TEXT PRIMARY KEY, value TEXT NOT NULL, created_at TEXT NOT NULL)"); err != nil {
		fail("go-db", fmt.Sprintf("cannot create probe table: %v", err))
		return report
	}
	if _, err := db.Exec(ctx, "INSERT OR REPLACE INTO "+probeTable+" (key, value, created_at) VALUES (?, ?, ?)",
		"p1-probe", "openbot-p1-fixture/go", time.Now().UTC().Format(time.RFC3339)); err != nil {
		fail("go-db", fmt.Sprintf("cannot write probe row: %v", err))
		return report
	}
	version, _ := db.UserVersion(ctx)
	pass("go-db", fmt.Sprintf("database %q written: user_version %d, probe table %q with 1 row", store.DBPath(outDir), version, probeTable))

	// Manifest: everything the Bun side needs to verify the fixture.
	manifest := fixtureManifest{
		Format:    "openbot-p1-fixture",
		Version:   1,
		WrittenBy: "go",
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		Files:     []string{store.DBFileName, store.KeyFileName, probeStore, manifestName},
		DB:        &manifestDB{UserVersion: store.SchemaVersion, Tables: map[string]int{probeTable: 1}},
		Sealed:    map[string]map[string]string{probeStore: probePlain},
	}
	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		fail("go-manifest", fmt.Sprintf("cannot encode manifest: %v", err))
		return report
	}
	manifestPath := filepath.Join(outDir, manifestName)
	if err := os.WriteFile(manifestPath, append(manifestData, '\n'), 0o644); err != nil {
		fail("go-manifest", fmt.Sprintf("cannot write %q: %v", manifestPath, err))
		return report
	}
	pass("go-manifest", fmt.Sprintf("manifest written to %q (expected sealed values listed for the Bun side to compare)", manifestPath))

	return report
}

// sealedValue is one base64 obk1 envelope found inside a JSON store.
type sealedValue struct {
	Path string // dot-path inside the JSON document
	Raw  string // the base64 envelope as stored
}

// decodeSealed reports whether s is a base64 obk1 envelope. A real envelope
// is magic + IV + tag + ciphertext (see store.Open); a bare "obk1" magic
// with no IV/tag is not an envelope.
func decodeSealed(s string) ([]byte, bool) {
	blob, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(blob) < len(store.Magic)+store.IVBytes+store.TagBytes {
		return nil, false
	}
	if string(blob[:len(store.Magic)]) != string(store.Magic) {
		return nil, false
	}
	return blob, true
}

// findSealed walks a decoded JSON value and collects every sealed string,
// with its dot-path (map keys joined by ".", array indices as numbers).
func findSealed(v any, prefix string, out *[]sealedValue) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			findSealed(child, joinPath(prefix, k), out)
		}
	case []any:
		for i, child := range t {
			findSealed(child, joinPath(prefix, strconv.Itoa(i)), out)
		}
	case string:
		if _, ok := decodeSealed(t); ok {
			*out = append(*out, sealedValue{Path: prefix, Raw: t})
		}
	}
}

func joinPath(prefix, seg string) string {
	if prefix == "" {
		return seg
	}
	return prefix + "." + seg
}

// lookupPath resolves a dot-path inside a decoded JSON value (map keys and
// numeric array indices). It is used to compare decrypted values against
// the manifest expectations.
func lookupPath(v any, path string) (any, bool) {
	if path == "" {
		return v, true
	}
	cur := v
	for _, seg := range strings.Split(path, ".") {
		switch t := cur.(type) {
		case map[string]any:
			child, ok := t[seg]
			if !ok {
				return nil, false
			}
			cur = child
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(t) {
				return nil, false
			}
			cur = t[i]
		default:
			return nil, false
		}
	}
	return cur, true
}

// findJSONStores returns every *.json file under dir (recursive), except
// the manifest itself.
func findJSONStores(dir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if filepath.Ext(path) != ".json" {
			return nil
		}
		if filepath.Base(path) == manifestName && filepath.Dir(path) == dir {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

func listTables(db *store.DB, ctx context.Context) ([]string, error) {
	rows, err := db.Query(ctx, "SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		return nil, err
	}
	tables := make([]string, 0, len(rows))
	for _, row := range rows {
		if name, ok := row["name"].(string); ok {
			tables = append(tables, name)
		}
	}
	return tables, nil
}

func countRows(db *store.DB, ctx context.Context, table string) (int, error) {
	quoted := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
	rows, err := db.Query(ctx, "SELECT COUNT(*) AS n FROM "+quoted)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	switch v := rows[0]["n"].(type) {
	case int64:
		return int(v), nil
	case float64:
		return int(v), nil
	default:
		return 0, fmt.Errorf("unexpected COUNT(*) type %T", rows[0]["n"])
	}
}

func formatCounts(counts map[string]int) string {
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, fmt.Sprintf("%s=%d", name, counts[name]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}
