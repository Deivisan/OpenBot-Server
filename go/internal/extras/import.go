package extras

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Agent import limits, mirroring agent-import-v1.ts and
// ipc-agent-import.ts.
const (
	AgentImportMaxKey       = 64
	AgentImportMaxName      = 80
	AgentImportMaxMessage   = 500
	AgentImportMaxWarnings  = 200
	AgentImportMaxAgents    = 500
	AgentImportMaxChannels  = 100
	AgentImportMaxFiles     = 200000
	AgentImportMaxUpload    = 100 * 1024 * 1024
	AgentImportManifestFile = "openbot-import.json"
	AgentImportFormat       = "openbot-agent-import"
	AgentImportVersion      = 1
)

var agentImportKeyPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)

// ValidAgentImportKey reports whether a key is a valid import key.
func ValidAgentImportKey(key string) bool {
	return len(key) > 0 && len(key) <= AgentImportMaxKey && agentImportKeyPattern.MatchString(key)
}

// AgentImportPreviewAgent is one agent in a staged import preview.
type AgentImportPreviewAgent struct {
	Key          string `json:"key"`
	Name         string `json:"name"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	SkillCount   int    `json:"skillCount"`
	RoutineCount int    `json:"routineCount"`
	MemoryCount  int    `json:"memoryCount"`
	FileCount    int    `json:"fileCount"`
	FileBytes    int64  `json:"fileBytes"`
	NameExists   bool   `json:"nameExists"`
}

// AgentImportPreviewChannel is one channel in a staged import preview.
type AgentImportPreviewChannel struct {
	Key          string   `json:"key"`
	Name         string   `json:"name"`
	Title        string   `json:"title"`
	MemberKeys   []string `json:"memberKeys"`
	LeadKey      *string  `json:"leadKey,omitempty"`
	MemoryCount  int      `json:"memoryCount"`
	RoutineCount int      `json:"routineCount"`
}

// AgentImportPreview is a staged import preview.
type AgentImportPreview struct {
	Token      string                      `json:"token"`
	SourceApp  string                      `json:"sourceApp"`
	ExportedAt *string                     `json:"exportedAt,omitempty"`
	Agents     []AgentImportPreviewAgent   `json:"agents"`
	Channels   []AgentImportPreviewChannel `json:"channels"`
	Warnings   []string                    `json:"warnings"`
}

// AgentImportSkipped is one skipped agent or channel in an import result.
type AgentImportSkipped struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// AgentImportResult is the result of applying an import.
type AgentImportResult struct {
	Agents          []InstalledAgent     `json:"agents"`
	Skipped         []AgentImportSkipped `json:"skipped"`
	Channels        []InstalledAgent     `json:"channels"`
	SkippedChannels []AgentImportSkipped `json:"skippedChannels"`
	Warnings        []string             `json:"warnings"`
}

// importManifestAgent is one agent entry of openbot-import.json.
type importManifestAgent struct {
	Key         string            `json:"key"`
	Name        string            `json:"name"`
	Title       string            `json:"title"`
	Description string            `json:"description"`
	Avatar      *string           `json:"avatar"`
	Skills      []string          `json:"skills"`
	Files       *string           `json:"files"`
	Routines    []json.RawMessage `json:"routines"`
	Memories    []string          `json:"memories"`
}

// importManifestChannel is one channel entry of openbot-import.json.
type importManifestChannel struct {
	Key          string            `json:"key"`
	Name         string            `json:"name"`
	Title        string            `json:"title"`
	Instructions string            `json:"instructions"`
	Members      []string          `json:"members"`
	Lead         *string           `json:"lead"`
	Routines     []json.RawMessage `json:"routines"`
	Memories     []string          `json:"memories"`
}

// importManifest is the openbot-import.json document.
type importManifest struct {
	Format  string `json:"format"`
	Version int    `json:"version"`
	Source  struct {
		App        string  `json:"app"`
		ExportedAt *string `json:"exportedAt"`
	} `json:"source"`
	Agents   []importManifestAgent   `json:"agents"`
	Channels []importManifestChannel `json:"channels"`
}

// StageArchive stages an agent import from a zip archive: it reads
// openbot-import.json (at the root or under a single wrapper dir),
// validates the manifest (format "openbot-agent-import", version 1)
// and builds the preview. The archive bytes are bounded by
// AgentImportMaxUpload by the caller. This is the stage producer; the
// actual agent creation happens in ApplyAgentImport through the
// AgentCreator the coordinator wires.
func StageArchive(zipBytes []byte, nameExists func(name string) bool) (AgentImportPreview, error) {
	if len(zipBytes) > AgentImportMaxUpload {
		return AgentImportPreview{}, errInvalid("import archive is too large")
	}
	reader, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return AgentImportPreview{}, errInvalid("import archive is not a zip")
	}
	manifestBytes, ok := findManifest(reader)
	if !ok {
		return AgentImportPreview{}, errInvalid("import manifest is missing")
	}
	var manifest importManifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return AgentImportPreview{}, errInvalid("import manifest is not JSON")
	}
	if manifest.Format != AgentImportFormat {
		return AgentImportPreview{}, errInvalid("not an agent export")
	}
	if manifest.Version != AgentImportVersion {
		return AgentImportPreview{}, errInvalid("newer export version")
	}
	sourceApp := manifest.Source.App
	if sourceApp == "" || utf16Len(sourceApp) > 64 {
		sourceApp = "unknown"
	}
	var exportedAt *string
	if manifest.Source.ExportedAt != nil && *manifest.Source.ExportedAt != "" {
		exportedAt = manifest.Source.ExportedAt
	}
	if len(manifest.Agents) == 0 {
		return AgentImportPreview{}, errInvalid("import has no agents")
	}
	if len(manifest.Agents) > AgentImportMaxAgents {
		return AgentImportPreview{}, errInvalid("import has too many agents")
	}
	if len(manifest.Channels) > AgentImportMaxChannels {
		return AgentImportPreview{}, errInvalid("import has too many channels")
	}
	warnings := []string{}
	preview := AgentImportPreview{
		Token:      newUUID(),
		SourceApp:  sourceApp,
		ExportedAt: exportedAt,
		Agents:     make([]AgentImportPreviewAgent, 0, len(manifest.Agents)),
		Channels:   make([]AgentImportPreviewChannel, 0, len(manifest.Channels)),
		Warnings:   warnings,
	}
	seenKeys := make(map[string]bool)
	for _, agent := range manifest.Agents {
		if !ValidAgentImportKey(agent.Key) {
			return AgentImportPreview{}, errInvalid("invalid import agent key")
		}
		if seenKeys[agent.Key] {
			return AgentImportPreview{}, errInvalid("two agents use the same key")
		}
		seenKeys[agent.Key] = true
		if agent.Name == "" || utf16Len(agent.Name) > AgentImportMaxName {
			return AgentImportPreview{}, errInvalid("invalid import agent name")
		}
		fileCount, fileBytes := countArchiveFiles(reader, agent.Files)
		preview.Agents = append(preview.Agents, AgentImportPreviewAgent{
			Key:          agent.Key,
			Name:         agent.Name,
			Title:        agent.Title,
			Description:  agent.Description,
			SkillCount:   len(agent.Skills),
			RoutineCount: len(agent.Routines),
			MemoryCount:  len(agent.Memories),
			FileCount:    fileCount,
			FileBytes:    fileBytes,
			NameExists:   nameExists != nil && nameExists(agent.Name),
		})
	}
	seenChannelKeys := make(map[string]bool)
	for _, channel := range manifest.Channels {
		if !ValidAgentImportKey(channel.Key) {
			return AgentImportPreview{}, errInvalid("invalid import channel key")
		}
		if seenChannelKeys[channel.Key] {
			return AgentImportPreview{}, errInvalid("two channels use the same key")
		}
		seenChannelKeys[channel.Key] = true
		preview.Channels = append(preview.Channels, AgentImportPreviewChannel{
			Key:          channel.Key,
			Name:         channel.Name,
			Title:        channel.Title,
			MemberKeys:   append([]string{}, channel.Members...),
			LeadKey:      channel.Lead,
			MemoryCount:  len(channel.Memories),
			RoutineCount: len(channel.Routines),
		})
	}
	return preview, nil
}

// findManifest returns the bytes of openbot-import.json, looking at the
// zip root first and then under a single top-level wrapper directory
// (the Bun reader uses the same wrapper rule).
func findManifest(reader *zip.Reader) ([]byte, bool) {
	for _, file := range reader.File {
		if file.Name == AgentImportManifestFile {
			return readZipFile(file)
		}
	}
	// Wrapper: the first path segment, when every entry shares it.
	wrapper := ""
	for _, file := range reader.File {
		parts := strings.SplitN(file.Name, "/", 2)
		if len(parts) < 2 {
			return nil, false
		}
		if wrapper == "" {
			wrapper = parts[0]
		} else if wrapper != parts[0] {
			return nil, false
		}
	}
	if wrapper == "" {
		return nil, false
	}
	for _, file := range reader.File {
		if file.Name == wrapper+"/"+AgentImportManifestFile {
			return readZipFile(file)
		}
	}
	return nil, false
}

func readZipFile(file *zip.File) ([]byte, bool) {
	rc, err := file.Open()
	if err != nil {
		return nil, false
	}
	defer rc.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(rc); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

// countArchiveFiles counts the entries under a files directory in the
// archive (the agent's files dir, when present) and their total
// uncompressed bytes.
func countArchiveFiles(reader *zip.Reader, filesDir *string) (int, int64) {
	if filesDir == nil || *filesDir == "" {
		return 0, 0
	}
	prefix := strings.TrimSuffix(*filesDir, "/") + "/"
	count := 0
	var bytes int64
	for _, file := range reader.File {
		if strings.HasPrefix(file.Name, prefix) && !strings.HasSuffix(file.Name, "/") {
			count++
			bytes += int64(file.UncompressedSize64)
		}
	}
	return count, bytes
}

// AgentCreator creates agents and channels from a staged import. The
// coordinator supplies it from the roster; ApplyAgentImport calls it
// for every selected key.
type AgentCreator interface {
	CreateAgent(agent AgentImportPreviewAgent) (InstalledAgent, error)
	CreateChannel(channel AgentImportPreviewChannel) (InstalledAgent, error)
}

// ApplyAgentImport applies a staged import: it creates the selected
// agents and channels and reports the skipped ones. Keys not selected
// are skipped with reason "not selected"; a creation failure is
// reported as a skip with the failure message. The token must match
// the staged preview.
func ApplyAgentImport(preview AgentImportPreview, token string, keys, channelKeys []string, timezone string, creator AgentCreator) (AgentImportResult, error) {
	if token != preview.Token {
		return AgentImportResult{}, errInvalid("invalid import token")
	}
	if timezone == "" || utf16Len(timezone) > 255 {
		return AgentImportResult{}, errInvalid("invalid timezone")
	}
	if len(keys) > AgentImportMaxAgents || len(channelKeys) > AgentImportMaxChannels {
		return AgentImportResult{}, errInvalid("invalid import selection")
	}
	wantAgents := make(map[string]bool, len(keys))
	for _, key := range keys {
		if !ValidAgentImportKey(key) {
			return AgentImportResult{}, errInvalid("invalid import key")
		}
		wantAgents[key] = true
	}
	wantChannels := make(map[string]bool, len(channelKeys))
	for _, key := range channelKeys {
		if !ValidAgentImportKey(key) {
			return AgentImportResult{}, errInvalid("invalid import key")
		}
		wantChannels[key] = true
	}
	result := AgentImportResult{
		Agents:          []InstalledAgent{},
		Skipped:         []AgentImportSkipped{},
		Channels:        []InstalledAgent{},
		SkippedChannels: []AgentImportSkipped{},
		Warnings:        append([]string{}, preview.Warnings...),
	}
	for _, agent := range preview.Agents {
		if !wantAgents[agent.Key] {
			result.Skipped = append(result.Skipped, AgentImportSkipped{Key: agent.Key, Name: agent.Name, Reason: "not selected"})
			continue
		}
		created, err := creator.CreateAgent(agent)
		if err != nil {
			result.Skipped = append(result.Skipped, AgentImportSkipped{Key: agent.Key, Name: agent.Name, Reason: err.Error()})
			continue
		}
		result.Agents = append(result.Agents, created)
	}
	for _, channel := range preview.Channels {
		if !wantChannels[channel.Key] {
			result.SkippedChannels = append(result.SkippedChannels, AgentImportSkipped{Key: channel.Key, Name: channel.Name, Reason: "not selected"})
			continue
		}
		created, err := creator.CreateChannel(channel)
		if err != nil {
			result.SkippedChannels = append(result.SkippedChannels, AgentImportSkipped{Key: channel.Key, Name: channel.Name, Reason: err.Error()})
			continue
		}
		result.Channels = append(result.Channels, created)
	}
	return result, nil
}

// ---------------------------------------------------------------------------
// Hermes import
// ---------------------------------------------------------------------------

// Hermes limits, mirroring HERMES_IMPORT_LIMITS in ipc-hermes-import.ts.
const (
	HermesMaxProfiles = 64
	HermesMaxItems    = 96
	HermesMaxNames    = 64
	HermesMaxName     = 128
	HermesMaxPath     = 1024
	HermesMaxModel    = 200
)

var hermesProfileKeyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// ValidHermesProfileKey reports whether a key is a valid Hermes profile key.
func ValidHermesProfileKey(key string) bool {
	if strings.Contains(key, "--") {
		return false
	}
	return hermesProfileKeyPattern.MatchString(key)
}

// Hermes item kinds, statuses and reasons, mirroring
// HERMES_IMPORT_ITEM_KINDS / STATUSES / REASONS.
var hermesItemKinds = map[string]bool{
	"instructions": true, "memories": true, "skills": true, "skill": true,
	"builtInSkills": true, "mcpServer": true, "routines": true, "routine": true,
	"terminal": true, "gateway": true, "secrets": true, "history": true,
}

var hermesItemStatuses = map[string]bool{"ready": true, "approve": true, "skipped": true}

var hermesItemReasons = map[string]bool{
	"defaultSoul": true, "scripts": true, "unsafeFile": true, "invalidSkill": true,
	"duplicateSkill": true, "builtIn": true, "mcpOff": true, "mcpNameTaken": true,
	"routineSchedule": true, "routineScript": true, "terminalBackend": true,
	"gateway": true, "secrets": true, "history": true,
}

// HermesImportItem is one importable item of a Hermes profile.
type HermesImportItem struct {
	ID     string   `json:"id"`
	Kind   string   `json:"kind"`
	Status string   `json:"status"` // ready | approve | skipped
	Names  []string `json:"names"`
	Count  int      `json:"count"`
	Reason *string  `json:"reason,omitempty"`
}

// HermesImportProfile is one Hermes profile in a preview.
type HermesImportProfile struct {
	Key   string             `json:"key"`
	Name  string             `json:"name"`
	Path  string             `json:"path"`
	Model *string            `json:"model"`
	Agent *HermesLinkedAgent `json:"agent"`
	Items []HermesImportItem `json:"items"`
}

// HermesLinkedAgent is the agent a Hermes profile is already linked to.
type HermesLinkedAgent struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// HermesImportPreview is a staged Hermes import preview.
type HermesImportPreview struct {
	Token    string                `json:"token"`
	Home     string                `json:"home"`
	Profiles []HermesImportProfile `json:"profiles"`
}

// HermesProfileSelection is one profile of a Hermes apply request.
type HermesProfileSelection struct {
	Key   string   `json:"key"`
	Allow []string `json:"allow"`
}

// HermesApplyInput is the apply request: which items of each profile to
// allow in.
type HermesApplyInput struct {
	Token    string                   `json:"token"`
	Profiles []HermesProfileSelection `json:"profiles"`
}

// ValidateHermesItem validates one preview item.
func ValidateHermesItem(item HermesImportItem) error {
	if item.ID == "" || utf16Len(item.ID) > HermesMaxName+16 {
		return errInvalid("invalid Hermes item id")
	}
	if !hermesItemKinds[item.Kind] {
		return errInvalid("invalid Hermes item kind")
	}
	if !hermesItemStatuses[item.Status] {
		return errInvalid("invalid Hermes item status")
	}
	if len(item.Names) > HermesMaxNames {
		return errInvalid("invalid Hermes item names")
	}
	for _, name := range item.Names {
		if utf16Len(name) > HermesMaxName {
			return errInvalid("invalid Hermes item name")
		}
	}
	if item.Count < 0 {
		return errInvalid("invalid Hermes item count")
	}
	if item.Reason != nil && !hermesItemReasons[*item.Reason] {
		return errInvalid("invalid Hermes item reason")
	}
	return nil
}

// ValidateHermesPreview validates a whole preview.
func ValidateHermesPreview(preview HermesImportPreview) error {
	if preview.Token == "" {
		return errInvalid("invalid Hermes token")
	}
	if utf16Len(preview.Home) > HermesMaxPath {
		return errInvalid("invalid Hermes home")
	}
	if len(preview.Profiles) > HermesMaxProfiles {
		return errInvalid("invalid Hermes profiles")
	}
	for _, profile := range preview.Profiles {
		if !ValidHermesProfileKey(profile.Key) {
			return errInvalid("invalid Hermes profile key")
		}
		if profile.Name == "" || utf16Len(profile.Name) > HermesMaxName {
			return errInvalid("invalid Hermes profile name")
		}
		if utf16Len(profile.Path) > HermesMaxPath {
			return errInvalid("invalid Hermes profile path")
		}
		if profile.Model != nil && utf16Len(*profile.Model) > HermesMaxModel {
			return errInvalid("invalid Hermes profile model")
		}
		if len(profile.Items) > HermesMaxItems {
			return errInvalid("invalid Hermes profile items")
		}
		for _, item := range profile.Items {
			if err := ValidateHermesItem(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// HermesHome returns the Hermes home directory: HERMES_HOME when set,
// else ~/.hermes on Linux, mirroring hermesRoot in the Bun reader.
func HermesHome() string {
	if home := os.Getenv("HERMES_HOME"); strings.TrimSpace(home) != "" {
		return expandHome(strings.TrimSpace(home))
	}
	homedir, err := os.UserHomeDir()
	if err != nil || homedir == "" {
		return filepath.Join(".hermes")
	}
	return filepath.Join(homedir, ".hermes")
}

func expandHome(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		homedir, err := os.UserHomeDir()
		if err == nil && homedir != "" {
			return filepath.Join(homedir, path[1:])
		}
	}
	return path
}

// hermesProfileRoot mirrors profileRoot: when the given directory is
// <home>/profiles/<key>, the home is <home>.
func hermesProfileRoot(directory string) string {
	parent := filepath.Dir(directory)
	if filepath.Base(parent) == "profiles" {
		return filepath.Dir(parent)
	}
	return directory
}

// ReadHermesHome scans a Hermes home directory and builds the import
// preview, mirroring readHermesProfiles in the Bun reader. Profiles
// live under <home>/profiles/<key>/ with the markers config.yaml,
// SOUL.md, skills/, cron/jobs.json, memories/MEMORY.md,
// memories/USER.md, .env, auth.json and state.db.
//
// The scan is best-effort: config.yaml is read with a line scan (no
// YAML library in stdlib), memory counts count markdown entries, and
// reasons that need the roster (duplicateSkill, mcpNameTaken) are not
// produced here — the apply step reports them. Secrets, terminal
// backends, gateways and history always need approval.
func ReadHermesHome(home string) (HermesImportPreview, error) {
	root := hermesProfileRoot(home)
	profilesDir := filepath.Join(root, "profiles")
	entries, err := os.ReadDir(profilesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return HermesImportPreview{Token: newUUID(), Home: root, Profiles: []HermesImportProfile{}}, nil
		}
		return HermesImportPreview{}, err
	}
	names := []string{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if ValidHermesProfileKey(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	if len(names) > HermesMaxProfiles {
		names = names[:HermesMaxProfiles]
	}
	preview := HermesImportPreview{Token: newUUID(), Home: root, Profiles: []HermesImportProfile{}}
	for _, key := range names {
		profile, err := readHermesProfile(root, key)
		if err != nil {
			return HermesImportPreview{}, err
		}
		preview.Profiles = append(preview.Profiles, profile)
	}
	return preview, nil
}

// readHermesProfile reads one profile directory.
func readHermesProfile(root, key string) (HermesImportProfile, error) {
	dir := filepath.Join(root, "profiles", key)
	profile := HermesImportProfile{
		Key:   key,
		Name:  hermesProfileDisplayName(key),
		Path:  dir,
		Agent: nil,
		Items: []HermesImportItem{},
	}
	config := readHermesConfig(filepath.Join(dir, "config.yaml"))
	if config.model != "" {
		model := config.model
		profile.Model = &model
	}
	addItem := func(item HermesImportItem) {
		if len(profile.Items) < HermesMaxItems {
			profile.Items = append(profile.Items, item)
		}
	}
	// Instructions: SOUL.md.
	if fileExists(filepath.Join(dir, "SOUL.md")) {
		addItem(HermesImportItem{ID: "instructions", Kind: "instructions", Status: "ready", Names: []string{"SOUL.md"}, Count: 1})
	}
	// Memories: markdown entries in memories/MEMORY.md and USER.md.
	memoryNames := []string{}
	memoryCount := 0
	for _, name := range []string{"MEMORY.md", "USER.md"} {
		path := filepath.Join(dir, "memories", name)
		if !fileExists(path) {
			continue
		}
		memoryNames = append(memoryNames, name)
		memoryCount += countMarkdownEntries(path)
	}
	if memoryCount > 0 {
		addItem(HermesImportItem{ID: "memories", Kind: "memories", Status: "ready", Names: memoryNames, Count: memoryCount})
	}
	// Skills: directories under skills/ holding a SKILL.md.
	skillNames, skillWithCode := readHermesSkills(filepath.Join(dir, "skills"))
	if len(skillNames) > 0 {
		status := "ready"
		var reason *string
		if skillWithCode {
			status = "approve"
			r := "scripts"
			reason = &r
		}
		addItem(HermesImportItem{ID: "skills", Kind: "skills", Status: status, Names: skillNames, Count: len(skillNames), Reason: reason})
	}
	// Routines: cron/jobs.json entries.
	routineNames, routineScript := readHermesJobs(filepath.Join(dir, "cron", "jobs.json"))
	if len(routineNames) > 0 {
		status := "ready"
		var reason *string
		if routineScript {
			status = "approve"
			r := "routineScript"
			reason = &r
		}
		addItem(HermesImportItem{ID: "routines", Kind: "routines", Status: status, Names: routineNames, Count: len(routineNames), Reason: reason})
	}
	// MCP servers from config.yaml.
	if len(config.mcpServers) > 0 {
		addItem(HermesImportItem{ID: "mcpServer", Kind: "mcpServer", Status: "ready", Names: config.mcpServers, Count: len(config.mcpServers)})
	}
	// Terminal backend from config.yaml: always needs approval.
	if config.terminal != "" {
		r := "terminalBackend"
		addItem(HermesImportItem{ID: "terminal", Kind: "terminal", Status: "approve", Names: []string{config.terminal}, Count: 1, Reason: &r})
	}
	// Gateway from config.yaml: always needs approval.
	if config.gateway != "" {
		r := "gateway"
		addItem(HermesImportItem{ID: "gateway", Kind: "gateway", Status: "approve", Names: []string{config.gateway}, Count: 1, Reason: &r})
	}
	// Secrets: .env names + auth.json: always needs approval.
	secretNames := readEnvNames(filepath.Join(dir, ".env"))
	if fileExists(filepath.Join(dir, "auth.json")) {
		secretNames = append(secretNames, "auth.json")
	}
	if len(secretNames) > 0 {
		r := "secrets"
		addItem(HermesImportItem{ID: "secrets", Kind: "secrets", Status: "approve", Names: secretNames, Count: len(secretNames), Reason: &r})
	}
	// History: state.db: needs approval.
	if fileExists(filepath.Join(dir, "state.db")) {
		r := "history"
		addItem(HermesImportItem{ID: "history", Kind: "history", Status: "approve", Names: []string{"state.db"}, Count: 1, Reason: &r})
	}
	return profile, nil
}

// hermesProfileDisplayName turns a profile key into a display name
// (kebab-case to Title Case).
func hermesProfileDisplayName(key string) string {
	parts := strings.FieldsFunc(key, func(r rune) bool { return r == '-' || r == '_' })
	for i, part := range parts {
		if part == "" {
			continue
		}
		parts[i] = strings.ToUpper(part[:1]) + part[1:]
	}
	name := strings.Join(parts, " ")
	if name == "" {
		return key
	}
	return name
}

// hermesConfig is the handful of config.yaml fields the reader needs.
type hermesConfig struct {
	model      string
	terminal   string
	gateway    string
	mcpServers []string
}

// readHermesConfig extracts model/terminal/gateway/mcp_servers from a
// config.yaml with a line scan (no YAML library in stdlib). Only
// top-level `key: value` lines and `- name:` entries under
// `mcp_servers:` are read.
func readHermesConfig(path string) hermesConfig {
	data, err := os.ReadFile(path)
	if err != nil {
		return hermesConfig{}
	}
	config := hermesConfig{}
	inMCP := false
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		// Indented lines belong to a block; only the mcp_servers block
		// is read (its `- name:` entries).
		if line != trimmed {
			if inMCP && strings.HasPrefix(trimmed, "- ") {
				name := strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
				if idx := strings.Index(name, ":"); idx > 0 {
					name = strings.TrimSpace(name[:idx])
				}
				if name != "" {
					config.mcpServers = append(config.mcpServers, name)
				}
			}
			continue
		}
		inMCP = false
		key, value, ok := splitOptionLine(trimmed)
		if !ok {
			continue
		}
		switch key {
		case "model":
			config.model = strings.Trim(value, `"'`)
		case "terminal":
			config.terminal = strings.Trim(value, `"'`)
		case "gateway":
			config.gateway = strings.Trim(value, `"'`)
		case "mcp_servers":
			inMCP = true
		}
	}
	return config
}

