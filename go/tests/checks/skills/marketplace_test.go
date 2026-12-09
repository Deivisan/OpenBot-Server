package skillscheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
)

// newMarketplace builds a Marketplace over scratch dirs with one agent
// ("agent-1") and returns the workspace, home and library root plus the
// marketplace, its library and an OnChanged counter.
func newMarketplace(t *testing.T) (ws, home, root string, m *skills.Marketplace, lib *skills.Library, changed *int) {
	t.Helper()
	ws, home, root, lib = newLibrary(t)
	changed = new(int)
	m = &skills.Marketplace{
		Workspaces: []skills.AgentWorkspace{{AgentID: "agent-1", WorkspacePath: ws}},
		HomeDir:    home,
		Library:    lib,
		OnChanged: func(agentID string) {
			*changed++
		},
	}
	return ws, home, root, m, lib, changed
}

func TestCheckMarketplaceInstallWorkspace(t *testing.T) {
	ws, _, _, m, _, changed := newMarketplace(t)

	writeSkill(t, filepath.Join(ws, ".opencode", "skills", "alpha"), "alpha", "Alpha skill.")
	installed, err := m.Install("agent-1", "workspace:alpha", skills.InstallOptions{})
	if err != nil {
		t.Fatalf("Install workspace: %v", err)
	}
	if installed.SkillID != "workspace:alpha" || installed.Slug != "alpha" || installed.Name != "alpha" {
		t.Fatalf("Install workspace = %+v", installed)
	}
	if installed.State != skills.StateInstalled || !installed.Enabled || installed.Origin != skills.OriginWorkspace {
		t.Fatalf("Install workspace = %+v", installed)
	}
	if installed.InstalledVersion != 1 || installed.AvailableVersion != 1 {
		t.Fatalf("Install workspace versions = %d/%d, want 1/1", installed.InstalledVersion, installed.AvailableVersion)
	}
	if *changed != 1 {
		t.Fatalf("OnChanged = %d, want 1", *changed)
	}

	// Re-install is idempotent: the same bundle is a no-op re-install.
	installed, err = m.Install("agent-1", "workspace:alpha", skills.InstallOptions{})
	if err != nil {
		t.Fatalf("Install workspace again: %v", err)
	}
	if installed.SkillID != "workspace:alpha" {
		t.Fatalf("Install again = %+v", installed)
	}

	ids, err := m.LockedSkillIDs("agent-1")
	if err != nil {
		t.Fatalf("LockedSkillIDs: %v", err)
	}
	if len(ids) != 1 || ids[0] != "workspace:alpha" {
		t.Fatalf("LockedSkillIDs = %v, want [workspace:alpha]", ids)
	}

	// Unknown agent and unknown skill refuse honestly.
	if _, err := m.Install("agent-9", "workspace:alpha", skills.InstallOptions{}); err == nil {
		t.Fatalf("Install unknown agent: no error")
	} else {
		checkSkillsError(t, err, "agent_not_found", 404)
	}
	if _, err := m.Install("agent-1", "workspace:missing", skills.InstallOptions{}); err == nil {
		t.Fatalf("Install missing skill: no error")
	} else {
		checkSkillsError(t, err, "not_found", 404)
	}
}

