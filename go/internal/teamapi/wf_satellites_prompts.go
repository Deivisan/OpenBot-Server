package teamapi

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Workflow satellite prompt/media builders: pure ports of the Bun
// helpers the llm/condition/image step producers build their
// requests with — modelStepPrompt, conditionPrompt and
// conditionAnswer (workflow-walk.ts), mediaStepPrompt plus the
// media model/spec resolution (ipc-workflows.ts:
// workflowMediaKind, workflowMediaModel, workflowMediaSpecs and
// friends, with the built-in WORKFLOW_MEDIA_MODELS table), and
// resultText (routine-results.ts). No host state, no I/O.
//
// Documented boundaries (the satellite lanes own these, not this
// file):
//   - Template filling ({{name}} from upstream answers) is not
//     ported here: the Go runner stores literal node text (see the
//     workflows_runs.go header), so system/prompt reach the model
//     with placeholders intact exactly as the runner computed the
//     step input.
//   - Media catalog resolution (workflows-media-catalog-v1/v2,
//     sunra/higgsfield/openbot account producers) is out: model
//     resolution falls back to the built-in model table only, which
//     is what Bun does when no live catalog entry fits. A model id
//     that only exists in a live catalog therefore answers
//     unavailable here until that satellite lands its seam.
//   - Picture cropping to a custom size (Bun sizePicture) rides
//     the media generator seam; the specs here only describe it.

// WorkflowModelStepPrompt ports modelStepPrompt: system, prompt
// and a "--- input ---" block joined with blank lines, dropping
// pieces that trim to empty (the input block keys on the raw
// input being non-empty, as in Bun).
func WorkflowModelStepPrompt(system, prompt, input string) string {
	parts := []string{strings.TrimSpace(system), strings.TrimSpace(prompt)}
	if input != "" {
		parts = append(parts, "--- input ---\n"+input)
	}
	return wfJoinNonEmpty(parts)
}

// WorkflowConditionPrompt ports conditionPrompt: the judge
// instruction, the rule (defaulting to "The input is not empty."),
// and the input block ("(empty)" when the raw input is empty).
func WorkflowConditionPrompt(rule, input string) string {
	condition := strings.TrimSpace(rule)
	if condition == "" {
		condition = "The input is not empty."
	}
	text := input
	if text == "" {
		text = "(empty)"
	}
	return strings.Join([]string{
		"You judge one condition of a workflow. Read the input, then answer with one English word: yes or no. Answer in English also when the condition or the input uses another language.",
		"Condition: " + condition,
		"--- input ---\n" + text,
	}, "\n\n")
}

// WorkflowConditionAnswer ports conditionAnswer: the first ASCII
// word of the trimmed reply decides ("yes"/"true" -> yes,
// "no"/"false" -> no); anything else is unclear.
func WorkflowConditionAnswer(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	index := 0
	for index < len(trimmed) {
		character := trimmed[index]
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') {
			break
		}
		index++
	}
	end := index
	for end < len(trimmed) {
		character := trimmed[end]
		if !((character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z')) {
			break
		}
		end++
	}
	switch strings.ToLower(trimmed[index:end]) {
	case "yes", "true":
		return "yes", true
	case "no", "false":
		return "no", true
	}
	return "", false
}

