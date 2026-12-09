// Custom-agent store behind the ACP registry seam (lane
// acp_registry_wire): the producer ACPRegistryCustomAgents that
// lane acp_registry left unwired, so WithACPRegistryCapabilities
// can announce acp-registry-v1 honestly.
//
// It mirrors the Bun pair:
//
//   - src/main/custom-agent-store.ts — CustomAgentStore persists
//     <userData>/custom-agents.json ({version:1, agents:[...]}) with
//     env values sealed through the secret cipher (base64 envelope
//     of JSON {"values":{...}}), mergeEnv on save (null input value
//     falls back to the saved value, missing ⇒ error), keepsSecret
//     shortcut when every env input is null and the names match,
//     the 16-agent limit, read-only mode when the file cannot be
//     parsed, and env values that fail to open degrade to nil.
//   - src/main/custom-agent-changes.ts — saveIfUnchanged binding
//     rule (current must match expected by command+args, presence
//     must match), the env rewrite for an existing agent (new names
//     keep their input, saved names are re-sent as null), name/
//     usagePrompt preserved from the current agent, the new-ID
//     validity rule, remove-not-saved, and the reload result
//     (restarted | skipped-busy | not-running).
//
// Deliberate divergences, stated plainly:
//
//   - Runtime reload: the Bun AgentService.reloadCustomAgents
//     restarts the live ACP provider process. The Go host has no
//     such reload today, so Reload is an optional injected hook;
//     nil means "not-running" (nothing live to restart — never a
//     fabricated "restarted"). The coordinator wires the real
//     reload behind the same hook when a spawner lands.
//   - Command resolution (ResolvedCommand): the Bun resolves
//     against the login-shell PATH; this port uses the process
//     PATH (exec.LookPath) plus ~/ expansion and executable-file
//     checks, and yields nil on any failure like the Bun list.
//   - custom-agents-v1 stays gated: this store backs only the
//     registry seam. It does not announce custom-agents-v1 and
//     registers no custom-agents routes (misc_admin owns those
//     gated refusals until a spawner exists on this host).
//
// The file is re-read on every operation under one mutex (the Bun
// semaphore), so concurrent installs/removals and external edits
// cannot diverge from disk. At most 16 agents exist, so the cost
// is negligible.
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// ACPRegistryWireAgentsFile is the Bun custom-agent file name
// (custom-agent-store.ts CUSTOM_AGENTS_FILE), under userData.
const ACPRegistryWireAgentsFile = "custom-agents.json"

// ACPRegistryWireMaxAgents is CUSTOM_AGENT_LIMITS.agents (16);
// the custom-agents-v1 wire codec caps the list at the same 16.
const ACPRegistryWireMaxAgents = 16

// Bun source texts (packages/i18n/src/messages/en/error/provider.ts
// @ fork pin 5221b9a222), pinned verbatim.
const (
	acpRegistryWireReadOnlyText    = "The saved custom agents were written by a newer version of OpenBot, or the file cannot be read. Update OpenBot to change them."
	acpRegistryWireNoSecureText    = "This computer has no secure storage, so environment values cannot be saved. Remove them and try again."
	acpRegistryWireNotSavedText    = "This custom agent is not saved. Refresh the list and try again."
	acpRegistryWireTooManyText     = "You can save at most 16 custom agents."
	acpRegistryWireEnvInvalidText  = "A variable name must be letters, digits or `_`, and not start with a digit. Use each name once, at most 16 names."
	acpRegistryWireCommandInvalid  = "The command must be a full path, a path that starts with ~/, or a command name with no spaces."
	acpRegistryWireArgsInvalidText = "An argument cannot contain a line break. Use at most 32 arguments."
	acpRegistryWireEnvMissingTmpl  = "Enter a value for %s."
)

// Sentinel failures, exported so tests/coordinator can match with
// errors.Is instead of comparing message text.
var (
	// ErrACPRegistryWireBindingChanged: expected/current mismatch
	// in SaveIfUnchanged (Bun registryBindingChanged).
	ErrACPRegistryWireBindingChanged = errors.New(acpRegistryBindingChangedText)
	// ErrACPRegistryWireNotSaved: Remove of an unknown id.
	ErrACPRegistryWireNotSaved = errors.New(acpRegistryWireNotSavedText)
	// ErrACPRegistryWireReadOnly: the file is unparseable/newer;
	// mutations are refused like the Bun read-only store.
	ErrACPRegistryWireReadOnly = errors.New(acpRegistryWireReadOnlyText)
	// ErrACPRegistryWireNoSecureStorage: env values present but
	// no cipher can seal them.
	ErrACPRegistryWireNoSecureStorage = errors.New(acpRegistryWireNoSecureText)
)

