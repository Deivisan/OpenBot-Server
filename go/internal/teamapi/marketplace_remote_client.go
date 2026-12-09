// Marketplace remote client (lane marketplace_remote): the CentralAuth
// HTTP client behind the gated AgentMarketplaceDeps remote funcs
// (agent-publish-v1, agent-install-v1, agent-update-v1).
//
// Fork evidence at the pin (5221b9a222):
//
//   - Bun AgentTemplateService.publish POSTs multipart form
//     {snapshot (JSON), sourceAgentId, avatar?, card?} to
//     /v1/agent-templates/ via requestAuthorized (30s timeout) and
//     decodes an OwnedTemplate {id, sourceAgentId, updatedAt}; the
//     wire publication is {templateId: id, shareUrl:
//     createAgentTemplateShareUrl(id, shareOrigin), publishedAt:
//     updatedAt}. Unpublish lists GET /v1/agent-templates/mine, finds
//     sourceAgentId, then DELETE /v1/agent-templates/{id} expecting
//     {deleted: true}. Template install/update read
//     GET /v1/agent-templates/{id} (decodeAgentTemplateDetail) and
//     GET /v1/marketplace/agents/{id}/listing
//     (decodeMarketplaceAgentDetail); the marketplace install receipt
//     is POST /v1/marketplace/agents/{id}/install {receiptId} →
//     {installed: true} (CentralAuth auth-api routes confirm the
//     multipart fields, the 201 publish answer and the receipt shape).
//   - CentralAuthManager.requestAuthorized: no session token → 401
//     "sign in required" before any request; the bearer is the account
//     access token (POST /v1/auth/access-token exchange, session-token
//     fallback — the Go account client's fetchBearer parity, retried
//     here only via the token source: no second retry layer).
//     downloadAuthorized is a bearer GET with a 30s timeout.
//     resolveApiUrl resolves paths against the API base.
//   - Share URL (agent-template-links.ts): origin is the API origin
//     when it is a loopback http origin, else
//     https://openbot.run; the URL is <origin>/agents/<22-char id>.
//
// This Go host's account client does not export its bearer yet:
// the token source is the MarketplaceRemoteTokenSource interface
// (BearerToken/APIURL/State) and the coordinator adds the one-method
// BearerToken export to internal/account (see the lane report). No
// token is ever logged or embedded in an error: errors carry a status
// and at most a 200-rune truncated response prefix (account parity).
package teamapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

// Timeouts mirror the Bun/account cadence: a plain authorized request
// caps at 15s (account.RequestTimeout); the publish upload and the
// avatar download allow 30s (Bun call-site timeouts).
const (
	marketplaceRemoteRequestTimeout  = 15 * time.Second
	marketplaceRemoteUploadTimeout   = 30 * time.Second
	marketplaceRemoteDownloadTimeout = 30 * time.Second
	// marketplaceRemoteMaxResponseBytes caps every CentralAuth read
	// (detail JSON carries embedded skill markdown; 16 MiB is far
	// beyond any snapshot the codecs admit — snapshot wire cap is
	// 1 MB — and bounds a pathological/misbehaving peer).
	marketplaceRemoteMaxResponseBytes = 16 * 1024 * 1024
	// marketplaceRemoteSnapshotMaxBytes is AGENT_TEMPLATE_LIMITS.
	// snapshotBytes in the fork contracts.
	marketplaceRemoteSnapshotMaxBytes = 1_000_000
	// marketplaceRemoteErrorRunes caps the response prefix kept in an
	// error message (account truncateForError parity).
	marketplaceRemoteErrorRunes = 200
)

// Sentinel marketplace failures. Callers (and the extras adapters'
// 409 mapping) distinguish signed-out / unauthorized / not-found from
// generic transport or server failures with errors.Is. No sentinel
// message ever carries a token.
var (
	// ErrMarketplaceRemoteSignedOut: no usable account bearer (the
	// token source reports signed out, returns no token, or fails
	// with the account signed-out state). No request was sent.
	ErrMarketplaceRemoteSignedOut = errors.New("marketplace remote: not signed in")
	// ErrMarketplaceRemoteUnauthorized: CentralAuth answered
	// 401/403 for the authorized request.
	ErrMarketplaceRemoteUnauthorized = errors.New("marketplace remote: unauthorized")
	// ErrMarketplaceRemoteNotFound: CentralAuth answered 404.
	ErrMarketplaceRemoteNotFound = errors.New("marketplace remote: not found")
)

