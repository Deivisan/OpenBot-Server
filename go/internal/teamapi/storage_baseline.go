package teamapi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// Baseline storage (storage-v1.ts): POST /v1/storage/usage,
// /v1/storage/delete-file and /v1/storage/clear.
//
// The Bun host reads these from StorageUsageService (backend/
// storage-usage.ts): a filesystem scan of the agent workspaces, the
// managed attachment store, the database and the host logs, with
// per-agent and per-conversation rows plus a file list. This port
// keeps the same wire shape with the data this host owns: the
// projection tables (agents, threads, messages, attachments), the
// files store, the database files and the configured log paths.
// Files are listed by their metadata id (the uuid the phone uses);
// delete-file removes that stored file and its projection row.
// Clear only accepts the contract's clearable categories: logs and
// caches (rotated log files are removed; the active log is truncated
// so its open descriptor keeps working).
//
// Announcement: the daemon attaches this service with the SQL store,
// userData, files store and the active log path. The Router appends
// the three routes with real handlers and announces storage-v1, which
// is what unhides the phone's Storage settings screen and the Library
// entry (the app gates both on storage-v1).

// StorageBaselineCapability is the baseline storage-v1 capability.
const StorageBaselineCapability = "storage-v1"

// Storage routes (storage-v1.ts STORAGE_ROUTES).
const (
	StorageUsageRoute      = "/v1/storage/usage"
	StorageDeleteFileRoute = "/v1/storage/delete-file"
	StorageClearRoute      = "/v1/storage/clear"
)

const (
	storageWalkEntryLimit = 100_000
	storageFileListLimit  = 2_000
	storageAgentLimit     = 500
	storageThreadLimit    = 200
	storageCacheTTL       = 60 * time.Second
	storageTitleLimit     = 255
)

// StorageBaselineDeps wires the baseline storage service.
type StorageBaselineDeps struct {
	Store    *SQLStore
	UserData string
	Files    *files.Store
	// LogPath is the active host log (OPENBOT_HEADLESS_LOG). Optional.
	LogPath string
	// Now is a test seam.
	now func() time.Time
}

type storageBaseline struct {
	store    *SQLStore
	userData string
	files    *files.Store
	logPath  string
	now      func() time.Time

	mu    sync.Mutex
	cache map[string]storageCacheEntry
}

type storageCacheEntry struct {
	at   time.Time
	body map[string]any
}

// WithStorageBaseline attaches the storage-v1 routes and announces
// the capability. Call once at startup, after the files store exists.
func (r *Router) WithStorageBaseline(deps StorageBaselineDeps) []string {
	if r == nil || deps.Store == nil || deps.UserData == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == StorageBaselineCapability {
			return nil
		}
	}
	now := deps.now
	if now == nil {
		now = time.Now
	}
	svc := &storageBaseline{
		store: deps.Store, userData: deps.UserData, files: deps.Files,
		logPath: deps.LogPath, now: now, cache: map[string]storageCacheEntry{},
	}
	refs := []RouteRef{
		{Method: "POST", Path: StorageUsageRoute},
		{Method: "POST", Path: StorageDeleteFileRoute},
		{Method: "POST", Path: StorageClearRoute},
	}
	r.routes = append(r.routes,
		Route{Method: "POST", Pattern: StorageUsageRoute, Capability: StorageBaselineCapability, Handler: svc.handleUsage},
		Route{Method: "POST", Pattern: StorageDeleteFileRoute, Capability: StorageBaselineCapability, Handler: svc.handleDeleteFile, Admin: true},
		Route{Method: "POST", Pattern: StorageClearRoute, Capability: StorageBaselineCapability, Handler: svc.handleClear, Admin: true},
	)
	r.ensureCapabilityDefLocked(StorageBaselineCapability, refs)
	r.setAnnouncedLocked(StorageBaselineCapability)
	return []string{StorageBaselineCapability}
}

// --- wire shapes (storage-v1.ts) -----------------------------------------

