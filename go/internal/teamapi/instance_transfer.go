package teamapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Instance transfer safe halves (inventory §6 files & attachments,
// lane L3): instance-transfer-v1, instance-transfer-chunks-v1 and
// instance-transfer-full-copy-v1.
//
// Bun contracts (packages/contracts/src/team-protocol/instance-
// transfer*.ts) and producers (src/main/instance-transfer-service.ts,
// instance-transfer-chunks.ts, instance-transfer-manifest.ts;
// src/main/team-api/route-instance-transfer*.ts):
//
//   - Bundle: a ZIP whose member openbot-transfer.json is the
//     {format:"openbot-instance-transfer", version:1, source, agents,
//     settings, signedIn, channels?, ...} manifest; agents ride as
//     agents/<key>/… entries, shared files under shared/, shared
//     skills under library/. There is no signing: integrity is the
//     archive fingerprint plus the chunk SHA-256 chain below.
//   - Phases: summary (read roster counts) -> export (write the ZIP,
//     secrets redacted) -> stage (decode+validate the manifest,
//     preview with a token) -> apply (DESTRUCTIVE: creates agents,
//     settings, channels, routines, memories and files from the
//     staged bundle) -> discard (drop the staged token).
//   - Chunks (8 MiB parts, at most 256): export/begin returns the
//     whole-file SHA-256 and one SHA-256 per part; upload/begin
//     declares size+SHA-256, upload/chunk verifies each part hash,
//     upload/finish re-hashes the assembled file before staging.
//
// Apply is NOT implemented in this lane: it replaces live server
// state and awaits an owner decision (README). The apply routes
// answer the Bun pre-gate refusal (400
// error.team.instanceTransferUnsupported) for every caller until
// the coordinator wires InstanceTransferDeps.ApplyHandler after
// that decision; the three capabilities stay UNANNOUNCED either
// way in this lane (announcing instance-transfer-v1 or
// instance-transfer-full-copy-v1 would advertise apply).
//
// What is real here, over real producers:
//   - summary reads the agent roster from Store.ListAgents
//     (agent_json). skill/routine/memory counts come from arrays
//     carried in agent_json when present, else 0: the Go Store
//     seam exposes no service counters, and 0 is stated rather
//     than fabricated. fileCount/fileBytes are 0 for the same
//     reason (no workspace producer in this seam).
//   - BuildInstanceTransferManifest writes a deterministic
//     snapshot manifest (sorted agents/files, SHA-256 per file)
//     from a READ-ONLY walk of the userData tree. It never writes
//     into userData: SQLite files are snapshotted to a temp copy
//     (VACUUM INTO over a mode=ro connection, file-copy fallback)
//     and hashed from the copy. secret-storage.key, SQLite
//     -wal/-shm/-journal sidecars, symlinks and non-regular files
//     are excluded by relative path (never hashed, never read).
//     The snapshot format is deliberately NOT the Bun bundle
//     format ("openbot-instance-transfer-snapshot" v1): it is the
//     prepare/validate half, not an importable Bun ZIP.
//   - DecodeInstanceTransferManifest validates a snapshot
//     manifest (format/version, safe relative paths, lowercase
//     SHA-256 hex, sorted unique entries, total consistency).
//   - VerifyInstanceTransferManifest re-walks a tree and fails
//     on the first added/removed/changed file (tamper evidence).
//   - BeginExport/ExportPart/FinishExport and
//     BeginUpload/WriteUploadPart/FinishUpload/AbortUpload stage
//     bundle bytes in a temp directory (0700/0600) with the Bun
//     8 MiB / 256-part SHA-256 chaining; StageBundle validates
//     and previews a bundle without touching live state;
//     Discard drops a staged preview (idempotent, like Bun).
//
// Bridge seam gap (recorded for the coordinator, same shape as
// attachment-preview-v1): the v1 export, stage, upload/chunk and
// export/chunk Bun routes carry BINARY bodies. The Go Router
// answers JSON Results, so those four routes answer the honest
// 400 refusal here and their producers (BeginExport, StageBundle,
// WriteUploadPart, ExportPart) are the exported surfaces the
// bridge file seam must call. They stay unannounced with the
// rest of the capabilities.

const (
	InstanceTransferCapability         = "instance-transfer-v1"
	InstanceTransferChunksCapability   = "instance-transfer-chunks-v1"
	InstanceTransferFullCopyCapability = "instance-transfer-full-copy-v1"

	InstanceTransferSummaryRoute             = "/v1/instance-transfer/summary"
	InstanceTransferExportRoute              = "/v1/instance-transfer/export"
	InstanceTransferStageRoute               = "/v1/instance-transfer/stage"
	InstanceTransferApplyRoute               = "/v1/instance-transfer/apply"
	InstanceTransferDiscardRoute             = "/v1/instance-transfer/discard"
	InstanceTransferUploadBeginRoute         = "/v1/instance-transfer-chunks/upload/begin"
	InstanceTransferUploadChunkRoute         = "/v1/instance-transfer-chunks/upload/chunk"
	InstanceTransferUploadFinishRoute        = "/v1/instance-transfer-chunks/upload/finish"
	InstanceTransferUploadAbortRoute         = "/v1/instance-transfer-chunks/upload/abort"
	InstanceTransferExportBeginRoute         = "/v1/instance-transfer-chunks/export/begin"
	InstanceTransferExportChunkRoute         = "/v1/instance-transfer-chunks/export/chunk"
	InstanceTransferExportDoneRoute          = "/v1/instance-transfer-chunks/export/done"
	InstanceTransferFullCopyExportBeginRoute = "/v1/instance-transfer-full-copy/export/begin"
	InstanceTransferFullCopyApplyRoute       = "/v1/instance-transfer-full-copy/apply"
)

// Bun refusal texts (packages/i18n/src/messages/en/error/*.ts).
const (
	instanceTransferUnsupportedText = "Transferring agents is not supported by this connection."
	instanceTransferNotFileText     = "This file is not an OpenBot transfer file."
	instanceTransferTooLargeText    = "A transfer file must be under 2 GB and 50,000 files. Turn off workspace files, or export fewer agents."
	instanceTransferNewerText       = "A newer version of OpenBot made this file. Update OpenBot and try again."
	instanceTransferPartsClosedText = "The transfer with the server stopped. Try again."
	instanceTransferPartInvalidText = "Part of the transfer file did not arrive correctly. Try again."
	instanceTransferAgentNotInText  = "The selection names an agent that is not in the export."
)

// Snapshot manifest bounds (Bun transfer caps: 50,000 files, 2 GB).
const (
	InstanceTransferSnapshotFormat  = "openbot-instance-transfer-snapshot"
	InstanceTransferSnapshotVersion = 1
	InstanceTransferChunkBytes      = 8 * 1024 * 1024
	instanceTransferMaxParts        = 256
	instanceTransferMaxFiles        = 50_000
	instanceTransferMaxBytes        = 2 << 30
	instanceTransferManifestMax     = 16 << 20
	instanceTransferMaxAgents       = 500
)

// InstanceTransferAgent is one snapshot/summary agent row. The
// counts are 0 when agent_json carries no such array (see header).
type InstanceTransferAgent struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Title        string `json:"title"`
	AvatarSeed   string `json:"avatarSeed"`
	AvatarHue    *int64 `json:"avatarHue"`
	SkillCount   int64  `json:"skillCount"`
	RoutineCount int64  `json:"routineCount"`
	MemoryCount  int64  `json:"memoryCount"`
	FileCount    int64  `json:"fileCount"`
	FileBytes    int64  `json:"fileBytes"`
}

