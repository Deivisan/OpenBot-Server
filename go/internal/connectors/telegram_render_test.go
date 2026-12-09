package connectors

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

func TestTelegramHTMLBasic(t *testing.T) {
	cases := []struct {
		name     string
		markdown string
		want     string
	}{
		{"plain", "hello world", "hello world"},
		{"bold stars", "a **bold** b", "a <b>bold</b> b"},
		{"bold underscores", "a __bold__ b", "a <b>bold</b> b"},
		{"italic star", "a *italic* b", "a <i>italic</i> b"},
		{"italic underscore", "a _italic_ b", "a <i>italic</i> b"},
		{"strike", "a ~~struck~~ b", "a <s>struck</s> b"},
		{"code span", "a `code` b", "a <code>code</code> b"},
		{"code span keeps markup", "`**not bold**`", "<code>**not bold**</code>"},
		{"escape", "a <b> & c > d", "a &lt;b&gt; &amp; c &gt; d"},
		{"escape in code", "`a < b & c`", "<code>a &lt; b &amp; c</code>"},
		{"link", "see [the site](https://example.com/a?b=1&c=2)", `see <a href="https://example.com/a?b=1&amp;c=2">the site</a>`},
		{"link label escaped", "[a <b>](https://example.com)", `<a href="https://example.com">a &lt;b&gt;</a>`},
		{"non http link stays text", "[a](ftp://example.com)", "[a](ftp://example.com)"},
		{"heading", "# Title here", "<b>Title here</b>"},
		{"heading inline", "## **Bold** title", "<b><b>Bold</b> title</b>"},
		{"bullet dash", "- item one", "• item one"},
		{"bullet indented", "  * nested", "  • nested"},
		{"bullet inline", "- a **b** c", "• a <b>b</b> c"},
		{"quote", "> quoted line", "<blockquote>quoted line</blockquote>"},
		{"unclosed bold stays", "**unclosed", "**unclosed"},
		{"unclosed italic stays", "*unclosed", "*unclosed"},
		{"underscore in word", "foo_bar baz", "foo_bar baz"},
		{"star in word", "2*3 = 6", "2*3 = 6"},
		{"nested bold italic", "**bold *italic* bold**", "<b>bold <i>italic</i> bold</b>"},
		{"italic in bold", "*a **b** c*", "<i>a <b>b</b> c</i>"},
		{"overlapping markers fixed", "**a ~~b** c~~", "<b>a <s>b</s></b><s> c</s>"},
		{"nested star bold", "***x***", "<b><i>x</i></b>"},
		{"four stars italic", "a **** b", "a <i>**</i> b"},
		{"table degrades to text", "| a | b |\n|---|---|", "| a | b |\n|---|---|"},
		{"hr degrades to text", "---", "---"},
		{"image degrades to link", "![alt](https://example.com/x.png)", `!<a href="https://example.com/x.png">alt</a>`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := telegramHTML(tc.markdown, nil); got != tc.want {
				t.Errorf("telegramHTML(%q) = %q, want %q", tc.markdown, got, tc.want)
			}
		})
	}
}

func TestTelegramHTMLFences(t *testing.T) {
	cases := []struct {
		name     string
		markdown string
		want     string
	}{
		{"plain fence", "```\ncode < & >\n```", "<pre>code &lt; &amp; &gt;</pre>"},
		{"fence with language", "```go\nfmt.Println()\n```", `<pre><code class="language-go">fmt.Println()</code></pre>`},
		{"fence keeps markup literal", "```\n**not bold**\n```", "<pre>**not bold**</pre>"},
		{"unclosed fence flushed", "before\n```\ncode", "before\n<pre>code</pre>"},
		{"fence then text", "```\ncode\n```\nafter", "<pre>code</pre>\nafter"},
		{"quote inside fence is code", "```\n> not a quote\n```", "<pre>&gt; not a quote</pre>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := telegramHTML(tc.markdown, nil); got != tc.want {
				t.Errorf("telegramHTML(%q) = %q, want %q", tc.markdown, got, tc.want)
			}
		})
	}
}

func TestTelegramHTMLQuotes(t *testing.T) {
	got := telegramHTML("> one\n> two\nplain", nil)
	want := "<blockquote>one\ntwo</blockquote>\nplain"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	got = telegramHTML("> **bold** quote", nil)
	if got != "<blockquote><b>bold</b> quote</blockquote>" {
		t.Errorf("got %q", got)
	}
}