type storageUsageInput struct {
	Scope          string `json:"scope"`
	AgentID        string `json:"agentId"`
	ConversationID string `json:"conversationId"`
	Force          bool   `json:"force"`
}

type storageBreakdownRow struct {
	Category  string `json:"category"`
	Bytes     int64  `json:"bytes"`
	Removable bool   `json:"removable"`
}

type storageAgentRow struct {
	AgentID           string `json:"agentId"`
	Bytes             int64  `json:"bytes"`
	FileCount         int    `json:"fileCount"`
	ConversationCount int    `json:"conversationCount"`
}

type storageConversationRef struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type storageFileRow struct {
	ID           string                  `json:"id"`
	Name         string                  `json:"name"`
	Size         int64                   `json:"size"`
	Kind         string                  `json:"kind"`
	MimeType     string                  `json:"mimeType"`
	PreviewKind  string                  `json:"previewKind"`
	PreviewURL   *string                 `json:"previewUrl"`
	Source       string                  `json:"source"`
	AgentID      *string                 `json:"agentId"`
	Conversation *storageConversationRef `json:"conversation"`
	MessageID    *string                 `json:"messageId"`
	CreatedAt    string                  `json:"createdAt"`
	Status       string                  `json:"status"`
	Deletable    bool                    `json:"deletable"`
}

type storageConversationRow struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	AgentID      string `json:"agentId"`
	Bytes        int64  `json:"bytes"`
	FileCount    int    `json:"fileCount"`
	MessageCount int    `json:"messageCount"`
}

// --- store reads ----------------------------------------------------------

type storageAgentSource struct {
	id        string
	workspace string
}

type storageThreadSource struct {
	id      string
	agentID string
	title   string
	bytes   int64
	count   int
}

type storageAttachmentSource struct {
	key      string // projection_attachments.attachment_id
	owner    string
	ownerID  string
	name     string
	path     string
	metadata map[string]any
	created  string
}

func (s *SQLStore) storageAgents(ctx context.Context) ([]storageAgentSource, error) {
	rows, err := s.db.Query(ctx,
		`SELECT agent_id, COALESCE(json_extract(agent_json, '$.workspacePath'), '') AS workspace
		 FROM projection_agents ORDER BY sort_order ASC, agent_id ASC LIMIT `+strconv.Itoa(storageAgentLimit))
	if err != nil {
		if isNoSuchTable(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]storageAgentSource, 0, len(rows))
	for _, row := range rows {
		id := rowString(row, "agent_id")
		if id == "" {
			continue
		}
		out = append(out, storageAgentSource{id: id, workspace: rowString(row, "workspace")})
	}
	return out, nil
}

func (s *SQLStore) storageThreads(ctx context.Context) ([]storageThreadSource, error) {
	rows, err := s.db.Query(ctx,
		`SELECT thread_id, agent_id, COALESCE(title, '') AS title,
		        COALESCE((SELECT SUM(LENGTH(message_json)) FROM projection_thread_messages m WHERE m.thread_id = t.thread_id), 0) AS bytes,
		        COALESCE((SELECT COUNT(*) FROM projection_thread_messages m WHERE m.thread_id = t.thread_id), 0) AS count
		 FROM projection_threads t ORDER BY thread_id ASC LIMIT `+strconv.Itoa(storageThreadLimit))
	if err != nil {
		if isNoSuchTable(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]storageThreadSource, 0, len(rows))
	for _, row := range rows {
		id := rowString(row, "thread_id")
		agentID := rowString(row, "agent_id")
		if id == "" || agentID == "" {
			continue
		}
		title := rowString(row, "title")
		if len(title) > storageTitleLimit {
			title = truncateUTF16(title, storageTitleLimit)
		}
		out = append(out, storageThreadSource{
			id: id, agentID: agentID, title: title,
			bytes: rowInt(row, "bytes"), count: int(rowInt(row, "count")),
		})
	}
	return out, nil
}

