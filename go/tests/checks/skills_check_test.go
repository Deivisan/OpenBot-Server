// Check: Skills (#12) — hermetic proof of the skills stack.
//
// Mirrors the in-process half of packages/server-headless/scripts/skills-check.ts
// (fork, pin e65d5921e7): a fixture SKILL.md bundle is created in the local
// library, listed, installed into a fake agent workspace, shown in
// listInstalled, toggled off/on, the managed skill syncs into the workspace,
// and the skill-learning preference round-trips. No network, no LLM.
//
// ASSUMED INTERFACE (package internal/skills — does not exist yet at this
// base; written by a parallel lane — the coordinator adjusts this check at
// merge time if the real API differs):
//
//	type Skill struct { ID, Slug, Name, Description, Version string }
//	type InstalledSkill struct { SkillID, Slug string; Enabled bool }
//	type Preference struct { Mode string } // "automatic" | "off" | ...
//
//	func NewLibrary(root string) (*Library, error)
//	func (l *Library) CreateFromBundle(bundle []byte) (Skill, error)
//	  // bundle is a zip holding a SKILL.md (see skillBundleZip in helpers).
//	func (l *Library) List() ([]Skill, error)
//
//	func NewService(lib *Library, workspace func(agentID string) (string, error)) (*Service, error)
//	func (s *Service) InstallLocal(agentID, skillID, revision string) (InstalledSkill, error)
//	func (s *Service) ListInstalled(agentID string) ([]InstalledSkill, error)
//	func (s *Service) SetEnabled(agentID, skillID string, enabled bool) (InstalledSkill, error)
//
//	func SyncManagedSkill(workspacePath, sourceDir string) error
//	  // copies <sourceDir>/SKILL.md to
//	  // <workspacePath>/.agents/skills/openbot-data/SKILL.md
//
//	func NewPreferenceStore(path string) (*PreferenceStore, error)
//	func (p *PreferenceStore) Load() error
//	func (p *PreferenceStore) Get() Preference // default Mode is "automatic"
//	func (p *PreferenceStore) Set(Preference) error
//
// The boot/HTTP half of the Bun check (POST /v1/admin/skills/* over
// loopback) is NOT covered here — the P3 routes are not wired yet; it
// belongs to the remote-e2e / integration gate.
package checks_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
)

func TestCheckSkills(t *testing.T) {
	work := newScratchDir(t)
	workspace := filepath.Join(work, "agent-workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("create agent workspace: %v", err)
	}
	agentID := "agent-probe"

	lib, err := skills.NewLibrary(filepath.Join(work, "local-skills"))
	if err != nil {
		t.Fatalf("NewLibrary: %v", err)
	}

	// Library create. This is setup for the rest of the check, so it runs
	// in the parent body: a failure here stops the whole test with a clear
	// message instead of cascading confusing failures into the subtests.
	created, err := lib.CreateFromBundle(skillBundleZip(t, "probe-skill", "Probe skill used by the headless skills check."))
	if err != nil {
		t.Fatalf("library create (CreateFromBundle): %v", err)
	}
	if created.Slug != "probe-skill" {
		t.Fatalf("created skill slug = %q, want %q", created.Slug, "probe-skill")
	}
	if !strings.HasPrefix(created.ID, "local-skill-") {
		t.Fatalf("created skill id = %q, want prefix %q", created.ID, "local-skill-")
	}

	svc, err := skills.NewService(lib, func(id string) (string, error) {
		if id != agentID {
			return "", fmt.Errorf("workspace resolver called for unknown agent %q", id)
		}
		return workspace, nil
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	t.Run("library list", func(t *testing.T) {
		listed, err := lib.List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		found := false
		for _, s := range listed {
			if s.ID == created.ID {
				found = true
			}
		}
		if !found {
			t.Fatalf("library list (%d skills) does not contain %q", len(listed), created.ID)
		}
	})

	t.Run("installLocal", func(t *testing.T) {
		installed, err := svc.InstallLocal(agentID, created.ID, created.Version)
		if err != nil {
			t.Fatalf("InstallLocal: %v", err)
		}
		if installed.SkillID != created.ID || !installed.Enabled {
			t.Fatalf("installed = %+v, want skillId %q enabled=true", installed, created.ID)
		}
	})

	t.Run("listInstalled contains the skill", func(t *testing.T) {
		installed, err := svc.ListInstalled(agentID)
		if err != nil {
			t.Fatalf("ListInstalled: %v", err)
		}
		found := false
		for _, s := range installed {
			if s.SkillID == created.ID {
				found = true
			}
		}
		if !found {
			t.Fatalf("listInstalled (%d) does not contain %q", len(installed), created.ID)
		}
	})

	t.Run("setEnabled off then on", func(t *testing.T) {
		off, err := svc.SetEnabled(agentID, created.ID, false)
		if err != nil {
			t.Fatalf("SetEnabled(false): %v", err)
		}
		if off.Enabled {
			t.Fatalf("SetEnabled(false) returned enabled=true")
		}
		on, err := svc.SetEnabled(agentID, created.ID, true)
		if err != nil {
			t.Fatalf("SetEnabled(true): %v", err)
		}
		if !on.Enabled {
			t.Fatalf("SetEnabled(true) returned enabled=false")
		}
	})

	t.Run("managed skill syncs into the workspace", func(t *testing.T) {
		source := filepath.Join(work, "managed-source")
		if err := os.MkdirAll(source, 0o755); err != nil {
			t.Fatalf("create managed source dir: %v", err)
		}
		managedMD := "---\nname: openbot-data\ndescription: Managed data skill.\n---\n\n# openbot-data\n"
		if err := os.WriteFile(filepath.Join(source, "SKILL.md"), []byte(managedMD), 0o644); err != nil {
			t.Fatalf("write managed SKILL.md: %v", err)
		}
		if err := skills.SyncManagedSkill(workspace, source); err != nil {
			t.Fatalf("SyncManagedSkill: %v", err)
		}
		synced := filepath.Join(workspace, ".agents", "skills", "openbot-data", "SKILL.md")
		if _, err := os.Stat(synced); err != nil {
			t.Fatalf("managed skill not synced to %s: %v", synced, err)
		}
	})

	t.Run("skill-learning preference round-trip", func(t *testing.T) {
		prefPath := filepath.Join(work, "openbot-skill-learning-v1.json")
		pref, err := skills.NewPreferenceStore(prefPath)
		if err != nil {
			t.Fatalf("NewPreferenceStore: %v", err)
		}
		if err := pref.Load(); err != nil {
			t.Fatalf("PreferenceStore.Load: %v", err)
		}
		if got := pref.Get().Mode; got != "automatic" {
			t.Fatalf("default preference mode = %q, want %q", got, "automatic")
		}
		if err := pref.Set(skills.Preference{Mode: "off"}); err != nil {
			t.Fatalf("PreferenceStore.Set(off): %v", err)
		}
		reloaded, err := skills.NewPreferenceStore(prefPath)
		if err != nil {
			t.Fatalf("NewPreferenceStore (reload): %v", err)
		}
		if err := reloaded.Load(); err != nil {
			t.Fatalf("PreferenceStore.Load (reload): %v", err)
		}
		if got := reloaded.Get().Mode; got != "off" {
			t.Fatalf("reloaded preference mode = %q, want %q", got, "off")
		}
	})
}
