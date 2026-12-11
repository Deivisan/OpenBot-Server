package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Workspace/shared file resolution for the REF file routes
// (GET /v1/workspace-files, GET /v1/shared-files — Bun
// route-files.ts over workspace-paths.ts resolvers, fork pin
// 5221b9a222 + v0.88). The Android app opens message file chips
// through these routes (chat-file-actions downloadMessageFile);
// without them the tap answers host/404/not_found "route not
// found" (device bug E5, 2026-12-11).
//
// Refusal messages carry the exact EN texts the Bun sourceText
// resolutions produce (en/error/backend.ts): the app matches EN
// TEMPLATE TEXTS via matchingSourceKeys (anchored regexes built
// from those templates), so literal "error.backend.*" keys never
// match — the Go errors must embed the resolved English texts
// (the app's fallback/warning predicates in chat-file-actions.tsx
// FOLDER_REFUSALS / MISSING_FILE_REFUSALS key on them). Statuses
// mirror Bun REFUSED_STATUS: missing/outside 404, not-file 400.

// WorkspaceFileMaxBytes is ATTACHMENT_LIMITS.fileBytes (100 MiB).
const WorkspaceFileMaxBytes = 100 * 1024 * 1024

var workspaceLocationSuffix = regexp.MustCompile(`(?::\d+(?::\d+)?|#L\d+(?:-L?\d+(?:C\d+)?)?)$`)

// decodeWorkspacePath mirrors Bun decodePath: percent-decode when
// valid, keep the raw value otherwise.
func decodeWorkspacePath(value string) string {
	if decoded, err := url.PathUnescape(value); err == nil {
		return decoded
	}
	return value
}

// workspacePathFromInput maps a written path to a candidate under
// the agent workspace (Bun workspacePathFromInput): the
// ~/OpenBot/Agents/<id>/ + OpenBot/Agents/<id>/ prefixes (and the
// legacy Bots/<legacyId> spellings) rebase into the workspace,
// ~/ goes to the home dir, absolute paths pass through, relative
// paths join the workspace.
func workspacePathFromInput(workspaceRoot, agentID, inputPath string) string {
	decoded := decodeWorkspacePath(strings.TrimSpace(inputPath))
	normalized := strings.ReplaceAll(decoded, "\\", "/")
	legacyID := legacyAgentId(agentID)
	for _, prefix := range []string{
		"~/OpenBot/Agents/" + agentID + "/",
		"OpenBot/Agents/" + agentID + "/",
		"~/OpenBot/Bots/" + legacyID + "/",
		"OpenBot/Bots/" + legacyID + "/",
	} {
		if strings.HasSuffix(prefix, "/") && strings.HasPrefix(normalized, prefix) {
			return filepath.Join(workspaceRoot, filepath.FromSlash(strings.TrimPrefix(normalized, prefix)))
		}
	}
	if strings.HasPrefix(normalized, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, filepath.FromSlash(normalized[2:]))
		}
	}
	if filepath.IsAbs(decoded) {
		return decoded
	}
	return filepath.Join(workspaceRoot, filepath.FromSlash(normalized))
}

// legacyAgentId mirrors Bun: generated agent-<uuidv4> ids have a
// bot-<uuid> legacy spelling; everything else is identity.
func legacyAgentId(agentID string) string {
	if !strings.HasPrefix(agentID, "agent-") {
		return agentID
	}
	return "bot-" + strings.TrimPrefix(agentID, "agent-")
}

// sharedPathFromInput maps a written path into the shared root
// (Bun sharedPathFromInput).
func sharedPathFromInput(sharedRoot, inputPath string) string {
	normalized := strings.ReplaceAll(inputPath, "\\", "/")
	for _, prefix := range []string{"~/OpenBot/Shared/", "OpenBot/Shared/", "Shared/"} {
		if strings.HasPrefix(normalized, prefix) {
			return filepath.Join(sharedRoot, filepath.FromSlash(strings.TrimPrefix(normalized, prefix)))
		}
	}
	if filepath.IsAbs(inputPath) {
		return inputPath
	}
	return filepath.Join(sharedRoot, filepath.FromSlash(normalized))
}

