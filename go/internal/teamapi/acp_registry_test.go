package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// --- fakes: catalog, installer, custom-agents seam ----------------------------

type fakeACPRegistryCatalog struct {
	agents []acp.RegistryAgent
	err    error
}

func (f *fakeACPRegistryCatalog) Catalog(ctx context.Context) ([]acp.RegistryAgent, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.agents, nil
}

type fakeACPRegistryInstaller struct {
	mu      sync.Mutex
	calls   int
	err     error
	block   chan struct{}
	started chan struct{}
	once    sync.Once
}

func (f *fakeACPRegistryInstaller) Prepare(ctx context.Context, agent acp.RegistryAgent, distribution, folder string) (acp.PreparedAgent, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.started != nil {
		f.once.Do(func() { close(f.started) })
	}
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return acp.PreparedAgent{}, ctx.Err()
		}
	}
	if f.err != nil {
		return acp.PreparedAgent{}, f.err
	}
	binDir := filepath.Join(folder, "runtime", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return acp.PreparedAgent{}, err
	}
	command := filepath.Join(binDir, agent.ID)
	if err := os.WriteFile(command, []byte("#!/bin/sh\n"), 0o755); err != nil {
		return acp.PreparedAgent{}, err
	}
	return acp.PreparedAgent{
		Command: command,
		Args:    []string{"--serve"},
		Env:     map[string]string{"DEMO_TOKEN": "s3cr3t-token-value"},
	}, nil
}

type fakeACPRegistryAgents struct {
	mu         sync.Mutex
	agents     []ACPRegistryAgent
	saveErr    error
	restart    string
	savedInput *ACPRegistrySaveInput
}

func (f *fakeACPRegistryAgents) List(ctx context.Context) ([]ACPRegistryAgent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ACPRegistryAgent, len(f.agents))
	copy(out, f.agents)
	return out, nil
}

func (f *fakeACPRegistryAgents) SaveIfUnchanged(ctx context.Context, input ACPRegistrySaveInput, expected *ACPRegistryAgent) ([]ACPRegistryAgent, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saveErr != nil {
		return nil, "", f.saveErr
	}
	idx := -1
	for i := range f.agents {
		if f.agents[i].ID == input.ID {
			idx = i
			break
		}
	}
	if (idx >= 0) != (expected != nil) {
		return nil, "", errors.New("binding changed")
	}
	if idx >= 0 && expected != nil {
		if f.agents[idx].Command != expected.Command || strings.Join(f.agents[idx].Args, "\x00") != strings.Join(expected.Args, "\x00") {
			return nil, "", errors.New("binding changed")
		}
	}
	inputCopy := input
	f.savedInput = &inputCopy
	envNames := []string{}
	for _, entry := range input.Env {
		if entry.Value != nil {
			envNames = append(envNames, entry.Name)
		}
	}
	saved := ACPRegistryAgent{
		ID: input.ID, Name: input.Name, Command: input.Command,
		Args: input.Args, EnvNames: envNames, UsagePrompt: input.UsagePrompt,
	}
	if idx >= 0 {
		f.agents[idx] = saved
	} else {
		f.agents = append(f.agents, saved)
	}
	restart := f.restart
	if restart == "" {
		restart = "not-running"
	}
	out := make([]ACPRegistryAgent, len(f.agents))
	copy(out, f.agents)
	return out, restart, nil
}

func (f *fakeACPRegistryAgents) Remove(ctx context.Context, id string) ([]ACPRegistryAgent, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.agents {
		if f.agents[i].ID == id {
			f.agents = append(f.agents[:i], f.agents[i+1:]...)
			out := make([]ACPRegistryAgent, len(f.agents))
			copy(out, f.agents)
			return out, "not-running", nil
		}
	}
	return nil, "", errors.New("not saved")
}

// --- fixtures -----------------------------------------------------------------

func acpRegistryTestEntries() []acp.RegistryAgent {
	return []acp.RegistryAgent{
		{
			ID: "demo-agent", Name: "Demo Agent", Version: "1.2.3",
			Description: "A demo coding agent", Website: "https://example.com/demo", License: "MIT",
			Distribution: acp.RegistryDistributions{
				Binary: map[string]acp.RegistryBinaryDistribution{
					"linux-x86_64": {Archive: "https://example.com/agent.zip", Cmd: "bin/agent", Env: map[string]string{"DEMO_TOKEN": "s3cr3t-token-value"}},
				},
				Npx: &acp.RegistryPackageDistribution{Package: "@scope/demo@1.2.3"},
			},
		},
		{
			ID: "other-agent", Name: "Other", Version: "0.1.0", Description: "unrelated tool",
			Distribution: acp.RegistryDistributions{
				Uvx: &acp.RegistryPackageDistribution{Package: "other@0.1.0"},
			},
		},
	}
}

