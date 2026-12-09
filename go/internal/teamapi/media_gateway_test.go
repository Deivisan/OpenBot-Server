package teamapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// Hermetic coverage for the HTTP media gateway adapter (lane
// media_gateway): an httptest fake gateway on loopback, a real
// files.Store under t.TempDir(), zero external network, zero real
// media, zero real userData, zero real secrets (the "token" is a
// test literal never logged). Reuses media_tail /
// workflow_media_final helpers from sibling test files (same
// package): mediaTailStore, mediaTailAnnounced,
// workflowMediaFinalCountingClips.

// --- fake gateway -----------------------------------------------------------

type mediaGatewayFake struct {
	mu sync.Mutex

	healthStatus int
	healthBody   string

	generateStatus int
	generateBody   string
	generateDelay  time.Duration

	healthCalls   int
	generateCalls int
	lastAuth      string
	lastReq       mediaGatewayRequest
	lastRaw       []byte
}

func (f *mediaGatewayFake) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.healthCalls++
		status, body := f.healthStatus, f.healthBody
		f.mu.Unlock()
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	mux.HandleFunc("/v1/generate", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.generateCalls++
		f.lastAuth = r.Header.Get("Authorization")
		f.lastRaw = raw
		var decoded mediaGatewayRequest
		_ = json.Unmarshal(raw, &decoded)
		f.lastReq = decoded
		status, body, delay := f.generateStatus, f.generateBody, f.generateDelay
		f.mu.Unlock()
		if delay > 0 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(delay):
			}
		}
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	return mux
}

func (f *mediaGatewayFake) snapshot() (mediaGatewayRequest, string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastReq, f.lastAuth, f.generateCalls
}

// --- helpers ------------------------------------------------------------------

func mediaGatewayNewFake(t *testing.T, fake *mediaGatewayFake) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	return srv
}

func mediaGatewayStageInput(t *testing.T, store *files.Store, name, mime string, payload []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "input-"+name)
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	summary, fault := store.SaveAttachment(files.Staged{Path: path, Name: name, Mime: mime, Size: uint64(len(payload))}, name, mime)
	if fault != nil {
		t.Fatalf("SaveAttachment fault: %+v", fault)
	}
	id, _ := summary["id"].(string)
	if id == "" {
		t.Fatalf("SaveAttachment without id: %v", summary)
	}
	return id
}

func mediaGatewayContentBody(payload []byte, mime string) string {
	return fmt.Sprintf(`{"content_base64":%q,"mime":%q,"name":"out.png"}`,
		base64.StdEncoding.EncodeToString(payload), mime)
}

