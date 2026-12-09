package teamapi

import (
	"context"
	"errors"
	"testing"
)

// Hermetic coverage for the final workflow-media producer bundle
// (lane workflow_media_final): recording Generate funcs, fake
// clip/facts sources and a fake clip store. Zero network, zero
// real media, zero real userData. Reuses the media_tail fakes /
// router helpers from media_tail_test.go (same package).

// --- fakes --------------------------------------------------------------------

type workflowMediaFinalRecorder struct {
	calls []WorkflowMediaRequest
	id    string
	err   error
}

func (r *workflowMediaFinalRecorder) generate(_ context.Context, req WorkflowMediaRequest) (string, error) {
	r.calls = append(r.calls, req)
	if r.err != nil {
		return "", r.err
	}
	if r.id != "" {
		return r.id, nil
	}
	return "att-real", nil
}

type workflowMediaFinalCountingClips struct {
	inputs []MediaTailMediaInput
	err    error
	calls  int
}

func (f *workflowMediaFinalCountingClips) MediaTailClipInputs(_ context.Context, _, _ string) ([]MediaTailMediaInput, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.inputs, nil
}

// workflowMediaFinalFakeInner stands in for the satellite runner:
// on image steps it builds the request the way runImage does
// (no Images — the wrapper's ctx carries them) and delegates to
// the wired generator, mapping errors like wfSatelliteSeamError.
type workflowMediaFinalFakeInner struct {
	gen        WorkflowMediaGenerator
	calls      int
	interrupt  bool
	lastCtxImg []WorkflowMediaImage
}

func (f *workflowMediaFinalFakeInner) RunStep(ctx context.Context, req WorkflowTurnRequest) (WorkflowTurnResult, error) {
	f.calls++
	if images, ok := ctx.Value(workflowMediaFinalImagesKey{}).([]WorkflowMediaImage); ok {
		f.lastCtxImg = images
	}
	if req.Kind != "image" {
		return WorkflowTurnResult{Status: workflowTurnCompleted, Output: "inner-ok"}, nil
	}
	id, err := f.gen.GenerateWorkflowMedia(ctx, WorkflowMediaRequest{
		JobID:   req.StepID,
		Kind:    WorkflowMediaKindOf(req.Node.Fields),
		Account: WorkflowMediaAccount(req.Node.Fields),
		Specs:   WorkflowMediaSpecs{Aspect: "16:9"},
		Prompt:  "waves",
	})
	if err != nil {
		return wfSatelliteSeamError(ctx, err), nil
	}
	return WorkflowTurnResult{Status: workflowTurnCompleted, Output: id}, nil
}

func (f *workflowMediaFinalFakeInner) InterruptStep(_ context.Context, _ WorkflowInterruptRequest) bool {
	return f.interrupt
}

type workflowMediaFinalFakeClipStore struct {
	detail   *WorkflowDetail
	found    bool
	detailEr error
	done     map[string]StoredWorkflowStep
	doneErr  error
}

func (f *workflowMediaFinalFakeClipStore) Detail(_ context.Context, _ string) (*WorkflowDetail, bool, error) {
	if f.detailEr != nil {
		return nil, false, f.detailEr
	}
	return f.detail, f.found, nil
}

func (f *workflowMediaFinalFakeClipStore) LatestDoneSteps(_ context.Context, _ string) (map[string]StoredWorkflowStep, error) {
	if f.doneErr != nil {
		return nil, f.doneErr
	}
	return f.done, nil
}

// --- helpers ------------------------------------------------------------------

func workflowMediaFinalRouter(t *testing.T, p *WorkflowMediaFinalProducer) (*Router, []string) {
	t.Helper()
	store := mediaTailStore()
	router := NewRouter(store, "test")
	router.WithRoutExt(store, RoutExtDeps{})
	router.WithWfMediaCapabilities(WfMediaDeps{})
	announced := router.WithWorkflowMediaFinalCapabilities(store, p)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithWorkflowMediaFinalCapabilities: %v", err)
	}
	return router, announced
}

func workflowMediaFinalAllFeatures() MediaTailFeatures {
	return MediaTailFeatures{Account: true, Clips: true, Size: true, Transparent: true, Video: true}
}

