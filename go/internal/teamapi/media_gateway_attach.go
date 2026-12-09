// Producer bundle + attach for the HTTP media gateway (lane
// media_gateway): turns a configured, healthy MediaGateway into
// the WorkflowMediaFinalProducer bundle the workflow_media_final
// lane built for exactly this plug, and attaches it through the
// existing media_tail announcement gate. Entry points:
// MediaGateway.Producer and Router.WithMediaGatewayCapabilities.
//
// Honesty contract, per capability (the gate in
// WithMediaTailCapabilities + the masking in
// WorkflowMediaFinalProducer do the enforcement; this file only
// derives the declarations from operator configuration):
//
//   - workflows-media-account-v1: declared iff the operator set
//     SupportAccount (OPENBOT_MEDIA_GATEWAY_SUPPORT=account);
//     the adapter forwards req.Account only then-relevant — it
//     forwards whenever the runner sets it, so the declaration
//     is a promise about the gateway, not about this client.
//   - workflows-media-clips-v1: declared iff SupportClips AND a
//     real MediaTailClipInputSource is passed to Producer (the
//     masking enforces the second half). Input pictures are
//     inlined from the files store; without one, Generate with
//     images fails instead of sending unfetchable ids.
//   - workflows-media-size-v1: declared iff SupportSize; the
//     adapter forwards Specs.Size in the generate request, so
//     the gateway sizes during generation and SizePicture is
//     the identity the workflow_media_final contract prescribes
//     for internally-sizing gateways.
//   - workflows-media-transparent-v1: declared iff
//     SupportTransparent; Specs.Transparent rides every request.
//   - video-generation-v1: declared iff SupportVideo. The
//     adapter records a fact per successful video generation
//     (keyed by the request JobID) and MediaGatewayFacts serves
//     MediaTailVideoFactsSource lookups. Honest limit: the
//     conversation projection looks facts up by MESSAGE id, and
//     no Go lane mints assistant messages for gateway videos
//     yet — RecordVideoGenerationFact is the public seam that
//     lane must call with the message id when it lands. Until
//     then the projection finds no facts and passes messages
//     through unchanged (never corrupts, never invents).
//
// media-approval-choice-v1 (the sixth media_tail capability) is
// deliberately untouched: it needs the attention-registry lane,
// not a media gateway.
package teamapi

import (
	"context"
	"errors"
	"strings"
	"sync"
)

// ErrMediaGatewayNoAttachment is returned by the gateway
// SizePicture when asked to size an empty attachment id.
var ErrMediaGatewayNoAttachment = errors.New("media gateway: empty attachment id")

// mediaGatewayFactsMaxEntries bounds the in-memory facts store;
// the oldest facts evict first (facts are a projection aid, not
// an archive).
const mediaGatewayFactsMaxEntries = 1024

// MediaGatewayFacts is the per-message videoGeneration facts
// store behind MediaTailVideoFactsSource. The gateway records
// workflow video generations here (keyed by JobID); the future
// credit-media/turns lane records assistant-message facts here
// via RecordVideoGenerationFact. In-memory and ephemeral by
// design: a host restart drops facts, and the projection then
// simply finds none (honest passthrough).
type MediaGatewayFacts struct {
	mu    sync.Mutex
	byID  map[string]RoutExtVideoGenerationInfo
	order []string
}

// NewMediaGatewayFacts returns an empty facts store.
func NewMediaGatewayFacts() *MediaGatewayFacts {
	return &MediaGatewayFacts{byID: make(map[string]RoutExtVideoGenerationInfo)}
}