func mediaGatewayEnv(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

// --- env config ---------------------------------------------------------------

func TestMediaGatewayFromEnvParsing(t *testing.T) {
	// Unset URL: silently not configured (nil, nil).
	gw, err := MediaGatewayFromEnv(mediaGatewayEnv(map[string]string{}), nil)
	if err != nil || gw != nil {
		t.Fatalf("unset env = (%v, %v), want (nil, nil)", gw, err)
	}
	// Full valid env: features from the support declaration.
	gw, err = MediaGatewayFromEnv(mediaGatewayEnv(map[string]string{
		MediaGatewayEnvURL:        "https://gateway.example.test",
		MediaGatewayEnvToken:      "test-token-not-real",
		MediaGatewayEnvModelImage: "img-model",
		MediaGatewayEnvSupport:    "account, clips,size,transparent,video",
		MediaGatewayEnvTimeout:    "45s",
	}), files.New(t.TempDir()))
	if err != nil || gw == nil {
		t.Fatalf("valid env = (%v, %v)", gw, err)
	}
	features := gw.MediaTailFeatures()
	if features != (MediaTailFeatures{Account: true, Clips: true, Size: true, Transparent: true, Video: true}) {
		t.Fatalf("env features = %+v, want all true", features)
	}
	if gw.cfg.Timeout != 45*time.Second {
		t.Fatalf("timeout = %v, want 45s", gw.cfg.Timeout)
	}
	if gw.cfg.Files == nil {
		t.Fatal("env constructor must wire the files store")
	}
	// Malformed configurations are constructor errors.
	bad := []map[string]string{
		{MediaGatewayEnvURL: "https://user:pass@gateway.example.test"},
		{MediaGatewayEnvURL: "ftp://gateway.example.test"},
		{MediaGatewayEnvURL: "https://gateway.example.test", MediaGatewayEnvTimeout: "soon"},
		{MediaGatewayEnvURL: "https://gateway.example.test", MediaGatewayEnvSupport: "account,teleport"},
	}
	for i, values := range bad {
		if _, err := MediaGatewayFromEnv(mediaGatewayEnv(values), nil); !errors.Is(err, ErrMediaGatewayNotConfigured) {
			t.Fatalf("bad env %d: err = %v, want ErrMediaGatewayNotConfigured", i, err)
		}
	}
	// Empty URL through the struct constructor is the same sentinel.
	if _, err := NewMediaGateway(MediaGatewayConfig{}); !errors.Is(err, ErrMediaGatewayNotConfigured) {
		t.Fatalf("empty config err = %v", err)
	}
	var nilGateway *MediaGateway
	if _, err := nilGateway.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{Kind: "image", Model: "m", Prompt: "p"}); !errors.Is(err, ErrMediaGatewayNotConfigured) {
		t.Fatalf("nil gateway generate err = %v", err)
	}
	if nilGateway.MediaTailFeatures() != (MediaTailFeatures{}) || nilGateway.Producer(nil) != nil {
		t.Fatal("nil gateway must report no features and no producer")
	}
}

// --- health -------------------------------------------------------------------

func TestMediaGatewayHealthGate(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		wantErrIs error
	}{
		{name: "ok json", status: 200, body: `{"status":"ok"}`},
		{name: "empty 200", status: 200, body: ""},
		{name: "plain text 200", status: 200, body: "OK"},
		{name: "down json", status: 200, body: `{"status":"down"}`, wantErrIs: ErrMediaGatewayUnavailable},
		{name: "server error", status: 500, body: `{"status":"ok"}`, wantErrIs: ErrMediaGatewayUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &mediaGatewayFake{healthStatus: tc.status, healthBody: tc.body}
			srv := mediaGatewayNewFake(t, fake)
			gw, err := NewMediaGateway(MediaGatewayConfig{BaseURL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			err = gw.Health(context.Background())
			if tc.wantErrIs == nil {
				if err != nil {
					t.Fatalf("Health = %v, want nil", err)
				}
			} else if !errors.Is(err, tc.wantErrIs) {
				t.Fatalf("Health = %v, want %v", err, tc.wantErrIs)
			}
		})
	}
	// Cancelled context surfaces immediately.
	fake := &mediaGatewayFake{}
	srv := mediaGatewayNewFake(t, fake)
	gw, _ := NewMediaGateway(MediaGatewayConfig{BaseURL: srv.URL})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := gw.Health(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Health = %v, want context.Canceled", err)
	}
	var nilGateway *MediaGateway
	if err := nilGateway.Health(context.Background()); !errors.Is(err, ErrMediaGatewayNotConfigured) {
		t.Fatalf("nil gateway Health = %v", err)
	}
}

// --- generate: happy paths ------------------------------------------------------

