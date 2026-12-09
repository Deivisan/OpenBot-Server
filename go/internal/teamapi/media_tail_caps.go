// Media tail capabilities (lane media_tail): the consolidated
// producer gate for the six capabilities the parity inventory
// (§4 workflows, §6 misc/media, §6 usage-adjacent) left MISSING —
// workflows-media-account-v1, workflows-media-clips-v1,
// workflows-media-size-v1, workflows-media-transparent-v1,
// video-generation-v1 and media-approval-choice-v1. Entry point:
// WithMediaTailCapabilities. This file owns the seams, the pure
// producer halves and the announcement gate; it deliberately
// reuses the shapes and handlers the earlier lanes already ship
// (wf_media_caps.go for the marker names, rout_ext.go for the
// media-approval routes/projection) instead of redeclaring them.
//
// Pin evidence (fork Deivisan/openbot @ 5221b9a222):
//
//   - Contracts: workflows-media-{account,clips,size,transparent}-v1.ts
//     are marker-only (one capability string each, no routes);
//     video-generation-v1.ts is the pure side-projection
//     withConversationVideoGeneration over per-message
//     videoGeneration facts (1_000_000-char wire budget, no
//     routes); media-approval-choice-v1.ts owns the five routes
//     /v1/agent-approvals/media/{read,respond,hold,muted,
//     muted/read} with the offer/choice/hold codecs.
//   - Bun producers: mediaAccount(fields) ->
//     generateMedia({account}) and mediaImages(fields, kind,
//     inputs) over graph mediaInputs (file inputs only for video,
//     first/last/reference frame roles) in
//     src/backend/workflows/workflow-walk.ts and workflows.ts
//     (startMedia: specs.size crops via sizePicture with an
//     uncropped fallback); the media-approval offer lives in the
//     attention registry (pendingMediaApproval /
//     respondToMediaApproval / awaitMediaApproval, minted by the
//     credit-media agent tools in credit-media-tools.ts over
//     openbot-tool-router.ts).
//
// Go producer audit (this host today):
//
//   - workflows-media-account-v1: the field half is real
//     (WorkflowMediaAccount -> WorkflowMediaRequest.Account,
//     wired through runImage in wf_satellites.go). The executing
//     half is the WorkflowMediaGenerator seam, which the daemon
//     does not wire (daemon.go builds WorkflowSatelliteDeps
//     without Media), and a generator that silently ignores
//     Account would make the marker a lie. Announced only when
//     the generator self-reports the feature (MediaTailFeatures).
//   - workflows-media-clips-v1: PARTIAL, two halves missing in
//     the runner. runImage never populates
//     WorkflowMediaRequest.Images (no graph-input resolution),
//     and no generator is wired. This lane ports the pure graph
//     half (MediaTailMediaInputs + MediaTailMediaImages, Bun
//     mediaInputs/mediaImages verbatim) and the ClipInputSource
//     seam the runner must call.
//     Announced only when BOTH a Clips-reporting generator and a
//     ClipInputSource are wired — see the activation lines in
//     docs/lanes/media_tail.md. Until the runner calls the
//     source, announcing would advertise clip inputs that never
//     reach the generator.
//   - workflows-media-size-v1 / -transparent-v1: the spec halves
//     are real (WorkflowMediaSpecsOf computes Specs.Size from a
//     custom aspect and Specs.Transparent from
//     background:"transparent" + a transparent-capable model;
//     both ride WorkflowMediaRequest) and the Go contract puts
//     sizing/cropping inside the generator
//     (wf_satellites.go WorkflowMediaGenerator doc). Announced
//     only when the generator self-reports Size / Transparent.
//   - video-generation-v1: the pure projection exists and is
//     tested (RoutExtWithConversationVideoGeneration), but no
//     Go producer writes per-message videoGeneration facts (the
//     turns driver carries no such field; the credit-media
//     agent-tool lane that mints facts in Bun does not exist
//     here). Announced only with a Video-reporting generator
//     AND a MediaTailVideoFactsSource;
//     MediaTailWithConversationVideoGeneration is the tested
//     half that feeds facts into the existing projection.
//   - media-approval-choice-v1: routes and the full producer
//     seam already ship in rout_ext.go
//     (RoutExtMediaApprovalSource), honestly 400 while unwired,
//     and the daemon passes nil. The generic pending-inputs
//     registry (pending_inputs.go over acp.PendingRequest) holds
//     ACP approvals/prompts with no media offer — it is NOT a
//     media-approval producer and is never counted here.
//     Announced only with a real registry behind the seam plus
//     a Store for the agent gate; this attach then swaps the
//     five rout_ext handlers in place (reusing routExtService,
//     same package) so the announced routes actually serve.
//
// Announcement rule (repo invariant: route + real producer +
// hermetic test): markers announce only on a self-reporting
// generator (plus the second half where one exists); the routed
// capability announces only with its registry wired. Call
// WithMediaTailCapabilities once at startup AFTER WithRoutExt and
// WithWfMediaCapabilities (it ensures defs idempotently and
// upgrades the media-approval handlers). It returns the names it
// announced, for the daemon to log. A typed-nil producer never
// announces (the golang-safety nil-interface trap).
package teamapi

