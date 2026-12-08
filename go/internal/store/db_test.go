package store

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDBPath(t *testing.T) {
	root := t.TempDir()

	// Empty userData dir: direct path (to be created).
	if got := DBPath(root); got != filepath.Join(root, DBFileName) {
		t.Fatalf("DBPath(empty) = %q", got)
	}
	// userData is a file: it IS the database.
	dbFile := filepath.Join(root, "custom.db")
	if err := os.WriteFile(dbFile, nil, 0o644); err != nil {
		t.Fatalf("write custom.db: %v", err)
	}
	if got := DBPath(dbFile); got != dbFile {
		t.Fatalf("DBPath(file) = %q, want %q", got, dbFile)
	}
	// Direct openbot.db exists: direct wins.
	direct := filepath.Join(root, DBFileName)
	if err := os.WriteFile(direct, nil, 0o644); err != nil {
		t.Fatalf("write direct: %v", err)
	}
	if got := DBPath(root); got != direct {
		t.Fatalf("DBPath(direct) = %q, want %q", got, direct)
	}
	// Only the nested .config/OpenBot/openbot.db exists: nested wins.
	nestedRoot := t.TempDir()
	nested := filepath.Join(nestedRoot, ".config", "OpenBot", DBFileName)
	if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if err := os.WriteFile(nested, nil, 0o644); err != nil {
		t.Fatalf("write nested: %v", err)
	}
	if got := DBPath(nestedRoot); got != nested {
		t.Fatalf("DBPath(nested) = %q, want %q", got, nested)
	}
}

func TestOpenQueryWrite(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	if db.Path != filepath.Join(dir, DBFileName) {
		t.Fatalf("Path = %q", db.Path)
	}

	// Fresh DB: user_version 0; CheckSchemaVersion stamps 1.
	if v, err := db.UserVersion(ctx); err != nil || v != 0 {
		t.Fatalf("UserVersion fresh = %d, err %v", v, err)
	}
	if err := db.CheckSchemaVersion(ctx); err != nil {
		t.Fatalf("CheckSchemaVersion: %v", err)
	}
	if v, err := db.UserVersion(ctx); err != nil || v != SchemaVersion {
		t.Fatalf("UserVersion after stamp = %d, err %v", v, err)
	}

	if _, err := db.Exec(ctx, `CREATE TABLE t (
		id INTEGER PRIMARY KEY, name TEXT, score REAL, data BLOB, note TEXT
	)`); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO t (id, name, score, data, note)
		VALUES (1, 'alpha', 1.5, x'000102', NULL), (2, 'beta', NULL, NULL, 'n')`); err != nil {
		t.Fatalf("INSERT: %v", err)
	}
	exists, err := db.TableExists(ctx, "t")
	if err != nil || !exists {
		t.Fatalf("TableExists(t) = %v, err %v", exists, err)
	}
	exists, err = db.TableExists(ctx, "nope")
	if err != nil || exists {
		t.Fatalf("TableExists(nope) = %v, err %v", exists, err)
	}

	rows, err := db.Query(ctx, "SELECT id, name, score, data, note FROM t ORDER BY id")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("Query returned %d rows, want 2", len(rows))
	}
	r1 := rows[0]
	if r1["id"] != int64(1) {
		t.Fatalf("id = %v (%T), want int64 1", r1["id"], r1["id"])
	}
	if r1["name"] != "alpha" {
		t.Fatalf("name = %v, want alpha", r1["name"])
	}
	if r1["score"] != 1.5 {
		t.Fatalf("score = %v, want 1.5", r1["score"])
	}
	if r1["data"] != base64.StdEncoding.EncodeToString([]byte{0x00, 0x01, 0x02}) {
		t.Fatalf("data = %v, want base64 of 000102", r1["data"])
	}
	if r1["note"] != nil {
		t.Fatalf("note = %v, want nil", r1["note"])
	}
	if rows[1]["score"] != nil || rows[1]["data"] != nil {
		t.Fatalf("row 2 NULLs not nil: %v", rows[1])
	}

	// Second Open on the same dir reuses the file; data survives.
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	db2, err := Open(dir)
	if err != nil {
		t.Fatalf("re-Open: %v", err)
	}
	defer db2.Close()
	rows, err = db2.Query(ctx, "SELECT COUNT(*) AS n FROM t")
	if err != nil {
		t.Fatalf("Query after reopen: %v", err)
	}
	if rows[0]["n"] != int64(2) {
		t.Fatalf("COUNT after reopen = %v, want 2", rows[0]["n"])
	}
}

func TestSchemaVersionRefusal(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(ctx, "PRAGMA user_version = 2"); err != nil {
		t.Fatalf("stamp 2: %v", err)
	}
	if err := db.CheckSchemaVersion(ctx); err == nil {
		t.Fatalf("CheckSchemaVersion(schema 2) succeeded, want ErrNewerSchema")
	} else if !strings.Contains(err.Error(), "newer") {
		t.Fatalf("CheckSchemaVersion(schema 2) = %v, want newer-schema error", err)
	}
}

func TestOpenReadOnly(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	// Missing DB: read-only open errors.
	if _, err := OpenReadOnly(dir); err == nil {
		t.Fatalf("OpenReadOnly(missing) succeeded, want error")
	}
	db, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := db.Exec(ctx, "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)"); err != nil {
		t.Fatalf("CREATE: %v", err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO t VALUES (1, 'x')"); err != nil {
		t.Fatalf("INSERT: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer ro.Close()
	rows, err := ro.Query(ctx, "SELECT v FROM t")
	if err != nil {
		t.Fatalf("read-only Query: %v", err)
	}
	if rows[0]["v"] != "x" {
		t.Fatalf("read-only Query = %v", rows[0])
	}
	if _, err := ro.Exec(ctx, "INSERT INTO t VALUES (2, 'y')"); err == nil {
		t.Fatalf("read-only Exec succeeded, want error")
	}
}

func TestUserDataDir(t *testing.T) {
	t.Setenv("OPENBOT_HEADLESS_USER_DATA", "/tmp/fake-userdata")
	if got := UserDataDir(); got != "/tmp/fake-userdata" {
		t.Fatalf("UserDataDir(env) = %q", got)
	}
	t.Setenv("OPENBOT_HEADLESS_USER_DATA", "")
	if got := UserDataDir(); !strings.HasSuffix(got, filepath.Join(".config", "openbot-headless-test")) {
		t.Fatalf("UserDataDir(default) = %q", got)
	}
}
