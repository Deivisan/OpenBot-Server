package voice

// Voice model IDs, mirroring the fork's contracts (pin e65d5921e7):
// Groq cloud models in src/main/voice-transcription-service.ts
// (GROQ_MODELS) and local sherpa-onnx models in
// packages/contracts/src/speech-models.ts (VOICE_MODELS).

// Groq cloud transcription models (batch, OpenAI-compatible endpoint).
const (
	// ModelGroqWhisperLargeV3Turbo is groq-whisper-large-v3-turbo.
	ModelGroqWhisperLargeV3Turbo = "groq-whisper-large-v3-turbo"
	// ModelGroqWhisperLargeV3 is groq-whisper-large-v3.
	ModelGroqWhisperLargeV3 = "groq-whisper-large-v3"
)

// groqAPIModel maps a Groq voice model ID to the model name the Groq
// API expects (GROQ_MODELS in voice-transcription-service.ts).
var groqAPIModel = map[string]string{
	ModelGroqWhisperLargeV3Turbo: "whisper-large-v3-turbo",
	ModelGroqWhisperLargeV3:      "whisper-large-v3",
}

// IsGroqModelID reports whether id is a Groq cloud transcription model.
func IsGroqModelID(id string) bool {
	_, ok := groqAPIModel[id]
	return ok
}

// Local sherpa-onnx models (MODEL_ENGINES in
// voice-transcription-service.ts). The Go host ships no sherpa-onnx
// addon, so these are never runnable here — they exist so Status and
// Transcribe can refuse them with the named runtime-unavailable error
// instead of an unknown-model error.
var localModels = map[string]string{
	"parakeet-tdt-0.6b-v3":      "nemo-transducer",
	"parakeet-unified-en-0.6b":  "nemo-transducer",
	"bark-3.0-plus":             "nemo-transducer",
	"whisper-turbo":             "whisper",
	"cohere-transcribe-03-2026": "cohere-transcribe",
	"parakeet-ultra":            "nemo-transducer",
	"qwen3-asr-0.6b":            "qwen3-asr",
	"sense-voice-small":         "sense-voice",
	"zipformer-thai":            "zipformer-transducer",
}

// IsLocalModelID reports whether id is a local sherpa-onnx model.
func IsLocalModelID(id string) bool {
	_, ok := localModels[id]
	return ok
}

// ModelPhase is a voice model status phase, mirroring VoiceModelStatus
// in src/main/voice-model-service.ts.
type ModelPhase string

const (
	// PhaseMissing is no model configured / model files absent.
	PhaseMissing ModelPhase = "missing"
	// PhaseDownloading is a model download in progress. The Go host has
	// no model downloader, so this phase is never produced here; it is
	// kept for parity with the Bun status shape.
	PhaseDownloading ModelPhase = "downloading"
	// PhaseReady is the model usable for transcription.
	PhaseReady ModelPhase = "ready"
	// PhaseError is the model unusable, with Message saying why.
	PhaseError ModelPhase = "error"
)

// ModelStatus is the status of the selected transcription model.
type ModelStatus struct {
	ModelID  string
	Phase    ModelPhase
	Progress *int // 0-100 while downloading/ready; nil when unknown.
	Message  *string
}

// readyProgress is the progress value of a ready model.
func readyProgress() *int {
	p := 100
	return &p
}

// statusMessage is a small helper for an error status message.
func statusMessage(msg string) *string { return &msg }