import (
	"context"
	"encoding/json"
	"reflect"
)

// Capability aliases: the canonical constants live in
// wf_media_caps.go (markers) and rout_ext.go (media-approval,
// video-generation); these aliases name the lane's surface
// without duplicating the strings.
const (
	// MediaTailAccountCapability is workflows-media-account-v1.
	MediaTailAccountCapability = WfMediaAccountCapability
	// MediaTailClipsCapability is workflows-media-clips-v1.
	MediaTailClipsCapability = WfMediaClipsCapability
	// MediaTailSizeCapability is workflows-media-size-v1.
	MediaTailSizeCapability = WfMediaSizeCapability
	// MediaTailTransparentCapability is workflows-media-transparent-v1.
	MediaTailTransparentCapability = WfMediaTransparentCapability
	// MediaTailVideoGenerationCapability is video-generation-v1.
	MediaTailVideoGenerationCapability = RoutExtVideoGenerationCapability
	// MediaTailMediaApprovalChoiceCapability is media-approval-choice-v1.
	MediaTailMediaApprovalChoiceCapability = RoutExtMediaApprovalChoiceCapability
)

// MediaTailFeatures is a media generator's self-report of which
// workflow-media request fields it actually honors. It is the
// producer claim behind the four marker announcements: a plain
// WorkflowMediaGenerator (no self-report) announces nothing,
// because nothing proves it honors Account/Specs/Images.
type MediaTailFeatures struct {
	// Account: req.Account selects the service account.
	Account bool
	// Clips: req.Images (file/first/last/reference roles) are
	// consumed as generation inputs.
	Clips bool
	// Size: Specs.Size crops/resizes the result (Bun
	// sizePicture, generator-owned on this host).
	Size bool
	// Transparent: Specs.Transparent yields a transparent
	// background when the model supports it.
	Transparent bool
	// Video: video-kind generation genuinely runs (the
	// generation half of video-generation-v1).
	Video bool
}

// MediaTailFeatureGenerator is a WorkflowMediaGenerator that
// reports which request fields it honors. Implementations must
// report honestly: the markers announce on this word alone.
type MediaTailFeatureGenerator interface {
	WorkflowMediaGenerator
	MediaTailFeatures() MediaTailFeatures
}

// MediaTailFeaturesOf returns the generator's self-report, or
// (zero, false) when gen is nil (including typed-nil) or does not
// implement MediaTailFeatureGenerator.
func MediaTailFeaturesOf(gen WorkflowMediaGenerator) (MediaTailFeatures, bool) {
	if !mediaTailPresent(gen) {
		return MediaTailFeatures{}, false
	}
	reporting, ok := gen.(MediaTailFeatureGenerator)
	if !ok {
		return MediaTailFeatures{}, false
	}
	return reporting.MediaTailFeatures(), true
}

// --- workflows-media-clips-v1: graph-input resolution (pure) -----

// MediaTailMediaInput is one resolved graph input to a media step
// (Bun MediaInput in workflow-walk.ts): the source node id, the
// attachment it produced, and File for `file`-typed edges.
type MediaTailMediaInput struct {
	From         string
	AttachmentID string
	File         bool
}