func TestMediaGatewayGeneratePersistsContent(t *testing.T) {
	payload := []byte("fake-png-bytes-from-gateway")
	fake := &mediaGatewayFake{generateBody: mediaGatewayContentBody(payload, "image/png")}
	srv := mediaGatewayNewFake(t, fake)
	store := files.New(t.TempDir())
	gw, err := NewMediaGateway(MediaGatewayConfig{
		BaseURL: srv.URL,
		Token:   "test-token-not-real",
		Files:   store,
	})
	if err != nil {
		t.Fatal(err)
	}
	account := "svc-account-1"
	size := WorkflowMediaSize{Width: 1024, Height: 768}
	resolution := "2K"
	id, err := gw.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
		JobID:    "job-1",
		Kind:     WorkflowMediaKindImage,
		Model:    "req-model",
		Provider: "sunra",
		Account:  &account,
		Prompt:   "waves at dawn",
		Specs: WorkflowMediaSpecs{
			Aspect:      "4:3",
			Transparent: true,
			Resolution:  &resolution,
			Size:        &size,
		},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if id == "" {
		t.Fatal("Generate returned empty id")
	}
	staged, ok := store.Attachment(id)
	if !ok {
		t.Fatalf("persisted attachment %q not resolvable", id)
	}
	got, err := os.ReadFile(staged.Path)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("persisted bytes = %q (err %v), want gateway payload", got, err)
	}
	req, auth, calls := fake.snapshot()
	if calls != 1 {
		t.Fatalf("gateway calls = %d, want 1", calls)
	}
	if auth != "Bearer test-token-not-real" {
		t.Fatalf("auth header = %q", auth)
	}
	if req.JobID != "job-1" || req.Kind != "image" || req.Model != "req-model" || req.Provider != "sunra" {
		t.Fatalf("forwarded request = %+v", req)
	}
	if req.Account == nil || *req.Account != "svc-account-1" {
		t.Fatalf("account not forwarded: %+v", req.Account)
	}
	if req.Specs.Size == nil || req.Specs.Size.Width != 1024 || req.Specs.Size.Height != 768 {
		t.Fatalf("size not forwarded: %+v", req.Specs.Size)
	}
	if !req.Specs.Transparent || req.Specs.Resolution == nil || *req.Specs.Resolution != "2K" {
		t.Fatalf("specs not forwarded: %+v", req.Specs)
	}
	if strings.Contains(fmt.Sprint(req), "test-token") {
		t.Fatal("token leaked into the request record")
	}
}

func TestMediaGatewayGenerateAttachmentIDAndValidation(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		status int
		wantID string
		errIs  error
	}{
		{name: "attachment id", body: `{"attachment_id":"att-gw-1"}`, wantID: "att-gw-1"},
		{name: "both fields", body: `{"attachment_id":"att-1","content_base64":"aGk="}`, errIs: ErrMediaGatewayInvalidResponse},
		{name: "neither field", body: `{}`, errIs: ErrMediaGatewayInvalidResponse},
		{name: "bad base64", body: `{"content_base64":"!!!not-base64!!!"}`, errIs: ErrMediaGatewayInvalidResponse},
		{name: "empty content", body: `{"content_base64":""}`, errIs: ErrMediaGatewayInvalidResponse},
		{name: "malformed json", body: `{oops`, errIs: ErrMediaGatewayInvalidResponse},
		{name: "pathy id", body: `{"attachment_id":"../escape"}`, errIs: ErrMediaGatewayInvalidResponse},
		{name: "server error hides body", body: `{"error":"SECRET-MARKER"}`, status: 502, errIs: ErrMediaGatewayUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &mediaGatewayFake{generateBody: tc.body, generateStatus: tc.status}
			srv := mediaGatewayNewFake(t, fake)
			gw, err := NewMediaGateway(MediaGatewayConfig{BaseURL: srv.URL, Files: files.New(t.TempDir())})
			if err != nil {
				t.Fatal(err)
			}
			id, err := gw.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
				Kind: WorkflowMediaKindImage, Model: "m", Prompt: "p",
			})
			if tc.errIs != nil {
				if !errors.Is(err, tc.errIs) {
					t.Fatalf("err = %v, want %v", err, tc.errIs)
				}
				if strings.Contains(err.Error(), "SECRET-MARKER") {
					t.Fatalf("gateway error body leaked into error: %v", err)
				}
				return
			}
			if err != nil || id != tc.wantID {
				t.Fatalf("id/err = %q/%v, want %q/nil", id, err, tc.wantID)
			}
		})
	}
	// content_base64 without a files store cannot persist: honest error.
	fake := &mediaGatewayFake{generateBody: mediaGatewayContentBody([]byte("bytes"), "image/png")}
	srv := mediaGatewayNewFake(t, fake)
	gw, _ := NewMediaGateway(MediaGatewayConfig{BaseURL: srv.URL})
	if _, err := gw.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
		Kind: WorkflowMediaKindImage, Model: "m", Prompt: "p",
	}); !errors.Is(err, ErrMediaGatewayNotConfigured) {
		t.Fatalf("no-store content err = %v, want ErrMediaGatewayNotConfigured", err)
	}
}