func (s *SQLStore) storageAttachments(ctx context.Context) ([]storageAttachmentSource, error) {
	rows, err := s.db.Query(ctx,
		`SELECT attachment_id, owner_kind, owner_id, name, path, metadata_json, created_at
		 FROM projection_attachments ORDER BY attachment_id ASC LIMIT 5000`)
	if err != nil {
		if isNoSuchTable(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]storageAttachmentSource, 0, len(rows))
	for _, row := range rows {
		key := rowString(row, "attachment_id")
		if key == "" {
			continue
		}
		var meta map[string]any
		_ = json.Unmarshal([]byte(rowString(row, "metadata_json")), &meta)
		out = append(out, storageAttachmentSource{
			key: key, owner: rowString(row, "owner_kind"), ownerID: rowString(row, "owner_id"),
			name: rowString(row, "name"), path: rowString(row, "path"), metadata: meta,
			created: rowString(row, "created_at"),
		})
	}
	return out, nil
}

// --- handlers -------------------------------------------------------------

func (s *storageBaseline) handleUsage(ctx context.Context, req Request) (Result, error) {
	var input storageUsageInput
	if len(req.Body) > 0 {
		if err := json.Unmarshal(req.Body, &input); err != nil {
			return Result{}, errInvalid("invalid storage usage request")
		}
	}
	switch input.Scope {
	case "host", "agent", "conversation":
	default:
		return Result{}, errInvalid("invalid storage scope")
	}
	if input.Scope == "agent" && input.AgentID == "" {
		return Result{}, errInvalid("agentId is required")
	}
	if input.Scope == "conversation" && input.ConversationID == "" {
		return Result{}, errInvalid("conversationId is required")
	}
	body, err := s.usage(ctx, input, req.HiddenAgents)
	if err != nil {
		return Result{}, err
	}
	return Result{Status: 200, Body: body}, nil
}

