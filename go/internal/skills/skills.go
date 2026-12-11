// Package skills is the Go host's Skills surface (wave2, P3 item 1): the
// local skill library (SKILL.md bundles), the marketplace service
// (installed skills per agent), managed skills, the skill-learning
// preference and the learner, plus the GitHub skill reader.
//
// Sources of truth (see docs/go-migration-prompt.md, P3 item 1):
//   - Wire contracts: skill-library-v1.ts, skills-admin-v1.ts,
//     skill-learning-v1.ts, skill-problems-v1.ts, skills-events-v1.ts and
//     github-skills-v1.ts in packages/contracts/src/team-protocol/ (fork,
//     pin e65d5921e7). The six capabilities are all served by this package:
//     install answers 400 only for a skill id the host cannot resolve,
//     which is the honest "not available here", not a broken route.
//   - Reference behavior: the Bun host (src/main/local-skill-library.ts,
//     skill-marketplace-service.ts, managed-skill-service.ts,
//     skill-learning-preference-store.ts, local-skill-learner.ts,
//     skill-folder-discovery.ts, skill-package.ts, github-skill-source.ts
//     in the fork, same pin).
//   - Blueprint: the Rust host's skills.rs
//     (crates/openbot-features-a/src/skills.rs, branch `rust`).
//
// Deviations from the Bun host, all deliberate and documented where they
// occur:
//   - No YAML library in the Go stdlib: the frontmatter parser
//     (frontmatter.go) reads flat top-level `key: value` scalars (quoted,
//     plain and block scalars) and `allowed-tools` lists. Nested maps and
//     lists other than allowed-tools are ignored; that is all the host
//     reads (name, description, example-prompt, allowed-tools).
//   - The local library stores bundles as directories
//     (<root>/local-skill-<uuid>/SKILL.md, revision in revision.json),
//     not as zip bundles. The wire shapes are unchanged.
//   - The learning preference and the suggestion record are plain JSON
//     files read on demand (no in-memory cache, no listeners); the file
//     is the state, which is correct for a single-writer host.
//   - GitHub skills use the unauthenticated GitHub API (public repos
//     only); no token is stored on the host.
package skills

import (
	"fmt"
	"strings"
)

// Capabilities announced by this package (one per contract file).
const (
	CapabilityLibrary  = "skill-library-v1"
	CapabilityAdmin    = "skills-admin-v1"
	CapabilityLearning = "skill-learning-v1"
	CapabilityProblems = "skill-problems-v1"
	CapabilityEvents   = "skills-events-v1"
	CapabilityGitHub   = "github-skills-v1"
)

// Capabilities returns the capability names this package serves.
func Capabilities() []string {
	return []string{
		CapabilityLibrary,
		CapabilityAdmin,
		CapabilityLearning,
		CapabilityProblems,
		CapabilityEvents,
		CapabilityGitHub,
	}
}

// Routes served by this package (paths from the contracts).
const (
	RouteLibraryList     = "/v1/admin/skills/library/list"
	RouteLibraryDelete   = "/v1/admin/skills/library/delete"
	RouteAdminList       = "/v1/admin/skills/list"
	RouteAdminInstall    = "/v1/admin/skills/install"
	RouteAdminUninstall  = "/v1/admin/skills/uninstall"
	RouteAdminSetEnabled = "/v1/admin/skills/set-enabled"
	RouteLearningGet     = "/v1/admin/host/skill-learning"
	RouteLearningUpdate  = "/v1/admin/host/skill-learning/update"
	RouteSuggestionSave  = "/v1/skill-suggestions/save"
	RouteGitHubRead      = "/v1/admin/skills/github/read"
)

// Routes returns the route paths this package serves.
func Routes() []string {
	return []string{
		RouteLibraryList,
		RouteLibraryDelete,
		RouteAdminList,
		RouteAdminInstall,
		RouteAdminUninstall,
		RouteAdminSetEnabled,
		RouteLearningGet,
		RouteLearningUpdate,
		RouteSuggestionSave,
		RouteGitHubRead,
	}
}

// Wire and host limits (codecs in the contracts, INPUT_LIMITS in the fork).
const (
	MaxSkillIDLen         = 256  // skill id / slug, UTF-16 units
	MaxSkillNameLen       = 80   // skill name (inspectArchive), UTF-16 units
	MaxDescriptionLen     = 1024 // skill description, UTF-16 units
	MaxSkills             = 1000 // at most 1000 skills in a list
	MaxSkillsPerFolder    = 200  // at most 200 skills per folder
	MaxSkillFileBytes     = 256 * 1024
	MaxLibraryDelete      = 100 // at most 100 ids per library delete
	MaxAgentSkills        = 32  // INPUT_LIMITS.agentSkills (chat-tags limit)
	MaxGitHubSkills       = 100
	MaxGitHubFiles        = 200
	MaxGitHubInstructions = 131072
	MaxGitHubLinkLen      = 2048
	MaxSlugLen            = 64 // slugify cap (Bun skill-package.ts)
)