func workflowMediaFinalIdentitySizer(_ context.Context, attachmentID string, _ WorkflowMediaSize) (string, error) {
	return attachmentID, nil
}

func workflowMediaFinalSameSet(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("announced = %v, want %v", got, want)
	}
	set := map[string]bool{}
	for _, name := range got {
		set[name] = true
	}
	for _, name := range want {
		if !set[name] {
			t.Fatalf("announced = %v, want set %v", got, want)
		}
	}
}

// --- attach / masking ---------------------------------------------------------

func TestWorkflowMediaFinalNoProducerAnnouncesNothing(t *testing.T) {
	if WorkflowMediaFinalAccountCapability != "workflows-media-account-v1" ||
		WorkflowMediaFinalClipsCapability != "workflows-media-clips-v1" ||
		WorkflowMediaFinalSizeCapability != "workflows-media-size-v1" ||
		WorkflowMediaFinalTransparentCapability != "workflows-media-transparent-v1" ||
		WorkflowMediaFinalVideoGenerationCapability != "video-generation-v1" {
		t.Fatalf("capability strings drifted")
	}
	for _, p := range []*WorkflowMediaFinalProducer{nil, {}} {
		router, announced := workflowMediaFinalRouter(t, p)
		if len(announced) != 0 {
			t.Fatalf("producer %v announced %v, want none", p, announced)
		}
		for _, name := range []string{
			WorkflowMediaFinalAccountCapability, WorkflowMediaFinalClipsCapability,
			WorkflowMediaFinalSizeCapability, WorkflowMediaFinalTransparentCapability,
			WorkflowMediaFinalVideoGenerationCapability,
		} {
			if mediaTailAnnounced(router, name) {
				t.Fatalf("%s announced without a producer", name)
			}
			if def := whatsappCapsDef(t, router, name); def.Announced {
				t.Fatalf("def %s marked announced", name)
			}
		}
		if p.Generator() != nil {
			t.Fatal("Generator() without Generate func must be nil interface")
		}
		if p.Available() {
			t.Fatal("Available() without Generate func")
		}
		if got := p.workflowMediaFinalReport(); got != (MediaTailFeatures{}) {
			t.Fatalf("report without Generate = %+v, want zero", got)
		}
	}
}

func TestWorkflowMediaFinalFeatureMaskingGate(t *testing.T) {
	rec := &workflowMediaFinalRecorder{}
	clips := &workflowMediaFinalCountingClips{}
	facts := &mediaTailFakeFacts{facts: map[string]RoutExtVideoGenerationInfo{}}
	tests := []struct {
		name string
		p    *WorkflowMediaFinalProducer
		want []string
	}{
		{
			name: "declared all, no Generate func",
			p: &WorkflowMediaFinalProducer{
				Features: workflowMediaFinalAllFeatures(), ClipInputs: clips,
				SizePicture: workflowMediaFinalIdentitySizer, VideoFacts: facts,
			},
			want: nil,
		},
		{
			name: "Generate only: account+transparent (rest masked)",
			p: &WorkflowMediaFinalProducer{
				Features: workflowMediaFinalAllFeatures(),
				Generate: rec.generate,
			},
			want: []string{WorkflowMediaFinalAccountCapability, WorkflowMediaFinalTransparentCapability},
		},
		{
			name: "Generate + clips source",
			p: &WorkflowMediaFinalProducer{
				Features: workflowMediaFinalAllFeatures(),
				Generate: rec.generate, ClipInputs: clips,
			},
			want: []string{WorkflowMediaFinalAccountCapability, WorkflowMediaFinalClipsCapability, WorkflowMediaFinalTransparentCapability},
		},
		{
			name: "Generate + clips + sizer + facts: all five",
			p: &WorkflowMediaFinalProducer{
				Features: workflowMediaFinalAllFeatures(),
				Generate: rec.generate, ClipInputs: clips,
				SizePicture: workflowMediaFinalIdentitySizer, VideoFacts: facts,
			},
			want: []string{
				WorkflowMediaFinalAccountCapability, WorkflowMediaFinalClipsCapability,
				WorkflowMediaFinalSizeCapability, WorkflowMediaFinalTransparentCapability,
				WorkflowMediaFinalVideoGenerationCapability,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			router, announced := workflowMediaFinalRouter(t, tc.p)
			workflowMediaFinalSameSet(t, announced, tc.want)
			for _, name := range []string{
				WorkflowMediaFinalAccountCapability, WorkflowMediaFinalClipsCapability,
				WorkflowMediaFinalSizeCapability, WorkflowMediaFinalTransparentCapability,
				WorkflowMediaFinalVideoGenerationCapability,
			} {
				wantOn := false
				for _, w := range tc.want {
					if w == name {
						wantOn = true
					}
				}
				if mediaTailAnnounced(router, name) != wantOn {
					t.Fatalf("%s announced=%v, want %v (all %v)", name, mediaTailAnnounced(router, name), wantOn, announced)
				}
			}
			// Idempotent second attach re-decides the same set.
			again := router.WithWorkflowMediaFinalCapabilities(mediaTailStore(), tc.p)
			workflowMediaFinalSameSet(t, again, tc.want)
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate after second attach: %v", err)
			}
		})
	}
}

