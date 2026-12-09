// Background processes (background-processes-v1, inventory §6
// admin/host lane L3): the processes this host's agents left
// behind, and stopping them.
//
// Wire contract (team-protocol/background-processes-v1.ts):
//   - POST /v1/admin/background-processes/list {} ->
//     {processes: [{id, pid, command, startedAt, ports, agentId}]
//     capped at 200, command 500 UTF-16 units, ports 64 | null}.
//     null is the unsupported-platform answer (Bun win32).
//   - POST /v1/admin/background-processes/stop {id} -> {}.
//
// What "background" means is Bun's (src/main/background-processes.ts
// listBackgroundProcesses, the producer this lane ports): NOT every
// descendant of the host and NOT arbitrary system processes. A
// listed process is a LEFT process —
//   - same uid as the host, pid != the host's own pid, and
//   - orphaned: ppid 1, or reaped by a `systemd --user` process of
//     the same uid, and
//   - marked: its environment carries OPENBOT_AGENT_PROCESS=1
//     (AgentProcessVariable, stamped on every agent-spawned
//     process by the Bun serverEnvironment), and
//   - its tree does not contain the host pid.
//
// The reported row is the tree root: id is "<pid>:<startedAtMs>",
// command is the redacted cmdline capped at 500 UTF-16 units,
// ports are the listening TCP ports of the whole tree (sorted),
// agentId is the agent whose workspace contains the root's cwd
// (longest prefix; null when none, and null when the agent is
// hidden from the caller, the Bun route filter). Rows sort newest
// first and cap at 200 in the handler, like the Bun route.
//
// Stop (stopBackgroundProcess) is the Bun safe stop, tightened:
// the id must name a root of the left set re-derived at stop
// time; an unknown id is a silent no-op answering {} (Bun parity).
// Every signal re-reads the table first and requires the same
// pid + starttime (the root also re-proves orphanhood, uid and
// the marker), so a recycled pid is never hit; SIGTERM goes to
// the verified tree, survivors after a 3 s grace (100 ms polls)
// get SIGKILL only when pid+starttime still match. Pid 0/1 and
// the host pid are never signalled, and nothing outside the
// re-derived marked-orphan tree can ever be signalled — external
// pids are unreachable by construction. Test seams record signals
// instead of sending them; the production source is the /proc
// reader below (Linux; other platforms report unsupported, the
// Bun win32 shape).
//
// Coordinator line: the marker only reaches processes the host
// spawns if the daemon stamps it on the agent child environment
// (acp Client.Env += "OPENBOT_AGENT_PROCESS=1" where the daemon
// builds its clients), the way Bun stamps serverEnvironment on
// agent processes. Until then the list honestly answers [] for
// Go-spawned processes (processes an older Bun host marked on
// the same machine still list). Discovery, shaping and the stop
// safeguards do not depend on that wiring.
//
// Announce policy: background-processes-v1 is announced when
// WithBackgroundProcesses attaches — the /proc source (or an
// injected seam) is the complete producer for both routes and
// the tests drive it with a fake source that records signals.
//
// Admin gating mirrors Bun requireAdmin (Route.Admin).
package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Capability name and routes (background-processes-v1.ts).
const (
	BackgroundProcessesCapability = "background-processes-v1"

	BackgroundProcessesListRoute = "/v1/admin/background-processes/list"
	BackgroundProcessesStopRoute = "/v1/admin/background-processes/stop"
)

// Wire limits (background-processes-v1.ts).
const (
	BackgroundProcessesLimit        = 200
	BackgroundProcessCommandLimit   = 500
	BackgroundProcessPortsLimit     = 64
	backgroundProcessStopGrace      = 3 * time.Second
	backgroundProcessStopPoll       = 100 * time.Millisecond
	backgroundProcessTicksPerSecond = 100 // USER_HZ on Linux
)

