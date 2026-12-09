package skillscheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
)

// checkSkillsError asserts an error is a *skills.Error with the given
// code + status.
func checkSkillsError(t *testing.T, err error, code string, status int) {
	t.Helper()
	skillsErr, ok := err.(*skills.Error)
	if !ok {
		t.Fatalf("expected *skills.Error, got %T (%v)", err, err)
	}
	if skillsErr.Code != code || skillsErr.Status != status {
		t.Errorf("error = %v (code %q status %d), want code %q status %d", err, skillsErr.Code, skillsErr.Status, code, status)
	}
}

// writeSkill writes a SKILL.md with the given frontmatter name into
// dir, creating it.
func writeSkill(t *testing.T, dir, name, description string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", dir, err)
	}
	text := skills.SkillMarkdown(name, description, "Do the thing.")
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(text), 0o644); err != nil {
		t.Fatalf("WriteFile SKILL.md: %v", err)
	}
}

// writeRawSkill writes a SKILL.md with literal text into dir.
func writeRawSkill(t *testing.T, dir, text string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(text), 0o644); err != nil {
		t.Fatalf("WriteFile SKILL.md: %v", err)
	}
}

// newLibrary builds a Library over scratch dirs: ws is the agent
// workspace, home the home dir, root the local-library root.
func newLibrary(t *testing.T) (ws, home, root string, lib *skills.Library) {
	t.Helper()
	base := t.TempDir()
	ws = filepath.Join(base, "ws")
	home = filepath.Join(base, "home")
	root = filepath.Join(base, "library")
	for _, d := range []string{ws, home, root} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", d, err)
		}
	}
	lib = &skills.Library{
		Root:       root,
		Workspaces: []skills.AgentWorkspace{{AgentID: "agent-1", WorkspacePath: ws}},
		HomeDir:    home,
	}
	return ws, home, root, lib
}

func TestCheckLibraryList(t *testing.T) {
	ws, home, _, lib := newLibrary(t)

	// Empty library lists empty (never null).
	list, err := lib.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if list == nil || len(list) != 0 {
		t.Fatalf("List = %v, want empty non-nil", list)
	}

	// One workspace skill, one home skill, sorted by name.
	writeSkill(t, filepath.Join(ws, ".opencode", "skills", "beta"), "beta", "Beta skill.")
	writeSkill(t, filepath.Join(ws, ".agents", "skills", "alpha"), "alpha", "Alpha skill.")
	writeSkill(t, filepath.Join(home, ".agents", "skills", "home-one"), "home-one", "Home skill.")
	list, err = lib.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("List = %d skills, want 3: %+v", len(list), list)
	}
	if list[0].Name != "alpha" || list[1].Name != "beta" || list[2].Name != "home-one" {
		t.Fatalf("List order = %v, want alpha, beta, home-one", list)
	}
	if list[0].ID != "workspace:alpha" || list[2].ID != "home:home-one" {
		t.Fatalf("List ids = %q %q, want workspace:alpha home:home-one", list[0].ID, list[2].ID)
	}
	if len(list[0].AgentIDs) != 1 || list[0].AgentIDs[0] != "agent-1" {
		t.Fatalf("alpha AgentIDs = %v, want [agent-1]", list[0].AgentIDs)
	}
	if len(list[2].AgentIDs) != 0 {
		t.Fatalf("home skill AgentIDs = %v, want empty", list[2].AgentIDs)
	}
	if list[0].Description != "Alpha skill." {
		t.Fatalf("alpha description = %q, want %q", list[0].Description, "Alpha skill.")
	}

	// A skill present in two folders of the same workspace is one
	// entry (first folder wins for the scan, agents are not doubled).
	writeSkill(t, filepath.Join(ws, ".claude", "skills", "alpha"), "alpha", "Alpha copy.")
	list, err = lib.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("List = %d skills after duplicate folder, want 3", len(list))
	}

	// Managed slugs never appear in the library list.
	writeSkill(t, filepath.Join(ws, ".opencode", "skills", "openbot-data"), "openbot-data", "Managed.")
	list, err = lib.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, s := range list {
		if s.ID == "workspace:openbot-data" {
			t.Fatalf("managed skill listed: %+v", list)
		}
	}
}

