package teamapi

import (
	"strings"
	"testing"
)

func TestWorkflowModelStepPrompt(t *testing.T) {
	got := WorkflowModelStepPrompt(" sys ", "do it", "payload")
	want := "sys\n\ndo it\n\n--- input ---\npayload"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := WorkflowModelStepPrompt("", "do it", ""); got != "do it" {
		t.Fatalf("got %q, want prompt only", got)
	}
	// A whitespace-only input is still a non-empty raw input in Bun.
	got = WorkflowModelStepPrompt("", "", " ")
	if !strings.HasPrefix(got, "--- input ---") {
		t.Fatalf("got %q, want input block for raw non-empty input", got)
	}
}

func TestWorkflowConditionPromptAndAnswer(t *testing.T) {
	got := WorkflowConditionPrompt(" the sky is blue ", "")
	wantSuffix := "Condition: the sky is blue\n\n--- input ---\n(empty)"
	if !strings.HasSuffix(got, wantSuffix) {
		t.Fatalf("got %q, want suffix %q", got, wantSuffix)
	}
	defaulted := WorkflowConditionPrompt(" ", "data")
	if !strings.Contains(defaulted, "Condition: The input is not empty.") {
		t.Fatalf("got %q, want default rule", defaulted)
	}
	cases := map[string]string{
		"Yes, it is.": "yes",
		"true":        "yes",
		"No way":      "no",
		" false":      "no",
	}
	for text, branch := range cases {
		if got, ok := WorkflowConditionAnswer(text); !ok || got != branch {
			t.Errorf("WorkflowConditionAnswer(%q) = %q,%v, want %q,true", text, got, ok, branch)
		}
	}
	for _, unclear := range []string{"maybe yes", "", "123", "ja"} {
		if _, ok := WorkflowConditionAnswer(unclear); ok {
			t.Errorf("WorkflowConditionAnswer(%q) ok, want unclear", unclear)
		}
	}
}

func TestWorkflowMediaModelOf(t *testing.T) {
	if model := WorkflowMediaModelOf(map[string]any{}, nil); model == nil ||
		model.ID != "gpt-image" || model.Provider != "codex" {
		t.Fatalf("default image model = %+v, want built-in gpt-image", model)
	}
	if model := WorkflowMediaModelOf(map[string]any{"media": "video"}, nil); model == nil ||
		model.ID != "grok-imagine" {
		t.Fatalf("default video model = %+v, want built-in grok-imagine", model)
	}
	model := WorkflowMediaModelOf(map[string]any{"model": "sunra-kling-v4"}, nil)
	if model == nil || model.Provider != "sunra" || model.ProviderModel != "kling-v4" {
		t.Fatalf("sunra model = %+v", model)
	}
	if model := WorkflowMediaModelOf(map[string]any{"model": "nope-model"}, nil); model != nil {
		t.Fatalf("unknown model = %+v, want nil (live catalogs are a satellite)", model)
	}
	catalog := []WorkflowMediaModelInfo{{ID: "gpt-image", Provider: "custom", Kinds: []string{"image"}}}
	model = WorkflowMediaModelOf(map[string]any{"model": "gpt-image"}, catalog)
	if model == nil || model.Provider != "custom" {
		t.Fatalf("catalog model = %+v, want catalog entry when id is named", model)
	}
	// No id named: the catalog is not consulted (Bun parity).
	model = WorkflowMediaModelOf(map[string]any{}, catalog)
	if model == nil || model.Provider != "codex" {
		t.Fatalf("unnamed model = %+v, want built-in, not catalog", model)
	}
}