// AgentProcessVariable is the environment marker the host stamps
// on agent-spawned processes (Bun AGENT_PROCESS_VARIABLE in
// server-memory.ts); a left process carries it as "=1".
const AgentProcessVariable = "OPENBOT_AGENT_PROCESS"

// systemdUserRe matches a user-session reaper command (Bun
// /(^|\/)systemd --user\b/).
var systemdUserRe = regexp.MustCompile(`(^|/)systemd --user\b`)

// BackgroundProcessRow is one process-table row. StartedAtMS is
// epoch milliseconds (btime + starttime ticks; 0 when the boot
// time is unreadable); StartTicks is the raw /proc starttime the
// stop path re-verifies before signalling.
type BackgroundProcessRow struct {
	PID         int
	PPID        int
	UID         int
	StartedAtMS int64
	StartTicks  uint64
	Command     string
	State       string
}

// BackgroundProcessTable is one source snapshot. Supported is
// false on non-Linux platforms (the Bun win32 unsupported shape).
type BackgroundProcessTable struct {
	Rows      []BackgroundProcessRow
	SelfPID   int
	SelfUID   int
	Supported bool
}

// BackgroundProcessSource is the process-discovery seam. Table
// snapshots the process table; Marked reports the agent marker
// in a pid's environment; Cwd reads /proc/<pid>/cwd ("" when
// unreadable); ListenPorts crosses socket inodes with the LISTEN
// rows of /proc/net/tcp{,6}; Signal sends one signal and reports
// whether it was delivered; Alive is the signal-0 probe.
type BackgroundProcessSource interface {
	Table() BackgroundProcessTable
	Marked(pid int) bool
	Cwd(pid int) string
	ListenPorts(pids []int) map[int][]int
	Signal(pid int, sig syscall.Signal) bool
	Alive(pid int) bool
}

// BackgroundAgent is one agent workspace the ownerOf attribution
// matches root cwds against (Bun BackgroundProcessAgent).
type BackgroundAgent struct {
	ID            string
	WorkspacePath string
}

// BackgroundProcessesDeps is everything the background-processes
// routes need. Source, when set, replaces the real /proc source.
// ListAgents, when set, feeds the cwd attribution (nil = agentId
// always null). RedactCommand, when set, replaces the built-in
// command redactor. The unexported fields are test seams; the
// fake source records signals, so no test ever signals a real
// process.
type BackgroundProcessesDeps struct {
	Source        BackgroundProcessSource
	ListAgents    func(ctx context.Context) ([]BackgroundAgent, error)
	RedactCommand func(string) string

	stopGrace time.Duration
	stopPoll  time.Duration
	sleep     func(time.Duration)
}