// ACPRegistryWireCipher seals/opens env values (the Bun
// CustomProviderCipher subset used by CustomAgentStore). The
// production value is *store.Cipher (base64 obk1 envelope, the
// same on-disk form as the Bun secret field). Nil means values
// cannot be persisted.
type ACPRegistryWireCipher interface {
	Seal(plaintext string) (string, error)
	Open(sealed string) (string, error)
}

// ACPRegistryWireRestart values, oneOf in both wire codecs.
const (
	ACPRegistryWireRestarted   = "restarted"
	ACPRegistryWireSkippedBusy = "skipped-busy"
	ACPRegistryWireNotRunning  = "not-running"
)

// ACPRegistryWireAgents is the file-backed ACPRegistryCustomAgents
// producer. Zero value is unusable (Path required); build it with
// NewACPRegistryWireAgents or NewACPRegistryWireAgentsAt. All
// methods are safe for concurrent use.
type ACPRegistryWireAgents struct {
	// Path is the custom-agents.json file path.
	Path string
	// Cipher seals env values; nil refuses to persist values.
	Cipher ACPRegistryWireCipher
	// Reload, when set, runs after a persisted save/remove and
	// returns the restart outcome (restarted | skipped-busy |
	// not-running). Nil means not-running. A reload error is
	// returned after the mutation has persisted, mirroring the
	// Bun order (store write, then reload).
	Reload func(ctx context.Context) (string, error)
	// Resolve maps a stored command to its resolved executable
	// for summaries; nil uses the default resolver.
	Resolve func(command string) *string

	mu sync.Mutex
}

// Compile-time seam check.
var _ ACPRegistryCustomAgents = (*ACPRegistryWireAgents)(nil)

// NewACPRegistryWireAgents builds the store for userData dir with
// the production obk1 cipher (creating the key file when absent,
// like every other Go store). dir empty is an error: an unwired
// store must never silently write beside the process.
func NewACPRegistryWireAgents(dir string) (*ACPRegistryWireAgents, error) {
	if dir == "" {
		return nil, errors.New("acp registry wire: userData dir is empty")
	}
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		return nil, fmt.Errorf("acp registry wire: secret cipher: %w", err)
	}
	return &ACPRegistryWireAgents{
		Path:   filepath.Join(dir, ACPRegistryWireAgentsFile),
		Cipher: cipher,
	}, nil
}

// NewACPRegistryWireAgentsAt builds the store at an explicit file
// path with an explicit cipher (nil allowed). Tests and the
// coordinator use it when the cipher or path is already owned.
func NewACPRegistryWireAgentsAt(path string, cipher ACPRegistryWireCipher) *ACPRegistryWireAgents {
	return &ACPRegistryWireAgents{Path: path, Cipher: cipher}
}

// --- stored shape (custom-agent-store.ts entrySchema/fileSchema) --

type acpRegistryWireStored struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Command     string   `json:"command"`
	Args        []string `json:"args"`
	EnvNames    []string `json:"envNames"`
	UsagePrompt *string  `json:"usagePrompt"`
	Secret      *string  `json:"secret"`
}

type acpRegistryWireFile struct {
	Version int                     `json:"version"`
	Agents  []acpRegistryWireStored `json:"agents"`
}

type acpRegistryWireLoaded struct {
	stored acpRegistryWireStored
	values map[string]string // nil when unsealed/absent/unopenable
}

func acpRegistryWireCopyStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func acpRegistryWireCopyPrompt(in *string) *string {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

// acpRegistryWireNormalizePrompt mirrors the fileSchema transform:
// a bounded, non-blank, single-line prompt survives trimmed;
// anything else becomes null.
func acpRegistryWireNormalizePrompt(in *string) *string {
	if in == nil {
		return nil
	}
	if utf16Len(*in) > 256 {
		return nil
	}
	trimmed := strings.TrimSpace(*in)
	if trimmed == "" || strings.ContainsAny(*in, "\x00\r\n") {
		return nil
	}
	return &trimmed
}

// loadLocked reads and opens the file. A missing file is an empty
// store. An unparseable or wrong-version file is read-only with no
// entries (Bun load), reported via readOnly so List stays empty
// and mutations fail with ErrACPRegistryWireReadOnly.
func (a *ACPRegistryWireAgents) loadLocked() ([]acpRegistryWireLoaded, bool, error) {
	if a.Path == "" {
		return nil, false, errors.New("acp registry wire: agents file path is empty")
	}
	data, err := os.ReadFile(a.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []acpRegistryWireLoaded{}, false, nil
		}
		return nil, false, err
	}
	var file acpRegistryWireFile
	if err := json.Unmarshal(data, &file); err != nil || file.Version != 1 || file.Agents == nil {
		return nil, true, nil
	}
	out := make([]acpRegistryWireLoaded, 0, len(file.Agents))
	for _, stored := range file.Agents {
		if stored.ID == "" || stored.Command == "" {
			return nil, true, nil
		}
		stored.Args = acpRegistryWireCopyStrings(stored.Args)
		stored.EnvNames = acpRegistryWireCopyStrings(stored.EnvNames)
		stored.UsagePrompt = acpRegistryWireNormalizePrompt(stored.UsagePrompt)
		out = append(out, acpRegistryWireLoaded{stored: stored, values: a.openValues(stored.Secret)})
	}
	return out, false, nil
}

// openValues decrypts one sealed secret; every failure degrades
// to nil values (Bun #openSecret catch), keeping envNames intact.
func (a *ACPRegistryWireAgents) openValues(secret *string) map[string]string {
	if secret == nil || *secret == "" || a.Cipher == nil {
		return nil
	}
	plain, err := a.Cipher.Open(*secret)
	if err != nil {
		return nil
	}
	var doc struct {
		Values map[string]string `json:"values"`
	}
	if err := json.Unmarshal([]byte(plain), &doc); err != nil || doc.Values == nil {
		return nil
	}
	out := make(map[string]string, len(doc.Values))
	for k, v := range doc.Values {
		out[k] = v
	}
	return out
}

func (a *ACPRegistryWireAgents) writeLocked(entries []acpRegistryWireLoaded) error {
	file := acpRegistryWireFile{Version: 1, Agents: make([]acpRegistryWireStored, 0, len(entries))}
	for _, entry := range entries {
		file.Agents = append(file.Agents, entry.stored)
	}
	// 0600: the file carries sealed env values and names.
	return store.WriteJSONAtomic(a.Path, file, 0o600)
}

func (a *ACPRegistryWireAgents) summaryLocked(entry acpRegistryWireLoaded) ACPRegistryAgent {
	resolve := a.Resolve
	if resolve == nil {
		resolve = acpRegistryWireResolveDefault
	}
	return ACPRegistryAgent{
		ID:              entry.stored.ID,
		Name:            entry.stored.Name,
		Command:         entry.stored.Command,
		Args:            acpRegistryWireCopyStrings(entry.stored.Args),
		EnvNames:        acpRegistryWireCopyStrings(entry.stored.EnvNames),
		UsagePrompt:     acpRegistryWireCopyPrompt(entry.stored.UsagePrompt),
		ResolvedCommand: resolve(entry.stored.Command),
	}
}

func (a *ACPRegistryWireAgents) summariesLocked(entries []acpRegistryWireLoaded) []ACPRegistryAgent {
	out := make([]ACPRegistryAgent, 0, len(entries))
	for _, entry := range entries {
		out = append(out, a.summaryLocked(entry))
	}
	return out
}

func acpRegistryWireIndex(entries []acpRegistryWireLoaded, id string) int {
	for i := range entries {
		if entries[i].stored.ID == id {
			return i
		}
	}
	return -1
}

func acpRegistryWireCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// restartLocked runs the optional reload hook and validates its
// outcome against the wire oneOf; nil hook is honestly not-running.
func (a *ACPRegistryWireAgents) restartLocked(ctx context.Context) (string, error) {
	if a.Reload == nil {
		return ACPRegistryWireNotRunning, nil
	}
	restart, err := a.Reload(ctx)
	if err != nil {
		return "", err
	}
	switch restart {
	case ACPRegistryWireRestarted, ACPRegistryWireSkippedBusy, ACPRegistryWireNotRunning:
		return restart, nil
	default:
		return "", fmt.Errorf("acp registry wire: reload returned invalid restart %q", restart)
	}
}

