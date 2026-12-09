// Final workflow-media producers (lane workflow_media_final):
// the injectable producer bundle that closes the five markers the
// parity inventory (§4/§6) and lanes wf_media + media_tail left
// unannounced — workflows-media-account-v1,
// workflows-media-clips-v1, workflows-media-size-v1,
// workflows-media-transparent-v1 and video-generation-v1.
//
// What this file adds on top of media_tail_caps.go (which owns the
// announcement gate, the pure clip ports and the facts glue):
//
//   - WorkflowMediaFinalProducer: ONE bundle a future gateway/
//     model implementation plugs into — a Generate func (the real
//     sunra/higgsfield/openbot-credit call), declared features, a
//     MediaTailClipInputSource, an optional SizePicture func (Bun
//     sizePicture) and a MediaTailVideoFactsSource. Its Generator()
//     decorates the func into a MediaTailFeatureGenerator whose
//     self-report is MASKED by what is actually wired, so a
//     declared-but-unwired feature never announces.
//   - WrapRunner: the clips runner half without touching
//     wf_satellites.go. Media steps resolve their graph inputs
//     (MediaTailClipInputs -> MediaTailMediaImages, the media_tail
//     pure ports) and ride the step context into the decorated
//     generator, which stamps them onto WorkflowMediaRequest.
//     Images. The satellite runner's own runImage (semaphores,
//     specs, prompt, error mapping) stays single-sourced.
//   - WorkflowMediaFinalStoreClipSource: a CONCRETE
//     MediaTailClipInputSource over the real workflow store
//     (Detail graph + LatestDoneSteps = Bun's no-run branch:
//     store.detail graph + runs.latestDone). This half is real
//     today; only the generator is missing.
//   - WithWorkflowMediaFinalCapabilities: the final attach. It
//     delegates the decision to WithMediaTailCapabilities so the
//     gate stays single-sourced.
//
// Producer audit (fork Deivisan/openbot @ 5221b9a222 + Go today):
//
//   - Bun: workflows.ts startMedia resolves
//     graph = run?.graph ?? store.detail(wf).graph and
//     inputs = mediaInputs(graph, node.id, run ? latestSteps(run)
//     : latestDone(wf)); images = mediaImages(fields, kind,
//     inputs); generates via the optional generateMedia dep with
//     account = mediaAccount(fields); then sized() crops via the
//     optional sizePicture dep, falling back to the uncropped
//     attachment on failure. All five markers are contract-only
//     strings (no routes); video-generation-v1 is the pure
//     side-projection over per-message videoGeneration facts
//     minted by the credit-media generation (image-gen-runtime).
//   - Go today: NO implementation of WorkflowMediaGenerator
//     exists outside test fakes, and there is no credit-media/
//     sunra/higgsfield gateway client, no sign-in store and no
//     sizePicture/cropper. The daemon wires no Media generator
//     (daemon.go WorkflowSatelliteDeps) and nobody writes
//     videoGeneration facts (turns carry no such field;
//     turns_ext.go documents the Bun producer as absent here).
//     Therefore with the daemon as-is this lane announces
//     NOTHING: WorkflowMediaFinalProducer{}.Generator() is nil
//     and every masked feature is false. Announcing any of the
//     five today would advertise generation that settles failed.
//
// Announcement rule (repo invariant: route/producer + hermetic
// test): the attach announces a capability only through the
// media_tail gate fed by a present, feature-reporting generator
// (account/size/transparent), plus ClipInputs (clips) and
// VideoFacts (video-generation) — see WithMediaTailCapabilities.
//
// Divergences, honestly:
//
//   - Clips empty-check: Bun startMedia counts graph pictures in
//     its empty check (prompt+input+images all empty fails). The
//     satellite runner's runImage counts prompt/input only, so an
//     images-only step still settles failed-empty through
//     WrapRunner. Fixing that one term is the optional
//     coordinator hook in docs/lanes/workflow_media_final.md;
//     without it clips inputs reach the generator whenever the
//     step is otherwise non-empty.
//   - Clips graph source: the concrete store source is Bun's
//     no-run branch (detail graph + latestDone). In-run steps
//     read the workflow latest-done outputs rather than the run
//     snapshot graph/latestSteps — edgeFile only consumes done
//     outputs, so this can only differ after a mid-run graph
//     edit. A run-scoped source can implement the same seam.
//   - Size fallback on cancellation: Bun sized() catches every
//     sizePicture failure and keeps the uncropped picture. The
//     decorator keeps that for ordinary failures but propagates
//     context cancellation instead of masking it (the runner
//     contract reports interrupted, never completed, on ctx end).
//   - Transparent/account/video features ride the Generate func's
//     own honors (Specs.Transparent, req.Account, kind=video):
//     the bundle masks by wiring presence, it cannot introspect
//     the func. Declaring a feature the func ignores announces a
//     lie — the same implementor contract as MediaTailFeatures.
package teamapi

