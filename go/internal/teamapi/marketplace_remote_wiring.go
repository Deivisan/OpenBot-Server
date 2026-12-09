// Marketplace remote wiring (lane marketplace_remote): binds the
// CentralAuth client (marketplace_remote_client.go) to the five
// Remote* funcs AgentMarketplaceDeps expects, so the existing
// AgentMarketplaceWiring announces agent-publish-v1,
// agent-install-v1 and agent-update-v1 only when a real client with
// a real signed-in account is supplied.
//
// Fork evidence at the pin (5221b9a222), beyond the client file:
//
//   - publish: AgentTemplateService.publish refuses a card that is
//     not a 1200×630 PNG (isAgentTemplateCardPng), builds the
//     snapshot from the local agent, rejects snapshots carrying
//     secrets (assertNoSecrets over name/title/description/routine
//     name+instruction/embedded markdown via the logging package's
//     containsSecret), then POSTs. The Go secret scan below is a
//     conservative subset of those detectors (RE2 has no lookbehind;
//     the registered-saved-values machinery is not ported — publish
//     is refused either way, only the Bun error wording differs).
//   - install template: detail.updatedAt must equal the expected
//     updated-at, the avatar downloads and must sniff as
//     png/jpeg/webp, skills install (marketplace version / embedded
//     library), routines create in the install timezone, and any
//     failure after profile creation rolls the agent back.
//   - install marketplace / update: the listing detail drives the
//     same apply (update onto the existing agent with skill/routine
//     reconciliation in the Bun; here skills/routines only ever add —
//     nothing user-owned is deleted or overwritten silently), then
//     the install receipt posts for a fresh install with its failure
//     swallowed (Bun catchTag → void).
//
// Local apply seams: this host has no remote skill-version installer
// (internal/skills: "no marketplace catalog on this host"), no
// avatar-image setter on the creation store, and the daemon's current
// AgentSource returns only id+name. The wiring therefore takes
// optional injected seams (Skills, Avatar) plus AgentSource, applies
// routines through the real routines store when supplied, creates
// profiles through the lane agent_marketplace factory (title/hue are
// dropped by that store summary, the import lane's documented
// divergence), and updates profiles through
// AgentAdminFinalSetProfile when the store offers it. With the
// skills/avatar seams absent the installed agent still is a real
// profile created from the real remote detail — but it carries no
// skills/avatar payload. That gap is documented, not hidden: the
// coordinator lines in the lane report supply the seams when they
// exist, and until then publish needs the fuller AgentSource they
// also provide (a name-only source fails the snapshot checks
// honestly instead of uploading an empty template).
package teamapi

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// MarketplaceRemoteEmbeddedSkill is one embedded skill handed to the
// optional skill installer seam (inline markdown, library-create
// semantics are the seam's).
type MarketplaceRemoteEmbeddedSkill struct {
	Slug     string
	Name     string
	Markdown string
}

// MarketplaceRemoteSkillInstaller installs one remote skill onto a
// just-created agent. Nil means marketplace/embedded skill payloads
// are not applied (documented divergence above).
type MarketplaceRemoteSkillInstaller interface {
	InstallMarketplaceSkillVersion(ctx context.Context, agentID, skillID, versionID string) error
	InstallEmbeddedSkill(ctx context.Context, agentID string, skill MarketplaceRemoteEmbeddedSkill) error
}

// MarketplaceRemoteAvatarSetter persists a validated avatar image on
// an installed/updated agent. Nil means avatar bytes are downloaded
// and validated but not applied (documented divergence above).
type MarketplaceRemoteAvatarSetter interface {
	SetAgentAvatarImage(ctx context.Context, agentID, mimeType string, data []byte) error
}

// marketplaceRemoteProfileUpdater is the profile-update verb the
// update path needs. *SQLStore satisfies it
// (AgentAdminFinalSetProfile, agent_admin_final_producers.go).
type marketplaceRemoteProfileUpdater interface {
	AgentAdminFinalSetProfile(ctx context.Context, agentID string, draft AgentAdminFinalProfileDraft) error
}

