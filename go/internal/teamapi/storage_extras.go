package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"
)

// Storage extras (inventory §6 storage, §10 item 10, lane L3):
// storage-disk-v1, storage-user-files-v1 and storage-channel-v1.
//
// Bun contracts (packages/contracts/src/team-protocol/storage-*.ts)
// and producers (src/backend/storage-usage.ts + user-files-bytes.ts,
// src/main/team-api/route-storage.ts):
//
//   - POST /v1/storage/disk {} -> {freeBytes, totalBytes} (nullable
//     counts): statfs of the data root, bavail*bsize / blocks*bsize,
//     nulls when the fs has no safe answer. Announced only with the
//     storage service; the route refuses peers that do not claim the
//     capability.
//   - POST /v1/storage/user-files {} -> {freeBytes, totalBytes,
//     userBytes}: diskUse = disk + the server user's file bytes
//     (du of home + temp dirs on the data device; null when docker
//     is present, the roots are foreign, or measurement fails).
//   - POST /v1/storage/channel-files {channelId, force?} ->
//     {channelId, scannedAt, files, truncated}: the stored files
//     referenced by the channel's messages, largest first, capped
//     at 2000 rows, hidden-author messages filtered out, unknown or
//     invisible channels 404.
//
// Go producers: syscall.Statfs for disk (stdlib, no new dependency —
// the values are the same bavail/blocks*bsize products Bun computes
// from node statfs); a bounded same-device tree walk for userBytes
// standing in for `du -s -B1` (apparent sizes instead of allocated
// blocks, entry-capped at the storage scanner's 100k walk limit and
// null on overflow — divergences recorded on userFilesMeasurer); and
// a channel message scan over ChannelStore pages joined to the
// files.Store seam (AttachmentSource) for the channel rows. The
// stored-file row here is built from the Go attachment store, so
// `source` is always "attachment" (the Go store does not distinguish
// generated copies — they land in the same drafts store) and
// agentId/conversation are null (the channel placements Bun derives
// from thread rows have no Go equivalent); createdAt still follows
// Bun's fallback chain (stored createdAt is unexposed by the files
// store, so the file mtime stands in, then scannedAt).
//
// The baseline storage routes (/v1/storage/usage, delete-file,
// clear in storage-v1.ts) are NOT part of this lane.

// Storage capability names and routes.
const (
	StorageDiskCapability      = "storage-disk-v1"
	StorageUserFilesCapability = "storage-user-files-v1"
	StorageChannelCapability   = "storage-channel-v1"

	StorageDiskRoute         = "/v1/storage/disk"
	StorageUserFilesRoute    = "/v1/storage/user-files"
	StorageChannelFilesRoute = "/v1/storage/channel-files"
)

// storageUnsupportedText is error.team.storageUnsupported (en).
const storageUnsupportedText = "Storage is not supported by this connection."

// storageChannelFileLimit is the contract list cap (STORAGE_LIMITS
// .files in the Bun scanner): rows past it cut `truncated`.
const storageChannelFileLimit = 2000

// StorageExtrasDeps is the attach surface for WithStorageExtras.
// DataRoot is the statfs target (Bun's roots.data). Home overrides
// the user-files home root ("" = os.UserHomeDir()). Channels and
// Files together enable storage-channel-v1; without either, the
// channel route stays absent (404) and unannounced.
type StorageExtrasDeps struct {
	DataRoot string
	Home     string
	Channels *ChannelStore
	Files    AttachmentSource

	// now and measurer are test seams (the channels tests use the
	// same-package pattern); production leaves them nil.
	now      func() time.Time
	measurer *userFilesMeasurer
}

