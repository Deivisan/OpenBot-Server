package skills

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type fakeHTTPClient struct {
	handler func(req *http.Request) (*http.Response, error)
}

func (f *fakeHTTPClient) Do(req *http.Request) (*http.Response, error) {
	return f.handler(req)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}
}

func TestParseGitHubLink(t *testing.T) {
	owner, repo, ref, path, err := parseGitHubLink("https://github.com/acme/skills/tree/main/my-skill")
	if err != nil || owner != "acme" || repo != "skills" || ref != "main" || path != "my-skill" {
		t.Fatalf("parse = %q %q %q %q, err = %v", owner, repo, ref, path, err)
	}
	owner, repo, ref, path, err = parseGitHubLink("https://github.com/acme/skills/blob/main/skills/demo/SKILL.md")
	if err != nil || owner != "acme" || repo != "skills" || ref != "main" || path != "skills/demo/SKILL.md" {
		t.Fatalf("parse = %q %q %q %q, err = %v", owner, repo, ref, path, err)
	}
	if _, _, _, _, err := parseGitHubLink("https://gitlab.com/a/b/tree/main/c"); err == nil {
		t.Fatal("expected error for a non-github host")
	}
	if _, _, _, _, err := parseGitHubLink("https://github.com/a/b"); err == nil {
		t.Fatal("expected error for a short link")
	}
	if _, _, _, _, err := parseGitHubLink(""); err == nil {
		t.Fatal("expected error for an empty link")
	}
}

const demoSkillMD = "---\nname: demo\ndescription: Demo skill.\n---\n\nDo demo.\n"

func demoClient() *fakeHTTPClient {
	encoded := base64.StdEncoding.EncodeToString([]byte(demoSkillMD))
	return &fakeHTTPClient{handler: func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(req.URL.Path, "/contents/skills/demo"):
			return jsonResponse(200, `[{"type":"file","name":"SKILL.md","path":"skills/demo/SKILL.md","encoding":"base64","content":"`+encoded+`"}]`), nil
		case strings.Contains(req.URL.Path, "/contents/skills"):
			return jsonResponse(200, `[{"type":"dir","name":"demo","path":"skills/demo"}]`), nil
		case strings.Contains(req.URL.Path, "/commits"):
			return jsonResponse(200, `[{"sha":"abc123","commit":{"committer":{"date":"2026-01-02T03:04:05Z"}}}]`), nil
		default:
			return jsonResponse(404, `{"message":"Not Found"}`), nil
		}
	}}
}

func TestGitHubSourceReadDir(t *testing.T) {
	src := &GitHubSource{Client: demoClient()}
	res, err := src.Read(context.Background(), "https://github.com/acme/skills/tree/main/skills")
	if err != nil {
		t.Fatal(err)
	}
	if res.Owner != "acme" || res.Repo != "skills" || res.Commit != "abc123" || res.CommittedAt != "2026-01-02T03:04:05Z" {
		t.Fatalf("result = %+v", res)
	}
	if len(res.Skills) != 1 {
		t.Fatalf("skills = %v", res.Skills)
	}
	s := res.Skills[0]
	if s.Slug != "demo" || s.Name != "demo" || s.Description != "Demo skill." || s.Instructions != "Do demo." {
		t.Fatalf("skill = %+v", s)
	}
	if s.Path != "skills/demo" || s.ID != "skills/demo" || len(s.Files) != 1 || s.Files[0] != "SKILL.md" {
		t.Fatalf("skill = %+v", s)
	}
}

func TestGitHubSourceReadFile(t *testing.T) {
	client := &fakeHTTPClient{handler: func(req *http.Request) (*http.Response, error) {
		encoded := base64.StdEncoding.EncodeToString([]byte(demoSkillMD))
		if strings.Contains(req.URL.Path, "/contents/skills/demo/SKILL.md") {
			return jsonResponse(200, `{"type":"file","name":"SKILL.md","path":"skills/demo/SKILL.md","encoding":"base64","content":"`+encoded+`"}`), nil
		}
		if strings.Contains(req.URL.Path, "/commits") {
			return jsonResponse(200, `[]`), nil
		}
		return jsonResponse(404, `{"message":"Not Found"}`), nil
	}}
	src := &GitHubSource{Client: client}
	res, err := src.Read(context.Background(), "https://github.com/acme/skills/blob/main/skills/demo/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Skills) != 1 || res.Skills[0].Slug != "demo" {
		t.Fatalf("skills = %v", res.Skills)
	}
	if res.Commit != "" {
		t.Fatalf("commit = %q, want empty (no commits returned)", res.Commit)
	}
}

func TestGitHubSourceNotFound(t *testing.T) {
	client := &fakeHTTPClient{handler: func(req *http.Request) (*http.Response, error) {
		return jsonResponse(404, `{"message":"Not Found"}`), nil
	}}
	src := &GitHubSource{Client: client}
	_, err := src.Read(context.Background(), "https://github.com/acme/skills/tree/main/nope")
	var se *Error
	if !errors.As(err, &se) || se.Status != 404 {
		t.Fatalf("err = %v", err)
	}
	if _, err := src.Read(context.Background(), "not a link"); err == nil {
		t.Fatal("expected error for a malformed link")
	}
}