// WithBackgroundProcesses appends the background-processes routes
// and announces background-processes-v1. Call it once at startup.
// It returns the capability names it announced, for the daemon
// to log.
func (r *Router) WithBackgroundProcesses(deps BackgroundProcessesDeps) []string {
	src := deps.Source
	if src == nil {
		src = NewProcBackgroundSource()
	}
	sleep := deps.sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	grace := deps.stopGrace
	if grace <= 0 {
		grace = backgroundProcessStopGrace
	}
	poll := deps.stopPoll
	if poll <= 0 {
		poll = backgroundProcessStopPoll
	}
	svc := &backgroundProcessesService{
		deps:  deps,
		src:   src,
		sleep: sleep,
		grace: grace,
		poll:  poll,
	}
	routes := []Route{
		{Method: "POST", Pattern: BackgroundProcessesListRoute, Capability: BackgroundProcessesCapability, Handler: svc.list, Admin: true},
		{Method: "POST", Pattern: BackgroundProcessesStopRoute, Capability: BackgroundProcessesCapability, Handler: svc.stop, Admin: true},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(BackgroundProcessesCapability, routeRefsOf(routes))
	r.setAnnouncedLocked(BackgroundProcessesCapability)
	return []string{BackgroundProcessesCapability}
}

type backgroundProcessesService struct {
	deps  BackgroundProcessesDeps
	src   BackgroundProcessSource
	sleep func(time.Duration)
	grace time.Duration
	poll  time.Duration
}

type leftBackgroundProcess struct {
	root BackgroundProcessRow
	tree []BackgroundProcessRow
}

// backgroundProcessID is the wire id (Bun processId).
func backgroundProcessID(row BackgroundProcessRow) string {
	return fmt.Sprintf("%d:%d", row.PID, row.StartedAtMS)
}

// findLeftBackground derives the left set from one snapshot (see
// the file header). The second result is the supported flag.
func (s *backgroundProcessesService) findLeft() ([]leftBackgroundProcess, bool) {
	table := s.src.Table()
	if !table.Supported {
		return nil, false
	}
	children := make(map[int][]BackgroundProcessRow)
	reapers := map[int]bool{}
	for _, row := range table.Rows {
		children[row.PPID] = append(children[row.PPID], row)
		if row.UID == table.SelfUID && systemdUserRe.MatchString(row.Command) {
			reapers[row.PID] = true
		}
	}
	left := []leftBackgroundProcess{}
	for _, root := range table.Rows {
		if root.UID != table.SelfUID || root.PID == table.SelfPID || root.PID <= 1 {
			continue
		}
		if root.PPID != 1 && !reapers[root.PPID] {
			continue
		}
		if !s.src.Marked(root.PID) {
			continue
		}
		tree := []BackgroundProcessRow{root}
		inTree := map[int]bool{root.PID: true}
		containsSelf := false
		for index := 0; index < len(tree); index++ {
			for _, child := range children[tree[index].PID] {
				if inTree[child.PID] {
					continue
				}
				inTree[child.PID] = true
				if child.PID == table.SelfPID {
					containsSelf = true
				}
				tree = append(tree, child)
			}
		}
		if containsSelf {
			continue
		}
		left = append(left, leftBackgroundProcess{root: root, tree: tree})
	}
	return left, true
}

// list serves POST /v1/admin/background-processes/list {} ->
// {processes} (null when unsupported).
func (s *backgroundProcessesService) list(ctx context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	left, supported := s.findLeft()
	if !supported {
		return Result{Status: http.StatusOK, Body: map[string]any{"processes": nil}}, nil
	}
	agents, err := s.agents(ctx)
	if err != nil {
		return Result{}, err
	}
	workspaces := make([]BackgroundAgent, 0, len(agents))
	for _, agent := range agents {
		workspace := agent.WorkspacePath
		if resolved, err := filepath.EvalSymlinks(workspace); err == nil {
			workspace = resolved
		}
		workspaces = append(workspaces, BackgroundAgent{ID: agent.ID, WorkspacePath: filepath.Clean(workspace)})
	}
	allPIDs := []int{}
	for _, entry := range left {
		for _, row := range entry.tree {
			allPIDs = append(allPIDs, row.PID)
		}
	}
	listenPorts := s.src.ListenPorts(allPIDs)

	redact := s.deps.RedactCommand
	if redact == nil {
		redact = redactBackgroundCommand
	}
	type listedRow struct {
		body      map[string]any
		startedAt int64
		pid       int
	}
	listed := make([]listedRow, 0, len(left))
	for _, entry := range left {
		portSet := map[int]bool{}
		for _, row := range entry.tree {
			for _, port := range listenPorts[row.PID] {
				if port >= 1 && port <= 65535 {
					portSet[port] = true
				}
			}
		}
		ports := sortedPorts(portSet, BackgroundProcessPortsLimit)
		var agentID any
		if owner := backgroundProcessOwner(s.src.Cwd(entry.root.PID), workspaces); owner != nil {
			agentID = *owner
			if req.HiddenAgents != nil && req.HiddenAgents[*owner] {
				agentID = nil
			}
		}
		listed = append(listed, listedRow{
			startedAt: entry.root.StartedAtMS,
			pid:       entry.root.PID,
			body: map[string]any{
				"id":        backgroundProcessID(entry.root),
				"pid":       entry.root.PID,
				"command":   truncateUTF16(redact(entry.root.Command), BackgroundProcessCommandLimit),
				"startedAt": entry.root.StartedAtMS,
				"ports":     ports,
				"agentId":   agentID,
			},
		})
	}
	sort.SliceStable(listed, func(i, j int) bool {
		if listed[i].startedAt != listed[j].startedAt {
			return listed[i].startedAt > listed[j].startedAt
		}
		return listed[i].pid < listed[j].pid
	})
	if len(listed) > BackgroundProcessesLimit {
		listed = listed[:BackgroundProcessesLimit]
	}
	rows := make([]map[string]any, 0, len(listed))
	for _, entry := range listed {
		rows = append(rows, entry.body)
	}
	return Result{Status: http.StatusOK, Body: map[string]any{"processes": rows}}, nil
}

func (s *backgroundProcessesService) agents(ctx context.Context) ([]BackgroundAgent, error) {
	if s.deps.ListAgents == nil {
		return nil, nil
	}
	return s.deps.ListAgents(ctx)
}

// backgroundProcessOwner resolves the longest workspace prefix
// containing cwd (Bun ownerOf); nil when cwd is unreadable or
// outside every workspace.
func backgroundProcessOwner(cwd string, agents []BackgroundAgent) *string {
	if cwd == "" {
		return nil
	}
	cwd = filepath.Clean(cwd)
	var owner *BackgroundAgent
	for i := range agents {
		workspace := agents[i].WorkspacePath
		inside := cwd == workspace || strings.HasPrefix(cwd, workspace+string(filepath.Separator))
		if inside && (owner == nil || len(workspace) > len(owner.WorkspacePath)) {
			owner = &agents[i]
		}
	}
	if owner == nil {
		return nil
	}
	id := owner.ID
	return &id
}

func sortedPorts(set map[int]bool, limit int) []int {
	ports := make([]int, 0, len(set))
	for port := range set {
		ports = append(ports, port)
	}
	sort.Ints(ports)
	if len(ports) > limit {
		ports = ports[:limit]
	}
	return ports
}

// stop serves POST /v1/admin/background-processes/stop {id} ->
// {}. The id is the wire "<pid>:<startedAtMs>"; anything that
// does not name a currently-left root is a silent no-op.
func (s *backgroundProcessesService) stop(_ context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "id")
	if err != nil {
		return Result{}, err
	}
	id, err := decodeBackgroundStopID(raw)
	if err != nil {
		return Result{}, err
	}
	s.stopLeft(id)
	return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
}

