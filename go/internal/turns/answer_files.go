package turns

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Answer files (Bun AttachmentGateway.attachAnswerFiles,
// agent/answer-file-paths.ts and agent/turn-lifecycle.ts, fork pin
// e65d5921e7): after a completed, non-quiet turn, the file paths
// the agent's answer text mentions are attached to the assistant
// message, so the messaging transports can send them after the
// reply text (Bun #finished reads the turn's messages and resolves
// each attachment id through the file store).
//
// The ACP client returns text only — there is no file output on the
// prompt response — so, exactly like Bun, the paths in the answer
// text are the only producer signal. The agent writes files with
// its own tools into its workspace and mentions their paths; the
// host copies them into the attachment store (the workspace file
// survives) and persists the summaries on the assistant message.
//
// Scope mirrors Bun's WORKSPACE_OR_SHARED: a resolved path must sit
// inside the agent workspace (<workDir>/Agents/<agentID>) or the
// shared work dir, and symlinks are refused. Generated-media tools
// (image/video generation via storeGeneratedAttachment) have no Go
// equivalent in this host — the ACP agent has no media tool — so
// there is no second producer to port.

const (
	// maxAnswerFiles is the most files one answer may attach
	// (Bun INPUT_LIMITS.attachments).
	maxAnswerFiles = 10
	// maxAnswerFileBytes is the largest single answer file
	// (Bun ANSWER_FILE_BYTES, 25 MiB).
	maxAnswerFileBytes = 25 * 1024 * 1024
)

// answerFileExtensions is the Bun ANSWER_FILE_EXTENSIONS set
// (contracts attachment-files.ts image/media/mp4/archive sets plus
// the document list in answer-file-paths.ts).
var answerFileExtensions = map[string]bool{
	"png": true, "jpg": true, "jpeg": true, "gif": true, "webp": true, "avif": true,
	"mp3": true, "mov": true, "mp4": true, "zip": true,
	"pdf": true, "doc": true, "docx": true, "odt": true, "rtf": true,
	"xls": true, "xlsx": true, "ods": true, "ppt": true, "pptx": true, "odp": true,
	"csv": true, "txt": true, "md": true,
}

// The three extractors of answer-file-paths.ts, in the Bun order:
// file:// URLs first, then code-span paths, then bare absolute
// paths. RE2 has no lookbehind, so the absolute-path pattern takes
// the boundary (start or separator) as a group instead of a
// lookbehind, and the scan resumes right after each matched path so
// a shared separator can still bound the next path.
var (
	answerFileURLRe       = regexp.MustCompile(`file://(/[^\s"'` + "`" + `<> ()\[\]]+)`)
	answerCodeSpanRe      = regexp.MustCompile("`((?:~/|/|[A-Za-z]:[\\\\/])[^`\\n]+)`")
	answerAbsPathRe       = regexp.MustCompile("(?:^|[\\s\"'`(<[*])((?:~/|/|[A-Za-z]:[\\\\/])[^\\s\"'`<> ()\\[\\]]+)")
	answerTrailingPunctRe = regexp.MustCompile(`[.,;:!?*]+$`)
)

// answerFileExtension is the Bun attachmentFileExtension: the
// lowercased extension after the last dot of the basename, or ""
// when there is none (a trailing dot does not count).
func answerFileExtension(path string) string {
	base := path
	if i := strings.LastIndexAny(base, "/\\"); i >= 0 {
		base = base[i+1:]
	}
	base = strings.ToLower(strings.TrimSpace(base))
	dot := strings.LastIndex(base, ".")
	if dot < 0 || dot >= len(base)-1 {
		return ""
	}
	return base[dot+1:]
}

// answerFilePaths extracts the file paths an answer text mentions
// (Bun answerFilePaths): file:// URLs (percent-decoded), backtick
// code-span paths, and bare absolute paths, keeping only the
// answer-file extensions, in first-seen order, deduplicated.
func answerFilePaths(text string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(value string) {
		path := strings.TrimSpace(value)
		path = answerTrailingPunctRe.ReplaceAllString(path, "")
		if path == "" || seen[path] {
			return
		}
		if !answerFileExtensions[answerFileExtension(path)] {
			return
		}
		seen[path] = true
		out = append(out, path)
	}
	for _, match := range answerFileURLRe.FindAllStringSubmatch(text, -1) {
		path := match[1]
		if decoded, err := url.PathUnescape(path); err == nil {
			path = decoded
		}
		add(path)
	}
	for _, match := range answerCodeSpanRe.FindAllStringSubmatch(text, -1) {
		add(match[1])
	}
	rest := text
	for len(rest) > 0 {
		loc := answerAbsPathRe.FindStringSubmatchIndex(rest)
		if loc == nil {
			break
		}
		add(rest[loc[2]:loc[3]])
		if loc[3] == 0 {
			break
		}
		rest = rest[loc[3]:]
	}
	return out
}

// attachAnswerFiles attaches the files the reply text mentions to
// the turn's assistant message (Bun attachAnswerFiles) and returns
// the AttachmentSummary objects to persist on it, or nil when there
// is nothing to attach. Best effort: every skipped file is logged
// and the turn never fails for it. Quiet turns attach nothing (Bun
// only attaches on completed, non-quiet turns), and without a file
// store there is nothing to stage into.
func (d *Driver) attachAnswerFiles(ctx context.Context, rec *turnRecord, reply string) []map[string]any {
	if d.files == nil || rec.quiet {
		return nil
	}
	paths := answerFilePaths(reply)
	if len(paths) == 0 {
		return nil
	}
	// Basenames already attached in this turn (the inbound drafts)
	// never ride twice, and a file whose content the turn already
	// attached under another name is dropped by digest (Bun
	// #withoutTurnCopies).
	attachedNames := map[string]bool{}
	seenDigests := map[string]bool{}
	for _, a := range rec.attachments {
		attachedNames[filepath.Base(a.Name)] = true
		if sha, ok := d.files.AttachmentSHA256(a.ID); ok && sha != "" {
			seenDigests[sha] = true
		}
	}
	var summaries []map[string]any
	seenPaths := map[string]bool{}
	for _, path := range paths {
		if len(summaries) >= maxAnswerFiles {
			break
		}
		if seenPaths[path] {
			continue
		}
		seenPaths[path] = true
		if attachedNames[filepath.Base(path)] {
			continue
		}
		summary, sha, fault := d.saveAnswerFile(rec.agentID, path)
		if fault != nil {
			d.log("turns: answer file %s skipped: %v", path, fault)
			continue
		}
		id, _ := summary["id"].(string)
		if sha != "" && seenDigests[sha] {
			// Same content the turn already attached under another
			// name: drop the staged copy, like Bun discards the
			// staged duplicate.
			if id != "" {
				d.files.DeleteAttachment(id)
			}
			continue
		}
		if sha != "" {
			seenDigests[sha] = true
		}
		attachedNames[filepath.Base(path)] = true
		summaries = append(summaries, summary)
	}
	return summaries
}

// saveAnswerFile resolves one mentioned path inside the workspace
// scope, checks it is a regular file within the 25 MiB cap, and
// copies it into the attachment store (Bun #openSourceEffect +
// stageGenerated). It returns the summary and the stored sha256.
func (d *Driver) saveAnswerFile(agentID, input string) (map[string]any, string, error) {
	resolved, err := d.resolveAnswerPath(agentID, input)
	if err != nil {
		return nil, "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, "", err
	}
	if !info.Mode().IsRegular() {
		return nil, "", errors.New("turns: answer file is not a regular file")
	}
	if info.Size() > maxAnswerFileBytes {
		return nil, "", errors.New("turns: answer file exceeds the 25 MiB limit")
	}
	summary, sha, fault := d.files.SaveGenerated(resolved)
	if fault != nil {
		return nil, "", fault
	}
	return summary, sha, nil
}

// resolveAnswerPath resolves a mentioned path the way Bun's
// workspacePathFromInput + #openSourceEffect do: ~/OpenBot/Agents/<id>
// into the agent workspace, shared references into the work dir,
// ~/ into the home dir, absolute paths as-is, relative paths into
// the workspace first and the work dir second. The returned path is
// the real path (symlinks resolved) and must sit inside the agent
// workspace or the work dir; a direct symlink is refused outright.
func (d *Driver) resolveAnswerPath(agentID, input string) (string, error) {
	value := strings.TrimSpace(input)
	if decoded, err := url.PathUnescape(value); err == nil {
		value = decoded
	}
	workspace := filepath.Join(d.workDir, "Agents", agentID)
	shared := d.workDir
	var candidates []string
	switch {
	case strings.HasPrefix(value, "~/OpenBot/Agents/"+agentID+"/"):
		candidates = []string{filepath.Join(workspace, strings.TrimPrefix(value, "~/OpenBot/Agents/"+agentID+"/"))}
	case isSharedReference(value):
		candidates = []string{filepath.Join(shared, "Shared", sharedRelative(value))}
	case filepath.IsAbs(value):
		candidates = []string{value}
	case strings.HasPrefix(value, "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		candidates = []string{filepath.Join(home, value[2:])}
	default:
		candidates = []string{filepath.Join(workspace, value), filepath.Join(shared, value)}
	}
	workspaceRoot, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		workspaceRoot = workspace
	}
	sharedRoot, err := filepath.EvalSymlinks(shared)
	if err != nil {
		sharedRoot = shared
	}
	for _, candidate := range candidates {
		// A direct symlink is refused even when it points inside
		// (Bun lstat check); symlinks in parent components resolve
		// through EvalSymlinks and then face the scope check.
		if info, err := os.Lstat(candidate); err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			continue
		}
		if !withinRoot(workspaceRoot, resolved) && !withinRoot(sharedRoot, resolved) {
			continue
		}
		return resolved, nil
	}
	return "", errors.New("turns: answer file outside the workspace or not a regular file")
}

// isSharedReference reports whether a path references the shared
// folder (Bun sharedPathFromInput prefixes).
func isSharedReference(value string) bool {
	for _, prefix := range []string{"~/OpenBot/Shared/", "OpenBot/Shared/", "Shared/"} {
		if strings.HasPrefix(value, prefix) {
			return true
		}
	}
	return false
}

// sharedRelative strips a shared-folder prefix, so the remainder
// joins the work dir's Shared folder.
func sharedRelative(value string) string {
	for _, prefix := range []string{"~/OpenBot/Shared/", "OpenBot/Shared/", "Shared/"} {
		if rest, ok := strings.CutPrefix(value, prefix); ok {
			return rest
		}
	}
	return value
}

// withinRoot is the Bun isWithin: the candidate must be strictly
// inside the root (the root itself does not count, and ".." escapes
// do not).
func withinRoot(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