func TestTelegramHTMLMentions(t *testing.T) {
	names := func(id string) string {
		if id == "123456" {
			return "Deivi"
		}
		return id
	}
	got := telegramHTML("hi @123456!", names)
	want := `hi <a href="tg://user?id=123456">Deivi</a>!`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// A mention preceded by a word character or @ is not a
	// mention (Bun lookbehind guard).
	got = telegramHTML("mail@123456 and @@123456", names)
	if got != "mail@123456 and @@123456" {
		t.Errorf("guarded mentions linked: got %q", got)
	}
	// Short and long digit runs are not mentions.
	got = telegramHTML("@1234 and @12345678901234567890123", names)
	if got != "@1234 and @12345678901234567890123" {
		t.Errorf("got %q", got)
	}
	// Without a name lookup the mention is inert, not linked.
	got = telegramHTML("hi @123456!", nil)
	if got != "hi @\u2060123456!" {
		t.Errorf("got %q, want inert mention", got)
	}
	// A non-numeric @handle is inert in plain text too.
	if got := telegramPlainText("ping @deivi now"); got != "ping @\u2060deivi now" {
		t.Errorf("got %q", got)
	}
	if got := telegramPlainText("no mentions here"); got != "no mentions here" {
		t.Errorf("got %q", got)
	}
}

func TestTelegramUnparsable(t *testing.T) {
	// Code 400 + "parse entities" in the description is unparsable
	// (Bun unparsable: TelegramCallError errorCode 400 + /parse
	// entities/).
	if !telegramUnparsable(&ingress.CallError{Code: 400, Description: "Bad Request: can't parse entities: ..."}) {
		t.Error("expected a 400 parse entities error to be unparsable")
	}
	if !telegramUnparsable(&ingress.CallError{Code: 400, Description: "CAN'T PARSE ENTITIES"}) {
		t.Error("expected the match to be case-insensitive")
	}
	// Same code, different description: not unparsable.
	if telegramUnparsable(&ingress.CallError{Code: 400, Description: "Bad Request: chat not found"}) {
		t.Error("expected a chat-not-found error not to be unparsable")
	}
	// Same description, different code: the code matters — a 429
	// whose description mentions parse entities is not unparsable
	// (it retries as a 429 instead).
	if telegramUnparsable(&ingress.CallError{Code: 429, Description: "Too Many Requests: can't parse entities"}) {
		t.Error("expected a 429 error not to be unparsable")
	}
	// A plain error carries no code and is never unparsable.
	if telegramUnparsable(errors.New("ingress: telegram call failed: Bad Request: can't parse entities: ...")) {
		t.Error("expected a plain error not to be unparsable")
	}
	if telegramUnparsable(nil) {
		t.Error("expected a nil error not to be unparsable")
	}
}

// TestTelegramPostRendersHTML drives a turn reply with markup
// through the transport and checks the sendMessage params carry
// the rendered HTML with parse_mode.
func TestTelegramPostRendersHTML(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	turns.reply = "**bold** and *italic* and `code`"
	body := telegramUpdateJSON(t, 1, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 11, 555, "Deivi", "hi"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	sends := fake.callsFor("sendMessage")
	if len(sends) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1 (working post)", len(sends))
	}
	params := sendMessageParams(t, sends[0])
	if params["parse_mode"] != "HTML" {
		t.Errorf("parse_mode = %v, want HTML", params["parse_mode"])
	}
	if params["text"] != telegramWorkingText {
		t.Errorf("text = %v, want the working text", params["text"])
	}
	// The reply edits the working post into the rendered answer.
	edits := editParams(t, fake)
	if len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1", len(edits))
	}
	if edits[0]["parse_mode"] != "HTML" {
		t.Errorf("edit parse_mode = %v, want HTML", edits[0]["parse_mode"])
	}
	if edits[0]["text"] != "<b>bold</b> and <i>italic</i> and <code>code</code>" {
		t.Errorf("edit text = %v", edits[0]["text"])
	}
}