func TestCheckMarketplaceInstallHomeAndLocal(t *testing.T) {
	ws, home, root, m, _, _ := newMarketplace(t)

	// Home skill: copied into the workspace on install.
	writeSkill(t, filepath.Join(home, ".agents", "skills", "beta"), "beta", "Beta skill.")
	installed, err := m.Install("agent-1", "home:beta", skills.InstallOptions{})
	if err != nil {
		t.Fatalf("Install home: %v", err)
	}
	if installed.SkillID != "home:beta" || installed.Origin != skills.OriginWorkspace {
		t.Fatalf("Install home = %+v", installed)
	}
	if _, err := os.Stat(filepath.Join(ws, ".opencode", "skills", "beta", "SKILL.md")); err != nil {
		t.Fatalf("home skill was not copied into the workspace: %v", err)
	}

	// Local skill: resolved through the library, with its revision.
	id := "local-skill-22222222-2222-4222-8222-222222222222"
	writeSkill(t, filepath.Join(root, id), "gamma", "Gamma skill.")
	if err := os.WriteFile(filepath.Join(root, id, "revision.json"), []byte(`{"revision":3}`), 0o644); err != nil {
		t.Fatalf("write revision.json: %v", err)
	}
	installed, err = m.Install("agent-1", id, skills.InstallOptions{})
	if err != nil {
		t.Fatalf("Install local: %v", err)
	}
	if installed.SkillID != id || installed.Origin != skills.OriginLocal {
		t.Fatalf("Install local = %+v", installed)
	}
	if installed.InstalledVersion != 3 || installed.AvailableVersion != 3 {
		t.Fatalf("Install local versions = %d/%d, want 3/3", installed.InstalledVersion, installed.AvailableVersion)
	}

	// InstallLocal enforces the revision: a stale one is not found.
	if _, err := m.InstallLocal("agent-1", id, 2); err == nil {
		t.Fatalf("InstallLocal stale revision: no error")
	} else {
		checkSkillsError(t, err, "not_found", 404)
	}
	if _, err := m.InstallLocal("agent-1", id, 3); err != nil {
		t.Fatalf("InstallLocal current revision: %v", err)
	}

	// No local library: local installs refuse as unsupported.
	m.Library = nil
	if _, err := m.Install("agent-1", id, skills.InstallOptions{}); err == nil {
		t.Fatalf("Install local without library: no error")
	} else {
		checkSkillsError(t, err, "unsupported", 400)
	}
}

