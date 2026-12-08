package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiscoverFolderSkills(t *testing.T) {
	ws := t.TempDir()
	writeSkill(t, filepath.Join(ws, ".opencode", "skills", "good"), "good", "Good skill.", "G")
	writeSkill(t, filepath.Join(ws, ".agents", "skills", "bad"), "other-name", "Bad skill.", "B")
	bigDir := filepath.Join(ws, ".claude", "skills", "big")
	writeSkill(t, bigDir, "big", "Big.", "B")
	if err := os.WriteFile(filepath.Join(bigDir, "SKILL.md"), []byte(strings.Repeat("x", MaxSkillFileBytes+1)), 0o644); err != nil {
		t.Fatal(err)
	}
	skills, err := DiscoverFolderSkills(ws)
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 3 {
		t.Fatalf("skills = %v", skills)
	}
	bySlug := map[string]InstalledSkill{}
	for _, s := range skills {
		bySlug[s.Slug] = s
	}
	if s := bySlug["good"]; s.State != StateInstalled || s.Problem != "" {
		t.Fatalf("good = %+v", s)
	}
	if s := bySlug["bad"]; s.State != StateNeedsRepair || s.Problem != ProblemNameMismatch {
		t.Fatalf("bad = %+v", s)
	}
	if s := bySlug["big"]; s.State != StateNeedsRepair || s.Problem != "skill file too large" {
		t.Fatalf("big = %+v", s)
	}
}

func TestMarketplaceInstallUninstall(t *testing.T) {
	home := t.TempDir()
	ws := t.TempDir()
	writeSkill(t, filepath.Join(ws, ".opencode", "skills", "alpha"), "alpha", "Alpha.", "A")
	mp := &Marketplace{Workspaces: []AgentWorkspace{{AgentID: "a1", WorkspacePath: ws}}, HomeDir: home}
	installed, err := mp.ListInstalled("a1")
	if err != nil {
		t.Fatal(err)
	}
	if len(installed) != 1 || installed[0].SkillID != "workspace:alpha" {
		t.Fatalf("installed = %v", installed)
	}
	got, err := mp.Install("a1", "workspace:alpha", InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.SkillID != "workspace:alpha" || !got.Enabled || got.State != StateInstalled {
		t.Fatalf("installed skill = %+v", got)
	}
	installed, err = mp.ListInstalled("a1")
	if err != nil || len(installed) != 1 {
		t.Fatalf("installed after install = %v, err = %v", installed, err)
	}
	got, err = mp.SetEnabled("a1", "workspace:alpha", false)
	if err != nil {
		t.Fatal(err)
	}
	if got.Enabled {
		t.Fatal("expected disabled")
	}
	ids, err := mp.LockedSkillIDs("a1")
	if err != nil || len(ids) != 1 || ids[0] != "workspace:alpha" {
		t.Fatalf("locked ids = %v, err = %v", ids, err)
	}
	if err := mp.Uninstall("a1", "workspace:alpha"); err != nil {
		t.Fatal(err)
	}
	installed, err = mp.ListInstalled("a1")
	if err != nil || len(installed) != 1 || installed[0].SkillID != "workspace:alpha" {
		t.Fatalf("installed after uninstall = %v, err = %v", installed, err)
	}
	if _, err := mp.ListInstalled("nope"); err == nil {
		t.Fatal("expected error for an unknown agent")
	}
	if _, err := mp.Install("a1", "marketplace-skill-123", InstallOptions{}); err == nil {
		t.Fatal("expected error for a marketplace id")
	}
	if err := mp.Uninstall("a1", "workspace:alpha"); err == nil {
		t.Fatal("expected error uninstalling a skill that is not locked")
	}
}

func TestMarketplaceInstallHomeSkill(t *testing.T) {
	home := t.TempDir()
	ws := t.TempDir()
	writeSkill(t, filepath.Join(home, ".agents", "skills", "home-one"), "home-one", "Home one.", "H")
	mp := &Marketplace{Workspaces: []AgentWorkspace{{AgentID: "a1", WorkspacePath: ws}}, HomeDir: home}
	got, err := mp.Install("a1", "home:home-one", InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.SkillID != "home:home-one" {
		t.Fatalf("installed skill = %+v", got)
	}
	if _, err := os.Stat(filepath.Join(ws, ".opencode", "skills", "home-one", "SKILL.md")); err != nil {
		t.Fatal("home skill was not copied into the workspace")
	}
	installed, err := mp.ListInstalled("a1")
	if err != nil || len(installed) != 1 || installed[0].SkillID != "home:home-one" {
		t.Fatalf("installed = %v, err = %v", installed, err)
	}
}

func TestMarketplaceChatTags(t *testing.T) {
	home := t.TempDir()
	ws := t.TempDir()
	src := t.TempDir()
	writeSkill(t, filepath.Join(ws, ".opencode", "skills", "alpha"), "alpha", "Alpha.", "A")
	writeSkill(t, filepath.Join(home, ".agents", "skills", "home-one"), "home-one", "Home one.", "H")
	for _, ms := range ManagedSkills() {
		writeManagedSource(t, filepath.Join(src, ms.Slug), ms.Slug, ms.Description)
	}
	if _, err := SyncAgent(ws, src); err != nil {
		t.Fatal(err)
	}
	mp := &Marketplace{Workspaces: []AgentWorkspace{{AgentID: "a1", WorkspacePath: ws}}, HomeDir: home}
	installed, err := mp.ListInstalled("a1")
	if err != nil {
		t.Fatal(err)
	}
	if len(installed) != 1 || installed[0].Slug != "alpha" {
		t.Fatalf("admin list = %v", installed)
	}
	tags, err := mp.ListInstalledForChatTags("a1", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != 5 {
		t.Fatalf("chat tags = %v", tags)
	}
	for _, s := range tags {
		if IsManaged(s.Slug) && s.Origin != OriginManaged {
			t.Fatalf("managed origin = %q", s.Origin)
		}
	}
}

func TestMarketplaceUpdateAvailable(t *testing.T) {
	ws := t.TempDir()
	root := t.TempDir()
	lib := &Library{Root: root, Workspaces: []AgentWorkspace{{AgentID: "a1", WorkspacePath: ws}}}
	mp := &Marketplace{Workspaces: lib.Workspaces, Library: lib}
	ln := &Learner{Library: lib, Install: mp}
	ev, err := ln.Create("a1", Draft{Action: DraftCreate, Name: "learned", Description: "Learned.", Instructions: "Do it."})
	if err != nil {
		t.Fatal(err)
	}
	installed, err := mp.ListInstalled("a1")
	if err != nil || len(installed) != 1 || installed[0].State != StateInstalled {
		t.Fatalf("installed = %v, err = %v", installed, err)
	}
	// The library gains a newer revision WITHOUT a re-install (e.g. the
	// skill was revised by another agent): the installed skill becomes
	// update-available.
	b, err := lib.Get(ev.SkillID)
	if err != nil {
		t.Fatal(err)
	}
	text := SkillMarkdown(b.Name, "New.", "New.")
	if err := os.WriteFile(filepath.Join(b.Dir, "SKILL.md"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeRevision(b.Dir, 2); err != nil {
		t.Fatal(err)
	}
	installed, err = mp.ListInstalled("a1")
	if err != nil || len(installed) != 1 || installed[0].State != StateUpdateAvailable {
		t.Fatalf("installed after revise = %v, err = %v", installed, err)
	}
	if installed[0].AvailableVersion != 2 || installed[0].InstalledVersion != 1 {
		t.Fatalf("versions = %d/%d", installed[0].InstalledVersion, installed[0].AvailableVersion)
	}
}