// decodeBackgroundStopID is the Bun stringField(body, "id")
// spelling: a non-blank string of at most 128 UTF-16 units (the
// id carries a colon, so it is not an identifier).
func decodeBackgroundStopID(raw map[string]json.RawMessage) (string, error) {
	id, err := decodeRawString(raw, "id")
	if err != nil || strings.TrimSpace(id) == "" || utf16Len(id) > 128 {
		return "", errInvalid("id is required.")
	}
	return id, nil
}

// stopLeft is the safeguarded stop (see the file header).
func (s *backgroundProcessesService) stopLeft(id string) {
	left, supported := s.findLeft()
	if !supported {
		return
	}
	var found *leftBackgroundProcess
	for i := range left {
		if backgroundProcessID(left[i].root) == id {
			found = &left[i]
			break
		}
	}
	if found == nil {
		return
	}
	for _, row := range found.tree {
		if s.stillSameProcess(row, row.PID == found.root.PID) {
			s.src.Signal(row.PID, syscall.SIGTERM)
		}
	}
	for waited := time.Duration(0); waited < s.grace; waited += s.poll {
		if !s.anyAlive(found.tree) {
			return
		}
		s.sleep(s.poll)
	}
	for _, row := range found.tree {
		if s.stillSameProcess(row, row.PID == found.root.PID) {
			s.src.Signal(row.PID, syscall.SIGKILL)
		}
	}
}