// InstanceTransferFileEntry is one hashed file in a snapshot.
type InstanceTransferFileEntry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// InstanceTransferSource is the manifest source block.
type InstanceTransferSource struct {
	AppVersion string `json:"appVersion"`
	ExportedAt string `json:"exportedAt"`
}

// InstanceTransferManifest is the deterministic safe-half snapshot
// manifest. Marshal order is struct order, so equal trees at equal
// exportedAt marshal byte-identically.
type InstanceTransferManifest struct {
	Format     string                      `json:"format"`
	Version    int                         `json:"version"`
	Source     InstanceTransferSource      `json:"source"`
	Agents     []InstanceTransferAgent     `json:"agents"`
	Files      []InstanceTransferFileEntry `json:"files"`
	Excluded   []string                    `json:"excluded"`
	TotalBytes int64                       `json:"totalBytes"`
	Warnings   []string                    `json:"warnings"`
}

// Marshal encodes the manifest deterministically (struct field
// order, sorted slices as built).
func (m InstanceTransferManifest) Marshal() ([]byte, error) {
	out, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("instance transfer: marshal manifest: %w", err)
	}
	return out, nil
}

// Digest is the SHA-256 hex of the canonical manifest bytes.
func (m InstanceTransferManifest) Digest() (string, error) {
	data, err := m.Marshal()
	if err != nil {
		return "", err
	}
	return sha256HexOf(data), nil
}

func sha256HexOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validInstanceTransferSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func instanceTransferHashEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func instanceTransferTooLarge() *Error {
	return errInvalid(instanceTransferTooLargeText)
}

func instanceTransferNotFile() *Error {
	return errInvalid(instanceTransferNotFileText)
}

func instanceTransferPartsClosed() *Error {
	return errInvalid(instanceTransferPartsClosedText)
}

func instanceTransferPartInvalid() *Error {
	return errInvalid(instanceTransferPartInvalidText)
}

// ---------------------------------------------------------------------
// Agent roster (summary producer).
// ---------------------------------------------------------------------

func instanceTransferAgentCount(obj map[string]any, key string) int64 {
	if arr, ok := obj[key].([]any); ok {
		return int64(len(arr))
	}
	return 0
}

