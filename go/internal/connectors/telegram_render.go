// Telegram markdown→HTML renderer (Bun telegram-render.ts, fork pin
// e65d5921e7). The agent's reply is markdown; Telegram only accepts
// the HTML subset of parse_mode HTML, so the driver renders each
// chunk before sending it and falls back to plain text when the
// render is too long or Telegram rejects it as unparsable (see
// TelegramDriver.postTelegramChunk).
//
// The port is structural: the line loop (fences, quotes, headings,
// bullets), the inline pass (code spans, links, mentions, styles),
// the nesting fix, and the U+E002 link placeholders are all the
// Bun shape. Two Bun regexes do not survive the move to Go's RE2:
// the lookbehind/lookahead guards of the italic patterns and of the
// mention guard, and the backreference of the empty-tag strip —
// those are hand scans below, with the same guards documented on
// each. Everything else is a regexp over the same patterns.

package connectors

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

// telegramTextLimit is the rendered-HTML byte cap per answer part
// (Bun TELEGRAM_TEXT_LIMIT = 32_000 in
// packages/contracts/src/signal-protocol/telegram-route.ts): a part
// whose HTML is longer is sent as plain text instead.
const telegramTextLimit = 32000

// telegramLinkMark is the private-use placeholder delimiter Bun uses
// around extracted links and mentions (\uE002N\uE002 in
// telegram-render.ts): the <a> tags are built first, hidden behind
// placeholders while the text is escaped and styled, and restored
// at the end, so escaping and styling never see inside a tag.
const telegramLinkMark = "\uE002"

var (
	// telegramCodeSpanRe matches one inline code span (`...`).
	telegramCodeSpanRe = regexp.MustCompile("(`[^`]+`)")
	// telegramLinkRe matches a markdown link with an http(s) URL.
	telegramLinkRe = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^)\s]+)\)`)
	// telegramMentionRe matches a numeric @mention (5-20 digits).
	telegramMentionRe = regexp.MustCompile(`@([0-9]{5,20})\b`)
	// telegramBoldRe matches **bold** or __bold__ (lazy content).
	telegramBoldRe = regexp.MustCompile(`\*\*(.+?)\*\*|__(.+?)__`)
	// telegramStrikeRe matches ~~struck~~ (lazy content).
	telegramStrikeRe = regexp.MustCompile(`~~(.+?)~~`)
	// telegramStyleTagRe matches one <b>/<i>/<s> tag, opening or
	// closing, for the nesting fix.
	telegramStyleTagRe = regexp.MustCompile(`<(/?)([bis])>`)
	// telegramPlaceholderRe matches one restored link placeholder.
	telegramPlaceholderRe = regexp.MustCompile("\uE002(\\d+)\uE002")
	// telegramHeadingRe matches an ATX heading line.
	telegramHeadingRe = regexp.MustCompile(`^#{1,6}\s+(.*)$`)
	// telegramBulletRe matches an unordered list item, keeping its
	// indent.
	telegramBulletRe = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)
	// telegramQuoteRe matches one quote line, keeping its content.
	telegramQuoteRe = regexp.MustCompile(`^>\s?(.*)$`)
	// telegramCodeLangRe reads the language off a fence opener.
	telegramCodeLangRe = regexp.MustCompile("^\\s*```([\\w+#.-]+)\\s*$")
)

// telegramHTML renders markdown to the Telegram HTML subset (Bun
// telegramHtml). mentionName resolves a numeric user id to a display
// name for tg://user links; a nil mentionName leaves mentions inert
// instead (Bun passes the chat state's name lookup, or nothing).
// Headings become bold, bullets become "• ", quotes become a
// blockquote, fenced code becomes <pre> (with a language class when
// the fence names one). Anything Telegram does not support —
// tables, images, horizontal rules — has no special case: the line
// rides through the inline pass as text, escaped.
func telegramHTML(markdown string, mentionName func(string) string) string {
	var out []string
	var fence []string
	language := ""
	var quote []string
	flushQuote := func() {
		if len(quote) > 0 {
			out = append(out, "<blockquote>"+strings.Join(quote, "\n")+"</blockquote>")
			quote = nil
		}
	}
	for _, line := range strings.Split(markdown, "\n") {
		if strings.HasPrefix(strings.TrimLeftFunc(line, unicode.IsSpace), "```") {
			if fence != nil {
				out = append(out, telegramPreHTML(fence, language))
				fence = nil
			} else {
				flushQuote()
				fence = []string{}
				language = telegramCodeLanguage(line)
			}
			continue
		}
		if fence != nil {
			fence = append(fence, telegramEscapeHTML(line))
			continue
		}
		if m := telegramQuoteRe.FindStringSubmatch(line); m != nil {
			quote = append(quote, telegramInlineHTML(m[1], mentionName))
			continue
		}
		flushQuote()
		out = append(out, telegramBlockHTML(line, mentionName))
	}
	flushQuote()
	if fence != nil {
		out = append(out, telegramPreHTML(fence, language))
	}
	return strings.Join(out, "\n")
}