// stillSameProcess re-reads the table and reports whether row's
// pid still names the same process (same starttime). For the
// root it additionally re-proves the left conditions (orphan or
// reaper parent, same uid, marker) on the fresh row.
func (s *backgroundProcessesService) stillSameProcess(row BackgroundProcessRow, isRoot bool) bool {
	table := s.src.Table()
	if !table.Supported || row.PID <= 1 || row.PID == table.SelfPID {
		return false
	}
	for _, current := range table.Rows {
		if current.PID != row.PID {
			continue
		}
		if current.StartTicks != row.StartTicks {
			return false
		}
		if !isRoot {
			return true
		}
		if current.UID != table.SelfUID || !s.src.Marked(current.PID) {
			return false
		}
		if current.PPID == 1 || s.isReaper(table, current.PPID) {
			return true
		}
		return false
	}
	return false
}

func (s *backgroundProcessesService) isReaper(table BackgroundProcessTable, pid int) bool {
	for _, row := range table.Rows {
		if row.PID == pid && row.UID == table.SelfUID && systemdUserRe.MatchString(row.Command) {
			return true
		}
	}
	return false
}

// anyAlive reports whether any tree pid still lives with its
// snapshot starttime and is not a zombie.
func (s *backgroundProcessesService) anyAlive(tree []BackgroundProcessRow) bool {
	table := s.src.Table()
	if !table.Supported {
		return false
	}
	byPID := make(map[int]BackgroundProcessRow, len(table.Rows))
	for _, row := range table.Rows {
		byPID[row.PID] = row
	}
	for _, row := range tree {
		current, ok := byPID[row.PID]
		if ok && current.StartTicks == row.StartTicks && current.State != "Z" {
			return true
		}
	}
	return false
}

// --- command redaction (subset of Bun redactText) -------------

var (
	backgroundFlagSecretRe = regexp.MustCompile(`(?i)(--(?:api[-_]?key|token|secret|password|passwd|auth(?:-token)?|access[-_]?token|client[-_]?secret)(?:=|\s+))([^\s]+)`)
	backgroundEnvSecretRe  = regexp.MustCompile(`(?i)\b([A-Za-z0-9_]*(?:TOKEN|SECRET|PASSWORD|PASSWD|API[-_]?KEY|AUTH)[A-Za-z0-9_]*)=([^\s]*)`)
	backgroundBearerRe     = regexp.MustCompile(`(?i)\bBearer\s+\S+`)
	backgroundURLUserinfo  = regexp.MustCompile(`://([^/\s:@]+):([^/\s@]+)@`)
)

// redactBackgroundCommand masks credential-shaped values in a
// command line (flag values, KEY=value assignments, Bearer
// tokens, URL userinfo). It is a conservative subset of Bun's
// redactText; a coordinator may inject the fuller redactor
// through BackgroundProcessesDeps.RedactCommand.
func redactBackgroundCommand(command string) string {
	command = backgroundBearerRe.ReplaceAllString(command, "Bearer ***")
	command = backgroundFlagSecretRe.ReplaceAllString(command, "${1}***")
	command = backgroundEnvSecretRe.ReplaceAllString(command, "${1}=***")
	command = backgroundURLUserinfo.ReplaceAllString(command, "://${1}:***@")
	return command
}

// --- real /proc source ------------------------------------------

// procBackgroundSource is the production BackgroundProcessSource
// over /proc. procRoot is a test seam (a temp tree shaped like
// /proc); production uses /proc.
type procBackgroundSource struct {
	procRoot string
}

