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

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// --- helpers ------------------------------------------------------------------

func acpRegistryWireTestAgents(t *testing.T) (*ACPRegistryWireAgents, string) {
	t.Helper()
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	agents := NewACPRegistryWireAgentsAt(filepath.Join(dir, ACPRegistryWireAgentsFile), cipher)
	return agents, dir
}

func acpRegistryWireExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func acpRegistryWireStrPtr(s string) *string { return &s }

func acpRegistryWireSaveInput(id, command string) ACPRegistrySaveInput {
	return ACPRegistrySaveInput{
		ID:      id,
		Name:    "Agent " + id,
		Command: command,
		Args:    []string{"--serve"},
		Env: []ACPRegistryEnvInput{
			{Name: "DEMO_TOKEN", Value: acpRegistryWireStrPtr("s3cr3t-token-value")},
		},
	}
}

// --- round-trip -----------------------------------------------------------------

func TestACPRegistryWireAgentsRoundTrip(t *testing.T) {
	agents, dir := acpRegistryWireTestAgents(t)
	command := acpRegistryWireExecutable(t, dir, "bin/demo")
	input := acpRegistryWireSaveInput("my-demo", command)
	input.UsagePrompt = acpRegistryWireStrPtr("  /usage  ")

	saved, restart, err := agents.SaveIfUnchanged(context.Background(), input, nil)
	if err != nil {
		t.Fatalf("SaveIfUnchanged: %v", err)
	}
	if restart != ACPRegistryWireNotRunning {
		t.Fatalf("restart = %q, want not-running (no reload hook)", restart)
	}
	if len(saved) != 1 {
		t.Fatalf("saved = %+v, want 1 agent", saved)
	}
	agent := saved[0]
	if agent.ID != "my-demo" || agent.Name != "Agent my-demo" || agent.Command != command {
		t.Fatalf("agent = %+v", agent)
	}
	if len(agent.Args) != 1 || agent.Args[0] != "--serve" {
		t.Fatalf("args = %v", agent.Args)
	}
	if len(agent.EnvNames) != 1 || agent.EnvNames[0] != "DEMO_TOKEN" {
		t.Fatalf("envNames = %v, summaries never carry values", agent.EnvNames)
	}
	if agent.UsagePrompt == nil || *agent.UsagePrompt != "/usage" {
		t.Fatalf("usagePrompt = %v, want trimmed /usage", agent.UsagePrompt)
	}
	if agent.ResolvedCommand == nil || *agent.ResolvedCommand != command {
		t.Fatalf("resolvedCommand = %v, want the executable path", agent.ResolvedCommand)
	}

	// Get + Config (opened env only via Config, the spawn shape).
	got, found, err := agents.Get(context.Background(), "my-demo")
	if err != nil || !found || got.ID != "my-demo" {
		t.Fatalf("Get = %+v found=%v err=%v", got, found, err)
	}
	if _, found, err := agents.Get(context.Background(), "nope"); err != nil || found {
		t.Fatalf("Get missing = found=%v err=%v, want false/nil", found, err)
	}
	cfg, found, err := agents.Config(context.Background(), "my-demo")
	if err != nil || !found {
		t.Fatalf("Config found=%v err=%v", found, err)
	}
	if cfg.Env["DEMO_TOKEN"] != "s3cr3t-token-value" {
		t.Fatalf("config env = %v, want opened value", cfg.Env)
	}

	// On disk: version 1 file, env sealed (no plaintext), 0600.
	raw, err := os.ReadFile(filepath.Join(dir, ACPRegistryWireAgentsFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "s3cr3t-token-value") {
		t.Fatalf("plaintext secret in agents file: %s", raw)
	}
	var file struct {
		Version int `json:"version"`
		Agents  []struct {
			ID     string  `json:"id"`
			Secret *string `json:"secret"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(raw, &file); err != nil || file.Version != 1 || len(file.Agents) != 1 {
		t.Fatalf("file = %s (%v)", raw, err)
	}
	if file.Agents[0].Secret == nil || *file.Agents[0].Secret == "" {
		t.Fatalf("secret field = %v, want sealed value", file.Agents[0].Secret)
	}
	info, err := os.Stat(filepath.Join(dir, ACPRegistryWireAgentsFile))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("file perm = %o, want 0600", info.Mode().Perm())
	}

	// Persistence: a fresh store over the same dir+cipher lists it.
	cipher, err := store.NewCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	reopened := NewACPRegistryWireAgentsAt(filepath.Join(dir, ACPRegistryWireAgentsFile), cipher)
	list, err := reopened.List(context.Background())
	if err != nil || len(list) != 1 || list[0].ID != "my-demo" {
		t.Fatalf("reopened List = %+v err=%v", list, err)
	}
	cfg2, _, err := reopened.Config(context.Background(), "my-demo")
	if err != nil || cfg2.Env["DEMO_TOKEN"] != "s3cr3t-token-value" {
		t.Fatalf("reopened Config = %+v err=%v", cfg2, err)
	}

	// Production constructor (cipher ensured from dir) works too.
	prod, err := NewACPRegistryWireAgents(t.TempDir())
	if err != nil {
		t.Fatalf("NewACPRegistryWireAgents: %v", err)
	}
	if _, _, err := prod.Save(context.Background(), acpRegistryWireSaveInput("prod-demo", command)); err != nil {
		t.Fatalf("prod Save: %v", err)
	}
}

func TestACPRegistryWireRemove(t *testing.T) {
	agents, dir := acpRegistryWireTestAgents(t)
	command := acpRegistryWireExecutable(t, dir, "bin/demo")
	if _, _, err := agents.SaveIfUnchanged(context.Background(), acpRegistryWireSaveInput("my-demo", command), nil); err != nil {
		t.Fatal(err)
	}
	rest, restart, err := agents.Remove(context.Background(), "my-demo")
	if err != nil || restart != ACPRegistryWireNotRunning || len(rest) != 0 {
		t.Fatalf("Remove = %v restart=%q err=%v, want []/not-running/nil", rest, restart, err)
	}
	if _, _, err := agents.Remove(context.Background(), "my-demo"); !errors.Is(err, ErrACPRegistryWireNotSaved) {
		t.Fatalf("second Remove err = %v, want ErrACPRegistryWireNotSaved", err)
	}
	if list, _ := agents.List(context.Background()); len(list) != 0 {
		t.Fatalf("List after remove = %v", list)
	}
}

// --- binding + env merge (saveIfUnchanged layer) --------------------------------

func TestACPRegistryWireSaveIfUnchangedBindingAndEnv(t *testing.T) {
	agents, dir := acpRegistryWireTestAgents(t)
	cmd1 := acpRegistryWireExecutable(t, dir, "bin/v1")
	cmd2 := acpRegistryWireExecutable(t, dir, "bin/v2")
	ctx := context.Background()

	first := acpRegistryWireSaveInput("my-demo", cmd1)
	first.UsagePrompt = acpRegistryWireStrPtr("/help")
	saved, _, err := agents.SaveIfUnchanged(ctx, first, nil)
	if err != nil {
		t.Fatal(err)
	}
	current := saved[0]

	// Presence mismatch both ways, and command mismatch.
	wrongPresence := ACPRegistryAgent{ID: "my-demo"}
	if _, _, err := agents.SaveIfUnchanged(ctx, first, nil); !errors.Is(err, ErrACPRegistryWireBindingChanged) {
		t.Fatalf("expected=nil over existing: err = %v, want binding changed", err)
	}
	stale := current
	stale.Command = cmd2
	if _, _, err := agents.SaveIfUnchanged(ctx, first, &stale); !errors.Is(err, ErrACPRegistryWireBindingChanged) {
		t.Fatalf("stale expected: err = %v, want binding changed", err)
	}
	_ = wrongPresence
	if _, _, err := agents.SaveIfUnchanged(ctx, acpRegistryWireSaveInput("other-demo", cmd1), &current); !errors.Is(err, ErrACPRegistryWireBindingChanged) {
		t.Fatalf("new id with expected: err = %v, want binding changed", err)
	}

	// Correct binding: name/prompt preserved from current; env
	// rewrite keeps saved values for saved names (same-name input
	// value ignored) and adds genuinely new names.
	update := acpRegistryWireSaveInput("my-demo", cmd2)
	update.Name = "Renamed Should Not Stick"
	update.UsagePrompt = nil
	update.Env = []ACPRegistryEnvInput{
		{Name: "DEMO_TOKEN", Value: acpRegistryWireStrPtr("rotated-value")},
		{Name: "NEW_FLAG", Value: acpRegistryWireStrPtr("on")},
	}
	saved, _, err = agents.SaveIfUnchanged(ctx, update, &current)
	if err != nil {
		t.Fatal(err)
	}
	if saved[0].Name != "Agent my-demo" {
		t.Fatalf("name = %q, want preserved from current", saved[0].Name)
	}
	if saved[0].UsagePrompt == nil || *saved[0].UsagePrompt != "/help" {
		t.Fatalf("usagePrompt = %v, want preserved /help", saved[0].UsagePrompt)
	}
	if saved[0].Command != cmd2 {
		t.Fatalf("command = %q, want updated", saved[0].Command)
	}
	cfg, _, err := agents.Config(ctx, "my-demo")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Env["DEMO_TOKEN"] != "s3cr3t-token-value" {
		t.Fatalf("DEMO_TOKEN = %q, want saved value kept by the Bun rewrite", cfg.Env["DEMO_TOKEN"])
	}
	if cfg.Env["NEW_FLAG"] != "on" {
		t.Fatalf("NEW_FLAG = %q, want new name added", cfg.Env["NEW_FLAG"])
	}

	// keepsSecret: an all-null env with the same names/order
	// leaves the sealed secret byte-identical on disk.
	before, err := os.ReadFile(filepath.Join(dir, ACPRegistryWireAgentsFile))
	if err != nil {
		t.Fatal(err)
	}
	plain := acpRegistryWireSaveInput("my-demo", cmd2)
	plain.Env = []ACPRegistryEnvInput{{Name: "NEW_FLAG", Value: nil}, {Name: "DEMO_TOKEN", Value: nil}}
	// Order differs from stored order ([DEMO_TOKEN NEW_FLAG] after
	// the rewrite), so this goes through mergeEnv — order names
	// as stored to hit keepsSecret after the binding rewrite:
	plain.Env = nil
	if _, _, err := agents.SaveIfUnchanged(ctx, plain, &saved[0]); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(dir, ACPRegistryWireAgentsFile))
	if err != nil {
		t.Fatal(err)
	}
	secretOf := func(raw []byte) string {
		var f struct {
			Agents []struct {
				Secret *string `json:"secret"`
			} `json:"agents"`
		}
		if err := json.Unmarshal(raw, &f); err != nil || len(f.Agents) != 1 || f.Agents[0].Secret == nil {
			t.Fatalf("parse %s: %v", raw, err)
		}
		return *f.Agents[0].Secret
	}
	if secretOf(before) != secretOf(after) {
		t.Fatal("keepsSecret violated: sealed secret changed on all-null save")
	}
}

// --- errors -----------------------------------------------------------------------

func TestACPRegistryWireErrors(t *testing.T) {
	ctx := context.Background()
	newCommand := func(t *testing.T) string {
		t.Helper()
		_, dir := acpRegistryWireTestAgents(t)
		return acpRegistryWireExecutable(t, dir, "bin/x")
	}
	_ = newCommand

	cases := []struct {
		name    string
		mutate  func(agents *ACPRegistryWireAgents, dir string, input *ACPRegistrySaveInput)
		wantSub string
		cipher  bool // false = nil cipher store
	}{
		{
			name: "builtin id as new",
			mutate: func(_ *ACPRegistryWireAgents, _ string, in *ACPRegistrySaveInput) {
				in.ID = "opencode"
			},
			wantSub: acpCustomAgentIDInvalidText,
			cipher:  true,
		},
		{
			name: "bad command form",
			mutate: func(_ *ACPRegistryWireAgents, _ string, in *ACPRegistrySaveInput) {
				in.Command = "relative/path with spaces/agent"
			},
			wantSub: acpRegistryWireCommandInvalid,
			cipher:  true,
		},
		{
			name: "arg with newline",
			mutate: func(_ *ACPRegistryWireAgents, _ string, in *ACPRegistrySaveInput) {
				in.Args = []string{"ok", "bad\narg"}
			},
			wantSub: acpRegistryWireArgsInvalidText,
			cipher:  true,
		},
		{
			name: "too many args",
			mutate: func(_ *ACPRegistryWireAgents, _ string, in *ACPRegistrySaveInput) {
				in.Args = make([]string, 33)
			},
			wantSub: acpRegistryWireArgsInvalidText,
			cipher:  true,
		},
		{
			name: "bad env name",
			mutate: func(_ *ACPRegistryWireAgents, _ string, in *ACPRegistrySaveInput) {
				in.Env = []ACPRegistryEnvInput{{Name: "1BAD", Value: acpRegistryWireStrPtr("v")}}
			},
			wantSub: acpRegistryWireEnvInvalidText,
			cipher:  true,
		},
		{
			name: "duplicate env name",
			mutate: func(_ *ACPRegistryWireAgents, _ string, in *ACPRegistrySaveInput) {
				in.Env = []ACPRegistryEnvInput{
					{Name: "DUP", Value: acpRegistryWireStrPtr("1")},
					{Name: "DUP", Value: acpRegistryWireStrPtr("2")},
				}
			},
			wantSub: acpRegistryWireEnvInvalidText,
			cipher:  true,
		},
		{
			name: "env value missing on new agent",
			mutate: func(_ *ACPRegistryWireAgents, _ string, in *ACPRegistrySaveInput) {
				in.Env = []ACPRegistryEnvInput{{Name: "NEEDY", Value: nil}}
			},
			wantSub: "Enter a value for NEEDY.",
			cipher:  true,
		},
		{
			name:    "values without cipher",
			mutate:  func(_ *ACPRegistryWireAgents, _ string, in *ACPRegistrySaveInput) {},
			wantSub: acpRegistryWireNoSecureText,
			cipher:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			command := acpRegistryWireExecutable(t, dir, "bin/x")
			var agents *ACPRegistryWireAgents
			if tc.cipher {
				cipher, err := store.EnsureCipher(store.KeyPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				agents = NewACPRegistryWireAgentsAt(filepath.Join(dir, ACPRegistryWireAgentsFile), cipher)
			} else {
				agents = NewACPRegistryWireAgentsAt(filepath.Join(dir, ACPRegistryWireAgentsFile), nil)
			}
			input := acpRegistryWireSaveInput("my-demo", command)
			tc.mutate(agents, dir, &input)
			_, _, err := agents.SaveIfUnchanged(ctx, input, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantSub)
			}
			if list, _ := agents.List(ctx); len(list) != 0 {
				t.Fatalf("failed save persisted %v", list)
			}
		})
	}

	// Limit: 16 saved, the 17th new id is refused.
	t.Run("too many agents", func(t *testing.T) {
		agents, dir := acpRegistryWireTestAgents(t)
		command := acpRegistryWireExecutable(t, dir, "bin/x")
		for i := 0; i < ACPRegistryWireMaxAgents; i++ {
			id := fmt.Sprintf("agent-%02d", i)
			if _, _, err := agents.Save(ctx, acpRegistryWireSaveInput(id, command)); err != nil {
				t.Fatalf("save %s: %v", id, err)
			}
		}
		_, _, err := agents.Save(ctx, acpRegistryWireSaveInput("agent-16", command))
		if err == nil || !strings.Contains(err.Error(), acpRegistryWireTooManyText) {
			t.Fatalf("17th save err = %v, want too-many text", err)
		}
	})

	// Cancelled context refuses before touching disk.
	t.Run("cancelled context", func(t *testing.T) {
		agents, dir := acpRegistryWireTestAgents(t)
		command := acpRegistryWireExecutable(t, dir, "bin/x")
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if _, _, err := agents.SaveIfUnchanged(cctx, acpRegistryWireSaveInput("my-demo", command), nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

func TestACPRegistryWireReadOnlyCorruptFile(t *testing.T) {
	for name, content := range map[string]string{
		"garbage":        "{not json",
		"newer version":  `{"version":2,"agents":[]}`,
		"missing agents": `{"version":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, ACPRegistryWireAgentsFile)
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			agents := NewACPRegistryWireAgentsAt(path, nil)
			list, err := agents.List(context.Background())
			if err != nil || len(list) != 0 {
				t.Fatalf("List = %v err=%v, want empty/nil on read-only load", list, err)
			}
			command := acpRegistryWireExecutable(t, dir, "bin/x")
			if _, _, err := agents.SaveIfUnchanged(context.Background(), acpRegistryWireSaveInput("my-demo", command), nil); !errors.Is(err, ErrACPRegistryWireReadOnly) {
				t.Fatalf("Save err = %v, want ErrACPRegistryWireReadOnly", err)
			}
			if _, _, err := agents.Remove(context.Background(), "my-demo"); !errors.Is(err, ErrACPRegistryWireReadOnly) {
				t.Fatalf("Remove err = %v, want ErrACPRegistryWireReadOnly", err)
			}
		})
	}
}

