package skillscheck

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
)

// fakeGitHubClient answers GitHub API requests from a canned map, so
// the reader never touches the network. Unmapped URLs answer 404.
type fakeGitHubClient struct {
	t        *testing.T
	bodies   map[string]string
	statuses map[string]int
	err      error
}

func (f *fakeGitHubClient) Do(req *http.Request) (*http.Response, error) {
	if f.err != nil {
		return nil, f.err
	}
	u := req.URL.String()
	if st, ok := f.statuses[u]; ok && st != 200 {
		return &http.Response{
			StatusCode: st,
			Body:       io.NopCloser(strings.NewReader(`{"message":"not found"}`)),
			Header:     make(http.Header),
		}, nil
	}
	body, ok := f.bodies[u]
	if !ok {
		return &http.Response{
			StatusCode: 404,
			Body:       io.NopCloser(strings.NewReader(`{"message":"not found"}`)),
			Header:     make(http.Header),
		}, nil
	}
	return &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}, nil
}

func b64(t *testing.T, s string) string {
	t.Helper()
	return base64.StdEncoding.EncodeToString([]byte(s))
}

func skillMD(name, description string) string {
	return skills.SkillMarkdown(name, description, "Do the thing.")
}

// treeClient returns a fake client serving a repo tree with two skill
// dirs (alpha with an extra file, beta) plus a dir without SKILL.md
// (gamma, skipped) and the latest-commit endpoint.
func treeClient(t *testing.T) *fakeGitHubClient {
	t.Helper()
	alpha := skillMD("alpha", "Alpha skill.")
	beta := skillMD("beta", "Beta skill.")
	return &fakeGitHubClient{
		t: t,
		bodies: map[string]string{
			"https://api.github.com/repos/octo/skills/contents/my-skills?ref=main": `[
				{"type":"dir","name":"alpha","path":"my-skills/alpha"},
				{"type":"dir","name":"beta","path":"my-skills/beta"},
				{"type":"dir","name":"gamma","path":"my-skills/gamma"},
				{"type":"file","name":"README.md","path":"my-skills/README.md"}]`,
			"https://api.github.com/repos/octo/skills/contents/my-skills/alpha?ref=main": `[
				{"type":"file","name":"SKILL.md","path":"my-skills/alpha/SKILL.md","encoding":"base64","content":"` + b64(t, alpha) + `"},
				{"type":"file","name":"extra.txt","path":"my-skills/alpha/extra.txt","encoding":"base64","content":"` + b64(t, "extra") + `"}]`,
			"https://api.github.com/repos/octo/skills/contents/my-skills/beta?ref=main": `[
				{"type":"file","name":"SKILL.md","path":"my-skills/beta/SKILL.md","encoding":"base64","content":"` + b64(t, beta) + `"}]`,
			"https://api.github.com/repos/octo/skills/contents/my-skills/gamma?ref=main": `[
				{"type":"file","name":"README.md","path":"my-skills/gamma/README.md","encoding":"base64","content":"` + b64(t, "readme") + `"}]`,
			"https://api.github.com/repos/octo/skills/commits?path=my-skills&per_page=1": `[
				{"sha":"abc1234567890","commit":{"committer":{"date":"2026-01-02T03:04:05Z"}}}]`,
		},
	}
}

func TestCheckGitHubTreeRead(t *testing.T) {
	src := &skills.GitHubSource{Client: treeClient(t)}
	result, err := src.Read(context.Background(), "https://github.com/octo/skills/tree/main/my-skills")
	if err != nil {
		t.Fatalf("Read tree: %v", err)
	}
	if result.Owner != "octo" || result.Repo != "skills" || result.Path != "my-skills" {
		t.Fatalf("Read tree result = %+v", result)
	}
	if result.Commit != "abc1234567890" || result.CommittedAt != "2026-01-02T03:04:05Z" {
		t.Fatalf("Read tree commit = %q @ %q", result.Commit, result.CommittedAt)
	}
	// Two skills: gamma (no SKILL.md) is skipped, the README is ignored.
	if len(result.Skills) != 2 {
		t.Fatalf("Read tree skills = %d, want 2: %+v", len(result.Skills), result.Skills)
	}
	alpha := result.Skills[0]
	if alpha.ID != "my-skills/alpha" || alpha.Path != "my-skills/alpha" || alpha.Slug != "alpha" ||
		alpha.Name != "alpha" || alpha.Description != "Alpha skill." || alpha.Instructions != "Do the thing." {
		t.Fatalf("alpha skill = %+v", alpha)
	}
	if len(alpha.Files) != 2 || alpha.Files[0] != "SKILL.md" || alpha.Files[1] != "extra.txt" {
		t.Fatalf("alpha files = %v, want [SKILL.md extra.txt]", alpha.Files)
	}
	if result.Skills[1].Slug != "beta" {
		t.Fatalf("second skill = %+v, want beta", result.Skills[1])
	}
}

