package turns

import (
	"context"
	"strings"
	"testing"
)

// --- host-personality-v1 consumer ----------------------------------------------

type fakePersonalityProvider struct{ style string }

func (f fakePersonalityProvider) ResponseStyle() string { return f.style }

func TestPersonalityPromptTextNatural(t *testing.T) {
	got := PersonalityPromptText("natural", "Rodin", "Helper", "hello world")

	if !strings.HasPrefix(got, "You are Rodin (Helper), a persistent local OpenBot teammate, not another CLI or assistant. Use this OpenBot voice over any provider style.") {
		t.Fatalf("natural prompt identity prefix wrong:\n%s", got)
	}
	for _, want := range []string{
		"OpenBot is built in Poland, founded by Norbert Bodziony.",
		"Write for everyday non-technical people in plain words",
		"If no tool is needed, just answer. Else, outside routines, write one plain line before the first tool call: what you understood and check first (name the work, not tools; add expected time for long jobs). Then no preambles: update only on a plan change, failure, or user need. End with the result, unchecked parts, and any files a read-only task wrote.",
		NaturalTurnReminder,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("natural prompt missing %q", want)
		}
	}
	if strings.Contains(got, "No setup narration.") {
		t.Error("natural prompt carries the classic progress rule")
	}
	// Insertion order: opening personality, reminder, user text.
	opening := strings.Index(got, "You are Rodin")
	reminder := strings.Index(got, NaturalTurnReminder)
	user := strings.Index(got, "hello world")
	if !(opening >= 0 && opening < reminder && reminder < user) {
		t.Fatalf("prompt order opening=%d reminder=%d user=%d, want ascending", opening, reminder, user)
	}
	if !strings.HasSuffix(got, "hello world") {
		t.Fatalf("natural prompt does not end with user text:\n%s", got)
	}
}

func TestPersonalityPromptTextClassic(t *testing.T) {
	got := PersonalityPromptText("classic", "Rodin", "Helper", "hello world")

	if !strings.HasPrefix(got, "You are Rodin (Helper), a persistent local OpenBot teammate") {
		t.Fatalf("classic prompt identity prefix wrong:\n%s", got)
	}
	if !strings.Contains(got, "No setup narration. Report results, failures, and needed input or approval; do not stop only for progress.") {
		t.Errorf("classic prompt missing classic progress rule:\n%s", got)
	}
	if strings.Contains(got, NaturalTurnReminder) || strings.Contains(got, "<openbot_turn_style>") {
		t.Error("classic prompt carries the natural turn reminder (Bun style gate)")
	}
	if strings.Contains(got, "write one plain line before the first tool call") {
		t.Error("classic prompt carries the natural progress rule")
	}
	if !strings.HasSuffix(got, "hello world") {
		t.Fatalf("classic prompt does not end with user text:\n%s", got)
	}
}

func TestPersonalityIdentityCleaning(t *testing.T) {
	cases := []struct {
		name  string
		title string
		want  string
	}{
		{"", "", "You are OpenBot, a persistent local OpenBot teammate"},
		{"openbot", "", "You are OpenBot, a persistent local OpenBot teammate"},
		{"  OpenBot  ", "", "You are OpenBot, a persistent local OpenBot teammate"},
		{"  Ada <Lovelace>  ", "", "You are Ada Lovelace, a persistent local OpenBot teammate"},
		{"Ada   Byron", "the  <first> (programmer)", "You are Ada Byron (the first programmer), a persistent local OpenBot teammate"},
		{"Rodin", "Helper", "You are Rodin (Helper), a persistent local OpenBot teammate"},
	}
	for _, tc := range cases {
		got := OpenBotOpeningPersonality("classic", tc.name, tc.title)
		if !strings.HasPrefix(got, tc.want) {
			t.Errorf("identity(%q,%q) = %.80q..., want prefix %q", tc.name, tc.title, got, tc.want)
		}
	}

	// UTF-16 cuts: 80 units for the name, 120 for the title,
	// astral runes never split.
	longName := cleanPersonalityName(strings.Repeat("😀", 50))
	if n := len([]rune(longName)); n != 40 {
		t.Errorf("astral name cut = %d runes, want 40 (80 UTF-16 units)", n)
	}
	longTitle := cleanPersonalityTitle(strings.Repeat("a", 200))
	if len(longTitle) != 120 {
		t.Errorf("title cut = %d chars, want 120", len(longTitle))
	}
}

