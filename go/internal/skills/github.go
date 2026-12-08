package skills

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// GitHubTimeout bounds one GitHub request (same order as the host-update
// poll in the Rust blueprint).
const gitHubTimeout = 10 * time.Second

const gitHubAPI = "https://api.github.com"

// GitHubSkill is one skill read from a GitHub repo (github-skills-v1.ts).
// The id is the skill's repo-relative directory path: stable and unique
// within a read.
type GitHubSkill struct {
	ID           string   `json:"id"`
	Path         string   `json:"path"`
	Slug         string   `json:"slug"`
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	Instructions string   `json:"instructions"`
	Files        []string `json:"files"`
}

// GitHubResult is the answer of the github read route.
type GitHubResult struct {
	Owner       string        `json:"owner"`
	Repo        string        `json:"repo"`
	Commit      string        `json:"commit"`
	CommittedAt string        `json:"committedAt"`
	Path        string        `json:"path"`
	Skills      []GitHubSkill `json:"skills"`
}

// HTTPClient is the minimal HTTP client the GitHub reader needs. Tests
// substitute a fake; production uses http.DefaultClient.
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// GitHubSource reads skills from a public GitHub repo
// (github-skill-source.ts in the fork). It uses the unauthenticated
// GitHub API: public repos only, no token is stored on the host. A
// malformed link is a 400, a missing repo/path a 404, any other fetch
// failure a 409 (the Bun route converts errors to 409).
type GitHubSource struct {
	Client HTTPClient
}

type gitHubContent struct {
	Type        string `json:"type"` // "file" | "dir"
	Name        string `json:"name"`
	Path        string `json:"path"`
	DownloadURL string `json:"download_url"`
	Content     string `json:"content"`
	Encoding    string `json:"encoding"`
}

type gitHubCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Committer struct {
			Date string `json:"date"`
		} `json:"committer"`
	} `json:"commit"`
}

// Read reads the skills at a GitHub tree or blob link.
func (g *GitHubSource) Read(ctx context.Context, link string) (*GitHubResult, error) {
	owner, repo, ref, path, err := parseGitHubLink(link)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, gitHubTimeout)
	defer cancel()
	client := g.Client
	if client == nil {
		client = http.DefaultClient
	}
	contents, err := g.getContents(ctx, client, owner, repo, ref, path)
	if err != nil {
		return nil, err
	}
	result := &GitHubResult{Owner: owner, Repo: repo, Path: path, Skills: []GitHubSkill{}}
	if sha, date := g.latestCommit(ctx, client, owner, repo, path); sha != "" {
		result.Commit = sha
		result.CommittedAt = date
	}
	if len(contents) == 1 && contents[0].Type == "file" {
		if contents[0].Name != "SKILL.md" {
			return nil, errInvalid("github link must point at a skill directory or a SKILL.md file")
		}
		text, err := g.fileText(ctx, client, contents[0])
		if err != nil {
			return nil, err
		}
		dirPath := path
		if i := strings.LastIndex(path, "/"); i >= 0 {
			dirPath = path[:i]
		}
		skill, err := g.parseGitHubSkill(dirPath, text, []string{"SKILL.md"})
		if err != nil {
			return nil, err
		}
		result.Skills = append(result.Skills, *skill)
		return result, nil
	}
	for _, entry := range contents {
		if entry.Type != "dir" {
			continue
		}
		if len(result.Skills) >= MaxGitHubSkills {
			break
		}
		skill, err := g.readGitHubSkillDir(ctx, client, owner, repo, ref, entry)
		if err != nil {
			continue
		}
		result.Skills = append(result.Skills, *skill)
	}
	return result, nil
}