// List implements ACPRegistryCustomAgents.
func (a *ACPRegistryWireAgents) List(ctx context.Context) ([]ACPRegistryAgent, error) {
	ctx = acpRegistryWireCtx(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	entries, _, err := a.loadLocked()
	if err != nil {
		return nil, err
	}
	return a.summariesLocked(entries), nil
}

// Get returns one summary by id. The registry seam has no Get;
// the coordinator's future spawner and tests use it. Missing is
// (zero, false, nil), never an error.
func (a *ACPRegistryWireAgents) Get(ctx context.Context, id string) (ACPRegistryAgent, bool, error) {
	ctx = acpRegistryWireCtx(ctx)
	if err := ctx.Err(); err != nil {
		return ACPRegistryAgent{}, false, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	entries, _, err := a.loadLocked()
	if err != nil {
		return ACPRegistryAgent{}, false, err
	}
	if idx := acpRegistryWireIndex(entries, id); idx >= 0 {
		return a.summaryLocked(entries[idx]), true, nil
	}
	return ACPRegistryAgent{}, false, nil
}

// ACPRegistryWireAgentConfig is one stored agent with its env
// values opened — the Bun CustomAgentConfig shape a spawner
// consumes. Values never appear in summaries or on the wire.
type ACPRegistryWireAgentConfig struct {
	ID          string
	Name        string
	Command     string
	Args        []string
	Env         map[string]string
	UsagePrompt *string
}

// Config returns the opened config for id (spawn producer input).
// Missing is (zero, false, nil).
func (a *ACPRegistryWireAgents) Config(ctx context.Context, id string) (ACPRegistryWireAgentConfig, bool, error) {
	ctx = acpRegistryWireCtx(ctx)
	if err := ctx.Err(); err != nil {
		return ACPRegistryWireAgentConfig{}, false, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	entries, _, err := a.loadLocked()
	if err != nil {
		return ACPRegistryWireAgentConfig{}, false, err
	}
	idx := acpRegistryWireIndex(entries, id)
	if idx < 0 {
		return ACPRegistryWireAgentConfig{}, false, nil
	}
	entry := entries[idx]
	env := make(map[string]string, len(entry.values))
	for k, v := range entry.values {
		if containsString(entry.stored.EnvNames, k) {
			env[k] = v
		}
	}
	return ACPRegistryWireAgentConfig{
		ID:          entry.stored.ID,
		Name:        entry.stored.Name,
		Command:     entry.stored.Command,
		Args:        acpRegistryWireCopyStrings(entry.stored.Args),
		Env:         env,
		UsagePrompt: acpRegistryWireCopyPrompt(entry.stored.UsagePrompt),
	}, true, nil
}

// SaveIfUnchanged implements ACPRegistryCustomAgents (Bun
// CustomAgentChanges.saveIfUnchanged + store save).
func (a *ACPRegistryWireAgents) SaveIfUnchanged(ctx context.Context, input ACPRegistrySaveInput, expected *ACPRegistryAgent) ([]ACPRegistryAgent, string, error) {
	return a.save(ctx, input, expected, true)
}

// Save is the binding-free save (Bun CustomAgentChanges.save):
// same store semantics without the expected-current rule. The
// registry seam does not need it; the future custom-agents
// producer does.
func (a *ACPRegistryWireAgents) Save(ctx context.Context, input ACPRegistrySaveInput) ([]ACPRegistryAgent, string, error) {
	return a.save(ctx, input, nil, false)
}

var acpRegistryWireEnvNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var acpRegistryWireCommandNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

// acpRegistryWireCommandFormValid mirrors agentCommandForm:
// non-empty bounded command without CRLF/NUL or surrounding space,
// either ~/..., an absolute path (or windows drive), or a bare
// command name.
func acpRegistryWireCommandFormValid(command string) bool {
	if command == "" || utf16Len(command) > 1024 {
		return false
	}
	if strings.ContainsAny(command, "\x00\r\n") || command != strings.TrimSpace(command) {
		return false
	}
	if strings.HasPrefix(command, "~/") {
		return true
	}
	if filepath.IsAbs(command) {
		return true
	}
	if runtime.GOOS == "windows" && len(command) >= 3 &&
		((command[0] >= 'a' && command[0] <= 'z') || (command[0] >= 'A' && command[0] <= 'Z')) &&
		command[1] == ':' && (command[2] == '\\' || command[2] == '/') {
		return true
	}
	return acpRegistryWireCommandNamePattern.MatchString(command)
}

// assertACPRegistryWireArgs mirrors assertAgentArgs (32 args max,
// each bounded and single-line).
func assertACPRegistryWireArgs(args []string) error {
	if len(args) > 32 {
		return errors.New(acpRegistryWireArgsInvalidText)
	}
	for _, arg := range args {
		if utf16Len(arg) > 1024 || strings.ContainsAny(arg, "\x00\r\n") {
			return errors.New(acpRegistryWireArgsInvalidText)
		}
	}
	return nil
}

func acpRegistryWireSameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (a *ACPRegistryWireAgents) save(ctx context.Context, input ACPRegistrySaveInput, expected *ACPRegistryAgent, binding bool) ([]ACPRegistryAgent, string, error) {
	ctx = acpRegistryWireCtx(ctx)
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if err := assertACPRegistryWireArgs(input.Args); err != nil {
		return nil, "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	entries, readOnly, err := a.loadLocked()
	if err != nil {
		return nil, "", err
	}
	if readOnly {
		return nil, "", ErrACPRegistryWireReadOnly
	}
	idx := acpRegistryWireIndex(entries, input.ID)
	var current *acpRegistryWireLoaded
	if idx >= 0 {
		current = &entries[idx]
	}
	if binding {
		// Bun saveIfUnchanged: presence must match expected,
		// then command and args must be unchanged.
		if (current == nil) != (expected == nil) {
			return nil, "", ErrACPRegistryWireBindingChanged
		}
		if current != nil && expected != nil {
			if current.stored.Command != expected.Command || !acpRegistryWireSameStrings(current.stored.Args, expected.Args) {
				return nil, "", ErrACPRegistryWireBindingChanged
			}
		}
	}
	// Bun Changes.save: a non-new id is only editable when saved.
	if !acpIsNewCustomAgentID(input.ID) && current == nil {
		return nil, "", errors.New(acpCustomAgentIDInvalidText)
	}
	if !acpRegistryWireCommandFormValid(input.Command) {
		return nil, "", errors.New(acpRegistryWireCommandInvalid)
	}
	if current == nil && len(entries) >= ACPRegistryWireMaxAgents {
		return nil, "", errors.New(acpRegistryWireTooManyText)
	}

	// Effective input: saveIfUnchanged preserves name/prompt of
	// the current agent and rewrites env (new names keep their
	// input value, saved names are re-sent null so mergeEnv
	// falls back to the sealed values).
	effective := input
	if binding && current != nil {
		effective.Name = current.stored.Name
		effective.UsagePrompt = acpRegistryWireCopyPrompt(current.stored.UsagePrompt)
		rewritten := make([]ACPRegistryEnvInput, 0, len(input.Env)+len(current.stored.EnvNames))
		for _, entry := range input.Env {
			if !containsString(current.stored.EnvNames, entry.Name) {
				rewritten = append(rewritten, entry)
			}
		}
		for _, name := range current.stored.EnvNames {
			rewritten = append(rewritten, ACPRegistryEnvInput{Name: name, Value: nil})
		}
		effective.Env = rewritten
	}
	if err := acpRegistryWireValidateEnv(effective.Env); err != nil {
		return nil, "", err
	}

	envNames := make([]string, 0, len(effective.Env))
	allNull := true
	for _, entry := range effective.Env {
		envNames = append(envNames, entry.Name)
		if entry.Value != nil {
			allNull = false
		}
	}
	var sealed *string
	var values map[string]string
	keepsSecret := current != nil && allNull && acpRegistryWireSameStrings(envNames, current.stored.EnvNames)
	if keepsSecret {
		sealed = current.stored.Secret
		values = current.values
	} else {
		merged, err := acpRegistryWireMergeEnv(effective.Env, currentValues(current))
		if err != nil {
			return nil, "", err
		}
		if len(merged) > 0 {
			values = merged
			if a.Cipher == nil {
				return nil, "", ErrACPRegistryWireNoSecureStorage
			}
			payload, err := json.Marshal(map[string]any{"values": merged})
			if err != nil {
				return nil, "", err
			}
			sealedText, err := a.Cipher.Seal(string(payload))
			if err != nil {
				return nil, "", err
			}
			sealed = &sealedText
		}
	}
	next := acpRegistryWireLoaded{
		stored: acpRegistryWireStored{
			ID:          input.ID,
			Name:        effective.Name,
			Command:     input.Command,
			Args:        acpRegistryWireCopyStrings(input.Args),
			EnvNames:    envNames,
			UsagePrompt: acpRegistryWireNormalizePrompt(effective.UsagePrompt),
			Secret:      sealed,
		},
		values: values,
	}
	var updated []acpRegistryWireLoaded
	if current != nil {
		updated = make([]acpRegistryWireLoaded, len(entries))
		copy(updated, entries)
		updated[idx] = next
	} else {
		updated = append(append([]acpRegistryWireLoaded{}, entries...), next)
	}
	if err := a.writeLocked(updated); err != nil {
		return nil, "", err
	}
	agents := a.summariesLocked(updated)
	restart, err := a.restartLocked(ctx)
	if err != nil {
		// Persisted, but reload failed — the Bun failure shape;
		// registry rollback re-lists to undo.
		return agents, "", err
	}
	return agents, restart, nil
}

func currentValues(current *acpRegistryWireLoaded) map[string]string {
	if current == nil {
		return nil
	}
	return current.values
}

// acpRegistryWireMergeEnv mirrors mergeEnv: a null input value
// falls back to the saved value; still missing is an error.
func acpRegistryWireMergeEnv(env []ACPRegistryEnvInput, saved map[string]string) (map[string]string, error) {
	if len(env) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(env))
	for _, entry := range env {
		value := entry.Value
		if value == nil {
			if savedValue, ok := saved[entry.Name]; ok {
				v := savedValue
				value = &v
			}
		}
		if value == nil {
			return nil, fmt.Errorf(acpRegistryWireEnvMissingTmpl, entry.Name)
		}
		out[entry.Name] = *value
	}
	return out, nil
}

func acpRegistryWireValidateEnv(env []ACPRegistryEnvInput) error {
	if len(env) > 16 {
		return errors.New(acpRegistryWireEnvInvalidText)
	}
	seen := make(map[string]bool, len(env))
	for _, entry := range env {
		if !acpRegistryWireEnvNamePattern.MatchString(entry.Name) || utf16Len(entry.Name) > 128 || seen[entry.Name] {
			return errors.New(acpRegistryWireEnvInvalidText)
		}
		seen[entry.Name] = true
		if entry.Value != nil && utf16Len(*entry.Value) > 4096 {
			return errors.New(acpRegistryWireEnvInvalidText)
		}
	}
	return nil
}

// Remove implements ACPRegistryCustomAgents (Bun remove: must be
// saved, then store removal, then reload).
func (a *ACPRegistryWireAgents) Remove(ctx context.Context, id string) ([]ACPRegistryAgent, string, error) {
	ctx = acpRegistryWireCtx(ctx)
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	entries, readOnly, err := a.loadLocked()
	if err != nil {
		return nil, "", err
	}
	if readOnly {
		return nil, "", ErrACPRegistryWireReadOnly
	}
	idx := acpRegistryWireIndex(entries, id)
	if idx < 0 {
		return nil, "", ErrACPRegistryWireNotSaved
	}
	updated := make([]acpRegistryWireLoaded, 0, len(entries)-1)
	updated = append(updated, entries[:idx]...)
	updated = append(updated, entries[idx+1:]...)
	if err := a.writeLocked(updated); err != nil {
		return nil, "", err
	}
	agents := a.summariesLocked(updated)
	restart, err := a.restartLocked(ctx)
	if err != nil {
		return agents, "", err
	}
	return agents, restart, nil
}

// --- default command resolution ------------------------------------

func acpRegistryWireIsExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode().Perm()&0o111 != 0
}

// acpRegistryWireResolveDefault mirrors resolveAgentCommand's
// forms (path / ~/home / bare name) except the search PATH is the
// process PATH, not the Bun login-shell PATH.
func acpRegistryWireResolveDefault(command string) *string {
	if !acpRegistryWireCommandFormValid(command) {
		return nil
	}
	if strings.HasPrefix(command, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return nil
		}
		candidate := filepath.Join(home, filepath.FromSlash(command[2:]))
		if acpRegistryWireIsExecutable(candidate) {
			return &candidate
		}
		return nil
	}
	if filepath.IsAbs(command) || (runtime.GOOS == "windows" && len(command) >= 3 && command[1] == ':') {
		if acpRegistryWireIsExecutable(command) {
			cmd := command
			return &cmd
		}
		return nil
	}
	resolved, err := exec.LookPath(command)
	if err != nil {
		return nil
	}
	return &resolved
}
