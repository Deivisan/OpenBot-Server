package skills

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Marketplace is the installed-skills service (skill-marketplace-service.ts
// in the fork): the lock file `<workspace>/.openbot/skills-lock.json`
// plus the skill folders the agent provider reads. There is no
// marketplace catalog on this host, so install only resolves skills the
// host can reach: a folder skill already in the agent workspace, a home
// skill (copied in) or a local-library skill.
//
// ListInstalled mirrors the Bun merge: lock entries first (with state
// resolved against the workspace SKILL.md), then folder skills whose
// slug is not locked. Managed skills are not in this list (they are not
// locked and folder discovery skips their marker dirs); they appear in
// ListInstalledForChatTags, as in the Bun host.
type Marketplace struct {
	Workspaces []AgentWorkspace
	HomeDir    string
	// Library resolves local-skill ids (install and available versions).
	// Nil means no local library: local-skill operations answer
	// unsupported.
	Library *Library
	// OnChanged, when set, is called after install/uninstall/setEnabled
	// (the Bun host notifies the agent service, which emits a
	// skills-changed event).
	OnChanged func(agentID string)
}

func (m *Marketplace) workspaceFor(agentID string) (string, bool) {
	for _, ws := range m.Workspaces {
		if ws.AgentID == agentID {
			return ws.WorkspacePath, true
		}
	}
	return "", false
}

func errAgentNotFound(message string) *Error {
	return &Error{Code: "agent_not_found", Message: message, Status: 404}
}

type lockFile struct {
	Version int                    `json:"version"`
	Skills  map[string]lockedSkill `json:"skills"`
}

type lockedSkill struct {
	Slug        string   `json:"slug"`
	Name        string   `json:"name"`
	Version     int      `json:"version"`
	Enabled     bool     `json:"enabled"`
	Description string   `json:"description"`
	Files       []string `json:"files"`
}

func lockPath(workspace string) string {
	return filepath.Join(workspace, ".openbot", "skills-lock.json")
}

func readLock(workspace string) (*lockFile, error) {
	data, err := os.ReadFile(lockPath(workspace))
	if err != nil {
		if os.IsNotExist(err) {
			return &lockFile{Version: 1, Skills: map[string]lockedSkill{}}, nil
		}
		return nil, errIO(err)
	}
	var lf lockFile
	if err := json.Unmarshal(data, &lf); err != nil {
		return nil, errInvalid("skills lock file is corrupt")
	}
	if lf.Version != 1 {
		return nil, errInvalid("unsupported skills lock version")
	}
	if lf.Skills == nil {
		lf.Skills = map[string]lockedSkill{}
	}
	return &lf, nil
}

func writeLock(workspace string, lf *lockFile) error {
	if lf.Version == 0 {
		lf.Version = 1
	}
	data, err := json.Marshal(lf)
	if err != nil {
		return errIO(err)
	}
	if err := os.MkdirAll(filepath.Join(workspace, ".openbot"), 0o700); err != nil {
		return errIO(err)
	}
	return writeFileAtomic(lockPath(workspace), data, 0o600)
}

// installedState resolves the state, available version and description
// of a lock entry. The skill is installed when its SKILL.md is present
// and parses, needs-repair when it is not (or its frontmatter is
// unusable). A local skill whose library revision is newer is
// update-available; there is no marketplace on this host, so no newer
// version is ever known for other skills. `modified` is not detected —
// the host does not verify bundle hashes.
func (m *Marketplace) installedState(ws string, entry lockedSkill, skillID string) (SkillState, int, string) {
	available := entry.Version
	if IsLocalSkillID(skillID) && m.Library != nil {
		if b, err := m.Library.Get(skillID); err == nil && b.Revision > available {
			available = b.Revision
		}
	}
	dir := ""
	for _, folder := range SkillFolders {
		d := filepath.Join(ws, folder, entry.Slug)
		if _, err := os.Stat(filepath.Join(d, "SKILL.md")); err == nil {
			dir = d
			break
		}
	}
	if dir == "" {
		return StateNeedsRepair, available, entry.Description
	}
	data, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if err != nil || len(data) > MaxSkillFileBytes {
		return StateNeedsRepair, available, entry.Description
	}
	desc, problem := ReadSkillFrontmatter(string(data), entry.Slug)
	if desc == "" {
		desc = entry.Description
	}
	if problem != "" {
		return StateNeedsRepair, available, desc
	}
	if available > entry.Version {
		return StateUpdateAvailable, available, desc
	}
	return StateInstalled, available, desc
}

func (m *Marketplace) toInstalledSkill(ws string, skillID string, entry lockedSkill) InstalledSkill {
	state, available, desc := m.installedState(ws, entry, skillID)
	origin := OriginWorkspace
	if IsLocalSkillID(skillID) {
		origin = OriginLocal
	} else if IsManaged(entry.Slug) {
		origin = OriginManaged
	}
	return InstalledSkill{
		SkillID:          skillID,
		Slug:             entry.Slug,
		Name:             entry.Name,
		InstalledVersion: entry.Version,
		AvailableVersion: available,
		State:            state,
		Enabled:          entry.Enabled,
		Origin:           origin,
		Description:      desc,
	}
}

// ListInstalled returns the installed skills of an agent, sorted by name.
func (m *Marketplace) ListInstalled(agentID string) ([]InstalledSkill, error) {
	ws, ok := m.workspaceFor(agentID)
	if !ok {
		return nil, errAgentNotFound("agent not found")
	}
	lock, err := readLock(ws)
	if err != nil {
		return nil, err
	}
	var out []InstalledSkill = []InstalledSkill{}
	lockedSlugs := map[string]bool{}
	ids := make([]string, 0, len(lock.Skills))
	for id := range lock.Skills {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		entry := lock.Skills[id]
		lockedSlugs[entry.Slug] = true
		out = append(out, m.toInstalledSkill(ws, id, entry))
	}
	folders, err := DiscoverFolderSkills(ws)
	if err != nil {
		return nil, err
	}
	for _, s := range folders {
		if lockedSlugs[s.Slug] {
			continue
		}
		out = append(out, s)
	}
	sortInstalled(out)
	return out, nil
}

func sortInstalled(out []InstalledSkill) {
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].SkillID < out[j].SkillID
	})
}