// MarketplaceRemoteDeps is everything the remote funcs need: the
// account token source + transport, the local creation deps
// (AgentMarketplaceDeps-shaped: Store/AgentsRoot/Defaults/Now), the
// publish snapshot source, and the optional skill/routine/avatar
// apply seams.
type MarketplaceRemoteDeps struct {
	// Account is the CentralAuth token source (required). See
	// MarketplaceRemoteTokenSource.
	Account MarketplaceRemoteTokenSource
	// BaseURL overrides Account.APIURL() when set (tests).
	BaseURL string
	// HTTPClient is the transport; nil uses a plain client with
	// per-call context deadlines.
	HTTPClient *http.Client
	// Local carries Store/AgentsRoot/Defaults/Now for profile
	// creation and update. Store is required for the funcs to bind.
	Local AgentMarketplaceDeps
	// AgentSource supplies the publish snapshot agent
	// (daemon: svc.AgentSource). Required for the funcs to bind:
	// a publish without a real snapshot source would upload an
	// empty template, so the wiring stays gated instead.
	AgentSource func(agentID string) (extras.TemplateAgent, bool)
	// Skills installs remote skill payloads (optional seam).
	Skills MarketplaceRemoteSkillInstaller
	// Routines persists detail routines (optional; daemon:
	// d.routines, *routines.Store).
	Routines *routines.Store
	// Avatar applies validated avatar images (optional seam).
	Avatar MarketplaceRemoteAvatarSetter
}

// Client builds the marketplace client from these deps (no gating:
// Enabled is the caller's check).
func (d MarketplaceRemoteDeps) Client() (*MarketplaceRemoteClient, error) {
	return NewMarketplaceRemoteClient(MarketplaceRemoteConfig{
		BaseURL:    d.BaseURL,
		Token:      d.Account,
		HTTPClient: d.HTTPClient,
	})
}

// RemoteFuncs binds the five Remote* marketplace funcs. ok is false
// (and the deps zero) unless every prerequisite for a real producer
// is present: a constructible client, the account signed in
// (State()=="signed_in", so a real session token exists), a usable
// local creation store, and a publish AgentSource. With ok=false the
// caller must not inject anything — the AgentMarketplaceWiring then
// keeps publish/install/update unannounced with their honest 400s.
func (d MarketplaceRemoteDeps) RemoteFuncs() (AgentMarketplaceDeps, bool) {
	client, err := d.Client()
	if err != nil || !client.Enabled() {
		return AgentMarketplaceDeps{}, false
	}
	if agentCreateAttachIsNil(d.Local.Store) || d.AgentSource == nil {
		return AgentMarketplaceDeps{}, false
	}
	f := &marketplaceRemoteFuncs{
		client:  client,
		deps:    d,
		factory: newAgentMarketplaceFactory(d.Local),
	}
	return AgentMarketplaceDeps{
		RemotePublish:            f.publish,
		RemoteUnpublish:          f.unpublish,
		RemoteInstallTemplate:    f.installTemplate,
		RemoteInstallMarketplace: f.installMarketplace,
		RemoteUpdateMarketplace:  f.updateMarketplace,
	}, true
}

// MergeRemoteFuncs fills the five Remote* fields of deps with this
// lane's funcs when they bind (RemoteFuncs ok). It reports whether
// anything was merged; a coordinator that prefers explicit fields
// can call RemoteFuncs directly instead.
func (d MarketplaceRemoteDeps) MergeRemoteFuncs(deps *AgentMarketplaceDeps) bool {
	if deps == nil {
		return false
	}
	remote, ok := d.RemoteFuncs()
	if !ok {
		return false
	}
	deps.RemotePublish = remote.RemotePublish
	deps.RemoteUnpublish = remote.RemoteUnpublish
	deps.RemoteInstallTemplate = remote.RemoteInstallTemplate
	deps.RemoteInstallMarketplace = remote.RemoteInstallMarketplace
	deps.RemoteUpdateMarketplace = remote.RemoteUpdateMarketplace
	return true
}

// marketplaceRemoteFuncs is the bound producer set.
type marketplaceRemoteFuncs struct {
	client  *MarketplaceRemoteClient
	deps    MarketplaceRemoteDeps
	factory *agentMarketplaceFactory
}