// --- generate: inputs, local validation, timeouts -------------------------------

func TestMediaGatewayGenerateInputsAndValidation(t *testing.T) {
	inputBytes := []byte("input-picture-bytes")
	fake := &mediaGatewayFake{generateBody: `{"attachment_id":"att-out"}`}
	srv := mediaGatewayNewFake(t, fake)
	store := files.New(t.TempDir())
	inputID := mediaGatewayStageInput(t, store, "in.png", "image/png", inputBytes)
	gw, err := NewMediaGateway(MediaGatewayConfig{BaseURL: srv.URL, Files: store})
	if err != nil {
		t.Fatal(err)
	}
	id, err := gw.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
		Kind:   WorkflowMediaKindVideo,
		Model:  "vid-model",
		Prompt: "animate this",
		Images: []WorkflowMediaImage{{Role: "first", AttachmentID: inputID}},
	})
	if err != nil || id != "att-out" {
		t.Fatalf("generate with input = %q/%v", id, err)
	}
	req, _, _ := fake.snapshot()
	if len(req.Images) != 1 || req.Images[0].Role != "first" || req.Images[0].AttachmentID != inputID {
		t.Fatalf("forwarded images = %+v", req.Images)
	}
	decoded, err := base64.StdEncoding.DecodeString(req.Images[0].DataBase64)
	if err != nil || string(decoded) != string(inputBytes) {
		t.Fatalf("inlined bytes = %q (err %v)", decoded, err)
	}
	if req.Images[0].Mime != "image/png" {
		t.Fatalf("inlined mime = %q", req.Images[0].Mime)
	}

	// Unknown attachment: fails before any gateway call.
	_, _, callsBefore := fake.snapshot()
	if _, err := gw.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
		Kind: WorkflowMediaKindImage, Model: "m", Prompt: "p",
		Images: []WorkflowMediaImage{{Role: "reference", AttachmentID: "00000000-0000-0000-0000-000000000000"}},
	}); err == nil {
		t.Fatal("unknown input attachment must fail")
	}
	if _, _, callsAfter := fake.snapshot(); callsAfter != callsBefore {
		t.Fatalf("gateway called for unknown input: %d -> %d", callsBefore, callsAfter)
	}
	// Images without a files store: honest local failure.
	gwNoStore, _ := NewMediaGateway(MediaGatewayConfig{BaseURL: srv.URL})
	if _, err := gwNoStore.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
		Kind: WorkflowMediaKindImage, Model: "m", Prompt: "p",
		Images: []WorkflowMediaImage{{Role: "first", AttachmentID: inputID}},
	}); !errors.Is(err, ErrMediaGatewayNotConfigured) {
		t.Fatalf("no-store images err = %v", err)
	}
	// Local validation: too many images, empty prompt, missing model, bad kind.
	many := make([]WorkflowMediaImage, mediaGatewayMaxImages+1)
	for i := range many {
		many[i] = WorkflowMediaImage{Role: "reference", AttachmentID: inputID}
	}
	if _, err := gw.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
		Kind: WorkflowMediaKindImage, Model: "m", Prompt: "p", Images: many,
	}); err == nil {
		t.Fatal("too many images must fail")
	}
	if _, err := gw.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
		Kind: WorkflowMediaKindImage, Model: "m",
	}); err == nil {
		t.Fatal("empty prompt without images must fail")
	}
	if _, err := gw.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
		Kind: WorkflowMediaKindImage, Prompt: "p",
	}); !errors.Is(err, ErrMediaGatewayNotConfigured) {
		t.Fatalf("missing model err = %v", err)
	}
	if _, err := gw.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
		Kind: "audio", Model: "m", Prompt: "p",
	}); err == nil {
		t.Fatal("unsupported kind must fail")
	}
	// Model fallback from config covers a model-less request.
	gwFallback, _ := NewMediaGateway(MediaGatewayConfig{BaseURL: srv.URL, Files: store, ModelImage: "fallback-model"})
	if _, err := gwFallback.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
		Kind: WorkflowMediaKindImage, Prompt: "p",
	}); err != nil {
		t.Fatalf("fallback model generate: %v", err)
	}
	req, _, _ = fake.snapshot()
	if req.Model != "fallback-model" {
		t.Fatalf("fallback model not used: %q", req.Model)
	}
}