// managedInstalled returns the managed skills synced into a workspace
// (marker dirs), as installed skills for the chat-tags view.
func (m *Marketplace) managedInstalled(ws string) []InstalledSkill {
	var out []InstalledSkill
	for _, ms := range ManagedSkills() {
		loc := ""
		for _, folder := range ManagedSkillFolders {
			if _, err := os.Stat(filepath.Join(ws, folder, ms.Slug, OwnershipMarker)); err == nil {
				loc = folder + "/" + ms.Slug
				break
			}
		}
		if loc == "" {
			continue
		}
		out = append(out, InstalledSkill{
			SkillID:          WorkspaceSkillID(ms.Slug),
			Slug:             ms.Slug,
			Name:             ms.Name,
			InstalledVersion: 1,
			AvailableVersion: 1,
			State:            StateInstalled,
			Enabled:          true,
			Origin:           OriginManaged,
			Description:      ms.Description,
			Location:         loc,
		})
	}
	return out
}

func listHomeFolderSkills(homeDir string, exclude map[string]bool) []InstalledSkill {
	if homeDir == "" {
		return nil
	}
	slugs, err := scanSkillDirs(filepath.Join(homeDir, HomeSkillsDir))
	if err != nil {
		return nil
	}
	var out []InstalledSkill
	for _, slug := range slugs {
		if exclude[slug] {
			continue
		}
		s := readFolderSkill(homeDir, HomeSkillsDir, slug)
		s.SkillID = HomeSkillID(slug)
		s.Location = "~/" + HomeSkillsDir + "/" + slug
		out = append(out, s)
	}
	return out
}