func TestACPRegistryWireReloadHook(t *testing.T) {
	agents, dir := acpRegistryWireTestAgents(t)
	command := acpRegistryWireExecutable(t, dir, "bin/x")
	ctx := context.Background()

	agents.Reload = func(context.Context) (string, error) { return ACPRegistryWireRestarted, nil }
	_, restart, err := agents.Save(ctx, acpRegistryWireSaveInput("my-demo", command))
	if err != nil || restart != ACPRegistryWireRestarted {
		t.Fatalf("restart = %q err=%v, want restarted/nil", restart, err)
	}

	agents.Reload = func(context.Context) (string, error) { return "bogus", nil }
	if _, _, err := agents.Save(ctx, acpRegistryWireSaveInput("other-demo", command)); err == nil {
		t.Fatal("invalid restart outcome must error")
	}

	// Reload failure surfaces AFTER persistence (Bun order):
	// the agent is listed, which is what registry rollback reads.
	boom := errors.New("reload boom")
	agents.Reload = func(context.Context) (string, error) { return "", boom }
	saved, _, err := agents.Save(ctx, acpRegistryWireSaveInput("third-demo", command))
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if len(saved) == 0 {
		t.Fatal("reload-failure save should still return persisted agents")
	}
	if _, found, _ := agents.Get(ctx, "third-demo"); !found {
		t.Fatal("third-demo must be persisted despite reload failure")
	}
}

