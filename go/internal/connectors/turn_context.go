package connectors

import (
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// Turn prompt context (Bun messaging-prompt.ts messagingPromptText
// and messaging-threads.ts prepare, fork pin e65d5921e7): the turn
// prompt carries the earlier messages of the thread and the message
// this one replies to, before the message itself. The Go host does
// not build the full Bun prompt (platform header, guidance, saved
// memories) — those producers do not exist here — only the two
// context sections, in the Bun format:
//
//	--- earlier messages (context, oldest first, with their message id) ---
//	[2026-12-09T00:00:00.000Z] (id 123) Ana: hello
//	--- the message this one replies to (context) ---
//	[2026-12-09T00:00:00.000Z] Ana: quoted
//	--- message ---
//	<message text>
//
// With neither section the text is returned unchanged, so a turn
// without context is byte-identical to before.

// turnContextMessage is one earlier message, or the replied-to
// message (Bun MessagingContextMessage: id, authorName, text,
// sentAt). sentAt is ISO 8601 with milliseconds, like Bun's
// toISOString; "" when the source has no time.
type turnContextMessage struct {
	id         string
	authorName string
	text       string
	sentAt     string
}

// turnContextMessages is the Bun CONTEXT_MESSAGES cap
// (messaging-prompt.ts): at most 30 earlier messages ride the turn.
const turnContextMessages = 30

// turnContextCharacters is the Bun CONTEXT_CHARACTERS cap: the
// kept earlier messages total at most 12_000 characters, counted
// in UTF-16 units like JS string length.
const turnContextCharacters = 12000

// turnContextReplyCharacters is the Bun REPLY_CHARACTERS cap: the
// replied-to text is sliced to 4_000 UTF-16 units.
const turnContextReplyCharacters = 4000

// turnContextTime formats one unix second the way Bun renders a
// context sentAt (Date.toISOString: milliseconds, UTC).
func turnContextTime(sec int64) string {
	return time.Unix(sec, 0).UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

// turnContextTimeSlackTS formats one Slack ts ("seconds.fraction")
// the same way. It parses the string with integer math: a float64
// cannot hold a Slack ts at millisecond precision
// (1700000001.100 formats as .099 after float64 subtraction).
func turnContextTimeSlackTS(ts string) string {
	sec, frac, _ := strings.Cut(ts, ".")
	whole, _ := strconv.ParseInt(sec, 10, 64)
	// Pad or truncate the fraction to nanoseconds.
	for len(frac) < 9 {
		frac += "0"
	}
	nanos, _ := strconv.ParseInt(frac[:9], 10, 64)
	return time.Unix(whole, nanos).UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

// turnContextText renders the Bun context sections around the turn
// text: the earlier messages (oldest first, with their message id),
// then the replied-to message, then the message itself under the
// "--- message ---" marker. Either section may be absent; with
// neither, the text comes back unchanged.
func turnContextText(context []turnContextMessage, replyTo *turnContextMessage, text string) string {
	context = turnContextBound(context)
	if len(context) == 0 && replyTo == nil {
		return text
	}
	var b strings.Builder
	if len(context) > 0 {
		b.WriteString("--- earlier messages (context, oldest first, with their message id) ---\n")
		for _, message := range context {
			if message.sentAt != "" {
				b.WriteString("[" + message.sentAt + "] ")
			}
			if message.id != "" {
				b.WriteString("(id " + message.id + ") ")
			}
			b.WriteString(message.authorName + ": " + message.text + "\n")
		}
	}
	if replyTo != nil {
		b.WriteString("--- the message this one replies to (context) ---\n")
		if replyTo.sentAt != "" {
			b.WriteString("[" + replyTo.sentAt + "] ")
		}
		b.WriteString(replyTo.authorName + ": " + turnContextTruncate(replyTo.text, turnContextReplyCharacters) + "\n")
	}
	b.WriteString("--- message ---\n" + text)
	return b.String()
}

// turnContextBound keeps the Bun boundedContext window: the newest
// turnContextMessages messages, walked newest-first, stopping when
// the kept text, author names and ids pass
// turnContextCharacters UTF-16 units, then back in oldest-first
// order.
func turnContextBound(messages []turnContextMessage) []turnContextMessage {
	kept := make([]turnContextMessage, 0, turnContextMessages)
	characters := 0
	for i := len(messages) - 1; i >= 0 && len(kept) < turnContextMessages; i-- {
		message := messages[i]
		characters += utf16Length(message.text) + utf16Length(message.authorName) + utf16Length(message.id)
		if characters > turnContextCharacters {
			break
		}
		kept = append([]turnContextMessage{message}, kept...)
	}
	return kept
}

// utf16Length counts the UTF-16 code units of s, like a JS string
// length (Bun counts characters this way everywhere on the wire).
func utf16Length(s string) int {
	return len(utf16.Encode([]rune(s)))
}

// turnContextTruncate slices s to at most n UTF-16 code units, like
// JS String.slice(0, n). A cut through an astral character drops
// its lone high surrogate instead of emitting U+FFFD: a Go string
// cannot hold the lone surrogate JS slice would keep.
func turnContextTruncate(s string, n int) string {
	units := utf16.Encode([]rune(s))
	if len(units) <= n {
		return s
	}
	units = units[:n]
	if len(units) > 0 && units[len(units)-1] >= 0xD800 && units[len(units)-1] <= 0xDBFF {
		units = units[:len(units)-1]
	}
	return string(utf16.Decode(units))
}
