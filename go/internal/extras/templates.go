package extras

import (
	"strings"
	"time"
)

// Template limits, mirroring agent-publish-v1.ts.
const (
	TemplateMaxName        = 256
	TemplateMaxTitle       = 256
	TemplateMaxDescription = 100000
	TemplateMaxSkills      = 64
	TemplateMaxRoutines    = 128
	TemplateMaxSkillName   = 256
	TemplateMaxSkillMD     = 65536
	TemplateMaxRoutineName = 256
	TemplateMaxInstruction = 100000
	TemplateImageMaxBytes  = 524288
	TemplateImageBase64Max = 699052
)

// TemplateSkill is a skill in a template preview: a marketplace skill
// (by id/version) or an embedded skill (markdown included).
type TemplateSkill struct {
	Kind      string `json:"kind"` // "marketplace" | "embedded"
	SkillID   string `json:"skillId,omitempty"`
	VersionID string `json:"versionId,omitempty"`
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	Version   int    `json:"version,omitempty"`
	Markdown  string `json:"markdown,omitempty"`
}

// TemplateSchedule is a routine schedule. Kind selects which fields
// apply; the rest must be empty.
type TemplateSchedule struct {
	Kind       string `json:"kind"` // hourly|daily|weekdays|weekly|monthly|interval|advanced|custom
	Minute     int    `json:"minute,omitempty"`
	Time       string `json:"time,omitempty"`
	Weekday    int    `json:"weekday,omitempty"`
	Day        int    `json:"day,omitempty"`
	Amount     int    `json:"amount,omitempty"`
	Unit       string `json:"unit,omitempty"`
	AnchorAt   string `json:"anchorAt,omitempty"`
	Months     []int  `json:"months,omitempty"`
	DaysKind   string `json:"daysKind,omitempty"` // every-day|days-of-week|days-of-month
	Days       []int  `json:"days,omitempty"`
	TimeKind   string `json:"timeKind,omitempty"` // at-time|every
	Expression string `json:"expression,omitempty"`
}

// TemplateRoutine is a routine in a template preview.
type TemplateRoutine struct {
	Name        string           `json:"name"`
	Instruction string           `json:"instruction"`
	Active      bool             `json:"active"`
	Schedule    TemplateSchedule `json:"schedule"`
}

// TemplatePublication is a published template.
type TemplatePublication struct {
	TemplateID  string `json:"templateId"`
	ShareURL    string `json:"shareUrl"`
	PublishedAt string `json:"publishedAt"`
}

// TemplateAvatarImage is an avatar image (base64 data).
type TemplateAvatarImage struct {
	MimeType string `json:"mimeType"` // image/png | image/jpeg | image/webp
	Data     string `json:"data"`     // base64, at most 699052 chars
}

// TemplatePreview is the template preview of an agent.
type TemplatePreview struct {
	AgentID     string               `json:"agentId"`
	Name        string               `json:"name"`
	Title       string               `json:"title"`
	Description string               `json:"description"`
	AvatarSeed  string               `json:"avatarSeed"`
	AvatarHue   *int                 `json:"avatarHue,omitempty"`
	AvatarImage *TemplateAvatarImage `json:"avatarImage,omitempty"`
	Skills      []TemplateSkill      `json:"skills"`
	Routines    []TemplateRoutine    `json:"routines"`
	UpdatedAt   *string              `json:"updatedAt,omitempty"`
	Publication *TemplatePublication `json:"publication,omitempty"`
	SkillsError *string              `json:"skillsError,omitempty"`
}

// TemplateAgent is the agent data a preview is built from. The
// coordinator supplies it from the agent roster.
type TemplateAgent struct {
	ID          string
	Name        string
	Title       string
	Description string
	AvatarSeed  string
	AvatarHue   *int
	AvatarImage *TemplateAvatarImage
	Skills      []TemplateSkill
	Routines    []TemplateRoutine
	UpdatedAt   *string
	Publication *TemplatePublication
	SkillsError *string
}

