package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// SessionSettingsACP is the ACP surface the session-settings producer
// needs: the cached `configOptions` of the live session and the
// `session/set_config_option` call. *acp.Client satisfies it.
type SessionSettingsACP interface {
	ConfigOptions() any
	SetConfigOption(ctx context.Context, configID string, value any, cwd string) (json.RawMessage, error)
}

var _ SessionSettingsACP = (*acp.Client)(nil)

// SessionSettings is the agent-session-settings-v1 producer: the ACP
// `configOptions` snapshot plus this agent's persisted overrides. It
// mirrors the Rust host (`crates/openbot-rpc/src/rpc.rs`,
// "agent session settings"): options come from the cached ACP snapshot,
// overrides live in `<userData>/settings/session-settings.json`, `set`
// applies through `session/set_config_option`, and `reset` drops the
// override. The coordinator wires it into the router with
// Router.WithSessionSettings; until then the three routes answer an
// honest 400 and the capability stays unannounced.
type SessionSettings struct {
	ACP SessionSettingsACP
	// Store answers agent existence and the `model` column for the
	// providerIdentity derivation.
	Store Store
	// Dir is the userData directory; overrides live in
	// <Dir>/settings/session-settings.json.
	Dir string
	// Cwd is the workdir passed to ACP set_config_option (the host
	// workdir, mirroring the Rust host's ctx.workdir).
	Cwd string
}

// sessionSettingsPath is the overrides file. When userData is a file (the
// DB itself) the settings live next to it, mirroring the Rust host.
func sessionSettingsPath(dir string) string {
	if info, err := os.Stat(dir); err == nil && !info.IsDir() {
		dir = filepath.Dir(dir)
	}
	return filepath.Join(dir, "settings", "session-settings.json")
}

// loadSessionSettingOverrides reads all persisted overrides:
// {agentId: {settingId: bool|string}}. A missing or corrupt file reads
// as empty (never an error), mirroring the Rust host. Entries whose value
// is not a bool or a string are dropped: only set() ever writes the file,
// so anything else is hand-edited damage.
func loadSessionSettingOverrides(dir string) map[string]map[string]any {
	var raw map[string]map[string]any
	if err := store.ReadJSON(sessionSettingsPath(dir), &raw); err != nil {
		return map[string]map[string]any{}
	}
	out := make(map[string]map[string]any, len(raw))
	for agentID, mine := range raw {
		kept := make(map[string]any, len(mine))
		for id, value := range mine {
			switch value.(type) {
			case bool, string:
				kept[id] = value
			}
		}
		if len(kept) > 0 {
			out[agentID] = kept
		}
	}
	return out
}

// saveSessionSettingOverrides persists all overrides atomically (temp +
// fsync + rename, 0600), like the Rust host.
func saveSessionSettingOverrides(dir string, all map[string]map[string]any) error {
	if err := store.WriteJSONAtomic(sessionSettingsPath(dir), all, 0o600); err != nil {
		return &Error{Code: "host_error", Message: "session settings unavailable", Status: 500}
	}
	return nil
}

// agentSessionSettingOverrides returns one agent's persisted overrides
// (an empty, non-nil map when none).
func agentSessionSettingOverrides(dir, agentID string) map[string]any {
	all := loadSessionSettingOverrides(dir)
	mine, ok := all[agentID]
	if !ok {
		return map[string]any{}
	}
	return mine
}

// sessionSettingsProviderIdentity derives the codec's providerIdentity
// from the agent's model column: the provider before the first '/';
// `acp:<custom>` for acp-provider agents (the Rust host runs a single
// ACP agent, so anything not explicitly another provider is `acp:`).
func sessionSettingsProviderIdentity(model string) string {
	parts := strings.Split(model, "/")
	provider := parts[0]
	if provider == "" || provider == "acp" {
		custom := ""
		if len(parts) > 1 {
			custom = parts[1]
		}
		return "acp:" + custom
	}
	return provider
}

// findSnapshotOption finds one option of the snapshot by id.
func findSnapshotOption(options []any, id string) map[string]any {
	for _, raw := range options {
		option, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if optionID, _ := option["id"].(string); optionID == id {
			return option
		}
	}
	return nil
}