// telegramPlainText is the plain-text form of markdown (Bun
// telegramPlainText): the text unchanged except mentions are made
// inert, so Telegram does not link them.
func telegramPlainText(markdown string) string {
	return telegramInertMentions(markdown)
}

// telegramCodeLanguage reads the language off a fence opener line
// (Bun codeLanguage), or "" when the fence names none.
func telegramCodeLanguage(fenceLine string) string {
	if m := telegramCodeLangRe.FindStringSubmatch(fenceLine); m != nil {
		return m[1]
	}
	return ""
}

// telegramPreHTML renders a fenced code block (Bun preHtml). The
// lines arrive already escaped; the language is confined to
// [\w+#.-] by the fence regex, so it cannot break out of the
// class attribute.
func telegramPreHTML(lines []string, language string) string {
	code := strings.Join(lines, "\n")
	if language != "" {
		return `<pre><code class="language-` + language + `">` + code + `</code></pre>`
	}
	return `<pre>` + code + `</pre>`
}

// telegramBlockHTML renders one non-fence, non-quote line (Bun
// blockHtml): a heading becomes bold, a bullet becomes "• " with
// its indent kept, anything else rides the inline pass.
func telegramBlockHTML(line string, mentionName func(string) string) string {
	if m := telegramHeadingRe.FindStringSubmatch(line); m != nil {
		return "<b>" + telegramInlineHTML(m[1], mentionName) + "</b>"
	}
	if m := telegramBulletRe.FindStringSubmatch(line); m != nil {
		return m[1] + "• " + telegramInlineHTML(m[2], mentionName)
	}
	return telegramInlineHTML(line, mentionName)
}

// telegramInlineHTML renders the inline markup of one line (Bun
// inlineHtml): code spans, links, mentions, then bold, italic and
// strikethrough, with the nesting fix and the link placeholders
// restored at the end.
func telegramInlineHTML(line string, mentionName func(string) string) string {
	parts := telegramSplitCodeSpans(line)
	var out strings.Builder
	for _, part := range parts {
		if len(part) > 2 && strings.HasPrefix(part, "`") && strings.HasSuffix(part, "`") {
			out.WriteString("<code>" + telegramEscapeHTML(part[1:len(part)-1]) + "</code>")
			continue
		}
		out.WriteString(telegramInlineStyles(part, mentionName))
	}
	return out.String()
}

// telegramInlineStyles renders one code-free segment: links and
// mentions are extracted behind placeholders, the rest is escaped
// and styled, and the placeholders are restored (Bun inlineHtml's
// inner map).
func telegramInlineStyles(part string, mentionName func(string) string) string {
	var links []string
	text := telegramReplaceAll(telegramLinkRe, part, func(groups []string) string {
		links = append(links, `<a href="`+telegramEscapeHTML(groups[2])+`">`+telegramEscapeHTML(telegramInertMentions(groups[1]))+`</a>`)
		return telegramLinkMark + strconv.Itoa(len(links)-1) + telegramLinkMark
	})
	if mentionName != nil {
		text = telegramReplaceMentions(text, func(userID string) string {
			links = append(links, `<a href="tg://user?id=`+userID+`">`+telegramEscapeHTML(mentionName(userID))+`</a>`)
			return telegramLinkMark + strconv.Itoa(len(links)-1) + telegramLinkMark
		})
	} else {
		text = telegramInertMentions(text)
	}
	// Style order is the Bun order: bold, then *italic*, then
	// _italic_, then strike, then the nesting fix — the fix must
	// see the strike tags too, or a strike overlapping a bold
	// would ship mis-nested.
	styled := telegramNestedStyleTags(
		telegramReplaceAll(telegramStrikeRe,
			telegramItalicUnderscore(
				telegramItalicStar(
					telegramReplaceAll(telegramBoldRe, telegramEscapeHTML(text), func(groups []string) string {
						if groups[1] != "" {
							return "<b>" + groups[1] + "</b>"
						}
						return "<b>" + groups[2] + "</b>"
					}),
				),
			),
			func(groups []string) string {
				return "<s>" + groups[1] + "</s>"
			}),
	)
	return telegramReplaceAll(telegramPlaceholderRe, styled, func(groups []string) string {
		n, _ := strconv.Atoi(groups[1])
		return links[n]
	})
}

