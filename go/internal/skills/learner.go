package skills

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// DraftAction is the learner action.
type DraftAction string

const (
	DraftCreate DraftAction = "create"
	DraftUpdate DraftAction = "update"
)

// Draft is a learned-skill draft (localSkillLearner in the fork). For an
// update, Name is ignored: the revision keeps the original metadata
// name and only the description and instructions change.
type Draft struct {
	Action           DraftAction
	Name             string
	Description      string
	Instructions     string
	SkillID          string
	ExpectedRevision int
}

// LearnedEvent is the conversation event a save produces
// (SkillConversationEvent in the fork).
type LearnedEvent struct {
	Action    string `json:"action"` // "created" | "revised"
	SkillID   string `json:"skillId"`
	Revision  int    `json:"revision"`
	SkillName string `json:"skillName"`
}

// Installer installs a local skill for an agent (Marketplace.InstallLocal).
type Installer interface {
	InstallLocal(agentID, skillID string, revision int) (*InstalledSkill, error)
}

// Learner creates and revises local skills from drafts
// (localSkillLearner in the fork). A new skill is published into the
// local library and installed for the agent; a failed install withdraws
// the just-published revision.
type Learner struct {
	Library *Library
	Install Installer
}

// Read returns a local skill's description, instructions and revision.
func (l *Learner) Read(skillID string) (description, instructions string, revision int, err error) {
	b, err := l.Library.Get(skillID)
	if err != nil {
		return "", "", 0, err
	}
	return b.Description, b.Instructions, b.Revision, nil
}

// Create publishes a new local skill and installs it for the agent.
func (l *Learner) Create(agentID string, draft Draft) (LearnedEvent, error) {
	if draft.Action != DraftCreate {
		return LearnedEvent{}, errInvalid("draft action must be create")
	}
	if err := ValidateSkill(draft.Name, draft.Description); err != nil {
		return LearnedEvent{}, err
	}
	if l.Install == nil {
		return LearnedEvent{}, errUnsupported("no skill installer is configured")
	}
	slug := Slugify(draft.Name)
	if IsManaged(slug) {
		return LearnedEvent{}, errInvalid("a managed skill slug is reserved")
	}
	known, err := l.Library.List()
	if err != nil {
		return LearnedEvent{}, err
	}
	for _, s := range known {
		if s.Name == slug {
			return LearnedEvent{}, errConflict("a skill with this slug already exists")
		}
	}
	taken, err := l.Library.SlugTaken(slug)
	if err != nil {
		return LearnedEvent{}, err
	}
	if taken {
		return LearnedEvent{}, errConflict("a skill with this slug already exists")
	}
	id, err := newUUID()
	if err != nil {
		return LearnedEvent{}, err
	}
	skillID := "local-skill-" + id
	dir := filepath.Join(l.Library.Root, skillID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return LearnedEvent{}, errIO(err)
	}
	text := SkillMarkdown(draft.Name, draft.Description, draft.Instructions)
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(text), 0o644); err != nil {
		os.RemoveAll(dir)
		return LearnedEvent{}, errIO(err)
	}
	if err := writeRevision(dir, 1); err != nil {
		os.RemoveAll(dir)
		return LearnedEvent{}, err
	}
	if _, err := l.Install.InstallLocal(agentID, skillID, 1); err != nil {
		os.RemoveAll(dir)
		return LearnedEvent{}, err
	}
	return LearnedEvent{Action: "created", SkillID: skillID, Revision: 1, SkillName: draft.Name}, nil
}

// Revise publishes a new revision of a local skill and installs it for
// the agent. The expected revision must be the current one: a larger
// one is ahead, a smaller one means the skill changed since the draft.
func (l *Learner) Revise(agentID string, draft Draft) (LearnedEvent, error) {
	if draft.Action != DraftUpdate {
		return LearnedEvent{}, errInvalid("draft action must be update")
	}
	if !IsLocalSkillID(draft.SkillID) {
		return LearnedEvent{}, errInvalid("only local skills can be revised")
	}
	if strings.TrimSpace(draft.Description) == "" || !utf16LenOK(draft.Description, MaxDescriptionLen) {
		return LearnedEvent{}, errInvalid("skill description is required")
	}
	if l.Install == nil {
		return LearnedEvent{}, errUnsupported("no skill installer is configured")
	}
	b, err := l.Library.Get(draft.SkillID)
	if err != nil {
		return LearnedEvent{}, err
	}
	if draft.ExpectedRevision > b.Revision {
		return LearnedEvent{}, errConflict("skill revision is ahead")
	}
	if draft.ExpectedRevision < b.Revision {
		return LearnedEvent{}, errConflict("skill revision changed")
	}
	data, err := os.ReadFile(filepath.Join(b.Dir, "SKILL.md"))
	if err != nil {
		return LearnedEvent{}, errIO(err)
	}
	text, ok := SetFrontmatterValue(string(data), "description", strings.TrimSpace(draft.Description))
	if !ok {
		return LearnedEvent{}, errInvalid("skill frontmatter is missing")
	}
	text, ok = replaceBody(text, draft.Instructions)
	if !ok {
		return LearnedEvent{}, errInvalid("skill frontmatter is missing")
	}
	if err := os.WriteFile(filepath.Join(b.Dir, "SKILL.md"), []byte(text), 0o644); err != nil {
		return LearnedEvent{}, errIO(err)
	}
	if err := writeRevision(b.Dir, b.Revision+1); err != nil {
		// Restore the previous SKILL.md: the revision did not advance.
		_ = os.WriteFile(filepath.Join(b.Dir, "SKILL.md"), data, 0o644)
		return LearnedEvent{}, err
	}
	if _, err := l.Install.InstallLocal(agentID, draft.SkillID, b.Revision+1); err != nil {
		// Withdraw the revision, not the skill: restore the previous
		// SKILL.md and revision.
		_ = os.WriteFile(filepath.Join(b.Dir, "SKILL.md"), data, 0o644)
		_ = writeRevision(b.Dir, b.Revision)
		return LearnedEvent{}, err
	}
	return LearnedEvent{Action: "revised", SkillID: draft.SkillID, Revision: b.Revision + 1, SkillName: b.Name}, nil
}

// replaceBody swaps the instructions body of a SKILL.md text, keeping
// the frontmatter.
func replaceBody(text, instructions string) (string, bool) {
	fm, _, ok := splitFrontmatter(text)
	if !ok {
		return text, false
	}
	return "---\n" + fm + "\n---\n\n" + strings.TrimSpace(instructions) + "\n", true
}

func writeRevision(dir string, revision int) error {
	data, err := json.Marshal(struct {
		Revision int `json:"revision"`
	}{Revision: revision})
	if err != nil {
		return errIO(err)
	}
	return writeFileAtomic(filepath.Join(dir, "revision.json"), data, 0o644)
}