// ---------------------------------------------------------------------
// Publish / unpublish (agent-publish-v1 remote half)
// ---------------------------------------------------------------------

func (f *marketplaceRemoteFuncs) publish(agentID, card string) (extras.TemplatePublication, error) {
	ctx := context.Background()
	agent, ok := f.deps.AgentSource(agentID)
	if !ok {
		return extras.TemplatePublication{}, errors.New("marketplace remote: agent not found")
	}
	// Snapshot checks mirror agentTemplateSnapshotProblem: the
	// template must carry instructions and a valid avatar seed
	// (PreviewTemplate covers the codec bounds and schedule shapes).
	preview, err := extras.PreviewTemplate(agent)
	if err != nil {
		return extras.TemplatePublication{}, err
	}
	if strings.TrimSpace(preview.Description) == "" {
		return extras.TemplatePublication{}, errors.New("marketplace remote: agent has no instructions to publish")
	}
	if !agentCreateAvatarSeedPattern.MatchString(preview.AvatarSeed) ||
		(preview.AvatarHue != nil && !agentCreateAvatarHues[int64(*preview.AvatarHue)]) {
		return extras.TemplatePublication{}, errors.New("marketplace remote: agent avatar cannot be published")
	}
	embedded := 0
	for _, skill := range preview.Skills {
		if utf16Len(skill.Slug) > 64 && skill.Kind == "embedded" {
			return extras.TemplatePublication{}, errors.New("marketplace remote: embedded skill slug is invalid")
		}
		if skill.Kind == "embedded" {
			embedded++
		}
	}
	if len(preview.Skills) > marketplaceRemoteMaxSkills || embedded > marketplaceRemoteMaxEmbedded {
		return extras.TemplatePublication{}, errors.New("marketplace remote: too many skills to publish")
	}
	var avatarHue *int64
	if preview.AvatarHue != nil {
		hue := int64(*preview.AvatarHue)
		avatarHue = &hue
	}
	snapshot := MarketplaceRemoteSnapshot{
		Name:        preview.Name,
		Title:       preview.Title,
		Description: preview.Description,
		AvatarSeed:  preview.AvatarSeed,
		AvatarHue:   avatarHue,
		Skills:      preview.Skills,
		Routines:    preview.Routines,
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return extras.TemplatePublication{}, fmt.Errorf("marketplace remote: marshal snapshot: %w", err)
	}
	if len(encoded) > marketplaceRemoteSnapshotMaxBytes {
		return extras.TemplatePublication{}, errors.New("marketplace remote: template snapshot is too large")
	}
	// Secret gate (assertNoSecrets parity): refuse before any upload.
	if err := marketplaceRemoteAssertNoSecrets(snapshot); err != nil {
		return extras.TemplatePublication{}, err
	}
	var avatar *MarketplaceRemoteAvatarFile
	if preview.AvatarImage != nil && preview.AvatarImage.Data != "" {
		data, err := base64.StdEncoding.DecodeString(preview.AvatarImage.Data)
		if err != nil {
			return extras.TemplatePublication{}, errors.New("marketplace remote: agent avatar is invalid")
		}
		avatar = &MarketplaceRemoteAvatarFile{MimeType: preview.AvatarImage.MimeType, Data: data}
	}
	var cardPNG []byte
	if card != "" {
		data, err := base64.StdEncoding.DecodeString(card)
		if err != nil || !marketplaceRemoteIsShareCardPNG(data) {
			return extras.TemplatePublication{}, errors.New("marketplace remote: share card is invalid")
		}
		cardPNG = data
	}
	return f.client.PublishTemplate(ctx, agentID, snapshot, avatar, cardPNG)
}

func (f *marketplaceRemoteFuncs) unpublish(agentID string) error {
	ctx := context.Background()
	owned, err := f.client.ListOwnedTemplates(ctx)
	if err != nil {
		return err
	}
	for _, item := range owned {
		if item.SourceAgentID == agentID {
			return f.client.UnpublishTemplate(ctx, item.ID)
		}
	}
	// Nothing published for this agent: the Bun unpublish is a no-op.
	return nil
}