// countMarkdownEntries counts markdown entries (## headings and -
// bullets) in a file, the approximation the reader uses for memory
// counts.
func countMarkdownEntries(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	count := 0
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "## ") || strings.HasPrefix(trimmed, "- ") {
			count++
		}
	}
	return count
}

// readHermesSkills lists skill directories (holding a SKILL.md) and
// reports whether any skill carries code (files besides SKILL.md).
func readHermesSkills(dir string) (names []string, withCode bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		skillDir := filepath.Join(dir, entry.Name())
		if !fileExists(filepath.Join(skillDir, "SKILL.md")) {
			continue
		}
		names = append(names, entry.Name())
		files, err := os.ReadDir(skillDir)
		if err != nil {
			continue
		}
		for _, file := range files {
			if file.Name() != "SKILL.md" {
				withCode = true
			}
		}
	}
	sort.Strings(names)
	return names, withCode
}

// readHermesJobs reads cron/jobs.json and returns the job names and
// whether any job runs a script.
func readHermesJobs(path string) (names []string, withScript bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var jobs []map[string]any
	if err := json.Unmarshal(data, &jobs); err != nil {
		// The jobs file may be an object keyed by job name.
		var byName map[string]any
		if err := json.Unmarshal(data, &byName); err != nil {
			return nil, false
		}
		for name, job := range byName {
			names = append(names, name)
			if m, ok := job.(map[string]any); ok {
				if _, has := m["script"]; has {
					withScript = true
				}
				if _, has := m["command"]; has {
					withScript = true
				}
			}
		}
		sort.Strings(names)
		return names, withScript
	}
	for _, job := range jobs {
		name, _ := job["name"].(string)
		if name == "" {
			name, _ = job["id"].(string)
		}
		if name == "" {
			continue
		}
		names = append(names, name)
		if _, has := job["script"]; has {
			withScript = true
		}
		if _, has := job["command"]; has {
			withScript = true
		}
	}
	sort.Strings(names)
	return names, withScript
}