// MarketplaceRemoteTokenSource is the account seam the client rides:
// the bearer provider plus the local (network-free) signed-in gate.
// *account.Client satisfies it once the coordinator adds the
// BearerToken export; tests substitute a fake.
type MarketplaceRemoteTokenSource interface {
	// BearerToken returns the current account access bearer
	// (access-token exchange with session-token fallback). It must
	// never be logged by callers.
	BearerToken(ctx context.Context) (string, error)
	// APIURL is the CentralAuth base URL (no trailing slash needed).
	APIURL() string
	// State is "signed_in" only with a session token and a host
	// identity loaded (account.Client.State parity).
	State() string
}

// MarketplaceRemoteConfig configures a MarketplaceRemoteClient.
type MarketplaceRemoteConfig struct {
	// BaseURL overrides the token source's APIURL when set. It must
	// be an http(s) URL with a host and no userinfo.
	BaseURL string
	// Token is the account bearer source (required).
	Token MarketplaceRemoteTokenSource
	// HTTPClient is the transport; nil uses a plain client and the
	// per-call context deadlines below. Tests inject the
	// httptest-backed client.
	HTTPClient *http.Client
}

// MarketplaceRemoteClient is the CentralAuth marketplace client: one
// authorized JSON/multipart transport over an injected token source.
// Safe for concurrent use (the token source and http client are).
type MarketplaceRemoteClient struct {
	baseURL    string
	token      MarketplaceRemoteTokenSource
	httpClient *http.Client
}

// marketplaceRemoteTemplateIDPattern is AGENT_TEMPLATE_ID_PATTERN
// (/^[A-Za-z0-9_-]{22}$/) from agent-template-links.ts.
var marketplaceRemoteTemplateIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)

// NewMarketplaceRemoteClient builds the client or fails honestly:
// a nil token source, or a base URL that is not a plain http(s)
// origin+path without userinfo, is a wiring error, never a request.
func NewMarketplaceRemoteClient(cfg MarketplaceRemoteConfig) (*MarketplaceRemoteClient, error) {
	if cfg.Token == nil {
		return nil, errors.New("marketplace remote: account token source is required")
	}
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = strings.TrimSpace(cfg.Token.APIURL())
	}
	if base == "" {
		return nil, errors.New("marketplace remote: CentralAuth base URL is required")
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" || parsed.User != nil ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, errors.New("marketplace remote: CentralAuth base URL is invalid")
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &MarketplaceRemoteClient{
		baseURL:    strings.TrimRight(base, "/"),
		token:      cfg.Token,
		httpClient: httpClient,
	}, nil
}

// BaseURL is the CentralAuth base the client targets (no trailing
// slash, never carries a token).
func (c *MarketplaceRemoteClient) BaseURL() string {
	if c == nil {
		return ""
	}
	return c.baseURL
}

// Enabled reports whether the account is locally signed in — the
// wiring gate (no network: State is the account client's loaded
// session+identity check). A nil client is never enabled.
func (c *MarketplaceRemoteClient) Enabled() bool {
	return c != nil && c.token != nil && c.token.State() == "signed_in"
}

// bearer resolves the call-time bearer. Signed out (gate closed,
// token source error, or an empty token) is ErrMarketplaceRemoteSignedOut
// and no request follows. The token itself is returned only to the
// Authorization header — never to an error or a log.
func (c *MarketplaceRemoteClient) bearer(ctx context.Context) (string, error) {
	if !c.Enabled() {
		return "", fmt.Errorf("%w: sign-in required", ErrMarketplaceRemoteSignedOut)
	}
	token, err := c.token.BearerToken(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: access token unavailable: %w", ErrMarketplaceRemoteSignedOut, err)
	}
	if strings.TrimSpace(token) == "" {
		return "", fmt.Errorf("%w: access token unavailable", ErrMarketplaceRemoteSignedOut)
	}
	return token, nil
}

