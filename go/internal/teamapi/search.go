package teamapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf16"
)

// Thread message search — `thread-message-search-v1`
// (`POST /v1/messages/search-threads`): `{query, agentId?, cursor?,
// limit?}` -> `{results: [{agentId, message, taskId}], total,
// nextCursor}`. Matching mirrors the Rust host: the query is trimmed,
// whitespace-collapsed and lowercased, matched against the lowercased
// collapsed message text, with the event/routine noise of the projection
// filtered out and archived side threads plus channel threads skipped.
// Ordering is created_at DESC, ordinal DESC, message_id DESC; `total` is
// the number of matches and the page is a LIMIT/OFFSET slice addressed
// by a base64url cursor (`{version: 1, offset: <n>}`).

const searchPageLimit = 100
const searchDefaultLimit = 50
const searchQueryLimit = 100000 // UTF-16 units, per the codec
const searchCursorLimit = 512
const searchFrameBudget = 2 * 1024 * 1024 // 2 MiB JSON frame budget

// searchCursor is the paging cursor: the offset of the next page.
type searchCursor struct {
	Version int `json:"version"`
	Offset  int `json:"offset"`
}

func encodeSearchCursor(offset int) string {
	raw, err := json.Marshal(searchCursor{Version: 1, Offset: offset})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeSearchCursor(encoded string) (int, error) {
	if len(encoded) > searchCursorLimit {
		return 0, errInvalid("cursor is too long")
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return 0, errInvalid("cursor is invalid")
	}
	var cursor searchCursor
	if err := json.Unmarshal(raw, &cursor); err != nil {
		return 0, errInvalid("cursor is invalid")
	}
	if cursor.Version != 1 || cursor.Offset < 0 {
		return 0, errInvalid("cursor is invalid")
	}
	return cursor.Offset, nil
}

// searchMessages serves POST /v1/messages/search-threads.
func searchMessages(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		var body map[string]json.RawMessage
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return Result{}, errInvalid("request body must be a JSON object")
		}
		for key := range body {
			switch key {
			case "query", "agentId", "cursor", "limit":
			default:
				return Result{}, errInvalid("unknown request key " + key)
			}
		}
		var query string
		if err := json.Unmarshal(body["query"], &query); err != nil {
			return Result{}, errInvalid("query must be a string")
		}
		normalized := strings.ToLower(collapseWhitespace(query))
		if normalized == "" {
			return Result{}, errInvalid("query is required")
		}
		if len(utf16.Encode([]rune(query))) > searchQueryLimit {
			return Result{}, errInvalid("query is too long")
		}
		var agentID *string
		if raw, ok := body["agentId"]; ok && string(raw) != "null" {
			var id string
			if err := json.Unmarshal(raw, &id); err != nil {
				return Result{}, errInvalid("agentId is invalid")
			}
			if !validIdentifier(id) {
				return Result{}, errInvalid("agentId is invalid")
			}
			agentID = &id
		}
		offset := 0
		if raw, ok := body["cursor"]; ok && string(raw) != "null" {
			var encoded string
			if err := json.Unmarshal(raw, &encoded); err != nil {
				return Result{}, errInvalid("cursor is invalid")
			}
			decoded, err := decodeSearchCursor(encoded)
			if err != nil {
				return Result{}, err
			}
			offset = decoded
		}
		limit := searchDefaultLimit
		if raw, ok := body["limit"]; ok && string(raw) != "null" {
			var value int
			if err := json.Unmarshal(raw, &value); err != nil {
				return Result{}, errInvalid("limit is invalid")
			}
			if value < 1 || value > searchPageLimit {
				return Result{}, errInvalid("limit is invalid")
			}
			limit = value
		}
		total, hits, err := store.SearchMessages(ctx, normalized, agentID, offset, limit)
		if err != nil {
			return Result{}, err
		}
		// Frame budget: drop results from the end while the page JSON
		// would exceed 2 MiB, like the Rust host's searchPageWithinFrame.
		results := hits
		for len(results) > 0 {
			encoded, err := json.Marshal(results)
			if err != nil {
				return Result{}, err
			}
			if len(encoded) <= searchFrameBudget {
				break
			}
			results = results[:len(results)-1]
		}
		var nextCursor any
		if nextOffset := offset + len(results); nextOffset < total {
			nextCursor = encodeSearchCursor(nextOffset)
		}
		if results == nil {
			results = []SearchHit{}
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"results":    results,
			"total":      total,
			"nextCursor": nextCursor,
		}}, nil
	}
}