// NewProcBackgroundSource returns the real /proc-backed source.
func NewProcBackgroundSource() BackgroundProcessSource {
	return &procBackgroundSource{procRoot: "/proc"}
}

func (s *procBackgroundSource) Table() BackgroundProcessTable {
	table := BackgroundProcessTable{
		SelfPID:   os.Getpid(),
		SelfUID:   os.Getuid(),
		Supported: runtime.GOOS == "linux",
	}
	if !table.Supported {
		return table
	}
	btime, hasBtime := uint64(0), false
	if data, err := os.ReadFile(filepath.Join(s.procRoot, "stat")); err == nil {
		btime, hasBtime = parseBootTimeText(string(data))
	}
	entries, err := os.ReadDir(s.procRoot)
	if err != nil {
		return table
	}
	pids := []int{}
	for _, entry := range entries {
		if pid, err := strconv.Atoi(entry.Name()); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	sort.Ints(pids)
	for _, pid := range pids {
		if row, ok := s.readRow(pid, btime, hasBtime); ok {
			table.Rows = append(table.Rows, row)
		}
	}
	return table
}

func (s *procBackgroundSource) readRow(pid int, btime uint64, hasBtime bool) (BackgroundProcessRow, bool) {
	statData, err := os.ReadFile(filepath.Join(s.procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return BackgroundProcessRow{}, false
	}
	state, ppid, startTicks, comm, ok := parseProcStatText(string(statData))
	if !ok {
		return BackgroundProcessRow{}, false
	}
	uid := -1
	if statusData, err := os.ReadFile(filepath.Join(s.procRoot, strconv.Itoa(pid), "status")); err == nil {
		if value, ok := parseProcStatusUID(string(statusData)); ok {
			uid = value
		}
	}
	command := comm
	if cmdline, err := os.ReadFile(filepath.Join(s.procRoot, strconv.Itoa(pid), "cmdline")); err == nil {
		if text := procCmdlineText(cmdline); text != "" {
			command = text
		}
	}
	return BackgroundProcessRow{
		PID:         pid,
		PPID:        ppid,
		UID:         uid,
		StartedAtMS: procStartedAtMS(btime, startTicks, hasBtime),
		StartTicks:  startTicks,
		Command:     command,
		State:       state,
	}, true
}

func (s *procBackgroundSource) Marked(pid int) bool {
	if pid <= 0 {
		return false
	}
	data, err := os.ReadFile(filepath.Join(s.procRoot, strconv.Itoa(pid), "environ"))
	if err != nil {
		return false
	}
	environment := string(data)
	return strings.Contains("\x00"+environment+"\x00", "\x00"+AgentProcessVariable+"=1\x00")
}

func (s *procBackgroundSource) Cwd(pid int) string {
	if pid <= 0 {
		return ""
	}
	cwd, err := os.Readlink(filepath.Join(s.procRoot, strconv.Itoa(pid), "cwd"))
	if err != nil {
		return ""
	}
	return cwd
}

func (s *procBackgroundSource) ListenPorts(pids []int) map[int][]int {
	result := map[int][]int{}
	inodePorts := map[string]int{}
	for _, name := range []string{"tcp", "tcp6"} {
		data, err := os.ReadFile(filepath.Join(s.procRoot, "net", name))
		if err != nil {
			continue
		}
		for inode, port := range parseListenPortsText(string(data)) {
			inodePorts[inode] = port
		}
	}
	if len(inodePorts) == 0 {
		return result
	}
	for _, pid := range pids {
		if pid <= 0 {
			continue
		}
		fdDir := filepath.Join(s.procRoot, strconv.Itoa(pid), "fd")
		entries, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		seen := map[int]bool{}
		for _, entry := range entries {
			target, err := os.Readlink(filepath.Join(fdDir, entry.Name()))
			if err != nil {
				continue
			}
			inode := socketInode(target)
			if inode == "" {
				continue
			}
			if port, ok := inodePorts[inode]; ok {
				seen[port] = true
			}
		}
		if len(seen) > 0 {
			result[pid] = sortedPorts(seen, BackgroundProcessPortsLimit)
		}
	}
	return result
}

func (s *procBackgroundSource) Signal(pid int, sig syscall.Signal) bool {
	if pid <= 1 {
		return false
	}
	return syscall.Kill(pid, sig) == nil
}

func (s *procBackgroundSource) Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

// --- /proc text parsers (pure; the hermetic tests feed them) ---

// parseProcStatText splits /proc/<pid>/stat after the (comm)
// field, which may contain spaces and parentheses. After the
// closing paren: [0]=state (field 3), [1]=ppid (field 4),
// [19]=starttime (field 22).
func parseProcStatText(text string) (state string, ppid int, startTicks uint64, comm string, ok bool) {
	close := strings.LastIndex(text, ")")
	open := strings.Index(text, "(")
	if close < 0 || open < 0 || open > close || close+2 > len(text) {
		return "", 0, 0, "", false
	}
	fields := strings.Fields(text[close+2:])
	if len(fields) < 20 {
		return "", 0, 0, "", false
	}
	ppidValue, err := strconv.Atoi(fields[1])
	if err != nil {
		return "", 0, 0, "", false
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return "", 0, 0, "", false
	}
	return fields[0], ppidValue, ticks, text[open+1 : close], true
}

// parseBootTimeText reads the btime line of /proc/stat.
func parseBootTimeText(text string) (uint64, bool) {
	for _, line := range strings.Split(text, "\n") {
		if rest, found := strings.CutPrefix(line, "btime "); found {
			value, err := strconv.ParseUint(strings.TrimSpace(rest), 10, 64)
			return value, err == nil
		}
	}
	return 0, false
}

// parseProcStatusUID reads the first Uid value of
// /proc/<pid>/status.
func parseProcStatusUID(text string) (int, bool) {
	for _, line := range strings.Split(text, "\n") {
		if rest, found := strings.CutPrefix(line, "Uid:"); found {
			fields := strings.Fields(rest)
			if len(fields) == 0 {
				return 0, false
			}
			value, err := strconv.Atoi(fields[0])
			return value, err == nil
		}
	}
	return 0, false
}

// procStartedAtMS is btime + starttime ticks at USER_HZ=100,
// epoch milliseconds (0 when btime is unavailable).
func procStartedAtMS(btime, ticks uint64, hasBtime bool) int64 {
	if !hasBtime {
		return 0
	}
	return int64(btime*1000 + ticks*1000/backgroundProcessTicksPerSecond)
}

// procCmdlineText renders cmdline bytes as one command line.
func procCmdlineText(data []byte) string {
	return strings.TrimRight(strings.ReplaceAll(string(data), "\x00", " "), " ")
}

// socketInode extracts the inode from a "socket:[123]" link
// target ("" for anything else).
func socketInode(target string) string {
	if !strings.HasPrefix(target, "socket:[") || !strings.HasSuffix(target, "]") {
		return ""
	}
	return target[len("socket:[") : len(target)-1]
}

// parseListenPortsText maps socket inode -> local port for the
// LISTEN (st 0A) rows of one /proc/net/tcp{,6} table. Columns:
// sl local rem st ... uid timeout inode (inode at index 9).
func parseListenPortsText(text string) map[string]int {
	ports := map[string]int{}
	for index, line := range strings.Split(text, "\n") {
		if index == 0 {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 10 || fields[3] != "0A" {
			continue
		}
		at := strings.LastIndex(fields[1], ":")
		if at < 0 {
			continue
		}
		hexPort := fields[1][at+1:]
		value, err := strconv.ParseUint(hexPort, 16, 32)
		if err != nil || value < 1 || value > 65535 {
			continue
		}
		ports[fields[9]] = int(value)
	}
	return ports
}