func (s *storageBaseline) usage(ctx context.Context, input storageUsageInput, hidden map[string]bool) (map[string]any, error) {
	key := input.Scope + "\x00" + input.AgentID + "\x00" + input.ConversationID
	now := s.now()
	s.mu.Lock()
	if cached, ok := s.cache[key]; ok && !input.Force && now.Sub(cached.at) < storageCacheTTL {
		s.mu.Unlock()
		return cached.body, nil
	}
	s.mu.Unlock()

	agents, err := s.store.storageAgents(ctx)
	if err != nil {
		return nil, err
	}
	threads, err := s.store.storageThreads(ctx)
	if err != nil {
		return nil, err
	}
	attachments, err := s.store.storageAttachments(ctx)
	if err != nil {
		return nil, err
	}

	// Workspace trees, once per unique path.
	workspaceBytes := map[string]int64{}
	for _, agent := range agents {
		if agent.workspace == "" {
			continue
		}
		if _, seen := workspaceBytes[agent.workspace]; seen {
			continue
		}
		workspaceBytes[agent.workspace] = measureStorageTree(agent.workspace)
	}
	var workspaces int64
	for _, bytes := range workspaceBytes {
		workspaces += bytes
	}

	threadByID := make(map[string]storageThreadSource, len(threads))
	for _, thread := range threads {
		threadByID[thread.id] = thread
	}
	agentByThread := make(map[string]string, len(threads))
	for _, thread := range threads {
		agentByThread[thread.id] = thread.agentID
	}

	var (
		files           []storageFileRow
		attachmentBytes int64
		generatedBytes  int64
		filesByThread   = map[string]int64{}
		countByThread   = map[string]int{}
		filesByAgent    = map[string]int64{}
		countByAgent    = map[string]int{}
	)
	for _, attachment := range attachments {
		size, available := storageFileSize(attachment)
		metaID, _ := attachment.metadata["id"].(string)
		if metaID == "" {
			metaID = attachment.key
		}
		threadID := storageOwnerThread(attachment.ownerID, threadByID)
		agentID := ""
		if threadID != "" {
			agentID = agentByThread[threadID]
		}
		source := "attachment"
		if attachment.owner == "generated" {
			source = "generated"
			generatedBytes += size
		} else {
			attachmentBytes += size
		}
		if threadID != "" {
			filesByThread[threadID] += size
			countByThread[threadID]++
			agentID = agentByThread[threadID]
		}
		if agentID != "" {
			filesByAgent[agentID] += size
			countByAgent[agentID]++
		}
		kind, _ := attachment.metadata["kind"].(string)
		mime, _ := attachment.metadata["mimeType"].(string)
		previewKind, _ := attachment.metadata["previewKind"].(string)
		var previewURL *string
		if raw, ok := attachment.metadata["previewUrl"].(string); ok && raw != "" {
			previewURL = &raw
		}
		status := "missing"
		if available {
			status = "available"
		}
		row := storageFileRow{
			ID: metaID, Name: attachment.name, Size: size, Kind: kind, MimeType: mime,
			PreviewKind: previewKind, PreviewURL: previewURL, Source: source,
			CreatedAt: attachment.created, Status: status, Deletable: true,
		}
		if agentID != "" {
			id := agentID
			row.AgentID = &id
		}
		if threadID != "" {
			thread := threadByID[threadID]
			row.Conversation = &storageConversationRef{ID: threadID, Title: thread.title}
		}
		files = append(files, row)
	}
	sort.SliceStable(files, func(i, j int) bool { return files[i].Size > files[j].Size })
	truncated := false
	if len(files) > storageFileListLimit {
		files = files[:storageFileListLimit]
		truncated = true
	}

	databaseBytes := storageDatabaseBytes(s.store)
	logsBytes := measureStorageTree(filepath.Join(s.userData, "logs")) + storageFileBytes(s.logPath)
	downloads := measureStorageTree(filepath.Join(s.userData, "Downloads"))
	caches := int64(0)
	for _, name := range []string{"remote-attachments", "remote-shared-files", "remote-workspace-files"} {
		caches += measureStorageTree(filepath.Join(s.userData, name))
	}
	breakdown := []storageBreakdownRow{
		{Category: "workspaces", Bytes: workspaces},
		{Category: "attachments", Bytes: attachmentBytes},
		{Category: "generated", Bytes: generatedBytes},
		{Category: "chats", Bytes: databaseBytes},
		{Category: "downloads", Bytes: downloads},
		{Category: "caches", Bytes: caches, Removable: true},
		{Category: "runtimes", Bytes: 0},
		{Category: "logs", Bytes: logsBytes, Removable: true},
	}

	// Conversation rows.
	conversations := make([]storageConversationRow, 0, len(threads))
	for _, thread := range threads {
		conversations = append(conversations, storageConversationRow{
			ID: thread.id, Title: thread.title, AgentID: thread.agentID,
			Bytes:     thread.bytes + filesByThread[thread.id],
			FileCount: countByThread[thread.id], MessageCount: thread.count,
		})
	}
	sort.SliceStable(conversations, func(i, j int) bool { return conversations[i].Bytes > conversations[j].Bytes })

	// Agent rows.
	agentRows := make([]storageAgentRow, 0, len(agents))
	for _, agent := range agents {
		chatBytes := int64(0)
		conversationCount := 0
		for _, thread := range threads {
			if thread.agentID != agent.id {
				continue
			}
			chatBytes += thread.bytes
			conversationCount++
		}
		agentRows = append(agentRows, storageAgentRow{
			AgentID:           agent.id,
			Bytes:             workspaceBytes[agent.workspace] + filesByAgent[agent.id] + chatBytes,
			FileCount:         countByAgent[agent.id],
			ConversationCount: conversationCount,
		})
	}
	sort.SliceStable(agentRows, func(i, j int) bool { return agentRows[i].Bytes > agentRows[j].Bytes })

	// Scope + hidden filtering.
	scopeAgent := input.AgentID
	scopeConversation := input.ConversationID
	if input.Scope == "conversation" {
		if thread, ok := threadByID[scopeConversation]; ok {
			scopeAgent = thread.agentID
		}
	}
	if len(hidden) > 0 {
		agentsKept := agentRows[:0]
		for _, row := range agentRows {
			if !hidden[row.AgentID] {
				agentsKept = append(agentsKept, row)
			}
		}
		agentRows = agentsKept
		conversationsKept := conversations[:0]
		for _, row := range conversations {
			if !hidden[row.AgentID] {
				conversationsKept = append(conversationsKept, row)
			}
		}
		conversations = conversationsKept
		filesKept := files[:0]
		for _, row := range files {
			if row.AgentID == nil || !hidden[*row.AgentID] {
				filesKept = append(filesKept, row)
			}
		}
		files = filesKept
	}
	if input.Scope == "agent" {
		agentRows = filterStorageAgents(agentRows, scopeAgent)
		conversations = filterStorageConversations(conversations, scopeAgent)
		files = filterStorageFiles(files, scopeAgent, "")
	} else if input.Scope == "conversation" {
		agentRows = filterStorageAgents(agentRows, scopeAgent)
		conversations = filterStorageConversations(conversations, "")
		conversations = filterStorageConversationRows(conversations, scopeConversation)
		files = filterStorageFiles(files, "", scopeConversation)
	}
	if len(conversations) > storageThreadLimit {
		conversations = conversations[:storageThreadLimit]
		truncated = true
	}

	var agentValue, conversationValue any
	if scopeAgent != "" {
		agentValue = scopeAgent
	}
	if input.Scope == "conversation" && scopeConversation != "" {
		conversationValue = scopeConversation
	}
	body := map[string]any{
		"scope":          input.Scope,
		"agentId":        agentValue,
		"conversationId": conversationValue,
		"scannedAt":      now.UTC().Format("2006-01-02T15:04:05.000Z"),
		"freeBytes":      storageFreeBytes(s.userData),
		"breakdown":      breakdown,
		"agents":         agentRows,
		"conversations":  conversations,
		"files":          files,
		"truncated":      truncated,
	}

	s.mu.Lock()
	s.cache[key] = storageCacheEntry{at: now, body: body}
	s.mu.Unlock()
	return body, nil
}