func parseGitHubLink(link string) (owner, repo, ref, path string, err error) {
	if link == "" || !utf16LenOK(link, MaxGitHubLinkLen) {
		return "", "", "", "", errInvalid("github link is invalid")
	}
	u, err := url.Parse(link)
	if err != nil || u.Host != "github.com" {
		return "", "", "", "", errInvalid("github link must be a github.com URL")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 4 || (parts[2] != "tree" && parts[2] != "blob") {
		return "", "", "", "", errInvalid("github link must point at a repo tree or blob")
	}
	owner, repo, ref = parts[0], parts[1], parts[3]
	if owner == "" || repo == "" || ref == "" {
		return "", "", "", "", errInvalid("github link is invalid")
	}
	repo = strings.TrimSuffix(repo, ".git")
	path = strings.Join(parts[4:], "/")
	return owner, repo, ref, path, nil
}

func escapePath(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func (g *GitHubSource) getContents(ctx context.Context, client HTTPClient, owner, repo, ref, path string) ([]gitHubContent, error) {
	u := gitHubAPI + "/repos/" + owner + "/" + repo + "/contents"
	if path != "" {
		u += "/" + escapePath(path)
	}
	u += "?ref=" + url.QueryEscape(ref)
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, errIO(err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, errConflict("github request failed: " + err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errNotFound("github repo or path not found")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errConflict(fmt.Sprintf("github request failed with status %d", resp.StatusCode))
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errIO(err)
	}
	var list []gitHubContent
	if err := json.Unmarshal(data, &list); err == nil {
		return list, nil
	}
	var single gitHubContent
	if err := json.Unmarshal(data, &single); err != nil {
		return nil, errConflict("github response is not valid")
	}
	return []gitHubContent{single}, nil
}

func (g *GitHubSource) fileText(ctx context.Context, client HTTPClient, entry gitHubContent) (string, error) {
	if entry.Encoding == "base64" && entry.Content != "" {
		cleaned := strings.ReplaceAll(strings.ReplaceAll(entry.Content, "\n", ""), "\r", "")
		data, err := base64.StdEncoding.DecodeString(cleaned)
		if err != nil {
			return "", errConflict("github file is not valid base64")
		}
		return string(data), nil
	}
	if entry.DownloadURL == "" {
		return "", errConflict("github file has no content")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", entry.DownloadURL, nil)
	if err != nil {
		return "", errIO(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", errConflict("github download failed: " + err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", errConflict(fmt.Sprintf("github download failed with status %d", resp.StatusCode))
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", errIO(err)
	}
	return string(data), nil
}

func (g *GitHubSource) readGitHubSkillDir(ctx context.Context, client HTTPClient, owner, repo, ref string, dir gitHubContent) (*GitHubSkill, error) {
	entries, err := g.getContents(ctx, client, owner, repo, ref, dir.Path)
	if err != nil {
		return nil, err
	}
	var skillFile *gitHubContent
	var files []string
	for i := range entries {
		e := &entries[i]
		if e.Type != "file" {
			continue
		}
		files = append(files, e.Name)
		if e.Name == "SKILL.md" {
			skillFile = e
		}
		if len(files) > MaxGitHubFiles {
			break
		}
	}
	if skillFile == nil {
		return nil, errNotFound("skill has no SKILL.md")
	}
	text, err := g.fileText(ctx, client, *skillFile)
	if err != nil {
		return nil, err
	}
	return g.parseGitHubSkill(dir.Path, text, files)
}

func (g *GitHubSource) parseGitHubSkill(path, text string, files []string) (*GitHubSkill, error) {
	b, err := ParseSkillMarkdown(text)
	if err != nil {
		return nil, err
	}
	if utf16Len(b.Instructions) > MaxGitHubInstructions {
		return nil, errInvalid("skill instructions are too long")
	}
	if len(files) > MaxGitHubFiles {
		files = files[:MaxGitHubFiles]
	}
	return &GitHubSkill{
		ID:           path,
		Path:         path,
		Slug:         b.Slug,
		Name:         b.Name,
		Description:  b.Description,
		Instructions: b.Instructions,
		Files:        files,
	}, nil
}

// latestCommit returns the latest commit touching path, best effort:
// an empty sha means the commit is unknown (the codec allows it).
func (g *GitHubSource) latestCommit(ctx context.Context, client HTTPClient, owner, repo, path string) (sha, date string) {
	u := fmt.Sprintf("%s/repos/%s/%s/commits?path=%s&per_page=1", gitHubAPI, owner, repo, url.QueryEscape(path))
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return "", ""
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return "", ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", ""
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", ""
	}
	var commits []gitHubCommit
	if err := json.Unmarshal(data, &commits); err != nil || len(commits) == 0 {
		return "", ""
	}
	return commits[0].SHA, commits[0].Commit.Committer.Date
}