// parseInstanceTransferAgents reads the roster from the store,
// validates an optional id selection against it, and returns rows
// sorted by id. Hidden ids are dropped when hidden is non-nil.
func parseInstanceTransferAgents(ctx context.Context, st Store, agentIDs []string, hidden map[string]bool) ([]InstanceTransferAgent, error) {
	out := []InstanceTransferAgent{}
	if st == nil {
		if len(agentIDs) > 0 {
			return nil, errInvalid(instanceTransferAgentNotInText)
		}
		return out, nil
	}
	raws, err := st.ListAgents(ctx)
	if err != nil {
		return nil, err
	}
	selected := make(map[string]bool, len(agentIDs))
	for _, id := range agentIDs {
		selected[id] = true
	}
	found := make(map[string]bool, len(agentIDs))
	for _, raw := range raws {
		var obj map[string]any
		if json.Unmarshal(raw, &obj) != nil {
			continue
		}
		id, _ := obj["id"].(string)
		if id == "" {
			id = agentIDOf(raw)
		}
		if id == "" || hidden[id] {
			continue
		}
		if len(selected) > 0 && !selected[id] {
			continue
		}
		found[id] = true
		name, _ := obj["name"].(string)
		title, _ := obj["title"].(string)
		seed, _ := obj["avatarSeed"].(string)
		row := InstanceTransferAgent{
			ID:           id,
			Name:         truncateUTF16(name, 80),
			Title:        truncateUTF16(title, 120),
			AvatarSeed:   truncateUTF16(seed, 128),
			SkillCount:   instanceTransferAgentCount(obj, "skills"),
			RoutineCount: instanceTransferAgentCount(obj, "routines"),
			MemoryCount:  instanceTransferAgentCount(obj, "memories"),
		}
		if hue, ok := obj["avatarHue"].(float64); ok && hue == float64(int64(hue)) && hue >= 0 {
			v := int64(hue)
			row.AvatarHue = &v
		}
		out = append(out, row)
	}
	for _, id := range agentIDs {
		if !found[id] {
			if hidden[id] {
				continue
			}
			return nil, errInvalid(instanceTransferAgentNotInText)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// ---------------------------------------------------------------------
// Read-only snapshot walk + SQLite snapshot copies.
// ---------------------------------------------------------------------

func instanceTransferIsSQLiteFile(path string) bool {
	lower := strings.ToLower(filepath.Base(path))
	return strings.HasSuffix(lower, ".db") || strings.HasSuffix(lower, ".sqlite") || strings.HasSuffix(lower, ".sqlite3")
}

func instanceTransferHashFile(path string) (int64, string, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, "", fmt.Errorf("instance transfer: open %s: %w", path, err)
	}
	defer file.Close()
	h := sha256.New()
	n, err := io.Copy(h, file)
	if err != nil {
		return 0, "", fmt.Errorf("instance transfer: hash %s: %w", path, err)
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// BackupSQLiteSnapshot copies a SQLite database to dest (which must
// not exist) without mutating the source: VACUUM INTO over a
// read-only connection, falling back to a plain file copy. It
// returns the method used ("vacuum" or "file-copy"). The caller
// owns dest (a temp/staging path, never inside userData).
func BackupSQLiteSnapshot(ctx context.Context, srcDBPath, destDBPath string) (string, error) {
	if _, err := os.Stat(destDBPath); err == nil {
		return "", fmt.Errorf("instance transfer: snapshot destination %s already exists", destDBPath)
	}
	if db, err := store.OpenReadOnly(srcDBPath); err == nil {
		escaped := strings.ReplaceAll(destDBPath, "'", "''")
		_, vacErr := db.SQL.ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", escaped))
		_ = db.Close()
		if vacErr == nil {
			return "vacuum", nil
		}
		_ = os.Remove(destDBPath)
	}
	in, err := os.Open(srcDBPath)
	if err != nil {
		return "", fmt.Errorf("instance transfer: open source db: %w", err)
	}
	defer in.Close()
	out, err := os.OpenFile(destDBPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", fmt.Errorf("instance transfer: create snapshot: %w", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(destDBPath)
		return "", fmt.Errorf("instance transfer: copy snapshot: %w", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(destDBPath)
		return "", fmt.Errorf("instance transfer: close snapshot: %w", err)
	}
	return "file-copy", nil
}

func instanceTransferInsideDir(root, child string) bool {
	absRoot, err1 := filepath.Abs(root)
	absChild, err2 := filepath.Abs(child)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absChild)
	if err != nil {
		return false
	}
	return rel == "." || !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// collectInstanceTransferFiles walks root read-only. snapshotDir
// receives SQLite snapshot copies (created when empty argument
// handling needs one); it must never be inside root. dbOnly limits
// the walk to the resolved database file (includeFiles=false).
func collectInstanceTransferFiles(ctx context.Context, root, snapshotDir string, dbOnly bool) ([]InstanceTransferFileEntry, []string, int64, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("instance transfer: root %s: %w", root, err)
	}
	if !info.IsDir() {
		return nil, nil, 0, fmt.Errorf("instance transfer: root %s is not a directory", root)
	}
	if snapshotDir != "" && instanceTransferInsideDir(root, snapshotDir) {
		return nil, nil, 0, errors.New("instance transfer: snapshot directory must not be inside userData")
	}
	createdSnapDir := ""
	ensureSnapDir := func() (string, error) {
		if snapshotDir != "" {
			if err := os.MkdirAll(snapshotDir, 0o700); err != nil {
				return "", fmt.Errorf("instance transfer: snapshot dir: %w", err)
			}
			return snapshotDir, nil
		}
		if createdSnapDir != "" {
			return createdSnapDir, nil
		}
		dir, err := os.MkdirTemp("", "openbot-instance-transfer-snapshot-")
		if err != nil {
			return "", fmt.Errorf("instance transfer: snapshot temp: %w", err)
		}
		createdSnapDir = dir
		return dir, nil
	}
	defer func() {
		if createdSnapDir != "" {
			_ = os.RemoveAll(createdSnapDir)
		}
	}()

	entries := []InstanceTransferFileEntry{}
	excluded := []string{}
	var total int64
	dbSeq := 0
	addEntry := func(absPath, rel string) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var size int64
		var digest string
		var hashErr error
		if instanceTransferIsSQLiteFile(absPath) {
			snapDir, err := ensureSnapDir()
			if err != nil {
				return err
			}
			dbSeq++
			dest := filepath.Join(snapDir, fmt.Sprintf("snapshot-%d.db", dbSeq))
			if _, err := BackupSQLiteSnapshot(ctx, absPath, dest); err != nil {
				return err
			}
			size, digest, hashErr = instanceTransferHashFile(dest)
			_ = os.Remove(dest)
			if hashErr != nil {
				return hashErr
			}
		} else {
			size, digest, hashErr = instanceTransferHashFile(absPath)
			if hashErr != nil {
				return hashErr
			}
		}
		if len(entries) >= instanceTransferMaxFiles || size > instanceTransferMaxBytes-total {
			return instanceTransferTooLarge()
		}
		entries = append(entries, InstanceTransferFileEntry{Path: rel, Size: size, SHA256: digest})
		total += size
		return nil
	}
	excludedName := func(base string) bool {
		return base == store.KeyFileName ||
			strings.HasSuffix(base, "-wal") ||
			strings.HasSuffix(base, "-shm") ||
			strings.HasSuffix(base, "-journal")
	}

	if dbOnly {
		dbPath := store.DBPath(root)
		if fi, err := os.Stat(dbPath); err == nil && fi.Mode().IsRegular() {
			rel, err := filepath.Rel(root, dbPath)
			if err != nil {
				return nil, nil, 0, fmt.Errorf("instance transfer: db path: %w", err)
			}
			if err := addEntry(dbPath, filepath.ToSlash(rel)); err != nil {
				return nil, nil, 0, err
			}
		}
	} else {
		walkErr := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return fmt.Errorf("instance transfer: walk %s: %w", path, err)
			}
			if path == root {
				return nil
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return fmt.Errorf("instance transfer: relative path: %w", relErr)
			}
			relSlash := filepath.ToSlash(rel)
			if entry.IsDir() {
				return nil
			}
			fi, lErr := os.Lstat(path)
			if lErr != nil {
				return fmt.Errorf("instance transfer: stat %s: %w", relSlash, lErr)
			}
			if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || excludedName(fi.Name()) {
				excluded = append(excluded, relSlash)
				return nil
			}
			return addEntry(path, relSlash)
		})
		if walkErr != nil {
			return nil, nil, 0, walkErr
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	sort.Strings(excluded)
	return entries, excluded, total, nil
}

// BuildInstanceTransferManifest builds the deterministic snapshot
// manifest over root. exportedAt is caller-supplied (routes pass
// their clock) so equal trees at equal times marshal identically.
func BuildInstanceTransferManifest(ctx context.Context, st Store, root, appVersion string, exportedAt time.Time, snapshotDir string, includeFiles bool, agentIDs []string) (InstanceTransferManifest, error) {
	if root == "" {
		return InstanceTransferManifest{}, errors.New("instance transfer: userData root is required")
	}
	agents, err := parseInstanceTransferAgents(ctx, st, agentIDs, nil)
	if err != nil {
		return InstanceTransferManifest{}, err
	}
	var files []InstanceTransferFileEntry
	var excluded []string
	var total int64
	warnings := []string{}
	if includeFiles {
		files, excluded, total, err = collectInstanceTransferFiles(ctx, root, snapshotDir, false)
	} else {
		files, excluded, total, err = collectInstanceTransferFiles(ctx, root, snapshotDir, true)
		warnings = append(warnings, "workspace files excluded by request")
	}
	if err != nil {
		return InstanceTransferManifest{}, err
	}
	if appVersion == "" {
		appVersion = "unknown"
	}
	return InstanceTransferManifest{
		Format:  InstanceTransferSnapshotFormat,
		Version: InstanceTransferSnapshotVersion,
		Source: InstanceTransferSource{
			AppVersion: truncateUTF16(appVersion, 64),
			ExportedAt: storageTimestamp(exportedAt),
		},
		Agents:     agents,
		Files:      files,
		Excluded:   excluded,
		TotalBytes: total,
		Warnings:   warnings,
	}, nil
}

// ---------------------------------------------------------------------
// Manifest decode/validate + tree verification.
// ---------------------------------------------------------------------

func validInstanceTransferRelPath(p string) bool {
	if p == "" || len(p) > 1024 || strings.Contains(p, `\`) || strings.HasPrefix(p, "/") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// DecodeInstanceTransferManifest strictly validates a snapshot
// manifest: format/version, bounded agents/files, safe relative
// paths, lowercase SHA-256 hex, sorted unique entries, sizes and
// total consistency. JSON or shape failures answer the Bun
// transferNotFile text, a newer version the transferNewer text.
func DecodeInstanceTransferManifest(data []byte) (InstanceTransferManifest, error) {
	if len(data) > instanceTransferManifestMax {
		return InstanceTransferManifest{}, instanceTransferTooLarge()
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var m InstanceTransferManifest
	if err := dec.Decode(&m); err != nil {
		return InstanceTransferManifest{}, instanceTransferNotFile()
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return InstanceTransferManifest{}, instanceTransferNotFile()
	}
	if m.Format != InstanceTransferSnapshotFormat {
		return InstanceTransferManifest{}, instanceTransferNotFile()
	}
	if m.Version > InstanceTransferSnapshotVersion {
		return InstanceTransferManifest{}, errInvalid(instanceTransferNewerText)
	}
	if m.Version != InstanceTransferSnapshotVersion {
		return InstanceTransferManifest{}, instanceTransferNotFile()
	}
	if utf16Len(m.Source.AppVersion) > 64 || utf16Len(m.Source.ExportedAt) > 64 {
		return InstanceTransferManifest{}, instanceTransferNotFile()
	}
	if len(m.Agents) > instanceTransferMaxAgents || len(m.Files) > instanceTransferMaxFiles || len(m.Warnings) > 200 {
		return InstanceTransferManifest{}, instanceTransferNotFile()
	}
	seenAgents := make(map[string]bool, len(m.Agents))
	for _, a := range m.Agents {
		if !validIdentifier(a.ID) || utf16Len(a.ID) > 128 || seenAgents[a.ID] ||
			utf16Len(a.Name) > 80 || utf16Len(a.Title) > 120 || utf16Len(a.AvatarSeed) > 128 ||
			a.SkillCount < 0 || a.RoutineCount < 0 || a.MemoryCount < 0 || a.FileCount < 0 || a.FileBytes < 0 {
			return InstanceTransferManifest{}, instanceTransferNotFile()
		}
		seenAgents[a.ID] = true
	}
	var sum int64
	prev := ""
	for _, f := range m.Files {
		if !validInstanceTransferRelPath(f.Path) || !validInstanceTransferSHA256(f.SHA256) || f.Size < 0 || f.Path <= prev {
			return InstanceTransferManifest{}, instanceTransferNotFile()
		}
		if f.Size > instanceTransferMaxBytes-sum {
			return InstanceTransferManifest{}, instanceTransferTooLarge()
		}
		sum += f.Size
		prev = f.Path
	}
	if sum != m.TotalBytes {
		return InstanceTransferManifest{}, instanceTransferNotFile()
	}
	seenExcluded := make(map[string]bool, len(m.Excluded))
	for _, p := range m.Excluded {
		if !validInstanceTransferRelPath(p) || seenExcluded[p] {
			return InstanceTransferManifest{}, instanceTransferNotFile()
		}
		seenExcluded[p] = true
	}
	for _, w := range m.Warnings {
		if utf16Len(w) > 500 {
			return InstanceTransferManifest{}, instanceTransferNotFile()
		}
	}
	if m.Agents == nil {
		m.Agents = []InstanceTransferAgent{}
	}
	if m.Files == nil {
		m.Files = []InstanceTransferFileEntry{}
	}
	if m.Excluded == nil {
		m.Excluded = []string{}
	}
	if m.Warnings == nil {
		m.Warnings = []string{}
	}
	return m, nil
}

// VerifyInstanceTransferManifest re-walks root (includeFiles walk)
// and compares it to m entry by entry. The first divergence names
// the path. Manifests built with includeFiles=false carry only
// the database entry and verify against that entry alone when
// root still holds the same database file bytes snapshot.
func VerifyInstanceTransferManifest(ctx context.Context, root, snapshotDir string, m InstanceTransferManifest) error {
	data, err := m.Marshal()
	if err != nil {
		return err
	}
	if _, err := DecodeInstanceTransferManifest(data); err != nil {
		return err
	}
	files, _, _, err := collectInstanceTransferFiles(ctx, root, snapshotDir, false)
	if err != nil {
		return err
	}
	// includeFiles=false manifests hold only the db entry; verify
	// those against the db entry in the fresh walk.
	want := m.Files
	if len(want) == 1 && len(m.Warnings) == 1 && m.Warnings[0] == "workspace files excluded by request" {
		matched := []InstanceTransferFileEntry{}
		for _, f := range files {
			if f.Path == want[0].Path {
				matched = append(matched, f)
				break
			}
		}
		files = matched
	}
	limit := len(want)
	if len(files) < limit {
		limit = len(files)
	}
	for i := 0; i < limit; i++ {
		a, b := want[i], files[i]
		if a.Path != b.Path || a.Size != b.Size || !instanceTransferHashEqual(a.SHA256, b.SHA256) {
			return errInvalid(fmt.Sprintf("transfer file changed: %s", a.Path))
		}
	}
	if len(want) != len(files) {
		name := ""
		if len(want) > len(files) {
			name = want[limit].Path
		} else {
			name = files[limit].Path
		}
		return errInvalid(fmt.Sprintf("transfer file changed: %s", name))
	}
	return nil
}

// ---------------------------------------------------------------------
// Chunk hashing (Bun 8 MiB parts, SHA-256 chain).
// ---------------------------------------------------------------------

// InstanceTransferPartCount is ceil(size/chunkBytes), 0 for empty.
func InstanceTransferPartCount(size, chunkBytes int64) int64 {
	if size <= 0 || chunkBytes <= 0 {
		return 0
	}
	return (size + chunkBytes - 1) / chunkBytes
}

// InstanceTransferPartLength is the byte length of part index.
func InstanceTransferPartLength(size, chunkBytes, index int64) int64 {
	if index < 0 || index >= InstanceTransferPartCount(size, chunkBytes) {
		return 0
	}
	rem := size - index*chunkBytes
	if rem > chunkBytes {
		return chunkBytes
	}
	return rem
}

// HashInstanceTransferParts streams r once, returning the total
// size, the whole-file SHA-256 and one SHA-256 per chunkBytes part.
func HashInstanceTransferParts(r io.Reader, chunkBytes int64) (int64, string, []string, error) {
	if chunkBytes <= 0 {
		return 0, "", nil, errors.New("instance transfer: chunkBytes must be positive")
	}
	buf := make([]byte, chunkBytes)
	whole := sha256.New()
	chunks := []string{}
	var size int64
	for {
		n, readErr := io.ReadFull(r, buf)
		if n > 0 {
			if len(chunks) >= instanceTransferMaxParts {
				return 0, "", nil, instanceTransferTooLarge()
			}
			part := buf[:n]
			whole.Write(part)
			chunks = append(chunks, sha256HexOf(part))
			size += int64(n)
		}
		if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
			break
		}
		if readErr != nil {
			return 0, "", nil, fmt.Errorf("instance transfer: read part: %w", readErr)
		}
	}
	return size, hex.EncodeToString(whole.Sum(nil)), chunks, nil
}

// ---------------------------------------------------------------------
// Service: staged previews, pending exports, chunk uploads.
// All state lives in memory plus temp files under a private temp
// dir; nothing here writes into userData or a live database.
// ---------------------------------------------------------------------

// Preview agent row (Bun INSTANCE_TRANSFER_PREVIEW agent).
type InstanceTransferPreviewAgent struct {
	Key          string `json:"key"`
	Name         string `json:"name"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	SkillCount   int64  `json:"skillCount"`
	RoutineCount int64  `json:"routineCount"`
	MemoryCount  int64  `json:"memoryCount"`
	FileCount    int64  `json:"fileCount"`
	FileBytes    int64  `json:"fileBytes"`
	NameExists   bool   `json:"nameExists"`
}

// InstanceTransferPreview is the staged-bundle preview.
type InstanceTransferPreview struct {
	Token       string                         `json:"token"`
	AppVersion  string                         `json:"appVersion"`
	ExportedAt  *string                        `json:"exportedAt"`
	Agents      []InstanceTransferPreviewAgent `json:"agents"`
	HasSettings bool                           `json:"hasSettings"`
	Warnings    []string                       `json:"warnings"`
}

// InstanceTransferExportBeginResult is the export/begin answer.
type InstanceTransferExportBeginResult struct {
	ExportID   string                   `json:"exportId"`
	Size       int64                    `json:"size"`
	SHA256     string                   `json:"sha256"`
	ChunkBytes int64                    `json:"chunkBytes"`
	Chunks     []string                 `json:"chunks"`
	Warnings   []string                 `json:"warnings"`
	Manifest   InstanceTransferManifest `json:"-"`
}

// InstanceTransferUploadBeginResult is the upload/begin answer.
type InstanceTransferUploadBeginResult struct {
	UploadID   string  `json:"uploadId"`
	ChunkBytes int64   `json:"chunkBytes"`
	Received   []int64 `json:"received"`
}

type instanceTransferExport struct {
	id         string
	owner      string
	path       string
	size       int64
	chunkBytes int64
}

type instanceTransferUpload struct {
	id       string
	owner    string
	path     string
	size     int64
	sha256   string
	received map[int64]bool
}

type instanceTransferStaged struct {
	token    string
	owner    string
	manifest InstanceTransferManifest
}

// InstanceTransferDeps wires the service. ApplyHandler is the
// coordinator seam for the owner-approved apply: nil (this lane)
// refuses every apply; a wired handler owns its own gate/body/
// admin checks and receives the routed request unchanged.
type InstanceTransferDeps struct {
	Store        Store
	UserData     string
	AppVersion   string
	TempDir      string
	ApplyHandler Handler

	now func() time.Time
}

// InstanceTransferService is the safe-half transfer producer used
// by the routes and, later, by the bridge file seam.
type InstanceTransferService struct {
	deps       InstanceTransferDeps
	tempDir    string
	chunkBytes int64

	mu      sync.Mutex
	exports map[string]*instanceTransferExport
	uploads map[string]*instanceTransferUpload
	staged  map[string]*instanceTransferStaged
}

// NewInstanceTransferService builds the service. A TempDir inside
// UserData is refused in favour of a private system temp dir.
func NewInstanceTransferService(deps InstanceTransferDeps) *InstanceTransferService {
	tempDir := deps.TempDir
	if tempDir == "" || (deps.UserData != "" && instanceTransferInsideDir(deps.UserData, tempDir)) {
		if dir, err := os.MkdirTemp("", "openbot-instance-transfer-"); err == nil {
			tempDir = dir
		} else {
			tempDir = os.TempDir()
		}
	}
	if deps.now == nil {
		deps.now = time.Now
	}
	return &InstanceTransferService{
		deps:       deps,
		tempDir:    tempDir,
		chunkBytes: InstanceTransferChunkBytes,
		exports:    make(map[string]*instanceTransferExport),
		uploads:    make(map[string]*instanceTransferUpload),
		staged:     make(map[string]*instanceTransferStaged),
	}
}

func instanceTransferOwner(req Request) string {
	if req.Peer.MemberID != "" {
		return req.Peer.MemberID
	}
	if req.Member != "" {
		return req.Member
	}
	return "local"
}

func instanceTransferRandomID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("instance transfer: random id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// SummaryAgents is the summary producer (hidden filtered).
func (s *InstanceTransferService) SummaryAgents(ctx context.Context, hidden map[string]bool) ([]InstanceTransferAgent, error) {
	if s.deps.Store == nil {
		return nil, errUnsupported(instanceTransferUnsupportedText)
	}
	return parseInstanceTransferAgents(ctx, s.deps.Store, nil, hidden)
}

// BuildManifest is the manifest producer over the wired deps.
func (s *InstanceTransferService) BuildManifest(ctx context.Context, agentIDs []string, includeFiles bool) (InstanceTransferManifest, error) {
	if s.deps.UserData == "" {
		return InstanceTransferManifest{}, errUnsupported(instanceTransferUnsupportedText)
	}
	snapDir := filepath.Join(s.tempDir, "snapshots")
	return BuildInstanceTransferManifest(ctx, s.deps.Store, s.deps.UserData, s.deps.AppVersion, s.deps.now(), snapDir, includeFiles, agentIDs)
}

// BeginExport builds a snapshot bundle (manifest bytes) in the
// temp dir and returns its Bun chunks/exportBegin answer fields.
func (s *InstanceTransferService) BeginExport(ctx context.Context, owner string, agentIDs []string, includeFiles, includeSettings bool) (InstanceTransferExportBeginResult, error) {
	manifest, err := s.BuildManifest(ctx, agentIDs, includeFiles)
	if err != nil {
		return InstanceTransferExportBeginResult{}, err
	}
	warnings := append([]string{}, manifest.Warnings...)
	if includeSettings {
		manifest.Warnings = append(manifest.Warnings, "settings are not included in the snapshot manifest")
		warnings = append(warnings, "settings are not included in the snapshot manifest")
	}
	bundle, err := manifest.Marshal()
	if err != nil {
		return InstanceTransferExportBeginResult{}, err
	}
	size, digest, chunks, err := HashInstanceTransferParts(bytes.NewReader(bundle), s.chunkBytes)
	if err != nil {
		return InstanceTransferExportBeginResult{}, err
	}
	id, err := instanceTransferRandomID()
	if err != nil {
		return InstanceTransferExportBeginResult{}, err
	}
	dir := filepath.Join(s.tempDir, "exports")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return InstanceTransferExportBeginResult{}, fmt.Errorf("instance transfer: export dir: %w", err)
	}
	path := filepath.Join(dir, id+".bundle")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return InstanceTransferExportBeginResult{}, fmt.Errorf("instance transfer: export file: %w", err)
	}
	if _, err := file.Write(bundle); err != nil {
		file.Close()
		_ = os.Remove(path)
		return InstanceTransferExportBeginResult{}, fmt.Errorf("instance transfer: write export: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return InstanceTransferExportBeginResult{}, fmt.Errorf("instance transfer: close export: %w", err)
	}
	s.mu.Lock()
	s.exports[id] = &instanceTransferExport{id: id, owner: owner, path: path, size: size, chunkBytes: s.chunkBytes}
	s.mu.Unlock()
	if len(warnings) > 200 {
		warnings = warnings[:200]
	}
	return InstanceTransferExportBeginResult{
		ExportID:   id,
		Size:       size,
		SHA256:     digest,
		ChunkBytes: s.chunkBytes,
		Chunks:     chunks,
		Warnings:   warnings,
		Manifest:   manifest,
	}, nil
}

// ExportPart returns part index of a pending export (bridge seam).
// Unknown or foreign-owned ids answer the Bun parts-closed error;
// an out-of-range index answers part-invalid.
func (s *InstanceTransferService) ExportPart(owner, exportID string, index int64) ([]byte, error) {
	s.mu.Lock()
	entry, ok := s.exports[exportID]
	if ok && entry.owner != owner {
		ok = false
	}
	var path string
	var size, chunkBytes int64
	if ok {
		path, size, chunkBytes = entry.path, entry.size, entry.chunkBytes
	}
	s.mu.Unlock()
	if !ok {
		return nil, instanceTransferPartsClosed()
	}
	length := InstanceTransferPartLength(size, chunkBytes, index)
	if length <= 0 {
		return nil, instanceTransferPartInvalid()
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, instanceTransferPartsClosed()
	}
	defer file.Close()
	buf := make([]byte, length)
	if _, err := file.ReadAt(buf, index*chunkBytes); err != nil && err != io.EOF {
		return nil, fmt.Errorf("instance transfer: read export part: %w", err)
	}
	return buf, nil
}

// FinishExport drops a pending export (owner-scoped, idempotent).
func (s *InstanceTransferService) FinishExport(owner, exportID string) {
	s.mu.Lock()
	entry, ok := s.exports[exportID]
	if ok && entry.owner == owner {
		delete(s.exports, exportID)
	} else {
		entry = nil
		ok = false
	}
	s.mu.Unlock()
	if ok && entry != nil {
		_ = os.Remove(entry.path)
	}
}

// BeginUpload opens a temp upload part file for a declared
// size+SHA-256 bundle (Bun upload/begin validation).
func (s *InstanceTransferService) BeginUpload(owner string, size int64, sha string) (InstanceTransferUploadBeginResult, error) {
	if size == 0 {
		return InstanceTransferUploadBeginResult{}, instanceTransferNotFile()
	}
	if size < 0 || size > instanceTransferMaxBytes || InstanceTransferPartCount(size, s.chunkBytes) > instanceTransferMaxParts {
		return InstanceTransferUploadBeginResult{}, instanceTransferTooLarge()
	}
	if !validInstanceTransferSHA256(sha) {
		return InstanceTransferUploadBeginResult{}, errInvalid("Invalid admin digest.")
	}
	id, err := instanceTransferRandomID()
	if err != nil {
		return InstanceTransferUploadBeginResult{}, err
	}
	dir := filepath.Join(s.tempDir, "uploads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return InstanceTransferUploadBeginResult{}, fmt.Errorf("instance transfer: upload dir: %w", err)
	}
	path := filepath.Join(dir, id+".part")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return InstanceTransferUploadBeginResult{}, fmt.Errorf("instance transfer: upload file: %w", err)
	}
	file.Close()
	s.mu.Lock()
	s.uploads[id] = &instanceTransferUpload{id: id, owner: owner, path: path, size: size, sha256: sha, received: make(map[int64]bool)}
	s.mu.Unlock()
	return InstanceTransferUploadBeginResult{UploadID: id, ChunkBytes: s.chunkBytes, Received: []int64{}}, nil
}

// WriteUploadPart verifies and stores one part (bridge seam).
func (s *InstanceTransferService) WriteUploadPart(owner, uploadID string, index int64, data []byte, sha string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.uploads[uploadID]
	if !ok || entry.owner != owner {
		return 0, instanceTransferPartsClosed()
	}
	if int64(len(data)) != InstanceTransferPartLength(entry.size, s.chunkBytes, index) ||
		!instanceTransferHashEqual(sha256HexOf(data), sha) {
		return 0, instanceTransferPartInvalid()
	}
	file, err := os.OpenFile(entry.path, os.O_WRONLY, 0)
	if err != nil {
		return 0, fmt.Errorf("instance transfer: open upload part: %w", err)
	}
	_, writeErr := file.WriteAt(data, index*s.chunkBytes)
	closeErr := file.Close()
	if writeErr != nil {
		return 0, fmt.Errorf("instance transfer: write upload part: %w", writeErr)
	}
	if closeErr != nil {
		return 0, fmt.Errorf("instance transfer: close upload part: %w", closeErr)
	}
	entry.received[index] = true
	var received int64
	for idx := range entry.received {
		received += InstanceTransferPartLength(entry.size, s.chunkBytes, idx)
	}
	return received, nil
}

// AbortUpload drops an upload (owner-scoped, idempotent).
func (s *InstanceTransferService) AbortUpload(owner, uploadID string) {
	s.mu.Lock()
	entry, ok := s.uploads[uploadID]
	if ok && entry.owner == owner {
		delete(s.uploads, uploadID)
	} else {
		entry = nil
		ok = false
	}
	s.mu.Unlock()
	if ok && entry != nil {
		_ = os.Remove(entry.path)
	}
}

// FinishUpload verifies the assembled bundle and stages it,
// returning the preview. The temp part file is removed either way.
func (s *InstanceTransferService) FinishUpload(owner, uploadID string) (InstanceTransferPreview, error) {
	s.mu.Lock()
	entry, ok := s.uploads[uploadID]
	if !ok || entry.owner != owner {
		s.mu.Unlock()
		return InstanceTransferPreview{}, instanceTransferPartsClosed()
	}
	complete := int64(len(entry.received)) == InstanceTransferPartCount(entry.size, s.chunkBytes)
	path, size, declared := entry.path, entry.size, entry.sha256
	if complete {
		delete(s.uploads, uploadID)
	}
	s.mu.Unlock()
	if !complete {
		return InstanceTransferPreview{}, instanceTransferPartInvalid()
	}
	defer os.Remove(path)
	info, err := os.Stat(path)
	if err != nil || info.Size() != size {
		return InstanceTransferPreview{}, instanceTransferPartInvalid()
	}
	_, digest, err := instanceTransferHashFile(path)
	if err != nil || !instanceTransferHashEqual(digest, declared) {
		return InstanceTransferPreview{}, instanceTransferPartInvalid()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return InstanceTransferPreview{}, fmt.Errorf("instance transfer: read upload: %w", err)
	}
	return s.StageBundle(owner, data)
}

// StageBundle validates bundle bytes and stores a preview token
// for them (no live state is touched). A new stage by an owner
// releases that owner's previous staged preview, like Bun.
func (s *InstanceTransferService) StageBundle(owner string, data []byte) (InstanceTransferPreview, error) {
	manifest, err := DecodeInstanceTransferManifest(data)
	if err != nil {
		return InstanceTransferPreview{}, err
	}
	token, err := instanceTransferRandomID()
	if err != nil {
		return InstanceTransferPreview{}, err
	}
	existing := make(map[string]bool)
	if s.deps.Store != nil {
		if agents, aErr := parseInstanceTransferAgents(context.Background(), s.deps.Store, nil, nil); aErr == nil {
			for _, a := range agents {
				existing[strings.ToLower(a.Name)] = true
			}
		}
	}
	previewAgents := make([]InstanceTransferPreviewAgent, 0, len(manifest.Agents))
	for _, a := range manifest.Agents {
		previewAgents = append(previewAgents, InstanceTransferPreviewAgent{
			Key:          a.ID,
			Name:         a.Name,
			Title:        a.Title,
			Description:  "",
			SkillCount:   a.SkillCount,
			RoutineCount: a.RoutineCount,
			MemoryCount:  a.MemoryCount,
			FileCount:    a.FileCount,
			FileBytes:    a.FileBytes,
			NameExists:   existing[strings.ToLower(a.Name)],
		})
	}
	var exportedAt *string
	if manifest.Source.ExportedAt != "" {
		v := manifest.Source.ExportedAt
		exportedAt = &v
	}
	warnings := append([]string{}, manifest.Warnings...)
	if len(warnings) > 200 {
		warnings = warnings[:200]
	}
	s.mu.Lock()
	for tok, staged := range s.staged {
		if staged.owner == owner {
			delete(s.staged, tok)
		}
	}
	s.staged[token] = &instanceTransferStaged{token: token, owner: owner, manifest: manifest}
	s.mu.Unlock()
	return InstanceTransferPreview{
		Token:       token,
		AppVersion:  manifest.Source.AppVersion,
		ExportedAt:  exportedAt,
		Agents:      previewAgents,
		HasSettings: false,
		Warnings:    warnings,
	}, nil
}

// DiscardStaged drops a staged preview (owner-scoped, idempotent:
// unknown tokens are a successful no-op, like Bun).
func (s *InstanceTransferService) DiscardStaged(owner, token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if staged, ok := s.staged[token]; ok && staged.owner == owner {
		delete(s.staged, token)
	}
}

// ---------------------------------------------------------------------
// Router wiring.
// ---------------------------------------------------------------------

func instanceTransferGate(req Request, capability string) error {
	if req.Peer.Capabilities != nil && !hasPeerCapability(req, capability) {
		return errUnsupported(instanceTransferUnsupportedText)
	}
	if req.Peer.IsRemote() && !req.Peer.IsAdmin() {
		return errAdminRequired()
	}
	return nil
}

func instanceTransferBinaryRefusal() Handler {
	return func(_ context.Context, _ Request) (Result, error) {
		return Result{}, errUnsupported(instanceTransferUnsupportedText)
	}
}

func decodeInstanceTransferBool(raw map[string]json.RawMessage, key string) (bool, error) {
	var v bool
	if err := json.Unmarshal(raw[key], &v); err != nil {
		return false, errInvalid(key + " must be a boolean")
	}
	return v, nil
}

func decodeInstanceTransferCount(raw map[string]json.RawMessage, key string) (int64, error) {
	var v float64
	if err := json.Unmarshal(raw[key], &v); err != nil || v != float64(int64(v)) || v < 0 {
		return 0, errInvalid(key + " must be a non-negative integer")
	}
	return int64(v), nil
}

func decodeInstanceTransferString(raw map[string]json.RawMessage, key string) (string, error) {
	var v string
	if err := json.Unmarshal(raw[key], &v); err != nil {
		return "", errInvalid(key + " must be a string")
	}
	return v, nil
}

func decodeInstanceTransferIDs(raw map[string]json.RawMessage, key string) ([]string, error) {
	var ids []string
	if err := json.Unmarshal(raw[key], &ids); err != nil {
		return nil, errInvalid(key + " must be a list of identifiers")
	}
	if len(ids) > instanceTransferMaxAgents {
		return nil, errInvalid(key + " must be a list of identifiers")
	}
	for _, id := range ids {
		if !validIdentifier(id) || utf16Len(id) > 128 {
			return nil, errInvalid(key + " must be a list of identifiers")
		}
	}
	if ids == nil {
		ids = []string{}
	}
	return ids, nil
}

func (s *InstanceTransferService) applyHandler() Handler {
	if s.deps.ApplyHandler != nil {
		return s.deps.ApplyHandler
	}
	// Owner decision pending: refuse before any body/admin check,
	// exactly like the Bun capability gate. The coordinator seam
	// (ApplyHandler) is wired only after that decision.
	return instanceTransferBinaryRefusal()
}

func (s *InstanceTransferService) summaryHandler(ctx context.Context, req Request) (Result, error) {
	if err := instanceTransferGate(req, InstanceTransferCapability); err != nil {
		return Result{}, err
	}
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	agents, err := s.SummaryAgents(ctx, req.HiddenAgents)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"agents": agents}}, nil
}