// validateSchedule validates one routine schedule.
func validateSchedule(schedule TemplateSchedule) error {
	switch schedule.Kind {
	case "hourly":
		if schedule.Minute < 0 || schedule.Minute > 59 {
			return errInvalid("invalid routine schedule")
		}
	case "daily", "weekdays":
		if !validTimeOfDay(schedule.Time) {
			return errInvalid("invalid routine schedule")
		}
	case "weekly":
		if schedule.Weekday < 0 || schedule.Weekday > 6 || !validTimeOfDay(schedule.Time) {
			return errInvalid("invalid routine schedule")
		}
	case "monthly":
		if schedule.Day < 1 || schedule.Day > 31 || !validTimeOfDay(schedule.Time) {
			return errInvalid("invalid routine schedule")
		}
	case "interval":
		if schedule.Amount <= 0 {
			return errInvalid("invalid routine schedule")
		}
		switch schedule.Unit {
		case "minutes", "hours", "days":
		default:
			return errInvalid("invalid routine schedule")
		}
		if schedule.AnchorAt == "" || utf16Len(schedule.AnchorAt) > 64 {
			return errInvalid("invalid routine schedule")
		}
	case "advanced":
		if len(schedule.Months) > 12 {
			return errInvalid("invalid routine schedule")
		}
		for _, m := range schedule.Months {
			if m < 1 || m > 12 {
				return errInvalid("invalid routine schedule")
			}
		}
		switch schedule.DaysKind {
		case "every-day":
		case "days-of-week":
			if len(schedule.Days) > 7 {
				return errInvalid("invalid routine schedule")
			}
			for _, d := range schedule.Days {
				if d < 0 || d > 6 {
					return errInvalid("invalid routine schedule")
				}
			}
		case "days-of-month":
			if len(schedule.Days) > 31 {
				return errInvalid("invalid routine schedule")
			}
			for _, d := range schedule.Days {
				if d < 1 || d > 31 {
					return errInvalid("invalid routine schedule")
				}
			}
		default:
			return errInvalid("invalid routine schedule")
		}
		switch schedule.TimeKind {
		case "at-time":
			if !validTimeOfDay(schedule.Time) {
				return errInvalid("invalid routine schedule")
			}
		case "every":
			if schedule.Amount <= 0 {
				return errInvalid("invalid routine schedule")
			}
			switch schedule.Unit {
			case "minutes", "hours":
			default:
				return errInvalid("invalid routine schedule")
			}
		default:
			return errInvalid("invalid routine schedule")
		}
	case "custom":
		if schedule.Expression == "" || utf16Len(schedule.Expression) > 255 {
			return errInvalid("invalid routine schedule")
		}
	default:
		return errInvalid("invalid routine schedule")
	}
	return nil
}

// validTimeOfDay reports whether s is an "HH:MM" time.
func validTimeOfDay(s string) bool {
	if len(s) != 5 {
		return false
	}
	_, err := time.Parse("15:04", s)
	return err == nil
}

// validateSkill validates one template skill.
func validateSkill(skill TemplateSkill) error {
	switch skill.Kind {
	case "marketplace":
		if skill.SkillID == "" || utf16Len(skill.SkillID) > 256 || skill.VersionID == "" || utf16Len(skill.VersionID) > 256 {
			return errInvalid("invalid template skill")
		}
		if skill.Slug == "" || utf16Len(skill.Slug) > 256 || skill.Name == "" || utf16Len(skill.Name) > 256 {
			return errInvalid("invalid template skill")
		}
		if skill.Version < 0 {
			return errInvalid("invalid template skill")
		}
	case "embedded":
		if skill.Slug == "" || utf16Len(skill.Slug) > 64 || skill.Name == "" || utf16Len(skill.Name) > 256 {
			return errInvalid("invalid template skill")
		}
		if utf16Len(skill.Markdown) > TemplateMaxSkillMD {
			return errInvalid("invalid template skill")
		}
	default:
		return errInvalid("invalid template skill")
	}
	return nil
}

