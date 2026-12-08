package skills

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

// Frontmatter problems, mirroring readSkillFrontmatter in the fork
// (src/backend/skill-frontmatter.ts).
const (
	ProblemFrontmatterMissing = "frontmatterMissing"
	ProblemFrontmatterInvalid = "frontmatterInvalid"
	ProblemDescriptionLength  = "descriptionLength"
	ProblemNameMismatch       = "nameMismatch"
)

// splitFrontmatter splits a SKILL.md text into its frontmatter block and
// the body after the closing fence. The fences are `---` lines at the
// start of the file (an optional UTF-8 BOM is stripped first), matching
// SKILL_FRONTMATTER in skill-package.ts.
func splitFrontmatter(text string) (frontmatter, rest string, ok bool) {
	text = strings.TrimPrefix(text, "\uFEFF")
	if !strings.HasPrefix(text, "---") {
		return "", "", false
	}
	body := text[3:]
	body = strings.TrimLeft(body, " \t")
	if strings.HasPrefix(body, "\r\n") {
		body = body[2:]
	} else if strings.HasPrefix(body, "\n") {
		body = body[1:]
	} else {
		return "", "", false
	}
	for i := 0; i < len(body); i++ {
		if i != 0 && body[i-1] != '\n' {
			continue
		}
		if !strings.HasPrefix(body[i:], "---") {
			continue
		}
		after := body[i+3:]
		after = strings.TrimLeft(after, " \t")
		if after != "" && !strings.HasPrefix(after, "\n") && !strings.HasPrefix(after, "\r\n") {
			continue
		}
		fm := body[:i]
		fm = strings.TrimSuffix(fm, "\n")
		fm = strings.TrimSuffix(fm, "\r")
		rest := strings.TrimPrefix(after, "\r\n")
		rest = strings.TrimPrefix(rest, "\n")
		return fm, rest, true
	}
	return "", "", false
}

// splitKeyValue splits a `key: value` line. A colon with no following
// space is a plain scalar, not a mapping (YAML rule).
func splitKeyValue(line string) (key, value string, ok bool) {
	i := strings.Index(line, ":")
	if i <= 0 {
		return "", "", false
	}
	key = line[:i]
	if !validKeyName(key) {
		return "", "", false
	}
	rest := line[i+1:]
	if rest == "" {
		return key, "", true
	}
	if rest[0] != ' ' && rest[0] != '\t' {
		return "", "", false
	}
	return key, strings.TrimSpace(rest), true
}

func validKeyName(key string) bool {
	for i, r := range key {
		switch {
		case i == 0 && !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z'):
			return false
		case !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-'):
			return false
		}
	}
	return key != ""
}

