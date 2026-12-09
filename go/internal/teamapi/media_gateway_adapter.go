// HTTP media gateway adapter (lane media_gateway): a real,
// operator-configured WorkflowMediaGenerator behind the existing
// seams, so the five markers left unannounced by lanes wf_media,
// media_tail and workflow_media_final —
// workflows-media-{account,clips,size,transparent}-v1 and
// video-generation-v1 — can announce when (and only when) a media
// gateway is configured and healthy.
//
// Producer audit (fork Deivisan/openbot @ 5221b9a222 + Go today):
//
//   - Bun: the generation half is the internal CreditMediaGateway
//     interface (src/backend/workflows/credit-media.ts):
//     catalog/balance/submit/job/output over async jobs with
//     polling, fed by MCP service sign-ins (sunra/higgsfield).
//     The headless host does not wire it (main.ts passes no
//     workflows option), exactly like the credit/sunra/
//     higgsfield routes stayed gated off there. There is NO
//     public HTTP gateway endpoint in the fork to mirror.
//   - Go today: the seam is complete (WorkflowMediaFinalProducer
//     with wiring-masked features, the media_tail announcement
//     gate, pure clip ports and the video facts glue) but no
//     Generate implementation exists. This file is that
//     implementation: an HTTP client for an operator-provided
//     gateway service.
//
// The host-side gateway contract (defined here, deliberately —
// no gateway is bundled, claimed or presumed to exist):
//
//   - GET  {base}/health           -> 200; body empty, plain text,
//     or JSON {"status":"ok"} (any other status value fails).
//   - POST {base}/v1/generate      -> JSON request (job_id, kind,
//     model, provider, catalog_id, account, prompt, voice,
//     specs{aspect,duration,resolution,transparent,size,options},
//     images[{role,attachment_id,mime,data_base64}]) and a JSON
//     response carrying EITHER {"content_base64","mime","name"}
//     (the adapter persists the bytes into the host files store
//     and returns the host attachment id) OR {"attachment_id"}
//     (the gateway already stored the result where the host can
//     resolve it). Any other shape is an error.
//
// Divergence vs Bun, honestly: Bun submits async credit-media
// jobs and polls (10-minute budget, resubmit rules); this adapter
// is a single synchronous POST bounded by one timeout. A gateway
// that needs longer must answer within OPENBOT_MEDIA_GATEWAY_TIMEOUT
// or generation settles failed. The request mirrors
// CreditMediaJobRequest's fields (jobId/kind/model/prompt/specs/
// images) plus inline input bytes (CreditMediaUpload).
//
// Configuration (env, via MediaGatewayFromEnv):
//
//   - OPENBOT_MEDIA_GATEWAY_URL            base URL (required to
//     enable anything; unset = no gateway, nothing announces)
//   - OPENBOT_MEDIA_GATEWAY_TOKEN          optional bearer token
//     (never logged, never echoed in errors)
//   - OPENBOT_MEDIA_GATEWAY_MODEL_IMAGE    fallback image model
//     when the request names none
//   - OPENBOT_MEDIA_GATEWAY_MODEL_VIDEO    fallback video model
//   - OPENBOT_MEDIA_GATEWAY_TIMEOUT        Go duration, default
//     120s (invalid value is a constructor error)
//   - OPENBOT_MEDIA_GATEWAY_SUPPORT        comma list declaring
//     what the gateway honors: account, clips, size,
//     transparent, video (unknown token = constructor error).
//     Unset = the gateway is wired for plain generation but
//     claims no feature, so no marker announces on faith.
//
// Announcement rule (repo invariant): the attach in
// media_gateway_attach.go feeds the workflow_media_final bundle
// into the media_tail gate, so a marker announces only with a
// configured + healthy gateway, the matching declared support,
// and the executing half wired (clip source, facts store).
package teamapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// Sentinel errors for the gateway adapter. Callers (the satellite
// runner) map any Generate error to a failed step; the sentinels
// exist so tests and the attach gate can tell "not configured"
// from "configured but broken" without string matching.
var (
	// ErrMediaGatewayNotConfigured: no usable gateway config
	// (missing/invalid base URL). Nothing must announce on it.
	ErrMediaGatewayNotConfigured = errors.New("media gateway is not configured")
	// ErrMediaGatewayUnavailable: the gateway could not be
	// reached, answered a non-2xx/health failure, or timed out.
	ErrMediaGatewayUnavailable = errors.New("media gateway is unavailable")
	// ErrMediaGatewayInvalidResponse: the gateway answered 2xx
	// with a body that violates the contract above.
	ErrMediaGatewayInvalidResponse = errors.New("media gateway returned an invalid response")
)