// PreviewTemplate builds the template preview of an agent, mirroring
// the preview route: the preview is local data (name, skills,
// routines), so it has a real producer even though publish/unpublish
// need the remote marketplace service.
func PreviewTemplate(agent TemplateAgent) (TemplatePreview, error) {
	if agent.ID == "" {
		return TemplatePreview{}, errInvalid("invalid agent id")
	}
	if agent.Name == "" || utf16Len(agent.Name) > TemplateMaxName {
		return TemplatePreview{}, errInvalid("invalid agent name")
	}
	if utf16Len(agent.Title) > TemplateMaxTitle {
		return TemplatePreview{}, errInvalid("invalid agent title")
	}
	if utf16Len(agent.Description) > TemplateMaxDescription {
		return TemplatePreview{}, errInvalid("invalid agent description")
	}
	if utf16Len(agent.AvatarSeed) > 128 {
		return TemplatePreview{}, errInvalid("invalid agent avatar seed")
	}
	if agent.AvatarImage != nil {
		switch agent.AvatarImage.MimeType {
		case "image/png", "image/jpeg", "image/webp":
		default:
			return TemplatePreview{}, errInvalid("invalid agent avatar image")
		}
		if len(agent.AvatarImage.Data) > TemplateImageBase64Max {
			return TemplatePreview{}, errInvalid("invalid agent avatar image")
		}
	}
	if len(agent.Skills) > TemplateMaxSkills {
		return TemplatePreview{}, errInvalid("invalid template skills")
	}
	for _, skill := range agent.Skills {
		if err := validateSkill(skill); err != nil {
			return TemplatePreview{}, err
		}
	}
	if len(agent.Routines) > TemplateMaxRoutines {
		return TemplatePreview{}, errInvalid("invalid template routines")
	}
	for _, routine := range agent.Routines {
		if routine.Name == "" || utf16Len(routine.Name) > TemplateMaxRoutineName {
			return TemplatePreview{}, errInvalid("invalid template routine")
		}
		if utf16Len(routine.Instruction) > TemplateMaxInstruction {
			return TemplatePreview{}, errInvalid("invalid template routine")
		}
		if err := validateSchedule(routine.Schedule); err != nil {
			return TemplatePreview{}, err
		}
	}
	skills := append([]TemplateSkill{}, agent.Skills...)
	if skills == nil {
		skills = []TemplateSkill{}
	}
	routines := append([]TemplateRoutine{}, agent.Routines...)
	if routines == nil {
		routines = []TemplateRoutine{}
	}
	return TemplatePreview{
		AgentID:     agent.ID,
		Name:        agent.Name,
		Title:       agent.Title,
		Description: agent.Description,
		AvatarSeed:  agent.AvatarSeed,
		AvatarHue:   agent.AvatarHue,
		AvatarImage: agent.AvatarImage,
		Skills:      skills,
		Routines:    routines,
		UpdatedAt:   agent.UpdatedAt,
		Publication: agent.Publication,
		SkillsError: agent.SkillsError,
	}, nil
}

// Publisher publishes/unpublishes agent templates through the remote
// marketplace service. The coordinator supplies it when the service
// exists; a nil Publisher means publish/unpublish are honestly
// unsupported (the capability stays unannounced).
type Publisher interface {
	Publish(agentID string, card string) (TemplatePublication, error)
	Unpublish(agentID string) error
}

// PublishTemplate publishes an agent's template. card is an optional
// base64 card image (at most 699052 chars). Without a Publisher the
// answer is an honest 400.
func PublishTemplate(publisher Publisher, agentID, card string) (TemplatePublication, error) {
	if agentID == "" {
		return TemplatePublication{}, errInvalid("invalid agent id")
	}
	if len(card) > TemplateImageBase64Max {
		return TemplatePublication{}, errInvalid("invalid template card")
	}
	if publisher == nil {
		return TemplatePublication{}, errUnsupported("template publish is not supported by this host")
	}
	return publisher.Publish(agentID, card)
}

