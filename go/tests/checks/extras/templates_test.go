package extrascheck

import (
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

// fakePublisher is a Publisher that records publishes.
type fakePublisher struct {
	published   map[string]string
	unpublished []string
}

func (f *fakePublisher) Publish(agentID string, card string) (extras.TemplatePublication, error) {
	if f.published == nil {
		f.published = map[string]string{}
	}
	f.published[agentID] = card
	return extras.TemplatePublication{TemplateID: "tpl-1", ShareURL: "https://example.test/t/tpl-1", PublishedAt: "2026-12-08T10:00:00Z"}, nil
}

func (f *fakePublisher) Unpublish(agentID string) error {
	f.unpublished = append(f.unpublished, agentID)
	return nil
}

// fakeInstaller is an Installer that records installs.
type fakeInstaller struct {
	templates    []extras.InstallTemplateInput
	marketplaces []extras.InstallMarketplaceInput
}

func (f *fakeInstaller) InstallTemplate(input extras.InstallTemplateInput) (extras.InstalledAgent, error) {
	f.templates = append(f.templates, input)
	return extras.InstalledAgent{AgentID: "agent-new", Name: "Installed"}, nil
}

func (f *fakeInstaller) InstallMarketplace(input extras.InstallMarketplaceInput) (extras.InstalledAgent, error) {
	f.marketplaces = append(f.marketplaces, input)
	return extras.InstalledAgent{AgentID: "agent-mkt", Name: "Marketplace"}, nil
}

func TestCheckTemplatePreview(t *testing.T) {
	// Preview from a roster agent: the Bun shape (skillsError field,
	// publication null when unpublished, skills/routines never null).
	svc := newTestService(t)
	skillsErr := "marketplace unavailable"
	svc.AgentSource = func(agentID string) (extras.TemplateAgent, bool) {
		if agentID != "agent-1" {
			return extras.TemplateAgent{}, false
		}
		return extras.TemplateAgent{
			ID:          "agent-1",
			Name:        "Helper",
			Title:       "Helper bot",
			Description: "Helps with things.",
			AvatarSeed:  "helper",
			Skills: []extras.TemplateSkill{
				{Kind: "embedded", Slug: "notes", Name: "Notes", Markdown: "# notes"},
			},
			Routines: []extras.TemplateRoutine{
				{Name: "Morning", Instruction: "Say good morning.", Active: true,
					Schedule: extras.TemplateSchedule{Kind: "daily", Time: "09:00"}},
			},
			SkillsError: &skillsErr,
		}, true
	}
	preview := asBody[extras.TemplatePreview](t, dispatchJSON(t, svc, "POST", "/v1/admin/agents/template-preview",
		map[string]any{"agentId": "agent-1"}))
	if preview.AgentID != "agent-1" || preview.Name != "Helper" {
		t.Errorf("preview = %+v, want agent-1/Helper", preview)
	}
	if len(preview.Skills) != 1 || preview.Skills[0].Slug != "notes" {
		t.Errorf("preview skills = %+v, want the notes skill", preview.Skills)
	}
	if len(preview.Routines) != 1 || preview.Routines[0].Name != "Morning" {
		t.Errorf("preview routines = %+v, want the Morning routine", preview.Routines)
	}
	if preview.Publication != nil {
		t.Errorf("preview publication = %+v, want null (unpublished)", preview.Publication)
	}
	if preview.SkillsError == nil || *preview.SkillsError != skillsErr {
		t.Errorf("preview skillsError = %v, want %q", preview.SkillsError, skillsErr)
	}

	// An unknown agent is a 404, never a 500.
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/admin/agents/template-preview",
		map[string]any{"agentId": "ghost"}), "not_found", 404)

	// Without an AgentSource the preview is honestly unsupported.
	svc2 := newTestService(t)
	checkError(t, dispatchJSON(t, svc2, "POST", "/v1/admin/agents/template-preview",
		map[string]any{"agentId": "agent-1"}), "unsupported", 400)
}

func TestCheckTemplatePreviewValidation(t *testing.T) {
	// An agent with no id/name, or a bad routine schedule, cannot be
	// previewed.
	if _, err := extras.PreviewTemplate(extras.TemplateAgent{}); err == nil {
		t.Errorf("PreviewTemplate(empty agent) = nil, want an error")
	} else {
		checkExtrasError(t, err, "invalid_request", 400)
	}
	if _, err := extras.PreviewTemplate(extras.TemplateAgent{
		ID: "a", Name: "A",
		Routines: []extras.TemplateRoutine{{Name: "R", Instruction: "x", Schedule: extras.TemplateSchedule{Kind: "nope"}}},
	}); err == nil {
		t.Errorf("PreviewTemplate(bad schedule) = nil, want an error")
	}
	// A bare agent previews with empty (never null) skills/routines.
	preview, err := extras.PreviewTemplate(extras.TemplateAgent{ID: "a", Name: "A", Title: "T"})
	if err != nil {
		t.Fatalf("PreviewTemplate: %v", err)
	}
	if preview.Skills == nil || preview.Routines == nil {
		t.Errorf("preview skills/routines are nil, want empty lists")
	}
	if preview.Publication != nil || preview.SkillsError != nil {
		t.Errorf("preview publication/skillsError = %v/%v, want nil", preview.Publication, preview.SkillsError)
	}
}