func TestCheckMarketplaceInstallRefusals(t *testing.T) {
	ws, _, root, m, _, _ := newMarketplace(t)

	writeSkill(t, filepath.Join(ws, ".opencode", "skills", "alpha"), "alpha", "Alpha skill.")
	id := "local-skill-22222222-2222-4222-8222-222222222222"
	writeSkill(t, filepath.Join(root, id), "gamma", "Gamma skill.")

	// A marketplace id is an honest 400: no catalog on this host.
	if _, err := m.Install("agent-1", "marketplace:foo", skills.InstallOptions{}); err == nil {
		t.Fatalf("Install marketplace id: no error")
	} else {
		checkSkillsError(t, err, "unsupported", 400)
	}
	// Versioned installs are refused: local skills have no versions,
	// marketplace versions are not available here.
	if _, err := m.Install("agent-1", id, skills.InstallOptions{VersionID: "v2"}); err == nil {
		t.Fatalf("Install local with version: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
	if _, err := m.Install("agent-1", "workspace:alpha", skills.InstallOptions{VersionID: "v2"}); err == nil {
		t.Fatalf("Install workspace with version: no error")
	} else {
		checkSkillsError(t, err, "unsupported", 400)
	}
}

func TestCheckMarketplaceInstallConflict(t *testing.T) {
	ws, home, _, m, _, _ := newMarketplace(t)

	// Workspace already holds a different bundle with the same slug.
	writeSkill(t, filepath.Join(ws, ".opencode", "skills", "dup"), "dup", "Workspace copy.")
	writeSkill(t, filepath.Join(home, ".agents", "skills", "dup"), "dup", "Home copy.")

	if _, err := m.Install("agent-1", "home:dup", skills.InstallOptions{}); err == nil {
		t.Fatalf("Install conflicting slug: no error")
	} else {
		checkSkillsError(t, err, "conflict", 409)
	}
	// Explicit replace overwrites with the home copy.
	installed, err := m.Install("agent-1", "home:dup", skills.InstallOptions{ReplaceModified: true})
	if err != nil {
		t.Fatalf("Install conflicting slug with replace: %v", err)
	}
	if installed.Description != "Home copy." {
		t.Fatalf("replaced description = %q, want Home copy.", installed.Description)
	}
	data, err := os.ReadFile(filepath.Join(ws, ".opencode", "skills", "dup", "SKILL.md"))
	if err != nil {
		t.Fatalf("read replaced SKILL.md: %v", err)
	}
	if !strings.Contains(string(data), "Home copy.") {
		t.Fatalf("replaced SKILL.md does not hold the home copy: %s", data)
	}
}

func TestCheckMarketplaceSetEnabled(t *testing.T) {
	ws, _, _, m, _, changed := newMarketplace(t)

	writeSkill(t, filepath.Join(ws, ".opencode", "skills", "alpha"), "alpha", "Alpha skill.")
	if _, err := m.Install("agent-1", "workspace:alpha", skills.InstallOptions{}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	// Disable: the lock flag flips, OnChanged fires, and chat-tags
	// drop the skill (the Bun host moves the folder; the wire shape
	// is the same).
	disabled, err := m.SetEnabled("agent-1", "workspace:alpha", false)
	if err != nil {
		t.Fatalf("SetEnabled false: %v", err)
	}
	if disabled.Enabled {
		t.Fatalf("SetEnabled false: still enabled: %+v", disabled)
	}
	if *changed != 2 {
		t.Fatalf("OnChanged = %d, want 2 (install + set-enabled)", *changed)
	}
	tags, err := m.ListInstalledForChatTags("agent-1", false)
	if err != nil {
		t.Fatalf("ListInstalledForChatTags: %v", err)
	}
	for _, s := range tags {
		if s.SkillID == "workspace:alpha" {
			t.Fatalf("disabled skill still in chat tags: %+v", tags)
		}
	}
	listed, err := m.ListInstalled("agent-1")
	if err != nil {
		t.Fatalf("ListInstalled: %v", err)
	}
	if len(listed) != 1 || listed[0].Enabled {
		t.Fatalf("ListInstalled after disable = %+v, want one disabled", listed)
	}

	// Re-enable brings it back to chat tags.
	if _, err := m.SetEnabled("agent-1", "workspace:alpha", true); err != nil {
		t.Fatalf("SetEnabled true: %v", err)
	}
	tags, err = m.ListInstalledForChatTags("agent-1", false)
	if err != nil {
		t.Fatalf("ListInstalledForChatTags: %v", err)
	}
	if len(tags) != 1 || tags[0].SkillID != "workspace:alpha" {
		t.Fatalf("chat tags after re-enable = %+v, want [workspace:alpha]", tags)
	}

	// A skill that is not installed cannot be enabled.
	if _, err := m.SetEnabled("agent-1", "workspace:missing", true); err == nil {
		t.Fatalf("SetEnabled missing: no error")
	} else {
		checkSkillsError(t, err, "not_found", 404)
	}
}

func TestCheckMarketplaceUninstall(t *testing.T) {
	ws, _, _, m, _, changed := newMarketplace(t)

	writeSkill(t, filepath.Join(ws, ".opencode", "skills", "alpha"), "alpha", "Alpha skill.")
	if _, err := m.Install("agent-1", "workspace:alpha", skills.InstallOptions{}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := m.Uninstall("agent-1", "workspace:alpha"); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if *changed != 2 {
		t.Fatalf("OnChanged = %d, want 2 (install + uninstall)", *changed)
	}
	ids, err := m.LockedSkillIDs("agent-1")
	if err != nil {
		t.Fatalf("LockedSkillIDs: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("LockedSkillIDs after uninstall = %v, want empty", ids)
	}
	// The folder skill stays on disk, so it shows up again unlocked.
	listed, err := m.ListInstalled("agent-1")
	if err != nil {
		t.Fatalf("ListInstalled: %v", err)
	}
	if len(listed) != 1 || listed[0].SkillID != "workspace:alpha" {
		t.Fatalf("ListInstalled after uninstall = %+v, want the folder skill", listed)
	}
	if err := m.Uninstall("agent-1", "workspace:alpha"); err == nil {
		t.Fatalf("Uninstall again: no error")
	} else {
		checkSkillsError(t, err, "not_found", 404)
	}
}

func TestCheckMarketplaceChatTagsProblems(t *testing.T) {
	ws, _, _, m, _, _ := newMarketplace(t)

	// A folder skill whose frontmatter name mismatches its slug has a
	// problem: needs-repair in the list, excluded from chat tags
	// unless the caller asks for problems.
	writeRawSkill(t, filepath.Join(ws, ".opencode", "skills", "broken"),
		"---\nname: other-name\ndescription: Broken skill.\n---\n\nBody.\n")
	writeSkill(t, filepath.Join(ws, ".opencode", "skills", "good"), "good", "Good skill.")

	listed, err := m.ListInstalled("agent-1")
	if err != nil {
		t.Fatalf("ListInstalled: %v", err)
	}
	var broken *skills.InstalledSkill
	for i := range listed {
		if listed[i].Slug == "broken" {
			broken = &listed[i]
		}
	}
	if broken == nil {
		t.Fatalf("broken skill missing from ListInstalled: %+v", listed)
	}
	if broken.State != skills.StateNeedsRepair || broken.Problem != skills.ProblemNameMismatch {
		t.Fatalf("broken skill = %+v, want needs-repair/nameMismatch", broken)
	}
	tags, err := m.ListInstalledForChatTags("agent-1", false)
	if err != nil {
		t.Fatalf("ListInstalledForChatTags: %v", err)
	}
	if len(tags) != 1 || tags[0].Slug != "good" {
		t.Fatalf("chat tags without problems = %+v, want only good", tags)
	}
	tags, err = m.ListInstalledForChatTags("agent-1", true)
	if err != nil {
		t.Fatalf("ListInstalledForChatTags with problems: %v", err)
	}
	if len(tags) != 2 {
		t.Fatalf("chat tags with problems = %+v, want good + broken", tags)
	}
}

func TestCheckMarketplaceListInstalledEmpty(t *testing.T) {
	_, _, _, m, _, _ := newMarketplace(t)

	listed, err := m.ListInstalled("agent-1")
	if err != nil {
		t.Fatalf("ListInstalled: %v", err)
	}
	if listed == nil || len(listed) != 0 {
		t.Fatalf("ListInstalled = %v, want empty non-nil", listed)
	}
	if _, err := m.ListInstalled("agent-9"); err == nil {
		t.Fatalf("ListInstalled unknown agent: no error")
	} else {
		checkSkillsError(t, err, "agent_not_found", 404)
	}
}

// managedSource writes a bundled managed-skill source: the sync only
// accepts an unquoted `name: <slug>` first line.
func managedSource(t *testing.T, root, slug, description string) {
	t.Helper()
	dir := filepath.Join(root, slug)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", dir, err)
	}
	text := "---\nname: " + slug + "\ndescription: " + description + "\n---\n\n" + description + "\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(text), 0o644); err != nil {
		t.Fatalf("write managed source %s: %v", slug, err)
	}
}

func TestCheckManagedSync(t *testing.T) {
	ws, _, _, _, _, _ := newLibrary(t)
	root := filepath.Join(t.TempDir(), "sources")
	for _, ms := range skills.ManagedSkills() {
		managedSource(t, root, ms.Slug, ms.Description)
	}
	if len(skills.ManagedSkills()) != 3 {
		t.Fatalf("ManagedSkills = %d, want 3", len(skills.ManagedSkills()))
	}
	for _, slug := range []string{"openbot-site-hosting", "openbot-skill-creator", "openbot-data"} {
		if !skills.IsManaged(slug) {
			t.Fatalf("IsManaged(%q) = false", slug)
		}
	}
	if skills.IsManaged("alpha") {
		t.Fatalf("IsManaged(alpha) = true")
	}

	collisions, err := skills.SyncAgent(ws, root)
	if err != nil {
		t.Fatalf("SyncAgent: %v", err)
	}
	if len(collisions) != 0 {
		t.Fatalf("SyncAgent collisions = %v, want none", collisions)
	}
	for _, ms := range skills.ManagedSkills() {
		for _, folder := range skills.ManagedSkillFolders {
			target := filepath.Join(ws, folder, ms.Slug, "SKILL.md")
			if _, err := os.Stat(target); err != nil {
				t.Fatalf("synced skill missing: %s: %v", target, err)
			}
			marker := filepath.Join(ws, folder, ms.Slug, skills.OwnershipMarker)
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("ownership marker missing: %s: %v", marker, err)
			}
		}
	}

	// A second sync is idempotent: no collisions, no error.
	collisions, err = skills.SyncAgent(ws, root)
	if err != nil {
		t.Fatalf("SyncAgent again: %v", err)
	}
	if len(collisions) != 0 {
		t.Fatalf("SyncAgent again collisions = %v, want none", collisions)
	}
}

func TestCheckManagedSyncCollision(t *testing.T) {
	ws, _, _, _, _, _ := newLibrary(t)
	root := filepath.Join(t.TempDir(), "sources")
	managedSource(t, root, "openbot-data", "Keep structured information.")

	// A pre-existing folder skill with the same slug, different
	// content and no ownership marker is a collision: preserved and
	// reported, never overwritten.
	targetDir := filepath.Join(ws, ".agents", "skills", "openbot-data")
	writeSkill(t, targetDir, "openbot-data", "User's own copy.")
	before, err := os.ReadFile(filepath.Join(targetDir, "SKILL.md"))
	if err != nil {
		t.Fatalf("read pre-existing skill: %v", err)
	}
	collisions, err := skills.SyncAgent(ws, root)
	if err != nil {
		t.Fatalf("SyncAgent collision: %v", err)
	}
	if len(collisions) != 1 || collisions[0] != filepath.Join(targetDir, "SKILL.md") {
		t.Fatalf("SyncAgent collisions = %v, want [%s]", collisions, filepath.Join(targetDir, "SKILL.md"))
	}
	after, err := os.ReadFile(filepath.Join(targetDir, "SKILL.md"))
	if err != nil {
		t.Fatalf("read collided skill: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("collided skill was overwritten")
	}
	// The other folder still syncs.
	if _, err := os.Stat(filepath.Join(ws, ".claude", "skills", "openbot-data", "SKILL.md")); err != nil {
		t.Fatalf("other folder did not sync after collision: %v", err)
	}
}

func TestCheckManagedSyncAllAndInvalid(t *testing.T) {
	ws1, _, _, _, _, _ := newLibrary(t)
	ws2 := filepath.Join(t.TempDir(), "ws2")
	root := filepath.Join(t.TempDir(), "sources")
	for _, ms := range skills.ManagedSkills() {
		managedSource(t, root, ms.Slug, ms.Description)
	}
	out, err := skills.SyncAll([]skills.AgentWorkspace{
		{AgentID: "agent-1", WorkspacePath: ws1},
		{AgentID: "agent-2", WorkspacePath: ws2},
	}, root)
	if err != nil {
		t.Fatalf("SyncAll: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("SyncAll collisions = %v, want none", out)
	}
	if _, err := os.Stat(filepath.Join(ws2, ".agents", "skills", "openbot-data", "SKILL.md")); err != nil {
		t.Fatalf("SyncAll did not sync ws2: %v", err)
	}

	// A missing source root is skipped silently, not an error.
	collisions, err := skills.SyncAgent(filepath.Join(t.TempDir(), "ws3"), filepath.Join(t.TempDir(), "no-such-root"))
	if err != nil {
		t.Fatalf("SyncAgent missing root: %v", err)
	}
	if len(collisions) != 0 {
		t.Fatalf("SyncAgent missing root collisions = %v", collisions)
	}

	// A source whose first line is not `name: <slug>` is invalid.
	badRoot := filepath.Join(t.TempDir(), "bad-sources")
	managedSource(t, badRoot, "openbot-data", "Keep structured information.")
	bad, err := os.ReadFile(filepath.Join(badRoot, "openbot-data", "SKILL.md"))
	if err != nil {
		t.Fatalf("read bad source: %v", err)
	}
	bad = []byte(strings.Replace(string(bad), "name: openbot-data", `name: "openbot-data"`, 1))
	if err := os.WriteFile(filepath.Join(badRoot, "openbot-data", "SKILL.md"), bad, 0o644); err != nil {
		t.Fatalf("write bad source: %v", err)
	}
	if _, err := skills.SyncAgent(filepath.Join(t.TempDir(), "ws4"), badRoot); err == nil {
		t.Fatalf("SyncAgent invalid source: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
}