func TestWorkflowMediaFinalTypedNilPrereqsMaskOff(t *testing.T) {
	var nilClips *mediaTailFakeClips
	var nilFacts *mediaTailFakeFacts
	rec := &workflowMediaFinalRecorder{}
	p := &WorkflowMediaFinalProducer{
		Features: workflowMediaFinalAllFeatures(), Generate: rec.generate,
		ClipInputs: nilClips, VideoFacts: nilFacts,
	}
	if got := p.workflowMediaFinalReport(); got.Clips || got.Video {
		t.Fatalf("typed-nil prereqs report = %+v, want Clips/Video masked", got)
	}
	_, announced := workflowMediaFinalRouter(t, p)
	workflowMediaFinalSameSet(t, announced, []string{
		WorkflowMediaFinalAccountCapability, WorkflowMediaFinalTransparentCapability,
	})
	// Typed-nil clip store never builds a present-looking source.
	var nilStore *WorkflowStore
	if src := NewWorkflowMediaFinalStoreClipSource(nilStore); src != nil {
		t.Fatal("constructor over typed-nil store returned non-nil source")
	}
	if src := NewWorkflowMediaFinalStoreClipSource(nil); src != nil {
		t.Fatal("constructor over nil store returned non-nil source")
	}
	// Nil producer receiver is safe everywhere.
	var np *WorkflowMediaFinalProducer
	if np.Generator() != nil || np.Available() {
		t.Fatal("nil producer must stay unavailable")
	}
	inner := &workflowMediaFinalFakeInner{}
	if got := np.WrapRunner(inner); got != WorkflowTurnRunner(inner) {
		t.Fatal("nil producer WrapRunner must pass inner through")
	}
}

// --- decorated generator ------------------------------------------------------

func TestWorkflowMediaFinalGeneratorPassthrough(t *testing.T) {
	rec := &workflowMediaFinalRecorder{}
	p := &WorkflowMediaFinalProducer{Generate: rec.generate, Features: workflowMediaFinalAllFeatures()}
	gen := p.Generator()
	if gen == nil {
		t.Fatal("Generator() nil with Generate wired")
	}
	account := "acct-7"
	specs := WorkflowMediaSpecs{Aspect: "16:9", Transparent: true}
	id, err := gen.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
		Kind: "image", Account: &account, Specs: specs, Prompt: "a cat",
	})
	if err != nil || id != "att-real" {
		t.Fatalf("generate = %q, %v", id, err)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(rec.calls))
	}
	got := rec.calls[0]
	if got.Account == nil || *got.Account != "acct-7" || !got.Specs.Transparent || got.Prompt != "a cat" {
		t.Fatalf("request not passed through: %+v", got)
	}
	// A Generate failure propagates untouched.
	rec.err = errors.New("gateway boom")
	if _, err := gen.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{}); err == nil ||
		err.Error() != "gateway boom" {
		t.Fatalf("generate err = %v, want gateway boom", err)
	}
	// Cancelled ctx stops before the func runs.
	rec.err = nil
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := gen.GenerateWorkflowMedia(ctx, WorkflowMediaRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx err = %v, want context.Canceled", err)
	}
	if len(rec.calls) != 2 {
		t.Fatalf("cancelled call reached Generate: calls = %d", len(rec.calls))
	}
}

