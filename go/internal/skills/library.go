package skills

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// MaxBundleFiles is the most files a skill bundle may hold
// (skill-package.ts MAX_FILES).
const MaxBundleFiles = 200

// OwnershipMarker is the file marking a directory as a managed-skill
// copy (SKILL_OWNERSHIP_MARKER in the fork). Folder discovery skips
// directories carrying it: managed skills are listed by the managed
// service, not by scanning.
const OwnershipMarker = ".openbot-managed.json"

func errIO(err error) *Error {
	return &Error{Code: "io_error", Message: err.Error(), Status: 500}
}

// Bundle is a parsed skill bundle: a directory holding a SKILL.md file
// (plus optional extra files).
type Bundle struct {
	Slug         string
	Name         string
	Description  string
	Instructions string
	AllowedTools []string
	Files        []string // relative paths, sorted
	Dir          string   // absolute directory holding the bundle
	Revision     int      // library revision (1 for folder skills)
}

// ParseBundleDir reads and parses the skill bundle in dir.
func ParseBundleDir(dir string) (*Bundle, error) {
	text, err := readSkillFile(dir)
	if err != nil {
		return nil, err
	}
	b, err := ParseSkillMarkdown(text)
	if err != nil {
		return nil, err
	}
	files, err := ListBundleFiles(dir)
	if err != nil {
		return nil, err
	}
	b.Files = files
	b.Dir = dir
	b.Revision = 1
	return b, nil
}

func readSkillFile(dir string) (string, error) {
	path := filepath.Join(dir, "SKILL.md")
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", errNotFound("skill file not found")
		}
		return "", errIO(err)
	}
	if st.Size() > MaxSkillFileBytes {
		return "", errInvalid("skill file is too large")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", errIO(err)
	}
	return string(data), nil
}

func isRuntimeCacheFolder(name string) bool {
	switch name {
	case "__pycache__", ".pytest_cache", ".mypy_cache", ".ruff_cache":
		return true
	}
	return false
}

var errTooManyFiles = errors.New("skill bundle has too many files")

// ListBundleFiles returns the relative file paths of a bundle directory,
// sorted, skipping version-control, dependency and runtime-cache
// directories, symlinks and Finder metadata (skill-package.ts).
func ListBundleFiles(dir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" || name == "node_modules" || isRuntimeCacheFolder(name) {
				return filepath.SkipDir
			}
			return nil
		}
		if name == ".DS_Store" {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		files = append(files, filepath.ToSlash(rel))
		if len(files) > MaxBundleFiles {
			return errTooManyFiles
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errTooManyFiles) {
			return nil, errInvalid("skill bundle has too many files")
		}
		return nil, errIO(err)
	}
	sort.Strings(files)
	return files, nil
}

// AgentWorkspace is one agent and its workspace directory.
type AgentWorkspace struct {
	AgentID       string
	WorkspacePath string
}

// Library is the local skill library: the union of the known skills —
// every agent workspace's skill folders plus the home skills dir
// (skills.rs in the Rust blueprint). A skill id is `workspace:<slug>`,
// `home:<slug>` or `local-skill-<uuid>` (a bundle published into Root).
type Library struct {
	// Root holds published local skills: <Root>/local-skill-<uuid>/SKILL.md
	// plus removed.json (the ids Delete recorded).
	Root       string
	Workspaces []AgentWorkspace
	HomeDir    string
}

// scanSkillDirs returns the slugs (directory names) under a skills
// folder that look like skills: directories with a SKILL.md file,
// skipping dot names, ".openbot-" names and managed-skill copies. At
// most MaxSkillsPerFolder, sorted. A missing folder is not an error.
func scanSkillDirs(folder string) ([]string, error) {
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil, err
	}
	var slugs []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || strings.HasPrefix(name, ".") || strings.Contains(name, ".openbot-") {
			continue
		}
		if _, err := os.Stat(filepath.Join(folder, name, "SKILL.md")); err != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(folder, name, OwnershipMarker)); err == nil {
			continue
		}
		slugs = append(slugs, name)
		if len(slugs) >= MaxSkillsPerFolder {
			break
		}
	}
	sort.Strings(slugs)
	return slugs, nil
}

func appendAgent(s *LibrarySkill, agentID string) {
	for _, id := range s.AgentIDs {
		if id == agentID {
			return
		}
	}
	s.AgentIDs = append(s.AgentIDs, agentID)
}

func (l *Library) describeSkill(root, folder, slug string) string {
	data, err := os.ReadFile(filepath.Join(root, folder, slug, "SKILL.md"))
	if err != nil || len(data) > MaxSkillFileBytes {
		return ""
	}
	desc, _ := ReadSkillFrontmatter(string(data), slug)
	return desc
}