func (s *storageBaseline) handleDeleteFile(ctx context.Context, req Request) (Result, error) {
	var input struct {
		FileID string `json:"fileId"`
	}
	if err := json.Unmarshal(req.Body, &input); err != nil || input.FileID == "" {
		return Result{}, errInvalid("invalid file id")
	}
	rows, err := s.store.storageAttachments(ctx)
	if err != nil {
		return Result{}, err
	}
	for _, attachment := range rows {
		metaID, _ := attachment.metadata["id"].(string)
		if metaID != input.FileID {
			continue
		}
		if attachment.path != "" {
			_ = os.Remove(attachment.path)
		}
		if s.files != nil {
			s.files.DeleteAttachment(metaID)
		}
		if _, err := s.store.db.Exec(ctx, "DELETE FROM projection_attachments WHERE attachment_id = ?", attachment.key); err != nil {
			return Result{}, err
		}
		s.invalidate()
		return Result{Status: 200, Body: map[string]any{}}, nil
	}
	return Result{}, errNotFound("file not found")
}

func (s *storageBaseline) handleClear(ctx context.Context, req Request) (Result, error) {
	var input struct {
		Category string `json:"category"`
	}
	if err := json.Unmarshal(req.Body, &input); err != nil {
		return Result{}, errInvalid("invalid storage category")
	}
	switch input.Category {
	case "logs":
		storageClearLogs(s.userData, s.logPath)
	case "caches":
		for _, name := range []string{"remote-attachments", "remote-shared-files", "remote-workspace-files"} {
			removeChildren(filepath.Join(s.userData, name))
		}
	default:
		return Result{}, errInvalid("invalid storage category")
	}
	s.invalidate()
	return Result{Status: 200, Body: map[string]any{}}, nil
}

func (s *storageBaseline) invalidate() {
	s.mu.Lock()
	s.cache = map[string]storageCacheEntry{}
	s.mu.Unlock()
}

// --- filesystem helpers ---------------------------------------------------

