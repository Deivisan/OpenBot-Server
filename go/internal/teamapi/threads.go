package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"unicode"
)

// decodeExactBody extracts the named keys from a request body that must
// be a JSON object carrying exactly those keys (the contract's `exact`
// decoder).
func decodeExactBody(body json.RawMessage, keys ...string) (map[string]json.RawMessage, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, errInvalid("request body must be a JSON object")
	}
	if len(raw) != len(keys) {
		return nil, errInvalid("request body has unexpected keys")
	}
	for _, key := range keys {
		if _, ok := raw[key]; !ok {
			return nil, errInvalid("request body is missing " + key)
		}
	}
	return raw, nil
}

// decodeStringField extracts a required string field that must be a valid
// identifier.
func decodeStringField(raw map[string]json.RawMessage, key string) (string, error) {
	var value string
	if err := json.Unmarshal(raw[key], &value); err != nil {
		return "", errInvalid(key + " must be a string")
	}
	if !validIdentifier(value) {
		return "", errInvalid("invalid " + key)
	}
	return value, nil
}

// decodeTaskRef extracts exactly {agentId, taskId} (the shared shape of
// the agent-tasks and agent-threads codecs).
func decodeTaskRef(body json.RawMessage) (agentID, taskID string, err error) {
	raw, err := decodeExactBody(body, "agentId", "taskId")
	if err != nil {
		return "", "", err
	}
	agentID, err = decodeStringField(raw, "agentId")
	if err != nil {
		return "", "", err
	}
	taskID, err = decodeStringField(raw, "taskId")
	if err != nil {
		return "", "", err
	}
	return agentID, taskID, nil
}

// decodeThreadTitle validates the rename title codec: trimmed,
// non-empty, at most 120 chars, no control or line-separator characters.
func decodeThreadTitle(raw map[string]json.RawMessage) (string, error) {
	var value string
	if err := json.Unmarshal(raw["title"], &value); err != nil {
		return "", errInvalid("title must be a string")
	}
	title := strings.TrimSpace(value)
	// The 120 bound is the contracts' string(120): JS .length, i.e.
	// UTF-16 units — an astral-heavy title must not slip past a
	// rune count and then break the app's snapshot validation.
	if title == "" || utf16Len(title) > 120 {
		return "", errInvalid("title is invalid")
	}
	for _, r := range title {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return "", errInvalid("title is invalid")
		}
	}
	return title, nil
}

// renameThread serves POST /v1/agent-threads/rename
// `{agentId, taskId, title}` -> `{}`.
func renameThread(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeExactBody(req.Body, "agentId", "taskId", "title")
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		taskID, err := decodeStringField(raw, "taskId")
		if err != nil {
			return Result{}, err
		}
		title, err := decodeThreadTitle(raw)
		if err != nil {
			return Result{}, err
		}
		threadID, err := store.ResolveTaskThread(ctx, agentID, taskID)
		if err != nil {
			return Result{}, err
		}
		if err := store.RenameThread(ctx, agentID, threadID, title); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// deleteThread serves POST /v1/agent-threads/delete
// `{agentId, taskId}` -> `{}`.
func deleteThread(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, taskID, err := decodeTaskRef(req.Body)
		if err != nil {
			return Result{}, err
		}
		threadID, err := store.ResolveTaskThread(ctx, agentID, taskID)
		if err != nil {
			return Result{}, err
		}
		if err := store.DeleteThread(ctx, agentID, threadID); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}