// WithStorageExtras attaches the storage disk/user-files routes
// (always) and the channel-files route (when Channels and Files are
// both wired), announcing storage-disk-v1, storage-user-files-v1
// and, when ready, storage-channel-v1 — the Bun announcement gates
// (storage service present; + channels for the channel route). It
// returns the announced capability names for the daemon to log.
// Call it once at startup, after NewRouter and after the files
// store exists.
func (r *Router) WithStorageExtras(deps StorageExtrasDeps) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == StorageDiskCapability {
			return storageAnnouncedNames(r.defs)
		}
	}
	now := deps.now
	if now == nil {
		now = time.Now
	}
	measurer := deps.measurer
	if measurer == nil {
		measurer = newUserFilesMeasurer(deps.DataRoot, deps.Home, now)
	}
	r.routes = append(r.routes,
		Route{Method: "POST", Pattern: StorageDiskRoute, Capability: StorageDiskCapability, Handler: storageDiskHandler(deps.DataRoot)},
		Route{Method: "POST", Pattern: StorageUserFilesRoute, Capability: StorageUserFilesCapability, Handler: storageUserFilesHandler(deps.DataRoot, measurer)},
	)
	r.defs = append(r.defs,
		CapabilityDef{Name: StorageDiskCapability, Routes: []RouteRef{{Method: "POST", Path: StorageDiskRoute}}, Announced: true},
		CapabilityDef{Name: StorageUserFilesCapability, Routes: []RouteRef{{Method: "POST", Path: StorageUserFilesRoute}}, Announced: true},
	)
	announced := []string{StorageDiskCapability, StorageUserFilesCapability}
	if deps.Channels != nil && deps.Files != nil {
		r.routes = append(r.routes, Route{
			Method:     "POST",
			Pattern:    StorageChannelFilesRoute,
			Capability: StorageChannelCapability,
			Handler:    storageChannelFilesHandler(deps, now),
		})
		r.defs = append(r.defs, CapabilityDef{
			Name:      StorageChannelCapability,
			Routes:    []RouteRef{{Method: "POST", Path: StorageChannelFilesRoute}},
			Announced: true,
		})
		announced = append(announced, StorageChannelCapability)
	}
	return announced
}

func storageAnnouncedNames(defs []CapabilityDef) []string {
	out := []string{}
	for _, def := range defs {
		if !def.Announced {
			continue
		}
		switch def.Name {
		case StorageDiskCapability, StorageUserFilesCapability, StorageChannelCapability:
			out = append(out, def.Name)
		}
	}
	return out
}

// storageClaimCheck mirrors the Bun route gate: a peer that arrived
// with an explicit capability list must claim this route's
// capability; local/unclaimed requests skip the check (house
// pattern, voice_transcription.go).
func storageClaimCheck(req Request, capability string) error {
	if req.Peer.Capabilities != nil && !hasPeerCapability(req, capability) {
		return errUnsupported(storageUnsupportedText)
	}
	return nil
}

// diskSpaceAt is storage-usage.ts diskSpace over syscall.Statfs:
// free = bavail*bsize, total = blocks*bsize, each null when the
// product overflows int64 (Bun safeBytes) or the stat fails.
func diskSpaceAt(path string) (free, total *int64) {
	if path == "" {
		return nil, nil
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return nil, nil
	}
	return safeStatBytes(uint64(stat.Bavail), uint64(stat.Bsize)),
		safeStatBytes(uint64(stat.Blocks), uint64(stat.Bsize))
}

func safeStatBytes(blocks, blockSize uint64) *int64 {
	if blockSize == 0 {
		value := int64(0)
		return &value
	}
	if blocks > uint64(math.MaxInt64)/blockSize {
		return nil
	}
	value := int64(blocks * blockSize)
	return &value
}

// storageDiskHandler serves POST /v1/storage/disk {} ->
// {freeBytes, totalBytes}.
func storageDiskHandler(dataRoot string) Handler {
	return func(_ context.Context, req Request) (Result, error) {
		if err := storageClaimCheck(req, StorageDiskCapability); err != nil {
			return Result{}, err
		}
		if err := decodeEmptyBody(req.Body); err != nil {
			return Result{}, err
		}
		free, total := diskSpaceAt(dataRoot)
		return Result{Status: http.StatusOK, Body: map[string]any{
			"freeBytes":  free,
			"totalBytes": total,
		}}, nil
	}
}

