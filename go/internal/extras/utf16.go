package extras

import "strings"

// utf16Len returns the length of s in UTF-16 code units — the unit JS
// `.length` counts on the wire. Every string limit in the contracts is
// in these units, not bytes and not runes: an accented latin character
// is 1 unit, an astral character (emoji) is 2. Using bytes would
// over-count accented pt-BR text and reject titles the app accepts;
// using runes would under-count emoji.
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// truncateUTF16 cuts s to at most limit UTF-16 code units, never
// splitting a rune. Byte slicing would corrupt multi-byte characters.
func truncateUTF16(s string, limit int) string {
	if utf16Len(s) <= limit {
		return s
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		width := 1
		if r > 0xFFFF {
			width = 2
		}
		if n+width > limit {
			break
		}
		b.WriteRune(r)
		n += width
	}
	return b.String()
}