// measureStorageTree sums regular-file bytes under root without
// following symlinks, stopping at the entry cap.
func measureStorageTree(root string) int64 {
	if root == "" {
		return 0
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return 0
	}
	var (
		total   int64
		entries int
	)
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		entries++
		if entries > storageWalkEntryLimit {
			return filepath.SkipAll
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

func storageFileBytes(path string) int64 {
	if path == "" {
		return 0
	}
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
		return info.Size()
	}
	return 0
}

func storageFileSize(attachment storageAttachmentSource) (int64, bool) {
	if attachment.path != "" {
		if info, err := os.Lstat(attachment.path); err == nil && info.Mode().IsRegular() {
			return info.Size(), true
		}
	}
	if raw, ok := attachment.metadata["size"]; ok {
		switch value := raw.(type) {
		case float64:
			return int64(value), false
		case int64:
			return value, false
		}
	}
	return 0, false
}

func storageOwnerThread(ownerID string, threads map[string]storageThreadSource) string {
	if ownerID == "" {
		return ""
	}
	for i := 0; i < len(ownerID); i++ {
		if ownerID[i] == ':' {
			if _, ok := threads[ownerID[:i]]; ok {
				return ownerID[:i]
			}
			return ""
		}
	}
	if _, ok := threads[ownerID]; ok {
		return ownerID
	}
	return ""
}

func storageDatabaseBytes(store *SQLStore) int64 {
	if store == nil || store.db == nil {
		return 0
	}
	total := int64(0)
	for _, path := range []string{store.db.Path, store.db.Path + "-wal", store.db.Path + "-shm"} {
		total += storageFileBytes(path)
	}
	return total
}

func storageFreeBytes(path string) *int64 {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return nil
	}
	free := int64(stat.Bavail) * int64(stat.Bsize)
	return &free
}

func storageClearLogs(userData, logPath string) {
	removeLogFiles(filepath.Join(userData, "logs"))
	if logPath != "" {
		// Truncate the active log instead of unlinking it: the host
		// still holds the descriptor, and an unlinked file would keep
		// the bytes allocated until restart.
		_ = os.Truncate(logPath, 0)
		matches, _ := filepath.Glob(logPath + ".*")
		for _, path := range matches {
			if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
				_ = os.Remove(path)
			}
		}
	}
}

func removeLogFiles(root string) {
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		name := entry.Name()
		if len(name) >= 4 && name[len(name)-4:] == ".log" ||
			len(name) > 5 && name[len(name)-5:] == ".log1" ||
			containsLogSuffix(name) {
			_ = os.Remove(path)
		}
		return nil
	})
}

func containsLogSuffix(name string) bool {
	for i := 0; i+5 <= len(name); i++ {
		if name[i:i+5] == ".log." {
			return true
		}
	}
	return false
}

func removeChildren(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		_ = os.RemoveAll(filepath.Join(dir, entry.Name()))
	}
}

func filterStorageAgents(rows []storageAgentRow, agentID string) []storageAgentRow {
	if agentID == "" {
		return rows
	}
	out := rows[:0]
	for _, row := range rows {
		if row.AgentID == agentID {
			out = append(out, row)
		}
	}
	return out
}

func filterStorageConversations(rows []storageConversationRow, agentID string) []storageConversationRow {
	if agentID == "" {
		return rows
	}
	out := rows[:0]
	for _, row := range rows {
		if row.AgentID == agentID {
			out = append(out, row)
		}
	}
	return out
}

func filterStorageConversationRows(rows []storageConversationRow, conversationID string) []storageConversationRow {
	if conversationID == "" {
		return rows
	}
	out := rows[:0]
	for _, row := range rows {
		if row.ID == conversationID {
			out = append(out, row)
		}
	}
	return out
}

func filterStorageFiles(rows []storageFileRow, agentID, conversationID string) []storageFileRow {
	out := rows[:0]
	for _, row := range rows {
		if agentID != "" && (row.AgentID == nil || *row.AgentID != agentID) {
			continue
		}
		if conversationID != "" && (row.Conversation == nil || row.Conversation.ID != conversationID) {
			continue
		}
		out = append(out, row)
	}
	return out
}