func (s *InstanceTransferService) exportBeginHandler(fullCopy bool) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		capability := InstanceTransferChunksCapability
		required := []string{"agentIds", "includeFiles", "includeSettings"}
		optional := []string{"includeHistory"}
		if fullCopy {
			capability = InstanceTransferFullCopyCapability
			required = []string{"agentIds", "includeFiles", "includeSettings", "includeHistory", "includeChannelMessages", "includeServerPreferences"}
			optional = nil
		}
		if err := instanceTransferGate(req, capability); err != nil {
			return Result{}, err
		}
		raw, err := decodeTurnBody(req.Body, required, optional)
		if err != nil {
			return Result{}, err
		}
		agentIDs, err := decodeInstanceTransferIDs(raw, "agentIds")
		if err != nil {
			return Result{}, err
		}
		includeFiles, err := decodeInstanceTransferBool(raw, "includeFiles")
		if err != nil {
			return Result{}, err
		}
		includeSettings, err := decodeInstanceTransferBool(raw, "includeSettings")
		if err != nil {
			return Result{}, err
		}
		for _, key := range required {
			if key == "agentIds" || key == "includeFiles" || key == "includeSettings" {
				continue
			}
			if _, err := decodeInstanceTransferBool(raw, key); err != nil {
				return Result{}, err
			}
		}
		result, err := s.BeginExport(ctx, instanceTransferOwner(req), agentIDs, includeFiles, includeSettings)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"exportId":   result.ExportID,
			"size":       result.Size,
			"sha256":     result.SHA256,
			"chunkBytes": result.ChunkBytes,
			"chunks":     result.Chunks,
			"warnings":   result.Warnings,
		}}, nil
	}
}