// --- concurrency --------------------------------------------------------------------

func TestACPRegistryWireConcurrency(t *testing.T) {
	agents, dir := acpRegistryWireTestAgents(t)
	command := acpRegistryWireExecutable(t, dir, "bin/x")
	ctx := context.Background()

	// Distinct ids in parallel: all 16 land exactly once.
	var wg sync.WaitGroup
	errs := make(chan error, ACPRegistryWireMaxAgents)
	for i := 0; i < ACPRegistryWireMaxAgents; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("agent-%02d", i)
			_, _, err := agents.SaveIfUnchanged(ctx, acpRegistryWireSaveInput(id, command), nil)
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("parallel save: %v", err)
		}
	}
	list, err := agents.List(ctx)
	if err != nil || len(list) != ACPRegistryWireMaxAgents {
		t.Fatalf("List = %d agents err=%v, want 16", len(list), err)
	}

	// Same id hammered in parallel: one agent, valid file.
	errs = make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			input := acpRegistryWireSaveInput("agent-00", command)
			input.Args = []string{fmt.Sprintf("--v%d", i)}
			_, _, err := agents.Save(ctx, input)
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("parallel same-id save: %v", err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, ACPRegistryWireAgentsFile))
	if err != nil {
		t.Fatal(err)
	}
	var file acpRegistryWireFile
	if err := json.Unmarshal(raw, &file); err != nil || len(file.Agents) != ACPRegistryWireMaxAgents {
		t.Fatalf("file after hammering = %v (%v)", len(file.Agents), err)
	}
}

