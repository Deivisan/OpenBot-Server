package teamapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Channel extensions (lane channels2): the side-projection codecs of
// inventory §6 channels + tasks & queue that ride the existing
// channels surface instead of owning routes of their own. Every codec
// below is a Bun `withX` transformer (packages/contracts/src/
// team-protocol at pin 5221b9a222) — the host answers from the full
// source value and the projection decides what a peer that claimed
// the capability may see. This file is that projection for the Go
// host, computed from the shared SQLite store (channels/tasks/
// assignments) the Bun host writes:
//
//   - channel-attention-v1 (channel-attention-v1.ts): list summaries
//     gain threads/openTasks/lastMessage{author,status} — already
//     produced by ChannelStore.List (channels_store.go), served today
//     to every peer. This lane adds the peer gate (a peer that did
//     not claim the capability reads the Bun base summary) and the
//     read-page uiBlocks projection: stored channel messages that
//     carry an inner uiBlock (Bun-written rows) are normalized and
//     stripped of host-only facets via WithConversationUiBlocks
//     instead of passing the raw block through. Announced with the
//     channels store wired. Known gap: messages this host mints
//     carry no uiBlock (the channel producer copies turn text only,
//     channels_send.go), so blocks appear only on stored rows until
//     the ACP tool-call sink lane feeds channel messages.
//   - channel-seen-subtasks-v1 (channel-seen-subtasks-v1.ts):
//     `seenDependencies` on waiting tasks of the first read page,
//     computed exactly like Bun ChannelStore.withSeenDependencies
//     (channel-store.ts:671-690) from projection_channel_assignments.
//     The Go channel producer writes no assignments, so the field
//     appears only for assignment rows a Bun-written database
//     carries; Go-only databases read honest absence (the key stays
//     omitted, never empty). Announced with the store wired.
//   - channel-task-starts-v1 (channel-task-starts-v1.ts):
//     `startingTaskIds` on the first read page, from assignments in
//     state "starting" (channel-service.ts:2029-2046). Go dispatch
//     has no starting limbo (queued moves straight to running), so
//     on Go-written databases the list stays empty/omitted;
//     Bun-written assignment rows project faithfully. Announced
//     with the store wired.
//   - channel-task-waits-v1 / -v2 (channel-task-waits-v1.ts,
//     channel-task-waits-v2.ts): `waits` on the first read page,
//     ported from ChannelService.taskWaits (channel-service.ts:
//     2047-2115) with route-channels visibleWaits filtering
//     (route-channels.ts:254-277). Active work is the merged set of
//     live assignments (Bun rows) and this host's running tasks
//     (the Go producer's equivalent of a running assignment; the
//     table assignment wins when both exist). Reasons: agent-busy
//     (this channel, then elsewhere past the turn limit),
//     channel-full at CHANNEL_PARALLEL_LIMIT=2 (v2 adds the working
//     agent ids), agent-working (only through the AgentWorking
//     seam — no seam, no such waits), resource (v2 only; the
//     holder branch of Bun #resourceWait — the older-waiter branch
//     needs the scheduling queue places this host does not keep).
//     Both announced with the store wired; each peer gets the shape
//     it claimed (v2 when claimed, else v1).
//   - channel-picture-v1 (channel-picture-v1.ts): the icon half is
//     already stored and served (Channel.Icon/ImageURL). The image
//     half owns the binary route GET/PUT/DELETE
//     /v1/channels/image (route-channels.ts:415-445), which the
//     JSON Router cannot carry (bytes + Content-Type, no binary
//     seam for this route in the bridge). This lane ships the file
//     producer port (ChanExtChannelImages, the Bun ChannelImages
//     store: <root>/sha256(channelId)/<uuid>.<ext> plus the
//     openbot-avatar://channel/ URL) and the store verb
//     (SetChanExtChannelImage) so the coordinator's binary line has
//     a real producer to call — but the capability stays
//     UNANNOUNCED until that binary route exists.
//   - queue-hold-v1 / queue-hold-sign-in-v1 (queue-hold-v1.ts): no
//     producer. The Bun holds come from a provider lifecycle this
//     host does not have (agent-service.ts #providerRestartHold /
//     #signInHold: isReplacingCli / awaitsEndpointReload /
//     stoppedTurnBlocks / sign-in drain); queue.Runtime.SetRestart
//     exists but no production caller sets a hold, and there is no
//     sign-in hold setter. The peer gate already lives in
//     queue_hold.go (WithQueueHoldGate, wired by the daemon); this
//     lane only records the manifest entries, unannounced, until a
//     lifecycle calls SetRestart/ClearHold in production.
//   - queue-welcome-v1 (queue-welcome-v1.ts): the projection is
//     already live (welcome_naming.go, wired by WithWelcomeNaming)
//     but its producer (AgentWelcomeDriver.DeliverWelcome) has no
//     live caller — there is no agent-creation route on this host.
//     Recorded unannounced; WithAgentWelcome flips it when the
//     creation caller lands (see welcome_naming.go).
//
// Announcement rule (the task rule): a capability is announced only
// with its route served, a real producer behind it and a hermetic
// test. The first group announces exactly when deps.Channels is
// wired AND the list/read handlers it wraps are installed (call
// WithChanExt once at startup AFTER WithChannels — and, for the
// command-side picture fields, anywhere after WithChannelsSend does
// not matter: this attach touches only list/read). A peer receives
// a projection field only when it claimed the capability; a nil
// capability list (local socket, tests) passes every gate, the
// queue-hold precedent. Store failures fail open: the read keeps
// its base answer (an extras computation error is logged through
// deps.Logf when set, never a failed read).

// Channel extension capability names (pin contracts).
const (
	ChannelAttentionCapability    = "channel-attention-v1"
	ChannelPictureCapability      = "channel-picture-v1"
	ChannelSeenSubtasksCapability = "channel-seen-subtasks-v1"
	ChannelTaskStartsCapability   = "channel-task-starts-v1"
	ChannelTaskWaitsCapability    = "channel-task-waits-v1"
	ChannelTaskWaitsV2Capability  = "channel-task-waits-v2"
)

// ChannelImageRoute is the binary picture route
// (CHANNEL_PICTURE_ROUTES.image). Declared in the manifest only:
// the JSON Router has no binary seam for it yet (see the header).
const ChannelImageRoute = "/v1/channels/image"

