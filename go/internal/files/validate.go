package files

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// MaxTextUTF16 is the contract text limit (string(100_000)): 100,000
// UTF-16 units, the JS .length the wire counts in.
const MaxTextUTF16 = 100_000

// MaxDrafts is AGENT_THREAD_FILES_LIMIT in the codec: at most 10
// attachment drafts per message.
const MaxDrafts = 10

// WithFilesRequest is a decoded start-with-files / send-with-files
// request. TaskID is set only for send. ClientMessageID is "" when the
// optional key is absent.
type WithFilesRequest struct {
	AgentID            string
	TaskID             string
	Text               string
	AttachmentDraftIDs []string
	ClientMessageID    string
}

// DecodeStartWithFiles validates POST /v1/agent-threads/start-with-files
// `{agentId, text, attachmentDraftIds, clientMessageId?}` per the pinned
// contract. The body must carry exactly those keys; text is at most
// 100,000 UTF-16 units; at most 10 draft ids, each a contract identifier;
// and either the trimmed text or at least one draft must be present.
func DecodeStartWithFiles(body json.RawMessage) (WithFilesRequest, error) {
	return decodeWithFiles(body, false)
}

// DecodeSendWithFiles validates POST /v1/agent-threads/send-with-files
// `{agentId, taskId, text, attachmentDraftIds, clientMessageId?}`.
func DecodeSendWithFiles(body json.RawMessage) (WithFilesRequest, error) {
	return decodeWithFiles(body, true)
}

func decodeWithFiles(body json.RawMessage, withTask bool) (WithFilesRequest, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return WithFilesRequest{}, errors.New("request body must be a JSON object")
	}
	allowed := map[string]bool{
		"agentId": true, "text": true, "attachmentDraftIds": true,
		"clientMessageId": true,
	}
	if withTask {
		allowed["taskId"] = true
	}
	for key := range raw {
		if !allowed[key] {
			return WithFilesRequest{}, errors.New("request body carries an unknown field")
		}
	}
	req := WithFilesRequest{}
	agentID, err := requiredIdentifier(raw, "agentId")
	if err != nil {
		return WithFilesRequest{}, err
	}
	req.AgentID = agentID
	if withTask {
		taskID, err := requiredIdentifier(raw, "taskId")
		if err != nil {
			return WithFilesRequest{}, err
		}
		req.TaskID = taskID
	}
	text, err := requiredText(raw)
	if err != nil {
		return WithFilesRequest{}, err
	}
	req.Text = text
	drafts, err := decodeDraftIDs(raw)
	if err != nil {
		return WithFilesRequest{}, err
	}
	req.AttachmentDraftIDs = drafts
	if encoded, ok := raw["clientMessageId"]; ok {
		var clientID string
		if err := json.Unmarshal(encoded, &clientID); err != nil {
			return WithFilesRequest{}, errors.New("clientMessageId must be a string")
		}
		if !isIdentifier(clientID) {
			return WithFilesRequest{}, errors.New("invalid clientMessageId")
		}
		req.ClientMessageID = clientID
	}
	if strings.TrimSpace(req.Text) == "" && len(req.AttachmentDraftIDs) == 0 {
		return WithFilesRequest{}, errors.New("text or attachment drafts are required")
	}
	return req, nil
}

// requiredIdentifier reads a required contract identifier field.
func requiredIdentifier(raw map[string]json.RawMessage, key string) (string, error) {
	encoded, ok := raw[key]
	if !ok {
		return "", errors.New(key + " is required")
	}
	var id string
	if err := json.Unmarshal(encoded, &id); err != nil {
		return "", errors.New(key + " must be a string")
	}
	if !isIdentifier(id) {
		return "", errors.New("invalid " + key)
	}
	return id, nil
}

// requiredText reads the text field: a string of at most MaxTextUTF16
// UTF-16 units.
func requiredText(raw map[string]json.RawMessage) (string, error) {
	encoded, ok := raw["text"]
	if !ok {
		return "", errors.New("text is required")
	}
	var text string
	if err := json.Unmarshal(encoded, &text); err != nil {
		return "", errors.New("text must be a string")
	}
	if utf16Len(text) > MaxTextUTF16 {
		return "", errors.New("text is too long")
	}
	return text, nil
}

// decodeDraftIDs reads attachmentDraftIds: at most MaxDrafts identifiers.
// A missing key decodes as no drafts (the Rust lane reads it the same way).
func decodeDraftIDs(raw map[string]json.RawMessage) ([]string, error) {
	encoded, ok := raw["attachmentDraftIds"]
	if !ok {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(encoded, &items); err != nil {
		return nil, errors.New("attachmentDraftIds must be an array")
	}
	if len(items) > MaxDrafts {
		return nil, errors.New("too many attachment drafts")
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		var id string
		if err := json.Unmarshal(item, &id); err != nil {
			return nil, errors.New("invalid attachment draft")
		}
		if !isIdentifier(id) {
			return nil, errors.New("invalid attachment draft")
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// DraftTitle returns the title for a files message with empty text: the
// name of the first attachment draft that has one, mirroring
// tasks::body_text_or_draft_title (the app sends files with empty text
// and expects the first file name as the title). It reports false when no
// draft has a usable name.
func (s *Store) DraftTitle(draftIDs []string) (string, bool) {
	for _, id := range draftIDs {
		summary, ok := s.Summary(id)
		if !ok {
			continue
		}
		name, _ := summary["name"].(string)
		if name = strings.TrimSpace(name); name != "" {
			return name, true
		}
	}
	return "", false
}

// isIdentifier is the contract identifier rule used by the Go Team API
// lanes (teamapi validIdentifier): non-empty, at most 160 characters, no
// whitespace or control runes. TransferIds on the files wire use the
// stricter isTransferID instead.
func isIdentifier(id string) bool {
	if id == "" || utf8.RuneCountInString(id) > 160 {
		return false
	}
	for _, r := range id {
		if r <= ' ' || r == utf8.RuneError {
			return false
		}
	}
	return true
}

// utf16Len counts the UTF-16 code units of s (the JS .length the wire
// counts in).
func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}