// Bounds for the gateway wire. Generated media can be large
// (video), but a gateway answer is buffered in memory here, so
// the caps keep one step from exhausting the host: 32 MiB of
// JSON on the wire (~24 MiB decoded), 16 MiB per input picture.
const (
	mediaGatewayMaxResponseBytes = 32 << 20
	mediaGatewayMaxResultBytes   = 24 << 20
	mediaGatewayMaxInputBytes    = 16 << 20
	mediaGatewayMaxHealthBytes   = 64 << 10
	mediaGatewayMaxImages        = 8
	mediaGatewayMaxAttachmentID  = 128

	mediaGatewayDefaultTimeout       = 120 * time.Second
	mediaGatewayDefaultHealthTimeout = 5 * time.Second
)

// Env names read by MediaGatewayFromEnv.
const (
	MediaGatewayEnvURL          = "OPENBOT_MEDIA_GATEWAY_URL"
	MediaGatewayEnvToken        = "OPENBOT_MEDIA_GATEWAY_TOKEN"
	MediaGatewayEnvModelImage   = "OPENBOT_MEDIA_GATEWAY_MODEL_IMAGE"
	MediaGatewayEnvModelVideo   = "OPENBOT_MEDIA_GATEWAY_MODEL_VIDEO"
	MediaGatewayEnvTimeout      = "OPENBOT_MEDIA_GATEWAY_TIMEOUT"
	MediaGatewayEnvSupport      = "OPENBOT_MEDIA_GATEWAY_SUPPORT"
	MediaGatewayEnvHealthPath   = "OPENBOT_MEDIA_GATEWAY_HEALTH_PATH"
	MediaGatewayEnvGeneratePath = "OPENBOT_MEDIA_GATEWAY_GENERATE_PATH"
)

// MediaGatewayFileStore is the files-store surface the adapter
// needs: read input attachments (to inline them to the gateway)
// and persist generated bytes. *files.Store satisfies it.
type MediaGatewayFileStore interface {
	Attachment(id string) (files.Staged, bool)
	SaveAttachment(staged files.Staged, name, mime string) (map[string]any, *files.Fault)
}

// MediaGatewayConfig is the operator configuration of one
// gateway. BaseURL is required; every Support* flag is an
// OPERATOR declaration that the gateway honors that request
// field — the announcement gate trusts it exactly as it trusts
// MediaTailFeatures self-reports elsewhere, so never set a flag
// the gateway does not implement.
type MediaGatewayConfig struct {
	BaseURL      string
	Token        string
	HealthPath   string // default "/health"
	GeneratePath string // default "/v1/generate"
	ModelImage   string
	ModelVideo   string
	// Timeout bounds one Generate call (default 120s).
	Timeout time.Duration
	// HealthTimeout bounds one Health probe (default 5s).
	HealthTimeout time.Duration
	// HTTPClient is injectable for tests; nil uses a plain
	// client (timeouts ride the request contexts above).
	HTTPClient *http.Client
	// Files persists results and inlines inputs. Required to
	// persist content_base64 results and to send any input
	// images; nil keeps plain text-to-media generation against
	// attachment_id-answering gateways only.
	Files MediaGatewayFileStore
	// Declared gateway support (see the file header).
	SupportAccount     bool
	SupportClips       bool
	SupportSize        bool
	SupportTransparent bool
	SupportVideo       bool
	// Facts is the videoGeneration facts store. Nil creates a
	// fresh in-memory MediaGatewayFacts (see the attach file).
	Facts *MediaGatewayFacts
}

// MediaGateway is the HTTP adapter. The zero value is NOT usable;
// build it with NewMediaGateway or MediaGatewayFromEnv. A nil
// *MediaGateway behaves as "not configured" everywhere.
type MediaGateway struct {
	cfg        MediaGatewayConfig
	httpClient *http.Client
	facts      *MediaGatewayFacts
}