// telegramSplitCodeSpans splits a line on inline code spans, keeping
// the spans in the result (Bun inlineHtml's .split(/(`[^`]+`)/)).
func telegramSplitCodeSpans(line string) []string {
	locs := telegramCodeSpanRe.FindAllStringIndex(line, -1)
	if len(locs) == 0 {
		return []string{line}
	}
	var parts []string
	prev := 0
	for _, loc := range locs {
		if loc[0] > prev {
			parts = append(parts, line[prev:loc[0]])
		}
		parts = append(parts, line[loc[0]:loc[1]])
		prev = loc[1]
	}
	if prev < len(line) {
		parts = append(parts, line[prev:])
	}
	return parts
}

// telegramReplaceAll rewrites every non-overlapping match of re in
// s, calling f with the match's capture groups (group 0 is the
// whole match). It is ReplaceAllStringFunc with submatches, which
// the stdlib does not offer.
func telegramReplaceAll(re *regexp.Regexp, s string, f func(groups []string) string) string {
	locs := re.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var out strings.Builder
	prev := 0
	for _, loc := range locs {
		out.WriteString(s[prev:loc[0]])
		groups := make([]string, len(loc)/2)
		for i := range groups {
			if loc[2*i] == -1 {
				groups[i] = ""
				continue
			}
			groups[i] = s[loc[2*i]:loc[2*i+1]]
		}
		out.WriteString(f(groups))
		prev = loc[1]
	}
	out.WriteString(s[prev:])
	return out.String()
}

// telegramReplaceMentions rewrites numeric @mentions with f, except
// a mention preceded by a word character or @ (Bun's (?<![\w@])
// guard, which RE2 cannot express). A mention the guard rejects is
// left literal.
func telegramReplaceMentions(s string, f func(userID string) string) string {
	locs := telegramMentionRe.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var out strings.Builder
	prev := 0
	for _, loc := range locs {
		if loc[0] > 0 {
			if r := telegramPrevRune(s, loc[0]); r != 0 && (telegramIsWordRune(r) || r == '@') {
				continue
			}
		}
		out.WriteString(s[prev:loc[0]])
		out.WriteString(f(s[loc[2]:loc[3]]))
		prev = loc[1]
	}
	out.WriteString(s[prev:])
	return out.String()
}

// telegramPrevRune returns the rune ending just before byte offset
// i in s, or 0 at the start of the string.
func telegramPrevRune(s string, i int) rune {
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return r
}

// telegramIsWordRune reports whether r is a JS \w character
// (ASCII letters, digits and underscore).
func telegramIsWordRune(r rune) bool {
	return r == '_' ||
		(r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9')
}

// telegramIsWordLikeRune reports whether r is a JS \p{L}, \p{N},
// \p{M} or underscore character — the class the underscore-italic
// guards use.
func telegramIsWordLikeRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r)
}

// telegramItalicStar renders *italic* spans with the Bun guards
// (italic regex, RE2 cannot express its lookbehind/lookahead): the
// opener must not be preceded by a word character or *, and must
// not be followed by whitespace; the closer must not be preceded
// by whitespace, and must not be followed by a word character or
// *. The content is the shortest span satisfying the closer guards
// (the lazy .+? of the Bun regex): the first closer that passes
// wins, and an opener with no closer stays literal.
func telegramItalicStar(s string) string {
	return telegramItalicRunes([]rune(s), '*', telegramIsWordRune, "<i>", "</i>")
}