// do performs one authorized request with a per-call deadline and
// maps the outcome: 2xx → body; 401/403 → unauthorized sentinel;
// 404 → not-found sentinel; anything else → status + truncated body.
// The bearer goes only into the Authorization header.
func (c *MarketplaceRemoteClient) do(ctx context.Context, method, path string, body []byte, contentType string, timeout time.Duration) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	bearer, err := c.bearer(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, fmt.Errorf("marketplace remote: request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("marketplace remote: request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, marketplaceRemoteMaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("marketplace remote: read response: %w", err)
	}
	if len(raw) > marketplaceRemoteMaxResponseBytes {
		return nil, errors.New("marketplace remote: response too large")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := marketplaceRemoteTruncateForError(raw)
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, fmt.Errorf("%w: HTTP %d %s", ErrMarketplaceRemoteUnauthorized, resp.StatusCode, detail)
		case http.StatusNotFound:
			return nil, fmt.Errorf("%w: HTTP %d %s", ErrMarketplaceRemoteNotFound, resp.StatusCode, detail)
		default:
			return nil, fmt.Errorf("marketplace remote: HTTP %d %s", resp.StatusCode, detail)
		}
	}
	return raw, nil
}

// doJSON marshals payload (nil → no body), sends it, and decodes the
// JSON answer into out (nil out skips decoding).
func (c *MarketplaceRemoteClient) doJSON(ctx context.Context, method, path string, payload any, out any) ([]byte, error) {
	var body []byte
	contentType := ""
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marketplace remote: marshal request: %w", err)
		}
		body = raw
		contentType = "application/json"
	}
	raw, err := c.do(ctx, method, path, body, contentType, marketplaceRemoteRequestTimeout)
	if err != nil {
		return nil, err
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return raw, fmt.Errorf("marketplace remote: response is not JSON: %w", err)
		}
	}
	return raw, nil
}

// marketplaceRemoteTruncateForError keeps at most 200 runes of a
// response body for an error message (never a token: the body is the
// server's answer text, and the request bearer is not echoed by Go's
// transport into it).
func marketplaceRemoteTruncateForError(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if runes := []rune(text); len(runes) > marketplaceRemoteErrorRunes {
		text = string(runes[:marketplaceRemoteErrorRunes])
	}
	return text
}

// ---------------------------------------------------------------------
// Wire shapes (fork contracts: ipc-agent-templates.ts,
// ipc-marketplace-agents.ts)
// ---------------------------------------------------------------------

// MarketplaceRemoteSnapshot is the publish snapshot wire
// (AgentTemplateSnapshot after toAgentTemplateSnapshot trims):
// exactly the fields the multipart "snapshot" part carries.
type MarketplaceRemoteSnapshot struct {
	Name        string                   `json:"name"`
	Title       string                   `json:"title"`
	Description string                   `json:"description"`
	AvatarSeed  string                   `json:"avatarSeed"`
	AvatarHue   *int64                   `json:"avatarHue"`
	Skills      []extras.TemplateSkill   `json:"skills"`
	Routines    []extras.TemplateRoutine `json:"routines"`
}

// MarketplaceRemoteAvatarFile is the optional publish avatar part.
type MarketplaceRemoteAvatarFile struct {
	MimeType string
	Data     []byte
}

// MarketplaceRemoteOwnedTemplate is one item of
// GET /v1/agent-templates/mine (and the publish answer).
type MarketplaceRemoteOwnedTemplate struct {
	ID            string `json:"id"`
	SourceAgentID string `json:"sourceAgentId"`
	UpdatedAt     string `json:"updatedAt"`
}

// MarketplaceRemoteTemplateSkill is one skill of a template detail
// (kind "marketplace" | "embedded").
type MarketplaceRemoteTemplateSkill struct {
	Kind      string `json:"kind"`
	SkillID   string `json:"skillId,omitempty"`
	VersionID string `json:"versionId,omitempty"`
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	Version   int    `json:"version,omitempty"`
	Markdown  string `json:"markdown,omitempty"`
}

// MarketplaceRemoteMarketplaceSkill is one skill of a marketplace
// listing detail (MarketplaceAgentSkill — no kind on the wire).
type MarketplaceRemoteMarketplaceSkill struct {
	SkillID   string `json:"skillId"`
	VersionID string `json:"versionId"`
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	Version   int    `json:"version"`
}

// MarketplaceRemoteRoutine is one routine of a detail. The schedule
// stays raw JSON: the local apply seam owns schedule decoding
// (Bun validates isReleasedRoutineSchedule; the Go routines store
// re-validates on save, and an unrecognized schedule fails that save
// honestly instead of being laundered here).
type MarketplaceRemoteRoutine struct {
	Name        string          `json:"name"`
	Instruction string          `json:"instruction"`
	Active      bool            `json:"active"`
	Schedule    json.RawMessage `json:"schedule"`
}

