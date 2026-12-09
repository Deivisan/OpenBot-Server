package voicecheck

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/voice"
)

// stubStore is a minimal teamapi.Store for the speech check: the
// speech route never touches the store, so every method answers its
// zero value. It exists only so the check can dispatch through the
// REAL Router, like the Bun voice-check dispatches through the real
// TeamApiServer.
type stubStore struct{}

func (stubStore) ListAgents(context.Context) ([]json.RawMessage, error) { return nil, nil }
func (stubStore) Agent(context.Context, string) (json.RawMessage, bool, error) {
	return nil, false, nil
}
func (stubStore) AgentModel(context.Context, string) (string, error) { return "", nil }
func (stubStore) ListTasks(context.Context, string) ([]teamapi.Task, error) {
	return nil, nil
}
func (stubStore) RequireAgent(context.Context, string) (string, error) { return "", nil }
func (stubStore) ResolveTaskThread(context.Context, string, string) (string, error) {
	return "", nil
}
func (stubStore) CanonicalTaskID(context.Context, string, string) (string, error) {
	return "", nil
}
func (stubStore) ThreadMeta(context.Context, string, string) (uint64, *string, error) {
	return 0, nil, nil
}
func (stubStore) TaskRow(context.Context, string, string) (teamapi.Task, error) {
	return teamapi.Task{}, nil
}
func (stubStore) MessageRow(context.Context, string, string) (*teamapi.MessageRow, error) {
	return nil, nil
}
func (stubStore) ListMessages(context.Context, string, *teamapi.OrderKey, int) ([]teamapi.MessageRow, error) {
	return nil, nil
}
func (stubStore) ListMessagesFrom(context.Context, string, *teamapi.OrderKey, int) ([]teamapi.MessageRow, error) {
	return nil, nil
}
func (stubStore) ReadState(context.Context, string, string) (teamapi.ReadState, error) {
	return teamapi.ReadState{}, nil
}
func (stubStore) ListReadStates(context.Context, string) ([]teamapi.ReadState, error) {
	return nil, nil
}
func (stubStore) MarkRead(context.Context, string, string, string) (teamapi.ReadState, error) {
	return teamapi.ReadState{}, nil
}
func (stubStore) RenameThread(context.Context, string, string, string) error { return nil }
func (stubStore) DeleteThread(context.Context, string, string) error         { return nil }
func (stubStore) CloseTask(context.Context, string, string) error            { return nil }
func (stubStore) ReopenTask(context.Context, string, string) error           { return nil }
func (stubStore) SearchMessages(context.Context, string, *string, int, int) (int, []teamapi.SearchHit, error) {
	return 0, nil, nil
}
func (stubStore) ListPins(context.Context, string) ([]teamapi.Pin, error) { return nil, nil }
func (stubStore) SetPin(context.Context, string, string, string, bool) error {
	return nil
}

// dispatchSpeech posts a body to POST /v1/voice/speak on router.
func dispatchSpeech(t *testing.T, router *teamapi.Router, body string) teamapi.Result {
	t.Helper()
	return router.Dispatch(context.Background(), "POST", "/v1/voice/speak", json.RawMessage(body))
}

// routeErrorCode extracts the error code from a dispatched Result body.
func routeErrorCode(t *testing.T, result teamapi.Result) string {
	t.Helper()
	raw, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("body %s is not an error frame: %v", raw, err)
	}
	return decoded.Error.Code
}

func TestCheckSpeechRouteUnattached(t *testing.T) {
	// No producer attached: the route answers the honest 400 and
	// the compatibility answer announces no speech capability.
	router := teamapi.NewRouter(stubStore{}, "test")
	result := dispatchSpeech(t, router, `{"text":"hi","language":"en"}`)
	if result.Status != 400 || routeErrorCode(t, result) != "unsupported" {
		t.Errorf("unattached speak = (%d, %v), want 400 unsupported", result.Status, result.Body)
	}
	for _, cap := range router.Capabilities() {
		if strings.Contains(cap, "speech") || strings.Contains(cap, "voice") {
			t.Errorf("capabilities announce %q, want no speech capability", cap)
		}
	}
	if err := router.Validate(); err != nil {
		t.Errorf("Validate() = %v", err)
	}
}

func TestCheckSpeechRouteLocalRuntimeUnavailable(t *testing.T) {
	// The real SpeechService behind the real Router, default local
	// model, no runtime: the named 409 refusal, never a bare 500.
	userData := t.TempDir()
	svc, err := voice.NewSpeechService(userData, nil)
	if err != nil {
		t.Fatalf("NewSpeechService: %v", err)
	}
	router := teamapi.NewRouter(stubStore{}, "test")
	router.WithSpeech(svc)
	result := dispatchSpeech(t, router, `{"text":"hello","language":"en"}`)
	if result.Status != 409 || routeErrorCode(t, result) != "runtime-unavailable" {
		t.Errorf("local speak = (%d, %v), want 409 runtime-unavailable", result.Status, result.Body)
	}
	// Still nothing announced: the route is served but the contract
	// has no speech capability to announce.
	for _, cap := range router.Capabilities() {
		if strings.Contains(cap, "speech") || strings.Contains(cap, "voice") {
			t.Errorf("capabilities announce %q, want no speech capability", cap)
		}
	}
	if err := router.Validate(); err != nil {
		t.Errorf("Validate() = %v", err)
	}
}

