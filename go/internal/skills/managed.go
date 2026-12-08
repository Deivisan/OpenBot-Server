package skills

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Managed skill slugs (managed-skill-service.ts in the fork).
const (
	SiteHostingSlug  = "openbot-site-hosting"
	SkillCreatorSlug = "openbot-skill-creator"
	DataSkillSlug    = "openbot-data"
)

// ManagedSkillFolders are the workspace folders managed skills sync
// into (MANAGED_SKILL_FOLDERS in the contracts).
var ManagedSkillFolders = [...]string{".agents/skills", ".claude/skills"}

// ManagedSkill is one bundled managed skill. Name and description come
// from the bundled SKILL.md frontmatter (resources/managed-skills in
// the fork).
type ManagedSkill struct {
	Slug        string
	Name        string
	Description string
}

// ManagedSkills returns the managed skills, in sync order.
func ManagedSkills() []ManagedSkill {
	return []ManagedSkill{
		{
			Slug: SiteHostingSlug,
			Name: SiteHostingSlug,
			Description: "Build, publish, replace, list, and delete small static websites hosted by OpenBot. " +
				"Use when the user asks to host or manage a site on openbot.site.",
		},
		{
			Slug: SkillCreatorSlug,
			Name: SkillCreatorSlug,
			Description: "Create or revise a reusable local OpenBot skill when the user asks to save a workflow as a skill. " +
				"Use the local skill tools to register it. Do not use for ordinary one-off tasks.",
		},
		{
			Slug: DataSkillSlug,
			Name: DataSkillSlug,
			Description: "Keep structured information in the shared database that every OpenBot agent reads and writes. " +
				"Use when you must look up, update, or count records such as people, tasks, messages, or results across turns.",
		},
	}
}

// IsManaged reports whether a slug is a managed skill.
func IsManaged(slug string) bool {
	switch slug {
	case SiteHostingSlug, SkillCreatorSlug, DataSkillSlug:
		return true
	}
	return false
}

// SyncAgent syncs the managed skills into one agent workspace from
// their bundled sources under sourceRoot
// (<sourceRoot>/<slug>/SKILL.md). A missing source is skipped (the Bun
// service skips an absent source instead of failing). A target whose
// directory exists without the ownership marker and whose content
// differs is a collision: it is preserved and reported, not
// overwritten. It returns the collision targets; IO failures are
// reported after the remaining skills were attempted.
func SyncAgent(workspacePath, sourceRoot string) ([]string, error) {
	var collisions []string
	var firstErr error
	for _, ms := range ManagedSkills() {
		src, err := os.ReadFile(filepath.Join(sourceRoot, ms.Slug, "SKILL.md"))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			if firstErr == nil {
				firstErr = errIO(err)
			}
			continue
		}
		if !strings.HasPrefix(string(src), "---\nname: "+ms.Slug+"\n") {
			if firstErr == nil {
				firstErr = errInvalid("managed skill " + ms.Slug + " is invalid")
			}
			continue
		}
		for _, folder := range ManagedSkillFolders {
			targetDir := filepath.Join(workspacePath, folder, ms.Slug)
			target := filepath.Join(targetDir, "SKILL.md")
			marker := filepath.Join(targetDir, OwnershipMarker)
			if _, err := os.Stat(marker); err == nil {
				if err := writeManaged(targetDir, target, marker, src, ms.Slug); err != nil && firstErr == nil {
					firstErr = err
				}
				continue
			}
			if cur, err := os.ReadFile(target); err == nil {
				if string(cur) == string(src) {
					continue
				}
				collisions = append(collisions, target)
				continue
			}
			if err := writeManaged(targetDir, target, marker, src, ms.Slug); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return collisions, firstErr
}

func writeManaged(dir, target, marker string, content []byte, slug string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return errIO(err)
	}
	if err := os.WriteFile(target, content, 0o644); err != nil {
		return errIO(err)
	}
	// Only the marker's presence is checked (folder discovery skips
	// marked directories); the content names the owner.
	mark := `{"managed":true,"slug":` + strconv.Quote(slug) + `}` + "\n"
	if err := os.WriteFile(marker, []byte(mark), 0o644); err != nil {
		return errIO(err)
	}
	return nil
}

// SyncAll syncs the managed skills into every workspace. It returns the
// collision targets per agent id.
func SyncAll(workspaces []AgentWorkspace, sourceRoot string) (map[string][]string, error) {
	out := map[string][]string{}
	var firstErr error
	for _, ws := range workspaces {
		collisions, err := SyncAgent(ws.WorkspacePath, sourceRoot)
		if len(collisions) > 0 {
			out[ws.AgentID] = collisions
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return out, firstErr
}