// MediaTailLatestStep is the latest stored step a graph input
// reads (Bun StoredWorkflowStep, the two fields edgeFile reads).
type MediaTailLatestStep struct {
	Status string
	Output string
}

// MediaTailMediaInputs ports Bun mediaInputs: for every
// image/file edge into nodeID, resolve the attachment the source
// node produced (edgeFile). latest maps node id -> its latest
// step (pass nil for "no finished image steps").
func MediaTailMediaInputs(graph WorkflowGraph, nodeID string, latest map[string]MediaTailLatestStep) []MediaTailMediaInput {
	nodes := make(map[string]WorkflowNode, len(graph.Nodes))
	for _, node := range graph.Nodes {
		nodes[node.ID] = node
	}
	inputs := []MediaTailMediaInput{}
	for _, edge := range graph.Edges {
		if edge.To != nodeID || (edge.Type != "image" && edge.Type != "file") {
			continue
		}
		for _, input := range mediaTailEdgeFile(nodes[edge.From], latest) {
			input.File = edge.Type == "file"
			inputs = append(inputs, input)
		}
	}
	return inputs
}

// mediaTailEdgeFile ports Bun edgeFile: an asset node yields its
// fileId field; an image node yields its latest done output; any
// other kind yields nothing.
func mediaTailEdgeFile(node WorkflowNode, latest map[string]MediaTailLatestStep) []MediaTailMediaInput {
	if node.Kind == "asset" {
		if attachmentID := wfFieldTextValue(node.Fields, "fileId"); attachmentID != "" {
			return []MediaTailMediaInput{{From: node.ID, AttachmentID: attachmentID}}
		}
		return nil
	}
	if node.Kind != "image" {
		return nil
	}
	step := latest[node.ID]
	if step.Status == "done" && step.Output != "" {
		return []MediaTailMediaInput{{From: node.ID, AttachmentID: step.Output}}
	}
	return nil
}

// MediaTailMediaImages ports Bun mediaImages: file inputs ride
// only video steps (role "file"); picture inputs take the
// "first"/"last" role when their source node matches the node's
// firstFrame/lastFrame fields (video only), else "reference".
// Both roles fire when firstFrame == lastFrame names one node.
func MediaTailMediaImages(fields map[string]any, kind string, inputs []MediaTailMediaInput) []WorkflowMediaImage {
	frame := func(name string) (string, bool) {
		if kind != WorkflowMediaKindVideo {
			return "", false
		}
		value, isString := fields[name].(string)
		return value, isString
	}
	first, hasFirst := frame("firstFrame")
	last, hasLast := frame("lastFrame")
	images := []WorkflowMediaImage{}
	for _, input := range inputs {
		if input.File {
			if kind == WorkflowMediaKindVideo {
				images = append(images, WorkflowMediaImage{Role: "file", AttachmentID: input.AttachmentID})
			}
			continue
		}
		roles := []string{}
		if hasFirst && input.From == first {
			roles = append(roles, "first")
		}
		if hasLast && input.From == last {
			roles = append(roles, "last")
		}
		if len(roles) == 0 {
			roles = []string{"reference"}
		}
		for _, role := range roles {
			images = append(images, WorkflowMediaImage{Role: role, AttachmentID: input.AttachmentID})
		}
	}
	return images
}

// MediaTailClipInputSource resolves the graph inputs of one
// media step (the runner-side half of -clips-v1): the workflow
// graph plus latest-step outputs for (workflowID, nodeID). The
// pure MediaTailMediaInputs port above is the resolution such a
// source performs once it has the graph and the latest steps.
type MediaTailClipInputSource interface {
	MediaTailClipInputs(ctx context.Context, workflowID, nodeID string) ([]MediaTailMediaInput, error)
}

// --- video-generation-v1: facts source + projection glue --------