// validSessionSettingValue checks the value against the snapshot option:
// a boolean option takes a bool, a select option takes a string that is
// one of its choices. Anything else is invalid (Bun
// `sessionSettingInvalid`).
func validSessionSettingValue(option map[string]any, value any) bool {
	kind, _ := option["type"].(string)
	switch kind {
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "select":
		text, ok := value.(string)
		if !ok {
			return false
		}
		choices, _ := option["options"].([]any)
		for _, raw := range choices {
			choice, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if v, _ := choice["value"].(string); v == text {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// requireAgent validates the agent id and checks the agent exists in the
// projection (404 otherwise, Bun parity).
func (s *SessionSettings) requireAgent(ctx context.Context, agentID string) error {
	if !validIdentifier(agentID) {
		return errInvalid("agentId is required")
	}
	_, found, err := s.Store.Agent(ctx, agentID)
	if err != nil {
		return err
	}
	if !found {
		return errAgentNotFound()
	}
	return nil
}

// body assembles the response shared by read/set/reset:
// {agentId, providerIdentity, pending, overrides, options}. options is
// the ACP configOptions snapshot (empty when no live session yet, so the
// settings screen renders with whatever was saved locally); pending is
// true when any persisted override differs from the live snapshot (or
// its option is missing from it).
func (s *SessionSettings) body(ctx context.Context, agentID string) (map[string]any, error) {
	overrides := agentSessionSettingOverrides(s.Dir, agentID)
	options := acp.SessionSettingsSnapshot(s.ACP.ConfigOptions())
	if options == nil {
		options = []any{}
	}
	pending := false
	for id, value := range overrides {
		option := findSnapshotOption(options, id)
		if option == nil {
			pending = true
			break
		}
		if current, _ := option["currentValue"]; current != value {
			pending = true
			break
		}
	}
	model, err := s.Store.AgentModel(ctx, agentID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"agentId":          agentID,
		"providerIdentity": sessionSettingsProviderIdentity(model),
		"pending":          pending,
		"overrides":        overrides,
		"options":          options,
	}, nil
}

// read serves POST /v1/admin/agents/session-settings {agentId}. It never
// touches the ACP process: the snapshot comes from the cached
// configOptions, so read works before the agent ever started.
func (s *SessionSettings) read(ctx context.Context, agentID string) (map[string]any, error) {
	if err := s.requireAgent(ctx, agentID); err != nil {
		return nil, err
	}
	return s.body(ctx, agentID)
}

// set serves POST /v1/admin/agents/session-settings/set
// {agentId, settingId, value}. It validates the setting against the live
// snapshot, persists the override, and applies it live through ACP. A
// transport failure keeps the persisted override (it re-applies on the
// next session; `pending` stays true) and is logged, not failed.
func (s *SessionSettings) set(ctx context.Context, agentID, settingID string, value any) (map[string]any, error) {
	if err := s.requireAgent(ctx, agentID); err != nil {
		return nil, err
	}
	if settingID == "" || utf16Len(settingID) > 256 {
		return nil, errInvalid("settingId is invalid")
	}
	options := acp.SessionSettingsSnapshot(s.ACP.ConfigOptions())
	option := findSnapshotOption(options, settingID)
	if option == nil {
		return nil, errInvalid("session setting is unavailable")
	}
	if !validSessionSettingValue(option, value) {
		return nil, errInvalid("session setting value is invalid")
	}
	all := loadSessionSettingOverrides(s.Dir)
	mine, ok := all[agentID]
	if !ok {
		mine = map[string]any{}
	}
	if len(mine) >= 64 {
		if _, exists := mine[settingID]; !exists {
			return nil, errInvalid("session setting overrides are full")
		}
	}
	mine[settingID] = value
	all[agentID] = mine
	if err := saveSessionSettingOverrides(s.Dir, all); err != nil {
		return nil, err
	}
	if _, err := s.ACP.SetConfigOption(ctx, settingID, value, s.Cwd); err != nil {
		fmt.Fprintf(os.Stderr, "teamapi: session setting %s not applied live: %v\n", settingID, err)
	}
	return s.body(ctx, agentID)
}

// reset serves POST /v1/admin/agents/session-settings/reset
// {agentId, settingId}. It drops the override; unknown setting ids are a
// no-op success (the Bun host deletes unconditionally). No ACP call: the
// response re-reads the snapshot so currentValue falls back to the
// session default on the next read.
func (s *SessionSettings) reset(ctx context.Context, agentID, settingID string) (map[string]any, error) {
	if err := s.requireAgent(ctx, agentID); err != nil {
		return nil, err
	}
	if settingID == "" || utf16Len(settingID) > 256 {
		return nil, errInvalid("settingId is invalid")
	}
	all := loadSessionSettingOverrides(s.Dir)
	if mine, ok := all[agentID]; ok {
		delete(mine, settingID)
		if len(mine) == 0 {
			delete(all, agentID)
		} else {
			all[agentID] = mine
		}
		if err := saveSessionSettingOverrides(s.Dir, all); err != nil {
			return nil, err
		}
	}
	return s.body(ctx, agentID)
}

// decodeSettingID extracts a settingId: a string, non-empty, at most 256
// UTF-16 units (the codec's `settingId` decoder counts JS .length).
func decodeSettingID(raw map[string]json.RawMessage) (string, error) {
	var value string
	if err := json.Unmarshal(raw["settingId"], &value); err != nil {
		return "", errInvalid("settingId must be a string")
	}
	if value == "" || utf16Len(value) > 256 {
		return "", errInvalid("settingId is invalid")
	}
	return value, nil
}

// decodeSettingValue extracts the set value: a boolean, or a string of at
// most 4096 UTF-16 units (the codec's `value` decoder). Decoded through
// `any` so JSON null and numbers are rejected instead of silently
// becoming false.
func decodeSettingValue(raw map[string]json.RawMessage) (any, error) {
	var value any
	if err := json.Unmarshal(raw["value"], &value); err != nil {
		return nil, errInvalid("value is invalid")
	}
	switch v := value.(type) {
	case bool:
		return v, nil
	case string:
		if utf16Len(v) > 4096 {
			return nil, errInvalid("value is invalid")
		}
		return v, nil
	default:
		return nil, errInvalid("value is invalid")
	}
}

// readSessionSettings serves POST /v1/admin/agents/session-settings.
func readSessionSettings(s *SessionSettings) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, err := decodeAgentID(req.Body)
		if err != nil {
			return Result{}, err
		}
		body, err := s.read(ctx, agentID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: 200, Body: body}, nil
	}
}

// setSessionSetting serves POST /v1/admin/agents/session-settings/set.
func setSessionSetting(s *SessionSettings) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeExactBody(req.Body, "agentId", "settingId", "value")
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		settingID, err := decodeSettingID(raw)
		if err != nil {
			return Result{}, err
		}
		value, err := decodeSettingValue(raw)
		if err != nil {
			return Result{}, err
		}
		body, err := s.set(ctx, agentID, settingID, value)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: 200, Body: body}, nil
	}
}

