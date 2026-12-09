// Agent instruction files (agent-instructions-v1): the AGENTS.md /
// CLAUDE.md an agent works from, read and saved through
// POST /v1/admin/agents/instructions[/save].
//
// Wire contract (agent-instructions-v1.ts):
//   - read {agentId} -> {fileName, exists, text}: fileName is
//     "AGENTS.md" when it exists in the agent workspace, else an
//     existing "CLAUDE.md", else "AGENTS.md" with exists=false and
//     empty text. Text is at most 256000 UTF-16 units.
//   - save {agentId, text, expected} -> same shape: text at most
//     32000 UTF-16 units, expected at most 256000. When the editor
//     text of the found file (the on-disk content, "" when absent)
//     differs from expected, the save is a 409 `conflict` and the
//     file is untouched. An existing file larger than 256000 BYTES
//     is also a 409, on read and on save (it can never round-trip
//     through the editor codec).
//
// Files are real files in the agent workspace. Writes are atomic:
// a 0600 temp file in the target directory renamed over the target,
// with the original mode restored when it was not 0600. A target
// whose symlink-resolved path escapes the symlink-resolved
// workspace root is a 409 before any read or write. Operations on
// one agent serialize on a per-agent mutex so a read and a save
// cannot interleave.
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Instruction file wire bounds (agent-instructions-v1.ts): reads
// serve at most 256000 UTF-16 units, saves accept at most 32000
// UTF-16 units of new text and a 256000-unit expected copy.
const (
	AgentInstructionReadMaxUTF16 = 256000
	AgentInstructionReadMaxBytes = 256000
	AgentInstructionSaveMaxUTF16 = 32000
)

// Instruction file candidates, in preference order.
const (
	AgentInstructionFileAgents = "AGENTS.md"
	AgentInstructionFileClaude = "CLAUDE.md"
)

var agentInstructionCandidates = []string{AgentInstructionFileAgents, AgentInstructionFileClaude}

// errInstructionConflict is the 409 for a stale expected copy, an
// oversized existing file, and a symlink escape (the contract's
// conflict answer; the file is never touched in any of these).
func errInstructionConflict(message string) *Error {
	return &Error{Code: "conflict", Message: message, Status: 409}
}

// AgentWorkspaceResolver resolves an agent's workspace directory.
// It returns the workspace path, the agent id from the agent ROW
// (never the request input — the fallback path is built from the
// row id so a crafted agentId cannot traverse), and found=false
// when the agent row does not exist.
type AgentWorkspaceResolver func(ctx context.Context, agentID string) (workspace string, rowID string, found bool, err error)

// NewAgentWorkspaceResolver builds the default resolver over the
// agent roster: agent_json.workspacePath when present (non-empty),
// else <workDir>/Agents/<row id>, with workDir defaulting to
// /opt/openbot like AdminDeps.agentWorkspaces.
func NewAgentWorkspaceResolver(store Store, workDir string) AgentWorkspaceResolver {
	return func(ctx context.Context, agentID string) (string, string, bool, error) {
		if store == nil {
			return "", "", false, nil
		}
		raw, found, err := store.Agent(ctx, agentID)
		if err != nil || !found {
			return "", "", found, err
		}
		var parsed struct {
			ID            string `json:"id"`
			WorkspacePath string `json:"workspacePath"`
		}
		_ = json.Unmarshal(raw, &parsed)
		if parsed.WorkspacePath != "" {
			return filepath.Clean(parsed.WorkspacePath), parsed.ID, true, nil
		}
		if parsed.ID == "" {
			// Found, but the row carries neither a workspace nor an
			// id to derive one from; the caller answers a host
			// error instead of guessing from the input id.
			return "", "", true, nil
		}
		if !isSafeWorkspaceSegment(parsed.ID) {
			return "", parsed.ID, true, errInvalid("invalid agentId")
		}
		root := workDir
		if root == "" {
			root = "/opt/openbot"
		}
		return filepath.Join(root, "Agents", parsed.ID), parsed.ID, true, nil
	}
}

// isSafeWorkspaceSegment reports whether id can be one path segment
// under Agents/ without traversing out of it.
func isSafeWorkspaceSegment(id string) bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	if strings.ContainsRune(id, '/') || strings.ContainsRune(id, '\\') {
		return false
	}
	return !filepath.IsAbs(id)
}

// instructionFileState is the inspected state of an agent's
// instruction file (the read answer, or the save pre-state).
type instructionFileState struct {
	fileName     string
	exists       bool
	text         string
	target       string // resolved path to read/write
	originalMode os.FileMode
}

// agentInstructionFileService owns the resolver and the per-agent
// locks. Both operations resolve first (existence is the 404 gate),
// then serialize on the row-id lock while inspecting/writing.
type agentInstructionFileService struct {
	resolver AgentWorkspaceResolver

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func newAgentInstructionFileService(resolver AgentWorkspaceResolver) *agentInstructionFileService {
	return &agentInstructionFileService{resolver: resolver, locks: map[string]*sync.Mutex{}}
}

func (s *agentInstructionFileService) lockFor(key string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock, ok := s.locks[key]
	if !ok {
		lock = &sync.Mutex{}
		s.locks[key] = lock
	}
	return lock
}

// resolve runs the resolver and applies the existence gate shared
// by read and save (unknown or unresolvable agent -> 404).
func (s *agentInstructionFileService) resolve(ctx context.Context, agentID string) (workspace string, lockKey string, err error) {
	workspace, rowID, found, err := s.resolver(ctx, agentID)
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", errAgentNotFound()
	}
	if workspace == "" {
		return "", "", errors.New("teamapi: agent workspace unavailable")
	}
	lockKey = rowID
	if lockKey == "" {
		lockKey = agentID
	}
	return workspace, lockKey, nil
}