// MediaTailVideoFactsSource is the per-message videoGeneration
// facts producer (Bun: the credit-media generation writes the
// fact onto the assistant message). found=false means the
// message carries no video generation; the fact rides valid or
// the projection errors, never silently dropped.
type MediaTailVideoFactsSource interface {
	MediaTailVideoGenerationFact(ctx context.Context, messageID string) (RoutExtVideoGenerationInfo, bool, error)
}

// MediaTailWithConversationVideoGeneration enriches source
// messages (ids in source["messages"] and source["references"])
// with facts from the source seam, then delegates to the tested
// pure projection RoutExtWithConversationVideoGeneration
// (normalization, invalid-fact error, 1_000_000-char budget).
// The caller's maps are never mutated. A nil source seam (or nil
// projected/source) returns projected unchanged — the honest
// no-facts answer; ctx cancellation stops the fact lookups.
func MediaTailWithConversationVideoGeneration(ctx context.Context, projected, source map[string]any, facts MediaTailVideoFactsSource) (map[string]any, error) {
	if projected == nil || source == nil || !mediaTailPresent(facts) {
		return projected, nil
	}
	enriched := make(map[string]any, len(source))
	for key, value := range source {
		enriched[key] = value
	}
	if messages, ok := source["messages"].([]any); ok {
		cloned := make([]any, len(messages))
		for i, raw := range messages {
			record, isRecord := raw.(map[string]any)
			if !isRecord {
				cloned[i] = raw
				continue
			}
			withFact, err := mediaTailMessageWithFact(ctx, record, facts)
			if err != nil {
				return nil, err
			}
			cloned[i] = withFact
		}
		enriched["messages"] = cloned
	}
	if references, ok := source["references"].(map[string]any); ok {
		cloned := make(map[string]any, len(references))
		for id, raw := range references {
			record, isRecord := raw.(map[string]any)
			if !isRecord {
				cloned[id] = raw
				continue
			}
			withFact, err := mediaTailMessageWithFact(ctx, record, facts)
			if err != nil {
				return nil, err
			}
			cloned[id] = withFact
		}
		enriched["references"] = cloned
	}
	return RoutExtWithConversationVideoGeneration(projected, enriched)
}