// SkillState is the installed-skill state (skills-admin-v1.ts).
type SkillState string

const (
	StateInstalled       SkillState = "installed"
	StateUpdateAvailable SkillState = "update-available"
	StateModified        SkillState = "modified"
	StateNeedsRepair     SkillState = "needs-repair"
)

// SkillOrigin is where an installed skill came from (skills-admin-v1.ts).
type SkillOrigin string

const (
	OriginMarketplace SkillOrigin = "marketplace"
	OriginManaged     SkillOrigin = "managed"
	OriginLocal       SkillOrigin = "local"
	OriginWorkspace   SkillOrigin = "workspace"
)

// LibrarySkill is one skill of the library list (skill-library-v1.ts).
type LibrarySkill struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	AgentIDs    []string `json:"agentIds"`
}

// InstalledSkill is one installed skill (skills-admin-v1.ts).
type InstalledSkill struct {
	SkillID          string      `json:"skillId"`
	Slug             string      `json:"slug"`
	Name             string      `json:"name"`
	InstalledVersion int         `json:"installedVersion"`
	AvailableVersion int         `json:"availableVersion"`
	State            SkillState  `json:"state"`
	Enabled          bool        `json:"enabled"`
	Origin           SkillOrigin `json:"origin,omitempty"`
	Description      string      `json:"description,omitempty"`
	Location         string      `json:"location,omitempty"`
	Problem          string      `json:"problem,omitempty"`
}

// Error is a skills error: code + message + HTTP status, shaped like the
// teamapi Error (the dispatcher renders it the same way). It is a local
// type so this package does not import the dispatcher.
type Error struct {
	Code    string
	Message string
	Status  int
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func errInvalid(message string) *Error {
	return &Error{Code: "invalid_request", Message: message, Status: 400}
}

func errNotFound(message string) *Error {
	return &Error{Code: "not_found", Message: message, Status: 404}
}

func errUnsupported(message string) *Error {
	return &Error{Code: "unsupported", Message: message, Status: 400}
}

func errConflict(message string) *Error {
	return &Error{Code: "conflict", Message: message, Status: 409}
}

// utf16Len returns the length of s in UTF-16 code units (JS .length),
// which is the unit of every string limit on the wire.
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func utf16LenOK(s string, limit int) bool {
	return utf16Len(s) <= limit
}

// validIdentifier mirrors the teamapi identifier rule: non-empty, at
// most 128 UTF-16 units (contracts isIdentifier). Byte counting plus
// the old whitespace rule wrongly rejected valid astral ids and
// accepted over-limit ones that every decoder drops.
func validIdentifier(id string) bool {
	return id != "" && utf16Len(id) <= 128
}

// ValidSlug reports whether slug is a single path component: it is joined
// onto skills roots in several places, so separators and dot segments are
// traversal and must never resolve outside the root.
func ValidSlug(slug string) bool {
	if slug == "" || slug == "." || slug == ".." {
		return false
	}
	return !strings.ContainsAny(slug, "/\\")
}

// Skill folders the opencode provider reads, in the fork's order
// (agent-providers.ts). The first folder is the primary one: new skills
// are installed there.
var SkillFolders = [...]string{".opencode/skills", ".agents/skills", ".claude/skills"}

// HomeSkillsDir is the home skills folder, relative to $HOME
// (home-skills.ts).
const HomeSkillsDir = ".agents/skills"

// HomeSkillPrefix is the id prefix of home skills (home-skills.ts).
const HomeSkillPrefix = "home:"

// WorkspaceSkillID returns the installed-skill id of a folder skill.
func WorkspaceSkillID(slug string) string {
	return "workspace:" + slug
}

// HomeSkillID returns the installed-skill id of a home skill.
func HomeSkillID(slug string) string {
	return HomeSkillPrefix + slug
}

// IsHomeSkillID reports whether id is a home skill id.
func IsHomeSkillID(id string) bool {
	return strings.HasPrefix(id, HomeSkillPrefix)
}

// IsLocalSkillID reports whether id is a local-library skill id
// (local-skill-<uuid>, local-skill-library.ts).
func IsLocalSkillID(id string) bool {
	if !strings.HasPrefix(id, "local-skill-") {
		return false
	}
	rest := strings.TrimPrefix(id, "local-skill-")
	if len(rest) != 36 {
		return false
	}
	for i, r := range rest {
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if r != '-' {
				return false
			}
		case (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f'):
		default:
			return false
		}
	}
	return true
}
