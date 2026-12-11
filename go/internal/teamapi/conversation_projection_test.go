package teamapi

import (
	"encoding/json"
	"strings"
	"testing"
)

// Message-projection passthrough tests (Batch C): projectMessageRow
// carries the stored fields the app renders — replyToMessageId,
// attachments, delivery, sender, reactions, source — from the Bun-
// shaped message_json, validating each on its own. Invalid values
// drop (the key is omitted), never the message; plain messages stay
// byte-identical (every passthrough field is omitempty).

func projectionRow(messageJSON string) MessageRow {
	return MessageRow{
		MessageID:   "m1",
		Author:      "user",
		Status:      "completed",
		CreatedAt:   "2026-12-08T00:00:00Z",
		MessageJSON: messageJSON,
	}
}

func projectionWire(t *testing.T, message *ConversationMessage) map[string]any {
	t.Helper()
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatalf("marshal projected message: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode projected message %s: %v", raw, err)
	}
	return decoded
}

func TestProjectMessageRowPassthroughFields(t *testing.T) {
	row := projectionRow(`{"id":"m1","author":"user","source":"user","text":"hello","attachments":[{"id":"att1","name":"f.txt","size":12,"kind":"file","mimeType":"text/plain","previewKind":"text","previewUrl":null}],"replyToMessageId":"m0","delivery":{"id":"d1","status":"queued","position":2},"senderAgentId":"a9","reactions":[{"emoji":"👍","actor":{"kind":"user"}}],"reaction":null,"status":"completed","turnId":"t1"}`)

	message := projectMessageRow(row)
	if message == nil {
		t.Fatal("projectMessageRow(full stored row) = nil, want projected message")
	}
	if message.Source != "user" {
		t.Fatalf("Source = %q, want user", message.Source)
	}
	// The stored/current key senderAgentId surfaces on the v1 wire
	// as senderBotId.
	if message.SenderBotID != "a9" {
		t.Fatalf("SenderBotID = %q, want a9 (from senderAgentId)", message.SenderBotID)
	}
	if message.ReplyToMessageID == nil || *message.ReplyToMessageID != "m0" {
		t.Fatalf("ReplyToMessageID = %v, want m0", message.ReplyToMessageID)
	}
	if len(message.Attachments) != 1 || message.Attachments[0].ID != "att1" || message.Attachments[0].Name != "f.txt" {
		t.Fatalf("Attachments = %+v, want the one att1 summary", message.Attachments)
	}
	if message.Delivery == nil || message.Delivery.ID != "d1" || message.Delivery.Status != "queued" ||
		message.Delivery.Position == nil || *message.Delivery.Position != 2 {
		t.Fatalf("Delivery = %+v, want {d1 queued 2}", message.Delivery)
	}
	if len(message.Reactions) != 1 || !strings.Contains(string(message.Reactions[0]), "👍") {
		t.Fatalf("Reactions = %s, want the one thumbs-up reaction", message.Reactions)
	}

	wire := projectionWire(t, message)
	for _, key := range []string{"source", "senderBotId", "replyToMessageId", "attachments", "delivery", "reactions"} {
		if _, ok := wire[key]; !ok {
			t.Fatalf("wire %v missing passthrough key %q", wire, key)
		}
	}
	if _, ok := wire["senderAgentId"]; ok {
		t.Fatalf("wire %v carries senderAgentId, want only the v1 senderBotId", wire)
	}
	delivery, ok := wire["delivery"].(map[string]any)
	if !ok || delivery["id"] != "d1" || delivery["status"] != "queued" || delivery["position"] != float64(2) {
		t.Fatalf("wire delivery = %v, want id d1 status queued position 2", wire["delivery"])
	}
}