// List returns the known library skills, sorted by name. Managed skills
// are excluded (the Bun library filters them out); removed ids (see
// Delete) are not reported.
func (l *Library) List() ([]LibrarySkill, error) {
	removed, err := l.loadRemoved()
	if err != nil {
		return nil, err
	}
	byID := map[string]*LibrarySkill{}
	for _, ws := range l.Workspaces {
		for _, folder := range SkillFolders {
			slugs, err := scanSkillDirs(filepath.Join(ws.WorkspacePath, folder))
			if err != nil {
				continue
			}
			for _, slug := range slugs {
				if IsManaged(slug) {
					continue
				}
				id := WorkspaceSkillID(slug)
				if removed[id] {
					continue
				}
				if s, ok := byID[id]; ok {
					appendAgent(s, ws.AgentID)
					continue
				}
				byID[id] = &LibrarySkill{
					ID:          id,
					Name:        slug,
					Description: l.describeSkill(ws.WorkspacePath, folder, slug),
					AgentIDs:    []string{ws.AgentID},
				}
			}
		}
	}
	if l.HomeDir != "" {
		slugs, _ := scanSkillDirs(filepath.Join(l.HomeDir, HomeSkillsDir))
		for _, slug := range slugs {
			if IsManaged(slug) {
				continue
			}
			id := HomeSkillID(slug)
			if removed[id] {
				continue
			}
			if _, ok := byID[id]; ok {
				continue
			}
			byID[id] = &LibrarySkill{
				ID:          id,
				Name:        slug,
				Description: l.describeSkill(l.HomeDir, HomeSkillsDir, slug),
				AgentIDs:    []string{},
			}
		}
	}
	out := make([]LibrarySkill, 0, len(byID))
	for _, s := range byID {
		if s.AgentIDs == nil {
			s.AgentIDs = []string{}
		}
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Get resolves a library skill id to its bundle.
func (l *Library) Get(id string) (*Bundle, error) {
	switch {
	case IsLocalSkillID(id):
		dir := filepath.Join(l.Root, id)
		b, err := ParseBundleDir(dir)
		if err != nil {
			return nil, err
		}
		b.Revision = l.revisionOf(dir)
		return b, nil
	case IsHomeSkillID(id):
		slug := strings.TrimPrefix(id, HomeSkillPrefix)
		if !ValidSlug(slug) {
			return nil, errInvalid("invalid skill id")
		}
		return ParseBundleDir(filepath.Join(l.HomeDir, HomeSkillsDir, slug))
	case strings.HasPrefix(id, "workspace:"):
		slug := strings.TrimPrefix(id, "workspace:")
		if !ValidSlug(slug) {
			return nil, errInvalid("invalid skill id")
		}
		for _, ws := range l.Workspaces {
			for _, folder := range SkillFolders {
				dir := filepath.Join(ws.WorkspacePath, folder, slug)
				if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err == nil {
					return ParseBundleDir(dir)
				}
			}
		}
		return nil, errNotFound("skill not found")
	default:
		return nil, errInvalid("invalid skill id")
	}
}

func (l *Library) revisionOf(dir string) int {
	data, err := os.ReadFile(filepath.Join(dir, "revision.json"))
	if err != nil {
		return 1
	}
	var v struct {
		Revision int `json:"revision"`
	}
	if json.Unmarshal(data, &v) != nil || v.Revision < 1 {
		return 1
	}
	return v.Revision
}

// SlugTaken reports whether a local-library bundle with this slug
// already exists in the library root (the learner's name-taken check).
func (l *Library) SlugTaken(slug string) (bool, error) {
	entries, err := os.ReadDir(l.Root)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, errIO(err)
	}
	for _, e := range entries {
		if !e.IsDir() || !IsLocalSkillID(e.Name()) {
			continue
		}
		b, err := ParseBundleDir(filepath.Join(l.Root, e.Name()))
		if err != nil {
			continue
		}
		if b.Slug == slug {
			return true, nil
		}
	}
	return false, nil
}

// Delete removes local-skill bundles and records every id so the scan
// stops reporting it (skills.rs: the `skill-library-removed` section).
// Folder skills keep their files on disk; only the id is recorded.
func (l *Library) Delete(ids []string) error {
	if len(ids) == 0 {
		return errInvalid("no skill ids")
	}
	if len(ids) > MaxLibraryDelete {
		return errInvalid("too many skill ids")
	}
	removed, err := l.loadRemoved()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if id == "" || !utf16LenOK(id, MaxSkillIDLen) {
			return errInvalid("invalid skill id")
		}
		if IsLocalSkillID(id) {
			_ = os.RemoveAll(filepath.Join(l.Root, id))
		}
		removed[id] = true
	}
	return l.saveRemoved(removed)
}

func (l *Library) removedPath() string {
	return filepath.Join(l.Root, "removed.json")
}

type removedFile struct {
	Removed []string `json:"removed"`
}

func (l *Library) loadRemoved() (map[string]bool, error) {
	out := map[string]bool{}
	data, err := os.ReadFile(l.removedPath())
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, errIO(err)
	}
	var f removedFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, errInvalid("removed-skills file is corrupt")
	}
	for _, id := range f.Removed {
		out[id] = true
	}
	return out, nil
}

func (l *Library) saveRemoved(removed map[string]bool) error {
	ids := make([]string, 0, len(removed))
	for id := range removed {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	data, err := json.Marshal(removedFile{Removed: ids})
	if err != nil {
		return errIO(err)
	}
	if err := os.MkdirAll(l.Root, 0o700); err != nil {
		return errIO(err)
	}
	return writeFileAtomic(l.removedPath(), data, 0o600)
}

// writeFileAtomic writes data to path via a temp file in the same
// directory plus fsync and rename, so a crash never leaves a torn file.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return errIO(err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return errIO(err)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return errIO(err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return errIO(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return errIO(err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return errIO(err)
	}
	return nil
}

// newUUID returns a random RFC 4122 version 4 UUID, for local-skill ids.
func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", errIO(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	s := hex.EncodeToString(b[:])
	return s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:32], nil
}