func TestCheckTemplatePublishUnpublish(t *testing.T) {
	// Without a Publisher, publish/unpublish refuse honestly.
	if _, err := extras.PublishTemplate(nil, "agent-1", ""); err == nil {
		t.Errorf("PublishTemplate without a publisher succeeded, want unsupported")
	} else {
		checkExtrasError(t, err, "unsupported", 400)
	}
	if err := extras.UnpublishTemplate(nil, "agent-1"); err == nil {
		t.Errorf("UnpublishTemplate without a publisher succeeded, want unsupported")
	} else {
		checkExtrasError(t, err, "unsupported", 400)
	}
	// An empty agent id is invalid even before the publisher check.
	if _, err := extras.PublishTemplate(nil, "", ""); err == nil {
		t.Errorf("PublishTemplate with no agent id succeeded, want invalid_request")
	} else {
		checkExtrasError(t, err, "invalid_request", 400)
	}
	// With a publisher, the round-trip works (and an over-long card is
	// refused).
	pub := &fakePublisher{}
	got, err := extras.PublishTemplate(pub, "agent-1", "aGVsbG8=")
	if err != nil || got.TemplateID != "tpl-1" {
		t.Errorf("PublishTemplate = (%+v, %v), want tpl-1", got, err)
	}
	if _, err := extras.PublishTemplate(pub, "agent-1", strings.Repeat("x", extras.TemplateImageBase64Max+1)); err == nil {
		t.Errorf("PublishTemplate with an over-long card succeeded, want invalid_request")
	}
	if err := extras.UnpublishTemplate(pub, "agent-1"); err != nil {
		t.Errorf("UnpublishTemplate = %v, want nil", err)
	}
	if len(pub.unpublished) != 1 || pub.unpublished[0] != "agent-1" {
		t.Errorf("unpublished = %v, want [agent-1]", pub.unpublished)
	}

	// Through the routes: no publisher wired means honest 400s.
	svc := newTestService(t)
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/admin/agents/template-publish",
		map[string]any{"agentId": "agent-1"}), "unsupported", 400)
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/admin/agents/template-unpublish",
		map[string]any{"agentId": "agent-1"}), "unsupported", 400)
}

func TestCheckInstallGate(t *testing.T) {
	closed := extras.Gate{}
	open := extras.Gate{MarketplaceAgents: true, AgentTemplates: true}
	half := extras.Gate{MarketplaceAgents: true}

	if closed.Open() || half.Open() {
		t.Errorf("Gate.Open with a missing slot = true, want false")
	}
	if !open.Open() {
		t.Errorf("Gate.Open with both slots = false, want true")
	}

	// The gate is closed: installs refuse honestly, even with an
	// installer present.
	installer := &fakeInstaller{}
	if _, err := extras.InstallFromTemplate(closed, installer, extras.InstallTemplateInput{TemplateID: "tpl-1", Timezone: "America/Bahia"}); err == nil {
		t.Errorf("InstallFromTemplate with a closed gate succeeded, want unsupported")
	} else {
		checkExtrasError(t, err, "unsupported", 400)
	}
	if _, err := extras.InstallFromMarketplace(closed, installer, extras.InstallMarketplaceInput{ListingID: "l1", Timezone: "America/Bahia", ReceiptID: "r1"}); err == nil {
		t.Errorf("InstallFromMarketplace with a closed gate succeeded, want unsupported")
	}

	// Gate open but no installer: still honestly unsupported.
	if _, err := extras.InstallFromTemplate(open, nil, extras.InstallTemplateInput{TemplateID: "tpl-1", Timezone: "America/Bahia"}); err == nil {
		t.Errorf("InstallFromTemplate without an installer succeeded, want unsupported")
	} else {
		checkExtrasError(t, err, "unsupported", 400)
	}

	// Gate open + installer: the install proceeds.
	got, err := extras.InstallFromTemplate(open, installer, extras.InstallTemplateInput{TemplateID: "tpl-1", Timezone: "America/Bahia"})
	if err != nil || got.AgentID != "agent-new" {
		t.Errorf("InstallFromTemplate = (%+v, %v), want agent-new", got, err)
	}
	got, err = extras.InstallFromMarketplace(open, installer, extras.InstallMarketplaceInput{ListingID: "l1", Timezone: "America/Bahia", ReceiptID: "r1"})
	if err != nil || got.AgentID != "agent-mkt" {
		t.Errorf("InstallFromMarketplace = (%+v, %v), want agent-mkt", got, err)
	}

	// Invalid inputs are refused before the installer runs.
	if _, err := extras.InstallFromTemplate(open, installer, extras.InstallTemplateInput{Timezone: "America/Bahia"}); err == nil {
		t.Errorf("InstallFromTemplate with no template id succeeded, want invalid_request")
	} else {
		checkExtrasError(t, err, "invalid_request", 400)
	}
	if _, err := extras.InstallFromMarketplace(open, installer, extras.InstallMarketplaceInput{ListingID: "l1", Timezone: "America/Bahia"}); err == nil {
		t.Errorf("InstallFromMarketplace with no receipt succeeded, want invalid_request")
	}
	if len(installer.templates) != 1 {
		t.Errorf("installer templates = %d, want 1 (invalid inputs must not reach it)", len(installer.templates))
	}
}

func TestCheckValidTimezone(t *testing.T) {
	for _, tz := range []string{"America/Bahia", "UTC", "Europe/London", "America/Sao_Paulo"} {
		if !extras.ValidTimezone(tz) {
			t.Errorf("ValidTimezone(%q) = false, want true", tz)
		}
	}
	for _, tz := range []string{"", "America/..", "America/Bahia ", "America/Bahia\n", "a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p/q/r/s/t/u/v/w/x/y/z/" + strings.Repeat("a", 300)} {
		if extras.ValidTimezone(tz) {
			t.Errorf("ValidTimezone(%q) = true, want false", tz)
		}
	}
}