type acpRegistryFixture struct {
	router    *Router
	catalog   *fakeACPRegistryCatalog
	installer *fakeACPRegistryInstaller
	agents    *fakeACPRegistryAgents
	dir       string
}

func newACPRegistryFixture(t *testing.T) *acpRegistryFixture {
	t.Helper()
	f := &acpRegistryFixture{
		catalog:   &fakeACPRegistryCatalog{agents: acpRegistryTestEntries()},
		installer: &fakeACPRegistryInstaller{},
		agents:    &fakeACPRegistryAgents{},
		dir:       t.TempDir(),
	}
	f.router = NewRouter(newFakeStore(), "test")
	announced := f.router.WithACPRegistryCapabilities(ACPRegistryDeps{
		Dir:       f.dir,
		Catalog:   f.catalog,
		Installer: f.installer,
		Agents:    f.agents,
		Target:    "linux-x86_64",
	})
	if len(announced) != 1 || announced[0] != ACPRegistryCapability {
		t.Fatalf("announced = %v, want [%s]", announced, ACPRegistryCapability)
	}
	if err := f.router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	return f
}

func acpRegistryDispatch(t *testing.T, r *Router, path, body string) Result {
	t.Helper()
	var raw json.RawMessage
	if body != "" {
		raw = json.RawMessage(body)
	}
	return r.Dispatch(context.Background(), "POST", path, raw)
}

func acpRegistryBodyList(t *testing.T, res Result) []map[string]any {
	t.Helper()
	if res.Status != 200 {
		t.Fatalf("status = %d, want 200 (body %v)", res.Status, res.Body)
	}
	list, ok := res.Body.([]map[string]any)
	if !ok {
		t.Fatalf("body type %T, want []map[string]any (%v)", res.Body, res.Body)
	}
	return list
}

func acpRegistryErrOf(t *testing.T, res Result, wantStatus int) (string, string) {
	t.Helper()
	if res.Status != wantStatus {
		t.Fatalf("status = %d, want %d (body %v)", res.Status, wantStatus, res.Body)
	}
	body, ok := res.Body.(map[string]any)
	if !ok {
		t.Fatalf("error body type %T, want map", res.Body)
	}
	errObj, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("error body shape %v", res.Body)
	}
	code, _ := errObj["code"].(string)
	message, _ := errObj["message"].(string)
	return code, message
}

// --- gated state ---------------------------------------------------------------