// marketplaceRemoteIsShareCardPNG is isAgentTemplateCardPng: PNG
// signature, IHDR first chunk, 1200×630, ≤1.5 MB.
func marketplaceRemoteIsShareCardPNG(data []byte) bool {
	if len(data) < 24 || len(data) > 1_500_000 {
		return false
	}
	signature := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	for i, b := range signature {
		if data[i] != b {
			return false
		}
	}
	if string(data[12:16]) != "IHDR" {
		return false
	}
	return binary.BigEndian.Uint32(data[16:20]) == 1200 && binary.BigEndian.Uint32(data[20:24]) == 630
}

// ---------------------------------------------------------------------
// Secret scan (assertNoSecrets subset — see the file header)
// ---------------------------------------------------------------------

var (
	marketplaceRemoteBearerSecret = regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._~+/=-]{8,}`)
	marketplaceRemoteAuthHeader   = regexp.MustCompile(`(?i)authorization["']?\s*[=:]+[A-Za-z][A-Za-z0-9_-]{0,31}\s+[A-Za-z0-9._~+/=-]{8,}`)
	// Credential assignment with the value captured so an existing
	// "[redacted]" value does not self-trigger (Bun parity).
	marketplaceRemoteCredentialAssign = regexp.MustCompile(`(?i)(?:password|passwd|passphrase|secret|token|credential|authorization|cookie|api[_-]?key|private[_-]?key|signing[_-]?key)[A-Za-z0-9_.-]{0,64}["']?\s*[=:]+(\[redacted\]|"[^"]*"|'[^']*'|[^\s,;)}\]]+)`)
	marketplaceRemoteWebhookURL       = regexp.MustCompile(`(?i)https://(?:hooks\.slack\.com/(?:services|workflows|triggers)/|(?:(?:canary|ptb)\.)?discord(?:app)?\.com/api/(?:v\d+/)?webhooks/)[^\s"'<>?#)\]]+`)
	marketplaceRemoteJWT              = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*`)
	marketplaceRemotePEMKey           = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]{0,40}PRIVATE KEY-----`)
	marketplaceRemoteCookieSecret     = regexp.MustCompile(`(?i)\bcookie["']?\s*:\s*["']?[^\s=;,"'\\]{1,256}=`)
	marketplaceRemoteQuerySecret      = regexp.MustCompile(`(?i)[?&](?:key|code|ticket|sig)=[^\s"'<>)\]]{8,}`)
	marketplaceRemoteURLPassword      = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]{0,31}://[^\s:/?#@[\]"'<>]{0,256}:[^\s/?#@"'<>]{1,256}@`)
	// Known secret prefixes (Bun KNOWN_SECRET_PREFIXES) without the
	// lookbehind — marketplaceRemoteHasKnownPrefix checks the byte
	// before each match manually.
	marketplaceRemoteKnownPrefix = regexp.MustCompile(`(?:(?:sk-ant|sk-|sk_|xai-|ghp_|gho_|ghu_|ghr_|ghs_|github_pat_|AKIA|xox[abeoprs]-|xapp-|glpat-|rk_live_|rk_test_)[A-Za-z0-9._-]{8,}|whsec_[A-Za-z0-9+/=._-]{8,}|AIza[A-Za-z0-9_-]{30,}|(?:npm|hf|gsk)_[A-Za-z0-9]{30,}|ASIA[A-Z0-9]{16}|ya29\.[A-Za-z0-9_-]{20,}|oba1\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}|1//0[A-Za-z0-9_-]{20,}|GOCSPX-[A-Za-z0-9_-]{20,}|(?:bot)?[0-9]{6,12}:[A-Za-z0-9_-]{35})`)
)

// marketplaceRemoteContainsSecret reports whether text carries a
// recognizable secret shape. It is a publish gate, not a redactor:
// a hit refuses the upload; nothing is echoed into the error.
func marketplaceRemoteContainsSecret(text string) bool {
	if marketplaceRemoteBearerSecret.MatchString(text) ||
		marketplaceRemoteAuthHeader.MatchString(text) ||
		marketplaceRemoteWebhookURL.MatchString(text) ||
		marketplaceRemotePEMKey.MatchString(text) ||
		marketplaceRemoteCookieSecret.MatchString(text) ||
		marketplaceRemoteQuerySecret.MatchString(text) ||
		marketplaceRemoteURLPassword.MatchString(text) {
		return true
	}
	for _, match := range marketplaceRemoteCredentialAssign.FindAllStringSubmatch(text, -1) {
		if match[1] != "[redacted]" {
			return true
		}
	}
	if marketplaceRemoteHasBoundedMatch(marketplaceRemoteJWT, text) ||
		marketplaceRemoteHasBoundedMatch(marketplaceRemoteKnownPrefix, text) {
		return true
	}
	return false
}

