package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestJSONStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "openbot-provider-credentials-v1.json")

	// Missing file: ReadJSON returns the os error.
	var v map[string]string
	if err := ReadJSON(path, &v); err == nil {
		t.Fatalf("ReadJSON(missing) succeeded, want error")
	}

	orig := map[string]string{"provider": "opencode", "sealed": "b2JrMQ=="}
	if err := WriteJSONAtomic(path, orig, 0o600); err != nil {
		t.Fatalf("WriteJSONAtomic: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 0600", fi.Mode().Perm())
	}
	var got map[string]string
	if err := ReadJSON(path, &got); err != nil {
		t.Fatalf("ReadJSON: %v", err)
	}
	if got["provider"] != "opencode" || got["sealed"] != "b2JrMQ==" {
		t.Fatalf("round-trip = %v", got)
	}

	// Overwrite: atomic, no temp files left behind.
	orig["sealed"] = "b2JrMg=="
	if err := WriteJSONAtomic(path, orig, 0o644); err != nil {
		t.Fatalf("second WriteJSONAtomic: %v", err)
	}
	if err := ReadJSON(path, &got); err != nil || got["sealed"] != "b2JrMg==" {
		t.Fatalf("overwrite round-trip = %v, err %v", got, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("dir has %d entries, want 1 (no temp leftovers)", len(entries))
	}
}