// NewMediaGateway validates cfg and builds the adapter. An empty
// BaseURL yields ErrMediaGatewayNotConfigured so callers can tell
// "operator did not configure a gateway" (honest silence) from a
// malformed configuration (a real error worth logging).
func NewMediaGateway(cfg MediaGatewayConfig) (*MediaGateway, error) {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		return nil, ErrMediaGatewayNotConfigured
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("%w: invalid base URL", ErrMediaGatewayNotConfigured)
	}
	if parsed.User != nil {
		// Credentials in URLs leak into logs; the token has its
		// own env. Refuse rather than sanitize silently.
		return nil, fmt.Errorf("%w: base URL must not carry credentials", ErrMediaGatewayNotConfigured)
	}
	if cfg.Timeout < 0 || cfg.HealthTimeout < 0 {
		return nil, fmt.Errorf("%w: negative timeout", ErrMediaGatewayNotConfigured)
	}
	cfg.BaseURL = strings.TrimRight(base, "/")
	if strings.TrimSpace(cfg.HealthPath) == "" {
		cfg.HealthPath = "/health"
	}
	if strings.TrimSpace(cfg.GeneratePath) == "" {
		cfg.GeneratePath = "/v1/generate"
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = mediaGatewayDefaultTimeout
	}
	if cfg.HealthTimeout == 0 {
		cfg.HealthTimeout = mediaGatewayDefaultHealthTimeout
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	facts := cfg.Facts
	if facts == nil {
		facts = NewMediaGatewayFacts()
	}
	return &MediaGateway{cfg: cfg, httpClient: client, facts: facts}, nil
}

// MediaGatewayFromEnv builds the adapter from environment values
// read through getenv (nil getenv means os.Getenv), persisting
// results into fileStore (nil keeps the content-less plain mode:
// attachment_id answers and text-to-media only). An unset URL
// returns (nil, nil): silently not configured, by design. A set
// but malformed configuration (bad URL/timeout/support token) is
// an error the daemon should log before booting unannounced.
func MediaGatewayFromEnv(getenv func(string) string, fileStore MediaGatewayFileStore) (*MediaGateway, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := MediaGatewayConfig{
		BaseURL:      getenv(MediaGatewayEnvURL),
		Token:        strings.TrimSpace(getenv(MediaGatewayEnvToken)),
		HealthPath:   strings.TrimSpace(getenv(MediaGatewayEnvHealthPath)),
		GeneratePath: strings.TrimSpace(getenv(MediaGatewayEnvGeneratePath)),
		ModelImage:   strings.TrimSpace(getenv(MediaGatewayEnvModelImage)),
		ModelVideo:   strings.TrimSpace(getenv(MediaGatewayEnvModelVideo)),
		Files:        fileStore,
	}
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, nil
	}
	if raw := strings.TrimSpace(getenv(MediaGatewayEnvTimeout)); raw != "" {
		timeout, err := time.ParseDuration(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid %s", ErrMediaGatewayNotConfigured, MediaGatewayEnvTimeout)
		}
		cfg.Timeout = timeout
	}
	support := strings.TrimSpace(getenv(MediaGatewayEnvSupport))
	if support != "" {
		for _, token := range strings.Split(support, ",") {
			switch strings.ToLower(strings.TrimSpace(token)) {
			case "":
				// Tolerate a trailing comma.
			case "account":
				cfg.SupportAccount = true
			case "clips":
				cfg.SupportClips = true
			case "size":
				cfg.SupportSize = true
			case "transparent":
				cfg.SupportTransparent = true
			case "video":
				cfg.SupportVideo = true
			default:
				return nil, fmt.Errorf("%w: unknown %s token %q", ErrMediaGatewayNotConfigured, MediaGatewayEnvSupport, token)
			}
		}
	}
	return NewMediaGateway(cfg)
}

// Facts returns the adapter's videoGeneration facts store (the
// same instance Producer wires as VideoFacts).
func (g *MediaGateway) Facts() *MediaGatewayFacts {
	if g == nil {
		return nil
	}
	return g.facts
}