func TestProjectMessageRowPassthroughSenderKeys(t *testing.T) {
	cases := []struct {
		name string
		json string
		want string
	}{
		{"senderBotId key", `{"text":"x","senderBotId":"b1"}`, "b1"},
		{"senderAgentId key", `{"text":"x","senderAgentId":"a1"}`, "a1"},
		{"senderBotId wins over senderAgentId", `{"text":"x","senderBotId":"b1","senderAgentId":"a1"}`, "b1"},
		{"invalid senderBotId falls back to senderAgentId", `{"text":"x","senderBotId":"` + strings.Repeat("b", 200) + `","senderAgentId":"a1"}`, "a1"},
		{"bare sender string", `{"text":"x","sender":"s1"}`, "s1"},
		{"sender object agentId", `{"text":"x","sender":{"kind":"agent","agentId":"a7"}}`, "a7"},
		{"sender object botId", `{"text":"x","sender":{"kind":"bot","botId":"b7"}}`, "b7"},
		{"sender null", `{"text":"x","sender":null}`, ""},
		{"sender object without ids", `{"text":"x","sender":{"kind":"user"}}`, ""},
		{"sender number", `{"text":"x","sender":42}`, ""},
	}
	for _, tc := range cases {
		message := projectMessageRow(projectionRow(tc.json))
		if message == nil {
			t.Fatalf("%s: projected nil, want visible message", tc.name)
		}
		if message.SenderBotID != tc.want {
			t.Fatalf("%s: SenderBotID = %q, want %q", tc.name, message.SenderBotID, tc.want)
		}
	}
}

func TestProjectMessageRowPassthroughInvalidValuesDrop(t *testing.T) {
	cases := []struct {
		name string
		json string
	}{
		{"reply null", `{"text":"x","replyToMessageId":null}`},
		{"reply empty", `{"text":"x","replyToMessageId":""}`},
		{"reply over identifier limit", `{"text":"x","replyToMessageId":"` + strings.Repeat("r", 200) + `"}`},
		{"reply number", `{"text":"x","replyToMessageId":42}`},
		{"source out of enum", `{"text":"x","source":"bogus"}`},
		{"source number", `{"text":"x","source":7}`},
		{"delivery without id", `{"text":"x","delivery":{"status":"queued","position":1}}`},
		{"delivery bad status", `{"text":"x","delivery":{"id":"d1","status":"bogus","position":1}}`},
		{"delivery string", `{"text":"x","delivery":"queued"}`},
		{"attachments not array", `{"text":"x","attachments":{"id":"a1"}}`},
		{"attachments all invalid", `{"text":"x","attachments":[{"id":"a1"},"nope",42,null]}`},
		{"reactions all invalid", `{"text":"x","reactions":[{"emoji":"","actor":{"kind":"user"}},{"emoji":"🔥"},42]}`},
	}
	for _, tc := range cases {
		message := projectMessageRow(projectionRow(tc.json))
		if message == nil {
			t.Fatalf("%s: projected nil, want visible message (only the bad field drops)", tc.name)
		}
		if message.ReplyToMessageID != nil || message.Source != "" || message.SenderBotID != "" ||
			message.Delivery != nil || len(message.Attachments) != 0 || len(message.Reactions) != 0 {
			t.Fatalf("%s: passthrough fields = source %q sender %q reply %v delivery %+v attachments %v reactions %v, want all unset",
				tc.name, message.Source, message.SenderBotID, message.ReplyToMessageID, message.Delivery, message.Attachments, message.Reactions)
		}
		wire := projectionWire(t, message)
		for _, key := range []string{"source", "senderBotId", "replyToMessageId", "attachments", "delivery", "reactions"} {
			if _, ok := wire[key]; ok {
				t.Fatalf("%s: wire carries dropped key %q (%v)", tc.name, key, wire)
			}
		}
	}
}