import (
	"context"
	"errors"
)

// Capability aliases: the canonical strings live in
// wf_media_caps.go / rout_ext.go / media_tail_caps.go; these name
// this lane's surface without duplicating them.
const (
	// WorkflowMediaFinalAccountCapability is workflows-media-account-v1.
	WorkflowMediaFinalAccountCapability = MediaTailAccountCapability
	// WorkflowMediaFinalClipsCapability is workflows-media-clips-v1.
	WorkflowMediaFinalClipsCapability = MediaTailClipsCapability
	// WorkflowMediaFinalSizeCapability is workflows-media-size-v1.
	WorkflowMediaFinalSizeCapability = MediaTailSizeCapability
	// WorkflowMediaFinalTransparentCapability is workflows-media-transparent-v1.
	WorkflowMediaFinalTransparentCapability = MediaTailTransparentCapability
	// WorkflowMediaFinalVideoGenerationCapability is video-generation-v1.
	WorkflowMediaFinalVideoGenerationCapability = MediaTailVideoGenerationCapability
)

// ErrWorkflowMediaFinalUnavailable is returned by the decorated
// generator when no Generate func is wired (mirrors the text
// seam's errWorkflowTextUnavailable).
var ErrWorkflowMediaFinalUnavailable = errors.New("workflow media generation is not available on this host")

// errWorkflowMediaFinalNoStore is returned by the concrete store
// clip source built over a nil store.
var errWorkflowMediaFinalNoStore = errors.New("workflow media clip source has no store")

// workflowMediaFinalClipStore is the store surface the concrete
// clip source reads (Bun store.detail + runs.latestDone).
// *WorkflowStore satisfies it.
type workflowMediaFinalClipStore interface {
	Detail(ctx context.Context, workflowID string) (*WorkflowDetail, bool, error)
	LatestDoneSteps(ctx context.Context, workflowID string) (map[string]StoredWorkflowStep, error)
}

// WorkflowMediaFinalStoreClipSource is the concrete
// MediaTailClipInputSource over a workflow store: the detail
// graph of the workflow plus its newest done step per node,
// resolved through the media_tail pure port
// (MediaTailMediaInputs). An unknown workflow resolves to no
// inputs (Bun: no graph -> []), never an error.
type WorkflowMediaFinalStoreClipSource struct {
	Store workflowMediaFinalClipStore
}

// NewWorkflowMediaFinalStoreClipSource builds the concrete clip
// source, or returns a nil interface when store is nil (including
// typed-nil) so the bundle masks Clips off instead of resolving
// nothing behind a present-looking seam.
func NewWorkflowMediaFinalStoreClipSource(store workflowMediaFinalClipStore) MediaTailClipInputSource {
	if !mediaTailPresent(store) {
		return nil
	}
	return WorkflowMediaFinalStoreClipSource{Store: store}
}