// MarketplaceRemoteTemplateDetail is GET /v1/agent-templates/{id}
// (AgentTemplateDetail: snapshot + id/avatarUrl/creatorName/updatedAt).
type MarketplaceRemoteTemplateDetail struct {
	ID          string                           `json:"id"`
	Name        string                           `json:"name"`
	Title       string                           `json:"title"`
	Description string                           `json:"description"`
	AvatarSeed  string                           `json:"avatarSeed"`
	AvatarHue   *int64                           `json:"avatarHue"`
	Skills      []MarketplaceRemoteTemplateSkill `json:"skills"`
	Routines    []MarketplaceRemoteRoutine       `json:"routines"`
	AvatarURL   *string                          `json:"avatarUrl"`
	CreatorName string                           `json:"creatorName"`
	UpdatedAt   string                           `json:"updatedAt"`
}

// MarketplaceRemoteListingDetail is
// GET /v1/marketplace/agents/{id}/listing (MarketplaceAgentDetail:
// summary + versionId + skills + routines).
type MarketplaceRemoteListingDetail struct {
	ID          string                              `json:"id"`
	Name        string                              `json:"name"`
	Title       string                              `json:"title"`
	Description string                              `json:"description"`
	CreatorName string                              `json:"creatorName"`
	Version     int                                 `json:"version"`
	VersionID   string                              `json:"versionId"`
	AvatarSeed  string                              `json:"avatarSeed"`
	AvatarHue   *int64                              `json:"avatarHue"`
	AvatarURL   *string                             `json:"avatarUrl"`
	Skills      []MarketplaceRemoteMarketplaceSkill `json:"skills"`
	Routines    []MarketplaceRemoteRoutine          `json:"routines"`
	UpdatedAt   string                              `json:"updatedAt"`
}

// Decode bounds, mirroring INPUT_LIMITS (agentName 80, agentTitle 120,
// agentDescription 2000) and AGENT_TEMPLATE_LIMITS (skills 32,
// embedded 10, skill markdown 65536, skill name 80, slug 64) from the
// fork contracts — the same bounds the local profile factory enforces.
const (
	marketplaceRemoteMaxName        = 80
	marketplaceRemoteMaxTitle       = 120
	marketplaceRemoteMaxDescription = 2_000
	marketplaceRemoteMaxSkills      = 32
	marketplaceRemoteMaxEmbedded    = 10
	marketplaceRemoteMaxSkillMD     = 65_536
	marketplaceRemoteMaxSkillName   = 80
	marketplaceRemoteMaxRoutines    = 128
	marketplaceRemoteMaxRoutineName = 256
	marketplaceRemoteMaxInstruction = 100_000
)

var marketplaceRemoteEmbeddedSlugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

func marketplaceRemoteInvalidResponse() error {
	return errors.New("marketplace remote: invalid response")
}

// validateProfileFields checks the shared snapshot/profile fields of
// a detail answer (Bun isAgentTemplateSnapshot/isMarketplaceAgentSummary
// subset: required strings within INPUT_LIMITS, avatar seed pattern,
// hue in the palette). Bounds are UTF-16 units like every wire limit.
func marketplaceRemoteValidateProfileFields(name, title, description, avatarSeed string, avatarHue *int64) error {
	if strings.TrimSpace(name) == "" || utf16Len(name) > marketplaceRemoteMaxName ||
		utf16Len(title) > marketplaceRemoteMaxTitle ||
		strings.TrimSpace(description) == "" || utf16Len(description) > marketplaceRemoteMaxDescription ||
		!agentCreateAvatarSeedPattern.MatchString(avatarSeed) ||
		(avatarHue != nil && !agentCreateAvatarHues[*avatarHue]) {
		return marketplaceRemoteInvalidResponse()
	}
	return nil
}

func marketplaceRemoteValidateRoutines(routines []MarketplaceRemoteRoutine) error {
	if routines == nil || len(routines) > marketplaceRemoteMaxRoutines {
		return marketplaceRemoteInvalidResponse()
	}
	for _, routine := range routines {
		schedule := strings.TrimSpace(string(routine.Schedule))
		if strings.TrimSpace(routine.Name) == "" || utf16Len(routine.Name) > marketplaceRemoteMaxRoutineName ||
			utf16Len(routine.Instruction) > marketplaceRemoteMaxInstruction ||
			schedule == "" || schedule[0] != '{' {
			return marketplaceRemoteInvalidResponse()
		}
	}
	return nil
}