func TestCheckLibraryGet(t *testing.T) {
	ws, home, root, lib := newLibrary(t)

	writeSkill(t, filepath.Join(ws, ".opencode", "skills", "alpha"), "alpha", "Alpha skill.")
	b, err := lib.Get("workspace:alpha")
	if err != nil {
		t.Fatalf("Get workspace: %v", err)
	}
	if b.Slug != "alpha" || b.Name != "alpha" || b.Description != "Alpha skill." {
		t.Fatalf("Get workspace bundle = %+v", b)
	}
	if b.Revision != 1 {
		t.Fatalf("Get workspace revision = %d, want 1", b.Revision)
	}

	writeSkill(t, filepath.Join(home, ".agents", "skills", "home-one"), "home-one", "Home skill.")
	b, err = lib.Get("home:home-one")
	if err != nil {
		t.Fatalf("Get home: %v", err)
	}
	if b.Slug != "home-one" {
		t.Fatalf("Get home slug = %q, want home-one", b.Slug)
	}

	// Local bundle with a recorded revision.
	id := "local-skill-11111111-1111-4111-8111-111111111111"
	writeSkill(t, filepath.Join(root, id), "local-one", "Local skill.")
	if err := os.WriteFile(filepath.Join(root, id, "revision.json"), []byte(`{"revision":3}`), 0o644); err != nil {
		t.Fatalf("write revision.json: %v", err)
	}
	b, err = lib.Get(id)
	if err != nil {
		t.Fatalf("Get local: %v", err)
	}
	if b.Revision != 3 {
		t.Fatalf("Get local revision = %d, want 3", b.Revision)
	}
	if b.Slug != "local-one" {
		t.Fatalf("Get local slug = %q, want local-one", b.Slug)
	}

	// Unknown ids refuse honestly: missing workspace skill is 404,
	// a malformed id is 400.
	if _, err := lib.Get("workspace:missing"); err == nil {
		t.Fatalf("Get missing workspace skill: no error")
	} else {
		checkSkillsError(t, err, "not_found", 404)
	}
	if _, err := lib.Get("marketplace:foo"); err == nil {
		t.Fatalf("Get marketplace id: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
	if _, err := lib.Get("workspace:../escape"); err == nil {
		t.Fatalf("Get traversal id: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
}

func TestCheckLibraryDelete(t *testing.T) {
	ws, _, root, lib := newLibrary(t)

	writeSkill(t, filepath.Join(ws, ".opencode", "skills", "alpha"), "alpha", "Alpha skill.")
	id := "local-skill-11111111-1111-4111-8111-111111111111"
	writeSkill(t, filepath.Join(root, id), "local-one", "Local skill.")

	if err := lib.Delete([]string{"workspace:alpha", id}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	// The workspace skill is hidden from the list but its files stay.
	list, err := lib.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("List after Delete = %+v, want empty", list)
	}
	if _, err := os.Stat(filepath.Join(ws, ".opencode", "skills", "alpha", "SKILL.md")); err != nil {
		t.Fatalf("workspace skill file removed by Delete: %v", err)
	}
	// The local bundle directory is gone.
	if _, err := os.Stat(filepath.Join(root, id)); !os.IsNotExist(err) {
		t.Fatalf("local bundle dir still exists after Delete")
	}
	// Deleting again is a no-op for the recorded ids.
	if err := lib.Delete([]string{"workspace:alpha"}); err != nil {
		t.Fatalf("Delete again: %v", err)
	}
	// Empty and oversized deletes refuse.
	if err := lib.Delete(nil); err == nil {
		t.Fatalf("Delete nil: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
	ids := make([]string, 101)
	for i := range ids {
		ids[i] = "workspace:x"
	}
	if err := lib.Delete(ids); err == nil {
		t.Fatalf("Delete 101 ids: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
}

func TestCheckLibrarySlugTaken(t *testing.T) {
	_, _, root, lib := newLibrary(t)

	taken, err := lib.SlugTaken("alpha")
	if err != nil || taken {
		t.Fatalf("SlugTaken empty = %v, %v, want false, nil", taken, err)
	}
	id := "local-skill-11111111-1111-4111-8111-111111111111"
	writeSkill(t, filepath.Join(root, id), "alpha", "Alpha skill.")
	taken, err = lib.SlugTaken("alpha")
	if err != nil || !taken {
		t.Fatalf("SlugTaken alpha = %v, %v, want true, nil", taken, err)
	}
	taken, err = lib.SlugTaken("beta")
	if err != nil || taken {
		t.Fatalf("SlugTaken beta = %v, %v, want false, nil", taken, err)
	}
}

func TestCheckBundleFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bundle")
	writeSkill(t, dir, "alpha", "Alpha skill.")
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatalf("MkdirAll .git: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "config"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write .git/config: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "dep"), 0o755); err != nil {
		t.Fatalf("MkdirAll node_modules: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "node_modules", "dep", "index.js"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write node_modules file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".DS_Store"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write .DS_Store: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}
	if err := os.Symlink("notes.txt", filepath.Join(dir, "link.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	files, err := skills.ListBundleFiles(dir)
	if err != nil {
		t.Fatalf("ListBundleFiles: %v", err)
	}
	want := []string{"SKILL.md", "notes.txt"}
	if len(files) != len(want) {
		t.Fatalf("ListBundleFiles = %v, want %v", files, want)
	}
	for i := range want {
		if files[i] != want[i] {
			t.Fatalf("ListBundleFiles = %v, want %v", files, want)
		}
	}

	// More than MaxBundleFiles refuses: 201 distinct files.
	big := filepath.Join(t.TempDir(), "big")
	if err := os.MkdirAll(big, 0o755); err != nil {
		t.Fatalf("MkdirAll big: %v", err)
	}
	for i := 0; i <= skills.MaxBundleFiles; i++ {
		p := filepath.Join(big, "file-"+itoa(i)+".txt")
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	if _, err := skills.ListBundleFiles(big); err == nil {
		t.Fatalf("ListBundleFiles over limit: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}

	// ParseBundleDir reads the bundle and its files.
	b, err := skills.ParseBundleDir(dir)
	if err != nil {
		t.Fatalf("ParseBundleDir: %v", err)
	}
	if b.Slug != "alpha" || b.Instructions != "Do the thing." {
		t.Fatalf("ParseBundleDir = %+v", b)
	}
	if len(b.Files) != 2 {
		t.Fatalf("ParseBundleDir files = %v, want 2", b.Files)
	}
	if _, err := skills.ParseBundleDir(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatalf("ParseBundleDir missing: no error")
	} else {
		checkSkillsError(t, err, "not_found", 404)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func TestCheckFrontmatter(t *testing.T) {
	t.Run("validate", func(t *testing.T) {
		if err := skills.ValidateSkill("alpha", "Does a thing."); err != nil {
			t.Fatalf("ValidateSkill valid: %v", err)
		}
		if err := skills.ValidateSkill("", "Does a thing."); err == nil {
			t.Fatalf("ValidateSkill empty name: no error")
		} else {
			checkSkillsError(t, err, "invalid_request", 400)
		}
		if err := skills.ValidateSkill("alpha", ""); err == nil {
			t.Fatalf("ValidateSkill empty description: no error")
		} else {
			checkSkillsError(t, err, "invalid_request", 400)
		}
		if err := skills.ValidateSkill(strings.Repeat("a", 81), "d"); err == nil {
			t.Fatalf("ValidateSkill long name: no error")
		}
		if err := skills.ValidateSkill("alpha", strings.Repeat("a", 1025)); err == nil {
			t.Fatalf("ValidateSkill long description: no error")
		}
	})

	t.Run("parse", func(t *testing.T) {
		text := "---\nname: alpha\ndescription: Does a thing.\nallowed-tools: [Read, Grep]\n---\n\nDo the thing.\nMore.\n"
		b, err := skills.ParseSkillMarkdown(text)
		if err != nil {
			t.Fatalf("ParseSkillMarkdown: %v", err)
		}
		if b.Slug != "alpha" || b.Name != "alpha" || b.Description != "Does a thing." {
			t.Fatalf("ParseSkillMarkdown = %+v", b)
		}
		if len(b.AllowedTools) != 2 || b.AllowedTools[0] != "Read" || b.AllowedTools[1] != "Grep" {
			t.Fatalf("AllowedTools = %v, want [Read Grep]", b.AllowedTools)
		}
		if b.Instructions != "Do the thing.\nMore." {
			t.Fatalf("Instructions = %q", b.Instructions)
		}
		if _, err := skills.ParseSkillMarkdown("no frontmatter here"); err == nil {
			t.Fatalf("ParseSkillMarkdown without frontmatter: no error")
		} else {
			checkSkillsError(t, err, "invalid_request", 400)
		}
		if _, err := skills.ParseSkillMarkdown("---\ndescription: No name.\n---\n\nBody.\n"); err == nil {
			t.Fatalf("ParseSkillMarkdown without name: no error")
		}
	})

	t.Run("slugify", func(t *testing.T) {
		if got := skills.Slugify("Café da Manhã!"); got != "cafe-da-manha" {
			t.Fatalf("Slugify accented = %q, want cafe-da-manha", got)
		}
		if got := skills.Slugify("My Cool Skill"); got != "my-cool-skill" {
			t.Fatalf("Slugify = %q, want my-cool-skill", got)
		}
		if got := skills.Slugify("!!!"); !strings.HasPrefix(got, "skill-") || len(got) != 18 {
			t.Fatalf("Slugify fallback = %q, want skill-<12 hex>", got)
		}
		long := skills.Slugify(strings.Repeat("a", 100))
		if len(long) != skills.MaxSlugLen {
			t.Fatalf("Slugify long = %d chars, want %d", len(long), skills.MaxSlugLen)
		}
	})

	t.Run("markdown round-trip", func(t *testing.T) {
		text := skills.SkillMarkdown("My Skill", "Does a thing.", "Step one.\nStep two.")
		b, err := skills.ParseSkillMarkdown(text)
		if err != nil {
			t.Fatalf("ParseSkillMarkdown round-trip: %v", err)
		}
		if b.Name != "My Skill" || b.Description != "Does a thing." || b.Instructions != "Step one.\nStep two." {
			t.Fatalf("round-trip = %+v", b)
		}
		if b.Slug != "my-skill" {
			t.Fatalf("round-trip slug = %q, want my-skill", b.Slug)
		}
	})

	t.Run("set frontmatter value", func(t *testing.T) {
		text := skills.SkillMarkdown("alpha", "Old description.", "Body.")
		updated, ok := skills.SetFrontmatterValue(text, "description", "New description.")
		if !ok {
			t.Fatalf("SetFrontmatterValue: not ok")
		}
		b, err := skills.ParseSkillMarkdown(updated)
		if err != nil {
			t.Fatalf("ParseSkillMarkdown after set: %v", err)
		}
		if b.Description != "New description." || b.Name != "alpha" || b.Instructions != "Body." {
			t.Fatalf("after set = %+v", b)
		}
		if _, ok := skills.SetFrontmatterValue("no fence", "description", "x"); ok {
			t.Fatalf("SetFrontmatterValue without frontmatter: ok")
		}
	})

	t.Run("read frontmatter problems", func(t *testing.T) {
		text := skills.SkillMarkdown("alpha", "Alpha skill.", "Body.")
		desc, problem := skills.ReadSkillFrontmatter(text, "alpha")
		if problem != "" || desc != "Alpha skill." {
			t.Fatalf("ReadSkillFrontmatter ok = %q, %q", desc, problem)
		}
		_, problem = skills.ReadSkillFrontmatter(text, "other")
		if problem != skills.ProblemNameMismatch {
			t.Fatalf("name mismatch problem = %q, want %q", problem, skills.ProblemNameMismatch)
		}
		_, problem = skills.ReadSkillFrontmatter("no fence", "alpha")
		if problem != skills.ProblemFrontmatterMissing {
			t.Fatalf("missing problem = %q, want %q", problem, skills.ProblemFrontmatterMissing)
		}
		_, problem = skills.ReadSkillFrontmatter(skills.SkillMarkdown("alpha", "", "Body."), "alpha")
		if problem != skills.ProblemDescriptionLength {
			t.Fatalf("empty description problem = %q, want %q", problem, skills.ProblemDescriptionLength)
		}
	})
}

func TestCheckCapabilitiesAndRoutes(t *testing.T) {
	caps := skills.Capabilities()
	wantCaps := []string{
		"skill-library-v1", "skills-admin-v1", "skill-learning-v1",
		"skill-problems-v1", "skills-events-v1", "github-skills-v1",
	}
	if len(caps) != len(wantCaps) {
		t.Fatalf("Capabilities = %v, want %v", caps, wantCaps)
	}
	for i := range wantCaps {
		if caps[i] != wantCaps[i] {
			t.Fatalf("Capabilities = %v, want %v", caps, wantCaps)
		}
	}
	routes := skills.Routes()
	wantRoutes := []string{
		"/v1/admin/skills/library/list", "/v1/admin/skills/library/delete",
		"/v1/admin/skills/list", "/v1/admin/skills/install",
		"/v1/admin/skills/uninstall", "/v1/admin/skills/set-enabled",
		"/v1/admin/host/skill-learning", "/v1/admin/host/skill-learning/update",
		"/v1/skill-suggestions/save", "/v1/admin/skills/github/read",
	}
	if len(routes) != len(wantRoutes) {
		t.Fatalf("Routes = %v, want %v", routes, wantRoutes)
	}
	for _, want := range wantRoutes {
		found := false
		for _, r := range routes {
			if r == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("Routes missing %q: %v", want, routes)
		}
	}
	if !skills.IsLocalSkillID("local-skill-11111111-1111-4111-8111-111111111111") {
		t.Fatalf("IsLocalSkillID valid id: false")
	}
	if skills.IsLocalSkillID("local-skill-not-a-uuid") {
		t.Fatalf("IsLocalSkillID bad id: true")
	}
	if !skills.ValidSlug("alpha") || skills.ValidSlug("../x") || skills.ValidSlug("") {
		t.Fatalf("ValidSlug mismatch")
	}
}