func TestWorkflowMediaSpecsOf(t *testing.T) {
	codex := WorkflowMediaModelOf(map[string]any{}, nil)
	specs := WorkflowMediaSpecsOf(map[string]any{}, "image", codex)
	if specs.Aspect != "1:1" || specs.Duration != 6 || specs.Resolution != nil || specs.Transparent {
		t.Fatalf("default specs = %+v", specs)
	}
	// Transparent only for image kind + transparent-capable model +
	// background=transparent.
	specs = WorkflowMediaSpecsOf(map[string]any{"background": "transparent"}, "image", codex)
	if !specs.Transparent {
		t.Fatalf("codex transparent specs = %+v, want transparent", specs)
	}
	specs = WorkflowMediaSpecsOf(map[string]any{"background": "transparent"}, "video", codex)
	if specs.Transparent {
		t.Fatalf("video specs = %+v, want never transparent", specs)
	}
	// Custom size picks the nearest aspect and a fitting resolution.
	sized := WorkflowMediaSpecsOf(
		map[string]any{"aspect": "custom", "width": float64(1200), "height": float64(900)},
		"image",
		&WorkflowMediaModelInfo{ID: "m", Provider: "sunra", Kinds: []string{"image"}, Resolutions: []string{"1K", "2K", "4K"}},
	)
	if sized.Size == nil || sized.Size.Width != 1200 || sized.Aspect != "4:3" ||
		sized.Resolution == nil || *sized.Resolution != "2K" {
		t.Fatalf("sized specs = %+v, want 1200x900 4:3 2K", sized)
	}
	// Out-of-range sides are not a size at all.
	unsized := WorkflowMediaSpecsOf(map[string]any{"aspect": "custom", "width": float64(10), "height": float64(900)}, "image", codex)
	if unsized.Size != nil {
		t.Fatalf("specs = %+v, want no size for a 10px side", unsized)
	}
	// Duration takes the model durations' nearest value.
	video := WorkflowMediaSpecsOf(
		map[string]any{"duration": float64(12), "resolution": "1080p"},
		"video",
		&WorkflowMediaModelInfo{ID: "m", Provider: "sunra", Kinds: []string{"video"}, Durations: []float64{5, 10, 15}, Resolutions: []string{"720p", "1080p"}},
	)
	if video.Duration != 10 || video.Resolution == nil || *video.Resolution != "1080p" {
		t.Fatalf("video specs = %+v, want 10s 1080p", video)
	}
	// Options filter through the model's declared values.
	optioned := WorkflowMediaSpecsOf(
		map[string]any{"options": `{"mode":"b","junk":"x"}`},
		"image",
		&WorkflowMediaModelInfo{ID: "m", Kinds: []string{"image"}, Options: []WorkflowMediaOptionInfo{
			{Name: "mode", Kind: "choice", Values: []string{"a", "b"}},
		}},
	)
	if len(optioned.Options) != 1 || optioned.Options[0] != (WorkflowMediaOptionValue{Name: "mode", Value: "b"}) {
		t.Fatalf("options = %+v, want only mode=b", optioned.Options)
	}
}

func TestWorkflowMediaStepPrompt(t *testing.T) {
	specs := WorkflowMediaSpecs{Aspect: "16:9", Duration: 10, Resolution: wfSatTestStrPtr("720p")}
	got := WorkflowMediaStepPrompt(map[string]any{"prompt": "a cat"}, "image", "", specs, "codex")
	if !strings.HasPrefix(got, "Make one image, aspect ratio 16:9.") || !strings.Contains(got, "a cat") {
		t.Fatalf("codex prompt = %q", got)
	}
	transparent := specs
	transparent.Transparent = true
	got = WorkflowMediaStepPrompt(map[string]any{}, "image", "", transparent, "grok")
	if !strings.Contains(got, "#00FF00") {
		t.Fatalf("grok transparent prompt = %q, want green-screen ask", got)
	}
	got = WorkflowMediaStepPrompt(map[string]any{"prompt": "a dog"}, "image", "furry", specs, "sunra")
	if strings.Contains(got, "Make one image") || !strings.Contains(got, "a dog\n\n--- input ---\nfurry") {
		t.Fatalf("sunra prompt = %q, want no ask, description then input", got)
	}
	got = WorkflowMediaStepPrompt(map[string]any{}, "video", "", specs, "grok")
	if got != "Make one video of 10 seconds at 720p, aspect ratio 16:9." {
		t.Fatalf("grok video prompt = %q", got)
	}
	got = WorkflowMediaStepPrompt(map[string]any{}, "image", "", specs, "openbot")
	if got != "Make one image from the input pictures." {
		t.Fatalf("openbot fallback prompt = %q", got)
	}
}

func wfSatTestStrPtr(value string) *string { return &value }

func TestWorkflowMediaAccountAndVoice(t *testing.T) {
	if account := WorkflowMediaAccount(map[string]any{"account": "default"}); account != nil {
		t.Fatalf("default account = %v, want nil", *account)
	}
	if account := WorkflowMediaAccount(map[string]any{"account": "acc-1"}); account == nil || *account != "acc-1" {
		t.Fatalf("account = %v, want acc-1", account)
	}
	grok := WorkflowMediaModelOf(map[string]any{"media": "video"}, nil)
	if voice := WorkflowMediaVoice(map[string]any{"voice": "ara"}, "video", grok); voice == nil || *voice != "ara" {
		t.Fatalf("voice = %v, want ara", voice)
	}
	if voice := WorkflowMediaVoice(map[string]any{"voice": "bogus"}, "video", grok); voice != nil {
		t.Fatalf("voice = %v, want nil for unlisted preset", *voice)
	}
	if voice := WorkflowMediaVoice(map[string]any{"voice": "ara"}, "image", grok); voice != nil {
		t.Fatalf("voice = %v, want nil for image kind", *voice)
	}
}

func TestWorkflowResultText(t *testing.T) {
	if got := WorkflowResultText("My Flow", "answer"); got != "**My Flow**\n\nanswer" {
		t.Fatalf("got %q", got)
	}
}