// RecordVideoGenerationFact stores one fact under messageID (or
// a JobID the caller will later resolve to a message). It
// reports whether the fact was recorded: empty ids and facts
// whose AspectRatio is outside {square,portrait,landscape} —
// the projection's validation set — are refused, never stored.
func (f *MediaGatewayFacts) RecordVideoGenerationFact(messageID string, info RoutExtVideoGenerationInfo) bool {
	if f == nil || strings.TrimSpace(messageID) == "" {
		return false
	}
	switch info.AspectRatio {
	case "square", "portrait", "landscape":
	default:
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.byID == nil {
		f.byID = make(map[string]RoutExtVideoGenerationInfo)
	}
	if _, exists := f.byID[messageID]; !exists {
		f.order = append(f.order, messageID)
		for len(f.order) > mediaGatewayFactsMaxEntries {
			oldest := f.order[0]
			f.order = f.order[1:]
			delete(f.byID, oldest)
		}
	}
	f.byID[messageID] = info
	return true
}

// MediaTailVideoGenerationFact implements
// MediaTailVideoFactsSource.
func (f *MediaGatewayFacts) MediaTailVideoGenerationFact(ctx context.Context, messageID string) (RoutExtVideoGenerationInfo, bool, error) {
	if err := ctx.Err(); err != nil {
		return RoutExtVideoGenerationInfo{}, false, err
	}
	if f == nil {
		return RoutExtVideoGenerationInfo{}, false, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	info, found := f.byID[messageID]
	return info, found, nil
}

// recordVideoFact stores the fact for one successful video
// generation. Aspects that do not map to the fact enum record
// nothing (see parseMediaGatewayAspectRatio).
func (g *MediaGateway) recordVideoFact(req WorkflowMediaRequest) {
	if g == nil || g.facts == nil || req.Kind != WorkflowMediaKindVideo {
		return
	}
	aspect := parseMediaGatewayAspectRatio(req.Specs.Aspect)
	if aspect == "" || strings.TrimSpace(req.JobID) == "" {
		return
	}
	info := RoutExtVideoGenerationInfo{AspectRatio: aspect}
	if strings.TrimSpace(req.Prompt) != "" {
		prompt := req.Prompt
		info.Prompt = &prompt
	}
	if req.Specs.Duration > 0 {
		duration := req.Specs.Duration
		info.DurationSeconds = &duration
	}
	if req.Specs.Resolution != nil && strings.TrimSpace(*req.Specs.Resolution) != "" {
		resolution := *req.Specs.Resolution
		info.Resolution = &resolution
	}
	g.facts.RecordVideoGenerationFact(req.JobID, info)
}

// SizePicture implements the bundle's sizePicture half: the
// gateway sizes during Generate (Specs.Size rides the request),
// so sizing an already-generated attachment is the identity —
// the honest func workflow_media_final prescribes for
// internally-sizing gateways. It only claims the feature when
// the operator declared SupportSize (see Producer).
func (g *MediaGateway) SizePicture(ctx context.Context, attachmentID string, size WorkflowMediaSize) (string, error) {
	if g == nil {
		return "", ErrMediaGatewayNotConfigured
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	_ = size // forwarded at generate time; nothing left to crop
	if strings.TrimSpace(attachmentID) == "" {
		return "", ErrMediaGatewayNoAttachment
	}
	return attachmentID, nil
}

// MediaTailFeatures derives the gateway's self-report from the
// operator's declared support. A nil gateway reports nothing.
func (g *MediaGateway) MediaTailFeatures() MediaTailFeatures {
	if g == nil {
		return MediaTailFeatures{}
	}
	return MediaTailFeatures{
		Account:     g.cfg.SupportAccount,
		Clips:       g.cfg.SupportClips,
		Size:        g.cfg.SupportSize,
		Transparent: g.cfg.SupportTransparent,
		Video:       g.cfg.SupportVideo && g.facts != nil,
	}
}

// Producer builds the WorkflowMediaFinalProducer bundle for
// this gateway: Generate is the HTTP call, SizePicture is wired
// only under declared size support, VideoFacts is the facts
// store, and ClipInputs is whatever real source the caller
// passes (nil masks Clips off in the bundle; the coordinator
// passes NewWorkflowMediaFinalStoreClipSource(workflowStore)).
// A nil gateway yields nil — the bundle's honest no-producer.
func (g *MediaGateway) Producer(clipInputs MediaTailClipInputSource) *WorkflowMediaFinalProducer {
	if g == nil {
		return nil
	}
	producer := &WorkflowMediaFinalProducer{
		Generate:   g.GenerateWorkflowMedia,
		Features:   g.MediaTailFeatures(),
		VideoFacts: g.facts,
	}
	if mediaTailPresent(clipInputs) {
		producer.ClipInputs = clipInputs
	}
	if g.cfg.SupportSize {
		producer.SizePicture = g.SizePicture
	}
	return producer
}

// WithMediaGatewayCapabilities is the attach: it probes the
// gateway health once (startup gate), and only on a healthy
// gateway builds the producer bundle and delegates the
// announcement decision to WithWorkflowMediaFinalCapabilities
// (which delegates to the media_tail gate). Without a gateway
// or without health, it ensures the defs and announces nothing,
// exactly like the store-only attach it replaces — call it once
// at startup INSTEAD of the store-only WithMediaTailCapabilities
// call. It returns the announced names (for the daemon log) and
// the producer to wire into the satellite runner
// (Media: producer.Generator(), runner wrapped with
// producer.WrapRunner); the producer is nil whenever nothing
// was announced for gateway reasons, and the bundle methods are
// nil-safe for the runner wiring either way.
//
// Health is a boot-time probe only: if the gateway dies later,
// Generate fails and steps settle failed — honest, but the
// markers stay announced until the next boot. Re-probing
// periodically is future work, not silent behavior here.
func (r *Router) WithMediaGatewayCapabilities(ctx context.Context, store Store, gw *MediaGateway, clipInputs MediaTailClipInputSource) ([]string, *WorkflowMediaFinalProducer) {
	if ctx == nil {
		ctx = context.Background()
	}
	if gw == nil {
		return r.WithWorkflowMediaFinalCapabilities(store, nil), nil
	}
	if err := gw.Health(ctx); err != nil {
		return r.WithWorkflowMediaFinalCapabilities(store, nil), nil
	}
	producer := gw.Producer(clipInputs)
	return r.WithWorkflowMediaFinalCapabilities(store, producer), producer
}