// read returns the current instruction file state.
func (s *agentInstructionFileService) read(ctx context.Context, agentID string) (instructionFileState, error) {
	workspace, lockKey, err := s.resolve(ctx, agentID)
	if err != nil {
		return instructionFileState{}, err
	}
	lock := s.lockFor(lockKey)
	lock.Lock()
	defer lock.Unlock()
	return inspectInstructionFile(workspace)
}

// save applies the optimistic-concurrency check and the atomic
// write. The compare is against the editor text of the found file
// (on-disk content, "" when absent); a mismatch is a 409 and the
// file is untouched.
func (s *agentInstructionFileService) save(ctx context.Context, agentID, text, expected string) (instructionFileState, error) {
	workspace, lockKey, err := s.resolve(ctx, agentID)
	if err != nil {
		return instructionFileState{}, err
	}
	lock := s.lockFor(lockKey)
	lock.Lock()
	defer lock.Unlock()

	state, err := inspectInstructionFile(workspace)
	if err != nil {
		return instructionFileState{}, err
	}
	if state.text != expected {
		return instructionFileState{}, errInstructionConflict("the instruction file changed since it was read")
	}

	target := state.target
	if !state.exists {
		if err := os.MkdirAll(workspace, 0o755); err != nil {
			return instructionFileState{}, err
		}
		realRoot, err := filepath.EvalSymlinks(workspace)
		if err != nil {
			return instructionFileState{}, err
		}
		target = filepath.Join(realRoot, state.fileName)
	}

	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, "."+state.fileName+".*.tmp")
	if err != nil {
		return instructionFileState{}, err
	}
	tmpName := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.WriteString(text); err != nil {
		_ = tmp.Close()
		return instructionFileState{}, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return instructionFileState{}, err
	}
	// CreateTemp is 0600; restore the original mode on the temp
	// (before the rename) when the existing file had a different
	// one, so the rename lands with the preserved permissions.
	if state.exists && state.originalMode != 0o600 {
		if err := tmp.Chmod(state.originalMode); err != nil {
			_ = tmp.Close()
			return instructionFileState{}, err
		}
	}
	if err := tmp.Close(); err != nil {
		return instructionFileState{}, err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return instructionFileState{}, err
	}
	renamed = true
	return instructionFileState{
		fileName:     state.fileName,
		exists:       true,
		text:         text,
		target:       target,
		originalMode: state.originalMode,
	}, nil
}

// inspectInstructionFile finds the existing instruction file in
// root (preferring AGENTS.md), resolves it inside the realpath'd
// root, and reads it. A missing root or no candidate reads as
// {AGENTS.md, false, ""}. Errors: symlink escape and oversize are
// 409 conflicts; other IO failures pass through (500).
func inspectInstructionFile(root string) (instructionFileState, error) {
	absent := instructionFileState{
		fileName: AgentInstructionFileAgents,
		target:   filepath.Join(root, AgentInstructionFileAgents),
	}
	candidate := ""
	rootStat, rootErr := os.Stat(root)
	switch {
	case rootErr == nil && !rootStat.IsDir():
		return instructionFileState{}, errors.New("teamapi: agent workspace is not a directory")
	case rootErr != nil && !os.IsNotExist(rootErr):
		return instructionFileState{}, rootErr
	case rootErr == nil:
		for _, name := range agentInstructionCandidates {
			info, err := os.Stat(filepath.Join(root, name))
			if err == nil {
				if info.Mode().IsRegular() {
					candidate = name
					break
				}
				continue
			}
			if !os.IsNotExist(err) {
				return instructionFileState{}, err
			}
		}
	}
	if candidate == "" {
		return absent, nil
	}

	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return instructionFileState{}, err
	}
	realTarget, err := filepath.EvalSymlinks(filepath.Join(root, candidate))
	if err != nil {
		return instructionFileState{}, err
	}
	if !isPathWithin(realRoot, realTarget) {
		return instructionFileState{}, errInstructionConflict("instruction file escapes the agent workspace")
	}
	info, err := os.Stat(realTarget)
	if err != nil {
		return instructionFileState{}, err
	}
	if info.Size() > AgentInstructionReadMaxBytes {
		return instructionFileState{}, errInstructionConflict("instruction file exceeds 256000 bytes")
	}
	data, err := os.ReadFile(realTarget)
	if err != nil {
		return instructionFileState{}, err
	}
	text := string(data)
	if utf16Len(text) > AgentInstructionReadMaxUTF16 {
		return instructionFileState{}, errInstructionConflict("instruction file exceeds 256000 characters")
	}
	return instructionFileState{
		fileName:     candidate,
		exists:       true,
		text:         text,
		target:       realTarget,
		originalMode: info.Mode().Perm(),
	}, nil
}

// isPathWithin reports whether target is root itself or inside it
// (both already symlink-resolved).
func isPathWithin(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
