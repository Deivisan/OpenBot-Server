package voice

import (
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Speech settings and model IDs, mirroring the fork's contracts (pin
// e65d5921e7): packages/contracts/src/ipc-voice.ts (SPEECH_MODEL_ID,
// CLOUD_SPEECH_MODEL_IDS, SPEECH_VOICES, SPEECH_LANGUAGES,
// SPEECH_SPEEDS, SpeechSettings, DEFAULT_SPEECH_SETTINGS,
// SPEECH_LIMITS) and src/main/speech-preference-store.ts (the
// speech-preference.json file under userData, version 1).

// SpeechModelLocal is the local sherpa-onnx speech model
// (SPEECH_MODEL_ID, "supertonic-3"). The Go host ships no addon, so
// it is never runnable here — Speak refuses it with the named
// runtime-unavailable error, the same honest answer the Bun host
// gives without the addon.
const SpeechModelLocal = "supertonic-3"

// cloudSpeechModels maps a cloud speech model ID to its provider
// (CLOUD_SPEECH_MODELS in ipc-voice.ts). The xAI provider path
// (api.x.ai/v1/tts) is not ported in Go (same gap as the TTS adapter
// in speech.go), so xai-tts is known but unusable: Speak refuses it
// with model-unavailable.
var cloudSpeechModels = map[string]string{
	"elevenlabs-flash-v2.5":      "elevenlabs",
	"elevenlabs-multilingual-v2": "elevenlabs",
	"elevenlabs-v4-turbo":        "elevenlabs",
	"elevenlabs-v4":              "elevenlabs",
	"elevenlabs-v3":              "elevenlabs",
	"xai-tts":                    "xai",
}

// IsSpeechModelID reports whether id is a known speech model ID
// (local or cloud), mirroring isSpeechModelId.
func IsSpeechModelID(id string) bool {
	if id == SpeechModelLocal {
		return true
	}
	_, ok := cloudSpeechModels[id]
	return ok
}

// CloudSpeechProvider returns the provider of a cloud speech model
// ("elevenlabs" or "xai"), or "" when id is not a cloud model.
func CloudSpeechProvider(id string) string {
	return cloudSpeechModels[id]
}

// IsCloudSpeechModelID reports whether id is a cloud speech model.
func IsCloudSpeechModelID(id string) bool {
	_, ok := cloudSpeechModels[id]
	return ok
}

// speechVoices are the spoken voices (SPEECH_VOICES in ipc-voice.ts):
// F1..F5 female, M1..M5 male. A spoken voice is a gender + an index
// into that gender's provider voice list (voiceForGender in
// voice-speech-service.ts).
var speechVoices = map[string]bool{
	"F1": true, "F2": true, "F3": true, "F4": true, "F5": true,
	"M1": true, "M2": true, "M3": true, "M4": true, "M5": true,
}

// IsSpeechVoice reports whether voice is a spoken voice ID (F1..F5,
// M1..M5), mirroring isSpeechVoice.
func IsSpeechVoice(voice string) bool {
	return speechVoices[voice]
}

// speechVoiceGender returns the gender of a spoken voice ("female" for
// F*, "male" for M*), mirroring speechVoiceGender in
// ipc-agent-voices.ts.
func speechVoiceGender(voice string) string {
	if strings.HasPrefix(voice, "F") {
		return "female"
	}
	return "male"
}

// elevenLabsVoicesByGender are the ElevenLabs TTS voices per gender
// (ELEVENLABS_VOICES_BY_GENDER in voice-speech-service.ts).
var elevenLabsVoicesByGender = map[string][]string{
	"female": {"alice", "jessica", "sarah"},
	"male":   {"chris", "eric", "george"},
}

// ElevenLabsVoiceForSpokenVoice resolves a spoken voice (F1..M5, or ""
// for the configured default) to the ElevenLabs voice name, mirroring
// voiceForGender: choices[(index-1) % len(choices)], so F4 wraps back
// to alice and M5 to eric. An unknown voice resolves to the first
// female voice; callers validate with IsSpeechVoice first.
func ElevenLabsVoiceForSpokenVoice(voice string) string {
	if voice == "" {
		return elevenLabsVoicesByGender["female"][0]
	}
	choices := elevenLabsVoicesByGender[speechVoiceGender(voice)]
	index := 0
	if len(voice) == 2 && voice[1] >= '1' && voice[1] <= '9' {
		index = int(voice[1]-'1') % len(choices)
	}
	return choices[index]
}

// speechLanguages are the TTS languages (SPEECH_LANGUAGES in
// ipc-voice.ts).
var speechLanguages = map[string]bool{
	"ar": true, "bg": true, "cs": true, "da": true, "de": true,
	"el": true, "en": true, "es": true, "et": true, "fi": true,
	"fr": true, "hi": true, "hr": true, "hu": true, "id": true,
	"it": true, "ja": true, "ko": true, "lt": true, "lv": true,
	"nl": true, "pl": true, "pt": true, "ro": true, "ru": true,
	"sk": true, "sl": true, "sv": true, "tr": true, "uk": true,
	"vi": true,
}

// IsSpeechLanguage reports whether language is a TTS language code,
// mirroring isSpeechLanguage.
func IsSpeechLanguage(language string) bool {
	return speechLanguages[language]
}

// MaxSpeechTextLength is the longest speakable text in UTF-16 units
// (SPEECH_LIMITS.maximumTextLength in ipc-voice.ts; the wire limit
// unit is UTF-16, like every other string limit on the wire).
const MaxSpeechTextLength = 1000

// utf16Len counts UTF-16 code units, the unit the wire limits use.
func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

// SpeechSettings is the speech preference set, mirroring
// SpeechSettings in ipc-voice.ts. CodexLiveVoice is "" for null
// (live voice is a separate lane, Server #23, and is not consumed
// here).
type SpeechSettings struct {
	ReadReplies     bool
	ModelID         string
	Voice           string
	ElevenLabsVoice string
	XAIVoice        string
	Speed           float64
	CodexLive       bool
	CodexLiveVoice  string
	TurnPauseMs     int
}

// DefaultSpeechSettings returns the contract defaults
// (DEFAULT_SPEECH_SETTINGS in ipc-voice.ts).
func DefaultSpeechSettings() SpeechSettings {
	return SpeechSettings{
		ReadReplies:     false,
		ModelID:         SpeechModelLocal,
		Voice:           "F1",
		ElevenLabsVoice: "alice",
		XAIVoice:        "eve",
		Speed:           1,
		CodexLive:       false,
		CodexLiveVoice:  "",
		TurnPauseMs:     1500,
	}
}

// speechSpeeds are the valid playback speeds (SPEECH_SPEEDS).
var speechSpeeds = map[float64]bool{0.75: true, 1: true, 1.25: true, 1.5: true, 2: true}

// speechTurnPauses are the valid turn pauses in ms (VOICE_TURN_PAUSES).
var speechTurnPauses = map[int]bool{1500: true, 2000: true, 3000: true, 5000: true}

// xaiSpeechVoices are the xAI TTS voices (XAI_SPEECH_VOICES).
var xaiSpeechVoices = map[string]bool{
	"eve": true, "ara": true, "leo": true, "rex": true, "sal": true,
}

// SpeechPreferenceFile is the speech preference file under userData
// (speech-preference.json, see application-services.ts:4719).
const SpeechPreferenceFile = "speech-preference.json"

// speechPreferenceFile is the on-disk shape of the preference file:
// {version: 1, ...settings}.
type speechPreferenceFile struct {
	Version         int     `json:"version"`
	ReadReplies     bool    `json:"readReplies"`
	ModelID         string  `json:"modelId"`
	Voice           string  `json:"voice"`
	ElevenLabsVoice string  `json:"elevenLabsVoice"`
	XAIVoice        string  `json:"xaiVoice"`
	Speed           float64 `json:"speed"`
	CodexLive       bool    `json:"codexLive"`
	CodexLiveVoice  *string `json:"codexLiveVoice"`
	TurnPauseMs     int     `json:"turnPauseMs"`
}

// LoadSpeechSettings reads the speech preferences from userData,
// mirroring SpeechPreferenceStore.load: a missing or corrupt file
// reads as the defaults, and each field falls back to its default
// when invalid — except voice, whose invalid value rejects the whole
// file (the Bun loader requires isSpeechVoice(parsed.voice) before
// accepting anything).
func LoadSpeechSettings(userData string) SpeechSettings {
	def := DefaultSpeechSettings()
	var raw speechPreferenceFile
	if err := store.ReadJSON(filepath.Join(userData, SpeechPreferenceFile), &raw); err != nil {
		return def
	}
	if raw.Version != 1 || !IsSpeechVoice(raw.Voice) {
		return def
	}
	out := SpeechSettings{
		ReadReplies: raw.ReadReplies,
		Voice:       raw.Voice,
		CodexLive:   raw.CodexLive,
	}
	if IsSpeechModelID(raw.ModelID) {
		out.ModelID = raw.ModelID
	} else {
		out.ModelID = def.ModelID
	}
	if _, ok := elevenLabsVoices[raw.ElevenLabsVoice]; ok {
		out.ElevenLabsVoice = raw.ElevenLabsVoice
	} else {
		out.ElevenLabsVoice = def.ElevenLabsVoice
	}
	if xaiSpeechVoices[raw.XAIVoice] {
		out.XAIVoice = raw.XAIVoice
	} else {
		out.XAIVoice = def.XAIVoice
	}
	if speechSpeeds[raw.Speed] {
		out.Speed = raw.Speed
	} else {
		out.Speed = def.Speed
	}
	if raw.CodexLiveVoice != nil && isCodexLiveVoice(*raw.CodexLiveVoice) {
		out.CodexLiveVoice = *raw.CodexLiveVoice
	}
	if speechTurnPauses[raw.TurnPauseMs] {
		out.TurnPauseMs = raw.TurnPauseMs
	} else {
		out.TurnPauseMs = def.TurnPauseMs
	}
	return out
}

// codexLiveVoices are the Codex live voices (CODEX_LIVE_VOICES in
// ipc-voice.ts). Live voice is a separate lane (Server #23); the list
// lives here only so the preference file round-trips the field
// without inventing a value.
var codexLiveVoices = map[string]bool{
	"juniper": true, "maple": true, "spruce": true, "ember": true,
	"vale": true, "breeze": true, "arbor": true, "sol": true,
	"cove": true, "aube": true, "bubbie": true, "haetsal": true,
	"hanul": true, "himari": true, "leher": true, "miko": true,
	"neer": true, "porto": true, "rindo": true, "rio": true,
	"rivage": true, "selva": true, "sonna": true, "tinta": true,
	"viola": true,
}

// isCodexLiveVoice reports whether voice is a Codex live voice.
func isCodexLiveVoice(voice string) bool {
	return codexLiveVoices[voice]
}

// SaveSpeechSettings persists the speech preferences to userData,
// mirroring SpeechPreferenceStore.set: the file is {version: 1,
// ...settings}, written atomically with mode 0600. Invalid fields
// are normalized to their defaults before writing, the same fallback
// LoadSpeechSettings applies on read.
func SaveSpeechSettings(userData string, settings SpeechSettings) error {
	def := DefaultSpeechSettings()
	if !IsSpeechModelID(settings.ModelID) {
		settings.ModelID = def.ModelID
	}
	if !IsSpeechVoice(settings.Voice) {
		settings.Voice = def.Voice
	}
	if _, ok := elevenLabsVoices[settings.ElevenLabsVoice]; !ok {
		settings.ElevenLabsVoice = def.ElevenLabsVoice
	}
	if !xaiSpeechVoices[settings.XAIVoice] {
		settings.XAIVoice = def.XAIVoice
	}
	if !speechSpeeds[settings.Speed] {
		settings.Speed = def.Speed
	}
	if settings.CodexLiveVoice != "" && !isCodexLiveVoice(settings.CodexLiveVoice) {
		settings.CodexLiveVoice = ""
	}
	if !speechTurnPauses[settings.TurnPauseMs] {
		settings.TurnPauseMs = def.TurnPauseMs
	}
	var liveVoice *string
	if settings.CodexLiveVoice != "" {
		v := settings.CodexLiveVoice
		liveVoice = &v
	}
	raw := speechPreferenceFile{
		Version:         1,
		ReadReplies:     settings.ReadReplies,
		ModelID:         settings.ModelID,
		Voice:           settings.Voice,
		ElevenLabsVoice: settings.ElevenLabsVoice,
		XAIVoice:        settings.XAIVoice,
		Speed:           settings.Speed,
		CodexLive:       settings.CodexLive,
		CodexLiveVoice:  liveVoice,
		TurnPauseMs:     settings.TurnPauseMs,
	}
	if err := os.MkdirAll(userData, 0700); err != nil {
		return err
	}
	return store.WriteJSONAtomic(filepath.Join(userData, SpeechPreferenceFile), raw, 0600)
}
