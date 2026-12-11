package teamapi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeWorkspaceTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestResolveSharedFile(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "Shared")
	writeWorkspaceTestFile(t, filepath.Join(shared, "hello.txt"), "hi")
	writeWorkspaceTestFile(t, filepath.Join(root, "secret.txt"), "nope")
	if err := os.MkdirAll(filepath.Join(shared, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}

	path, name, size, err := ResolveSharedFile(shared, "hello.txt")
	if err != nil {
		t.Fatalf("inside resolve: %v", err)
	}
	if name != "hello.txt" || size != 2 || !strings.HasSuffix(path, filepath.Join("Shared", "hello.txt")) {
		t.Fatalf("resolved = %q %q %d", path, name, size)
	}
	// Shared/ prefix maps into the shared root.
	if _, _, _, err := ResolveSharedFile(shared, "Shared/hello.txt"); err != nil {
		t.Fatalf("prefixed resolve: %v", err)
	}
	// Outside the shared root refuses.
	if _, _, _, err := ResolveSharedFile(shared, filepath.Join(root, "secret.txt")); err == nil || !strings.Contains(err.Error(), "Shared file must be inside the shared directory.") {
		t.Fatalf("outside err = %v, want sharedFileOutside EN text", err)
	}
	// Missing carries the member-missing EN text the app fallback matches.
	if _, _, _, err := ResolveSharedFile(shared, "nope.txt"); err == nil || !strings.Contains(err.Error(), "Nothing exists at nope.txt in the agent workspace.") {
		t.Fatalf("missing err = %v, want workspacePathMissingForMember EN text", err)
	}
	// Directory refuses as folder (Bun shared parity: pathIsFolder text).
	if _, _, _, err := ResolveSharedFile(shared, "dir"); err == nil || !strings.Contains(err.Error(), "This link points to a folder, not a file. Ask the agent for a link to a file in the folder.") {
		t.Fatalf("dir err = %v, want pathIsFolder EN text", err)
	}
}

func TestResolveWorkspaceFileFallbackRoot(t *testing.T) {
	// Device evidence (2026-12-11): the ACP agent writes into the
	// host workDir root (its cwd), not Agents/<id>; a relative
	// chip path must fall back to the workDir root.
	root := t.TempDir()
	ws := filepath.Join(root, "Agents", "a1")
	writeWorkspaceTestFile(t, filepath.Join(root, "cwd-file.txt"), "cwd")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, name, _, err := ResolveWorkspaceFile(ws, "a1", "cwd-file.txt", false, false, root); err != nil || name != "cwd-file.txt" {
		t.Fatalf("fallback resolve = %q err=%v, want cwd-file.txt", name, err)
	}
	// Without the fallback root the same input refuses missing.
	if _, _, _, err := ResolveWorkspaceFile(ws, "a1", "cwd-file.txt", false, false); err == nil {
		t.Fatal("without fallback roots, want missing refusal")
	}
	// exact=1 disables the fallback search.
	if _, _, _, err := ResolveWorkspaceFile(ws, "a1", "cwd-file.txt", true, false, root); err == nil {
		t.Fatal("exactPath must disable the fallback retry")
	}
}

func TestResolveWorkspaceFile(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "Agents", "a1")
	writeWorkspaceTestFile(t, filepath.Join(ws, "file.txt"), "data")
	writeWorkspaceTestFile(t, filepath.Join(ws, "sub", "inner.txt"), "inner")
	writeWorkspaceTestFile(t, filepath.Join(root, "outside.txt"), "out")
	if err := os.MkdirAll(filepath.Join(ws, "folder"), 0o755); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		input    string
		allowOut bool
		wantErr  string
		wantName string
	}{
		{"relative", "file.txt", false, "", "file.txt"},
		{"nested relative", "sub/inner.txt", false, "", "inner.txt"},
		{"agents prefix", "~/OpenBot/Agents/a1/file.txt", false, "", "file.txt"},
		{"abs inside", filepath.Join(ws, "file.txt"), false, "", "file.txt"},
		{"location suffix", "file.txt:12", false, "", "file.txt"},
		{"missing", "nope.txt", false, "Nothing exists at nope.txt in the agent workspace.", ""},
		{"outside sandboxed", filepath.Join(root, "outside.txt"), false, "Nothing exists at " + filepath.Join(root, "outside.txt") + " in the agent workspace.", ""},
		{"outside admin", filepath.Join(root, "outside.txt"), true, "", "outside.txt"},
		{"folder", "folder", false, "This link points to a folder, not a file. Ask the agent for a link to a file in the folder.", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, name, _, err := ResolveWorkspaceFile(ws, "a1", tc.input, false, tc.allowOut)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				var apiErr *Error
				if errors.As(err, &apiErr) {
					wantStatus := 404
					if strings.Contains(tc.wantErr, "points to a folder") {
						wantStatus = 400
					}
					if apiErr.Status != wantStatus {
						t.Fatalf("status = %d, want %d (%v)", apiErr.Status, wantStatus, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if name != tc.wantName {
				t.Fatalf("name = %q, want %q", name, tc.wantName)
			}
		})
	}
}
