package connectors

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestValidateDiscordEmbeds(t *testing.T) {
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	valid, err := validateDiscordEmbeds([]json.RawMessage{
		raw(`{"title":"Report","description":"done","url":"https://example.com","color":65280,"timestamp":"2026-12-09T10:00:00Z","author":{"name":"Deivi","url":"https://example.com"},"footer":{"text":"DeiviTech"},"thumbnail":{"url":"https://example.com/t.png"},"image":{"url":"https://example.com/i.png"},"fields":[{"name":"a","value":"b","inline":true}]}`),
	})
	if err != nil {
		t.Fatalf("validateDiscordEmbeds: %v", err)
	}
	if len(valid) != 1 || valid[0].Title != "Report" || valid[0].Color == nil || *valid[0].Color != 65280 {
		t.Fatalf("embed = %+v, want the parsed embed", valid)
	}
	cases := []struct {
		name string
		raw  []json.RawMessage
		want string
	}{
		{"empty embed", []json.RawMessage{raw(`{}`)}, "an embed needs"},
		{"unknown key", []json.RawMessage{raw(`{"title":"t","bogus":1}`)}, "Remove bogus"},
		{"title too long", []json.RawMessage{raw(`{"title":"` + strings.Repeat("x", 257) + `"}`)}, "too long"},
		{"blank title", []json.RawMessage{raw(`{"title":"   "}`)}, "must not be empty"},
		{"bad url", []json.RawMessage{raw(`{"title":"t","url":"ftp://example.com"}`)}, "must be an http(s) URL"},
		{"color negative", []json.RawMessage{raw(`{"title":"t","color":-1}`)}, "must be an integer"},
		{"color over", []json.RawMessage{raw(`{"title":"t","color":16777216}`)}, "must be an integer"},
		{"color fractional", []json.RawMessage{raw(`{"title":"t","color":1.5}`)}, "must be an integer"},
		{"bad timestamp", []json.RawMessage{raw(`{"title":"t","timestamp":"yesterday"}`)}, "must be an ISO date"},
		{"author without name", []json.RawMessage{raw(`{"author":{"url":"https://example.com"}}`)}, "name: required"},
		{"footer without text", []json.RawMessage{raw(`{"footer":{"icon_url":"https://example.com/i.png"}}`)}, "text: required"},
		{"too many fields", []json.RawMessage{raw(`{"title":"t","fields":[` + strings.Repeat(`{"name":"n","value":"v"},`, 25) + `{"name":"n","value":"v"}]}`)}, "at most 25 fields"},
		{"too many embeds", make([]json.RawMessage, 11), "at most 10 embeds"},
		{"total text over", []json.RawMessage{
			raw(`{"description":"` + strings.Repeat("x", 4096) + `"}`),
			raw(`{"description":"` + strings.Repeat("y", 4096) + `"}`),
		}, "longer than 6000"},
	}
	for _, tc := range cases {
		if tc.name == "too many embeds" {
			for i := range tc.raw {
				tc.raw[i] = raw(`{"title":"t"}`)
			}
		}
		if _, err := validateDiscordEmbeds(tc.raw); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v, want containing %q", tc.name, err, tc.want)
		}
	}
}

func TestDiscordEmbedTextLength(t *testing.T) {
	embeds := []DiscordEmbed{
		{Title: "ab", Author: &DiscordEmbedAuthor{Name: "cd"}, Fields: []DiscordEmbedField{{Name: "e", Value: "fg"}}},
	}
	if got := discordEmbedTextLength(embeds); got != 7 {
		t.Fatalf("text length = %d, want 7", got)
	}
}

func TestDiscordDriverPostEmbeds(t *testing.T) {
	fake := &fakeDiscordCall{}
	driver := newDiscordTestDriver(fake)
	id, err := driver.PostEmbeds(context.Background(), "c1", "", "caption", []DiscordEmbed{{Title: "Report", Description: "done"}})
	if err != nil {
		t.Fatalf("PostEmbeds: %v", err)
	}
	if id != "msg-1" {
		t.Fatalf("id = %q, want msg-1", id)
	}
	posts := fake.callsFor("createMessage")
	if len(posts) != 1 {
		t.Fatalf("createMessage calls = %d, want 1", len(posts))
	}
	if posts[0]["content"] != "caption" {
		t.Fatalf("content = %v, want caption", posts[0]["content"])
	}
	embedded, ok := posts[0]["embeds"].([]any)
	if !ok || len(embedded) != 1 {
		t.Fatalf("embeds = %v, want one embed", posts[0]["embeds"])
	}
	embed, ok := embedded[0].(map[string]any)
	if !ok || embed["title"] != "Report" || embed["description"] != "done" {
		t.Fatalf("embed = %v, want the Report embed", embedded[0])
	}
	// No markdown: the first post carries the embeds alone.
	fake2 := &fakeDiscordCall{}
	driver2 := newDiscordTestDriver(fake2)
	if _, err := driver2.PostEmbeds(context.Background(), "c1", "", "", []DiscordEmbed{{Title: "Report"}}); err != nil {
		t.Fatalf("PostEmbeds without markdown: %v", err)
	}
	posts = fake2.callsFor("createMessage")
	if len(posts) != 1 || posts[0]["content"] != "" {
		t.Fatalf("posts = %v, want one empty-content post with embeds", posts)
	}
	// Long markdown: the first chunk rides with the embeds, the
	// rest post plain, without the embeds key.
	fake3 := &fakeDiscordCall{}
	driver3 := newDiscordTestDriver(fake3)
	long := strings.Repeat("x", 3000)
	if _, err := driver3.PostEmbeds(context.Background(), "c1", "", long, []DiscordEmbed{{Title: "Report"}}); err != nil {
		t.Fatalf("PostEmbeds long markdown: %v", err)
	}
	posts = fake3.callsFor("createMessage")
	if len(posts) != 2 {
		t.Fatalf("createMessage calls = %d, want 2 (first + rest)", len(posts))
	}
	if _, ok := posts[0]["embeds"]; !ok {
		t.Fatalf("first post has no embeds: %v", posts[0])
	}
	if _, ok := posts[1]["embeds"]; ok {
		t.Fatalf("second post carries embeds: %v", posts[1])
	}
}
