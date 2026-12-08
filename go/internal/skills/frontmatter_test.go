package skills

import (
	"strings"
	"testing"
)

func TestSplitFrontmatter(t *testing.T) {
	fm, rest, ok := splitFrontmatter("---\nname: foo\ndescription: bar\n---\n\n# Body\n")
	if !ok {
		t.Fatal("expected frontmatter")
	}
	if fm != "name: foo\ndescription: bar" {
		t.Fatalf("frontmatter = %q", fm)
	}
	// One newline after the closing fence is stripped; the blank line
	// after it stays in the rest (ParseSkillMarkdown trims it).
	if rest != "\n# Body\n" {
		t.Fatalf("rest = %q", rest)
	}
	if _, _, ok := splitFrontmatter("# no frontmatter\n"); ok {
		t.Fatal("expected no frontmatter")
	}
	if _, _, ok := splitFrontmatter("---\nname: foo\n"); ok {
		t.Fatal("expected no closing fence")
	}
	// BOM and CRLF are accepted.
	fm, _, ok = splitFrontmatter("\uFEFF---\r\nname: foo\r\ndescription: bar\r\n---\r\nbody")
	if !ok || fm != "name: foo\r\ndescription: bar" {
		t.Fatalf("BOM/CRLF frontmatter = %q, ok = %v", fm, ok)
	}
}

func TestParseSkillMarkdown(t *testing.T) {
	b, err := ParseSkillMarkdown("---\nname: my-skill\ndescription: Does things.\n---\n\nDo the thing.\n")
	if err != nil {
		t.Fatal(err)
	}
	if b.Slug != "my-skill" || b.Name != "my-skill" || b.Description != "Does things." {
		t.Fatalf("bundle = %+v", b)
	}
	if b.Instructions != "Do the thing." {
		t.Fatalf("instructions = %q", b.Instructions)
	}
	// Quoted values.
	b, err = ParseSkillMarkdown("---\nname: \"quoted name\"\ndescription: 'single quoted'\n---\nbody\n")
	if err != nil {
		t.Fatal(err)
	}
	if b.Name != "quoted name" || b.Description != "single quoted" {
		t.Fatalf("quoted bundle = %+v", b)
	}
	// allowed-tools as a list and as a flow list.
	b, err = ParseSkillMarkdown("---\nname: tools\ndescription: d\nallowed-tools:\n  - Read\n  - Bash\n---\nbody\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(b.AllowedTools) != 2 || b.AllowedTools[0] != "Read" || b.AllowedTools[1] != "Bash" {
		t.Fatalf("allowed-tools = %v", b.AllowedTools)
	}
	b, err = ParseSkillMarkdown("---\nname: tools\ndescription: d\nallowed-tools: [Read, Bash]\n---\nbody\n")
	if err != nil || len(b.AllowedTools) != 2 {
		t.Fatalf("flow allowed-tools = %v, err = %v", b.AllowedTools, err)
	}
	// Block scalar description.
	b, err = ParseSkillMarkdown("---\nname: block\ndescription: |\n  Line one\n  Line two\n---\nbody\n")
	if err != nil {
		t.Fatal(err)
	}
	if b.Description != "Line one\nLine two" {
		t.Fatalf("block description = %q", b.Description)
	}
	// Missing name, missing description, overlong description.
	if _, err := ParseSkillMarkdown("---\ndescription: d\n---\nbody\n"); err == nil {
		t.Fatal("expected error for missing name")
	}
	if _, err := ParseSkillMarkdown("---\nname: n\n---\nbody\n"); err == nil {
		t.Fatal("expected error for missing description")
	}
	if _, err := ParseSkillMarkdown("---\nname: n\ndescription: " + strings.Repeat("x", 1025) + "\n---\nbody\n"); err == nil {
		t.Fatal("expected error for long description")
	}
	if _, err := ParseSkillMarkdown("just text, no frontmatter"); err == nil {
		t.Fatal("expected error for missing frontmatter")
	}
}

func TestSlugify(t *testing.T) {
	cases := map[string]string{
		"My Skill":      "my-skill",
		"Café da Manhã": "cafe-da-manha",
		"  spaces  ":    "spaces",
		"a--b":          "a-b",
	}
	for in, want := range cases {
		if got := Slugify(in); got != want {
			t.Fatalf("Slugify(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Slugify("!!!"); !strings.HasPrefix(got, "skill-") {
		t.Fatalf("Slugify(%q) = %q, want skill- prefix", "!!!", got)
	}
	if len(Slugify(strings.Repeat("a", 100))) > MaxSlugLen {
		t.Fatal("slug exceeds the length cap")
	}
}

func TestReadSkillFrontmatter(t *testing.T) {
	desc, problem := ReadSkillFrontmatter("---\nname: foo\ndescription: d\n---\nbody", "foo")
	if problem != "" || desc != "d" {
		t.Fatalf("got %q %q", desc, problem)
	}
	_, problem = ReadSkillFrontmatter("---\nname: bar\ndescription: d\n---\nbody", "foo")
	if problem != ProblemNameMismatch {
		t.Fatalf("problem = %q", problem)
	}
	_, problem = ReadSkillFrontmatter("body only", "foo")
	if problem != ProblemFrontmatterMissing {
		t.Fatalf("problem = %q", problem)
	}
	_, problem = ReadSkillFrontmatter("---\nname: foo\n---\nbody", "foo")
	if problem != ProblemDescriptionLength {
		t.Fatalf("problem = %q", problem)
	}
	_, problem = ReadSkillFrontmatter("---\nname: foo\ndescription: "+strings.Repeat("x", 1025)+"\n---\nbody", "foo")
	if problem != ProblemDescriptionLength {
		t.Fatalf("problem = %q", problem)
	}
}

func TestSetFrontmatterValue(t *testing.T) {
	text := "---\nname: foo\ndescription: old\nextra: keep\n---\n\nbody\n"
	out, ok := SetFrontmatterValue(text, "description", "new")
	if !ok {
		t.Fatal("expected ok")
	}
	if !strings.Contains(out, "description: \"new\"") {
		t.Fatalf("out = %q", out)
	}
	if !strings.Contains(out, "extra: keep") {
		t.Fatalf("extra line lost: %q", out)
	}
	if !strings.HasSuffix(out, "body\n") {
		t.Fatalf("body lost: %q", out)
	}
	out, ok = SetFrontmatterValue(text, "version", "2")
	if !ok || !strings.Contains(out, "version: \"2\"") {
		t.Fatalf("insert failed: %q", out)
	}
	if _, ok := SetFrontmatterValue("no fence", "description", "x"); ok {
		t.Fatal("expected false without frontmatter")
	}
}

func TestSkillMarkdownRoundTrip(t *testing.T) {
	text := SkillMarkdown("my skill", "Does things.", "Do it.")
	b, err := ParseSkillMarkdown(text)
	if err != nil {
		t.Fatal(err)
	}
	if b.Name != "my skill" || b.Description != "Does things." || b.Instructions != "Do it." {
		t.Fatalf("round trip = %+v", b)
	}
}

func TestCapabilitiesAndRoutes(t *testing.T) {
	if len(Capabilities()) != 6 {
		t.Fatalf("capabilities = %v", Capabilities())
	}
	if len(Routes()) != 10 {
		t.Fatalf("routes = %v", Routes())
	}
}
