package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagedSkills(t *testing.T) {
	if len(ManagedSkills()) != 3 {
		t.Fatalf("managed skills = %v", ManagedSkills())
	}
	if !IsManaged("openbot-data") || !IsManaged(SiteHostingSlug) || !IsManaged(SkillCreatorSlug) {
		t.Fatal("IsManaged missed a managed slug")
	}
	if IsManaged("other") {
		t.Fatal("IsManaged matched a plain slug")
	}
}

// writeManagedSource writes a bundled managed-skill source the way the
// fork ships it: plain (unquoted) frontmatter with the name first.
// SyncAgent validates that exact shape.
func writeManagedSource(t *testing.T, dir, slug, description string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	text := "---\nname: " + slug + "\ndescription: " + description + "\n---\n\nManaged.\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSyncAgent(t *testing.T) {
	src := t.TempDir()
	ws := t.TempDir()
	for _, ms := range ManagedSkills() {
		writeManagedSource(t, filepath.Join(src, ms.Slug), ms.Slug, ms.Description)
	}
	collisions, err := SyncAgent(ws, src)
	if err != nil {
		t.Fatal(err)
	}
	if len(collisions) != 0 {
		t.Fatalf("collisions = %v", collisions)
	}
	for _, folder := range ManagedSkillFolders {
		for _, ms := range ManagedSkills() {
			if _, err := os.Stat(filepath.Join(ws, folder, ms.Slug, "SKILL.md")); err != nil {
				t.Fatalf("not synced: %s/%s", folder, ms.Slug)
			}
			if _, err := os.Stat(filepath.Join(ws, folder, ms.Slug, OwnershipMarker)); err != nil {
				t.Fatalf("no ownership marker: %s/%s", folder, ms.Slug)
			}
		}
	}
	// A user file in the way is a collision, not an overwrite.
	target := filepath.Join(ws, ".agents", "skills", "openbot-data")
	if err := os.Remove(filepath.Join(target, OwnershipMarker)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "SKILL.md"), []byte(SkillMarkdown("openbot-data", "User version.", "User.")), 0o644); err != nil {
		t.Fatal(err)
	}
	collisions, err = SyncAgent(ws, src)
	if err != nil {
		t.Fatal(err)
	}
	if len(collisions) != 1 {
		t.Fatalf("collisions = %v", collisions)
	}
	data, err := os.ReadFile(filepath.Join(target, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "User version.") {
		t.Fatal("collision was overwritten")
	}
	// A missing source root is skipped, not an error.
	collisions, err = SyncAgent(ws, filepath.Join(t.TempDir(), "nope"))
	if err != nil {
		t.Fatal(err)
	}
	if len(collisions) != 0 {
		t.Fatalf("collisions = %v", collisions)
	}
}
