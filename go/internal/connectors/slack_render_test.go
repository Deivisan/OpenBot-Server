package connectors

import (
	"strings"
	"testing"
)

func TestSlackMrkdwn(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"**bold** and *italic* and ~~strike~~", "*bold* and _italic_ and ~strike~"},
		{"__bold__ too", "*bold* too"},
		{"[label](https://example.com)", "<https://example.com|label>"},
		{"`code *not italic*`", "`code *not italic*`"},
		{"# Heading", "**Heading**"},
		{"- item", "• item"},
		{"> quote", "> quote"},
		{"a & b <c>", "a &amp; b &lt;c&gt;"},
	}
	for _, c := range cases {
		if got := slackMrkdwn(c.in, false); got != c.want {
			t.Errorf("slackMrkdwn(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSlackMrkdwnFence(t *testing.T) {
	in := "before\n```\n**not bold**\n```\nafter"
	want := "before\n```\n**not bold**\n```\nafter"
	if got := slackMrkdwn(in, false); got != want {
		t.Fatalf("slackMrkdwn fence = %q, want %q", got, want)
	}
}

func TestSlackMrkdwnUserMentions(t *testing.T) {
	// Without userMentions the ping stays escaped text.
	if got := slackMrkdwn("hi <@U123>", false); got != "hi &lt;@U123&gt;" {
		t.Fatalf("slackMrkdwn without mentions = %q", got)
	}
	// With userMentions it becomes a real ping.
	if got := slackMrkdwn("hi <@U123>", true); got != "hi <@U123>" {
		t.Fatalf("slackMrkdwn with mentions = %q", got)
	}
	// A ping inside a link label stays escaped.
	if got := slackMrkdwn("[<@U123>](https://example.com)", true); got != "<https://example.com|&lt;@U123&gt;>" {
		t.Fatalf("slackMrkdwn link mention = %q", got)
	}
}

func TestSlackChunks(t *testing.T) {
	// Short text stays one chunk.
	if chunks := slackChunks("hello"); len(chunks) != 1 || chunks[0] != "hello" {
		t.Fatalf("slackChunks short = %q", chunks)
	}
	// A long single line hard-splits at the limit.
	long := strings.Repeat("x", 4000)
	chunks := slackChunks(long)
	if len(chunks) != 2 {
		t.Fatalf("slackChunks long = %d chunks, want 2", len(chunks))
	}
	for _, chunk := range chunks {
		if utf16Len(chunk) > slackChunkLimit {
			t.Fatalf("chunk of %d units exceeds the %d limit", utf16Len(chunk), slackChunkLimit)
		}
	}
}
