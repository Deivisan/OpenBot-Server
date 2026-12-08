package skills

import (
	"os"
	"path/filepath"
	"testing"
)

func writeSkill(t *testing.T, dir, name, description, instructions string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(SkillMarkdown(name, description, instructions)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestParseBundleDir(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "my-skill", "Does things.", "Do it.")
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("notes"), 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := ParseBundleDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if b.Slug != "my-skill" || len(b.Files) != 2 {
		t.Fatalf("bundle = %+v", b)
	}
	if b.Files[0] != "SKILL.md" || b.Files[1] != "notes.txt" {
		t.Fatalf("files = %v", b.Files)
	}
	if _, err := ParseBundleDir(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("expected error for a missing bundle")
	}
	// A symlink inside the bundle is skipped, not followed.
	if err := os.Symlink(filepath.Join(dir, "notes.txt"), filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	b, err = ParseBundleDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range b.Files {
		if f == "link.txt" {
			t.Fatal("symlink was not skipped")
		}
	}
}

func TestLibraryListGetDelete(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	ws1 := t.TempDir()
	ws2 := t.TempDir()
	writeSkill(t, filepath.Join(ws1, ".opencode", "skills", "alpha"), "alpha", "Alpha skill.", "A")
	writeSkill(t, filepath.Join(ws2, ".agents", "skills", "beta"), "beta", "Beta skill.", "B")
	writeSkill(t, filepath.Join(ws1, ".claude", "skills", "alpha"), "alpha", "Alpha again.", "A2")
	writeSkill(t, filepath.Join(home, ".agents", "skills", "home-skill"), "home-skill", "Home skill.", "H")
	lib := &Library{
		Root:       filepath.Join(root, "library"),
		Workspaces: []AgentWorkspace{{AgentID: "a1", WorkspacePath: ws1}, {AgentID: "a2", WorkspacePath: ws2}},
		HomeDir:    home,
	}
	skills, err := lib.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 3 {
		t.Fatalf("list = %v", skills)
	}
	if skills[0].ID != "workspace:alpha" || skills[0].Description != "Alpha skill." {
		t.Fatalf("alpha = %+v", skills[0])
	}
	if len(skills[0].AgentIDs) != 1 || skills[0].AgentIDs[0] != "a1" {
		t.Fatalf("alpha agents = %v", skills[0].AgentIDs)
	}
	if skills[2].ID != "home:home-skill" || len(skills[2].AgentIDs) != 0 {
		t.Fatalf("home skill = %+v", skills[2])
	}
	b, err := lib.Get("workspace:alpha")
	if err != nil {
		t.Fatal(err)
	}
	if b.Description != "Alpha skill." || b.Instructions != "A" {
		t.Fatalf("bundle = %+v", b)
	}
	if _, err := lib.Get("workspace:nope"); err == nil {
		t.Fatal("expected error for an unknown skill")
	}
	if err := lib.Delete([]string{"workspace:alpha"}); err != nil {
		t.Fatal(err)
	}
	skills, err = lib.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 2 {
		t.Fatalf("list after delete = %v", skills)
	}
	// The removal persists across Library instances (removed.json).
	lib2 := &Library{Root: lib.Root, Workspaces: lib.Workspaces, HomeDir: home}
	skills, err = lib2.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 2 {
		t.Fatalf("list after reload = %v", skills)
	}
	if err := lib.Delete(nil); err == nil {
		t.Fatal("expected error for an empty delete")
	}
}

func TestLibrarySlugTaken(t *testing.T) {
	lib := &Library{Root: t.TempDir()}
	id := "local-skill-11111111-2222-3333-4444-555555555555"
	writeSkill(t, filepath.Join(lib.Root, id), "local-one", "Local.", "L")
	if err := writeRevision(filepath.Join(lib.Root, id), 1); err != nil {
		t.Fatal(err)
	}
	taken, err := lib.SlugTaken("local-one")
	if err != nil || !taken {
		t.Fatalf("taken = %v, err = %v", taken, err)
	}
	taken, err = lib.SlugTaken("other")
	if err != nil || taken {
		t.Fatalf("taken = %v, err = %v", taken, err)
	}
}