// storageUserFilesHandler serves POST /v1/storage/user-files {} ->
// {freeBytes, totalBytes, userBytes} (Bun diskUse).
func storageUserFilesHandler(dataRoot string, measurer *userFilesMeasurer) Handler {
	return func(_ context.Context, req Request) (Result, error) {
		if err := storageClaimCheck(req, StorageUserFilesCapability); err != nil {
			return Result{}, err
		}
		if err := decodeEmptyBody(req.Body); err != nil {
			return Result{}, err
		}
		free, total := diskSpaceAt(dataRoot)
		return Result{Status: http.StatusOK, Body: map[string]any{
			"freeBytes":  free,
			"totalBytes": total,
			"userBytes":  measurer.Read(),
		}}, nil
	}
}

// ---------------------------------------------------------------------
// userBytes (backend/user-files-bytes.ts): the server user's file
// total. Bun shells to `du -s -x -c -B1` over home + /tmp + /var/tmp
// restricted to the data root's device, refuses entirely when
// docker markers exist, caches 10 minutes, and answers the last
// value while a remeasure runs. The Go measurer walks the same root
// set with lstat sizes (apparent bytes where du reports allocated
// blocks — a deliberate, recorded divergence: apparent size is what
// the storage scanner's own file rows report, and it keeps the
// walker dependency-free), dedupes hard links like du, caps the
// walk at 100k entries (the storage scanner's STORAGE_WALK_ENTRY_
// LIMIT) answering null past the cap, and caches the last answer
// (null included) for the same 10 minutes. Forget mirrors Bun's
// epoch bump after a storage delete/clear.
// ---------------------------------------------------------------------

const userFilesMeasureInterval = 10 * time.Minute

var dockerMarkersDefault = []string{"/var/lib/docker", "/run/docker.sock", "/var/run/docker.sock"}

type userFilesMeasurer struct {
	dataRoot      string
	home          string
	tempRoots     []string
	dockerMarkers []string
	entryLimit    int
	ttl           time.Duration
	now           func() time.Time

	mu        sync.Mutex
	lastValue *int64 // nil = last measurement was null (cached too)
	hasLast   bool
	lastAt    time.Time
}

func newUserFilesMeasurer(dataRoot, home string, now func() time.Time) *userFilesMeasurer {
	if now == nil {
		now = time.Now
	}
	return &userFilesMeasurer{
		dataRoot:      dataRoot,
		home:          home,
		tempRoots:     []string{"/tmp", "/var/tmp"},
		dockerMarkers: append([]string{}, dockerMarkersDefault...),
		entryLimit:    100_000,
		ttl:           userFilesMeasureInterval,
		now:           now,
	}
}

// Read returns the cached measurement while fresh (null answers
// cache too, like Bun's #last), else remeasures.
func (m *userFilesMeasurer) Read() *int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if m.hasLast && now.Sub(m.lastAt) < m.ttl {
		if m.lastValue == nil {
			return nil
		}
		value := *m.lastValue
		return &value
	}
	measured := m.measure()
	m.lastAt = now
	m.hasLast = true
	m.lastValue = measured
	if measured == nil {
		return nil
	}
	value := *measured
	return &value
}

// Forget drops the cached measurement (Bun forget/epoch).
func (m *userFilesMeasurer) Forget() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hasLast = false
	m.lastValue = nil
}

var errUserFilesWalkLimit = errors.New("teamapi: user-files walk over the entry limit")