func marketplaceRemoteValidateTemplateSkill(skill MarketplaceRemoteTemplateSkill) error {
	switch skill.Kind {
	case "marketplace":
		if skill.SkillID == "" || utf16Len(skill.SkillID) > 256 ||
			skill.VersionID == "" || utf16Len(skill.VersionID) > 256 ||
			skill.Slug == "" || utf16Len(skill.Slug) > 256 ||
			skill.Name == "" || utf16Len(skill.Name) > 256 || skill.Version < 0 {
			return marketplaceRemoteInvalidResponse()
		}
	case "embedded":
		if !marketplaceRemoteEmbeddedSlugPattern.MatchString(skill.Slug) ||
			strings.TrimSpace(skill.Name) == "" || utf16Len(skill.Name) > marketplaceRemoteMaxSkillName ||
			strings.TrimSpace(skill.Markdown) == "" || utf16Len(skill.Markdown) > marketplaceRemoteMaxSkillMD {
			return marketplaceRemoteInvalidResponse()
		}
	default:
		return marketplaceRemoteInvalidResponse()
	}
	return nil
}

func marketplaceRemoteValidateMarketplaceSkill(skill MarketplaceRemoteMarketplaceSkill) error {
	if skill.SkillID == "" || utf16Len(skill.SkillID) > 256 ||
		skill.VersionID == "" || utf16Len(skill.VersionID) > 256 ||
		skill.Slug == "" || utf16Len(skill.Slug) > 256 ||
		skill.Name == "" || utf16Len(skill.Name) > 256 || skill.Version < 0 {
		return marketplaceRemoteInvalidResponse()
	}
	return nil
}

// validateMarketplaceRemoteOwned checks one owned-template answer
// (Bun isOwnedTemplate: id is a template id, sourceAgentId and
// updatedAt are strings).
func marketplaceRemoteValidateOwned(owned MarketplaceRemoteOwnedTemplate) error {
	if !marketplaceRemoteTemplateIDPattern.MatchString(owned.ID) ||
		owned.SourceAgentID == "" || owned.UpdatedAt == "" {
		return marketplaceRemoteInvalidResponse()
	}
	return nil
}

// ---------------------------------------------------------------------
// Share URL (agent-template-links.ts parity)
// ---------------------------------------------------------------------

// TemplateShareURL builds the public template link for an owned
// template id: the API origin when it is a loopback http origin,
// else https://openbot.run, plus /agents/<id>. An id that is not a
// template id is an error — never a fabricated link.
func (c *MarketplaceRemoteClient) TemplateShareURL(templateID string) (string, error) {
	if !marketplaceRemoteTemplateIDPattern.MatchString(templateID) {
		return "", errors.New("marketplace remote: invalid template id")
	}
	origin := ""
	if c != nil {
		if parsed, err := url.Parse(c.baseURL); err == nil {
			origin = parsed.Scheme + "://" + parsed.Host
		}
	}
	return marketplaceRemoteShareOrigin(origin) + "/agents/" + templateID, nil
}

// marketplaceRemoteShareOrigin is agentTemplateShareOrigin:
// a loopback http origin passes through; everything else canonicalizes
// to https://openbot.run.
func marketplaceRemoteShareOrigin(apiOrigin string) string {
	if apiOrigin != "https://openbot.run" && marketplaceRemoteIsShareOrigin(apiOrigin) {
		return apiOrigin
	}
	return "https://openbot.run"
}

// marketplaceRemoteIsShareOrigin is isAgentTemplateShareOrigin.
func marketplaceRemoteIsShareOrigin(origin string) bool {
	if origin == "https://openbot.run" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "http" {
		return false
	}
	host := parsed.Hostname()
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return false
	}
	// url.origin === origin: no userinfo, path, query or fragment.
	return parsed.User == nil && parsed.Path == "" && parsed.RawQuery == "" && parsed.Fragment == ""
}

// ---------------------------------------------------------------------
// Marketplace operations
// ---------------------------------------------------------------------