// MediaTailClipInputs implements MediaTailClipInputSource.
func (s WorkflowMediaFinalStoreClipSource) MediaTailClipInputs(ctx context.Context, workflowID, nodeID string) ([]MediaTailMediaInput, error) {
	if !mediaTailPresent(s.Store) {
		return nil, errWorkflowMediaFinalNoStore
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	detail, found, err := s.Store.Detail(ctx, workflowID)
	if err != nil {
		return nil, err
	}
	if !found || detail == nil {
		return []MediaTailMediaInput{}, nil
	}
	done, err := s.Store.LatestDoneSteps(ctx, workflowID)
	if err != nil {
		return nil, err
	}
	latest := make(map[string]MediaTailLatestStep, len(done))
	for nodeID, step := range done {
		output := ""
		if step.Output != nil {
			output = *step.Output
		}
		latest[nodeID] = MediaTailLatestStep{Status: step.Status, Output: output}
	}
	return MediaTailMediaInputs(detail.Graph, nodeID, latest), nil
}

// WorkflowMediaFinalProducer is the injectable bundle behind the
// five media markers. Every field is optional; the zero value is
// an honest no-producer (Generator() nil, all features masked
// off, WrapRunner passthrough). A nil *WorkflowMediaFinalProducer
// behaves exactly like the zero value.
//
// Field contract (the honest-wiring rules):
//
//   - Generate is the real generation call (Bun generateMedia):
//     it receives the fully-built WorkflowMediaRequest — Account,
//     Specs (Size/Transparent included), Images (stamped by
//     WrapRunner when clips are wired) — and returns the stored
//     attachment id. Without it nothing announces.
//   - Features declares which request fields Generate honors
//     (Bun parity: account selection, clip inputs, transparent
//     rendering, video kinds). The report is masked by wiring:
//     Clips needs ClipInputs, Size needs SizePicture, Video needs
//     VideoFacts; all need Generate.
//   - SizePicture is the Bun sizePicture crop (attachment in,
//     sized attachment out); nil keeps the uncropped result and
//     masks Size off. A gateway that sizes internally passes an
//     identity func to claim the feature honestly.
//   - VideoFacts is the per-message videoGeneration facts writer
//     half (MediaTailVideoFactsSource); no Go producer writes
//     such facts today, so it stays nil until the credit-media
//     generation lane lands.
type WorkflowMediaFinalProducer struct {
	Generate    func(ctx context.Context, req WorkflowMediaRequest) (string, error)
	Features    MediaTailFeatures
	ClipInputs  MediaTailClipInputSource
	SizePicture func(ctx context.Context, attachmentID string, size WorkflowMediaSize) (string, error)
	VideoFacts  MediaTailVideoFactsSource
}

// Available reports whether a real Generate func is wired. Only
// then can any marker announce.
func (p *WorkflowMediaFinalProducer) Available() bool {
	return p != nil && p.Generate != nil
}

// workflowMediaFinalReport masks the declared features by the
// wiring actually present: a feature announces only when the
// half that executes it is plugged in.
func (p *WorkflowMediaFinalProducer) workflowMediaFinalReport() MediaTailFeatures {
	if !p.Available() {
		return MediaTailFeatures{}
	}
	report := p.Features
	if !mediaTailPresent(p.ClipInputs) {
		report.Clips = false
	}
	if p.SizePicture == nil {
		report.Size = false
	}
	if !mediaTailPresent(p.VideoFacts) {
		report.Video = false
	}
	return report
}

// workflowMediaFinalGenerator is the decorated
// WorkflowMediaGenerator: it stamps ctx-resolved clip images,
// delegates to the bundle's Generate func, then applies the
// optional sizePicture crop with Bun's uncropped fallback.
type workflowMediaFinalGenerator struct {
	producer *WorkflowMediaFinalProducer
}

// MediaTailFeatures implements MediaTailFeatureGenerator: the
// masked self-report behind the marker announcements.
func (g workflowMediaFinalGenerator) MediaTailFeatures() MediaTailFeatures {
	return g.producer.workflowMediaFinalReport()
}

// GenerateWorkflowMedia implements WorkflowMediaGenerator.
func (g workflowMediaFinalGenerator) GenerateWorkflowMedia(ctx context.Context, req WorkflowMediaRequest) (string, error) {
	p := g.producer
	if !p.Available() {
		return "", ErrWorkflowMediaFinalUnavailable
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if images, ok := ctx.Value(workflowMediaFinalImagesKey{}).([]WorkflowMediaImage); ok {
		req.Images = images
	}
	attachmentID, err := p.Generate(ctx, req)
	if err != nil {
		return "", err
	}
	if attachmentID == "" || req.Specs.Size == nil || p.SizePicture == nil {
		return attachmentID, nil
	}
	sized, serr := p.SizePicture(ctx, attachmentID, *req.Specs.Size)
	if serr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		// Bun sized(): a failed crop keeps the uncropped picture.
		return attachmentID, nil
	}
	if sized == "" {
		return attachmentID, nil
	}
	return sized, nil
}

// Generator returns the decorated MediaTailFeatureGenerator, or a
// nil interface when no Generate func is wired — the honest
// no-producer answer the daemon passes to the runner and attach.
func (p *WorkflowMediaFinalProducer) Generator() WorkflowMediaGenerator {
	if !p.Available() {
		return nil
	}
	return workflowMediaFinalGenerator{producer: p}
}

// --- clips runner half -------------------------------------------------

// workflowMediaFinalImagesKey carries the graph-resolved clip
// images from WrapRunner's RunStep into the decorated generator.
// Unexported type: no other package can forge or collide it.
type workflowMediaFinalImagesKey struct{}

// workflowMediaFinalRunner wraps a WorkflowTurnRunner: on image
// steps it resolves the graph clip inputs and computes the
// MediaTailMediaImages roles, then delegates with the images on
// the context. Resolution failures settle through the satellite
// runner's own seam-error mapping (failed, or interrupted on ctx
// end) and the inner runner never runs.
type workflowMediaFinalRunner struct {
	inner    WorkflowTurnRunner
	producer *WorkflowMediaFinalProducer
}

// RunStep implements WorkflowTurnRunner.
func (r workflowMediaFinalRunner) RunStep(ctx context.Context, req WorkflowTurnRequest) (WorkflowTurnResult, error) {
	if req.Kind == "image" {
		inputs, err := r.producer.ClipInputs.MediaTailClipInputs(ctx, req.WorkflowID, req.NodeID)
		if err != nil {
			return wfSatelliteSeamError(ctx, err), nil
		}
		kind := WorkflowMediaKindOf(req.Node.Fields)
		images := MediaTailMediaImages(req.Node.Fields, kind, inputs)
		ctx = context.WithValue(ctx, workflowMediaFinalImagesKey{}, images)
	}
	return r.inner.RunStep(ctx, req)
}

// InterruptStep implements WorkflowTurnRunner by delegation.
func (r workflowMediaFinalRunner) InterruptStep(ctx context.Context, req WorkflowInterruptRequest) bool {
	return r.inner.InterruptStep(ctx, req)
}

// WrapRunner returns inner decorated with clip-input resolution
// for image steps. It is a passthrough (inner unchanged) when the
// producer is nil/unavailable or carries no ClipInputs: clip
// images only matter when a generator will consume them, and the
// resolution would otherwise be wasted store reads on every
// image step. A nil/typed-nil inner stays as passed.
func (p *WorkflowMediaFinalProducer) WrapRunner(inner WorkflowTurnRunner) WorkflowTurnRunner {
	if !mediaTailPresent(inner) || !p.Available() || !mediaTailPresent(p.ClipInputs) {
		return inner
	}
	return workflowMediaFinalRunner{inner: inner, producer: p}
}

// --- video facts ---------------------------------------------------------

// WithConversationVideoGeneration enriches projected conversation
// messages with this producer's videoGeneration facts (nil facts
// = honest passthrough), delegating to the media_tail glue over
// the rout_ext pure projection. The caller's maps are never
// mutated. It is nil-receiver safe.
func (p *WorkflowMediaFinalProducer) WithConversationVideoGeneration(ctx context.Context, projected, source map[string]any) (map[string]any, error) {
	var facts MediaTailVideoFactsSource
	if p != nil {
		facts = p.VideoFacts
	}
	return MediaTailWithConversationVideoGeneration(ctx, projected, source, facts)
}

// --- attach ----------------------------------------------------------------

// WithWorkflowMediaFinalCapabilities is the final attach for the
// five capabilities: it feeds this producer into the media_tail
// gate (WithMediaTailCapabilities, which ensures the defs and
// owns the announcement decision) and returns the names it
// announced, for the daemon to log. With a nil or Generate-less
// producer it announces nothing — the defs are ensured and every
// surface stays honest. Call it once at startup INSTEAD of the
// store-only WithMediaTailCapabilities call (or after it: the
// gate is idempotent and announcements are monotonic).
func (r *Router) WithWorkflowMediaFinalCapabilities(store Store, p *WorkflowMediaFinalProducer) []string {
	deps := MediaTailDeps{Store: store}
	if p.Available() {
		deps.Generator = p.Generator()
		if mediaTailPresent(p.ClipInputs) {
			deps.ClipInputs = p.ClipInputs
		}
		if mediaTailPresent(p.VideoFacts) {
			deps.VideoFacts = p.VideoFacts
		}
	}
	return r.WithMediaTailCapabilities(deps)
}