// telegramItalicUnderscore renders _italic_ spans with the Bun
// guards (underscore italic regex): the opener must not be preceded
// by a letter, number, mark or underscore, and must not be followed
// by whitespace; the closer must not be preceded by whitespace,
// and must not be followed by a letter, number, mark or underscore.
func telegramItalicUnderscore(s string) string {
	return telegramItalicRunes([]rune(s), '_', telegramIsWordLikeRune, "<i>", "</i>")
}

// telegramItalicRunes renders italic spans delimited by mark, with
// guard deciding which runes count as word characters around the
// markers (see telegramItalicStar / telegramItalicUnderscore), and
// open/close wrapping the span (Telegram <i> tags, Slack _ marks).
func telegramItalicRunes(r []rune, mark rune, guard func(rune) bool, open, close string) string {
	var out []rune
	for i := 0; i < len(r); {
		if r[i] != mark || i+1 >= len(r) || unicode.IsSpace(r[i+1]) ||
			(i > 0 && (guard(r[i-1]) || r[i-1] == mark)) {
			out = append(out, r[i])
			i++
			continue
		}
		closer := -1
		for j := i + 2; j < len(r); j++ {
			if r[j] != mark || unicode.IsSpace(r[j-1]) {
				continue
			}
			if j+1 < len(r) && (guard(r[j+1]) || r[j+1] == mark) {
				continue
			}
			closer = j
			break
		}
		if closer == -1 {
			out = append(out, r[i])
			i++
			continue
		}
		out = append(out, []rune(open)...)
		out = append(out, r[i+1:closer]...)
		out = append(out, []rune(close)...)
		i = closer + 1
	}
	return string(out)
}

// telegramNestedStyleTags repairs improperly nested <b>/<i>/<s>
// tags (Bun nestedStyleTags): a closing tag closes any tags opened
// inside it first, then reopens them after itself. Empty style
// tags are stripped until none remain.
func telegramNestedStyleTags(html string) string {
	var out strings.Builder
	var open []string
	rest := html
	for {
		loc := telegramStyleTagRe.FindStringSubmatchIndex(rest)
		if loc == nil {
			out.WriteString(rest)
			break
		}
		out.WriteString(rest[:loc[0]])
		tag := rest[loc[0]:loc[1]]
		closing := rest[loc[2]:loc[3]] == "/"
		name := rest[loc[4]:loc[5]]
		if !closing {
			open = append(open, name)
			out.WriteString(tag)
		} else {
			idx := -1
			for k := len(open) - 1; k >= 0; k-- {
				if open[k] == name {
					idx = k
					break
				}
			}
			if idx == -1 {
				out.WriteString(tag)
				rest = rest[loc[1]:]
				continue
			}
			inner := append([]string{}, open[idx+1:]...)
			open = append([]string{}, open[:idx]...)
			open = append(open, inner...)
			for k := len(inner) - 1; k >= 0; k-- {
				out.WriteString("</" + inner[k] + ">")
			}
			out.WriteString(tag)
			for _, n := range inner {
				out.WriteString("<" + n + ">")
			}
		}
		rest = rest[loc[1]:]
	}
	nested := out.String()
	for {
		stripped := nested
		for _, tag := range []string{"b", "i", "s"} {
			stripped = strings.ReplaceAll(stripped, "<"+tag+"></"+tag+">", "")
		}
		if stripped == nested {
			return nested
		}
		nested = stripped
	}
}

// telegramInertMentions makes @mentions inert (Bun inertMentions):
// an @ followed by a word character gets a word joiner (U+2060)
// after it, so Telegram does not link it.
func telegramInertMentions(text string) string {
	var out strings.Builder
	runes := []rune(text)
	for i, r := range runes {
		out.WriteRune(r)
		if r == '@' && i+1 < len(runes) && telegramIsWordRune(runes[i+1]) {
			out.WriteRune('\u2060')
		}
	}
	return out.String()
}

// telegramUnparsable reports whether err is a Telegram "can't parse
// entities" failure (Bun unparsable: errorCode 400 + /parse
// entities/). The match is on the ingress CallError code and
// description — a plain error is never unparsable, and a 429 (or
// any other code) whose description mentions parse entities does
// not retry as plain text.
func telegramUnparsable(err error) bool {
	var ce *ingress.CallError
	if !errors.As(err, &ce) {
		return false
	}
	return ce.Code == 400 && strings.Contains(strings.ToLower(ce.Description), "parse entities")
}
