package skills

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeInstaller struct {
	installed []string
	err       error
}

func (f *fakeInstaller) InstallLocal(agentID, skillID string, revision int) (*InstalledSkill, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.installed = append(f.installed, skillID)
	return &InstalledSkill{SkillID: skillID, Slug: "x", Name: "x", InstalledVersion: revision, AvailableVersion: revision, State: StateInstalled, Enabled: true}, nil
}

func TestLearnerCreateRevise(t *testing.T) {
	root := t.TempDir()
	lib := &Library{Root: root}
	inst := &fakeInstaller{}
	ln := &Learner{Library: lib, Install: inst}
	ev, err := ln.Create("a1", Draft{Action: DraftCreate, Name: "my workflow", Description: "Does the workflow.", Instructions: "Step 1."})
	if err != nil {
		t.Fatal(err)
	}
	if ev.Action != "created" || ev.Revision != 1 || ev.SkillName != "my workflow" {
		t.Fatalf("event = %+v", ev)
	}
	if !strings.HasPrefix(ev.SkillID, "local-skill-") {
		t.Fatalf("skill id = %q", ev.SkillID)
	}
	b, err := lib.Get(ev.SkillID)
	if err != nil {
		t.Fatal(err)
	}
	if b.Name != "my workflow" || b.Revision != 1 {
		t.Fatalf("bundle = %+v", b)
	}
	if len(inst.installed) != 1 || inst.installed[0] != ev.SkillID {
		t.Fatalf("installed = %v", inst.installed)
	}
	// A second skill with the same slug is a conflict.
	if _, err := ln.Create("a1", Draft{Action: DraftCreate, Name: "my workflow", Description: "Again.", Instructions: "x"}); err == nil {
		t.Fatal("expected conflict for a taken slug")
	}
	// Revise with the wrong revision fails.
	if _, err := ln.Revise("a1", Draft{Action: DraftUpdate, SkillID: ev.SkillID, ExpectedRevision: 2, Description: "New.", Instructions: "New steps."}); err == nil {
		t.Fatal("expected revision error")
	}
	// Revise with the right revision works.
	ev2, err := ln.Revise("a1", Draft{Action: DraftUpdate, SkillID: ev.SkillID, ExpectedRevision: 1, Description: "New desc.", Instructions: "New steps."})
	if err != nil {
		t.Fatal(err)
	}
	if ev2.Action != "revised" || ev2.Revision != 2 {
		t.Fatalf("event = %+v", ev2)
	}
	b, err = lib.Get(ev.SkillID)
	if err != nil {
		t.Fatal(err)
	}
	if b.Description != "New desc." || b.Instructions != "New steps." || b.Revision != 2 {
		t.Fatalf("bundle after revise = %+v", b)
	}
	// A managed slug is reserved.
	if _, err := ln.Create("a1", Draft{Action: DraftCreate, Name: "openbot-data", Description: "x", Instructions: "x"}); err == nil {
		t.Fatal("expected reserved slug error")
	}
	// An empty name fails validation.
	if _, err := ln.Create("a1", Draft{Action: DraftCreate, Name: "", Description: "x", Instructions: "x"}); err == nil {
		t.Fatal("expected validation error")
	}
	// A failed install withdraws the new bundle.
	inst.err = errors.New("install failed")
	if _, err := ln.Create("a1", Draft{Action: DraftCreate, Name: "doomed", Description: "x", Instructions: "x"}); err == nil {
		t.Fatal("expected install error")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		bb, err := ParseBundleDir(filepath.Join(root, e.Name()))
		if err != nil {
			continue
		}
		if bb.Slug == "doomed" {
			t.Fatal("doomed bundle was not withdrawn")
		}
	}
	// A failed install also withdraws a revise.
	inst.err = errors.New("install failed again")
	if _, err := ln.Revise("a1", Draft{Action: DraftUpdate, SkillID: ev.SkillID, ExpectedRevision: 2, Description: "Rollback.", Instructions: "Rollback."}); err == nil {
		t.Fatal("expected install error on revise")
	}
	b, err = lib.Get(ev.SkillID)
	if err != nil {
		t.Fatal(err)
	}
	if b.Revision != 2 || b.Description != "New desc." {
		t.Fatalf("bundle after failed revise = %+v", b)
	}
}