// marketplaceRemoteHasBoundedMatch mirrors the Bun negative
// lookbehind (?<![A-Za-z0-9_-]): a match counts only when the byte
// before it is not a token byte.
func marketplaceRemoteHasBoundedMatch(pattern *regexp.Regexp, text string) bool {
	for _, loc := range pattern.FindAllStringIndex(text, -1) {
		if loc[0] == 0 {
			return true
		}
		before := text[loc[0]-1]
		if !(before >= 'A' && before <= 'Z' || before >= 'a' && before <= 'z' ||
			before >= '0' && before <= '9' || before == '_' || before == '-') {
			return true
		}
	}
	return false
}

// marketplaceRemoteAssertNoSecrets scans exactly the fields the Bun
// assertNoSecrets scans (skill names are not scanned, embedded
// markdown is). Errors name the field, never the content.
func marketplaceRemoteAssertNoSecrets(snapshot MarketplaceRemoteSnapshot) error {
	fields := []struct {
		label string
		text  string
	}{
		{"template name", snapshot.Name},
		{"template title", snapshot.Title},
		{"template instructions", snapshot.Description},
	}
	for _, routine := range snapshot.Routines {
		fields = append(fields,
			struct {
				label string
				text  string
			}{"a routine name", routine.Name},
			struct {
				label string
				text  string
			}{"a routine instruction", routine.Instruction})
	}
	for _, skill := range snapshot.Skills {
		if skill.Kind == "embedded" {
			fields = append(fields, struct {
				label string
				text  string
			}{"an embedded skill", skill.Markdown})
		}
	}
	for _, field := range fields {
		if marketplaceRemoteContainsSecret(field.text) {
			return fmt.Errorf("marketplace remote: %s contains a secret", field.label)
		}
	}
	return nil
}

// ---------------------------------------------------------------------
// Install / update apply (agent-install-v1, agent-update-v1 remote half)
// ---------------------------------------------------------------------

type marketplaceRemoteSkillToInstall struct {
	kind      string // "marketplace" | "embedded"
	skillID   string
	versionID string
	slug      string
	name      string
	markdown  string
}

type marketplaceRemoteApplyInput struct {
	name        string
	title       string
	description string
	avatarSeed  string
	avatarHue   *int64
	skills      []marketplaceRemoteSkillToInstall
	routines    []MarketplaceRemoteRoutine
	timezone    string
	avatarData  []byte
	avatarMime  string
}

func (f *marketplaceRemoteFuncs) installTemplate(input extras.InstallTemplateInput) (extras.InstalledAgent, error) {
	ctx := context.Background()
	detail, err := f.client.GetTemplateDetail(ctx, input.TemplateID)
	if err != nil {
		return extras.InstalledAgent{}, err
	}
	if detail.UpdatedAt != input.ExpectedUpdatedAt {
		return extras.InstalledAgent{}, errors.New("marketplace remote: template changed since it was opened")
	}
	avatarData, avatarMime, err := f.downloadAvatar(ctx, detail.AvatarURL)
	if err != nil {
		return extras.InstalledAgent{}, err
	}
	skills := make([]marketplaceRemoteSkillToInstall, 0, len(detail.Skills))
	for _, skill := range detail.Skills {
		skills = append(skills, marketplaceRemoteSkillToInstall{
			kind: skill.Kind, skillID: skill.SkillID, versionID: skill.VersionID,
			slug: skill.Slug, name: skill.Name, markdown: skill.Markdown,
		})
	}
	return f.applyInstall(ctx, marketplaceRemoteApplyInput{
		name: detail.Name, title: detail.Title, description: detail.Description,
		avatarSeed: detail.AvatarSeed, avatarHue: detail.AvatarHue,
		skills: skills, routines: detail.Routines, timezone: input.Timezone,
		avatarData: avatarData, avatarMime: avatarMime,
	})
}