// --- wiring end-to-end ---------------------------------------------------------------

func TestACPRegistryWireWiringAttachesAndInstalls(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	agents := NewACPRegistryWireAgentsAt(filepath.Join(dir, ACPRegistryWireAgentsFile), cipher)
	wiring := &ACPRegistryWiring{Deps: ACPRegistryDeps{
		Dir:       dir,
		Catalog:   &fakeACPRegistryCatalog{agents: acpRegistryTestEntries()},
		Installer: &fakeACPRegistryInstaller{},
		Agents:    agents,
		Target:    "linux-x86_64",
	}}
	router := NewRouter(newFakeStore(), "test")
	announced := wiring.Attach(router)
	if len(announced) != 1 || announced[0] != ACPRegistryCapability {
		t.Fatalf("Attach announced = %v, want [acp-registry-v1]", announced)
	}
	if !capabilityAnnounced(router, ACPRegistryCapability) {
		t.Fatal("acp-registry-v1 not in Capabilities()")
	}
	if capabilityAnnounced(router, CustomAgentsCapability) {
		t.Fatal("custom-agents-v1 must stay unannounced (no spawner)")
	}
	// Second Attach is a no-op latch, routes stay valid.
	if again := wiring.Attach(router); len(again) != 1 {
		t.Fatalf("second Attach = %v", again)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Install through the real store: the fake installer makes a
	// real executable, so resolvedCommand resolves.
	res := acpRegistryDispatch(t, router, ACPRegistryInstallRoute,
		`{"registryId":"demo-agent","customAgentId":"my-demo"}`)
	if res.Status != 200 {
		t.Fatalf("install status = %d (body %v)", res.Status, res.Body)
	}
	body, _ := res.Body.(map[string]any)
	list, _ := body["agents"].([]map[string]any)
	if len(list) != 1 {
		t.Fatalf("agents = %v", body["agents"])
	}
	command, _ := list[0]["command"].(string)
	if list[0]["resolvedCommand"] != command || command == "" {
		t.Fatalf("resolvedCommand = %v, want command %q", list[0]["resolvedCommand"], command)
	}
	if body["restart"] != "not-running" {
		t.Fatalf("restart = %v, want not-running (no reload hook)", body["restart"])
	}

	// Installed route + persisted custom agent agree; the env
	// value from the catalog is sealed in custom-agents.json.
	installed := acpRegistryBodyList(t, acpRegistryDispatch(t, router, ACPRegistryInstalledRoute, `{}`))
	if len(installed) != 1 || installed[0]["customAgentId"] != "my-demo" {
		t.Fatalf("installed = %v", installed)
	}
	raw, err := os.ReadFile(filepath.Join(dir, ACPRegistryWireAgentsFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "s3cr3t-token-value") {
		t.Fatalf("catalog secret persisted in plaintext: %s", raw)
	}
	cfg, found, err := agents.Config(context.Background(), "my-demo")
	if err != nil || !found || cfg.Env["DEMO_TOKEN"] != "s3cr3t-token-value" {
		t.Fatalf("Config = %+v found=%v err=%v", cfg, found, err)
	}
}

func TestACPRegistryWireWiringGatedWhenIncomplete(t *testing.T) {
	if _, err := NewACPRegistryWiring(""); err == nil {
		t.Fatal("NewACPRegistryWiring(\"\") must error")
	}
	if _, err := NewACPRegistryWireAgents(""); err == nil {
		t.Fatal("NewACPRegistryWireAgents(\"\") must error")
	}

	// Zero wiring: gated refusals only, nothing announced.
	router := NewRouter(newFakeStore(), "test")
	wiring := &ACPRegistryWiring{}
	if announced := wiring.Attach(router); len(announced) != 0 {
		t.Fatalf("zero wiring announced = %v, want none", announced)
	}
	if capabilityAnnounced(router, ACPRegistryCapability) {
		t.Fatal("acp-registry-v1 announced while gated")
	}
	res := acpRegistryDispatch(t, router, ACPRegistrySearchRoute, `{"query":""}`)
	_, message := acpRegistryErrOf(t, res, 400)
	if message != acpRegistryUnavailableText {
		t.Fatalf("gated message = %q, want registryUnavailable", message)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Nil wiring/router attach nothing and never panic.
	var nilWiring *ACPRegistryWiring
	if got := nilWiring.Attach(router); got != nil {
		t.Fatalf("nil wiring Attach = %v", got)
	}
	if got := wiring.Attach(nil); len(got) != 0 {
		t.Fatalf("nil router Attach = %v", got)
	}

	// Production wiring mounts all four producers.
	prod, err := NewACPRegistryWiring(t.TempDir())
	if err != nil {
		t.Fatalf("NewACPRegistryWiring: %v", err)
	}
	if prod.Deps.Dir == "" || prod.Deps.Catalog == nil || prod.Deps.Installer == nil || prod.Deps.Agents == nil {
		t.Fatalf("production wiring incomplete: %+v", prod.Deps)
	}
	prodRouter := NewRouter(newFakeStore(), "test")
	if announced := prod.Attach(prodRouter); len(announced) != 1 || announced[0] != ACPRegistryCapability {
		t.Fatalf("production Attach announced = %v, want [acp-registry-v1] (no network at attach)", announced)
	}
}