func TestWorkflowMediaFinalGeneratorSizePicture(t *testing.T) {
	size := WorkflowMediaSize{Width: 512, Height: 512}
	tests := []struct {
		name    string
		sizer   func(context.Context, string, WorkflowMediaSize) (string, error)
		wantID  string
		wantErr bool
	}{
		{
			name: "crop replaces the attachment",
			sizer: func(_ context.Context, id string, got WorkflowMediaSize) (string, error) {
				if got != size {
					t.Fatalf("sizer size = %+v, want %+v", got, size)
				}
				return id + "-sized", nil
			},
			wantID: "att-real-sized",
		},
		{
			name:   "empty sized id falls back to uncropped (Bun)",
			sizer:  func(_ context.Context, _ string, _ WorkflowMediaSize) (string, error) { return "", nil },
			wantID: "att-real",
		},
		{
			name: "crop failure falls back to uncropped (Bun)",
			sizer: func(_ context.Context, _ string, _ WorkflowMediaSize) (string, error) {
				return "", errors.New("crop boom")
			},
			wantID: "att-real",
		},
		{
			name:   "no sizer: uncropped passes through",
			sizer:  nil,
			wantID: "att-real",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := &workflowMediaFinalRecorder{}
			p := &WorkflowMediaFinalProducer{Generate: rec.generate, SizePicture: tc.sizer}
			id, err := p.Generator().GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
				Specs: WorkflowMediaSpecs{Size: &size},
			})
			if tc.wantErr && err == nil {
				t.Fatalf("want error, got id %q", id)
			}
			if !tc.wantErr && (err != nil || id != tc.wantID) {
				t.Fatalf("generate = %q, %v; want %q", id, err, tc.wantID)
			}
		})
	}
	// Cancellation during the crop is NOT masked by the fallback.
	ctx, cancel := context.WithCancel(context.Background())
	rec := &workflowMediaFinalRecorder{}
	p := &WorkflowMediaFinalProducer{
		Generate: rec.generate,
		SizePicture: func(context.Context, string, WorkflowMediaSize) (string, error) {
			cancel()
			return "", errors.New("crop boom")
		},
	}
	if _, err := p.Generator().GenerateWorkflowMedia(ctx, WorkflowMediaRequest{
		Specs: WorkflowMediaSpecs{Size: &size},
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled crop err = %v, want context.Canceled", err)
	}
}

// --- clips runner -------------------------------------------------------------

func TestWorkflowMediaFinalRunnerClipsEndToEnd(t *testing.T) {
	rec := &workflowMediaFinalRecorder{}
	clips := &workflowMediaFinalCountingClips{inputs: []MediaTailMediaInput{
		{From: "n1", AttachmentID: "a1"},
		{From: "n2", AttachmentID: "a2"},
		{From: "n3", AttachmentID: "clip1", File: true},
	}}
	p := &WorkflowMediaFinalProducer{
		Generate: rec.generate, Features: workflowMediaFinalAllFeatures(), ClipInputs: clips,
	}
	inner := &workflowMediaFinalFakeInner{gen: p.Generator(), interrupt: true}
	runner := p.WrapRunner(inner)
	req := WorkflowTurnRequest{
		WorkflowID: "wf1", NodeID: "target", StepID: "s1", Kind: "image",
		Node: WorkflowNode{ID: "target", Kind: "image", Fields: map[string]any{
			"media": "video", "firstFrame": "n1", "lastFrame": "n2",
			"account": "acct-9", "prompt": "waves",
		}},
	}
	res, err := runner.RunStep(context.Background(), req)
	if err != nil {
		t.Fatalf("RunStep: %v", err)
	}
	if res.Status != workflowTurnCompleted || res.Output != "att-real" {
		t.Fatalf("result = %+v", res)
	}
	if clips.calls != 1 || inner.calls != 1 {
		t.Fatalf("clips calls = %d, inner calls = %d, want 1/1", clips.calls, inner.calls)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("generator calls = %d, want 1", len(rec.calls))
	}
	got := rec.calls[0]
	wantImages := []WorkflowMediaImage{
		{Role: "first", AttachmentID: "a1"},
		{Role: "last", AttachmentID: "a2"},
		{Role: "file", AttachmentID: "clip1"},
	}
	if len(got.Images) != len(wantImages) {
		t.Fatalf("generator Images = %+v, want %+v", got.Images, wantImages)
	}
	for i := range wantImages {
		if got.Images[i] != wantImages[i] {
			t.Fatalf("Images[%d] = %+v, want %+v (all %+v)", i, got.Images[i], wantImages[i], got.Images)
		}
	}
	if got.Account == nil || *got.Account != "acct-9" || got.Kind != "video" {
		t.Fatalf("generator request = %+v", got)
	}
	if !runner.InterruptStep(context.Background(), WorkflowInterruptRequest{}) {
		t.Fatal("InterruptStep must delegate to inner")
	}
}