// chanExtParallelLimit is CHANNEL_PARALLEL_LIMIT (ipc-chat-channels.ts).
const chanExtParallelLimit = 2

// chanExtWaitAgentLimit is CHANNEL_WAIT_AGENT_LIMIT (the v2
// workingAgentIds bound).
const chanExtWaitAgentLimit = 16

// chanExtFolderNameLimit is CHANNEL_WAIT_FOLDER_NAME_LIMIT.
const chanExtFolderNameLimit = 255

// ChanExtDeps is everything the channel-extension attach needs.
// Channels is the shared channel store (nil = manifest entries
// only, nothing announced, no handler wrapped). AgentWorking, when
// set, reports whether an agent currently runs a turn in the
// channel (Bun hooks.busy) — it must be cheap and non-blocking; nil
// means no agent-working waits are ever projected. ChannelTurnLimit
// mirrors Bun hooks.channelTurnLimit (default 1 when nil or <= 0):
// how many distinct channels an agent may work in before a queued
// task there reads agent-busy. Logf, when set, receives extras
// computation failures (the read itself never fails for them).
type ChanExtDeps struct {
	Channels         *ChannelStore
	AgentWorking     func(agentID, channelID string) bool
	ChannelTurnLimit func(agentID string) int
	Logf             func(format string, args ...any)
}

func (d ChanExtDeps) logf(format string, args ...any) {
	if d.Logf != nil {
		d.Logf(format, args...)
	}
}

func (d ChanExtDeps) turnLimit(agentID string) int {
	if d.ChannelTurnLimit != nil {
		if limit := d.ChannelTurnLimit(agentID); limit > 0 {
			return limit
		}
	}
	return 1
}

// WithChanExt attaches the channel-extension projections: it wraps
// the list and read handlers installed by WithChannels with the
// peer-gated side projections and announces each capability whose
// producer is complete (see the file header). The deferred modules
// (channel-picture-v1, queue-hold-v1, queue-hold-sign-in-v1,
// queue-welcome-v1) get unannounced manifest entries so the
// deferral is explicit in code, exactly like usage_credits. Call
// it once at startup after WithChannels (wrapping a handler that
// does not exist yet announces nothing). It returns the capability
// names this call announced, for the daemon to log.
func (r *Router) WithChanExt(store Store, deps ChanExtDeps) []string {
	_ = store // channel data rides deps.Channels; the Store param keeps the attach symmetric with the other With* seams.
	r.mu.Lock()
	defer r.mu.Unlock()
	readRefs := []RouteRef{{Method: "POST", Path: ChannelReadRoute}}
	r.ensureCapabilityDefLocked(ChannelAttentionCapability, []RouteRef{
		{Method: "GET", Path: ChannelListRoute},
		{Method: "POST", Path: ChannelReadRoute},
	})
	r.ensureCapabilityDefLocked(ChannelPictureCapability, []RouteRef{
		{Method: "GET", Path: ChannelImageRoute},
		{Method: "PUT", Path: ChannelImageRoute},
		{Method: "DELETE", Path: ChannelImageRoute},
	})
	r.ensureCapabilityDefLocked(ChannelSeenSubtasksCapability, readRefs)
	r.ensureCapabilityDefLocked(ChannelTaskStartsCapability, readRefs)
	r.ensureCapabilityDefLocked(ChannelTaskWaitsCapability, readRefs)
	r.ensureCapabilityDefLocked(ChannelTaskWaitsV2Capability, readRefs)
	r.ensureCapabilityDefLocked(QueueHoldCapability, nil)
	r.ensureCapabilityDefLocked(QueueHoldSignInCapability, nil)
	r.ensureCapabilityDefLocked(QueueWelcomeCapability, nil)
	if deps.Channels == nil {
		return nil
	}
	wrappedList, wrappedRead := false, false
	for i := range r.routes {
		if r.routes[i].Handler == nil {
			continue
		}
		switch r.routes[i].Pattern {
		case ChannelListRoute:
			r.routes[i].Handler = chanExtWrapList(r.routes[i].Handler)
			wrappedList = true
		case ChannelReadRoute:
			r.routes[i].Handler = chanExtWrapRead(r.routes[i].Handler, deps)
			wrappedRead = true
		}
	}
	attached := []string{}
	announce := func(name string) {
		r.setAnnouncedLocked(name)
		attached = append(attached, name)
	}
	if wrappedList && wrappedRead {
		announce(ChannelAttentionCapability)
	}
	if wrappedRead {
		announce(ChannelSeenSubtasksCapability)
		announce(ChannelTaskStartsCapability)
		announce(ChannelTaskWaitsCapability)
		announce(ChannelTaskWaitsV2Capability)
	}
	return attached
}

// --- stored assignments ----------------------------------------------------

// chanExtAssignment is the slice of a stored channel assignment
// (channel-store.ts ChannelAssignment) the projections read. Rows
// are decoded leniently: a malformed row is skipped (the Bun store
// throws on decode; a Go read must not fail over one bad row).
type chanExtAssignment struct {
	ID             string
	ChannelID      string
	TaskID         string
	AgentID        string
	State          string
	Resources      []string
	AwaitedTaskIDs []string
	ChannelName    string
}

var chanExtActiveAssignmentStates = map[string]bool{
	"starting": true,
	"running":  true,
	"queued":   true,
}

func chanExtDecodeAssignment(raw, fallbackChannelID string) (chanExtAssignment, bool) {
	var row struct {
		ID             string   `json:"id"`
		ChannelID      string   `json:"channelId"`
		TaskID         string   `json:"taskId"`
		AgentID        string   `json:"agentId"`
		State          string   `json:"state"`
		Resources      []string `json:"resources"`
		AwaitedTaskIDs []string `json:"awaitedTaskIds"`
	}
	if err := json.Unmarshal([]byte(raw), &row); err != nil {
		return chanExtAssignment{}, false
	}
	if row.ID == "" || row.TaskID == "" || row.AgentID == "" || row.State == "" {
		return chanExtAssignment{}, false
	}
	channelID := row.ChannelID
	if channelID == "" {
		channelID = fallbackChannelID
	}
	if channelID == "" {
		return chanExtAssignment{}, false
	}
	resources := row.Resources
	if resources == nil {
		resources = []string{"host"} // Bun decodeAssignment default.
	}
	awaited := row.AwaitedTaskIDs
	if awaited == nil {
		awaited = []string{}
	}
	return chanExtAssignment{
		ID: row.ID, ChannelID: channelID, TaskID: row.TaskID,
		AgentID: row.AgentID, State: row.State,
		Resources: resources, AwaitedTaskIDs: awaited,
	}, true
}