func (m *userFilesMeasurer) measure() *int64 {
	for _, marker := range m.dockerMarkers {
		if _, err := os.Stat(marker); err == nil {
			return nil
		}
	}
	dataDev, ok := deviceOfPath(m.dataRoot)
	if !ok {
		return nil
	}
	home := m.home
	if home == "" {
		resolved, err := os.UserHomeDir()
		if err != nil {
			resolved = ""
		}
		home = resolved
	}
	candidates := append([]string{home}, m.tempRoots...)
	roots := make([]string, 0, len(candidates))
	seenRoots := make(map[string]bool)
	for _, candidate := range candidates {
		if candidate == "" || seenRoots[candidate] {
			continue
		}
		seenRoots[candidate] = true
		info, err := os.Stat(candidate)
		if err != nil || !info.IsDir() {
			continue
		}
		dev, ok := deviceOfInfo(info)
		if ok && dev == dataDev {
			roots = append(roots, candidate)
		}
	}
	if len(roots) == 0 {
		return nil
	}
	entries := 0
	var total int64
	seenLinks := make(map[[2]uint64]bool)
	walked := false
	for _, root := range roots {
		rootWalked := true
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				if path == root {
					rootWalked = false
				}
				return nil
			}
			entries++
			if entries > m.entryLimit {
				return errUserFilesWalkLimit
			}
			if !entry.Type().IsRegular() {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return nil
			}
			if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink > 1 {
				key := [2]uint64{uint64(stat.Dev), stat.Ino}
				if seenLinks[key] {
					return nil
				}
				seenLinks[key] = true
			}
			if info.Size() > math.MaxInt64-total {
				return errUserFilesWalkLimit
			}
			total += info.Size()
			return nil
		})
		if errors.Is(err, errUserFilesWalkLimit) {
			return nil
		}
		if rootWalked {
			walked = true
		}
	}
	if !walked {
		return nil
	}
	return &total
}

func deviceOfPath(path string) (uint64, bool) {
	if path == "" {
		return 0, false
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	return deviceOfInfo(info)
}

func deviceOfInfo(info os.FileInfo) (uint64, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(stat.Dev), true
}

// ---------------------------------------------------------------------
// Channel files (route-storage.ts channel scope over the Bun
// storage scan): rows are the stored attachments the channel's
// messages reference, filtered by hidden authors, largest first.
// ---------------------------------------------------------------------

func storageChannelFilesHandler(deps StorageExtrasDeps, now func() time.Time) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := storageClaimCheck(req, StorageChannelCapability); err != nil {
			return Result{}, err
		}
		raw, err := decodeTurnBody(req.Body, []string{"channelId"}, []string{"force"})
		if err != nil {
			return Result{}, err
		}
		channelID, err := decodeChannelIdentifier(raw["channelId"], "channelId")
		if err != nil {
			return Result{}, err
		}
		if encoded, present := raw["force"]; present {
			var force bool
			if json.Unmarshal(encoded, &force) != nil {
				return Result{}, errInvalid("force must be a boolean")
			}
			// Accepted for contract parity; the Go producer has no
			// scan cache for force to bypass.
		}
		channel, found, err := deps.Channels.Get(ctx, channelID)
		if err != nil {
			return Result{}, err
		}
		if !found || !channelVisibleTo(req, channel) {
			return Result{}, ErrChannelNotFound
		}
		scannedAt := storageTimestamp(now())
		refs, err := scanChannelAttachmentRefs(ctx, deps.Channels, channelID, req.HiddenAgents)
		if err != nil {
			return Result{}, err
		}
		rows := make([]map[string]any, 0, len(refs))
		for _, ref := range refs {
			if ref.hidden {
				continue
			}
			row, ok := channelFileRow(deps.Files, ref.attachmentID, ref.messageID, scannedAt)
			if ok {
				rows = append(rows, row)
			}
		}
		sort.SliceStable(rows, func(i, j int) bool {
			return channelFileSize(rows[i]) > channelFileSize(rows[j])
		})
		truncated := len(rows) > storageChannelFileLimit
		if truncated {
			rows = rows[:storageChannelFileLimit]
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"channelId": channelID,
			"scannedAt": scannedAt,
			"files":     rows,
			"truncated": truncated,
		}}, nil
	}
}

type channelAttachmentRef struct {
	attachmentID string
	messageID    string
	hidden       bool
}