// UnpublishTemplate unpublishes an agent's template. Without a
// Publisher the answer is an honest 400.
func UnpublishTemplate(publisher Publisher, agentID string) error {
	if agentID == "" {
		return errInvalid("invalid agent id")
	}
	if publisher == nil {
		return errUnsupported("template unpublish is not supported by this host")
	}
	return publisher.Unpublish(agentID)
}

// InstalledAgent is the agent an install produced.
type InstalledAgent struct {
	AgentID string `json:"agentId"`
	Name    string `json:"name"`
}

// InstallTemplateInput is the install-from-template request.
type InstallTemplateInput struct {
	TemplateID        string `json:"templateId"`
	Timezone          string `json:"timezone"`
	ExpectedUpdatedAt string `json:"expectedUpdatedAt"`
}

// InstallMarketplaceInput is the install-from-marketplace request.
type InstallMarketplaceInput struct {
	ListingID string `json:"listingId"`
	Timezone  string `json:"timezone"`
	ReceiptID string `json:"receiptId"`
}

// Installer installs agents from a template or from the marketplace.
// The coordinator supplies it when the marketplaceAgents and
// agentTemplates services exist.
type Installer interface {
	InstallTemplate(input InstallTemplateInput) (InstalledAgent, error)
	InstallMarketplace(input InstallMarketplaceInput) (InstalledAgent, error)
}

// InstallFromTemplate installs an agent from a template. The
// marketplaceAgents slot gates it: with the gate closed the answer is
// an honest 400, exactly like the Bun route.
func InstallFromTemplate(gate Gate, installer Installer, input InstallTemplateInput) (InstalledAgent, error) {
	if err := gate.Check(); err != nil {
		return InstalledAgent{}, err
	}
	if input.TemplateID == "" {
		return InstalledAgent{}, errInvalid("invalid template id")
	}
	if input.Timezone == "" || utf16Len(input.Timezone) > 255 {
		return InstalledAgent{}, errInvalid("invalid timezone")
	}
	if utf16Len(input.ExpectedUpdatedAt) > 64 {
		return InstalledAgent{}, errInvalid("invalid expected updated at")
	}
	if installer == nil {
		return InstalledAgent{}, errUnsupported("agent install is not supported by this host")
	}
	return installer.InstallTemplate(input)
}

// InstallFromMarketplace installs an agent from the marketplace. The
// marketplaceAgents slot gates it the same way.
func InstallFromMarketplace(gate Gate, installer Installer, input InstallMarketplaceInput) (InstalledAgent, error) {
	if err := gate.Check(); err != nil {
		return InstalledAgent{}, err
	}
	if input.ListingID == "" {
		return InstalledAgent{}, errInvalid("invalid listing id")
	}
	if input.Timezone == "" || utf16Len(input.Timezone) > 255 {
		return InstalledAgent{}, errInvalid("invalid timezone")
	}
	if input.ReceiptID == "" {
		return InstalledAgent{}, errInvalid("invalid receipt id")
	}
	if installer == nil {
		return InstalledAgent{}, errUnsupported("agent install is not supported by this host")
	}
	return installer.InstallMarketplace(input)
}

// ValidTimezone reports whether s is a plausible IANA timezone name.
// The Bun route only bounds its length (255); this check also rejects
// blank names and path tricks. It deliberately does not call
// time.LoadLocation: a minimal chroot may lack tzdata, and a valid
// name must not be rejected for that.
func ValidTimezone(s string) bool {
	if s == "" || len(s) > 255 {
		return false
	}
	if strings.Contains(s, "..") || strings.ContainsAny(s, " \t\n\r") {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '/' || r == '_' || r == '-' || r == '+') {
			return false
		}
	}
	return true
}
