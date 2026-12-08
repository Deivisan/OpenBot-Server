package voicecheck

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/voice"
)

// silentWav builds a valid 16 kHz mono PCM WAV of digital silence
// (0.25 s), the same fixture voice-check.ts uses.
func silentWav() []byte {
	const (
		sampleRate     = 16000
		seconds        = 0.25
		headerBytes    = 44
		bytesPerSample = 2
	)
	samples := int(float64(sampleRate) * seconds)
	dataBytes := samples * bytesPerSample
	wav := make([]byte, headerBytes+dataBytes)
	copy(wav[0:], "RIFF")
	putU32LE(wav[4:], uint32(36+dataBytes))
	copy(wav[8:], "WAVE")
	copy(wav[12:], "fmt ")
	putU32LE(wav[16:], 16)
	putU16LE(wav[20:], 1)
	putU16LE(wav[22:], 1)
	putU32LE(wav[24:], sampleRate)
	putU32LE(wav[28:], sampleRate*bytesPerSample)
	putU16LE(wav[32:], bytesPerSample)
	putU16LE(wav[34:], 16)
	copy(wav[36:], "data")
	putU32LE(wav[40:], uint32(dataBytes))
	return wav
}

func putU32LE(b []byte, v uint32) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
}

func putU16LE(b []byte, v uint16) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
}

func asVoiceError(t *testing.T, err error) *voice.Error {
	t.Helper()
	var ve *voice.Error
	if !errors.As(err, &ve) {
		t.Fatalf("expected *voice.Error, got %T (%v)", err, err)
	}
	return ve
}

func checkVoiceError(t *testing.T, err error, code string, status int) {
	t.Helper()
	ve := asVoiceError(t, err)
	if ve.Code != code || ve.Status != status {
		t.Errorf("error = %v (code %q status %d), want code %q status %d", err, ve.Code, ve.Status, code, status)
	}
}

func TestCheckNoModelNotSetUp(t *testing.T) {
	// No model configured: the honest not-set-up refusal, never a 500.
	svc, err := voice.NewService(voice.ServiceConfig{UserData: t.TempDir()}, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	st := svc.Status()
	if st.Phase != voice.PhaseMissing {
		t.Errorf("Status phase = %q, want missing", st.Phase)
	}
	if _, err := svc.Transcribe(context.Background(), silentWav()); err == nil {
		t.Errorf("Transcribe with no model succeeded, want an error")
	} else {
		checkVoiceError(t, err, "not-set-up", 409)
	}
}

func TestCheckLocalModelRuntimeUnavailable(t *testing.T) {
	// Every local model refuses with the named runtime error: the Go
	// host ships no sherpa-onnx addon.
	for _, modelID := range []string{
		"parakeet-tdt-0.6b-v3", "parakeet-unified-en-0.6b", "bark-3.0-plus",
		"whisper-turbo", "cohere-transcribe-03-2026", "parakeet-ultra",
		"qwen3-asr-0.6b", "sense-voice-small", "zipformer-thai",
	} {
		t.Run(modelID, func(t *testing.T) {
			svc, err := voice.NewService(voice.ServiceConfig{UserData: t.TempDir(), ModelID: modelID}, nil)
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}
			st := svc.Status()
			if st.Phase != voice.PhaseError {
				t.Errorf("Status phase = %q, want error", st.Phase)
			}
			if st.Message == nil || *st.Message == "" {
				t.Errorf("Status message empty, want the runtime-unavailable reason")
			}
			if _, err := svc.Transcribe(context.Background(), silentWav()); err == nil {
				t.Errorf("Transcribe with local model succeeded, want an error")
			} else {
				checkVoiceError(t, err, "runtime-unavailable", 409)
			}
		})
	}
}

func TestCheckUnknownModelUnavailable(t *testing.T) {
	svc, err := voice.NewService(voice.ServiceConfig{UserData: t.TempDir(), ModelID: "no-such-model"}, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	st := svc.Status()
	if st.Phase != voice.PhaseError {
		t.Errorf("Status phase = %q, want error", st.Phase)
	}
	if _, err := svc.Transcribe(context.Background(), silentWav()); err == nil {
		t.Errorf("Transcribe with an unknown model succeeded, want an error")
	} else {
		checkVoiceError(t, err, "model-unavailable", 409)
	}
}

func TestCheckGroqWithoutKey(t *testing.T) {
	// A Groq model selected with no key provisioned: the service names
	// the missing Groq key (cloud path honest without provisioning).
	for _, modelID := range []string{voice.ModelGroqWhisperLargeV3Turbo, voice.ModelGroqWhisperLargeV3} {
		t.Run(modelID, func(t *testing.T) {
			svc, err := voice.NewService(voice.ServiceConfig{UserData: t.TempDir(), ModelID: modelID}, nil)
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}
			st := svc.Status()
			if st.Phase != voice.PhaseReady {
				t.Errorf("Status phase = %q, want ready (cloud, no download)", st.Phase)
			}
			if st.Progress == nil || *st.Progress != 100 {
				t.Errorf("Status progress = %v, want 100", st.Progress)
			}
			_, err = svc.Transcribe(context.Background(), silentWav())
			if err == nil {
				t.Fatalf("Transcribe with no Groq key succeeded, want an error")
			}
			ve := asVoiceError(t, err)
			if ve.Code != "key-required" || ve.Status != 409 {
				t.Errorf("error = %v (code %q status %d), want key-required/409", err, ve.Code, ve.Status)
			}
			if !containsFold(ve.Message, "groq") {
				t.Errorf("error message = %q, want it to name groq", ve.Message)
			}
		})
	}
}

func TestCheckModelIDs(t *testing.T) {
	if !voice.IsGroqModelID(voice.ModelGroqWhisperLargeV3Turbo) || !voice.IsGroqModelID(voice.ModelGroqWhisperLargeV3) {
		t.Errorf("IsGroqModelID false for a Groq model")
	}
	if voice.IsGroqModelID("whisper-turbo") || voice.IsGroqModelID("") {
		t.Errorf("IsGroqModelID true for a non-Groq model")
	}
	for _, id := range []string{"whisper-turbo", "parakeet-tdt-0.6b-v3", "sense-voice-small"} {
		if !voice.IsLocalModelID(id) {
			t.Errorf("IsLocalModelID(%q) = false, want true", id)
		}
	}
	if voice.IsLocalModelID(voice.ModelGroqWhisperLargeV3Turbo) {
		t.Errorf("IsLocalModelID true for a Groq model")
	}
}

func containsFold(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
}