func TestCheckSpeechRouteCloudWithoutKey(t *testing.T) {
	// Cloud model selected, no key provisioned: the service fails
	// naming the missing ElevenLabs key, through the route.
	userData := t.TempDir()
	settings := voice.DefaultSpeechSettings()
	settings.ModelID = "elevenlabs-v3"
	if err := voice.SaveSpeechSettings(userData, settings); err != nil {
		t.Fatalf("SaveSpeechSettings: %v", err)
	}
	svc, err := voice.NewSpeechService(userData, nil)
	if err != nil {
		t.Fatalf("NewSpeechService: %v", err)
	}
	router := teamapi.NewRouter(stubStore{}, "test")
	router.WithSpeech(svc)
	result := dispatchSpeech(t, router, `{"text":"hello","language":"en"}`)
	if result.Status != 409 || routeErrorCode(t, result) != "key-required" {
		t.Errorf("cloud without key = (%d, %v), want 409 key-required", result.Status, result.Body)
	}
}

func TestCheckSpeechRouteCloudSuccess(t *testing.T) {
	// Cloud model + key + mocked ElevenLabs endpoint: the route
	// answers 200 with base64 PCM at 24 kHz, and the mock saw the
	// right model, voice and language.
	userData := t.TempDir()
	settings := voice.DefaultSpeechSettings()
	settings.ModelID = "elevenlabs-flash-v2.5"
	settings.Voice = "F2" // default voice when the request omits one
	if err := voice.SaveSpeechSettings(userData, settings); err != nil {
		t.Fatalf("SaveSpeechSettings: %v", err)
	}
	if err := voice.SaveKey(userData, voice.ElevenLabsKeyFile, "test-eleven-key"); err != nil {
		t.Fatalf("SaveKey: %v", err)
	}
	pcm := make([]byte, 4800)
	for i := range pcm {
		pcm[i] = byte(i % 251)
	}
	mock := newSpeechMock(t, "pcm", http.StatusOK, pcm)
	svc, err := voice.NewSpeechService(userData, &rewriteTransport{target: mock.server.URL})
	if err != nil {
		t.Fatalf("NewSpeechService: %v", err)
	}
	router := teamapi.NewRouter(stubStore{}, "test")
	router.WithSpeech(svc)
	result := dispatchSpeech(t, router, `{"text":"olá","language":"pt"}`)
	if result.Status != 200 {
		t.Fatalf("cloud speak = (%d, %v), want 200", result.Status, result.Body)
	}
	raw, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		PCM        string `json:"pcm"`
		SampleRate int    `json:"sampleRate"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	got, err := base64.StdEncoding.DecodeString(decoded.PCM)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(pcm) || decoded.SampleRate != 24000 {
		t.Errorf("answer = %d bytes @ %d Hz, want %d bytes @ 24000 Hz", len(got), decoded.SampleRate, len(pcm))
	}
	// F2 -> jessica, flash model, pt language.
	if !strings.Contains(mock.lastURL, "cgSgspJ2msm6clMCkdW9") {
		t.Errorf("url = %s, want jessica voice id", mock.lastURL)
	}
	if mock.lastReq["model_id"] != "eleven_flash_v2_5" {
		t.Errorf("model_id = %v", mock.lastReq["model_id"])
	}
	if mock.lastReq["language_code"] != "pt" {
		t.Errorf("language_code = %v", mock.lastReq["language_code"])
	}
}

func TestCheckSpeechSettingsRoundTrip(t *testing.T) {
	// Settings persist through speech-preference.json and a fresh
	// service over the same userData loads the saved model back.
	userData := t.TempDir()
	svc, err := voice.NewSpeechService(userData, nil)
	if err != nil {
		t.Fatalf("NewSpeechService: %v", err)
	}
	next := voice.DefaultSpeechSettings()
	next.ModelID = "elevenlabs-v4"
	next.Voice = "M1"
	saved, err := svc.SetSettings(next)
	if err != nil {
		t.Fatalf("SetSettings: %v", err)
	}
	if saved != next {
		t.Errorf("saved = %+v, want %+v", saved, next)
	}
	fresh, err := voice.NewSpeechService(userData, nil)
	if err != nil {
		t.Fatalf("NewSpeechService fresh: %v", err)
	}
	if got := fresh.Settings(); got != next {
		t.Errorf("fresh settings = %+v, want %+v", got, next)
	}
	// The fresh service speaks with the saved cloud model: without
	// a key it refuses key-required (not the default local model).
	_, err = fresh.Speak(context.Background(), voice.SpeechInput{Text: "hi", Language: voice.SpeechLanguage("en")})
	checkVoiceError(t, err, "key-required", 409)
}
