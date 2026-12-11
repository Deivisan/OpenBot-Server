package files

import (
	"encoding/json"
	"strings"
	"testing"
)

func startBody(t *testing.T, mutate func(map[string]any)) json.RawMessage {
	t.Helper()
	body := map[string]any{
		"agentId":            "agent-1",
		"text":               "hello",
		"attachmentDraftIds": []string{"draft-1"},
	}
	if mutate != nil {
		mutate(body)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestDecodeStartWithFilesValid(t *testing.T) {
	req, err := DecodeStartWithFiles(startBody(t, nil))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.AgentID != "agent-1" || req.Text != "hello" || len(req.AttachmentDraftIDs) != 1 || req.AttachmentDraftIDs[0] != "draft-1" {
		t.Fatalf("request = %+v", req)
	}
	if req.TaskID != "" || req.ClientMessageID != "" {
		t.Fatalf("request = %+v, want empty task/client ids", req)
	}
	// Optional clientMessageId is accepted.
	req, err = DecodeStartWithFiles(startBody(t, func(b map[string]any) {
		b["clientMessageId"] = "msg-1"
	}))
	if err != nil {
		t.Fatalf("decode with clientMessageId: %v", err)
	}
	if req.ClientMessageID != "msg-1" {
		t.Fatalf("clientMessageId = %q, want msg-1", req.ClientMessageID)
	}
	// Empty text with drafts is valid (first draft name becomes the title).
	req, err = DecodeStartWithFiles(startBody(t, func(b map[string]any) {
		b["text"] = "   "
	}))
	if err != nil {
		t.Fatalf("decode empty text with drafts: %v", err)
	}
	if req.Text != "   " {
		t.Fatalf("text = %q", req.Text)
	}
	// No drafts with text is valid.
	req, err = DecodeStartWithFiles(startBody(t, func(b map[string]any) {
		b["attachmentDraftIds"] = []string{}
	}))
	if err != nil {
		t.Fatalf("decode text without drafts: %v", err)
	}
}

func TestDecodeStartWithFilesRejects(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"extra key", func(b map[string]any) { b["surprise"] = 1 }},
		{"missing agentId", func(b map[string]any) { delete(b, "agentId") }},
		{"bad agentId", func(b map[string]any) { b["agentId"] = strings.Repeat("a", 200) }},
		{"missing text", func(b map[string]any) { delete(b, "text") }},
		{"text not a string", func(b map[string]any) { b["text"] = 42 }},
		{"text too long", func(b map[string]any) { b["text"] = strings.Repeat("a", MaxTextUTF16+1) }},
		{"too many drafts", func(b map[string]any) {
			ids := make([]string, MaxDrafts+1)
			for i := range ids {
				ids[i] = "d"
			}
			b["attachmentDraftIds"] = ids
		}},
		{"bad draft id", func(b map[string]any) { b["attachmentDraftIds"] = []string{strings.Repeat("d", 200)} }},
		{"drafts not an array", func(b map[string]any) { b["attachmentDraftIds"] = "draft-1" }},
		{"empty text and no drafts", func(b map[string]any) {
			b["text"] = ""
			b["attachmentDraftIds"] = []string{}
		}},
		{"bad clientMessageId", func(b map[string]any) { b["clientMessageId"] = strings.Repeat("c", 200) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeStartWithFiles(startBody(t, tc.mutate)); err == nil {
				t.Fatalf("decode: got nil error, want rejection")
			}
		})
	}
	if _, err := DecodeStartWithFiles(json.RawMessage(`[1,2]`)); err == nil {
		t.Fatal("decode array body: got nil error, want rejection")
	}
}

func TestDecodeSendWithFilesValidAndRejects(t *testing.T) {
	sendBody := func(mutate func(map[string]any)) json.RawMessage {
		body := map[string]any{
			"agentId":            "agent-1",
			"taskId":             "task-1",
			"text":               "hi",
			"attachmentDraftIds": []string{},
		}
		if mutate != nil {
			mutate(body)
		}
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	req, err := DecodeSendWithFiles(sendBody(nil))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.TaskID != "task-1" {
		t.Fatalf("taskId = %q, want task-1", req.TaskID)
	}
	if _, err := DecodeSendWithFiles(sendBody(func(b map[string]any) { delete(b, "taskId") })); err == nil {
		t.Fatal("decode without taskId: got nil error, want rejection")
	}
	// Start rejects a taskId key (exact decoder).
	if _, err := DecodeStartWithFiles(startBody(t, func(b map[string]any) { b["taskId"] = "task-1" })); err == nil {
		t.Fatal("decode start with taskId: got nil error, want rejection")
	}
}

func TestDraftTitle(t *testing.T) {
	s := testStore(t)
	payload := []byte("file bytes")
	openUpload(t, s, "dt-1", "report.pdf", payload)
	if replies := s.Chunk(EncodeChunk("dt-1", 0, payload)); len(replies) != 0 {
		t.Fatalf("chunk: got %v", replies)
	}
	if replies := s.Control(map[string]any{"type": "file-complete", "transferId": "dt-1"}); len(replies) != 0 {
		t.Fatalf("complete: got %v", replies)
	}
	staged, ok := s.Staged("dt-1")
	if !ok {
		t.Fatal("staged: upload not staged")
	}
	summary, ferr := s.SaveAttachment(staged, "", "")
	if ferr != nil {
		t.Fatalf("save: %v", ferr)
	}
	id, _ := summary["id"].(string)
	title, ok := s.DraftTitle([]string{"unknown-id", id})
	if !ok || title != "report.pdf" {
		t.Fatalf("title = %q, ok = %v, want report.pdf, true", title, ok)
	}
	if _, ok := s.DraftTitle([]string{"unknown-id"}); ok {
		t.Fatal("title: unknown draft returned a title")
	}
	if _, ok := s.DraftTitle(nil); ok {
		t.Fatal("title: no drafts returned a title")
	}
}

func TestIdentifierRule(t *testing.T) {
	if !isIdentifier("agent-1") || !isIdentifier("a:b_c-9") {
		t.Fatal("valid identifiers rejected")
	}
	for _, bad := range []string{"", strings.Repeat("a", 161), strings.Repeat("😀", 65)} {
		if isIdentifier(bad) {
			t.Fatalf("identifier %q accepted, want rejection", bad)
		}
	}
	// Contract isIdentifier has no charset rule (65 astral chars =
	// 130 UTF-16 units > 128 is what rejects the emoji id above).
	if !isIdentifier("has space") || !isIdentifier("agent-1") {
		t.Fatal("contract-valid identifiers rejected")
	}
}