// sameBundle reports whether two skill directories hold identical files.
// It backs the "already installed" check: an identical target is a
// no-op re-install, a different one is a modification the caller must
// explicitly allow overwriting.
func sameBundle(a, b string) (bool, error) {
	fa, err := ListBundleFiles(a)
	if err != nil {
		return false, err
	}
	fb, err := ListBundleFiles(b)
	if err != nil {
		return false, err
	}
	if len(fa) != len(fb) {
		return false, nil
	}
	for i := range fa {
		if fa[i] != fb[i] {
			return false, nil
		}
		da, err := os.ReadFile(filepath.Join(a, fa[i]))
		if err != nil {
			return false, errIO(err)
		}
		db, err := os.ReadFile(filepath.Join(b, fb[i]))
		if err != nil {
			return false, errIO(err)
		}
		if !bytes.Equal(da, db) {
			return false, nil
		}
	}
	return true, nil
}

// ListInstalledForChatTags returns the skills the agent may use in chat,
// mirroring listInstalledForChatTags in the fork: managed skills, folder
// skills (excluding locked slugs), enabled lock entries and home skills
// (excluding slugs already usable). Folder skills with a problem are
// skipped unless includeProblems. Home skills are reported with origin
// workspace, as in the fork.
func (m *Marketplace) ListInstalledForChatTags(agentID string, includeProblems bool) ([]InstalledSkill, error) {
	ws, ok := m.workspaceFor(agentID)
	if !ok {
		return nil, errAgentNotFound("agent not found")
	}
	out := m.managedInstalled(ws)
	lock, err := readLock(ws)
	if err != nil {
		return nil, err
	}
	lockedSlugs := map[string]bool{}
	for _, entry := range lock.Skills {
		lockedSlugs[entry.Slug] = true
	}
	folders, err := DiscoverFolderSkills(ws)
	if err != nil {
		return nil, err
	}
	for _, s := range folders {
		if lockedSlugs[s.Slug] {
			continue
		}
		if s.Problem != "" && !includeProblems {
			continue
		}
		out = append(out, s)
	}
	for _, id := range sortedKeys(lock.Skills) {
		entry := lock.Skills[id]
		if !entry.Enabled {
			continue
		}
		out = append(out, m.toInstalledSkill(ws, id, entry))
	}
	usableSlugs := map[string]bool{}
	for _, s := range out {
		if s.Problem == "" {
			usableSlugs[s.Slug] = true
		}
	}
	home := listHomeFolderSkills(m.HomeDir, usableSlugs)
	homeSlugs := map[string]bool{}
	for _, s := range home {
		homeSlugs[s.Slug] = true
	}
	filtered := out[:0]
	for _, s := range out {
		if s.Problem != "" && homeSlugs[s.Slug] {
			continue
		}
		filtered = append(filtered, s)
	}
	out = append(filtered, home...)
	sortInstalled(out)
	return out, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// InstallOptions for Install.
type InstallOptions struct {
	VersionID       string
	ReplaceModified bool
}

// Install installs a skill for an agent and returns it. The skill id
// must resolve on this host: a folder skill (`workspace:<slug>`), a home
// skill (`home:<slug>`, copied into the workspace) or a local-library
// skill (`local-skill-<uuid>`). Anything else (a marketplace id) is an
// honest 400: there is no marketplace catalog on this host. A versionId
// is rejected for local skills and unsupported otherwise.
func (m *Marketplace) Install(agentID, skillID string, opts InstallOptions) (*InstalledSkill, error) {
	ws, ok := m.workspaceFor(agentID)
	if !ok {
		return nil, errAgentNotFound("agent not found")
	}
	if opts.VersionID != "" {
		if IsLocalSkillID(skillID) {
			return nil, errInvalid("local skills have no versions")
		}
		return nil, errUnsupported("marketplace versions are not available on this host")
	}
	bundle, _, err := m.resolveInstallable(ws, skillID)
	if err != nil {
		return nil, err
	}
	targetDir := filepath.Join(ws, SkillFolders[0], bundle.Slug)
	needCopy := bundle.Dir != targetDir
	if needCopy {
		if _, err := os.Stat(targetDir); err == nil {
			same, err := sameBundle(bundle.Dir, targetDir)
			if err != nil {
				return nil, err
			}
			switch {
			case same:
				needCopy = false
			case !opts.ReplaceModified:
				return nil, errConflict("a skill with this slug is already installed")
			default:
				if err := os.RemoveAll(targetDir); err != nil {
					return nil, errIO(err)
				}
			}
		}
	}
	if needCopy {
		if err := copyDir(bundle.Dir, targetDir); err != nil {
			return nil, err
		}
	}
	lock, err := readLock(ws)
	if err != nil {
		return nil, err
	}
	lock.Skills[skillID] = lockedSkill{
		Slug:        bundle.Slug,
		Name:        bundle.Name,
		Version:     bundle.Revision,
		Enabled:     true,
		Description: bundle.Description,
		Files:       bundle.Files,
	}
	if err := writeLock(ws, lock); err != nil {
		return nil, err
	}
	if m.OnChanged != nil {
		m.OnChanged(agentID)
	}
	return m.installedSkill(agentID, skillID)
}

// resolveInstallable resolves an installable skill id to its bundle and
// origin. A managed folder skill keeps origin managed.
func (m *Marketplace) resolveInstallable(ws, skillID string) (*Bundle, SkillOrigin, error) {
	switch {
	case strings.HasPrefix(skillID, "workspace:"):
		slug := strings.TrimPrefix(skillID, "workspace:")
		if !ValidSlug(slug) {
			return nil, "", errInvalid("invalid skill id")
		}
		for _, folder := range SkillFolders {
			dir := filepath.Join(ws, folder, slug)
			if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err == nil {
				b, err := ParseBundleDir(dir)
				if err != nil {
					return nil, "", err
				}
				origin := OriginWorkspace
				if IsManaged(slug) {
					origin = OriginManaged
				}
				return b, origin, nil
			}
		}
		return nil, "", errNotFound("skill not found")
	case IsHomeSkillID(skillID):
		slug := strings.TrimPrefix(skillID, HomeSkillPrefix)
		if !ValidSlug(slug) {
			return nil, "", errInvalid("invalid skill id")
		}
		b, err := ParseBundleDir(filepath.Join(m.HomeDir, HomeSkillsDir, slug))
		if err != nil {
			return nil, "", err
		}
		return b, OriginWorkspace, nil
	case IsLocalSkillID(skillID):
		if m.Library == nil {
			return nil, "", errUnsupported("local skill library is not available")
		}
		b, err := m.Library.Get(skillID)
		if err != nil {
			return nil, "", err
		}
		return b, OriginLocal, nil
	default:
		return nil, "", errUnsupported("no marketplace catalog on this host")
	}
}

// InstallLocal installs a local-library skill at the given revision
// (the learner's install step). The revision must be the library's
// current one.
func (m *Marketplace) InstallLocal(agentID, skillID string, revision int) (*InstalledSkill, error) {
	if m.Library == nil {
		return nil, errUnsupported("local skill library is not available")
	}
	b, err := m.Library.Get(skillID)
	if err != nil {
		return nil, err
	}
	if b.Revision != revision {
		return nil, errNotFound("skill revision not found")
	}
	// A learner re-install is host-driven: the workspace copy is stale
	// by definition, so replacing it is always allowed.
	return m.Install(agentID, skillID, InstallOptions{ReplaceModified: true})
}

// Uninstall removes the lock entry only; the skill files stay on disk,
// so the skill shows up again as a folder skill.
func (m *Marketplace) Uninstall(agentID, skillID string) error {
	ws, ok := m.workspaceFor(agentID)
	if !ok {
		return errAgentNotFound("agent not found")
	}
	lock, err := readLock(ws)
	if err != nil {
		return err
	}
	if _, ok := lock.Skills[skillID]; !ok {
		return errNotFound("skill is not installed")
	}
	delete(lock.Skills, skillID)
	if err := writeLock(ws, lock); err != nil {
		return err
	}
	if m.OnChanged != nil {
		m.OnChanged(agentID)
	}
	return nil
}

// SetEnabled enables or disables an installed skill. Enable/disable is
// a lock flag on this host (the Bun host moves the folder to a disabled
// directory; the wire shape is the same).
func (m *Marketplace) SetEnabled(agentID, skillID string, enabled bool) (*InstalledSkill, error) {
	ws, ok := m.workspaceFor(agentID)
	if !ok {
		return nil, errAgentNotFound("agent not found")
	}
	lock, err := readLock(ws)
	if err != nil {
		return nil, err
	}
	entry, ok := lock.Skills[skillID]
	if !ok {
		return nil, errNotFound("skill is not installed")
	}
	entry.Enabled = enabled
	lock.Skills[skillID] = entry
	if err := writeLock(ws, lock); err != nil {
		return nil, err
	}
	if m.OnChanged != nil {
		m.OnChanged(agentID)
	}
	return m.installedSkill(agentID, skillID)
}

// LockedSkillIDs returns the locked skill ids of an agent (the chat-tags
// limit check compares their count with MaxAgentSkills).
func (m *Marketplace) LockedSkillIDs(agentID string) ([]string, error) {
	ws, ok := m.workspaceFor(agentID)
	if !ok {
		return nil, errAgentNotFound("agent not found")
	}
	lock, err := readLock(ws)
	if err != nil {
		return nil, err
	}
	return sortedKeys(lock.Skills), nil
}

func (m *Marketplace) installedSkill(agentID, skillID string) (*InstalledSkill, error) {
	installed, err := m.ListInstalled(agentID)
	if err != nil {
		return nil, err
	}
	for i := range installed {
		if installed[i].SkillID == skillID {
			return &installed[i], nil
		}
	}
	return nil, errNotFound("skill is not installed")
}

// DiscoverFolderSkills lists the folder skills of a workspace: every
// skill folder in provider order, first folder wins per slug. A skill
// whose SKILL.md is unreadable or whose frontmatter is unusable is
// reported with a problem instead of being dropped.
func DiscoverFolderSkills(workspacePath string) ([]InstalledSkill, error) {
	found := map[string]string{}
	for _, folder := range SkillFolders {
		slugs, err := scanSkillDirs(filepath.Join(workspacePath, folder))
		if err != nil {
			continue
		}
		for _, slug := range slugs {
			if _, ok := found[slug]; !ok {
				found[slug] = folder
			}
		}
	}
	out := make([]InstalledSkill, 0, len(found))
	for slug, folder := range found {
		out = append(out, readFolderSkill(workspacePath, folder, slug))
	}
	sortInstalled(out)
	return out, nil
}

func readFolderSkill(workspace, folder, slug string) InstalledSkill {
	skill := InstalledSkill{
		SkillID:          WorkspaceSkillID(slug),
		Slug:             slug,
		Name:             slug,
		InstalledVersion: 1,
		AvailableVersion: 1,
		State:            StateInstalled,
		Enabled:          true,
		Origin:           OriginWorkspace,
		Location:         folder + "/" + slug,
	}
	dir := filepath.Join(workspace, folder, slug)
	data, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if err != nil {
		skill.State = StateNeedsRepair
		skill.Problem = "skill file unreadable"
		return skill
	}
	if len(data) > MaxSkillFileBytes {
		skill.State = StateNeedsRepair
		skill.Problem = "skill file too large"
		return skill
	}
	desc, problem := ReadSkillFrontmatter(string(data), slug)
	skill.Description = desc
	if problem != "" {
		skill.State = StateNeedsRepair
		skill.Problem = problem
	}
	return skill
}

// copyDir copies a directory tree, skipping symlinks and preserving
// file modes.
func copyDir(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return errIO(err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return errIO(err)
	}
	for _, e := range entries {
		s := filepath.Join(src, e.Name())
		d := filepath.Join(dst, e.Name())
		if e.IsDir() {
			if err := copyDir(s, d); err != nil {
				return err
			}
			continue
		}
		if e.Type()&os.ModeSymlink != 0 {
			continue
		}
		st, err := os.Stat(s)
		if err != nil {
			return errIO(err)
		}
		data, err := os.ReadFile(s)
		if err != nil {
			return errIO(err)
		}
		if err := os.WriteFile(d, data, st.Mode().Perm()); err != nil {
			return errIO(err)
		}
	}
	return nil
}