func TestProjectMessageRowPassthroughClamps(t *testing.T) {
	// Valid source enum values surface verbatim.
	for _, source := range []string{"user", "assistant", "agent", "system", "routine"} {
		message := projectMessageRow(projectionRow(`{"text":"x","source":"` + source + `"}`))
		if message == nil || message.Source != source {
			t.Fatalf("source %q: projected %+v, want Source %q", source, message, source)
		}
	}

	// Delivery position: absent/null/zero/fractional all read as null
	// (the contract position), while the valid status still surfaces.
	for _, tc := range []struct {
		name    string
		json    string
		wantNil bool
	}{
		{"position absent", `{"text":"x","delivery":{"id":"d1","status":"completed"}}`, true},
		{"position null", `{"text":"x","delivery":{"id":"d1","status":"completed","position":null}}`, true},
		{"position zero", `{"text":"x","delivery":{"id":"d1","status":"completed","position":0}}`, true},
		{"position fractional", `{"text":"x","delivery":{"id":"d1","status":"completed","position":1.5}}`, true},
		{"position string", `{"text":"x","delivery":{"id":"d1","status":"completed","position":"2"}}`, true},
		{"position valid", `{"text":"x","delivery":{"id":"d1","status":"completed","position":3}}`, false},
	} {
		message := projectMessageRow(projectionRow(tc.json))
		if message == nil || message.Delivery == nil {
			t.Fatalf("%s: delivery dropped, want the pick to survive", tc.name)
		}
		if tc.wantNil && message.Delivery.Position != nil {
			t.Fatalf("%s: Position = %d, want nil (null)", tc.name, *message.Delivery.Position)
		}
		if !tc.wantNil && (message.Delivery.Position == nil || *message.Delivery.Position != 3) {
			t.Fatalf("%s: Position = %v, want 3", tc.name, message.Delivery.Position)
		}
		if tc.wantNil {
			wire := projectionWire(t, message)
			delivery, _ := wire["delivery"].(map[string]any)
			value, present := delivery["position"]
			if !present || value != nil {
				t.Fatalf("%s: wire delivery = %v, want explicit position null", tc.name, wire["delivery"])
			}
		}
	}

	// Attachments: invalid elements drop individually, valid ones
	// keep their order; the count caps at the contract limit of 10.
	valid := `{"id":"att%d","name":"f%d.txt","size":1,"kind":"file","mimeType":"text/plain","previewKind":"text","previewUrl":null}`
	message := projectMessageRow(projectionRow(
		`{"text":"x","attachments":[{"id":"bad"},` +
			strings.Replace(valid, "%d", "1", -1) + `,"nope",` +
			strings.Replace(valid, "%d", "2", -1) + `]}`))
	if len(message.Attachments) != 2 || message.Attachments[0].ID != "att1" || message.Attachments[1].ID != "att2" {
		t.Fatalf("attachments = %+v, want att1+att2 only", message.Attachments)
	}
	var many []string
	for i := 0; i < 12; i++ {
		many = append(many, strings.Replace(valid, "%d", string(rune('a'+i)), -1))
	}
	message = projectMessageRow(projectionRow(`{"text":"x","attachments":[` + strings.Join(many, ",") + `]}`))
	if len(message.Attachments) != 10 {
		t.Fatalf("12 stored attachments projected to %d, want cap 10", len(message.Attachments))
	}

	// Reactions: invalid elements drop individually; the count caps
	// at 100.
	message = projectMessageRow(projectionRow(
		`{"text":"x","reactions":[{"emoji":"👍","actor":{"kind":"user"}},{"emoji":"","actor":{"kind":"user"}},{"emoji":"🔥","actor":"user"},{"emoji":"🎉","actor":{"kind":"agent","agentId":"a1"}}]}`))
	if len(message.Reactions) != 2 {
		t.Fatalf("reactions = %s, want the 2 valid elements", message.Reactions)
	}
	var manyReactions []any
	for i := 0; i < 105; i++ {
		manyReactions = append(manyReactions, map[string]any{"emoji": "🔥", "actor": map[string]any{"kind": "user"}})
	}
	rawReactions, _ := json.Marshal(manyReactions)
	message = projectMessageRow(projectionRow(`{"text":"x","reactions":` + string(rawReactions) + `}`))
	if len(message.Reactions) != 100 {
		t.Fatalf("105 stored reactions projected to %d, want cap 100", len(message.Reactions))
	}
}

func TestProjectMessageRowPlainStaysByteIdentical(t *testing.T) {
	message := projectMessageRow(projectionRow(`{"text":"plain"}`))
	if message == nil {
		t.Fatal("projectMessageRow(plain) = nil, want projected message")
	}
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatalf("marshal plain projected message: %v", err)
	}
	want := `{"id":"m1","text":"plain","createdAt":"2026-12-08T00:00:00Z","author":"user","status":"completed"}`
	if string(raw) != want {
		t.Fatalf("plain wire = %s, want byte-identical %s", raw, want)
	}

	// The Go inserts' stored shape (reactions: [], reaction: null)
	// projects plain too: no empty passthrough keys appear.
	message = projectMessageRow(projectionRow(`{"id":"m1","turnId":"t1","author":"user","text":"hi","createdAt":"2026-12-08T00:00:00Z","status":"completed","itemType":"","reactions":[],"reaction":null}`))
	if message == nil {
		t.Fatal("projectMessageRow(insert-shaped) = nil, want projected message")
	}
	wire := projectionWire(t, message)
	for _, key := range []string{"source", "senderBotId", "replyToMessageId", "attachments", "delivery", "reactions"} {
		if _, ok := wire[key]; ok {
			t.Fatalf("insert-shaped wire %v carries empty passthrough key %q", wire, key)
		}
	}
}