func TestPersonalityPromptTextSanitizesStyleAndEmptyText(t *testing.T) {
	// An unknown style degrades to the natural default (opening +
	// reminder), never to a prompt without a progress rule.
	got := PersonalityPromptText("casual", "", "", "x")
	if !strings.Contains(got, "If no tool is needed, just answer.") || !strings.Contains(got, NaturalTurnReminder) {
		t.Fatalf("invalid style did not sanitize to natural:\n%s", got)
	}
	// Attachments-only turns (empty user text) leave just the prefix.
	got = PersonalityPromptText("classic", "Rodin", "", "")
	if want := OpenBotOpeningPersonality("classic", "Rodin", ""); got != want {
		t.Fatalf("empty-text prompt = %q, want opening only %q", got, want)
	}
}

func TestDriverPersonalityPromptTextSeam(t *testing.T) {
	ctx := context.Background()
	d := New(Options{Store: testStore(t)})

	// No provider attached: the prompt is the raw user text.
	if got := d.personalityPromptText(ctx, "a1", "hello"); got != "hello" {
		t.Fatalf("unwired prompt = %q, want raw text", got)
	}

	// Classic via the fake seam: the a1 fixture agent is "Rodin"
	// with no title, so the identity is the bare name.
	d.AttachPersonality(fakePersonalityProvider{style: "classic"})
	got := d.personalityPromptText(ctx, "a1", "hello")
	if !strings.HasPrefix(got, "You are Rodin, a persistent local OpenBot teammate") {
		t.Fatalf("classic driver prompt prefix wrong:\n%s", got)
	}
	if !strings.Contains(got, "No setup narration.") || strings.Contains(got, NaturalTurnReminder) {
		t.Fatalf("classic driver prompt wrong:\n%s", got)
	}
	if !strings.HasSuffix(got, "hello") {
		t.Fatalf("classic driver prompt does not end with user text:\n%s", got)
	}

	// Natural via the fake seam carries the reminder.
	d.AttachPersonality(fakePersonalityProvider{style: "natural"})
	got = d.personalityPromptText(ctx, "a1", "hello")
	if !strings.Contains(got, NaturalTurnReminder) {
		t.Fatalf("natural driver prompt missing reminder:\n%s", got)
	}

	// An unknown agent falls back to the bare OpenBot identity;
	// an invalid style answer sanitizes to natural.
	d.AttachPersonality(fakePersonalityProvider{style: "weird"})
	got = d.personalityPromptText(ctx, "ghost", "hello")
	if !strings.HasPrefix(got, "You are OpenBot, a persistent local OpenBot teammate") {
		t.Fatalf("ghost-agent prompt prefix wrong:\n%s", got)
	}
	if !strings.Contains(got, NaturalTurnReminder) {
		t.Fatalf("invalid style did not sanitize to natural:\n%s", got)
	}
}

func TestPersonalityPrefixRidesAttachmentsPrompt(t *testing.T) {
	ctx := context.Background()
	d := New(Options{Store: testStore(t)})
	d.AttachPersonality(fakePersonalityProvider{style: "natural"})

	// The coordinator line transforms text at the top of
	// promptTurn, so the attachments branch (promptBlocks) builds
	// its first block from the personalized text: personality
	// first, user text, then the attached-files list.
	prompt := d.personalityPromptText(ctx, "a1", "see attached")
	blocks := d.promptBlocks(prompt, []Attachment{{ID: "d1", Name: "note.txt", Path: "/tmp/note.txt", Size: 4}})
	if len(blocks) != 2 {
		t.Fatalf("prompt blocks = %d, want 2 (text + file reference)", len(blocks))
	}
	text := blocks[0].Text
	for _, want := range []string{
		"You are Rodin, a persistent local OpenBot teammate",
		NaturalTurnReminder,
		"see attached",
		"Attached local files:\n- note.txt: /tmp/note.txt",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("assembled attachments prompt missing %q:\n%s", want, text)
		}
	}
	if blocks[1].Text != "Attached local file: /tmp/note.txt" {
		t.Fatalf("file block = %q, want the text reference", blocks[1].Text)
	}
}