func wfJoinNonEmpty(parts []string) string {
	kept := parts[:0]
	for _, part := range parts {
		if part != "" {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, "\n\n")
}

// WorkflowResultText ports routine-results resultText.
func WorkflowResultText(name, answer string) string {
	return "**" + name + "**\n\n" + answer
}

// --- media models and specs -----------------------------------------------

// WorkflowMediaKind values (Bun WorkflowMediaKind).
const (
	WorkflowMediaKindImage = "image"
	WorkflowMediaKindVideo = "video"
)

// Media providers that pay with credits (Bun paysWithCredits).
var workflowCreditMediaProviders = map[string]bool{
	"sunra": true, "higgsfield": true, "openbot": true,
}

// WorkflowPaysWithCredits reports whether a media provider burns
// credits (and so rides Bun's credit semaphore).
func WorkflowPaysWithCredits(provider string) bool {
	return workflowCreditMediaProviders[provider]
}

// WorkflowMediaOptionInfo is one catalog model option.
type WorkflowMediaOptionInfo struct {
	Name    string
	Kind    string // switch | choice
	Default string
	Values  []string
}

// WorkflowMediaOptionValue is one chosen option value.
type WorkflowMediaOptionValue struct {
	Name  string
	Value string
}

// WorkflowMediaSize is a custom pixel size.
type WorkflowMediaSize struct {
	Width  int
	Height int
}

// WorkflowMediaSpecs ports WorkflowMediaSpecs.
type WorkflowMediaSpecs struct {
	Aspect      string
	Duration    float64
	Resolution  *string
	Transparent bool
	Size        *WorkflowMediaSize
	Options     []WorkflowMediaOptionValue
}

// WorkflowMediaModelInfo carries the fields of a catalog/built-in
// media model the specs resolution reads.
type WorkflowMediaModelInfo struct {
	ID              string
	Provider        string
	ProviderModel   string
	Name            string
	Maker           string
	Kinds           []string
	Voices          bool
	Transparent     bool
	Aspects         []string
	Durations       []float64
	DefaultDuration *float64
	Resolutions     []string
	Options         []WorkflowMediaOptionInfo
}

var (
	workflowImageAspectsDefault     = []string{"1:1", "4:3", "16:9", "9:16", "4:5", "5:4"}
	workflowVideoAspectsDefault     = []string{"1:1", "4:3", "16:9", "9:16"}
	workflowVideoDurationsDefault   = []float64{6, 10}
	workflowVideoResolutionsDefault = []string{"480p", "720p"}
	workflowVideoVoices             = map[string]bool{"ara": true, "eve": true, "leo": true, "rex": true}
)

// WorkflowBuiltinMediaModels ports WORKFLOW_MEDIA_MODELS. It
// returns a defensive copy; callers may not mutate the table.
func WorkflowBuiltinMediaModels() []WorkflowMediaModelInfo {
	sunraImageResolutions := []string{"1K", "2K", "4K"}
	sunraVideoResolutions := []string{"720p", "1080p"}
	higgsfieldDurations := []float64{5, 10, 15}
	models := []WorkflowMediaModelInfo{
		{ID: "gpt-image", Provider: "codex", Name: "GPT Image", Maker: "OpenAI", Kinds: []string{"image"}, Transparent: true},
		{ID: "grok-imagine", Provider: "grok", Name: "Grok Imagine", Maker: "xAI", Kinds: []string{"image", "video"}, Voices: true, Transparent: true},
		{ID: "sunra-nano-banana-pro", Provider: "sunra", ProviderModel: "nano-banana-pro", Name: "Nano Banana Pro", Maker: "Google", Kinds: []string{"image"}, Resolutions: append([]string{}, sunraImageResolutions...)},
		{ID: "sunra-gpt-image-2", Provider: "sunra", ProviderModel: "gpt-image-2", Name: "GPT Image 2", Maker: "OpenAI", Kinds: []string{"image"}, Resolutions: append([]string{}, sunraImageResolutions...)},
		{ID: "sunra-seedream-5-pro", Provider: "sunra", ProviderModel: "seedream-5-pro", Name: "Seedream 5.0 Pro", Maker: "ByteDance", Kinds: []string{"image"}, Resolutions: []string{"2K", "1K"}},
		{ID: "sunra-flux-3-image", Provider: "sunra", ProviderModel: "flux-3-image", Name: "FLUX 3", Maker: "Black Forest Labs", Kinds: []string{"image"}, Resolutions: append([]string{}, sunraImageResolutions...)},
		{ID: "sunra-seedance-2.0", Provider: "sunra", ProviderModel: "seedance-2.0", Name: "Seedance 2.0", Maker: "ByteDance", Kinds: []string{"video"}, Durations: []float64{5, 10, 15}, Resolutions: append([]string{}, sunraVideoResolutions...)},
		{ID: "sunra-kling-v4", Provider: "sunra", ProviderModel: "kling-v4", Name: "Kling 4.0", Maker: "Kuaishou", Kinds: []string{"video"}, Aspects: []string{"1:1", "16:9", "9:16"}, Durations: []float64{5, 10, 15}, Resolutions: append([]string{}, sunraVideoResolutions...)},
		{ID: "sunra-veo-3.1", Provider: "sunra", ProviderModel: "veo-3.1", Name: "Veo 3.1", Maker: "Google", Kinds: []string{"video"}, Aspects: []string{"16:9", "9:16"}, Durations: []float64{4, 6, 8}, Resolutions: append([]string{}, sunraVideoResolutions...)},
		{ID: "higgsfield-gpt_image_2_6", Provider: "higgsfield", ProviderModel: "gpt_image_2_6", Name: "GPT Image 2.6", Maker: "OpenAI", Kinds: []string{"image"}, Transparent: true, Resolutions: []string{"1K", "2K", "4K"}},
		{ID: "higgsfield-nano_banana_pro", Provider: "higgsfield", ProviderModel: "nano_banana_pro", Name: "Nano Banana Pro", Maker: "Google", Kinds: []string{"image"}, Resolutions: []string{"1K", "2K", "4K"}},
		{ID: "higgsfield-seedream_v5_pro", Provider: "higgsfield", ProviderModel: "seedream_v5_pro", Name: "Seedream 5.0 Pro", Maker: "ByteDance", Kinds: []string{"image"}, Transparent: true, Resolutions: []string{"2K", "1K"}},
		{ID: "higgsfield-flux_3_image", Provider: "higgsfield", ProviderModel: "flux_3_image", Name: "FLUX 3", Maker: "Black Forest Labs", Kinds: []string{"image"}, Resolutions: []string{"1K", "2K", "4K"}},
		{ID: "higgsfield-seedance_2_0", Provider: "higgsfield", ProviderModel: "seedance_2_0", Name: "Seedance 2.0", Maker: "ByteDance", Kinds: []string{"video"}, Durations: append([]float64{}, higgsfieldDurations...), Resolutions: []string{"720p", "1080p"}},
		{ID: "higgsfield-kling4_0", Provider: "higgsfield", ProviderModel: "kling4_0", Name: "Kling 4.0", Maker: "Kuaishou", Kinds: []string{"video"}, Durations: append([]float64{}, higgsfieldDurations...), Resolutions: []string{"720p", "1080p"}},
		{ID: "higgsfield-wan2_7", Provider: "higgsfield", ProviderModel: "wan2_7", Name: "Wan 2.7", Maker: "Alibaba", Kinds: []string{"video"}, Durations: append([]float64{}, higgsfieldDurations...), Resolutions: []string{"720p", "1080p"}},
	}
	return models
}

// WorkflowMediaKindOf ports workflowMediaKind.
func WorkflowMediaKindOf(fields map[string]any) string {
	if wfFieldTextValue(fields, "media") == WorkflowMediaKindVideo {
		return WorkflowMediaKindVideo
	}
	return WorkflowMediaKindImage
}

// WorkflowMediaModelOf ports workflowMediaModel against an
// optional live catalog (pass nil to resolve built-ins only). As
// in Bun, the catalog is consulted only when the node names a
// model id; without one the first built-in model of the kind wins.
func WorkflowMediaModelOf(fields map[string]any, catalog []WorkflowMediaModelInfo) *WorkflowMediaModelInfo {
	kind := WorkflowMediaKindOf(fields)
	id := wfFieldTextValue(fields, "model")
	fits := func(model WorkflowMediaModelInfo) bool {
		return (id == "" || model.ID == id) && wfStringSliceHas(model.Kinds, kind)
	}
	find := func(models []WorkflowMediaModelInfo) *WorkflowMediaModelInfo {
		for i := range models {
			if fits(models[i]) {
				model := models[i]
				return &model
			}
		}
		return nil
	}
	if id != "" {
		// A named model wins over the kind filter: naming a video
		// model in an image step still resolves that model (the
		// id is the user's explicit choice).
		byID := func(models []WorkflowMediaModelInfo) *WorkflowMediaModelInfo {
			for i := range models {
				if models[i].ID == id {
					model := models[i]
					return &model
				}
			}
			return nil
		}
		if model := find(catalog); model != nil {
			return model
		}
		if model := byID(catalog); model != nil {
			return model
		}
		if model := find(WorkflowBuiltinMediaModels()); model != nil {
			return model
		}
		return byID(WorkflowBuiltinMediaModels())
	}
	return find(WorkflowBuiltinMediaModels())
}

// WorkflowMediaSpecsOf ports workflowMediaSpecs.
func WorkflowMediaSpecsOf(fields map[string]any, kind string, model *WorkflowMediaModelInfo) WorkflowMediaSpecs {
	aspects := workflowMediaAspectsOf(kind, model)
	size := workflowMediaSizeOf(fields, kind)
	aspect := ""
	if size != nil {
		aspect = wfNearestAspect(aspects, *size)
	} else {
		aspect = "1:1"
		if len(aspects) > 0 {
			aspect = aspects[0]
		}
		if wanted := wfFieldTextValue(fields, "aspect"); wanted != "" {
			for _, candidate := range aspects {
				if candidate == wanted {
					aspect = candidate
					break
				}
			}
		}
	}
	durations := workflowVideoDurationsDefault
	if model != nil && len(model.Durations) > 0 {
		durations = model.Durations
	}
	asked := durations[0]
	if value, ok := wfFieldNumberValue(fields, "duration"); ok {
		asked = value
	} else if model != nil && model.DefaultDuration != nil {
		asked = *model.DefaultDuration
	}
	duration := durations[0]
	for _, candidate := range durations[1:] {
		if math.Abs(candidate-asked) < math.Abs(duration-asked) {
			duration = candidate
		}
	}
	resolutions := workflowMediaResolutionsOf(kind, model)
	resolution := wfMediaResolution(fields, resolutions, size)
	transparent := kind == WorkflowMediaKindImage && model != nil && model.Transparent &&
		wfFieldTextValue(fields, "background") == "transparent"
	return WorkflowMediaSpecs{
		Aspect:      aspect,
		Duration:    duration,
		Resolution:  resolution,
		Transparent: transparent,
		Size:        size,
		Options:     workflowMediaOptionsOf(fields, model),
	}
}

func workflowMediaAspectsOf(kind string, model *WorkflowMediaModelInfo) []string {
	if model != nil && len(model.Aspects) > 0 {
		return model.Aspects
	}
	if kind == WorkflowMediaKindVideo {
		return workflowVideoAspectsDefault
	}
	return workflowImageAspectsDefault
}

func workflowMediaResolutionsOf(kind string, model *WorkflowMediaModelInfo) []string {
	if model != nil && len(model.Resolutions) > 0 {
		return model.Resolutions
	}
	if kind == WorkflowMediaKindVideo {
		return workflowVideoResolutionsDefault
	}
	return nil
}

func wfMediaResolution(fields map[string]any, resolutions []string, size *WorkflowMediaSize) *string {
	if size != nil {
		return wfResolutionForSize(resolutions, *size)
	}
	preferred := wfFieldTextValue(fields, "resolution")
	if preferred == "" {
		preferred = "720p"
	}
	preferred = strings.ToLower(preferred)
	for i, candidate := range resolutions {
		if strings.ToLower(candidate) == preferred {
			return &resolutions[i]
		}
	}
	if len(resolutions) > 0 {
		return &resolutions[0]
	}
	return nil
}

var workflowResolutionPixelsRe = regexp.MustCompile(`^(\d+)K$`)

func wfResolutionForSize(resolutions []string, size WorkflowMediaSize) *string {
	type sized struct {
		value  string
		pixels float64
	}
	candidates := []sized{}
	for _, resolution := range resolutions {
		if match := workflowResolutionPixelsRe.FindStringSubmatch(resolution); match != nil {
			number, err := strconv.ParseFloat(match[1], 64)
			if err == nil {
				candidates = append(candidates, sized{value: resolution, pixels: number * 1024})
			}
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].pixels < candidates[j].pixels })
	longest := float64(size.Width)
	if float64(size.Height) > longest {
		longest = float64(size.Height)
	}
	for i := range candidates {
		if candidates[i].pixels >= longest {
			return &candidates[i].value
		}
	}
	return &candidates[len(candidates)-1].value
}