// withinRoot reports whether candidate sits strictly inside root
// (Bun isWithin: relative path non-empty, not "..", no ".." prefix).
func withinRoot(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel != "" && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// realpathWithLocationRetry resolves candidate, retrying once
// with a trailing :line/#L<n> location suffix stripped when the
// first resolve reports missing (Bun LOCATION_SUFFIX handling).
func realpathWithLocationRetry(candidate string) (string, error) {
	resolved, err := filepath.EvalSymlinks(candidate)
	if err == nil {
		return resolved, nil
	}
	without := workspaceLocationSuffix.ReplaceAllString(candidate, "")
	if without == candidate {
		return "", err
	}
	return filepath.EvalSymlinks(without)
}

// workspaceMissingError is the EN resolution of
// error.backend.workspacePathMissingForMember ("Nothing exists at
// {path} in the agent workspace.") with the caller's inputPath
// substituted. The member message is what Bun's rethrow puts on
// the wire for every missing/outside refusal; the app fallback
// keys on this text. Shared-file misses deliberately reuse it
// (documented deviation from Bun's shared resolver): the member
// text is what enables the app's attachment fallback.
func workspaceMissingError(inputPath string) *Error {
	return &Error{Code: "not_found", Message: fmt.Sprintf("Nothing exists at %s in the agent workspace.", inputPath), Status: http.StatusNotFound}
}

func workspaceNotFileError() *Error {
	return &Error{Code: "invalid_request", Message: "Workspace path is not a file.", Status: http.StatusBadRequest}
}

// workspaceFolderError is the EN resolution of
// error.backend.pathIsFolder. Bun parity: the shared resolver
// refuses folders with this same text (not sharedPathIsFolder),
// so workspace and shared share one folder refusal.
func workspaceFolderError() *Error {
	return &Error{Code: "invalid_request", Message: "This link points to a folder, not a file. Ask the agent for a link to a file in the folder.", Status: http.StatusBadRequest}
}

// ResolveSharedFile resolves inputPath inside sharedRoot (Bun
// resolveSharedFile): realpath + inside check + regular-file check.
func ResolveSharedFile(sharedRoot, inputPath string) (path, name string, size int64, err error) {
	root, rerr := filepath.EvalSymlinks(sharedRoot)
	if rerr != nil {
		root = filepath.Clean(sharedRoot)
	}
	candidate := sharedPathFromInput(sharedRoot, inputPath)
	resolved, rerr := realpathWithLocationRetry(candidate)
	if rerr != nil {
		if os.IsNotExist(rerr) {
			return "", "", 0, workspaceMissingError(inputPath)
		}
		return "", "", 0, &Error{Code: "internal", Message: rerr.Error(), Status: http.StatusInternalServerError}
	}
	if !withinRoot(root, resolved) {
		return "", "", 0, &Error{Code: "not_found", Message: "Shared file must be inside the shared directory.", Status: http.StatusNotFound}
	}
	info, serr := os.Stat(resolved)
	if serr != nil {
		return "", "", 0, &Error{Code: "internal", Message: serr.Error(), Status: http.StatusInternalServerError}
	}
	if info.IsDir() {
		return "", "", 0, workspaceFolderError()
	}
	if !info.Mode().IsRegular() {
		return "", "", 0, &Error{Code: "invalid_request", Message: "Shared path is not a file.", Status: http.StatusBadRequest}
	}
	return resolved, filepath.Base(resolved), info.Size(), nil
}

// ResolveWorkspaceFile resolves inputPath for an agent workspace
// (Bun resolveWorkspaceFile): candidate mapping, realpath, scope
// check (inside the workspace, or anywhere when allowOutside —
// the admin/local view), regular-file check. exactPath currently
// only disables the outside-workspace search fallback, which this
// host does not implement (no file-history/work-folder producer
// is wired into the route), so it is accepted and ignored beyond
// documentation. fallbackRoots are retried for RELATIVE inputs
// that miss inside the workspace (the ACP agent's cwd is the host
// workDir root, and answer files land there — same two-candidate
// scoping as turns.resolveAnswerPath); a fallback hit must sit
// inside the fallback root itself.
func ResolveWorkspaceFile(workspaceRoot, agentID, inputPath string, exactPath, allowOutside bool, fallbackRoots ...string) (path, name string, size int64, err error) {
	root, rerr := filepath.EvalSymlinks(workspaceRoot)
	if rerr != nil {
		root = filepath.Clean(workspaceRoot)
	}
	candidate := workspacePathFromInput(workspaceRoot, agentID, inputPath)
	resolved, rerr := realpathWithLocationRetry(candidate)
	fromFallback := false
	if rerr != nil && os.IsNotExist(rerr) && !exactPath && !filepath.IsAbs(inputPath) && !strings.HasPrefix(inputPath, "~/") {
		// Relative miss: retry under each fallback root (Bun's
		// findOutsideWorkspace analog for the workDir cwd).
		rel := filepath.FromSlash(strings.ReplaceAll(decodeWorkspacePath(strings.TrimSpace(inputPath)), "\\", "/"))
		for _, fb := range fallbackRoots {
			if fb == "" {
				continue
			}
			if alt, aerr := realpathWithLocationRetry(filepath.Join(fb, rel)); aerr == nil {
				fbRoot, ferr := filepath.EvalSymlinks(fb)
				if ferr != nil {
					fbRoot = filepath.Clean(fb)
				}
				if withinRoot(fbRoot, alt) || allowOutside {
					resolved, rerr = alt, nil
					fromFallback = true
				}
				break
			}
		}
	}
	if rerr != nil {
		if os.IsNotExist(rerr) {
			return "", "", 0, workspaceMissingError(inputPath)
		}
		return "", "", 0, &Error{Code: "internal", Message: rerr.Error(), Status: http.StatusInternalServerError}
	}
	if !allowOutside && !withinRoot(root, resolved) && !fromFallback {
		return "", "", 0, workspaceMissingError(inputPath)
	}
	info, serr := os.Stat(resolved)
	if serr != nil {
		return "", "", 0, &Error{Code: "internal", Message: serr.Error(), Status: http.StatusInternalServerError}
	}
	if info.IsDir() {
		return "", "", 0, workspaceFolderError()
	}
	if !info.Mode().IsRegular() {
		return "", "", 0, workspaceNotFileError()
	}
	return resolved, filepath.Base(resolved), info.Size(), nil
}

// AgentWorkspacePath reads the agent's workspacePath from its
// stored JSON (Bun agent.workspacePath). found=false when the
// agent is unknown or carries no usable workspace path.
func AgentWorkspacePath(ctx context.Context, store Store, agentID string) (string, bool, error) {
	raw, found, err := store.Agent(ctx, agentID)
	if err != nil || !found {
		return "", found, err
	}
	var bot struct {
		WorkspacePath string `json:"workspacePath"`
	}
	if err := json.Unmarshal(raw, &bot); err != nil || bot.WorkspacePath == "" {
		return "", false, nil
	}
	return bot.WorkspacePath, true, nil
}