// scanChannelAttachmentRefs pages the whole channel history
// (500-message pages) collecting the first referencing message per
// attachment id, mirroring the Bun scanner's dedupe (first placement
// wins). Messages by hidden agents are recorded with hidden=true so
// their files filter out, exactly like route-storage's
// hiddenMessages filter.
func scanChannelAttachmentRefs(ctx context.Context, store *ChannelStore, channelID string, hidden map[string]bool) ([]channelAttachmentRef, error) {
	seen := make(map[string]bool)
	refs := []channelAttachmentRef{}
	var before *int64
	for {
		page, err := store.Page(ctx, channelID, before, 500)
		if err != nil {
			return nil, err
		}
		for _, raw := range page.Messages {
			var entry struct {
				ID     string `json:"id"`
				Author struct {
					Kind string `json:"kind"`
					ID   string `json:"id"`
				} `json:"author"`
				Message struct {
					ID          string `json:"id"`
					Attachments []struct {
						ID string `json:"id"`
					} `json:"attachments"`
				} `json:"message"`
			}
			if json.Unmarshal(raw, &entry) != nil {
				continue
			}
			messageID := entry.Message.ID
			if messageID == "" {
				messageID = entry.ID
			}
			authorHidden := entry.Author.Kind == "agent" && hidden[entry.Author.ID]
			for _, attachment := range entry.Message.Attachments {
				if attachment.ID == "" || seen[attachment.ID] {
					continue
				}
				seen[attachment.ID] = true
				refs = append(refs, channelAttachmentRef{
					attachmentID: attachment.ID,
					messageID:    messageID,
					hidden:       authorHidden,
				})
			}
		}
		if page.OlderCursor == nil {
			break
		}
		before = page.OlderCursor
	}
	return refs, nil
}

func channelFileSize(row map[string]any) uint64 {
	size, _ := jsonNumberValue(row["size"])
	return uint64(size)
}

// channelFileRow builds one storage-channel-v1 file row from the
// attachment store (the Bun StoredFileRow shape): summary fields
// validated against the contract enums, createdAt from the file
// mtime (Bun's modifiedAt fallback) or scannedAt when the file is
// gone, status from file presence. Rows whose summary cannot be
// read are skipped (the Go store keeps summary and file together,
// unlike Bun's mailbox where a missing file still rows).
func channelFileRow(src AttachmentSource, id, messageID, scannedAt string) (map[string]any, bool) {
	summary, ok := src.Summary(id)
	if !ok {
		return nil, false
	}
	staged, hasFile := src.Attachment(id)
	name, _ := summary["name"].(string)
	sizeValue, sizeOK := jsonNumberValue(summary["size"])
	if !sizeOK || sizeValue < 0 {
		return nil, false
	}
	kind, _ := summary["kind"].(string)
	if kind != "image" && kind != "file" {
		kind = "file"
	}
	mimeType, _ := summary["mimeType"].(string)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	previewKind, _ := summary["previewKind"].(string)
	switch previewKind {
	case "image", "pdf", "text", "none":
	default:
		previewKind = "none"
	}
	var previewURL any
	if url, isString := summary["previewUrl"].(string); isString {
		previewURL = truncateUTF16(url, 2048)
	}
	createdAt := scannedAt
	status := "missing"
	if hasFile {
		status = "available"
		if info, err := os.Stat(staged.Path); err == nil {
			createdAt = storageTimestamp(info.ModTime())
		}
	}
	// Bun wireId: an over-long or empty identifier reads as null.
	var messageValue any
	if messageID != "" && utf16Len(messageID) <= 128 {
		messageValue = messageID
	}
	return map[string]any{
		"id":           id,
		"name":         truncateUTF16(name, 255),
		"size":         uint64(sizeValue),
		"kind":         kind,
		"mimeType":     truncateUTF16(mimeType, 255),
		"previewKind":  previewKind,
		"previewUrl":   previewURL,
		"source":       "attachment",
		"agentId":      nil,
		"conversation": nil,
		"messageId":    messageValue,
		"createdAt":    createdAt,
		"status":       status,
		"deletable":    true,
	}, true
}

// storageTimestamp renders a scan time in the Bun ISO shape
// (new Date().toISOString()).
func storageTimestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}