func wfNearestAspect(aspects []string, size WorkflowMediaSize) string {
	wanted := math.Log(float64(size.Width) / float64(size.Height))
	best := "1:1"
	if len(aspects) > 0 {
		best = aspects[0]
	}
	bestDistance := math.Inf(1)
	for _, aspect := range aspects {
		width, height := 1.0, 1.0
		parts := strings.Split(aspect, ":")
		if len(parts) > 0 {
			if parsed, err := strconv.ParseFloat(parts[0], 64); err == nil {
				width = parsed
			}
		}
		if len(parts) > 1 {
			if parsed, err := strconv.ParseFloat(parts[1], 64); err == nil {
				height = parsed
			}
		}
		distance := math.Abs(math.Log(width/height) - wanted)
		if distance < bestDistance {
			bestDistance = distance
			best = aspect
		}
	}
	return best
}

// workflowMediaSizeOf ports workflowMediaSize: image kind, the
// custom aspect, and integer sides within [64, 4096].
func workflowMediaSizeOf(fields map[string]any, kind string) *WorkflowMediaSize {
	if kind != WorkflowMediaKindImage || wfFieldTextValue(fields, "aspect") != "custom" {
		return nil
	}
	width, widthOK := wfFieldNumberValue(fields, "width")
	height, heightOK := wfFieldNumberValue(fields, "height")
	if !wfIsMediaSide(width, widthOK) || !wfIsMediaSide(height, heightOK) {
		return nil
	}
	size := WorkflowMediaSize{Width: int(width), Height: int(height)}
	return &size
}