func TestMediaGatewayTimeoutAndCancel(t *testing.T) {
	fake := &mediaGatewayFake{generateBody: `{"attachment_id":"att-late"}`, generateDelay: 2 * time.Second}
	srv := mediaGatewayNewFake(t, fake)
	gw, _ := NewMediaGateway(MediaGatewayConfig{BaseURL: srv.URL, Timeout: 30 * time.Millisecond})
	start := time.Now()
	_, err := gw.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
		Kind: WorkflowMediaKindImage, Model: "m", Prompt: "p",
	})
	if err == nil {
		t.Fatal("slow gateway must fail on the configured timeout")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("timeout took %v, want prompt failure", elapsed)
	}
	// Caller cancellation mid-flight surfaces as the ctx error.
	gwSlow, _ := NewMediaGateway(MediaGatewayConfig{BaseURL: srv.URL, Timeout: 10 * time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	if _, err := gwSlow.GenerateWorkflowMedia(ctx, WorkflowMediaRequest{
		Kind: WorkflowMediaKindImage, Model: "m", Prompt: "p",
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled generate err = %v, want context.Canceled", err)
	}
}

// --- facts ----------------------------------------------------------------------

func TestMediaGatewayFactsStore(t *testing.T) {
	facts := NewMediaGatewayFacts()
	prompt := "ocean"
	info := RoutExtVideoGenerationInfo{Prompt: &prompt, AspectRatio: "landscape"}
	if !facts.RecordVideoGenerationFact("msg-1", info) {
		t.Fatal("valid fact must record")
	}
	if facts.RecordVideoGenerationFact("msg-2", RoutExtVideoGenerationInfo{AspectRatio: "wide"}) {
		t.Fatal("invalid aspect must not record")
	}
	if facts.RecordVideoGenerationFact("", info) {
		t.Fatal("empty id must not record")
	}
	got, found, err := facts.MediaTailVideoGenerationFact(context.Background(), "msg-1")
	if err != nil || !found || got.AspectRatio != "landscape" || got.Prompt == nil || *got.Prompt != "ocean" {
		t.Fatalf("lookup = %+v/%v/%v", got, found, err)
	}
	if _, found, _ := facts.MediaTailVideoGenerationFact(context.Background(), "msg-2"); found {
		t.Fatal("refused fact must not be found")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := facts.MediaTailVideoGenerationFact(ctx, "msg-1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled lookup err = %v", err)
	}
}

func TestMediaGatewayRecordsVideoFactOnGenerate(t *testing.T) {
	fake := &mediaGatewayFake{generateBody: `{"attachment_id":"att-vid"}`}
	srv := mediaGatewayNewFake(t, fake)
	facts := NewMediaGatewayFacts()
	gw, _ := NewMediaGateway(MediaGatewayConfig{
		BaseURL: srv.URL, Files: files.New(t.TempDir()), Facts: facts, SupportVideo: true,
	})
	resolution := "720p"
	id, err := gw.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
		JobID:  "job-vid",
		Kind:   WorkflowMediaKindVideo,
		Model:  "vid",
		Prompt: "waves",
		Specs:  WorkflowMediaSpecs{Aspect: "16:9", Duration: 6, Resolution: &resolution},
	})
	if err != nil || id != "att-vid" {
		t.Fatalf("video generate = %q/%v", id, err)
	}
	info, found, err := facts.MediaTailVideoGenerationFact(context.Background(), "job-vid")
	if err != nil || !found {
		t.Fatalf("recorded fact lookup = %+v/%v/%v", info, found, err)
	}
	if info.AspectRatio != "landscape" || info.Prompt == nil || *info.Prompt != "waves" ||
		info.DurationSeconds == nil || *info.DurationSeconds != 6 ||
		info.Resolution == nil || *info.Resolution != "720p" {
		t.Fatalf("recorded fact = %+v", info)
	}
	// Image generations record nothing.
	if _, err := gw.GenerateWorkflowMedia(context.Background(), WorkflowMediaRequest{
		JobID: "job-img", Kind: WorkflowMediaKindImage, Model: "img", Prompt: "still",
		Specs: WorkflowMediaSpecs{Aspect: "1:1"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := facts.MediaTailVideoGenerationFact(context.Background(), "job-img"); found {
		t.Fatal("image generation must not record a video fact")
	}
}

// --- producer bundle + attach ---------------------------------------------------

func TestMediaGatewayProducerMasking(t *testing.T) {
	// No support declared: plain generation, zero features, and
	// no SizePicture laundering a size claim.
	gw, _ := NewMediaGateway(MediaGatewayConfig{BaseURL: "https://gateway.example.test"})
	producer := gw.Producer(&workflowMediaFinalCountingClips{})
	if producer == nil || !producer.Available() {
		t.Fatalf("producer = %+v", producer)
	}
	if producer.SizePicture != nil {
		t.Fatal("SizePicture wired without declared size support")
	}
	gen := producer.Generator()
	if gen == nil {
		t.Fatal("producer with Generate must yield a generator")
	}
	features, reporting := MediaTailFeaturesOf(gen)
	if !reporting || features != (MediaTailFeatures{}) {
		t.Fatalf("undeclared support features = %+v (reporting %v), want zero", features, reporting)
	}
	// Full support: everything wired except clips without a source.
	gwFull, _ := NewMediaGateway(MediaGatewayConfig{
		BaseURL:        "https://gateway.example.test",
		SupportAccount: true, SupportClips: true, SupportSize: true,
		SupportTransparent: true, SupportVideo: true,
	})
	producerFull := gwFull.Producer(nil)
	if producerFull.ClipInputs != nil {
		t.Fatal("nil clip source must stay nil in the bundle")
	}
	if producerFull.SizePicture == nil {
		t.Fatal("declared size support must wire SizePicture")
	}
	if producerFull.VideoFacts == nil {
		t.Fatal("video facts store must be wired")
	}
	// SizePicture: identity for a real id, errors otherwise.
	id, err := gwFull.SizePicture(context.Background(), "att-1", WorkflowMediaSize{Width: 10, Height: 10})
	if err != nil || id != "att-1" {
		t.Fatalf("SizePicture = %q/%v", id, err)
	}
	if _, err := gwFull.SizePicture(context.Background(), " ", WorkflowMediaSize{}); !errors.Is(err, ErrMediaGatewayNoAttachment) {
		t.Fatalf("empty SizePicture err = %v", err)
	}
}

// --- attach ---------------------------------------------------------------------

func TestMediaGatewayAttachAnnouncesOnlyWhenHealthy(t *testing.T) {
	allCaps := []string{
		MediaTailAccountCapability, MediaTailClipsCapability, MediaTailSizeCapability,
		MediaTailTransparentCapability, MediaTailVideoGenerationCapability,
	}
	newRouter := func(t *testing.T) (*Router, Store) {
		t.Helper()
		store := mediaTailStore()
		router := NewRouter(store, "test")
		router.WithRoutExt(store, RoutExtDeps{})
		router.WithWfMediaCapabilities(WfMediaDeps{})
		return router, store
	}
	fullSupport := func(cfg *MediaGatewayConfig) {
		cfg.SupportAccount = true
		cfg.SupportClips = true
		cfg.SupportSize = true
		cfg.SupportTransparent = true
		cfg.SupportVideo = true
	}

	t.Run("healthy gateway announces all five", func(t *testing.T) {
		fake := &mediaGatewayFake{healthBody: `{"status":"ok"}`}
		srv := mediaGatewayNewFake(t, fake)
		cfg := MediaGatewayConfig{BaseURL: srv.URL}
		fullSupport(&cfg)
		gw, err := NewMediaGateway(cfg)
		if err != nil {
			t.Fatal(err)
		}
		router, store := newRouter(t)
		announced, producer := router.WithMediaGatewayCapabilities(
			context.Background(), store, gw, &workflowMediaFinalCountingClips{})
		if producer == nil {
			t.Fatal("healthy gateway must yield a producer for the runner")
		}
		if len(announced) != 5 {
			t.Fatalf("announced = %v, want 5", announced)
		}
		for _, name := range allCaps {
			if !mediaTailAnnounced(router, name) {
				t.Fatalf("%s not announced in manifest", name)
			}
		}
		if mediaTailAnnounced(router, MediaTailMediaApprovalChoiceCapability) {
			t.Fatal("media-approval-choice must stay unannounced (no registry lane)")
		}
		if err := router.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})

	t.Run("unhealthy gateway announces nothing", func(t *testing.T) {
		fake := &mediaGatewayFake{healthStatus: 503, healthBody: `{"status":"down"}`}
		srv := mediaGatewayNewFake(t, fake)
		cfg := MediaGatewayConfig{BaseURL: srv.URL}
		fullSupport(&cfg)
		gw, _ := NewMediaGateway(cfg)
		router, store := newRouter(t)
		announced, producer := router.WithMediaGatewayCapabilities(
			context.Background(), store, gw, &workflowMediaFinalCountingClips{})
		if producer != nil || len(announced) != 0 {
			t.Fatalf("unhealthy = producer %v announced %v, want nil/[]", producer != nil, announced)
		}
		for _, name := range allCaps {
			if mediaTailAnnounced(router, name) {
				t.Fatalf("%s announced behind an unhealthy gateway", name)
			}
		}
	})

	t.Run("no gateway announces nothing", func(t *testing.T) {
		router, store := newRouter(t)
		announced, producer := router.WithMediaGatewayCapabilities(context.Background(), store, nil, nil)
		if producer != nil || len(announced) != 0 {
			t.Fatalf("nil gateway = producer %v announced %v", producer != nil, announced)
		}
	})

	t.Run("support gates each marker", func(t *testing.T) {
		fake := &mediaGatewayFake{healthBody: `{"status":"ok"}`}
		srv := mediaGatewayNewFake(t, fake)
		gw, _ := NewMediaGateway(MediaGatewayConfig{BaseURL: srv.URL, SupportSize: true})
		router, store := newRouter(t)
		_, producer := router.WithMediaGatewayCapabilities(
			context.Background(), store, gw, &workflowMediaFinalCountingClips{})
		if producer == nil {
			t.Fatal("healthy gateway must yield a producer")
		}
		if !mediaTailAnnounced(router, MediaTailSizeCapability) {
			t.Fatal("declared size must announce")
		}
		for _, name := range []string{
			MediaTailAccountCapability, MediaTailClipsCapability,
			MediaTailTransparentCapability, MediaTailVideoGenerationCapability,
		} {
			if mediaTailAnnounced(router, name) {
				t.Fatalf("%s announced without declared support", name)
			}
		}
	})

	t.Run("clips needs the clip source", func(t *testing.T) {
		fake := &mediaGatewayFake{healthBody: `{"status":"ok"}`}
		srv := mediaGatewayNewFake(t, fake)
		cfg := MediaGatewayConfig{BaseURL: srv.URL}
		fullSupport(&cfg)
		gw, _ := NewMediaGateway(cfg)
		router, store := newRouter(t)
		router.WithMediaGatewayCapabilities(context.Background(), store, gw, nil)
		if mediaTailAnnounced(router, MediaTailClipsCapability) {
			t.Fatal("clips announced without a clip source")
		}
		if !mediaTailAnnounced(router, MediaTailAccountCapability) {
			t.Fatal("account must announce with clips source absent")
		}
	})
}