// Health probes the gateway once. It is the startup gate the
// attach uses; it proves reachability and the health contract,
// not generation semantics (a healthy gateway can still fail a
// Generate, which then settles the step failed, honestly).
func (g *MediaGateway) Health(ctx context.Context) error {
	if g == nil {
		return ErrMediaGatewayNotConfigured
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, g.cfg.HealthTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, g.cfg.BaseURL+g.cfg.HealthPath, nil)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMediaGatewayUnavailable, err)
	}
	g.authorize(req)
	resp, err := g.httpClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w: %v", ErrMediaGatewayUnavailable, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, mediaGatewayMaxHealthBytes))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMediaGatewayUnavailable, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%w: health answered status %d", ErrMediaGatewayUnavailable, resp.StatusCode)
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return nil
	}
	var status struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &status); err == nil && status.Status != "" {
		if status.Status != "ok" {
			return fmt.Errorf("%w: health status %q", ErrMediaGatewayUnavailable, status.Status)
		}
	}
	// Plain-text 2xx bodies ("OK", "healthy") pass; a JSON body
	// without a status field is not this contract's problem.
	return nil
}

// mediaGatewayRequest is the POST /v1/generate body (see the
// file header for the contract).
type mediaGatewayRequest struct {
	JobID         string                `json:"job_id"`
	EarlierJobIDs []string              `json:"earlier_job_ids,omitempty"`
	Kind          string                `json:"kind"`
	Model         string                `json:"model"`
	Provider      string                `json:"provider,omitempty"`
	CatalogID     string                `json:"catalog_id,omitempty"`
	Account       *string               `json:"account,omitempty"`
	Prompt        string                `json:"prompt"`
	Voice         *string               `json:"voice,omitempty"`
	Specs         mediaGatewaySpecs     `json:"specs"`
	Images        []mediaGatewayImageIn `json:"images,omitempty"`
}

type mediaGatewaySpecs struct {
	Aspect      string               `json:"aspect"`
	Duration    float64              `json:"duration"`
	Resolution  *string              `json:"resolution,omitempty"`
	Transparent bool                 `json:"transparent"`
	Size        *mediaGatewaySize    `json:"size,omitempty"`
	Options     []mediaGatewayOption `json:"options,omitempty"`
}

type mediaGatewaySize struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type mediaGatewayOption struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type mediaGatewayImageIn struct {
	Role         string `json:"role"`
	AttachmentID string `json:"attachment_id"`
	Mime         string `json:"mime"`
	DataBase64   string `json:"data_base64"`
}

// mediaGatewayResponse is the POST /v1/generate answer: exactly
// one of AttachmentID / ContentBase64 must be present.
type mediaGatewayResponse struct {
	AttachmentID  string `json:"attachment_id"`
	ContentBase64 string `json:"content_base64"`
	Mime          string `json:"mime"`
	Name          string `json:"name"`
}