func TestWorkflowMediaFinalRunnerPassthroughAndErrors(t *testing.T) {
	// No ClipInputs (or no Generate): wrapper is a passthrough and
	// the source is never consulted.
	clips := &workflowMediaFinalCountingClips{}
	rec := &workflowMediaFinalRecorder{}
	p := &WorkflowMediaFinalProducer{Generate: rec.generate}
	inner := &workflowMediaFinalFakeInner{gen: p.Generator()}
	if got := p.WrapRunner(inner); got != WorkflowTurnRunner(inner) {
		t.Fatal("WrapRunner without ClipInputs must return inner unchanged")
	}
	p2 := &WorkflowMediaFinalProducer{ClipInputs: clips} // no Generate
	if got := p2.WrapRunner(inner); got != WorkflowTurnRunner(inner) {
		t.Fatal("WrapRunner without Generate must return inner unchanged")
	}
	if clips.calls != 0 {
		t.Fatalf("clips consulted on passthrough: %d", clips.calls)
	}

	// Non-image steps never resolve clips.
	p3 := &WorkflowMediaFinalProducer{Generate: rec.generate, ClipInputs: clips}
	inner3 := &workflowMediaFinalFakeInner{gen: p3.Generator()}
	res, err := p3.WrapRunner(inner3).RunStep(context.Background(), WorkflowTurnRequest{Kind: "llm"})
	if err != nil || res.Output != "inner-ok" || clips.calls != 0 || inner3.calls != 1 {
		t.Fatalf("non-image: res=%+v err=%v clips=%d inner=%d", res, err, clips.calls, inner3.calls)
	}

	// Clip resolution failure settles failed via the seam mapping
	// and the inner runner never runs.
	boom := &workflowMediaFinalCountingClips{err: errors.New("graph boom")}
	p4 := &WorkflowMediaFinalProducer{Generate: rec.generate, ClipInputs: boom}
	inner4 := &workflowMediaFinalFakeInner{gen: p4.Generator()}
	res, err = p4.WrapRunner(inner4).RunStep(context.Background(), WorkflowTurnRequest{
		WorkflowID: "wf1", NodeID: "target", Kind: "image",
		Node: WorkflowNode{ID: "target", Kind: "image"},
	})
	if err != nil {
		t.Fatalf("RunStep: %v", err)
	}
	if res.Status != workflowTurnFailed || inner4.calls != 0 {
		t.Fatalf("clip error: res=%+v inner calls=%d, want failed/0", res, inner4.calls)
	}
}

// --- concrete store clip source ------------------------------------------------

