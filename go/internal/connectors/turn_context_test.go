package connectors

import (
	"strings"
	"testing"
)

func TestTurnContextTextEmpty(t *testing.T) {
	if got := turnContextText(nil, nil, "hello"); got != "hello" {
		t.Fatalf("turnContextText = %q, want the text unchanged", got)
	}
	if got := turnContextText([]turnContextMessage{}, nil, "hello"); got != "hello" {
		t.Fatalf("turnContextText = %q, want the text unchanged", got)
	}
}

func TestTurnContextTextReplyOnly(t *testing.T) {
	replyTo := &turnContextMessage{authorName: "Ana", text: "quoted", sentAt: "2026-12-09T00:00:00.000Z"}
	want := "--- the message this one replies to (context) ---\n[2026-12-09T00:00:00.000Z] Ana: quoted\n--- message ---\nhello"
	if got := turnContextText(nil, replyTo, "hello"); got != want {
		t.Fatalf("turnContextText = %q, want %q", got, want)
	}
}

func TestTurnContextTextContextOnly(t *testing.T) {
	context := []turnContextMessage{
		{id: "11", authorName: "Deivi", text: "first", sentAt: "2026-12-09T00:00:00.000Z"},
		{id: "12", authorName: "Ana", text: "second", sentAt: "2026-12-09T00:01:00.000Z"},
	}
	want := "--- earlier messages (context, oldest first, with their message id) ---\n" +
		"[2026-12-09T00:00:00.000Z] (id 11) Deivi: first\n" +
		"[2026-12-09T00:01:00.000Z] (id 12) Ana: second\n" +
		"--- message ---\nhello"
	if got := turnContextText(context, nil, "hello"); got != want {
		t.Fatalf("turnContextText = %q, want %q", got, want)
	}
}

func TestTurnContextTextBoth(t *testing.T) {
	context := []turnContextMessage{
		{id: "11", authorName: "Deivi", text: "first", sentAt: "2026-12-09T00:00:00.000Z"},
	}
	replyTo := &turnContextMessage{authorName: "Ana", text: "quoted", sentAt: "2026-12-09T00:01:00.000Z"}
	got := turnContextText(context, replyTo, "hello")
	if !strings.Contains(got, "--- earlier messages (context, oldest first, with their message id) ---\n[2026-12-09T00:00:00.000Z] (id 11) Deivi: first\n") {
		t.Fatalf("turnContextText = %q, want the earlier block first", got)
	}
	if !strings.Contains(got, "--- the message this one replies to (context) ---\n[2026-12-09T00:01:00.000Z] Ana: quoted\n--- message ---\nhello") {
		t.Fatalf("turnContextText = %q, want the reply block then the message", got)
	}
}

func TestTurnContextTextMissingIDs(t *testing.T) {
	context := []turnContextMessage{{authorName: "Deivi", text: "first"}}
	want := "--- earlier messages (context, oldest first, with their message id) ---\nDeivi: first\n--- message ---\nhello"
	if got := turnContextText(context, nil, "hello"); got != want {
		t.Fatalf("turnContextText = %q, want %q", got, want)
	}
}

func TestTurnContextBound(t *testing.T) {
	var messages []turnContextMessage
	for i := 0; i < 35; i++ {
		messages = append(messages, turnContextMessage{id: string(rune('a' + i)), authorName: "A", text: "x"})
	}
	kept := turnContextBound(messages)
	if len(kept) != turnContextMessages {
		t.Fatalf("kept = %d, want %d (the newest 30)", len(kept), turnContextMessages)
	}
	if kept[0].id != string(rune('a'+5)) || kept[len(kept)-1].id != string(rune('a'+34)) {
		t.Fatalf("kept = %q..%q, want the newest 30 in oldest-first order", kept[0].id, kept[len(kept)-1].id)
	}
	// One message over the character cap stops the walk: nothing
	// is kept.
	huge := []turnContextMessage{{id: "1", authorName: "A", text: strings.Repeat("x", turnContextCharacters+1)}}
	if got := turnContextBound(huge); len(got) != 0 {
		t.Fatalf("kept = %d, want 0 (the newest alone breaks the cap)", len(got))
	}
	// The cap counts UTF-16 units: an astral character counts two.
	astral := []turnContextMessage{{id: "1", authorName: "A", text: strings.Repeat("\U0001F600", turnContextCharacters/2+1)}}
	if got := turnContextBound(astral); len(got) != 0 {
		t.Fatalf("kept = %d, want 0 (astral characters count two units each)", len(got))
	}
}

func TestTurnContextTruncate(t *testing.T) {
	if got := turnContextTruncate(strings.Repeat("x", 5000), turnContextReplyCharacters); len(got) != turnContextReplyCharacters {
		t.Fatalf("truncated length = %d, want %d", len(got), turnContextReplyCharacters)
	}
	// An astral character at the cut is not split: 3999 ascii
	// units plus one emoji (2 units) is over the cap, so the
	// emoji is dropped, not halved.
	text := strings.Repeat("x", turnContextReplyCharacters-1) + "\U0001F600"
	if got := turnContextTruncate(text, turnContextReplyCharacters); got != strings.Repeat("x", turnContextReplyCharacters-1) {
		t.Fatalf("truncated = %q, want the emoji dropped whole", got)
	}
}

func TestTurnContextTime(t *testing.T) {
	if got := turnContextTime(1700000000); got != "2023-11-14T22:13:20.000Z" {
		t.Fatalf("turnContextTime = %q, want 2023-11-14T22:13:20.000Z", got)
	}
	if got := turnContextTimeSlackTS("1700000001.100"); got != "2023-11-14T22:13:21.100Z" {
		t.Fatalf("turnContextTimeSlackTS = %q, want 2023-11-14T22:13:21.100Z", got)
	}
}