// resetSessionSetting serves POST /v1/admin/agents/session-settings/reset.
func resetSessionSetting(s *SessionSettings) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeExactBody(req.Body, "agentId", "settingId")
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		settingID, err := decodeSettingID(raw)
		if err != nil {
			return Result{}, err
		}
		body, err := s.reset(ctx, agentID, settingID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: 200, Body: body}, nil
	}
}

// WithSessionSettings attaches the session-settings producer to the three
// agent-session-settings-v1 routes and announces the capability. Call it
// once at startup, after NewRouter, with the live ACP client, the store,
// the userData directory and the host workdir. Until it is called the
// routes answer an honest 400 and the capability stays unannounced.
func (r *Router) WithSessionSettings(s *SessionSettings) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.routes {
		switch r.routes[i].Pattern {
		case "/v1/admin/agents/session-settings":
			r.routes[i].Handler = readSessionSettings(s)
		case "/v1/admin/agents/session-settings/set":
			r.routes[i].Handler = setSessionSetting(s)
		case "/v1/admin/agents/session-settings/reset":
			r.routes[i].Handler = resetSessionSetting(s)
		}
	}
	for i := range r.defs {
		if r.defs[i].Name == "agent-session-settings-v1" {
			r.defs[i].Announced = true
		}
	}
}