func TestCheckGitHubBlobRead(t *testing.T) {
	solo := skillMD("solo", "Solo skill.")
	client := &fakeGitHubClient{
		t: t,
		bodies: map[string]string{
			"https://api.github.com/repos/octo/skills/contents/solo/SKILL.md?ref=main":         `{"type":"file","name":"SKILL.md","path":"solo/SKILL.md","encoding":"base64","content":"` + b64(t, solo) + `"}`,
			"https://api.github.com/repos/octo/skills/commits?path=solo%2FSKILL.md&per_page=1": `[]`,
		},
	}
	src := &skills.GitHubSource{Client: client}
	result, err := src.Read(context.Background(), "https://github.com/octo/skills/blob/main/solo/SKILL.md")
	if err != nil {
		t.Fatalf("Read blob: %v", err)
	}
	if len(result.Skills) != 1 {
		t.Fatalf("Read blob skills = %d, want 1", len(result.Skills))
	}
	if result.Skills[0].ID != "solo" || result.Skills[0].Slug != "solo" {
		t.Fatalf("blob skill = %+v", result.Skills[0])
	}
	// No commits for the path: the commit is best-effort empty, not an
	// error.
	if result.Commit != "" || result.CommittedAt != "" {
		t.Fatalf("blob commit = %q @ %q, want empty", result.Commit, result.CommittedAt)
	}
}

func TestCheckGitHubReadErrors(t *testing.T) {
	// Missing repo/path is 404.
	src := &skills.GitHubSource{Client: treeClient(t)}
	if _, err := src.Read(context.Background(), "https://github.com/octo/skills/tree/main/nope"); err == nil {
		t.Fatalf("Read missing path: no error")
	} else {
		checkSkillsError(t, err, "not_found", 404)
	}

	// Malformed links are 400.
	for _, link := range []string{
		"",
		"not a url",
		"https://example.com/octo/skills/tree/main/x",
		"https://github.com/octo/skills",
		"https://github.com/octo/skills/issues/1",
	} {
		if _, err := src.Read(context.Background(), link); err == nil {
			t.Fatalf("Read %q: no error", link)
		} else {
			checkSkillsError(t, err, "invalid_request", 400)
		}
	}

	// A transport failure is a 409 (the Bun route converts fetch
	// failures to 409).
	broken := &skills.GitHubSource{Client: &fakeGitHubClient{t: t, err: errors.New("dial: connection refused")}}
	if _, err := broken.Read(context.Background(), "https://github.com/octo/skills/tree/main/my-skills"); err == nil {
		t.Fatalf("Read transport failure: no error")
	} else {
		checkSkillsError(t, err, "conflict", 409)
	}

	// A blob link that does not point at SKILL.md refuses.
	client := &fakeGitHubClient{
		t: t,
		bodies: map[string]string{
			"https://api.github.com/repos/octo/skills/contents/notes.txt?ref=main":       `{"type":"file","name":"notes.txt","path":"notes.txt","encoding":"base64","content":"` + b64(t, "notes") + `"}`,
			"https://api.github.com/repos/octo/skills/commits?path=notes.txt&per_page=1": `[]`,
		},
	}
	src = &skills.GitHubSource{Client: client}
	if _, err := src.Read(context.Background(), "https://github.com/octo/skills/blob/main/notes.txt"); err == nil {
		t.Fatalf("Read non-skill blob: no error")
	} else {
		checkSkillsError(t, err, "invalid_request", 400)
	}
}