// mediaTailMessageWithFact returns a copy of one source message
// carrying its facts-seam videoGeneration (decoded to a plain
// record so the projection validates it), or the record as-is
// when it has no string id or no fact.
func mediaTailMessageWithFact(ctx context.Context, record map[string]any, facts MediaTailVideoFactsSource) (map[string]any, error) {
	id, isString := record["id"].(string)
	if !isString || id == "" {
		return record, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, found, err := facts.MediaTailVideoGenerationFact(ctx, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return record, nil
	}
	encoded, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	var fact map[string]any
	if err := json.Unmarshal(encoded, &fact); err != nil {
		return nil, err
	}
	out := make(map[string]any, len(record)+1)
	for key, value := range record {
		out[key] = value
	}
	out["videoGeneration"] = fact
	return out, nil
}

// --- attach --------------------------------------------------------

// MediaTailDeps is everything WithMediaTailCapabilities needs.
// Every field is optional; a nil (or typed-nil) producer keeps
// its capability unannounced. Store answers agent existence for
// the media-approval handlers and is required to announce
// media-approval-choice-v1. Generator must implement
// MediaTailFeatureGenerator to announce any marker.
type MediaTailDeps struct {
	Store         Store
	Generator     WorkflowMediaGenerator
	ClipInputs    MediaTailClipInputSource
	VideoFacts    MediaTailVideoFactsSource
	MediaApproval RoutExtMediaApprovalSource
}

// mediaTailMediaApprovalRoutes are the five pinned
// media-approval-choice-v1 routes (media-approval-choice-v1.ts).
var mediaTailMediaApprovalRoutes = []string{
	"/v1/agent-approvals/media/read",
	"/v1/agent-approvals/media/respond",
	"/v1/agent-approvals/media/hold",
	"/v1/agent-approvals/media/muted",
	"/v1/agent-approvals/media/muted/read",
}

// WithMediaTailCapabilities ensures the manifest entries of the
// six lane capabilities, upgrades the five media-approval routes
// when a registry is wired, and announces each capability whose
// producer is complete (see the file header). Call it once at
// startup AFTER WithRoutExt and WithWfMediaCapabilities.
// Idempotent: a second call re-decides the same announcements
// and replaces (never duplicates) the upgraded handlers. It
// returns the capability names it announced, for the daemon to
// log.
func (r *Router) WithMediaTailCapabilities(deps MediaTailDeps) []string {
	features, generatorOK := MediaTailFeaturesOf(deps.Generator)

	r.mu.Lock()
	defer r.mu.Unlock()

	// Route-less markers + the side-projection: defs ensured
	// (WithWfMediaCapabilities may have done this already —
	// ensure is idempotent), announced only per the gates below.
	for _, name := range []string{
		MediaTailAccountCapability,
		MediaTailClipsCapability,
		MediaTailSizeCapability,
		MediaTailTransparentCapability,
		MediaTailVideoGenerationCapability,
	} {
		r.ensureCapabilityDefLocked(name, nil)
	}
	mediaRefs := make([]RouteRef, 0, len(mediaTailMediaApprovalRoutes))
	for _, path := range mediaTailMediaApprovalRoutes {
		mediaRefs = append(mediaRefs, RouteRef{Method: "POST", Path: path})
	}
	r.ensureCapabilityDefLocked(MediaTailMediaApprovalChoiceCapability, mediaRefs)

	announced := []string{}
	announce := func(name string, on bool) {
		if on {
			r.setAnnouncedLocked(name)
			announced = append(announced, name)
		}
	}
	announce(MediaTailAccountCapability, generatorOK && features.Account)
	announce(MediaTailClipsCapability, generatorOK && features.Clips && mediaTailPresent(deps.ClipInputs))
	announce(MediaTailSizeCapability, generatorOK && features.Size)
	announce(MediaTailTransparentCapability, generatorOK && features.Transparent)
	announce(MediaTailVideoGenerationCapability,
		generatorOK && features.Video && mediaTailPresent(deps.VideoFacts))

	// media-approval-choice-v1: with a registry + store, swap
	// the five handlers to a routExtService carrying the
	// registry (the rout_ext lane's own handlers, so decode /
	// gate / error mapping stay single-sourced) and announce.
	// Without a registry the rout_ext handlers (honest 400)
	// stand untouched and nothing announces.
	if mediaTailPresent(deps.MediaApproval) && deps.Store != nil {
		svc := &routExtService{store: deps.Store, deps: RoutExtDeps{MediaApproval: deps.MediaApproval}}
		upsert := func(route Route) {
			for i := range r.routes {
				if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
					r.routes[i] = route
					return
				}
			}
			r.routes = append(r.routes, route)
		}
		for _, route := range []Route{
			{Method: "POST", Pattern: mediaTailMediaApprovalRoutes[0], Capability: MediaTailMediaApprovalChoiceCapability, Handler: svc.routExtMediaRead},
			{Method: "POST", Pattern: mediaTailMediaApprovalRoutes[1], Capability: MediaTailMediaApprovalChoiceCapability, Handler: svc.routExtMediaRespond},
			{Method: "POST", Pattern: mediaTailMediaApprovalRoutes[2], Capability: MediaTailMediaApprovalChoiceCapability, Handler: svc.routExtMediaHold},
			{Method: "POST", Pattern: mediaTailMediaApprovalRoutes[3], Capability: MediaTailMediaApprovalChoiceCapability, Handler: svc.routExtMediaMutedSet},
			{Method: "POST", Pattern: mediaTailMediaApprovalRoutes[4], Capability: MediaTailMediaApprovalChoiceCapability, Handler: svc.routExtMediaMutedRead},
		} {
			upsert(route)
		}
		r.setAnnouncedLocked(MediaTailMediaApprovalChoiceCapability)
		announced = append(announced, MediaTailMediaApprovalChoiceCapability)
	}
	return announced
}

// mediaTailPresent reports whether an injected producer is
// really there, including the typed-nil case (a nil *T stored in
// an interface is not == nil and must not announce or panic on
// first use).
func mediaTailPresent(v any) bool {
	if v == nil {
		return false
	}
	value := reflect.ValueOf(v)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return !value.IsNil()
	default:
		return true
	}
}