// ChanExtAssignments returns every stored assignment of the channel
// in insertion (rowid) order — the order Bun's withSeenDependencies
// and taskWaits walk. A database without the assignments table
// reads as no assignments.
func (s *ChannelStore) ChanExtAssignments(ctx context.Context, channelID string) ([]chanExtAssignment, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	if !s.tableExists(ctx, "projection_channel_assignments") {
		return nil, nil
	}
	rows, err := s.db.Query(ctx,
		"SELECT assignment_json FROM projection_channel_assignments WHERE channel_id = ? ORDER BY rowid",
		channelID)
	if err != nil {
		return nil, err
	}
	out := make([]chanExtAssignment, 0, len(rows))
	for _, row := range rows {
		if assignment, ok := chanExtDecodeAssignment(rowString(row, "assignment_json"), channelID); ok {
			out = append(out, assignment)
		}
	}
	return out, nil
}

// chanExtAgentWork returns the agent's active work across channels:
// live assignment rows (archived channels excluded, the Bun
// agentWork join) merged with this host's running tasks that have
// no assignment row (a table assignment for the task always wins).
func (s *ChannelStore) chanExtAgentWork(ctx context.Context, agentID string) ([]chanExtAssignment, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	out := []chanExtAssignment{}
	assigned := map[string]bool{}
	if s.tableExists(ctx, "projection_channel_assignments") {
		rows, err := s.db.Query(ctx, `
			SELECT a.assignment_json AS assignment_json, c.channel_json AS channel_json
			  FROM projection_channel_assignments AS a
			  JOIN projection_channels AS c ON c.channel_id = a.channel_id
			 WHERE json_extract(a.assignment_json, '$.agentId') = ?
			 ORDER BY a.rowid`, agentID)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			assignment, ok := chanExtDecodeAssignment(rowString(row, "assignment_json"), "")
			if !ok {
				continue
			}
			assigned[assignment.TaskID] = true
			if !chanExtActiveAssignmentStates[assignment.State] {
				continue
			}
			var channel struct {
				Name     string `json:"name"`
				Archived bool   `json:"archived"`
			}
			if err := json.Unmarshal([]byte(rowString(row, "channel_json")), &channel); err != nil || channel.Archived {
				continue
			}
			assignment.ChannelName = channel.Name
			out = append(out, assignment)
		}
	}
	// This host's running tasks (no assignment lifecycle): the
	// running task is the active assignment.
	rows, err := s.db.Query(ctx, `
		SELECT channel_id, task_json FROM projection_channel_tasks
		 WHERE json_extract(task_json, '$.ownerAgentId') = ?
		   AND json_extract(task_json, '$.state') = 'running'
		 ORDER BY rowid`, agentID)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		task, err := decodeStoredChannelTask(rowString(row, "task_json"))
		if err != nil || task.OwnerAgentID == nil || assigned[task.ID] {
			continue
		}
		channelID := rowString(row, "channel_id")
		channel, found, err := s.Get(ctx, channelID)
		if err != nil {
			return nil, err
		}
		if !found || channel.Archived {
			continue
		}
		out = append(out, chanExtAssignment{
			ChannelID: channelID, TaskID: task.ID, AgentID: agentID,
			State: "running", Resources: task.Resources, ChannelName: channel.Name,
		})
	}
	return out, nil
}