func (s *InstanceTransferService) uploadBeginHandler(_ context.Context, req Request) (Result, error) {
	if err := instanceTransferGate(req, InstanceTransferChunksCapability); err != nil {
		return Result{}, err
	}
	raw, err := decodeTurnBody(req.Body, []string{"size", "sha256"}, nil)
	if err != nil {
		return Result{}, err
	}
	size, err := decodeInstanceTransferCount(raw, "size")
	if err != nil {
		return Result{}, err
	}
	sha, err := decodeInstanceTransferString(raw, "sha256")
	if err != nil {
		return Result{}, err
	}
	result, err := s.BeginUpload(instanceTransferOwner(req), size, sha)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: map[string]any{
		"uploadId":   result.UploadID,
		"chunkBytes": result.ChunkBytes,
		"received":   result.Received,
	}}, nil
}

func (s *InstanceTransferService) uploadFinishHandler(_ context.Context, req Request) (Result, error) {
	if err := instanceTransferGate(req, InstanceTransferChunksCapability); err != nil {
		return Result{}, err
	}
	raw, err := decodeTurnBody(req.Body, []string{"uploadId"}, nil)
	if err != nil {
		return Result{}, err
	}
	id, err := decodeInstanceTransferString(raw, "uploadId")
	if err != nil {
		return Result{}, err
	}
	preview, err := s.FinishUpload(instanceTransferOwner(req), id)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: preview}, nil
}