func TestACPRegistryGatedWhenUnwired(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithACPRegistryCapabilities(ACPRegistryDeps{})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none when unwired", announced)
	}
	for _, path := range acpRegistryPaths {
		res := acpRegistryDispatch(t, router, path, `{"query":"x","registryId":"demo-agent","customAgentId":"demo"}`)
		_, message := acpRegistryErrOf(t, res, 400)
		if message != "The ACP registry is not available. Try again." {
			t.Errorf("%s message = %q, want registryUnavailable text", path, message)
		}
	}
	for _, name := range router.Capabilities() {
		if name == ACPRegistryCapability {
			t.Fatal("acp-registry-v1 announced while gated")
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// --- search / installed / status ----------------------------------------------

func TestACPRegistrySearchInstalledStatus(t *testing.T) {
	f := newACPRegistryFixture(t)

	// Bare catalog: no installed version, distributions in Bun order.
	res := acpRegistryDispatch(t, f.router, ACPRegistrySearchRoute, `{"query":""}`)
	entries := acpRegistryBodyList(t, res)
	if len(entries) != 2 {
		t.Fatalf("search entries = %d, want 2", len(entries))
	}
	demo := entries[0]
	if demo["id"] != "demo-agent" || demo["name"] != "Demo Agent" || demo["version"] != "1.2.3" {
		t.Fatalf("demo entry = %v", demo)
	}
	if demo["website"] != "https://example.com/demo" || demo["license"] != "MIT" {
		t.Fatalf("demo website/license = %v/%v", demo["website"], demo["license"])
	}
	if demo["installedVersion"] != nil || demo["customAgentId"] != nil {
		t.Fatalf("demo installed fields = %v/%v, want nil/nil", demo["installedVersion"], demo["customAgentId"])
	}
	dists, ok := demo["distributions"].([]string)
	if !ok || len(dists) != 2 || dists[0] != "binary" || dists[1] != "npx" {
		t.Fatalf("demo distributions = %v, want [binary npx]", demo["distributions"])
	}
	// Other entry: omitted website/license render null, uvx only.
	if entries[1]["website"] != nil || entries[1]["license"] != nil {
		t.Fatalf("other website/license = %v/%v, want nil/nil", entries[1]["website"], entries[1]["license"])
	}

	// Query filter (trim + case-insensitive over name/id/description).
	res = acpRegistryDispatch(t, f.router, ACPRegistrySearchRoute, `{"query":" UNRELATED "}`)
	entries = acpRegistryBodyList(t, res)
	if len(entries) != 1 || entries[0]["id"] != "other-agent" {
		t.Fatalf("filtered search = %v, want other-agent only", entries)
	}

	// Installed + status start empty.
	if got := acpRegistryBodyList(t, acpRegistryDispatch(t, f.router, ACPRegistryInstalledRoute, `{}`)); len(got) != 0 {
		t.Fatalf("installed = %v, want []", got)
	}
	if got := acpRegistryBodyList(t, acpRegistryDispatch(t, f.router, ACPRegistryStatusRoute, `{}`)); len(got) != 0 {
		t.Fatalf("status = %v, want []", got)
	}
}

// --- install happy path --------------------------------------------------------

func TestACPRegistryInstallHappyPath(t *testing.T) {
	f := newACPRegistryFixture(t)
	res := acpRegistryDispatch(t, f.router, ACPRegistryInstallRoute,
		`{"registryId":"demo-agent","customAgentId":"my-demo"}`)
	if res.Status != 200 {
		t.Fatalf("install status = %d (body %v)", res.Status, res.Body)
	}
	body, ok := res.Body.(map[string]any)
	if !ok {
		t.Fatalf("install body type %T", res.Body)
	}
	if body["restart"] != "not-running" {
		t.Fatalf("restart = %v, want not-running", body["restart"])
	}
	agents, ok := body["agents"].([]map[string]any)
	if !ok || len(agents) != 1 {
		t.Fatalf("agents = %v, want 1 agent", body["agents"])
	}
	agent := agents[0]
	if agent["id"] != "my-demo" || agent["name"] != "Demo Agent" {
		t.Fatalf("agent = %v, want id my-demo name Demo Agent (catalog name)", agent)
	}
	command, _ := agent["command"].(string)
	if !strings.Contains(command, filepath.Join("runtime", "bin", "demo-agent")) {
		t.Fatalf("command = %q, want prepared runtime path", command)
	}
	envNames, _ := agent["envNames"].([]string)
	if len(envNames) != 1 || envNames[0] != "DEMO_TOKEN" {
		t.Fatalf("envNames = %v, want [DEMO_TOKEN]", agent["envNames"])
	}
	if agent["resolvedCommand"] != nil {
		t.Fatalf("resolvedCommand = %v, want nil from fake seam", agent["resolvedCommand"])
	}

	// installed.json record persisted under the registry root.
	data, err := os.ReadFile(filepath.Join(f.dir, "acp-registry", "installed.json"))
	if err != nil {
		t.Fatalf("read installed.json: %v", err)
	}
	var records []map[string]any
	if err := json.Unmarshal(data, &records); err != nil || len(records) != 1 {
		t.Fatalf("records = %s (%v), want 1", data, err)
	}
	if records[0]["registryId"] != "demo-agent" || records[0]["customAgentId"] != "my-demo" ||
		records[0]["version"] != "1.2.3" || records[0]["distribution"] != "binary" {
		t.Fatalf("record = %v", records[0])
	}

	// installed route + search now reflect the install.
	installed := acpRegistryBodyList(t, acpRegistryDispatch(t, f.router, ACPRegistryInstalledRoute, `{}`))
	if len(installed) != 1 || installed[0]["registryId"] != "demo-agent" || installed[0]["customAgentId"] != "my-demo" {
		t.Fatalf("installed = %v", installed)
	}
	entries := acpRegistryBodyList(t, acpRegistryDispatch(t, f.router, ACPRegistrySearchRoute, `{"query":"demo"}`))
	if len(entries) != 1 || entries[0]["installedVersion"] != "1.2.3" || entries[0]["customAgentId"] != "my-demo" {
		t.Fatalf("search after install = %v", entries)
	}
	// Status cleared after success.
	if got := acpRegistryBodyList(t, acpRegistryDispatch(t, f.router, ACPRegistryStatusRoute, `{}`)); len(got) != 0 {
		t.Fatalf("status after install = %v, want []", got)
	}
}

// --- install failures ----------------------------------------------------------

func TestACPRegistryInstallFailures(t *testing.T) {
	cases := []struct {
		name    string
		route   string
		body    string
		wantMsg string
		setup   func(f *acpRegistryFixture)
	}{
		{
			name: "unknown entry", route: ACPRegistryInstallRoute,
			body:    `{"registryId":"nope-agent","customAgentId":"my-demo"}`,
			wantMsg: "This agent is not in the ACP registry.",
		},
		{
			name: "distribution not offered", route: ACPRegistryInstallRoute,
			body:    `{"registryId":"other-agent","customAgentId":"my-other","distribution":"npx"}`,
			wantMsg: "This agent is not in the ACP registry.",
		},
		{
			name: "installer prerequisite", route: ACPRegistryInstallRoute,
			body:    `{"registryId":"demo-agent","customAgentId":"my-demo","distribution":"npx"}`,
			wantMsg: "Install npm on the host before you install this agent.",
			setup: func(f *acpRegistryFixture) {
				// Wrap like the exec runner does (tool name suffix).
				f.installer.err = fmt.Errorf("%w: npm", acp.ErrRegistryPrerequisite)
			},
		},
		{
			name: "installer failure scrubbed", route: ACPRegistryInstallRoute,
			body:    `{"registryId":"demo-agent","customAgentId":"my-demo"}`,
			wantMsg: "•••",
			setup: func(f *acpRegistryFixture) {
				f.installer.err = errors.New("download failed with token s3cr3t-token-value inside")
			},
		},
		{
			name: "bad query", route: ACPRegistrySearchRoute,
			body:    `{"query":123}`,
			wantMsg: "Invalid registry search.",
		},
		{
			name: "bad registry id", route: ACPRegistryCancelRoute,
			body:    `{"registryId":"../evil"}`,
			wantMsg: "Invalid registry agent ID.",
		},
		{
			name: "bad custom agent id", route: ACPRegistryInstallRoute,
			body:    `{"registryId":"demo-agent","customAgentId":"Not_Snake"}`,
			wantMsg: "Invalid registry installation request.",
		},
		{
			name: "reserved custom agent id", route: ACPRegistryInstallRoute,
			body:    `{"registryId":"demo-agent","customAgentId":"opencode"}`,
			wantMsg: "Invalid registry installation request.",
		},
		{
			name: "bad distribution", route: ACPRegistryInstallRoute,
			body:    `{"registryId":"demo-agent","customAgentId":"my-demo","distribution":"pip"}`,
			wantMsg: "Invalid registry installation request.",
		},
		{
			name: "blank name", route: ACPRegistryInstallRoute,
			body:    `{"registryId":"demo-agent","customAgentId":"my-demo","name":"  "}`,
			wantMsg: "Invalid registry installation request.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newACPRegistryFixture(t)
			if tc.setup != nil {
				tc.setup(f)
			}
			res := acpRegistryDispatch(t, f.router, tc.route, tc.body)
			code, message := acpRegistryErrOf(t, res, 409)
			if code != "registry_error" {
				t.Fatalf("code = %q, want registry_error", code)
			}
			if tc.name == "installer failure scrubbed" {
				if !strings.Contains(message, "•••") || strings.Contains(message, "s3cr3t") {
					t.Fatalf("message = %q, want secret scrubbed to •••", message)
				}
			} else if message != tc.wantMsg {
				t.Fatalf("message = %q, want %q", message, tc.wantMsg)
			}
		})
	}
}

func TestACPRegistryFailedStatusRecorded(t *testing.T) {
	f := newACPRegistryFixture(t)
	f.installer.err = errors.New("boom")
	res := acpRegistryDispatch(t, f.router, ACPRegistryInstallRoute,
		`{"registryId":"demo-agent","customAgentId":"my-demo"}`)
	acpRegistryErrOf(t, res, 409)
	status := acpRegistryBodyList(t, acpRegistryDispatch(t, f.router, ACPRegistryStatusRoute, `{}`))
	if len(status) != 1 || status[0]["registryId"] != "demo-agent" || status[0]["state"] != "failed" || status[0]["message"] != "boom" {
		t.Fatalf("status = %v, want one failed demo-agent entry", status)
	}
	// Nothing was saved or recorded.
	if got := acpRegistryBodyList(t, acpRegistryDispatch(t, f.router, ACPRegistryInstalledRoute, `{}`)); len(got) != 0 {
		t.Fatalf("installed after failure = %v, want []", got)
	}
}

func TestACPRegistryCatalogFailureIsHonest(t *testing.T) {
	f := newACPRegistryFixture(t)
	f.catalog.err = acp.ErrRegistryUnavailable
	res := acpRegistryDispatch(t, f.router, ACPRegistrySearchRoute, `{"query":""}`)
	_, message := acpRegistryErrOf(t, res, 409)
	if message != "The ACP registry is not available. Try again." {
		t.Fatalf("message = %q, want registryUnavailable text", message)
	}
}

// --- busy + cancel --------------------------------------------------------------

func TestACPRegistryInstallBusyAndCancel(t *testing.T) {
	f := newACPRegistryFixture(t)
	f.installer.block = make(chan struct{})
	f.installer.started = make(chan struct{})

	done := make(chan Result, 1)
	go func() {
		done <- f.router.Dispatch(context.Background(), "POST", ACPRegistryInstallRoute,
			json.RawMessage(`{"registryId":"demo-agent","customAgentId":"my-demo"}`))
	}()
	select {
	case <-f.installer.started:
	case <-time.After(5 * time.Second):
		t.Fatal("installer never started")
	}

	// Status shows installing while blocked.
	status := acpRegistryBodyList(t, acpRegistryDispatch(t, f.router, ACPRegistryStatusRoute, `{}`))
	if len(status) != 1 || status[0]["state"] != "installing" || status[0]["message"] != nil {
		t.Fatalf("status during install = %v, want installing/null message", status)
	}
	// Second install for the same agent is busy.
	res := acpRegistryDispatch(t, f.router, ACPRegistryInstallRoute,
		`{"registryId":"demo-agent","customAgentId":"my-demo"}`)
	_, message := acpRegistryErrOf(t, res, 409)
	if message != "An installation is already in progress for this agent." {
		t.Fatalf("busy message = %q", message)
	}
	// Remove while installing is refused too.
	res = acpRegistryDispatch(t, f.router, ACPRegistryRemoveRoute, `{"registryId":"demo-agent"}`)
	_, message = acpRegistryErrOf(t, res, 409)
	if message != "Wait for the agent installation and active ACP work to finish before you remove it." {
		t.Fatalf("remove-busy message = %q", message)
	}

	// Cancel aborts the blocked install; status is cleared (Bun rule).
	res = acpRegistryDispatch(t, f.router, ACPRegistryCancelRoute, `{"registryId":"demo-agent"}`)
	if res.Status != 200 {
		t.Fatalf("cancel status = %d (body %v)", res.Status, res.Body)
	}
	select {
	case res := <-done:
		_, message := acpRegistryErrOf(t, res, 409)
		if message != "The agent installation was cancelled." {
			t.Fatalf("cancelled install message = %q", message)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("install never returned after cancel")
	}
	if got := acpRegistryBodyList(t, acpRegistryDispatch(t, f.router, ACPRegistryStatusRoute, `{}`)); len(got) != 0 {
		t.Fatalf("status after cancel = %v, want []", got)
	}
}

// --- remove ---------------------------------------------------------------------

func TestACPRegistryRemove(t *testing.T) {
	f := newACPRegistryFixture(t)
	res := acpRegistryDispatch(t, f.router, ACPRegistryInstallRoute,
		`{"registryId":"demo-agent","customAgentId":"my-demo"}`)
	if res.Status != 200 {
		t.Fatalf("install status = %d (body %v)", res.Status, res.Body)
	}
	// Capture the generation folder to prove removal deletes it.
	recordsData, err := os.ReadFile(filepath.Join(f.dir, "acp-registry", "installed.json"))
	if err != nil {
		t.Fatal(err)
	}
	var records []map[string]any
	if err := json.Unmarshal(recordsData, &records); err != nil {
		t.Fatal(err)
	}
	generation, _ := records[0]["generation"].(string)
	folder := filepath.Join(f.dir, "acp-registry", "versions", generation)
	if _, err := os.Stat(folder); err != nil {
		t.Fatalf("generation folder missing before remove: %v", err)
	}

	res = acpRegistryDispatch(t, f.router, ACPRegistryRemoveRoute, `{"registryId":"demo-agent"}`)
	if res.Status != 200 {
		t.Fatalf("remove status = %d (body %v)", res.Status, res.Body)
	}
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Fatalf("generation folder after remove: err = %v, want not-exist", err)
	}
	// Record stays with removed=true; installed list drops it.
	recordsData, err = os.ReadFile(filepath.Join(f.dir, "acp-registry", "installed.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(recordsData, &records); err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0]["removed"] != true {
		t.Fatalf("records after remove = %v, want one removed record", records)
	}
	if got := acpRegistryBodyList(t, acpRegistryDispatch(t, f.router, ACPRegistryInstalledRoute, `{}`)); len(got) != 0 {
		t.Fatalf("installed after remove = %v, want []", got)
	}
	// Search keeps the customAgentId binding hint (Bun bindings include
	// removed records) but no installedVersion.
	entries := acpRegistryBodyList(t, acpRegistryDispatch(t, f.router, ACPRegistrySearchRoute, `{"query":"demo"}`))
	if len(entries) != 1 || entries[0]["customAgentId"] != "my-demo" || entries[0]["installedVersion"] != nil {
		t.Fatalf("search after remove = %v", entries)
	}
}

// --- admin gate -------------------------------------------------------------------

func TestACPRegistryAdminGate(t *testing.T) {
	f := newACPRegistryFixture(t)
	peer := PeerContext{SessionID: "s1", MemberID: "m1", Role: "member"}
	res := f.router.DispatchPeer(context.Background(), "POST", ACPRegistrySearchRoute, peer, json.RawMessage(`{"query":""}`))
	if res.Status != 403 {
		t.Fatalf("member search status = %d, want 403 (body %v)", res.Status, res.Body)
	}
	admin := PeerContext{SessionID: "s1", MemberID: "m1", Role: "admin"}
	res = f.router.DispatchPeer(context.Background(), "POST", ACPRegistrySearchRoute, admin, json.RawMessage(`{"query":""}`))
	if res.Status != 200 {
		t.Fatalf("admin search status = %d, want 200 (body %v)", res.Status, res.Body)
	}
}

// --- announced capability -----------------------------------------------------------

func TestACPRegistryCapabilityAnnouncedOnlyWhenWired(t *testing.T) {
	f := newACPRegistryFixture(t)
	found := false
	for _, name := range f.router.Capabilities() {
		if name == ACPRegistryCapability {
			found = true
		}
	}
	if !found {
		t.Fatalf("capabilities %v missing %s", f.router.Capabilities(), ACPRegistryCapability)
	}
}

// TestACPRegistryUTF16Limits pins the UTF-16 cuts on the registry op
// error message (2048 units) and on the catalog-derived agent name
// (80 units): astral runes count twice, so rune-count cuts would
// leave over-limit strings.
func TestACPRegistryUTF16Limits(t *testing.T) {
	emoji := "\U0001F600"
	if got := acpRegistryOpError(errors.New(strings.Repeat(emoji, 2000)), nil); got.Message != strings.Repeat(emoji, 1024) {
		t.Fatalf("op error message = %d UTF-16 units, want 1024 emoji (2048 units)", utf16Len(got.Message))
	}

	f := newACPRegistryFixture(t)
	f.catalog.agents[0].Name = strings.Repeat(emoji, 100)
	res := acpRegistryDispatch(t, f.router, ACPRegistryInstallRoute,
		`{"registryId":"demo-agent","customAgentId":"my-demo"}`)
	if res.Status != 200 {
		t.Fatalf("install status = %d (body %v)", res.Status, res.Body)
	}
	body, ok := res.Body.(map[string]any)
	if !ok {
		t.Fatalf("install body type %T", res.Body)
	}
	agents, ok := body["agents"].([]map[string]any)
	if !ok || len(agents) != 1 {
		t.Fatalf("agents = %v, want 1 agent", body["agents"])
	}
	if agents[0]["name"] != strings.Repeat(emoji, 40) {
		name, _ := agents[0]["name"].(string)
		t.Fatalf("agent name = %d UTF-16 units, want 40 emoji (80 units)", utf16Len(name))
	}
}