// chanExtAllActiveAssignments is the merged active-assignment set
// of every channel (#scheduling): live assignment rows plus this
// host's running tasks without a row.
func (s *ChannelStore) chanExtAllActiveAssignments(ctx context.Context) ([]chanExtAssignment, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	out := []chanExtAssignment{}
	assigned := map[string]bool{}
	if s.tableExists(ctx, "projection_channel_assignments") {
		rows, err := s.db.Query(ctx,
			"SELECT assignment_json FROM projection_channel_assignments ORDER BY rowid")
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			assignment, ok := chanExtDecodeAssignment(rowString(row, "assignment_json"), "")
			if !ok {
				continue
			}
			assigned[assignment.TaskID] = true
			if chanExtActiveAssignmentStates[assignment.State] {
				out = append(out, assignment)
			}
		}
	}
	rows, err := s.db.Query(ctx, `
		SELECT channel_id, task_json FROM projection_channel_tasks
		 WHERE json_extract(task_json, '$.state') = 'running'
		 ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		task, err := decodeStoredChannelTask(rowString(row, "task_json"))
		if err != nil || task.OwnerAgentID == nil || assigned[task.ID] {
			continue
		}
		out = append(out, chanExtAssignment{
			ChannelID: rowString(row, "channel_id"), TaskID: task.ID, AgentID: *task.OwnerAgentID,
			State: "running", Resources: task.Resources,
		})
	}
	return out, nil
}

// chanExtActiveThisChannel merges the channel's live assignments
// with synthesized running-task work (same table-wins rule).
func chanExtActiveThisChannel(tasks []ChannelTask, assignments []chanExtAssignment, channelID string) []chanExtAssignment {
	out := []chanExtAssignment{}
	held := map[string]bool{}
	for _, assignment := range assignments {
		held[assignment.TaskID] = true
		if chanExtActiveAssignmentStates[assignment.State] {
			out = append(out, assignment)
		}
	}
	for _, task := range tasks {
		if task.State != ChannelTaskRunning || task.OwnerAgentID == nil || held[task.ID] {
			continue
		}
		out = append(out, chanExtAssignment{
			ChannelID: channelID, TaskID: task.ID, AgentID: *task.OwnerAgentID,
			State: "running", Resources: task.Resources,
		})
	}
	return out
}

// --- pure projections --------------------------------------------------------

// chanExtIsReplyTask ports isReplyTask (channel-replies.ts): only
// reply tasks settle on "failed".
func chanExtIsReplyTask(task *ChannelTask) bool {
	return task.ParentTaskID != nil &&
		strings.HasPrefix(task.RequestMessageID, "channel-reply-") &&
		len(task.SourceMessageIDs) > 0 &&
		task.SourceMessageIDs[0] == task.RequestMessageID
}

// chanExtSettled ports settled(): completed, or failed for a reply.
func chanExtSettled(task *ChannelTask) bool {
	return task.State == ChannelTaskCompleted ||
		(task.State == ChannelTaskFailed && chanExtIsReplyTask(task))
}

func chanExtStoppedState(state string) bool {
	return state == ChannelTaskPaused || state == ChannelTaskFailed || state == ChannelTaskCancelled
}

// chanExtSeenDependencies ports ChannelStore.withSeenDependencies:
// for a waiting task, the dependencies an assignment of that task
// awaited after the dependency's own assignment had started (last
// assignment wins per pair, Bun Map semantics). Only contract-valid
// lists (<=100 unique identifiers, each inside dependencies) are
// returned; anything else is omitted, the key never set invalid.
func chanExtSeenDependencies(tasks []ChannelTask, assignments []chanExtAssignment) map[string][]string {
	out := map[string][]string{}
	hasWaiting := false
	for i := range tasks {
		if tasks[i].State == ChannelTaskWaiting {
			hasWaiting = true
			break
		}
	}
	if !hasWaiting {
		return out
	}
	started := map[string]int{}
	readAt := map[string]map[string]int{}
	for order, assignment := range assignments {
		started[assignment.TaskID] = order
		read := readAt[assignment.TaskID]
		if read == nil {
			read = map[string]int{}
			readAt[assignment.TaskID] = read
		}
		for _, id := range assignment.AwaitedTaskIDs {
			read[id] = order
		}
	}
	for i := range tasks {
		task := &tasks[i]
		if task.State != ChannelTaskWaiting {
			continue
		}
		seen := []string{}
		for _, id := range task.Dependencies {
			at, ok := readAt[task.ID][id]
			if !ok {
				continue
			}
			start, startedOK := started[id]
			if !startedOK {
				start = -1
			}
			if start < at {
				seen = append(seen, id)
			}
		}
		if len(seen) > 0 && chanExtSeenValid(seen, task.Dependencies) {
			out[task.ID] = seen
		}
	}
	return out
}

func chanExtSeenValid(seen, dependencies []string) bool {
	if len(seen) > 100 {
		return false
	}
	inDeps := make(map[string]bool, len(dependencies))
	for _, id := range dependencies {
		inDeps[id] = true
	}
	uniq := map[string]bool{}
	for _, id := range seen {
		if id == "" || utf16Len(id) > 128 || uniq[id] || !inDeps[id] {
			return false
		}
		uniq[id] = true
	}
	return true
}

// chanExtTaskStarts ports ChannelService.startingTaskIds over the
// stored assignments (state "starting" only; see the header for
// why Go-written rows never contribute).
func chanExtTaskStarts(tasks []ChannelTask, assignments []chanExtAssignment) []string {
	starting := map[string]bool{}
	for _, assignment := range assignments {
		if assignment.State == "starting" {
			starting[assignment.TaskID] = true
		}
	}
	stoppedRoots := map[string]bool{}
	for i := range tasks {
		if chanExtStoppedState(tasks[i].State) {
			stoppedRoots[tasks[i].ID] = true
		}
	}
	out := []string{}
	for i := range tasks {
		task := &tasks[i]
		if task.State == ChannelTaskQueued && task.OwnerAgentID != nil && *task.OwnerAgentID != "" &&
			starting[task.ID] && !stoppedRoots[task.RootTaskID] {
			out = append(out, task.ID)
		}
	}
	return out
}

// chanExtWait is one computed wait before peer visibility rules
// (route-channels visibleWaits) pick the wire shape.
type chanExtWait struct {
	TaskID          string
	AgentID         string
	Reason          string
	ChannelID       string
	ChannelName     string
	WorkingAgentIDs []string
	Resource        string
	FolderName      string
	HolderAgentID   string
}

func chanExtReserves(resource string) bool {
	return resource == "browser" || strings.HasPrefix(resource, "workspace:")
}

// chanExtConflictingResource ports conflictingResource: the first
// reserving left resource an active right resource equals or
// path-overlaps (workspace: prefixes nest on '/').
func chanExtConflictingResource(left, right []string) (string, bool) {
	for _, resource := range left {
		if !chanExtReserves(resource) {
			continue
		}
		for _, other := range right {
			if resource == other {
				return resource, true
			}
			if strings.HasPrefix(resource, "workspace:") && strings.HasPrefix(other, "workspace:") &&
				(strings.HasPrefix(resource, other+"/") || strings.HasPrefix(other, resource+"/")) {
				return resource, true
			}
		}
	}
	return "", false
}

// chanExtResourceWait ports the holder branch of #resourceWait: a
// reserving resource of the queued task conflicts with an active
// assignment's resources (#scheduling walks every channel, so the
// holder may live in another channel).
func chanExtResourceWait(task *ChannelTask, active []chanExtAssignment) (chanExtWait, bool) {
	holding := chanExtAssignment{}
	found := false
	for _, assignment := range active {
		if _, conflict := chanExtConflictingResource(task.Resources, assignment.Resources); conflict {
			holding = assignment
			found = true
			break
		}
	}
	if !found {
		return chanExtWait{}, false
	}
	conflict, _ := chanExtConflictingResource(task.Resources, holding.Resources)
	wait := chanExtWait{TaskID: task.ID, AgentID: *task.OwnerAgentID, Reason: "resource"}
	if holding.AgentID != *task.OwnerAgentID {
		wait.HolderAgentID = holding.AgentID
	}
	if conflict == "browser" {
		wait.Resource = "browser"
		return wait, true
	}
	path := strings.TrimPrefix(conflict, "workspace:")
	name := path
	if cut := strings.LastIndex(path, "/"); cut >= 0 && cut+1 < len(path) {
		name = path[cut+1:]
	}
	wait.Resource = "folder"
	wait.FolderName = truncateUTF16(name, chanExtFolderNameLimit)
	return wait, wait.FolderName != ""
}

// chanExtWaits ports ChannelService.taskWaits (minus the usageLimit
// hook, which has no Go producer — treated as never limited, and
// minus the older-waiter resource branch; see the header). The
// elseWhere loader and this-channel name ride along as data so the
// projection stays testable without a database.
func chanExtWaits(
	allTasks []ChannelTask,
	channelID, channelName string,
	active []chanExtAssignment,
	agentWork func(agentID string) ([]chanExtAssignment, error),
	allActive func() ([]chanExtAssignment, error),
	deps ChanExtDeps,
) ([]chanExtWait, error) {
	workCache := map[string][]chanExtAssignment{}
	var scheduling []chanExtAssignment
	schedulingLoaded := false
	byID := make(map[string]*ChannelTask, len(allTasks))
	for i := range allTasks {
		byID[allTasks[i].ID] = &allTasks[i]
	}
	settled := func(id string) bool {
		dependency := byID[id]
		return dependency != nil && chanExtSettled(dependency)
	}
	out := []chanExtWait{}
	for i := range allTasks {
		task := &allTasks[i]
		if task.State != ChannelTaskQueued || task.OwnerAgentID == nil || *task.OwnerAgentID == "" {
			continue
		}
		agentID := *task.OwnerAgentID
		if root := byID[task.RootTaskID]; root != nil && chanExtStoppedState(root.State) {
			continue
		}
		assigned := false
		for _, assignment := range active {
			if assignment.TaskID == task.ID {
				assigned = true
				break
			}
		}
		if assigned {
			continue
		}
		blocked := false
		for _, id := range task.Dependencies {
			if !settled(id) {
				blocked = true
				break
			}
		}
		if blocked {
			continue
		}
		busyHere := false
		for _, assignment := range active {
			if assignment.AgentID == agentID {
				busyHere = true
				break
			}
		}
		if busyHere {
			out = append(out, chanExtWait{
				TaskID: task.ID, AgentID: agentID, Reason: "agent-busy",
				ChannelID: channelID, ChannelName: channelName,
			})
			continue
		}
		work, cached := workCache[agentID]
		if !cached {
			var err error
			work, err = agentWork(agentID)
			if err != nil {
				return nil, err
			}
			workCache[agentID] = work
		}
		elsewhere := []chanExtAssignment{}
		distinct := map[string]bool{}
		for _, item := range work {
			if item.ChannelID == channelID {
				continue
			}
			elsewhere = append(elsewhere, item)
			distinct[item.ChannelID] = true
		}
		if len(elsewhere) > 0 && len(distinct) >= deps.turnLimit(agentID) {
			busyIn := elsewhere[0]
			out = append(out, chanExtWait{
				TaskID: task.ID, AgentID: agentID, Reason: "agent-busy",
				ChannelID: busyIn.ChannelID, ChannelName: busyIn.ChannelName,
			})
			continue
		}
		if len(active) >= chanExtParallelLimit {
			working := []string{}
			seenAgent := map[string]bool{}
			for _, assignment := range active {
				if !seenAgent[assignment.AgentID] {
					seenAgent[assignment.AgentID] = true
					working = append(working, assignment.AgentID)
				}
			}
			out = append(out, chanExtWait{
				TaskID: task.ID, AgentID: agentID, Reason: "channel-full",
				WorkingAgentIDs: working,
			})
			continue
		}
		if deps.AgentWorking != nil && deps.AgentWorking(agentID, channelID) {
			out = append(out, chanExtWait{
				TaskID: task.ID, AgentID: agentID, Reason: "agent-working",
			})
			continue
		}
		hasResource := false
		for _, resource := range task.Resources {
			if chanExtReserves(resource) {
				hasResource = true
				break
			}
		}
		if !hasResource {
			continue
		}
		if !schedulingLoaded {
			var err error
			scheduling, err = allActive()
			if err != nil {
				return nil, err
			}
			schedulingLoaded = true
		}
		if wait, ok := chanExtResourceWait(task, scheduling); ok {
			out = append(out, wait)
		}
	}
	return out, nil
}

// chanExtIdentifierValid is the contract identifier bound (1..128
// UTF-16 units) every wait field must satisfy before it leaves.
func chanExtIdentifierValid(value string) bool {
	return value != "" && utf16Len(value) <= 128
}

// chanExtVisibleWaits applies route-channels visibleWaits and
// renders each surviving wait in the shape the peer claimed (v2
// when blockers, else v1), dropping anything the codec would
// reject. channelMembers resolves a wait's channel for the
// agent-busy visibility check (members, found).
func chanExtVisibleWaits(
	waits []chanExtWait,
	hidden map[string]bool,
	channelHidden map[string]bool,
	blockers bool,
	agentWorking bool,
	channelMembers func(channelID string) ([]ChannelMember, bool),
) []map[string]any {
	out := []map[string]any{}
	for _, wait := range waits {
		if hidden[wait.AgentID] {
			continue
		}
		var wire map[string]any
		switch wait.Reason {
		case "agent-working":
			if !agentWorking {
				continue
			}
			wire = map[string]any{"taskId": wait.TaskID, "agentId": wait.AgentID, "reason": "agent-working"}
		case "agent-busy":
			members, found := channelMembers(wait.ChannelID)
			if found && seesChannelMembers(members, channelHidden) {
				wire = map[string]any{
					"taskId": wait.TaskID, "agentId": wait.AgentID, "reason": "agent-busy",
					"channelId": wait.ChannelID, "channelName": wait.ChannelName,
				}
			} else if agentWorking {
				wire = map[string]any{"taskId": wait.TaskID, "agentId": wait.AgentID, "reason": "agent-working"}
			} else {
				continue
			}
		case "channel-full":
			wire = map[string]any{"taskId": wait.TaskID, "agentId": wait.AgentID, "reason": "channel-full"}
			if blockers {
				working := []string{}
				for _, id := range wait.WorkingAgentIDs {
					if !hidden[id] {
						working = append(working, id)
					}
				}
				if len(working) > 0 {
					wire["workingAgentIds"] = working
				}
			}
		case "resource":
			if !blockers {
				continue // the v1 codec has no resource reason.
			}
			wire = map[string]any{
				"taskId": wait.TaskID, "agentId": wait.AgentID, "reason": "resource",
				"resource": wait.Resource,
			}
			if wait.Resource == "folder" {
				wire["folderName"] = wait.FolderName
			}
			if wait.HolderAgentID != "" && !hidden[wait.HolderAgentID] {
				wire["holderAgentId"] = wait.HolderAgentID
			}
		default:
			continue
		}
		if chanExtWaitWireValid(wire) {
			out = append(out, wire)
		}
	}
	return out
}

func chanExtWaitWireValid(wire map[string]any) bool {
	taskID, _ := wire["taskId"].(string)
	agentID, _ := wire["agentId"].(string)
	if !chanExtIdentifierValid(taskID) || !chanExtIdentifierValid(agentID) {
		return false
	}
	switch wire["reason"] {
	case "agent-busy":
		channelID, _ := wire["channelId"].(string)
		name, _ := wire["channelName"].(string)
		return chanExtIdentifierValid(channelID) && name != "" && utf16Len(name) <= 80
	case "channel-full":
		if working, present := wire["workingAgentIds"]; present {
			ids, ok := working.([]string)
			if !ok || len(ids) > chanExtWaitAgentLimit {
				return false
			}
			for _, id := range ids {
				if !chanExtIdentifierValid(id) {
					return false
				}
			}
		}
		return true
	case "resource":
		switch wire["resource"] {
		case "browser":
			// holderAgentId is optional and validated below.
		case "folder":
			name, _ := wire["folderName"].(string)
			if name == "" || utf16Len(name) > chanExtFolderNameLimit {
				return false
			}
		default:
			return false
		}
		if holder, present := wire["holderAgentId"]; present {
			id, ok := holder.(string)
			if !ok || !chanExtIdentifierValid(id) {
				return false
			}
		}
		return true
	case "agent-working":
		return true
	}
	return false
}

// --- read extras assembly ----------------------------------------------------

// chanExtExtras is the computed first-page side data of one read.
type chanExtExtras struct {
	seen     map[string][]string
	starting []string
	waits    []chanExtWait
}

// ChanExtReadExtras computes the seen/starts/waits side data of a
// channel's first read page from the store (see the header for the
// merged assignment/task model). It is the producer behind the
// read wrap; exported so the coordinator's tests and any future
// sync surface can reuse the same computation.
func (s *ChannelStore) ChanExtReadExtras(ctx context.Context, channelID string, deps ChanExtDeps) (chanExtExtras, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return chanExtExtras{}, err
	}
	tasks, err := s.ListChannelTasks(ctx, channelID)
	if err != nil {
		return chanExtExtras{}, err
	}
	assignments, err := s.ChanExtAssignments(ctx, channelID)
	if err != nil {
		return chanExtExtras{}, err
	}
	active := chanExtActiveThisChannel(tasks, assignments, channelID)
	channelName := ""
	if channel, found, err := s.Get(ctx, channelID); err == nil && found {
		channelName = channel.Name
	}
	waits, err := chanExtWaits(tasks, channelID, channelName, active, func(agentID string) ([]chanExtAssignment, error) {
		return s.chanExtAgentWork(ctx, agentID)
	}, func() ([]chanExtAssignment, error) {
		return s.chanExtAllActiveAssignments(ctx)
	}, deps)
	if err != nil {
		return chanExtExtras{}, err
	}
	return chanExtExtras{
		seen:     chanExtSeenDependencies(tasks, assignments),
		starting: chanExtTaskStarts(tasks, assignments),
		waits:    waits,
	}, nil
}

// --- handler wraps -----------------------------------------------------------

// chanExtWrapList gates the attention fields of the list summaries
// by peer claim: a peer that did not claim channel-attention-v1
// reads the Bun base summary (no threads/openTasks, preview without
// author/status). A nil capability list passes (local precedent).
func chanExtWrapList(inner Handler) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		res, err := inner(ctx, req)
		if err != nil || res.Status >= 400 {
			return res, err
		}
		if queueHoldPeerHas(req.Peer, ChannelAttentionCapability) {
			return res, nil
		}
		encoded, err := json.Marshal(res.Body)
		if err != nil {
			return res, nil
		}
		var summaries []map[string]any
		if err := json.Unmarshal(encoded, &summaries); err != nil {
			return res, nil
		}
		for _, summary := range summaries {
			delete(summary, "threads")
			delete(summary, "openTasks")
			if preview, ok := summary["lastMessage"].(map[string]any); ok {
				delete(preview, "author")
				delete(preview, "status")
			}
		}
		res.Body = summaries
		return res, nil
	}
}

// chanExtReadRequestInfo extracts the channel id and first-page
// flag (no beforeSequence) from a read request body without
// validating it — the inner handler owns validation and errors;
// the wrap only decides whether projections apply.
func chanExtReadRequestInfo(req Request) (string, bool) {
	if len(req.Body) == 0 {
		return "", false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(req.Body, &raw); err != nil {
		return "", false
	}
	var channelID string
	if err := json.Unmarshal(raw["channelId"], &channelID); err != nil || channelID == "" {
		return "", false
	}
	_, hasBefore := raw["beforeSequence"]
	return channelID, !hasBefore
}

func chanExtDecodeRawMaps(raws []json.RawMessage) ([]map[string]any, bool) {
	out := make([]map[string]any, len(raws))
	for i, raw := range raws {
		var one map[string]any
		if err := json.Unmarshal(raw, &one); err != nil || one == nil {
			return nil, false
		}
		out[i] = one
	}
	return out, true
}

func chanExtEncodeRawMaps(maps []map[string]any) ([]json.RawMessage, bool) {
	out := make([]json.RawMessage, len(maps))
	for i, one := range maps {
		encoded, err := json.Marshal(one)
		if err != nil {
			return nil, false
		}
		out[i] = encoded
	}
	return out, true
}

// chanExtWrapRead applies the first-page side projections
// (seenDependencies, waits, startingTaskIds) and the attention
// uiBlocks projection to one read answer, each gated by the
// peer's claimed capabilities (Bun sending mode). Fail-open: any
// computation problem leaves the base answer in place.
func chanExtWrapRead(inner Handler, deps ChanExtDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		res, err := inner(ctx, req)
		if err != nil || res.Status >= 400 {
			return res, err
		}
		if deps.Channels == nil {
			return res, nil
		}
		body, ok := res.Body.(map[string]any)
		if !ok {
			return res, nil
		}
		channelID, firstPage := chanExtReadRequestInfo(req)
		if channelID == "" {
			return res, nil
		}
		peer := req.Peer
		seenClaim := queueHoldPeerHas(peer, ChannelSeenSubtasksCapability)
		startsClaim := queueHoldPeerHas(peer, ChannelTaskStartsCapability)
		waitsV1 := queueHoldPeerHas(peer, ChannelTaskWaitsCapability)
		waitsV2 := queueHoldPeerHas(peer, ChannelTaskWaitsV2Capability)
		attentionClaim := queueHoldPeerHas(peer, ChannelAttentionCapability)

		tasksRaw, tasksIsRaw := body["tasks"].([]json.RawMessage)
		var taskMaps []map[string]any
		if tasksIsRaw {
			if maps, decoded := chanExtDecodeRawMaps(tasksRaw); decoded {
				taskMaps = maps
			}
		}

		// First-page extras, computed once when any claimed
		// projection needs them.
		var extras chanExtExtras
		extrasErr := error(nil)
		if firstPage && taskMaps != nil && (seenClaim || startsClaim || waitsV1 || waitsV2) {
			extras, extrasErr = deps.Channels.ChanExtReadExtras(ctx, channelID, deps)
			if extrasErr != nil {
				deps.logf("channels: ext extras channel=%s: %v", channelID, extrasErr)
			}
		}

		if taskMaps != nil {
			changed := false
			pageTaskIDs := map[string]bool{}
			for _, taskMap := range taskMaps {
				if id, isString := taskMap["id"].(string); isString {
					pageTaskIDs[id] = true
				}
				if !seenClaim {
					if _, present := taskMap["seenDependencies"]; present {
						delete(taskMap, "seenDependencies")
						changed = true
					}
					continue
				}
				if extrasErr != nil || !firstPage {
					continue
				}
				id, _ := taskMap["id"].(string)
				if seen, hit := extras.seen[id]; hit {
					taskMap["seenDependencies"] = seen
					changed = true
				}
			}
			if changed {
				if encoded, ok := chanExtEncodeRawMaps(taskMaps); ok {
					body["tasks"] = encoded
					tasksRaw = encoded
				}
			}
			if extrasErr == nil && firstPage {
				if waitsV1 || waitsV2 {
					delete(body, "waits")
					channelHidden := req.HiddenAgents
					if channelPrivileged(req) {
						channelHidden = nil
					}
					visible := chanExtVisibleWaits(extras.waits, req.HiddenAgents, channelHidden, waitsV2, startsClaim,
						func(id string) ([]ChannelMember, bool) {
							channel, found, err := deps.Channels.Get(ctx, id)
							if err != nil || !found {
								return nil, false
							}
							return channel.Members, true
						})
					kept := []map[string]any{}
					for _, wire := range visible {
						if id, _ := wire["taskId"].(string); pageTaskIDs[id] {
							kept = append(kept, wire)
						}
					}
					if len(kept) > 0 {
						body["waits"] = kept
					}
				}
				if startsClaim {
					delete(body, "startingTaskIds")
					ownerByID := map[string]string{}
					for _, taskMap := range taskMaps {
						id, _ := taskMap["id"].(string)
						owner, _ := taskMap["ownerAgentId"].(string)
						ownerByID[id] = owner
					}
					kept := []string{}
					for _, id := range extras.starting {
						if pageTaskIDs[id] && !req.HiddenAgents[ownerByID[id]] {
							kept = append(kept, id)
						}
					}
					if len(kept) > 0 {
						body["startingTaskIds"] = kept
					}
				}
			}
		}

		if messagesRaw, isRaw := body["messages"].([]json.RawMessage); isRaw {
			if messages, decoded := chanExtDecodeRawMaps(messagesRaw); decoded {
				if attentionClaim {
					body["messages"] = chanExtAttentionMessages(deps, messages)
				} else {
					// Bun sending mode: the base projection
					// carries no uiBlock at all — strip the
					// stored key so a host-only block never
					// leaves for a peer that did not claim
					// channel-attention-v1.
					stripped := false
					for _, message := range messages {
						if inner, ok := message["message"].(map[string]any); ok {
							if _, present := inner["uiBlock"]; present {
								delete(inner, "uiBlock")
								stripped = true
							}
						}
					}
					if stripped {
						if encoded, ok := chanExtEncodeRawMaps(messages); ok {
							body["messages"] = encoded
						}
					}
				}
			}
		}
		return res, nil
	}
}

// chanExtAttentionMessages projects uiBlocks onto the inner
// messages of one read page (Bun withPageUiBlocks over
// withConversationUiBlocks): the source is the page itself, so a
// stored block is normalized and stripped of host-only facets
// (vault/location/health/autoAnswer ride their own capabilities,
// not this lane). A malformed stored block leaves the page
// untouched (dropping never fails the read, the queue-hold
// precedent) instead of failing the request like the Bun throw.
func chanExtAttentionMessages(deps ChanExtDeps, messages []map[string]any) []json.RawMessage {
	inners := make([]any, len(messages))
	for i, message := range messages {
		inners[i] = message["message"]
	}
	page := map[string]any{"messages": inners}
	projected, err := WithConversationUiBlocks(page, page)
	if err != nil {
		deps.logf("channels: ext uiBlocks: %v", err)
		encoded, ok := chanExtEncodeRawMaps(messages)
		if !ok {
			return nil
		}
		return encoded
	}
	record, ok := projected.(map[string]any)
	if !ok {
		encoded, ok := chanExtEncodeRawMaps(messages)
		if !ok {
			return nil
		}
		return encoded
	}
	projectedInners, ok := record["messages"].([]any)
	if !ok || len(projectedInners) != len(messages) {
		encoded, ok := chanExtEncodeRawMaps(messages)
		if !ok {
			return nil
		}
		return encoded
	}
	for i := range messages {
		messages[i]["message"] = projectedInners[i]
	}
	encoded, ok := chanExtEncodeRawMaps(messages)
	if !ok {
		return nil
	}
	return encoded
}

// --- channel picture file store ------------------------------------------------

// ChanExtAvatarStoredBytes is AVATAR_IMAGE_LIMITS.storedBytes
// (input-limits.ts): the stored-bytes ceiling of a channel image.
const ChanExtAvatarStoredBytes = 512 * 1024

var chanExtAvatarMimeTypes = map[string]string{
	"image/png":  "png",
	"image/jpeg": "jpg",
	"image/webp": "webp",
}

func chanExtValidAvatarMime(mimeType string) bool {
	_, ok := chanExtAvatarMimeTypes[mimeType]
	return ok
}

// chanExtValidAvatarImage ports isValidAvatarImage: size ceiling
// plus the magic-byte signature of the declared type.
func chanExtValidAvatarImage(mimeType string, data []byte) bool {
	if len(data) == 0 || len(data) > ChanExtAvatarStoredBytes {
		return false
	}
	has := func(prefix []byte, offset int) bool {
		if len(data) < offset+len(prefix) {
			return false
		}
		for i, b := range prefix {
			if data[offset+i] != b {
				return false
			}
		}
		return true
	}
	switch mimeType {
	case "image/png":
		return has([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}, 0)
	case "image/jpeg":
		return has([]byte{0xff, 0xd8, 0xff}, 0)
	case "image/webp":
		return has([]byte{0x52, 0x49, 0x46, 0x46}, 0) && has([]byte{0x57, 0x45, 0x42, 0x50}, 8)
	}
	return false
}

func chanExtIsUUIDv4(value string) bool {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return false
	}
	if value[14] != '4' {
		return false
	}
	switch value[19] {
	case '8', '9', 'a', 'b', 'A', 'B':
	default:
		return false
	}
	for i, c := range value {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		isHex := c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
		if !isHex {
			return false
		}
	}
	return true
}

// ChanExtChannelImages is the channel-picture file store (Bun
// ChannelImages): files live under <Root>/sha256(channelId)/
// <version>.<ext> with mode 0700 directories and atomic writes, and
// the channel row carries the openbot-avatar://channel/ URL. It has
// no route yet — the coordinator's binary line (bridge REF for
// /v1/channels/image) calls WriteChanExt/ResolveChanExt and flips
// the channel-picture-v1 announcement when the route lands.
type ChanExtChannelImages struct {
	Root string
}

// NewChanExtChannelImages builds the store over its root directory
// (Bun: <userData>/avatars/channels).
func NewChanExtChannelImages(root string) *ChanExtChannelImages {
	return &ChanExtChannelImages{Root: root}
}

func (s *ChanExtChannelImages) chanExtDirectory(channelID string) string {
	sum := sha256.Sum256([]byte(channelID))
	return filepath.Join(s.Root, hex.EncodeToString(sum[:]))
}

// WriteChanExt validates and stores one image, returning the file
// path and its openbot-avatar URL (Bun ChannelImages.write).
func (s *ChanExtChannelImages) WriteChanExt(ctx context.Context, channelID, mimeType string, data []byte) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if !chanExtValidAvatarMime(mimeType) || !chanExtValidAvatarImage(mimeType, data) {
		return "", "", fmt.Errorf("chan-ext: invalid channel image")
	}
	extension := chanExtAvatarMimeTypes[mimeType]
	version := newUUID()
	dir := s.chanExtDirectory(channelID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", fmt.Errorf("chan-ext: channel image dir: %w", err)
	}
	path := filepath.Join(dir, version+"."+extension)
	tmp, err := os.OpenFile(path+".tmp-"+newUUID(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", "", fmt.Errorf("chan-ext: channel image temp: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", "", fmt.Errorf("chan-ext: channel image write: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", "", fmt.Errorf("chan-ext: channel image sync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", "", fmt.Errorf("chan-ext: channel image close: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return "", "", fmt.Errorf("chan-ext: channel image rename: %w", err)
	}
	if dirFile, err := os.Open(dir); err == nil {
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}
	imageURL := "openbot-avatar://channel/" + url.PathEscape(channelID) +
		"?v=" + version + "&type=" + mimeType
	return path, imageURL, nil
}

// ResolveChanExt maps a stored imageUrl back to its file (Bun
// ChannelImages.resolve + parseChannelImageUrl): scheme, host,
// channel id, uuidv4 version and avatar mime must all check out.
func (s *ChanExtChannelImages) ResolveChanExt(channelID, imageURL string) (path, mimeType, version string, ok bool) {
	parsed, err := url.Parse(imageURL)
	if err != nil || parsed.Scheme != "openbot-avatar" || parsed.Host != "channel" {
		return "", "", "", false
	}
	segments := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(segments) == 0 || segments[0] == "" {
		return "", "", "", false
	}
	id, err := url.PathUnescape(segments[0])
	if err != nil || id != channelID {
		return "", "", "", false
	}
	version = parsed.Query().Get("v")
	mimeType = parsed.Query().Get("type")
	if !chanExtIsUUIDv4(version) || !chanExtValidAvatarMime(mimeType) {
		return "", "", "", false
	}
	extension := chanExtAvatarMimeTypes[mimeType]
	return filepath.Join(s.chanExtDirectory(channelID), version+"."+extension), mimeType, version, true
}

// RemoveChanExt deletes one stored image file (a missing file is
// not an error, Bun remove semantics).
func (s *ChanExtChannelImages) RemoveChanExt(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("chan-ext: remove channel image: %w", err)
	}
	return nil
}

// RemoveAllChanExt deletes every stored image of the channel.
func (s *ChanExtChannelImages) RemoveAllChanExt(channelID string) error {
	if err := os.RemoveAll(s.chanExtDirectory(channelID)); err != nil {
		return fmt.Errorf("chan-ext: remove channel images: %w", err)
	}
	return nil
}

// SetChanExtChannelImage points the stored channel at a picture
// URL (nil clears it) and bumps the revision — the store verb
// behind Bun channels.setImage; the binary route that calls it
// with WriteChanExt is the coordinator's bridge line. Unknown
// channels answer ErrChannelNotFound.
func (s *ChannelStore) SetChanExtChannelImage(ctx context.Context, channelID string, imageURL *string) (*Channel, error) {
	channel, found, err := s.Get(ctx, channelID)
	if err != nil || !found {
		return nil, errOrChannelNotFound(found, err)
	}
	channel.ImageURL = imageURL
	channel.Revision++
	encoded, err := json.Marshal(channel)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.Exec(ctx,
		"UPDATE projection_channels SET channel_json = ? WHERE channel_id = ?",
		string(encoded), channelID); err != nil {
		return nil, err
	}
	return channel, nil
}
