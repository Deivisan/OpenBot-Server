package skillscheck

import (
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
)

func TestCheckLearnerCreate(t *testing.T) {
	_, _, _, m, lib, _ := newMarketplace(t)
	learner := &skills.Learner{Library: lib, Install: m}

	ev, err := learner.Create("agent-1", skills.Draft{
		Action:       skills.DraftCreate,
		Name:         "Learned Thing",
		Description:  "Does a learned thing.",
		Instructions: "Step one.\nStep two.",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if ev.Action != "created" || ev.Revision != 1 || ev.SkillName != "Learned Thing" {
		t.Fatalf("Create event = %+v", ev)
	}
	if !skills.IsLocalSkillID(ev.SkillID) {
		t.Fatalf("Create skill id = %q, want local-skill-<uuid>", ev.SkillID)
	}
	// The skill is published in the library and installed for the agent.
	desc, instructions, revision, err := learner.Read(ev.SkillID)
	if err != nil {
		t.Fatalf("Read after Create: %v", err)
	}
	if desc != "Does a learned thing." || instructions != "Step one.\nStep two." || revision != 1 {
		t.Fatalf("Read = %q, %q, %d", desc, instructions, revision)
	}
	ids, err := m.LockedSkillIDs("agent-1")
	if err != nil {
		t.Fatalf("LockedSkillIDs: %v", err)
	}
	if len(ids) != 1 || ids[0] != ev.SkillID {
		t.Fatalf("LockedSkillIDs = %v, want [%s]", ids, ev.SkillID)
	}
	b, err := lib.Get(ev.SkillID)
	if err != nil {
		t.Fatalf("Library.Get after Create: %v", err)
	}
	if b.Slug != "learned-thing" {
		t.Fatalf("created slug = %q, want learned-thing", b.Slug)
	}
}

func TestCheckLearnerCreateRefusals(t *testing.T) {
	_, _, _, m, lib, _ := newMarketplace(t)
	learner := &skills.Learner{Library: lib, Install: m}

	// Duplicate slug conflicts.
	if _, err := learner.Create("agent-1", skills.Draft{
		Action: skills.DraftCreate, Name: "Dup Skill",
		Description: "First.", Instructions: "Do it.",
	}); err != nil {
		t.Fatalf("Create first: %v", err)
	}
	if _, err := learner.Create("agent-1", skills.Draft{
		Action: skills.DraftCreate, Name: "Dup Skill",
		Description: "Second.", Instructions: "Do it again.",
	}); err == nil {
		t.Fatalf("Create duplicate slug: no error")
	} else {
		checkSkillsError(t, err, "conflict", 409)
	}

	// Wrong action, empty name, managed slug.
	if _, err := learner.Create("agent-1", skills.Draft{
		Action: skills.DraftUpdate, Name: "X",
		Description: "d", Instructions: "i",
	}); err == nil {
		t.Fatalf("Create with update action: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
	if _, err := learner.Create("agent-1", skills.Draft{
		Action: skills.DraftCreate, Name: "",
		Description: "d", Instructions: "i",
	}); err == nil {
		t.Fatalf("Create empty name: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
	if _, err := learner.Create("agent-1", skills.Draft{
		Action: skills.DraftCreate, Name: "Openbot Data",
		Description: "d", Instructions: "i",
	}); err == nil {
		t.Fatalf("Create managed slug: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}

	// No installer configured is an honest unsupported.
	bare := &skills.Learner{Library: lib}
	if _, err := bare.Create("agent-1", skills.Draft{
		Action: skills.DraftCreate, Name: "No Installer",
		Description: "d", Instructions: "i",
	}); err == nil {
		t.Fatalf("Create without installer: no error")
	} else {
		checkSkillsError(t, err, "unsupported", 400)
	}
	if _, err := bare.Revise("agent-1", skills.Draft{
		Action: skills.DraftUpdate, SkillID: "local-skill-11111111-1111-4111-8111-111111111111",
		Description: "d", Instructions: "i", ExpectedRevision: 1,
	}); err == nil {
		t.Fatalf("Revise without installer: no error")
	} else {
		checkSkillsError(t, err, "unsupported", 400)
	}
}

func TestCheckLearnerRevise(t *testing.T) {
	_, _, _, m, lib, _ := newMarketplace(t)
	learner := &skills.Learner{Library: lib, Install: m}

	created, err := learner.Create("agent-1", skills.Draft{
		Action: skills.DraftCreate, Name: "Revisable",
		Description: "Version one.", Instructions: "One.",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// A revision ahead of the current one conflicts, and so does a
	// stale one; the current one advances to revision 2.
	if _, err := learner.Revise("agent-1", skills.Draft{
		Action: skills.DraftUpdate, SkillID: created.SkillID,
		Description: "Ahead.", Instructions: "X.", ExpectedRevision: 5,
	}); err == nil {
		t.Fatalf("Revise ahead: no error")
	} else {
		checkSkillsError(t, err, "conflict", 409)
	}
	ev, err := learner.Revise("agent-1", skills.Draft{
		Action: skills.DraftUpdate, SkillID: created.SkillID,
		Description: "Version two.", Instructions: "One.\nTwo.", ExpectedRevision: 1,
	})
	if err != nil {
		t.Fatalf("Revise: %v", err)
	}
	if ev.Action != "revised" || ev.Revision != 2 || ev.SkillID != created.SkillID {
		t.Fatalf("Revise event = %+v", ev)
	}
	if ev.SkillName != "Revisable" {
		t.Fatalf("Revise skill name = %q, want Revisable", ev.SkillName)
	}
	desc, instructions, revision, err := learner.Read(created.SkillID)
	if err != nil {
		t.Fatalf("Read after Revise: %v", err)
	}
	if desc != "Version two." || instructions != "One.\nTwo." || revision != 2 {
		t.Fatalf("Read after Revise = %q, %q, %d", desc, instructions, revision)
	}
	if _, err := learner.Revise("agent-1", skills.Draft{
		Action: skills.DraftUpdate, SkillID: created.SkillID,
		Description: "Stale.", Instructions: "X.", ExpectedRevision: 1,
	}); err == nil {
		t.Fatalf("Revise stale: no error")
	} else {
		checkSkillsError(t, err, "conflict", 409)
	}

	// Only local skills revise; a workspace id is invalid, and an
	// empty description is invalid.
	if _, err := learner.Revise("agent-1", skills.Draft{
		Action: skills.DraftUpdate, SkillID: "workspace:alpha",
		Description: "d", Instructions: "i", ExpectedRevision: 1,
	}); err == nil {
		t.Fatalf("Revise workspace skill: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
	if _, err := learner.Revise("agent-1", skills.Draft{
		Action: skills.DraftUpdate, SkillID: created.SkillID,
		Description: "", Instructions: "i", ExpectedRevision: 2,
	}); err == nil {
		t.Fatalf("Revise empty description: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
	// A failed revise leaves revision 2 intact.
	if _, _, revision, err := learner.Read(created.SkillID); err != nil || revision != 2 {
		t.Fatalf("Read after failed revise = %d, %v, want 2, nil", revision, err)
	}
}