// readEnvNames returns the variable names of a .env file.
func readEnvNames(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	names := []string{}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if idx := strings.Index(trimmed, "="); idx > 0 {
			names = append(names, strings.TrimSpace(trimmed[:idx]))
		}
	}
	return names
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// HermesCreator creates agents from a Hermes preview. The coordinator
// supplies it from the roster; ApplyHermesImport calls it for every
// selected profile.
type HermesCreator interface {
	CreateHermesAgent(profile HermesImportProfile, allowed []string) (InstalledAgent, error)
}

// ApplyHermesImport applies a staged Hermes import: it creates the
// agents for the selected profiles (only the allowed items) and
// reports the skipped ones. The token must match the staged preview.
func ApplyHermesImport(preview HermesImportPreview, input HermesApplyInput, creator HermesCreator) (AgentImportResult, error) {
	if input.Token != preview.Token {
		return AgentImportResult{}, errInvalid("invalid Hermes import token")
	}
	if len(input.Profiles) == 0 || len(input.Profiles) > HermesMaxProfiles {
		return AgentImportResult{}, errInvalid("invalid Hermes profile selection")
	}
	byKey := make(map[string]HermesImportProfile, len(preview.Profiles))
	for _, profile := range preview.Profiles {
		byKey[profile.Key] = profile
	}
	result := AgentImportResult{
		Agents:          []InstalledAgent{},
		Skipped:         []AgentImportSkipped{},
		Channels:        []InstalledAgent{},
		SkippedChannels: []AgentImportSkipped{},
		Warnings:        []string{},
	}
	seen := make(map[string]bool)
	for _, selection := range input.Profiles {
		if !ValidHermesProfileKey(selection.Key) {
			return AgentImportResult{}, errInvalid("invalid Hermes profile key")
		}
		if seen[selection.Key] {
			return AgentImportResult{}, errInvalid("invalid Hermes profile selection")
		}
		seen[selection.Key] = true
		profile, ok := byKey[selection.Key]
		if !ok {
			return AgentImportResult{}, errInvalid("unknown Hermes profile")
		}
		// The allow list may only name items of this profile.
		allowed := []string{}
		knownItems := make(map[string]bool, len(profile.Items))
		for _, item := range profile.Items {
			knownItems[item.ID] = true
		}
		for _, id := range selection.Allow {
			if !knownItems[id] {
				return AgentImportResult{}, errInvalid("unknown Hermes item")
			}
			allowed = append(allowed, id)
		}
		created, err := creator.CreateHermesAgent(profile, allowed)
		if err != nil {
			result.Skipped = append(result.Skipped, AgentImportSkipped{Key: profile.Key, Name: profile.Name, Reason: err.Error()})
			continue
		}
		result.Agents = append(result.Agents, created)
	}
	// Profiles not selected are skipped.
	for _, profile := range preview.Profiles {
		if !seen[profile.Key] {
			result.Skipped = append(result.Skipped, AgentImportSkipped{Key: profile.Key, Name: profile.Name, Reason: "not selected"})
		}
	}
	return result, nil
}