func wfIsMediaSide(value float64, present bool) bool {
	return present && value == math.Trunc(value) && value >= 64 && value <= 4096
}

func workflowMediaOptionsOf(fields map[string]any, model *WorkflowMediaModelInfo) []WorkflowMediaOptionValue {
	if model == nil || len(model.Options) == 0 {
		return nil
	}
	raw := wfFieldTextValue(fields, "options")
	if raw == "" {
		return nil
	}
	var chosen map[string]any
	if err := json.Unmarshal([]byte(raw), &chosen); err != nil || chosen == nil {
		return nil
	}
	options := []WorkflowMediaOptionValue{}
	for _, option := range model.Options {
		value, ok := chosen[option.Name].(string)
		if !ok {
			continue
		}
		if wfStringSliceHas(option.Values, value) {
			options = append(options, WorkflowMediaOptionValue{Name: option.Name, Value: value})
		}
	}
	return options
}

// WorkflowMediaStepPrompt ports mediaStepPrompt.
func WorkflowMediaStepPrompt(fields map[string]any, kind, input string, specs WorkflowMediaSpecs, provider string) string {
	ask := ""
	switch {
	case provider == "sunra" || provider == "higgsfield" || provider == "openbot":
		ask = ""
	case kind == WorkflowMediaKindVideo:
		resolution := "720p"
		if specs.Resolution != nil {
			resolution = *specs.Resolution
		}
		ask = fmt.Sprintf("Make one video of %s seconds at %s, aspect ratio %s.",
			wfJSNumberString(specs.Duration), resolution, specs.Aspect)
	default:
		parts := []string{fmt.Sprintf("Make one image, aspect ratio %s.", specs.Aspect)}
		if specs.Transparent {
			switch provider {
			case "codex":
				parts = append(parts, "Give it a transparent background: a cut-out PNG with clear pixels around the subject.")
			case "grok":
				parts = append(parts, "Put the subject on one flat, solid background colour, with no shadow, floor, gradient or texture, and keep a margin around the subject. Use pure green #00FF00, or pure magenta #FF00FF when the subject is green. Do not use that colour in the subject.")
			}
		}
		ask = strings.Join(parts, " ")
	}
	description := strings.TrimSpace(wfFieldTextValue(fields, "prompt"))
	fallback := ""
	if ask == "" && description == "" && input == "" {
		fallback = fmt.Sprintf("Make one %s from the input pictures.", kind)
	}
	parts := []string{ask, description}
	if input != "" {
		parts = append(parts, "--- input ---\n"+input)
	}
	parts = append(parts, fallback)
	return wfJoinNonEmpty(parts)
}

