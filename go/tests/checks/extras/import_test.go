package extrascheck

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

const minimalManifest = `{"format":"openbot-agent-import","version":1,"source":{"app":"openbot"},` +
	`"agents":[{"key":"agent-1","name":"Helper","title":"Helper","description":"d"}],` +
	`"channels":[{"key":"chan-1","name":"General","title":"General","members":["agent-1"]}]}`

// manifestZip builds a zip archive holding openbot-import.json.
func manifestZip(t *testing.T, manifest string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, err := w.Create("openbot-import.json")
	if err != nil {
		t.Fatalf("zip create: %v", err)
	}
	if _, err := f.Write([]byte(manifest)); err != nil {
		t.Fatalf("zip write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

// fakeCreator is an AgentCreator that records creations.
type fakeCreator struct {
	agents   []extras.AgentImportPreviewAgent
	channels []extras.AgentImportPreviewChannel
	failKey  string
}

func (f *fakeCreator) CreateAgent(agent extras.AgentImportPreviewAgent) (extras.InstalledAgent, error) {
	if agent.Key == f.failKey {
		return extras.InstalledAgent{}, errors.New("creation failed")
	}
	f.agents = append(f.agents, agent)
	return extras.InstalledAgent{AgentID: "new-" + agent.Key, Name: agent.Name}, nil
}

func (f *fakeCreator) CreateChannel(channel extras.AgentImportPreviewChannel) (extras.InstalledAgent, error) {
	f.channels = append(f.channels, channel)
	return extras.InstalledAgent{AgentID: "new-" + channel.Key, Name: channel.Name}, nil
}

// fakeHermesCreator is a HermesCreator that records creations.
type fakeHermesCreator struct {
	created []string
	failKey string
}

func (f *fakeHermesCreator) CreateHermesAgent(profile extras.HermesImportProfile, allowed []string) (extras.InstalledAgent, error) {
	if profile.Key == f.failKey {
		return extras.InstalledAgent{}, errors.New("creation failed")
	}
	f.created = append(f.created, profile.Key)
	return extras.InstalledAgent{AgentID: "hermes-" + profile.Key, Name: profile.Name}, nil
}

func TestCheckImportStage(t *testing.T) {
	// A minimal manifest zip stages: one agent, one channel, a token.
	preview, err := extras.StageArchive(manifestZip(t, minimalManifest), nil)
	if err != nil {
		t.Fatalf("StageArchive: %v", err)
	}
	if preview.Token == "" {
		t.Errorf("preview token is empty")
	}
	if preview.SourceApp != "openbot" {
		t.Errorf("sourceApp = %q, want openbot", preview.SourceApp)
	}
	if len(preview.Agents) != 1 || preview.Agents[0].Key != "agent-1" || preview.Agents[0].Name != "Helper" {
		t.Errorf("agents = %+v, want agent-1/Helper", preview.Agents)
	}
	if len(preview.Channels) != 1 || preview.Channels[0].Key != "chan-1" || len(preview.Channels[0].MemberKeys) != 1 {
		t.Errorf("channels = %+v, want chan-1 with agent-1", preview.Channels)
	}
	if preview.Warnings == nil {
		t.Errorf("warnings is nil, want an empty list")
	}

	// Broken archives are refused honestly.
	bad := map[string][]byte{
		"not a zip":        []byte("hello, not a zip"),
		"missing manifest": manifestZip(t, `{"format":"x"}`),
	}
	// A zip without the manifest file at all.
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	if _, err := w.Create("other.txt"); err != nil {
		t.Fatalf("zip create: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	bad["missing manifest"] = buf.Bytes()
	for name, zipBytes := range bad {
		if _, err := extras.StageArchive(zipBytes, nil); err == nil {
			t.Errorf("StageArchive(%s) succeeded, want an error", name)
		} else {
			checkExtrasError(t, err, "invalid_request", 400)
		}
	}
	// Wrong format / version / no agents / duplicate key / bad key.
	for name, manifest := range map[string]string{
		"wrong format":  `{"format":"other","version":1,"agents":[{"key":"a","name":"A"}]}`,
		"wrong version": `{"format":"openbot-agent-import","version":2,"agents":[{"key":"a","name":"A"}]}`,
		"no agents":     `{"format":"openbot-agent-import","version":1,"agents":[]}`,
		"duplicate key": `{"format":"openbot-agent-import","version":1,"agents":[{"key":"a","name":"A"},{"key":"a","name":"B"}]}`,
		"bad key":       `{"format":"openbot-agent-import","version":1,"agents":[{"key":"BAD KEY","name":"A"}]}`,
		"empty name":    `{"format":"openbot-agent-import","version":1,"agents":[{"key":"a","name":""}]}`,
	} {
		if _, err := extras.StageArchive(manifestZip(t, manifest), nil); err == nil {
			t.Errorf("StageArchive(%s) succeeded, want an error", name)
		} else {
			checkExtrasError(t, err, "invalid_request", 400)
		}
	}

	// nameExists marks an agent whose name is already taken.
	preview, err = extras.StageArchive(manifestZip(t, minimalManifest), func(name string) bool { return name == "Helper" })
	if err != nil {
		t.Fatalf("StageArchive with nameExists: %v", err)
	}
	if !preview.Agents[0].NameExists {
		t.Errorf("agent NameExists = false, want true (name is taken)")
	}
}

func TestCheckImportApply(t *testing.T) {
	preview, err := extras.StageArchive(manifestZip(t, minimalManifest), nil)
	if err != nil {
		t.Fatalf("StageArchive: %v", err)
	}
	creator := &fakeCreator{}

	// Only the selected agent is created; the channel is skipped with
	// "not selected".
	result, err := extras.ApplyAgentImport(preview, preview.Token, []string{"agent-1"}, nil, "America/Bahia", creator)
	if err != nil {
		t.Fatalf("ApplyAgentImport: %v", err)
	}
	if len(result.Agents) != 1 || result.Agents[0].AgentID != "new-agent-1" {
		t.Errorf("agents = %+v, want new-agent-1", result.Agents)
	}
	if len(result.SkippedChannels) != 1 || result.SkippedChannels[0].Reason != "not selected" {
		t.Errorf("skipped channels = %+v, want chan-1 not selected", result.SkippedChannels)
	}
	if len(creator.channels) != 0 {
		t.Errorf("creator channels = %d, want 0", len(creator.channels))
	}

	// A creation failure is reported as a skip, not an error.
	creator.failKey = "agent-1"
	result, err = extras.ApplyAgentImport(preview, preview.Token, []string{"agent-1"}, []string{"chan-1"}, "America/Bahia", creator)
	if err != nil {
		t.Fatalf("ApplyAgentImport with a failing creator: %v", err)
	}
	if len(result.Agents) != 0 || len(result.Skipped) != 1 || result.Skipped[0].Reason != "creation failed" {
		t.Errorf("result = %+v, want agent-1 skipped with creation failed", result)
	}
	if len(result.Channels) != 1 {
		t.Errorf("channels = %+v, want chan-1 created", result.Channels)
	}

	// A token mismatch, a bad timezone and a bad key are refused.
	if _, err := extras.ApplyAgentImport(preview, "wrong-token", []string{"agent-1"}, nil, "America/Bahia", creator); err == nil {
		t.Errorf("ApplyAgentImport with a wrong token succeeded, want invalid_request")
	} else {
		checkExtrasError(t, err, "invalid_request", 400)
	}
	if _, err := extras.ApplyAgentImport(preview, preview.Token, []string{"agent-1"}, nil, "", creator); err == nil {
		t.Errorf("ApplyAgentImport with no timezone succeeded, want invalid_request")
	}
	if _, err := extras.ApplyAgentImport(preview, preview.Token, []string{"BAD KEY"}, nil, "America/Bahia", creator); err == nil {
		t.Errorf("ApplyAgentImport with a bad key succeeded, want invalid_request")
	}

	// Import keys are validated.
	for _, key := range []string{"agent-1", "a", "a-b-c-1"} {
		if !extras.ValidAgentImportKey(key) {
			t.Errorf("ValidAgentImportKey(%q) = false, want true", key)
		}
	}
	for _, key := range []string{"", "BAD", "-a", "a-", "a b", "a_b"} {
		if extras.ValidAgentImportKey(key) {
			t.Errorf("ValidAgentImportKey(%q) = true, want false", key)
		}
	}
}

func TestCheckImportViaRoutes(t *testing.T) {
	svc := newTestService(t)

	// Stage through the route: the raw zip bytes are the request body.
	zipBytes := manifestZip(t, minimalManifest)
	res := svc.Dispatch(ctx(), "POST", "/v1/agent-import/stage", json.RawMessage(zipBytes))
	preview := asBody[extras.AgentImportPreview](t, res)
	if len(preview.Agents) != 1 {
		t.Fatalf("staged preview = %+v, want 1 agent", preview)
	}

	// Apply without a creator: honestly unsupported, and the staged
	// preview survives for a later apply.
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/agent-import/apply",
		map[string]any{"token": preview.Token, "keys": []string{"agent-1"}, "timezone": "America/Bahia"}), "unsupported", 400)

	// Apply with a creator: the agent is created and the stage is gone.
	svc.Creator = &fakeCreator{}
	result := asBody[extras.AgentImportResult](t, dispatchJSON(t, svc, "POST", "/v1/agent-import/apply",
		map[string]any{"token": preview.Token, "keys": []string{"agent-1"}, "timezone": "America/Bahia"}))
	if len(result.Agents) != 1 || result.Agents[0].AgentID != "new-agent-1" {
		t.Errorf("apply result = %+v, want new-agent-1", result)
	}
	// A second apply with the same token is refused (unknown token).
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/agent-import/apply",
		map[string]any{"token": preview.Token, "keys": []string{"agent-1"}, "timezone": "America/Bahia"}), "invalid_request", 400)

	// Discard is a no-op for an unknown token and answers 200.
	discarded := asBody[map[string]any](t, dispatchJSON(t, svc, "POST", "/v1/agent-import/discard",
		map[string]any{"token": "no-such-token"}))
	if len(discarded) != 0 {
		t.Errorf("discard = %v, want an empty object", discarded)
	}
}

func TestCheckHermesReadEmpty(t *testing.T) {
	// An empty Hermes home answers an honest empty preview (the Bun
	// check's hermes import read with an empty root).
	home := t.TempDir()
	preview, err := extras.ReadHermesHome(home)
	if err != nil {
		t.Fatalf("ReadHermesHome: %v", err)
	}
	if preview.Token == "" {
		t.Errorf("preview token is empty")
	}
	if preview.Home != home {
		t.Errorf("preview home = %q, want %q", preview.Home, home)
	}
	if len(preview.Profiles) != 0 {
		t.Errorf("profiles = %+v, want none", preview.Profiles)
	}

	// Through the route, with the home pointed at the empty dir.
	svc := newTestService(t)
	svc.HermesHomeDir = home
	routed := asBody[extras.HermesImportPreview](t, dispatchJSON(t, svc, "POST", "/v1/hermes-import/read", nil))
	if routed.Token == "" || len(routed.Profiles) != 0 {
		t.Errorf("routed preview = %+v, want a token and no profiles", routed)
	}
}

func TestCheckHermesApply(t *testing.T) {
	preview := extras.HermesImportPreview{
		Token: "tok-1",
		Home:  "/tmp/hermes",
		Profiles: []extras.HermesImportProfile{
			{Key: "main", Name: "Main", Path: "/tmp/hermes/profiles/main",
				Items: []extras.HermesImportItem{{ID: "instructions", Kind: "instructions", Status: "ready", Count: 1}}},
			{Key: "work", Name: "Work", Path: "/tmp/hermes/profiles/work",
				Items: []extras.HermesImportItem{{ID: "memories", Kind: "memories", Status: "ready", Count: 3}}},
		},
	}
	if err := extras.ValidateHermesPreview(preview); err != nil {
		t.Fatalf("ValidateHermesPreview: %v", err)
	}
	creator := &fakeHermesCreator{}
	result, err := extras.ApplyHermesImport(preview, extras.HermesApplyInput{
		Token: "tok-1",
		Profiles: []extras.HermesProfileSelection{
			{Key: "main", Allow: []string{"instructions"}},
		},
	}, creator)
	if err != nil {
		t.Fatalf("ApplyHermesImport: %v", err)
	}
	if len(result.Agents) != 1 || result.Agents[0].AgentID != "hermes-main" {
		t.Errorf("agents = %+v, want hermes-main", result.Agents)
	}
	if len(result.Skipped) != 1 || result.Skipped[0].Key != "work" || result.Skipped[0].Reason != "not selected" {
		t.Errorf("skipped = %+v, want work not selected", result.Skipped)
	}

	// A token mismatch, an unknown profile and an unknown item are refused.
	if _, err := extras.ApplyHermesImport(preview, extras.HermesApplyInput{Token: "nope", Profiles: []extras.HermesProfileSelection{{Key: "main"}}}, creator); err == nil {
		t.Errorf("ApplyHermesImport with a wrong token succeeded, want an error")
	} else {
		checkExtrasError(t, err, "invalid_request", 400)
	}
	if _, err := extras.ApplyHermesImport(preview, extras.HermesApplyInput{Token: "tok-1", Profiles: []extras.HermesProfileSelection{{Key: "ghost"}}}, creator); err == nil {
		t.Errorf("ApplyHermesImport with an unknown profile succeeded, want an error")
	}
	if _, err := extras.ApplyHermesImport(preview, extras.HermesApplyInput{Token: "tok-1", Profiles: []extras.HermesProfileSelection{{Key: "main", Allow: []string{"no-such-item"}}}}, creator); err == nil {
		t.Errorf("ApplyHermesImport with an unknown item succeeded, want an error")
	}

	// Validation: bad item kinds/statuses and bad profile keys fail.
	if err := extras.ValidateHermesItem(extras.HermesImportItem{ID: "x", Kind: "nope", Status: "ready"}); err == nil {
		t.Errorf("ValidateHermesItem(bad kind) = nil, want an error")
	}
	if err := extras.ValidateHermesItem(extras.HermesImportItem{ID: "x", Kind: "skills", Status: "maybe"}); err == nil {
		t.Errorf("ValidateHermesItem(bad status) = nil, want an error")
	}
	badPreview := preview
	badPreview.Profiles[0].Key = "BAD KEY"
	if err := extras.ValidateHermesPreview(badPreview); err == nil {
		t.Errorf("ValidateHermesPreview(bad key) = nil, want an error")
	}
	for _, key := range []string{"main", "work-1", "a_b"} {
		if !extras.ValidHermesProfileKey(key) {
			t.Errorf("ValidHermesProfileKey(%q) = false, want true", key)
		}
	}
	for _, key := range []string{"", "Main", "a b", "-a"} {
		if extras.ValidHermesProfileKey(key) {
			t.Errorf("ValidHermesProfileKey(%q) = true, want false", key)
		}
	}
}

func TestCheckHermesViaRoutes(t *testing.T) {
	svc := newTestService(t)
	svc.HermesHomeDir = t.TempDir()

	// Read stages an empty preview; applying with no profiles selected
	// is refused as an invalid selection.
	preview := asBody[extras.HermesImportPreview](t, dispatchJSON(t, svc, "POST", "/v1/hermes-import/read", nil))
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/hermes-import/apply",
		map[string]any{"token": preview.Token, "profiles": []any{}}), "invalid_request", 400)

	// A staged preview with a profile, applied without a creator,
	// refuses honestly (unsupported).
	staged := extras.HermesImportPreview{
		Token: "tok-route",
		Home:  "/tmp/hermes",
		Profiles: []extras.HermesImportProfile{
			{Key: "main", Name: "Main", Path: "/tmp/hermes/profiles/main",
				Items: []extras.HermesImportItem{{ID: "instructions", Kind: "instructions", Status: "ready", Count: 1}}},
		},
	}
	if err := svc.Staged.Put(staged.Token, "hermes", staged); err != nil {
		t.Fatalf("Staged.Put: %v", err)
	}
	checkError(t, dispatchJSON(t, svc, "POST", "/v1/hermes-import/apply",
		map[string]any{"token": "tok-route", "profiles": []map[string]any{{"key": "main", "allow": []string{"instructions"}}}}), "unsupported", 400)

	// With a creator, the same apply proceeds.
	svc.HermesCreator = &fakeHermesCreator{}
	result := asBody[extras.AgentImportResult](t, dispatchJSON(t, svc, "POST", "/v1/hermes-import/apply",
		map[string]any{"token": "tok-route", "profiles": []map[string]any{{"key": "main", "allow": []string{"instructions"}}}}))
	if len(result.Agents) != 1 || result.Agents[0].AgentID != "hermes-main" {
		t.Errorf("apply result = %+v, want hermes-main", result)
	}

	// Discard answers 200 for any token.
	discarded := asBody[map[string]any](t, dispatchJSON(t, svc, "POST", "/v1/hermes-import/discard",
		map[string]any{"token": preview.Token}))
	if len(discarded) != 0 {
		t.Errorf("discard = %v, want an empty object", discarded)
	}
}