// parseScalar parses one YAML scalar value: double-quoted, single-quoted
// or plain (a " #" starts a comment, as in YAML).
func parseScalar(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && v[0] == '"' {
		if s, err := strconv.Unquote(v); err == nil {
			return s
		}
		inner := v[1:]
		if i := strings.LastIndex(inner, "\""); i >= 0 {
			inner = inner[:i]
		}
		inner = strings.ReplaceAll(inner, `\"`, `"`)
		inner = strings.ReplaceAll(inner, `\\`, `\`)
		return inner
	}
	if len(v) >= 2 && v[0] == '\'' {
		inner := v[1:]
		if i := strings.LastIndex(inner, "'"); i >= 0 {
			inner = inner[:i]
		}
		return strings.ReplaceAll(inner, "''", "'")
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	return v
}

// unindentBlock strips the common indent of a block scalar's lines and
// joins them: literally for `|` (one line per line) and folded for `>`
// (single newlines become spaces, blank lines stay newlines).
func unindentBlock(lines []string, folded bool) string {
	minIndent := -1
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		n := 0
		for n < len(l) && (l[n] == ' ' || l[n] == '\t') {
			n++
		}
		if minIndent < 0 || n < minIndent {
			minIndent = n
		}
	}
	if minIndent < 0 {
		minIndent = 0
	}
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			out = append(out, "")
			continue
		}
		if len(l) >= minIndent {
			l = l[minIndent:]
		}
		out = append(out, l)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	if !folded {
		return strings.Join(out, "\n")
	}
	var b strings.Builder
	for i, l := range out {
		if i > 0 {
			if l == "" || out[i-1] == "" {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
		}
		b.WriteString(l)
	}
	return b.String()
}

// parseFrontmatterMap parses a frontmatter block into top-level scalar
// keys and list keys. Only what the host reads is kept: name,
// description, example-prompt and allowed-tools. Nested maps are
// ignored; a frontmatter with no top-level key at all is not a record
// and fails. This is a minimal YAML reader, not a full parser: it
// handles `key: value` (plain, single/double quoted), block scalars
// (`|` and `>`) and `- item` lists. Full YAML (anchors, flow maps,
// nested lists) is out of scope for the host.
func parseFrontmatterMap(block string) (scalars map[string]string, lists map[string][]string, err error) {
	scalars = map[string]string{}
	lists = map[string][]string{}
	lines := strings.Split(block, "\n")
	i := 0
	for i < len(lines) {
		raw := strings.TrimSuffix(lines[i], "\r")
		i++
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if raw[0] == ' ' || raw[0] == '\t' {
			// Indented content outside a block/list: nested value, ignore.
			continue
		}
		key, value, ok := splitKeyValue(raw)
		if !ok {
			// Not a key line (e.g. a bare list): not a skill record field.
			continue
		}
		switch value {
		case "|", ">", "|-", ">-", "|+", ">+":
			folded := value[0] == '>'
			var collected []string
			for i < len(lines) {
				l := strings.TrimSuffix(lines[i], "\r")
				if l == "" {
					collected = append(collected, "")
					i++
					continue
				}
				if l[0] != ' ' && l[0] != '\t' {
					break
				}
				collected = append(collected, l)
				i++
			}
			scalars[key] = unindentBlock(collected, folded)
			continue
		}
		if value != "" {
			scalars[key] = parseScalar(value)
			continue
		}
		// Empty value: a `- item` list, a nested map, or an empty string.
		j := i
		isList := false
		for j < len(lines) {
			l := strings.TrimSuffix(lines[j], "\r")
			if strings.TrimSpace(l) == "" {
				j++
				continue
			}
			if strings.HasPrefix(strings.TrimSpace(l), "- ") {
				isList = true
			}
			break
		}
		if isList {
			var items []string
			for i < len(lines) {
				l := strings.TrimSuffix(lines[i], "\r")
				if strings.TrimSpace(l) == "" {
					i++
					continue
				}
				t := strings.TrimSpace(l)
				if !strings.HasPrefix(t, "- ") {
					break
				}
				items = append(items, parseScalar(strings.TrimSpace(strings.TrimPrefix(t, "- "))))
				i++
			}
			lists[key] = items
			continue
		}
		// Nested map (or empty): skip its indented lines, record empty.
		scalars[key] = ""
		for i < len(lines) {
			l := lines[i]
			if l == "" || l[0] == ' ' || l[0] == '\t' {
				i++
				continue
			}
			break
		}
	}
	if len(scalars) == 0 && len(lists) == 0 {
		return nil, nil, errInvalid("skill frontmatter is not a key-value record")
	}
	return scalars, lists, nil
}

// splitTools splits an allowed-tools value: a flow list `[a, b]` or a
// comma-separated plain scalar.
func splitTools(v string) []string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "[")
	v = strings.TrimSuffix(v, "]")
	var out []string
	for _, part := range strings.Split(v, ",") {
		if s := parseScalar(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ValidateSkill enforces the inspectArchive bounds (skill-package.ts):
// a non-empty name of at most 80 UTF-16 units and a non-empty
// description of at most 1024 UTF-16 units.
func ValidateSkill(name, description string) error {
	if strings.TrimSpace(name) == "" {
		return errInvalid("skill name is required")
	}
	if !utf16LenOK(name, MaxSkillNameLen) {
		return errInvalid("skill name is too long")
	}
	if strings.TrimSpace(description) == "" {
		return errInvalid("skill description is required")
	}
	if !utf16LenOK(description, MaxDescriptionLen) {
		return errInvalid("skill description is too long")
	}
	return nil
}

// ParseSkillMarkdown parses a SKILL.md text into a Bundle: frontmatter
// metadata (name, description, allowed-tools), the instructions body
// after the fence, and the slug derived from the name.
func ParseSkillMarkdown(text string) (*Bundle, error) {
	fm, rest, ok := splitFrontmatter(text)
	if !ok {
		return nil, errInvalid("skill frontmatter is missing")
	}
	scalars, lists, err := parseFrontmatterMap(fm)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(scalars["name"])
	description := strings.TrimSpace(scalars["description"])
	if err := ValidateSkill(name, description); err != nil {
		return nil, err
	}
	var tools []string
	if v, ok := lists["allowed-tools"]; ok {
		tools = v
	} else if v, ok := scalars["allowed-tools"]; ok && v != "" {
		tools = splitTools(v)
	}
	return &Bundle{
		Slug:         Slugify(name),
		Name:         name,
		Description:  description,
		Instructions: strings.TrimSpace(rest),
		AllowedTools: tools,
	}, nil
}

// ReadSkillFrontmatter reads only the description of a SKILL.md text
// and reports the problem a folder skill has, mirroring
// readSkillFrontmatter in the fork. problem is "" when the skill is
// usable: the name must equal the directory slug.
func ReadSkillFrontmatter(text, slug string) (description string, problem string) {
	fm, _, ok := splitFrontmatter(text)
	if !ok {
		return "", ProblemFrontmatterMissing
	}
	scalars, _, err := parseFrontmatterMap(fm)
	if err != nil {
		return "", ProblemFrontmatterInvalid
	}
	description = strings.TrimSpace(scalars["description"])
	if description == "" || !utf16LenOK(description, MaxDescriptionLen) {
		return description, ProblemDescriptionLength
	}
	if scalars["name"] != slug {
		return description, ProblemNameMismatch
	}
	return description, ""
}

// accentFold maps the Latin-1 accented letters to their base letter, the
// part of NFKD normalization (skill-package.ts slugify) that matters for
// pt-BR names. The Go stdlib has no NFKD; other scripts fall through to
// the "-" replacement below, which is a documented deviation.
var accentFold = map[rune]rune{
	'à': 'a', 'á': 'a', 'â': 'a', 'ã': 'a', 'ä': 'a', 'å': 'a',
	'ç': 'c',
	'è': 'e', 'é': 'e', 'ê': 'e', 'ë': 'e',
	'ì': 'i', 'í': 'i', 'î': 'i', 'ï': 'i',
	'ñ': 'n',
	'ò': 'o', 'ó': 'o', 'ô': 'o', 'õ': 'o', 'ö': 'o',
	'ù': 'u', 'ú': 'u', 'û': 'u', 'ü': 'u',
	'ý': 'y', 'ÿ': 'y',
	'À': 'a', 'Á': 'a', 'Â': 'a', 'Ã': 'a', 'Ä': 'a', 'Å': 'a',
	'Ç': 'c',
	'È': 'e', 'É': 'e', 'Ê': 'e', 'Ë': 'e',
	'Ì': 'i', 'Í': 'i', 'Î': 'i', 'Ï': 'i',
	'Ñ': 'n',
	'Ò': 'o', 'Ó': 'o', 'Ô': 'o', 'Õ': 'o', 'Ö': 'o',
	'Ù': 'u', 'Ú': 'u', 'Û': 'u', 'Ü': 'u',
	'Ý': 'y',
}

// Slugify derives the URL slug of a skill name, mirroring slugify in
// skill-package.ts: lowercase, non-alphanumerics collapse to one "-",
// at most 64 chars, and a `skill-<sha256 hex>` fallback when nothing
// usable remains.
func Slugify(name string) string {
	var b strings.Builder
	lastDash := true
	for _, r := range strings.ToLower(name) {
		if f, ok := accentFold[r]; ok {
			r = f
		}
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > MaxSlugLen {
		slug = strings.Trim(slug[:MaxSlugLen], "-")
	}
	if slug != "" {
		return slug
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(name)))
	return "skill-" + hex.EncodeToString(sum[:])[:12]
}

// SkillMarkdown renders a SKILL.md text from name, description and
// instructions. Values are double-quoted (strconv.Quote), which is valid
// YAML for plain strings; the learner uses this for new skills.
func SkillMarkdown(name, description, instructions string) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("name: " + strconv.Quote(name) + "\n")
	b.WriteString("description: " + strconv.Quote(description) + "\n")
	b.WriteString("---\n\n")
	b.WriteString(strings.TrimSpace(instructions))
	b.WriteString("\n")
	return b.String()
}

// SetFrontmatterValue replaces (or inserts) one top-level key in the
// frontmatter of a SKILL.md text, preserving every other line
// byte-for-byte. The learner uses it to revise a description without
// re-serializing the metadata (the Bun learner keeps {...metadata}).
// It returns false when the text has no frontmatter.
func SetFrontmatterValue(text, key, value string) (string, bool) {
	fm, rest, ok := splitFrontmatter(text)
	if !ok {
		return text, false
	}
	line := key + ": " + strconv.Quote(value)
	var lines []string
	if fm != "" {
		lines = strings.Split(fm, "\n")
	}
	found := false
	for i, l := range lines {
		if k, _, ok := splitKeyValue(strings.TrimSuffix(l, "\r")); ok && k == key {
			lines[i] = line
			found = true
			break
		}
	}
	if !found {
		lines = append([]string{line}, lines...)
	}
	return "---\n" + strings.Join(lines, "\n") + "\n---\n" + rest, true
}