// WorkflowMediaAccount ports mediaAccount ("default" reads as no
// account, DEFAULT_PROVIDER_ACCOUNT_ID).
func WorkflowMediaAccount(fields map[string]any) *string {
	account := wfFieldTextValue(fields, "account")
	if account == "" || account == "default" {
		return nil
	}
	return &account
}

// WorkflowMediaVoice ports mediaVoice.
func WorkflowMediaVoice(fields map[string]any, kind string, model *WorkflowMediaModelInfo) *string {
	if kind != WorkflowMediaKindVideo || model == nil || !model.Voices {
		return nil
	}
	voice := wfFieldTextValue(fields, "voice")
	if !workflowVideoVoices[voice] {
		return nil
	}
	return &voice
}

// wfFieldTextValue reads one string workflow field (values are
// string | number | boolean per the graph codec; numbers here are
// float64 after decoding).
func wfFieldTextValue(fields map[string]any, name string) string {
	if value, ok := fields[name].(string); ok {
		return value
	}
	return ""
}

// wfFieldNumberValue reads one numeric workflow field.
func wfFieldNumberValue(fields map[string]any, name string) (float64, bool) {
	if fields == nil {
		return 0, false
	}
	if value, ok := wfToFloat64(fields[name]); ok {
		return value, true
	}
	return 0, false
}