func TestWorkflowMediaFinalStoreClipSource(t *testing.T) {
	out := "att-img1"
	store := &workflowMediaFinalFakeClipStore{
		found: true,
		detail: &WorkflowDetail{Graph: WorkflowGraph{
			Nodes: []WorkflowNode{
				{ID: "asset1", Kind: "asset", Fields: map[string]any{"fileId": "file-1"}},
				{ID: "img1", Kind: "image"},
			},
			Edges: []WorkflowEdge{
				{ID: "e1", From: "asset1", To: "target", Type: "image"},
				{ID: "e2", From: "img1", To: "target", Type: "file"},
			},
		}},
		done: map[string]StoredWorkflowStep{
			"img1": {WorkflowStep: WorkflowStep{Status: "done", Output: &out}},
		},
	}
	src := NewWorkflowMediaFinalStoreClipSource(store)
	if src == nil {
		t.Fatal("constructor over fake store returned nil")
	}
	got, err := src.MediaTailClipInputs(context.Background(), "wf1", "target")
	if err != nil {
		t.Fatalf("inputs: %v", err)
	}
	want := []MediaTailMediaInput{
		{From: "asset1", AttachmentID: "file-1"},
		{From: "img1", AttachmentID: "att-img1", File: true},
	}
	if len(got) != len(want) {
		t.Fatalf("inputs = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("inputs[%d] = %+v, want %+v (all %+v)", i, got[i], want[i], got)
		}
	}

	// Unknown workflow: honest empty, no error (Bun: no graph -> []).
	missing := NewWorkflowMediaFinalStoreClipSource(&workflowMediaFinalFakeClipStore{found: false})
	got, err = missing.MediaTailClipInputs(context.Background(), "ghost", "target")
	if err != nil || len(got) != 0 {
		t.Fatalf("missing workflow inputs = %+v, %v; want empty/nil", got, err)
	}

	// Store failures propagate; nil-store source errors honestly.
	broken := NewWorkflowMediaFinalStoreClipSource(&workflowMediaFinalFakeClipStore{
		found: true, detail: &WorkflowDetail{}, detailEr: errors.New("db boom"),
	})
	if _, err := broken.MediaTailClipInputs(context.Background(), "wf1", "target"); err == nil {
		t.Fatal("Detail error swallowed, want propagation")
	}
	brokenDone := NewWorkflowMediaFinalStoreClipSource(&workflowMediaFinalFakeClipStore{
		found: true, detail: &WorkflowDetail{}, doneErr: errors.New("steps boom"),
	})
	if _, err := brokenDone.MediaTailClipInputs(context.Background(), "wf1", "target"); err == nil {
		t.Fatal("LatestDoneSteps error swallowed, want propagation")
	}
	noStore := WorkflowMediaFinalStoreClipSource{}
	if _, err := noStore.MediaTailClipInputs(context.Background(), "wf1", "target"); !errors.Is(err, errWorkflowMediaFinalNoStore) {
		t.Fatalf("nil-store err = %v, want errWorkflowMediaFinalNoStore", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := src.MediaTailClipInputs(ctx, "wf1", "target"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx err = %v, want context.Canceled", err)
	}
}

// --- video facts helper ---------------------------------------------------------

func TestWorkflowMediaFinalVideoFactsHelper(t *testing.T) {
	prompt := "a beach"
	facts := &mediaTailFakeFacts{facts: map[string]RoutExtVideoGenerationInfo{
		"m1": {Prompt: &prompt, AspectRatio: "landscape"},
	}}
	p := &WorkflowMediaFinalProducer{VideoFacts: facts}
	projected := map[string]any{
		"messages": []any{map[string]any{"id": "m1", "text": "one"}, map[string]any{"id": "m2", "text": "two"}},
	}
	source := map[string]any{
		"messages": []any{map[string]any{"id": "m1", "text": "one"}, map[string]any{"id": "m2", "text": "two"}},
	}
	out, err := p.WithConversationVideoGeneration(context.Background(), projected, source)
	if err != nil {
		t.Fatalf("projection: %v", err)
	}
	first := out["messages"].([]any)[0].(map[string]any)
	fact, ok := first["videoGeneration"].(map[string]any)
	if !ok || fact["aspectRatio"] != "landscape" || fact["prompt"] != "a beach" {
		t.Fatalf("m1 videoGeneration = %+v", first["videoGeneration"])
	}
	// Nil producer: honest passthrough, projected untouched.
	var np *WorkflowMediaFinalProducer
	plain, err := np.WithConversationVideoGeneration(context.Background(), projected, source)
	if err != nil {
		t.Fatalf("nil producer: %v", err)
	}
	if first := plain["messages"].([]any)[0].(map[string]any); first["videoGeneration"] != nil {
		t.Fatalf("nil producer gained videoGeneration: %+v", first)
	}
	// Attach announces video-generation only with Generate+Video+facts.
	rec := &workflowMediaFinalRecorder{}
	full := &WorkflowMediaFinalProducer{
		Generate: rec.generate, Features: MediaTailFeatures{Video: true}, VideoFacts: facts,
	}
	_, announced := workflowMediaFinalRouter(t, full)
	workflowMediaFinalSameSet(t, announced, []string{WorkflowMediaFinalVideoGenerationCapability})
}