func (s *InstanceTransferService) uploadAbortHandler(_ context.Context, req Request) (Result, error) {
	if err := instanceTransferGate(req, InstanceTransferChunksCapability); err != nil {
		return Result{}, err
	}
	raw, err := decodeTurnBody(req.Body, []string{"uploadId"}, nil)
	if err != nil {
		return Result{}, err
	}
	id, err := decodeInstanceTransferString(raw, "uploadId")
	if err != nil {
		return Result{}, err
	}
	s.AbortUpload(instanceTransferOwner(req), id)
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

func (s *InstanceTransferService) exportDoneHandler(_ context.Context, req Request) (Result, error) {
	if err := instanceTransferGate(req, InstanceTransferChunksCapability); err != nil {
		return Result{}, err
	}
	raw, err := decodeTurnBody(req.Body, []string{"exportId"}, nil)
	if err != nil {
		return Result{}, err
	}
	id, err := decodeInstanceTransferString(raw, "exportId")
	if err != nil {
		return Result{}, err
	}
	s.FinishExport(instanceTransferOwner(req), id)
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

func (s *InstanceTransferService) discardHandler(_ context.Context, req Request) (Result, error) {
	if err := instanceTransferGate(req, InstanceTransferCapability); err != nil {
		return Result{}, err
	}
	raw, err := decodeTurnBody(req.Body, []string{"token"}, nil)
	if err != nil {
		return Result{}, err
	}
	token, err := decodeInstanceTransferString(raw, "token")
	if err != nil {
		return Result{}, err
	}
	s.DiscardStaged(instanceTransferOwner(req), token)
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// WithInstanceTransfer attaches the instance-transfer safe halves
// and declares all three capabilities UNANNOUNCED (apply awaits
// the owner decision; the binary-body routes await the bridge
// file seam). It announces nothing and returns an empty list for
// the daemon log. Call once at startup. Coordinator wiring line:
// router.WithInstanceTransfer(teamapi.InstanceTransferDeps{Store:
// store, UserData: userData, AppVersion: version, TempDir: tmp}).
func (r *Router) WithInstanceTransfer(deps InstanceTransferDeps) []string {
	svc := NewInstanceTransferService(deps)
	v1Routes := []Route{
		{Method: "POST", Pattern: InstanceTransferSummaryRoute, Capability: InstanceTransferCapability, Handler: svc.summaryHandler},
		{Method: "POST", Pattern: InstanceTransferExportRoute, Capability: InstanceTransferCapability, Handler: instanceTransferBinaryRefusal()},
		{Method: "POST", Pattern: InstanceTransferStageRoute, Capability: InstanceTransferCapability, Handler: instanceTransferBinaryRefusal()},
		{Method: "POST", Pattern: InstanceTransferApplyRoute, Capability: InstanceTransferCapability, Handler: svc.applyHandler()},
		{Method: "POST", Pattern: InstanceTransferDiscardRoute, Capability: InstanceTransferCapability, Handler: svc.discardHandler},
	}
	chunkRoutes := []Route{
		{Method: "POST", Pattern: InstanceTransferUploadBeginRoute, Capability: InstanceTransferChunksCapability, Handler: svc.uploadBeginHandler},
		{Method: "POST", Pattern: InstanceTransferUploadChunkRoute, Capability: InstanceTransferChunksCapability, Handler: instanceTransferBinaryRefusal()},
		{Method: "POST", Pattern: InstanceTransferUploadFinishRoute, Capability: InstanceTransferChunksCapability, Handler: svc.uploadFinishHandler},
		{Method: "POST", Pattern: InstanceTransferUploadAbortRoute, Capability: InstanceTransferChunksCapability, Handler: svc.uploadAbortHandler},
		{Method: "POST", Pattern: InstanceTransferExportBeginRoute, Capability: InstanceTransferChunksCapability, Handler: svc.exportBeginHandler(false)},
		{Method: "POST", Pattern: InstanceTransferExportChunkRoute, Capability: InstanceTransferChunksCapability, Handler: instanceTransferBinaryRefusal()},
		{Method: "POST", Pattern: InstanceTransferExportDoneRoute, Capability: InstanceTransferChunksCapability, Handler: svc.exportDoneHandler},
	}
	fullCopyRoutes := []Route{
		{Method: "POST", Pattern: InstanceTransferFullCopyExportBeginRoute, Capability: InstanceTransferFullCopyCapability, Handler: svc.exportBeginHandler(true)},
		{Method: "POST", Pattern: InstanceTransferFullCopyApplyRoute, Capability: InstanceTransferFullCopyCapability, Handler: svc.applyHandler()},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, route := range r.routes {
		if route.Pattern == InstanceTransferSummaryRoute {
			return []string{}
		}
	}
	r.instanceTransferSvc = svc
	r.routes = append(r.routes, v1Routes...)
	r.routes = append(r.routes, chunkRoutes...)
	r.routes = append(r.routes, fullCopyRoutes...)
	r.ensureCapabilityDefLocked(InstanceTransferCapability, routeRefsOf(v1Routes))
	r.ensureCapabilityDefLocked(InstanceTransferChunksCapability, routeRefsOf(chunkRoutes))
	r.ensureCapabilityDefLocked(InstanceTransferFullCopyCapability, routeRefsOf(fullCopyRoutes))
	return []string{}
}

// InstanceTransferSvc returns the one service instance attached by
// WithInstanceTransfer (nil before attach) — the bridge binary REF
// seam (remote.SetInstanceBinary) must share it so chunk state
// matches the Router's JSON halves.
func (r *Router) InstanceTransferSvc() *InstanceTransferService {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.instanceTransferSvc
}