// GenerateWorkflowMedia implements WorkflowMediaGenerator: one
// synchronous generation against the configured gateway. It
// honors ctx cancellation and its own configured timeout, and
// records a videoGeneration fact on successful video kinds (see
// media_gateway_attach.go). It never logs the token or payloads.
func (g *MediaGateway) GenerateWorkflowMedia(ctx context.Context, req WorkflowMediaRequest) (string, error) {
	if g == nil {
		return "", ErrMediaGatewayNotConfigured
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if req.Kind != WorkflowMediaKindImage && req.Kind != WorkflowMediaKindVideo {
		return "", fmt.Errorf("%w: unsupported media kind %q", ErrMediaGatewayInvalidResponse, req.Kind)
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		if req.Kind == WorkflowMediaKindVideo {
			model = strings.TrimSpace(g.cfg.ModelVideo)
		} else {
			model = strings.TrimSpace(g.cfg.ModelImage)
		}
	}
	if model == "" {
		return "", fmt.Errorf("%w: no model for kind %q (set %s/%s or the env fallbacks)",
			ErrMediaGatewayNotConfigured, req.Kind, MediaGatewayEnvModelImage, MediaGatewayEnvModelVideo)
	}
	if len(req.Images) > mediaGatewayMaxImages {
		return "", fmt.Errorf("%w: too many input images (%d > %d)",
			ErrMediaGatewayInvalidResponse, len(req.Images), mediaGatewayMaxImages)
	}
	if strings.TrimSpace(req.Prompt) == "" && len(req.Images) == 0 {
		return "", errors.New("media gateway: empty prompt and no input images")
	}
	images, err := g.inlineImages(req.Images)
	if err != nil {
		return "", err
	}
	body := mediaGatewayRequest{
		JobID:         req.JobID,
		EarlierJobIDs: req.EarlierJobIDs,
		Kind:          req.Kind,
		Model:         model,
		Provider:      req.Provider,
		CatalogID:     req.CatalogID,
		Prompt:        req.Prompt,
		Voice:         req.Voice,
		Specs: mediaGatewaySpecs{
			Aspect:      req.Specs.Aspect,
			Duration:    req.Specs.Duration,
			Resolution:  req.Specs.Resolution,
			Transparent: req.Specs.Transparent,
		},
		Images: images,
	}
	if req.Account != nil && strings.TrimSpace(*req.Account) != "" {
		account := *req.Account
		body.Account = &account
	}
	if req.Specs.Size != nil {
		body.Specs.Size = &mediaGatewaySize{Width: req.Specs.Size.Width, Height: req.Specs.Size.Height}
	}
	for _, option := range req.Specs.Options {
		body.Specs.Options = append(body.Specs.Options, mediaGatewayOption{Name: option.Name, Value: option.Value})
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("%w: encode request: %v", ErrMediaGatewayInvalidResponse, err)
	}
	callCtx, cancel := context.WithTimeout(ctx, g.cfg.Timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, g.cfg.BaseURL+g.cfg.GeneratePath, strings.NewReader(string(payload)))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrMediaGatewayUnavailable, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	g.authorize(httpReq)
	resp, err := g.httpClient.Do(httpReq)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", fmt.Errorf("%w: %v", ErrMediaGatewayUnavailable, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, mediaGatewayMaxResponseBytes+1))
	if err != nil {
		return "", fmt.Errorf("%w: read response: %v", ErrMediaGatewayUnavailable, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Status only: gateway error bodies are not echoed (they
		// may carry tokens, prompts or provider internals).
		return "", fmt.Errorf("%w: generate answered status %d", ErrMediaGatewayUnavailable, resp.StatusCode)
	}
	if len(raw) > mediaGatewayMaxResponseBytes {
		return "", fmt.Errorf("%w: response exceeds %d bytes", ErrMediaGatewayInvalidResponse, mediaGatewayMaxResponseBytes)
	}
	var answer mediaGatewayResponse
	if err := json.Unmarshal(raw, &answer); err != nil {
		return "", fmt.Errorf("%w: decode response: %v", ErrMediaGatewayInvalidResponse, err)
	}
	attachmentID, err := g.resultAttachmentID(req.Kind, answer)
	if err != nil {
		return "", err
	}
	g.recordVideoFact(req)
	return attachmentID, nil
}

// authorize attaches the configured bearer token, if any. The
// token is never written anywhere else.
func (g *MediaGateway) authorize(req *http.Request) {
	if g.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.cfg.Token)
	}
}

// inlineImages reads each input attachment from the files store
// and base64-inlines it for gateways that cannot resolve host
// attachment ids. Without a files store (or for an unknown id)
// generation with inputs fails honestly instead of sending ids
// the gateway cannot fetch.
func (g *MediaGateway) inlineImages(inputs []WorkflowMediaImage) ([]mediaGatewayImageIn, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	if g.cfg.Files == nil || !mediaTailPresent(g.cfg.Files) {
		return nil, fmt.Errorf("%w: input images require a files store", ErrMediaGatewayNotConfigured)
	}
	out := make([]mediaGatewayImageIn, 0, len(inputs))
	for _, input := range inputs {
		if strings.TrimSpace(input.Role) == "" || strings.TrimSpace(input.AttachmentID) == "" {
			return nil, fmt.Errorf("%w: input image needs role and attachment_id", ErrMediaGatewayInvalidResponse)
		}
		staged, ok := g.cfg.Files.Attachment(input.AttachmentID)
		if !ok {
			return nil, fmt.Errorf("%w: unknown input attachment", ErrMediaGatewayInvalidResponse)
		}
		data, err := readMediaGatewayFile(staged.Path, mediaGatewayMaxInputBytes)
		if err != nil {
			return nil, err
		}
		out = append(out, mediaGatewayImageIn{
			Role:         input.Role,
			AttachmentID: input.AttachmentID,
			Mime:         staged.Mime,
			DataBase64:   base64.StdEncoding.EncodeToString(data),
		})
	}
	return out, nil
}

// resultAttachmentID turns a gateway answer into the host
// attachment id the runner records: persist inline bytes when
// present, otherwise take the gateway's id after validation.
func (g *MediaGateway) resultAttachmentID(kind string, answer mediaGatewayResponse) (string, error) {
	hasContent := strings.TrimSpace(answer.ContentBase64) != ""
	hasID := strings.TrimSpace(answer.AttachmentID) != ""
	if hasContent == hasID {
		return "", fmt.Errorf("%w: answer must carry exactly one of content_base64/attachment_id", ErrMediaGatewayInvalidResponse)
	}
	if hasID {
		id := strings.TrimSpace(answer.AttachmentID)
		if len(id) > mediaGatewayMaxAttachmentID || strings.ContainsAny(id, "/\\ \t\r\n") {
			return "", fmt.Errorf("%w: malformed attachment_id", ErrMediaGatewayInvalidResponse)
		}
		return id, nil
	}
	if g.cfg.Files == nil || !mediaTailPresent(g.cfg.Files) {
		return "", fmt.Errorf("%w: content_base64 result requires a files store", ErrMediaGatewayNotConfigured)
	}
	data, err := base64.StdEncoding.DecodeString(answer.ContentBase64)
	if err != nil {
		return "", fmt.Errorf("%w: content_base64 does not decode: %v", ErrMediaGatewayInvalidResponse, err)
	}
	if len(data) == 0 {
		return "", fmt.Errorf("%w: empty generated content", ErrMediaGatewayInvalidResponse)
	}
	if len(data) > mediaGatewayMaxResultBytes {
		return "", fmt.Errorf("%w: generated content exceeds %d bytes", ErrMediaGatewayInvalidResponse, mediaGatewayMaxResultBytes)
	}
	name := strings.TrimSpace(answer.Name)
	mime := strings.TrimSpace(answer.Mime)
	if kind == WorkflowMediaKindVideo {
		if mime == "" {
			mime = "video/mp4"
		}
		if name == "" {
			name = "workflow-media.mp4"
		}
	} else {
		if mime == "" {
			mime = "image/png"
		}
		if name == "" {
			name = "workflow-media.png"
		}
	}
	return g.persistResult(data, name, mime)
}

// persistResult writes generated bytes to a temp file and moves
// them into the host attachment store, returning the new id.
func (g *MediaGateway) persistResult(data []byte, name, mime string) (string, error) {
	tmp, err := os.CreateTemp("", "openbot-media-gateway-*")
	if err != nil {
		return "", fmt.Errorf("%w: stage result: %v", ErrMediaGatewayUnavailable, err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", fmt.Errorf("%w: stage result: %v", ErrMediaGatewayUnavailable, err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("%w: stage result: %v", ErrMediaGatewayUnavailable, err)
	}
	summary, fault := g.cfg.Files.SaveAttachment(files.Staged{
		Path: tmpPath,
		Name: name,
		Mime: mime,
		Size: uint64(len(data)),
	}, name, mime)
	if fault != nil {
		return "", fmt.Errorf("%w: store result: %s", ErrMediaGatewayUnavailable, fault.Code)
	}
	id, _ := summary["id"].(string)
	if strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("%w: store result without id", ErrMediaGatewayUnavailable)
	}
	return id, nil
}

// readMediaGatewayFile reads one staged input attachment under a
// hard size bound (the file may have been replaced between the
// store lookup and the read).
func readMediaGatewayFile(path string, maxBytes int64) ([]byte, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("%w: input attachment has no path", ErrMediaGatewayInvalidResponse)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%w: read input attachment: %v", ErrMediaGatewayUnavailable, err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read input attachment: %v", ErrMediaGatewayUnavailable, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: input attachment exceeds %d bytes", ErrMediaGatewayInvalidResponse, maxBytes)
	}
	return data, nil
}

// parseMediaGatewayAspectRatio maps a specs aspect ("16:9") to
// the videoGeneration fact enum (square|portrait|landscape). An
// unparseable aspect records nothing rather than inventing one.
func parseMediaGatewayAspectRatio(aspect string) string {
	parts := strings.Split(strings.TrimSpace(aspect), ":")
	if len(parts) != 2 {
		return ""
	}
	width, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	height, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || width <= 0 || height <= 0 {
		return ""
	}
	switch {
	case width > height:
		return "landscape"
	case width < height:
		return "portrait"
	default:
		return "square"
	}
}