// TestTelegramPostPlainFallbackOnUnparsable makes the first
// sendMessage fail with a parse-entities error and checks the
// driver retries the same chunk once as plain text. The first
// error hits the working post (HTML then plain); the second hits
// the reply edit (HTML then plain).
func TestTelegramPostPlainFallbackOnUnparsable(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	turns.reply = "a **bold** b"
	fake.sendMessageErrs = []error{
		&ingress.CallError{Code: 400, Description: "Bad Request: can't parse entities: ..."},
	}
	fake.editErrs = []error{
		&ingress.CallError{Code: 400, Description: "Bad Request: can't parse entities: ..."},
	}
	body := telegramUpdateJSON(t, 1, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 11, 555, "Deivi", "hi"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	sends := fake.callsFor("sendMessage")
	if len(sends) != 2 {
		t.Fatalf("sendMessage calls = %d, want 2 (HTML then plain working post)", len(sends))
	}
	first := sendMessageParams(t, sends[0])
	if first["parse_mode"] != "HTML" {
		t.Errorf("first parse_mode = %v, want HTML", first["parse_mode"])
	}
	second := sendMessageParams(t, sends[1])
	if _, ok := second["parse_mode"]; ok {
		t.Errorf("second parse_mode = %v, want absent (plain retry)", second["parse_mode"])
	}
	if second["text"] != telegramWorkingText {
		t.Errorf("second text = %v, want the working text", second["text"])
	}
	edits := editParams(t, fake)
	if len(edits) != 2 {
		t.Fatalf("editMessageText calls = %d, want 2 (HTML then plain reply edit)", len(edits))
	}
	if edits[0]["parse_mode"] != "HTML" {
		t.Errorf("first edit parse_mode = %v, want HTML", edits[0]["parse_mode"])
	}
	if _, ok := edits[1]["parse_mode"]; ok {
		t.Errorf("second edit parse_mode = %v, want absent (plain retry)", edits[1]["parse_mode"])
	}
	if edits[1]["text"] != "a **bold** b" {
		t.Errorf("second edit text = %v, want the plain markdown", edits[1]["text"])
	}
}

// TestTelegramPostOtherErrorNoRetry checks a non-parse failure is
// returned without a plain retry. The first error hits the working
// post, the second the reply post: two sends, no edits, no retry.
func TestTelegramPostOtherErrorNoRetry(t *testing.T) {
	r, fake, turns := newLinkedTelegramRegistry(t, testTelegramChatID)
	turns.reply = "hello"
	fake.sendMessageErrs = []error{
		&ingress.CallError{Code: 400, Description: "Bad Request: chat not found"},
		&ingress.CallError{Code: 400, Description: "Bad Request: chat not found"},
	}
	body := telegramUpdateJSON(t, 1, map[string]any{
		"message": telegramMessage(testTelegramChatID, "private", 11, 555, "Deivi", "hi"),
	})
	r.HandleTelegramDelivery(context.Background(), telegramDelivery(testTelegramChatID, body))

	if sends := fake.callsFor("sendMessage"); len(sends) != 2 {
		t.Fatalf("sendMessage calls = %d, want 2 (working + reply, no retry)", len(sends))
	}
	if len(fake.callsFor("editMessageText")) != 0 {
		t.Fatalf("editMessageText calls = %d, want 0 (no working post to edit)", len(fake.callsFor("editMessageText")))
	}
}

// TestTelegramPostChunkHTMLTooLong calls the chunk sender directly
// with markdown whose rendered HTML tops the 32_000-byte cap and
// checks it goes out plain in one call. (A chunk from the chunker
// is at most 3_800 UTF-16 units, so the cap is nearly unreachable
// through Post — the byte check is a Bun safety net, kept here.)
func TestTelegramPostChunkHTMLTooLong(t *testing.T) {
	r, fake, _ := newLinkedTelegramRegistry(t, testTelegramChatID)
	driver := r.telegramDriverFor(&MessagingConnection{WorkspaceID: testTelegramChatID, BotUserID: strptr(testTelegramBotID)})
	markdown := strings.Repeat("&", 7000) // HTML: 35_000 bytes
	chatNum, err := telegramChatNumber(testTelegramChatID)
	if err != nil {
		t.Fatalf("telegramChatNumber: %v", err)
	}
	if _, err := driver.postTelegramChunk(context.Background(), chatNum, "dm", "", markdown); err != nil {
		t.Fatalf("postTelegramChunk: %v", err)
	}
	sends := fake.callsFor("sendMessage")
	if len(sends) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1", len(sends))
	}
	params := sendMessageParams(t, sends[0])
	if _, ok := params["parse_mode"]; ok {
		t.Errorf("parse_mode = %v, want absent (over-long HTML goes plain)", params["parse_mode"])
	}
	if params["text"] != markdown {
		t.Errorf("text is not the plain markdown")
	}
}

func strptr(s string) *string { return &s }