func (f *marketplaceRemoteFuncs) installMarketplace(input extras.InstallMarketplaceInput) (extras.InstalledAgent, error) {
	ctx := context.Background()
	detail, err := f.client.GetMarketplaceListing(ctx, input.ListingID)
	if err != nil {
		return extras.InstalledAgent{}, err
	}
	avatarData, avatarMime, err := f.downloadAvatar(ctx, detail.AvatarURL)
	if err != nil {
		return extras.InstalledAgent{}, err
	}
	skills := make([]marketplaceRemoteSkillToInstall, 0, len(detail.Skills))
	for _, skill := range detail.Skills {
		skills = append(skills, marketplaceRemoteSkillToInstall{
			kind: "marketplace", skillID: skill.SkillID, versionID: skill.VersionID,
			slug: skill.Slug, name: skill.Name,
		})
	}
	installed, err := f.applyInstall(ctx, marketplaceRemoteApplyInput{
		name: detail.Name, title: detail.Title, description: detail.Description,
		avatarSeed: detail.AvatarSeed, avatarHue: detail.AvatarHue,
		skills: skills, routines: detail.Routines, timezone: input.Timezone,
		avatarData: avatarData, avatarMime: avatarMime,
	})
	if err != nil {
		return extras.InstalledAgent{}, err
	}
	// Receipt (Bun: fresh installs only, failure swallowed).
	_ = f.client.RecordInstall(ctx, detail.ID, input.ReceiptID)
	return installed, nil
}

func (f *marketplaceRemoteFuncs) updateMarketplace(ctx context.Context, req AgentMarketplaceUpdateRequest) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	detail, err := f.client.GetMarketplaceListing(ctx, req.ListingID)
	if err != nil {
		return "", err
	}
	store := f.deps.Local.Store
	if _, found, err := store.Agent(ctx, req.AgentID); err != nil {
		return "", err
	} else if !found {
		return "", errors.New("marketplace remote: installed agent not found")
	}
	updater, ok := store.(marketplaceRemoteProfileUpdater)
	if !ok {
		return "", errors.New("marketplace remote: agent profile update is unavailable on this host")
	}
	avatarData, avatarMime, err := f.downloadAvatar(ctx, detail.AvatarURL)
	if err != nil {
		return "", err
	}
	skills := make([]marketplaceRemoteSkillToInstall, 0, len(detail.Skills))
	for _, skill := range detail.Skills {
		skills = append(skills, marketplaceRemoteSkillToInstall{
			kind: "marketplace", skillID: skill.SkillID, versionID: skill.VersionID,
			slug: skill.Slug, name: skill.Name,
		})
	}
	// Bun order for an existing agent: skills, routines, profile,
	// avatar — a failure before the profile step leaves the agent's
	// profile untouched.
	if err := f.applySkills(ctx, req.AgentID, skills); err != nil {
		return "", err
	}
	if err := f.applyRoutines(ctx, req.AgentID, req.Timezone, detail.Routines); err != nil {
		return "", err
	}
	if err := updater.AgentAdminFinalSetProfile(ctx, req.AgentID, AgentAdminFinalProfileDraft{
		Name: detail.Name, Title: detail.Title, Description: detail.Description,
		AvatarSeed: detail.AvatarSeed, AvatarHue: detail.AvatarHue,
	}); err != nil {
		return "", err
	}
	if err := f.applyAvatar(ctx, req.AgentID, avatarData, avatarMime); err != nil {
		return "", err
	}
	return detail.Name, nil
}

