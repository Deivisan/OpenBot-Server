package connectors

import (
	"regexp"
	"strconv"
	"strings"
)

// Slack mrkdwn rendering (Bun src/backend/messaging/slack/slack-render.ts,
// fork pin e65d5921e7).
//
// The turn answer is markdown; Slack wants mrkdwn. The conversion is
// Bun's, line by line: escape & < >, code fences pass through
// untouched (the fence lines themselves collapse to plain ```),
// quotes become "> ", headings become *bold*, bullets become "• ",
// code spans pass through, **bold** becomes *bold* (Slack's bold),
// *italic* becomes _italic_, ~~strike~~ becomes ~strike~, and
// [label](url) becomes <url|label>. With userMentions the
// &lt;@U...&gt; escapes become real <@U...> pings.

// slackChunkLimit is the per-message chunk size (Bun
// SLACK_CHUNK_CHARACTERS = 3_900 in slack-render.ts). Chunking is
// the same chunkMarkdown the Telegram transport ports
// (telegramChunks), at the Slack limit.
const slackChunkLimit = 3900

// slackChunks splits rendered mrkdwn into chunks of at most
// slackChunkLimit UTF-16 units, fence-aware like Bun's chunkMarkdown.
func slackChunks(text string) []string {
	return telegramChunks(text, slackChunkLimit)
}

const slackFence = "```"

// slackMrkdwn converts markdown to Slack mrkdwn (Bun slackMrkdwn).
// userMentions renders @mentions as real Slack pings (<@U...>);
// without it they stay escaped text.
func slackMrkdwn(markdown string, userMentions bool) string {
	lines := strings.Split(slackEscape(markdown), "\n")
	inFence := false
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), slackFence) {
			inFence = !inFence
			lines[i] = slackFence
			continue
		}
		if inFence {
			continue
		}
		lines[i] = slackInlineMrkdwn(slackBlockMrkdwn(line), userMentions)
	}
	return strings.Join(lines, "\n")
}

func slackEscape(text string) string {
	text = strings.ReplaceAll(text, "&", "&amp;")
	text = strings.ReplaceAll(text, "<", "&lt;")
	text = strings.ReplaceAll(text, ">", "&gt;")
	return text
}

var slackQuotePattern = regexp.MustCompile(`^ {0,3}&gt; ?(.*)$`)
var slackHeadingPattern = regexp.MustCompile(`^#{1,6}\s+(.*)$`)
var slackBulletPattern = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)

// slackBlockMrkdwn converts one non-fence line's block markup (Bun
// blockMrkdwn).
func slackBlockMrkdwn(line string) string {
	if m := slackQuotePattern.FindStringSubmatch(line); m != nil {
		return "> " + m[1]
	}
	if m := slackHeadingPattern.FindStringSubmatch(line); m != nil {
		return "**" + m[1] + "**"
	}
	if m := slackBulletPattern.FindStringSubmatch(line); m != nil {
		return m[1] + "• " + m[2]
	}
	return line
}

var (
	slackBoldPattern    = regexp.MustCompile(`\*\*(.+?)\*\*|__(.+?)__`)
	slackStrikePattern  = regexp.MustCompile(`~~(.+?)~~`)
	slackLinkPattern    = regexp.MustCompile(`\[([^\]]+)\]\((https?:\/\/[^)\s]+)\)`)
	slackAngleSplit     = regexp.MustCompile(`(<[^>]*>)`)
	slackUserPingEscape = regexp.MustCompile(`&lt;@([UW][A-Z0-9]+)&gt;`)
)

// slackInlineMrkdwn converts one line's inline markup (Bun
// inlineMrkdwn). Code spans pass through untouched; bold is held
// aside in \uE001 placeholders while italic/strike/links convert,
// then restored as Slack *bold*.
func slackInlineMrkdwn(line string, userMentions bool) string {
	parts := splitSlackCodeSpans(line)
	for i, part := range parts {
		if len(part) > 1 && strings.HasPrefix(part, "`") && strings.HasSuffix(part, "`") {
			continue
		}
		bold := []string{}
		converted := slackBoldPattern.ReplaceAllStringFunc(part, func(m string) string {
			sub := slackBoldPattern.FindStringSubmatch(m)
			text := sub[1]
			if text == "" {
				text = sub[2]
			}
			bold = append(bold, text)
			return "\uE001" + strconv.Itoa(len(bold)-1) + "\uE001"
		})
		// The Bun italic regex uses lookbehind/lookahead, which
		// RE2 cannot express — the same manual scan the Telegram
		// renderer uses, wrapping the span in Slack _ marks.
		converted = telegramItalicRunes([]rune(converted), '*', telegramIsWordRune, "_", "_")
		converted = slackStrikePattern.ReplaceAllString(converted, "~$1~")
		converted = slackLinkPattern.ReplaceAllString(converted, "<$2|$1>")
		converted = replaceSlackBoldPlaceholders(converted, bold)
		if !userMentions {
			parts[i] = converted
			continue
		}
		// Mentions become real pings only outside <...> links.
		// Go's Split drops the matches, unlike JS split with a
		// capture group, so walk the link matches and ping only
		// the gaps between them.
		parts[i] = slackPingOutsideLinks(converted)
	}
	return strings.Join(parts, "")
}

func slackPingOutsideLinks(converted string) string {
	var out strings.Builder
	last := 0
	for _, loc := range slackAngleSplit.FindAllStringIndex(converted, -1) {
		out.WriteString(slackUserPingEscape.ReplaceAllString(converted[last:loc[0]], "<@$1>"))
		out.WriteString(converted[loc[0]:loc[1]])
		last = loc[1]
	}
	out.WriteString(slackUserPingEscape.ReplaceAllString(converted[last:], "<@$1>"))
	return out.String()
}

var slackBoldPlaceholder = regexp.MustCompile("\uE001(\\d+)\uE001")

func replaceSlackBoldPlaceholders(text string, bold []string) string {
	return slackBoldPlaceholder.ReplaceAllStringFunc(text, func(m string) string {
		idx, err := strconv.Atoi(slackBoldPlaceholder.FindStringSubmatch(m)[1])
		if err != nil || idx < 0 || idx >= len(bold) {
			return ""
		}
		return "*" + bold[idx] + "*"
	})
}

// splitSlackCodeSpans splits a line on `code` spans, keeping the
// spans (Bun .split(/(`[^`]*`)/)).
func splitSlackCodeSpans(line string) []string {
	var parts []string
	rest := line
	for {
		start := strings.Index(rest, "`")
		if start < 0 {
			parts = append(parts, rest)
			return parts
		}
		end := strings.Index(rest[start+1:], "`")
		if end < 0 {
			parts = append(parts, rest)
			return parts
		}
		end = start + 1 + end
		parts = append(parts, rest[:start], rest[start:end+1])
		rest = rest[end+1:]
	}
}