// PublishTemplate uploads the snapshot (+ optional avatar/card files)
// as multipart form to POST /v1/agent-templates/ and returns the
// wire publication built from the owned answer. The snapshot is
// trimmed here (toAgentTemplateSnapshot parity) so callers cannot
// observably diverge; bounds/secret checks are the caller's producer
// duties (the wiring validates before calling).
func (c *MarketplaceRemoteClient) PublishTemplate(ctx context.Context, agentID string, snapshot MarketplaceRemoteSnapshot, avatar *MarketplaceRemoteAvatarFile, cardPNG []byte) (extras.TemplatePublication, error) {
	snapshot.Name = strings.TrimSpace(snapshot.Name)
	snapshot.Title = strings.TrimSpace(snapshot.Title)
	snapshot.Description = strings.TrimSpace(snapshot.Description)
	if snapshot.Skills == nil {
		snapshot.Skills = []extras.TemplateSkill{}
	}
	if snapshot.Routines == nil {
		snapshot.Routines = []extras.TemplateRoutine{}
	}
	snapshotJSON, err := json.Marshal(snapshot)
	if err != nil {
		return extras.TemplatePublication{}, fmt.Errorf("marketplace remote: marshal snapshot: %w", err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("snapshot", string(snapshotJSON)); err != nil {
		return extras.TemplatePublication{}, fmt.Errorf("marketplace remote: form: %w", err)
	}
	if err := writer.WriteField("sourceAgentId", agentID); err != nil {
		return extras.TemplatePublication{}, fmt.Errorf("marketplace remote: form: %w", err)
	}
	if avatar != nil && len(avatar.Data) > 0 {
		part, err := writer.CreatePart(marketplaceRemotePartHeader("avatar", "avatar", avatar.MimeType))
		if err != nil {
			return extras.TemplatePublication{}, fmt.Errorf("marketplace remote: form: %w", err)
		}
		if _, err := part.Write(avatar.Data); err != nil {
			return extras.TemplatePublication{}, fmt.Errorf("marketplace remote: form: %w", err)
		}
	}
	if len(cardPNG) > 0 {
		part, err := writer.CreatePart(marketplaceRemotePartHeader("card", "card.png", "image/png"))
		if err != nil {
			return extras.TemplatePublication{}, fmt.Errorf("marketplace remote: form: %w", err)
		}
		if _, err := part.Write(cardPNG); err != nil {
			return extras.TemplatePublication{}, fmt.Errorf("marketplace remote: form: %w", err)
		}
	}
	if err := writer.Close(); err != nil {
		return extras.TemplatePublication{}, fmt.Errorf("marketplace remote: form: %w", err)
	}
	raw, err := c.do(ctx, http.MethodPost, "/v1/agent-templates/", body.Bytes(), writer.FormDataContentType(), marketplaceRemoteUploadTimeout)
	if err != nil {
		return extras.TemplatePublication{}, err
	}
	var owned MarketplaceRemoteOwnedTemplate
	if err := json.Unmarshal(raw, &owned); err != nil {
		return extras.TemplatePublication{}, marketplaceRemoteInvalidResponse()
	}
	if err := marketplaceRemoteValidateOwned(owned); err != nil {
		return extras.TemplatePublication{}, err
	}
	shareURL, err := c.TemplateShareURL(owned.ID)
	if err != nil {
		return extras.TemplatePublication{}, err
	}
	return extras.TemplatePublication{
		TemplateID:  owned.ID,
		ShareURL:    shareURL,
		PublishedAt: owned.UpdatedAt,
	}, nil
}

func marketplaceRemotePartHeader(field, filename, contentType string) map[string][]string {
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	return map[string][]string{
		"Content-Disposition": {
			fmt.Sprintf(`form-data; name=%q; filename=%q`, field, filename),
		},
		"Content-Type": {contentType},
	}
}

// ListOwnedTemplates reads GET /v1/agent-templates/mine (the caller's
// owned templates, newest whatever the server orders — the unpublish
// lookup matches sourceAgentId and does not depend on order).
func (c *MarketplaceRemoteClient) ListOwnedTemplates(ctx context.Context) ([]MarketplaceRemoteOwnedTemplate, error) {
	var owned []MarketplaceRemoteOwnedTemplate
	if _, err := c.doJSON(ctx, http.MethodGet, "/v1/agent-templates/mine", nil, &owned); err != nil {
		return nil, err
	}
	if owned == nil {
		return nil, marketplaceRemoteInvalidResponse()
	}
	for _, item := range owned {
		if err := marketplaceRemoteValidateOwned(item); err != nil {
			return nil, err
		}
	}
	return owned, nil
}

// UnpublishTemplate deletes one owned template by id:
// DELETE /v1/agent-templates/{id} must answer {deleted: true}.
func (c *MarketplaceRemoteClient) UnpublishTemplate(ctx context.Context, templateID string) error {
	if !marketplaceRemoteTemplateIDPattern.MatchString(templateID) {
		return errors.New("marketplace remote: invalid template id")
	}
	var out struct {
		Deleted bool `json:"deleted"`
	}
	if _, err := c.doJSON(ctx, http.MethodDelete, "/v1/agent-templates/"+url.PathEscape(templateID), nil, &out); err != nil {
		return err
	}
	if !out.Deleted {
		return marketplaceRemoteInvalidResponse()
	}
	return nil
}

// GetTemplateDetail reads GET /v1/agent-templates/{id} and validates
// the answer like decodeAgentTemplateDetail (template id pattern,
// snapshot bounds, skills/routines shapes, snapshot byte cap).
func (c *MarketplaceRemoteClient) GetTemplateDetail(ctx context.Context, templateID string) (MarketplaceRemoteTemplateDetail, error) {
	if !marketplaceRemoteTemplateIDPattern.MatchString(templateID) {
		return MarketplaceRemoteTemplateDetail{}, errors.New("marketplace remote: invalid template id")
	}
	var detail MarketplaceRemoteTemplateDetail
	if _, err := c.doJSON(ctx, http.MethodGet, "/v1/agent-templates/"+url.PathEscape(templateID), nil, &detail); err != nil {
		return MarketplaceRemoteTemplateDetail{}, err
	}
	if !marketplaceRemoteTemplateIDPattern.MatchString(detail.ID) {
		return MarketplaceRemoteTemplateDetail{}, marketplaceRemoteInvalidResponse()
	}
	if err := marketplaceRemoteValidateProfileFields(detail.Name, detail.Title, detail.Description, detail.AvatarSeed, detail.AvatarHue); err != nil {
		return MarketplaceRemoteTemplateDetail{}, err
	}
	if detail.Skills == nil || len(detail.Skills) > marketplaceRemoteMaxSkills {
		return MarketplaceRemoteTemplateDetail{}, marketplaceRemoteInvalidResponse()
	}
	embedded := 0
	for _, skill := range detail.Skills {
		if err := marketplaceRemoteValidateTemplateSkill(skill); err != nil {
			return MarketplaceRemoteTemplateDetail{}, err
		}
		if skill.Kind == "embedded" {
			embedded++
		}
	}
	if embedded > marketplaceRemoteMaxEmbedded {
		return MarketplaceRemoteTemplateDetail{}, marketplaceRemoteInvalidResponse()
	}
	if err := marketplaceRemoteValidateRoutines(detail.Routines); err != nil {
		return MarketplaceRemoteTemplateDetail{}, err
	}
	if detail.CreatorName == "" || detail.UpdatedAt == "" {
		return MarketplaceRemoteTemplateDetail{}, marketplaceRemoteInvalidResponse()
	}
	// Snapshot byte cap (AGENT_TEMPLATE_LIMITS.snapshotBytes): measure
	// the snapshot projection of the validated detail.
	projection := struct {
		Name        string                           `json:"name"`
		Title       string                           `json:"title"`
		Description string                           `json:"description"`
		AvatarSeed  string                           `json:"avatarSeed"`
		AvatarHue   *int64                           `json:"avatarHue"`
		Skills      []MarketplaceRemoteTemplateSkill `json:"skills"`
		Routines    []MarketplaceRemoteRoutine       `json:"routines"`
	}{
		Name: detail.Name, Title: detail.Title, Description: detail.Description,
		AvatarSeed: detail.AvatarSeed, AvatarHue: detail.AvatarHue,
		Skills: detail.Skills, Routines: detail.Routines,
	}
	encoded, err := json.Marshal(projection)
	if err != nil || len(encoded) > marketplaceRemoteSnapshotMaxBytes {
		return MarketplaceRemoteTemplateDetail{}, marketplaceRemoteInvalidResponse()
	}
	return detail, nil
}

// GetMarketplaceListing reads
// GET /v1/marketplace/agents/{listingId}/listing and validates the
// answer like decodeMarketplaceAgentDetail (summary strings within
// the profile bounds, versionId present, skills/routines shapes).
// Fields the install path never reads (creatorName presence, counts)
// are not re-validated beyond decoding.
func (c *MarketplaceRemoteClient) GetMarketplaceListing(ctx context.Context, listingID string) (MarketplaceRemoteListingDetail, error) {
	if strings.TrimSpace(listingID) == "" || utf16Len(listingID) > agentWireIdentifierMaxUTF16 {
		return MarketplaceRemoteListingDetail{}, errors.New("marketplace remote: invalid listing id")
	}
	var detail MarketplaceRemoteListingDetail
	path := "/v1/marketplace/agents/" + url.PathEscape(listingID) + "/listing"
	if _, err := c.doJSON(ctx, http.MethodGet, path, nil, &detail); err != nil {
		return MarketplaceRemoteListingDetail{}, err
	}
	if strings.TrimSpace(detail.ID) == "" || utf16Len(detail.ID) > agentWireIdentifierMaxUTF16 ||
		detail.VersionID == "" || detail.Version < 0 ||
		detail.UpdatedAt == "" {
		return MarketplaceRemoteListingDetail{}, marketplaceRemoteInvalidResponse()
	}
	if err := marketplaceRemoteValidateProfileFields(detail.Name, detail.Title, detail.Description, detail.AvatarSeed, detail.AvatarHue); err != nil {
		return MarketplaceRemoteListingDetail{}, marketplaceRemoteInvalidResponse()
	}
	if detail.Skills == nil || len(detail.Skills) > marketplaceRemoteMaxSkills {
		return MarketplaceRemoteListingDetail{}, marketplaceRemoteInvalidResponse()
	}
	for _, skill := range detail.Skills {
		if err := marketplaceRemoteValidateMarketplaceSkill(skill); err != nil {
			return MarketplaceRemoteListingDetail{}, err
		}
	}
	if err := marketplaceRemoteValidateRoutines(detail.Routines); err != nil {
		return MarketplaceRemoteListingDetail{}, err
	}
	return detail, nil
}

// RecordInstall posts the install receipt
// (POST /v1/marketplace/agents/{id}/install {receiptId} →
// {installed: true}). The Bun install path swallows this call's
// failure (Effect.catchTag → void); whether to swallow is the
// caller's decision — this method always reports it honestly.
func (c *MarketplaceRemoteClient) RecordInstall(ctx context.Context, listingID, receiptID string) error {
	if strings.TrimSpace(listingID) == "" || utf16Len(listingID) > agentWireIdentifierMaxUTF16 ||
		strings.TrimSpace(receiptID) == "" || utf16Len(receiptID) > 128 {
		return errors.New("marketplace remote: invalid install receipt")
	}
	var out struct {
		Installed bool `json:"installed"`
	}
	payload := map[string]any{"receiptId": receiptID}
	path := "/v1/marketplace/agents/" + url.PathEscape(listingID) + "/install"
	if _, err := c.doJSON(ctx, http.MethodPost, path, payload, &out); err != nil {
		return err
	}
	if !out.Installed {
		return marketplaceRemoteInvalidResponse()
	}
	return nil
}

// DownloadAuthorized fetches an authorized binary (the detail
// avatar): a relative path resolves against the CentralAuth base
// (resolveApiUrl parity); an absolute http(s) URL is used as-is
// (Go's client strips Authorization on cross-host redirects).
// The avatar bytes come from the trusted account service answer;
// schemes other than http/https are refused.
func (c *MarketplaceRemoteClient) DownloadAuthorized(ctx context.Context, pathOrURL string) ([]byte, error) {
	target, err := c.resolveDownloadURL(pathOrURL)
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	bearer, err := c.bearer(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, marketplaceRemoteDownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("marketplace remote: request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("marketplace remote: request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, marketplaceRemoteMaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("marketplace remote: read response: %w", err)
	}
	if len(raw) > marketplaceRemoteMaxResponseBytes {
		return nil, errors.New("marketplace remote: response too large")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := marketplaceRemoteTruncateForError(raw)
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, fmt.Errorf("%w: HTTP %d %s", ErrMarketplaceRemoteUnauthorized, resp.StatusCode, detail)
		case http.StatusNotFound:
			return nil, fmt.Errorf("%w: HTTP %d %s", ErrMarketplaceRemoteNotFound, resp.StatusCode, detail)
		default:
			return nil, fmt.Errorf("marketplace remote: HTTP %d %s", resp.StatusCode, detail)
		}
	}
	return raw, nil
}

func (c *MarketplaceRemoteClient) resolveDownloadURL(pathOrURL string) (string, error) {
	trimmed := strings.TrimSpace(pathOrURL)
	if trimmed == "" {
		return "", errors.New("marketplace remote: invalid download path")
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		parsed, err := url.Parse(trimmed)
		if err != nil || parsed.Host == "" || parsed.User != nil {
			return "", errors.New("marketplace remote: invalid download URL")
		}
		return trimmed, nil
	}
	if c == nil || c.baseURL == "" {
		return "", errors.New("marketplace remote: invalid download path")
	}
	return c.baseURL + "/" + strings.TrimPrefix(trimmed, "/"), nil
}