// applyInstall creates the profile from the remote detail and then
// applies skills/routines/avatar through the injected seams. Any
// failure after creation rolls the profile back (row + workspace),
// mirroring the Bun deleteAgent rollback.
func (f *marketplaceRemoteFuncs) applyInstall(ctx context.Context, in marketplaceRemoteApplyInput) (extras.InstalledAgent, error) {
	installed, workspacePath, threadID, err := f.factory.createProfile(ctx, in.name, in.description, in.avatarSeed, nil)
	if err != nil {
		return extras.InstalledAgent{}, err
	}
	rollback := func(err error) (extras.InstalledAgent, error) {
		f.factory.rollback(ctx, installed.AgentID, threadID, workspacePath)
		return extras.InstalledAgent{}, err
	}
	if err := f.applySkills(ctx, installed.AgentID, in.skills); err != nil {
		return rollback(err)
	}
	if err := f.applyRoutines(ctx, installed.AgentID, in.timezone, in.routines); err != nil {
		return rollback(err)
	}
	if err := f.applyAvatar(ctx, installed.AgentID, in.avatarData, in.avatarMime); err != nil {
		return rollback(err)
	}
	return installed, nil
}

func (f *marketplaceRemoteFuncs) applySkills(ctx context.Context, agentID string, skills []marketplaceRemoteSkillToInstall) error {
	if f.deps.Skills == nil || len(skills) == 0 {
		return nil
	}
	for _, skill := range skills {
		var err error
		if skill.kind == "embedded" {
			err = f.deps.Skills.InstallEmbeddedSkill(ctx, agentID, MarketplaceRemoteEmbeddedSkill{
				Slug: skill.slug, Name: skill.name, Markdown: skill.markdown,
			})
		} else {
			err = f.deps.Skills.InstallMarketplaceSkillVersion(ctx, agentID, skill.skillID, skill.versionID)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (f *marketplaceRemoteFuncs) applyRoutines(ctx context.Context, agentID, timezone string, detail []MarketplaceRemoteRoutine) error {
	if f.deps.Routines == nil || len(detail) == 0 {
		return nil
	}
	for _, routine := range detail {
		name, instruction, tz := routine.Name, routine.Instruction, timezone
		active := routine.Active
		_, err := f.deps.Routines.SaveRoutine(ctx, agentID, "", routines.RoutineInput{
			Name: &name, Instruction: &instruction, Active: &active,
			Timezone: &tz, Schedule: marketplaceRemoteLocalSchedule(routine.Schedule),
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (f *marketplaceRemoteFuncs) applyAvatar(ctx context.Context, agentID string, data []byte, mimeType string) error {
	if f.deps.Avatar == nil || len(data) == 0 {
		return nil
	}
	return f.deps.Avatar.SetAgentAvatarImage(ctx, agentID, mimeType, data)
}

// downloadAvatar fetches and sniffs the detail avatar (Bun:
// downloadAuthorized + imageMimeType). A nil URL means no avatar. An
// unrecognized image fails before any local mutation.
func (f *marketplaceRemoteFuncs) downloadAvatar(ctx context.Context, avatarURL *string) ([]byte, string, error) {
	if avatarURL == nil || strings.TrimSpace(*avatarURL) == "" {
		return nil, "", nil
	}
	data, err := f.client.DownloadAuthorized(ctx, *avatarURL)
	if err != nil {
		return nil, "", err
	}
	mimeType := marketplaceRemoteImageMimeType(data)
	if mimeType == "" {
		return nil, "", errors.New("marketplace remote: avatar is invalid")
	}
	return data, mimeType, nil
}

// marketplaceRemoteImageMimeType is imageMimeType from the Bun
// marketplace service: magic-byte sniffing for png/jpeg/webp.
func marketplaceRemoteImageMimeType(data []byte) string {
	switch {
	case len(data) >= 4 && data[0] == 0x89 && data[1] == 0x50 && data[2] == 0x4e && data[3] == 0x47:
		return "image/png"
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "image/jpeg"
	case len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

// marketplaceRemoteLocalSchedule is localSchedule: an interval
// routine's anchor stamps at install time; every other schedule is
// passed through unchanged. An undecodable schedule passes through
// untouched so the routines store remains the rejection point.
func marketplaceRemoteLocalSchedule(raw json.RawMessage) json.RawMessage {
	var schedule map[string]any
	if err := json.Unmarshal(raw, &schedule); err != nil || schedule["kind"] != "interval" {
		return raw
	}
	schedule["anchorAt"] = time.Now().UTC().Format(time.RFC3339)
	encoded, err := json.Marshal(schedule)
	if err != nil {
		return raw
	}
	return encoded
}
