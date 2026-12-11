package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// sync-v1 producers (teamSyncCollections + teamSyncPageMetas +
// teamSyncLogs in the Bun host): each collection/log below reads the
// same Go store its HTTP route reads, with the same visibility rules
// (hidden agents dropped, capability gates where Bun gates), so the
// sync snapshot and the HTTP answer describe the same state.
//
// Registered (only when their store is attached — an unregistered
// name answers sync-unavailable, the same wire result Bun gets from a
// null read):
//
//   - agents.v1 (Store.ListAgents; readKeys by id)
//   - hidden-agents.v1 (HiddenAgentStore snapshot, cap-gated)
//   - sidebar-pins.v1 (extras PinsStore.GetVisible, cap-gated)
//   - sidebar-layout.v1 (extras Service.VisibleLayout)
//   - notification-levels.v1 (AgentNotificationLevelsStore, cap-gated)
//   - conversation-reads.v1 (Store read state of each visible
//     agent's current thread; readKeys by agent id)
//   - routines.v1 scoped (RoutinesRecurringStore, once-kind rows
//     filtered like the HTTP list)
//   - workflows.v1 (WorkflowStore.List, hidden-filtered, cap-gated)
//   - channels.v1 (ChannelStore.List, cap-gated)
//   - conversation-meta.v1 scoped (ThreadMeta + a paged message
//     count; the Go store has no COUNT seam — see below)
//   - channel-meta.v1 scoped (ChannelStore.Page minus messages)
//   - agent-messages.v1 log (latest/older over ListMessages;
//     changes from a Bun migration 0071 journal when present)
//   - channel-messages.v1 log (latest/older over ChannelStore.Page;
//     since always resets, same reason)
//
// NOT registered, precisely because their producer does not exist in
// this host yet (subscribing answers sync-unavailable):
//
//   - crm-customers.v1: there is no CRM store in the Go host
//     (crm-v1 itself is MISSING in the inventory); nothing to read.
//   - queue.v1: there is no queue snapshot producer (the
//     agent-thread-queue routes are unserved and no
//     queueResponse/listQueue equivalent exists); the deliveries
//     mirror table alone does not shape a QueueSnapshot.
//
// Divergences from the Bun producers, all deliberate and bounded:
//
//   - Sidebar pins: Bun also filters folder pins by the viewer's
//     claimed capabilities (peerSidebarPins); the Go HTTP read does
//     not, so neither does this producer.
//   - Sidebar layout: Bun re-encodes the snapshot through the
//     folders/legacy read routes per capability; the value here is
//     the extras VisibleLayout snapshot (hidden-filtered), the same
//     shape both Go read paths answer.
//   - Agent messages: Bun fits oversize rows by cutting text
//     (fittedMessage at 3/4 of rowBytes) and carries queue positions
//     in the cursor suffix; the Go projection already caps text at
//     50k chars and there is no queue-position producer, so rows go
//     out as projected and an over-rowBytes row fails the
//     subscription through the hub guard instead of being cut.
//   - Conversation meta messageCount is counted by paging
//     ListMessagesFrom (1000-row pages): O(messages) per read.
//     Bun reads it from page info. A Store COUNT seam would fix
//     this; until then the cost is documented here.

// SyncHubDeps is everything the default sync producers need. Every
// field is optional: a nil store simply leaves its collections
// unregistered (sync-unavailable). Store is the agents/threads
// projection store; Hidden the user-hidden store; Extras the
// pins/layout service; NotificationLevels the levels store;
// Workflows the workflow store; Routines the recurring routines
// store; Channels the channel store. OnError receives
// producer/validation failures (the daemon logs them).
type SyncHubDeps struct {
	Store              Store
	Hidden             HiddenAgentStore
	Extras             *extras.Service
	NotificationLevels *AgentNotificationLevelsStore
	Workflows          *WorkflowStore
	Routines           RoutinesRecurringStore
	Channels           *ChannelStore
	OnError            func(err error, collection string)
}

// syncProducers builds the registered producer sets for deps.
func syncProducers(deps SyncHubDeps) ([]SyncCollectionProducer, []SyncLogProducer) {
	collections := []SyncCollectionProducer{}
	if deps.Store != nil {
		collections = append(collections,
			&agentsSyncCollection{store: deps.Store},
			&conversationReadsSyncCollection{store: deps.Store},
			&conversationMetaSyncCollection{store: deps.Store},
		)
	}
	if deps.Hidden != nil {
		collections = append(collections, &hiddenAgentsSyncCollection{hidden: deps.Hidden})
	}
	if deps.Extras != nil && deps.Extras.Pins != nil {
		collections = append(collections, &sidebarPinsSyncCollection{extras: deps.Extras})
	}
	if deps.Extras != nil && deps.Extras.Layout != nil {
		collections = append(collections, &sidebarLayoutSyncCollection{extras: deps.Extras})
	}
	if deps.NotificationLevels != nil {
		collections = append(collections, &notificationLevelsSyncCollection{levels: deps.NotificationLevels})
	}
	if deps.Routines != nil && deps.Store != nil {
		collections = append(collections, &routinesSyncCollection{store: deps.Store, routines: deps.Routines})
	}
	if deps.Workflows != nil {
		collections = append(collections, &workflowsSyncCollection{workflows: deps.Workflows})
	}
	if deps.Channels != nil {
		collections = append(collections,
			&channelsSyncCollection{channels: deps.Channels},
			&channelMetaSyncCollection{channels: deps.Channels},
		)
	}
	logs := []SyncLogProducer{}
	if deps.Store != nil {
		logs = append(logs, &agentMessagesSyncLog{store: deps.Store})
	}
	if deps.Channels != nil {
		logs = append(logs, &channelMessagesSyncLog{channels: deps.Channels})
	}
	return collections, logs
}

// NewSyncHubFromDeps builds the hub with the default producers for
// deps (see WithSync for the router-attached form).
func NewSyncHubFromDeps(deps SyncHubDeps) *SyncHub {
	collections, logs := syncProducers(deps)
	return NewSyncHub(collections, logs, deps.OnError)
}

// WithSync builds the hub from deps, ensures the (unannounced)
// sync-v1 manifest entry exists so the guard keeps checking it, and
// returns the hub for the daemon to wire into the remote transport.
//
// The capability deliberately stays UNANNOUNCED here: the Go remote
// glue does not yet decode event-control frames off the events
// channel, and announcing sync-v1 without that transport makes the
// app's sync client wait on a host that never answers. Coordinator
// lines to go live (all outside this lane's new files):
//
//  1. internal/remote: on the events channel, decode
//     `{version:2,type:"event-control",control}` frames (post-auth),
//     run DecodeSyncClientMessage, require the peer claimed sync-v1,
//     feed hub.Handle and write each returned frame back as an event
//     payload; OpenClient/SetViewer on auth and scope changes,
//     CloseClient on disconnect.
//  2. Mutation sites (daemon/bridge hooks): hub.Changed /
//     hub.ChangedLog / hub.ChangedAll after agents, reads, routines,
//     workflows, channels, pins, layout, levels or hidden changes —
//     exactly where the equivalent `*-changed` events fire today.
//  3. Flip the announcement: one setAnnouncedLocked(SyncCapability)
//     line gated on the transport being attached (mirroring the Bun
//     unconditional gate once the hub is served), plus the matching
//     capability-list assertions in the coordinator's tests.
func (r *Router) WithSync(deps SyncHubDeps) *SyncHub {
	hub := NewSyncHubFromDeps(deps)
	r.mu.Lock()
	r.ensureCapabilityDefLocked(SyncCapability, nil)
	r.mu.Unlock()
	return hub
}

// AnnounceSync flips the sync-v1 announcement on. Call only after
// the transport and the mutation hooks are attached (daemon
// wiring); announces nothing when the capability def is absent.
func (r *Router) AnnounceSync() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setAnnouncedLocked(SyncCapability)
}

// syncViewerRequest builds the synthetic Request the channel
// visibility helpers read (peer role/caps + hidden set), so sync
// reads apply the same rules as the HTTP channel routes.
func syncViewerRequest(viewer SyncViewer) Request {
	return Request{
		Member:       viewer.MemberID,
		Peer:         PeerContext{MemberID: viewer.MemberID, Role: viewer.Role, Protocol: viewer.Protocol, Capabilities: viewer.Capabilities},
		HiddenAgents: viewer.HiddenAgents,
	}
}

// syncVisibleAgent mirrors readableAgent/visibleAgent: the agent
// exists and is not hidden for this viewer.
func syncVisibleAgent(ctx context.Context, store Store, viewer SyncViewer, agentID string) (bool, error) {
	if agentID == "" || viewer.HiddenAgents[agentID] {
		return false, nil
	}
	_, found, err := store.Agent(ctx, agentID)
	if err != nil {
		return false, err
	}
	return found, nil
}

// --- agents.v1 -------------------------------------------------------------

type agentsSyncCollection struct{ store Store }

func (*agentsSyncCollection) SyncCollectionName() string { return "agents.v1" }
func (*agentsSyncCollection) SyncCollectionScoped() bool { return false }

func (c *agentsSyncCollection) entries(ctx context.Context, viewer SyncViewer, wanted map[string]bool) ([]SyncEntry, bool, error) {
	agents, err := c.store.ListAgents(ctx)
	if err != nil {
		return nil, false, err
	}
	entries := []SyncEntry{}
	for _, raw := range agents {
		id := agentIDOf(raw)
		if id == "" || viewer.HiddenAgents[id] {
			continue
		}
		if wanted != nil && !wanted[id] {
			continue
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, false, err
		}
		entries = append(entries, SyncEntry{Key: id, Value: value})
	}
	return entries, true, nil
}

func (c *agentsSyncCollection) SyncRead(ctx context.Context, viewer SyncViewer, _ string) ([]SyncEntry, bool, error) {
	return c.entries(ctx, viewer, nil)
}

func (c *agentsSyncCollection) SyncReadKeys(ctx context.Context, viewer SyncViewer, _ string, keys []string) ([]SyncEntry, bool, error) {
	wanted := make(map[string]bool, len(keys))
	for _, key := range keys {
		wanted[key] = true
	}
	return c.entries(ctx, viewer, wanted)
}

// --- hidden-agents.v1 ------------------------------------------------------

type hiddenAgentsSyncCollection struct{ hidden HiddenAgentStore }

func (*hiddenAgentsSyncCollection) SyncCollectionName() string { return "hidden-agents.v1" }
func (*hiddenAgentsSyncCollection) SyncCollectionScoped() bool { return false }

func (c hiddenAgentsSyncCollection) SyncRead(_ context.Context, viewer SyncViewer, _ string) ([]SyncEntry, bool, error) {
	if !viewer.HasCapability(HiddenCapability) {
		return nil, false, nil
	}
	value := map[string]any{"agents": snapshotBody(c.hidden.Snapshot())}
	return []SyncEntry{{Key: SyncSnapshotKey, Value: value}}, true, nil
}

// --- sidebar-pins.v1 -------------------------------------------------------

type sidebarPinsSyncCollection struct{ extras *extras.Service }

func (*sidebarPinsSyncCollection) SyncCollectionName() string { return "sidebar-pins.v1" }
func (*sidebarPinsSyncCollection) SyncCollectionScoped() bool { return false }

func (c sidebarPinsSyncCollection) SyncRead(_ context.Context, viewer SyncViewer, _ string) ([]SyncEntry, bool, error) {
	if !viewer.HasCapability("sidebar-pins-v1") {
		return nil, false, nil
	}
	hidden := viewer.HiddenAgents
	snapshot := c.extras.Pins.GetVisible(viewer.MemberID, func(id string) bool { return hidden[id] })
	return []SyncEntry{{Key: SyncSnapshotKey, Value: snapshot}}, true, nil
}

// --- sidebar-layout.v1 -----------------------------------------------------

type sidebarLayoutSyncCollection struct{ extras *extras.Service }

func (*sidebarLayoutSyncCollection) SyncCollectionName() string { return "sidebar-layout.v1" }
func (*sidebarLayoutSyncCollection) SyncCollectionScoped() bool { return false }

func (c sidebarLayoutSyncCollection) SyncRead(_ context.Context, _ SyncViewer, _ string) ([]SyncEntry, bool, error) {
	return []SyncEntry{{Key: SyncSnapshotKey, Value: c.extras.VisibleLayout()}}, true, nil
}

// --- notification-levels.v1 ------------------------------------------------

type notificationLevelsSyncCollection struct{ levels *AgentNotificationLevelsStore }

func (*notificationLevelsSyncCollection) SyncCollectionName() string {
	return "notification-levels.v1"
}
func (*notificationLevelsSyncCollection) SyncCollectionScoped() bool { return false }

func (c notificationLevelsSyncCollection) SyncRead(_ context.Context, viewer SyncViewer, _ string) ([]SyncEntry, bool, error) {
	if !viewer.HasCapability(AgentNotificationLevelsCapability) {
		return nil, false, nil
	}
	key := viewer.MemberID
	if key == "" {
		key = agentNotificationLevelsOwnerKey
	}
	snapshot := c.levels.Snapshot(key, viewer.HiddenAgents)
	return []SyncEntry{{Key: SyncSnapshotKey, Value: snapshot}}, true, nil
}

// --- conversation-reads.v1 -------------------------------------------------

type conversationReadsSyncCollection struct{ store Store }

func (*conversationReadsSyncCollection) SyncCollectionName() string {
	return "conversation-reads.v1"
}
func (*conversationReadsSyncCollection) SyncCollectionScoped() bool { return false }

// agentReadState resolves one agent's current-thread ReadState, or
// ok=false when the agent has no current thread/task to read state
// from. Shared by the sync collection entry below and the HTTP
// GET /v1/agents/conversation-reads handler (Bun route-agents.ts
// visibleConversationReads): the HTTP form is a plain map keyed by
// agent id, so callers project the fields they need from ReadState.
func agentReadState(ctx context.Context, store Store, agentID string) (ReadState, bool, error) {
	threadID, err := store.RequireAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, ErrAgentNotFound) {
			return ReadState{}, false, nil
		}
		return ReadState{}, false, err
	}
	if threadID == "" {
		return ReadState{}, false, nil
	}
	tasks, err := store.ListTasks(ctx, agentID)
	if err != nil {
		return ReadState{}, false, err
	}
	taskID := ""
	for _, task := range tasks {
		if task.ThreadID == threadID {
			taskID = task.ID
			break
		}
	}
	if taskID == "" {
		// No registry task for the current thread (the common
		// device shape): Bun's listStates keys on agent.threadId
		// directly. Falling absent here dropped the agent from
		// conversation-reads entirely (2026-12-11 unread-dot bug).
		taskID = threadID
	}
	state, err := store.ReadState(ctx, taskID, threadID)
	if err != nil {
		return ReadState{}, false, err
	}
	return state, true, nil
}

// entry builds one ConversationReadEntry ({agentId} + read state) for
// an agent's current thread, or ok=false when the agent has no
// current thread/task to read state from.
func (c *conversationReadsSyncCollection) entry(ctx context.Context, agentID string) (any, bool, error) {
	state, ok, err := agentReadState(ctx, c.store, agentID)
	if err != nil || !ok {
		return nil, ok, err
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return nil, false, err
	}
	var value map[string]any
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, false, err
	}
	value["agentId"] = agentID
	return value, true, nil
}

func (c *conversationReadsSyncCollection) entries(ctx context.Context, viewer SyncViewer, wanted map[string]bool) ([]SyncEntry, bool, error) {
	agents, err := c.store.ListAgents(ctx)
	if err != nil {
		return nil, false, err
	}
	entries := []SyncEntry{}
	for _, raw := range agents {
		id := agentIDOf(raw)
		if id == "" || viewer.HiddenAgents[id] {
			continue
		}
		if wanted != nil && !wanted[id] {
			continue
		}
		value, ok, err := c.entry(ctx, id)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			continue
		}
		entries = append(entries, SyncEntry{Key: id, Value: value})
	}
	return entries, true, nil
}

func (c *conversationReadsSyncCollection) SyncRead(ctx context.Context, viewer SyncViewer, _ string) ([]SyncEntry, bool, error) {
	return c.entries(ctx, viewer, nil)
}

func (c *conversationReadsSyncCollection) SyncReadKeys(ctx context.Context, viewer SyncViewer, _ string, keys []string) ([]SyncEntry, bool, error) {
	wanted := make(map[string]bool, len(keys))
	for _, key := range keys {
		wanted[key] = true
	}
	return c.entries(ctx, viewer, wanted)
}

// --- routines.v1 (scoped) --------------------------------------------------

type routinesSyncCollection struct {
	store    Store
	routines RoutinesRecurringStore
}

func (*routinesSyncCollection) SyncCollectionName() string { return "routines.v1" }
func (*routinesSyncCollection) SyncCollectionScoped() bool { return true }

func (c routinesSyncCollection) SyncRead(ctx context.Context, viewer SyncViewer, param string) ([]SyncEntry, bool, error) {
	visible, err := syncVisibleAgent(ctx, c.store, viewer, param)
	if err != nil {
		return nil, false, err
	}
	if !visible {
		return nil, false, nil
	}
	found, err := c.routines.ListRoutines(ctx, param)
	if err != nil {
		return nil, false, err
	}
	entries := []SyncEntry{}
	for _, routine := range found {
		if routines.ScheduleKind(routine.Trigger.Schedule) == "once" {
			continue
		}
		entries = append(entries, SyncEntry{Key: routine.ID, Value: routine})
	}
	return entries, true, nil
}

// --- workflows.v1 ----------------------------------------------------------

type workflowsSyncCollection struct{ workflows *WorkflowStore }

func (*workflowsSyncCollection) SyncCollectionName() string { return "workflows.v1" }
func (*workflowsSyncCollection) SyncCollectionScoped() bool { return false }

func (c workflowsSyncCollection) SyncRead(ctx context.Context, viewer SyncViewer, _ string) ([]SyncEntry, bool, error) {
	if !viewer.HasCapability(WorkflowsCapability) {
		return nil, false, nil
	}
	summaries, err := c.workflows.List(ctx)
	if err != nil {
		return nil, false, err
	}
	visible := summaries
	if len(viewer.HiddenAgents) > 0 {
		byWorkflow, err := c.workflows.AgentIDsByWorkflow(ctx)
		if err != nil {
			return nil, false, err
		}
		req := Request{HiddenAgents: viewer.HiddenAgents}
		visible = make([]WorkflowSummary, 0, len(summaries))
		for _, summary := range summaries {
			if !workflowHidden(req, byWorkflow[summary.ID]) {
				visible = append(visible, summary)
			}
		}
	}
	if len(visible) > 10000 {
		visible = visible[:10000]
	}
	entries := make([]SyncEntry, 0, len(visible))
	for _, summary := range visible {
		entries = append(entries, SyncEntry{Key: summary.ID, Value: summary})
	}
	return entries, true, nil
}

// --- channels.v1 -----------------------------------------------------------

type channelsSyncCollection struct{ channels *ChannelStore }

func (*channelsSyncCollection) SyncCollectionName() string { return "channels.v1" }
func (*channelsSyncCollection) SyncCollectionScoped() bool { return false }

func (c channelsSyncCollection) SyncRead(ctx context.Context, viewer SyncViewer, _ string) ([]SyncEntry, bool, error) {
	if !viewer.HasCapability(ChannelChatsCapability) {
		return nil, false, nil
	}
	summaries, err := c.channels.List(ctx, viewer.MemberID)
	if err != nil {
		return nil, false, err
	}
	req := syncViewerRequest(viewer)
	entries := []SyncEntry{}
	for _, summary := range summaries {
		if summary.Channel == nil || !channelVisibleTo(req, summary.Channel) {
			continue
		}
		body, err := channelSummaryWire(summary)
		if err != nil {
			return nil, false, err
		}
		entries = append(entries, SyncEntry{Key: summary.Channel.ID, Value: body})
	}
	return entries, true, nil
}

// --- conversation-meta.v1 (scoped) -----------------------------------------

type conversationMetaSyncCollection struct{ store Store }

func (*conversationMetaSyncCollection) SyncCollectionName() string { return "conversation-meta.v1" }
func (*conversationMetaSyncCollection) SyncCollectionScoped() bool { return true }

// syncHistoryExtentCapability is the history-extent-v1 capability
// the meta snapshot's historyExtent field mirrors.
const syncHistoryExtentCapability = "history-extent-v1"

func (c conversationMetaSyncCollection) SyncRead(ctx context.Context, viewer SyncViewer, param string) ([]SyncEntry, bool, error) {
	visible, err := syncVisibleAgent(ctx, c.store, viewer, param)
	if err != nil {
		return nil, false, err
	}
	if !visible {
		return nil, false, nil
	}
	threadID, err := c.store.RequireAgent(ctx, param)
	if err != nil {
		return nil, false, err
	}
	var threadValue any
	var activeValue any
	var revision int64
	var count int64
	var oldestAt *string
	if threadID != "" {
		threadValue = threadID
		rev, activeTurnID, err := c.store.ThreadMeta(ctx, param, threadID)
		if err != nil {
			return nil, false, err
		}
		revision = syncRevisionInt64(rev)
		if activeTurnID != nil {
			activeValue = *activeTurnID
		}
		messageCount, oldest, err := syncMessageCount(ctx, c.store, threadID)
		if err != nil {
			return nil, false, err
		}
		count = messageCount
		oldestAt = oldest
	}
	meta := map[string]any{
		"agentId":       param,
		"threadId":      threadValue,
		"activeTurnId":  activeValue,
		"revision":      revision,
		"messageCount":  float64(count),
		"oldestAt":      untypedStringPtr(oldestAt),
		"historyExtent": viewer.HasCapability(syncHistoryExtentCapability),
	}
	// Bun spreads the page readState into meta whenever present
	// (sync-logs.ts): unread reconciliation from meta alone then
	// works; absent stays absent (no thread / unresolved task).
	if threadID != "" {
		if state, ok, err := agentReadState(ctx, c.store, param); err == nil && ok {
			var firstUnread, through any
			if state.FirstUnreadMessageID != nil {
				firstUnread = *state.FirstUnreadMessageID
			}
			if state.ThroughMessageID != nil {
				through = *state.ThroughMessageID
			}
			meta["readState"] = map[string]any{
				"unreadCount":          float64(state.UnreadCount),
				"firstUnreadMessageId": firstUnread,
				"throughMessageId":     through,
			}
		}
	}
	return []SyncEntry{{Key: SyncSnapshotKey, Value: meta}}, true, nil
}

func syncRevisionInt64(rev uint64) int64 {
	if rev > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(rev)
}

// syncMessageCount counts VISIBLE messages by paging oldest-first
// (ListMessagesFrom is inclusive, so the boundary row repeats and is
// skipped by key equality). Bun's meta counts the projected page
// only (sync-logs.ts olderCount + page length), so thought/system/
// welcome rows must not inflate the count or claim oldestAt.
func syncMessageCount(ctx context.Context, store Store, threadID string) (int64, *string, error) {
	var count int64
	var oldestAt *string
	var from *OrderKey
	for {
		rows, err := store.ListMessagesFrom(ctx, threadID, from, 1000)
		if err != nil {
			return 0, nil, err
		}
		if len(rows) == 0 {
			break
		}
		for i, row := range rows {
			key := row.OrderKey()
			if from != nil && i == 0 && key.Compare(*from) == 0 {
				continue
			}
			if projectMessageRow(row) != nil {
				if oldestAt == nil {
					created := row.CreatedAt
					oldestAt = &created
				}
				count++
			}
			last := key
			from = &last
		}
		if len(rows) < 1000 {
			break
		}
	}
	return count, oldestAt, nil
}

// --- channel-meta.v1 (scoped) ----------------------------------------------

type channelMetaSyncCollection struct{ channels *ChannelStore }

func (*channelMetaSyncCollection) SyncCollectionName() string { return "channel-meta.v1" }
func (*channelMetaSyncCollection) SyncCollectionScoped() bool { return true }

func (c channelMetaSyncCollection) SyncRead(ctx context.Context, viewer SyncViewer, param string) ([]SyncEntry, bool, error) {
	if _, ok, err := syncReadableChannel(ctx, c.channels, viewer, param); err != nil || !ok {
		return nil, false, err
	}
	page, err := c.channels.Page(ctx, param, nil, channelPageLimit)
	if err != nil {
		return nil, false, err
	}
	channelBody, err := channelWire(page.Channel)
	if err != nil {
		return nil, false, err
	}
	req := syncViewerRequest(viewer)
	tasks := page.Tasks
	if hasPeerCapability(req, ChannelPageTasksCapability) {
		tasks = channelPageTasks(tasks, shownChannelMessages(page.Messages, viewer.HiddenAgents))
	}
	var olderCursor any
	if page.OlderCursor != nil {
		olderCursor = *page.OlderCursor
	}
	meta := map[string]any{
		"channel":         channelBody,
		"tasks":           tasks,
		"olderCursor":     olderCursor,
		"throughSequence": page.ThroughSequence,
	}
	return []SyncEntry{{Key: SyncSnapshotKey, Value: meta}}, true, nil
}

// syncReadableChannel mirrors readableChannels: the channels cap is
// claimed, the channel exists, and it is visible to the viewer.
func syncReadableChannel(ctx context.Context, channels *ChannelStore, viewer SyncViewer, channelID string) (*Channel, bool, error) {
	if channelID == "" || !viewer.HasCapability(ChannelChatsCapability) {
		return nil, false, nil
	}
	channel, found, err := channels.Get(ctx, channelID)
	if err != nil {
		return nil, false, err
	}
	if !found || !channelVisibleTo(syncViewerRequest(viewer), channel) {
		return nil, false, nil
	}
	return channel, true, nil
}

// --- agent-messages.v1 log -------------------------------------------------

type agentMessagesSyncLog struct{ store Store }

func (*agentMessagesSyncLog) SyncLogName() string { return "agent-messages.v1" }

// readable resolves the agent's current thread for viewer, or
// ok=false when the agent is unknown/hidden.
func (l agentMessagesSyncLog) readable(ctx context.Context, viewer SyncViewer, agentID string) (string, bool, error) {
	visible, err := syncVisibleAgent(ctx, l.store, viewer, agentID)
	if err != nil {
		return "", false, err
	}
	if !visible {
		return "", false, nil
	}
	threadID, err := l.store.RequireAgent(ctx, agentID)
	if err != nil {
		return "", false, err
	}
	return threadID, true, nil
}

func (l agentMessagesSyncLog) cursor(ctx context.Context, viewer SyncViewer, agentID, threadID string) (string, error) {
	var revision uint64
	if threadID != "" {
		rev, _, err := l.store.ThreadMeta(ctx, agentID, threadID)
		if err != nil {
			return "", err
		}
		revision = rev
	}
	return syncChangeCursor(syncRevisionInt64(revision), syncCursorTag(viewer, "thread", threadID)), nil
}

// page builds rows/references from chronological rows (already
// trimmed to the window), mirroring agentRows over the projected
// messages: order from the page order key, references for reply
// targets off the page.
func (l agentMessagesSyncLog) page(ctx context.Context, threadID string, chrono []MessageRow) ([]SyncLogRowData, []SyncLogRefData, error) {
	rows := []SyncLogRowData{}
	onPage := map[string]bool{}
	type pending struct {
		row     MessageRow
		replyTo string
	}
	pendings := []pending{}
	for _, row := range chrono {
		message := projectMessageRow(row)
		if message == nil {
			continue
		}
		order, err := syncThreadOrder(row.OrderKey())
		if err != nil {
			return nil, nil, err
		}
		rows = append(rows, SyncLogRowData{Key: message.ID, Order: order, Value: *message})
		onPage[message.ID] = true
		var parsed struct {
			ReplyTo *string `json:"replyToMessageId"`
		}
		_ = json.Unmarshal([]byte(row.MessageJSON), &parsed)
		replyTo := ""
		if parsed.ReplyTo != nil {
			replyTo = *parsed.ReplyTo
		}
		pendings = append(pendings, pending{row: row, replyTo: replyTo})
	}
	references := []SyncLogRefData{}
	wanted := map[string]bool{}
	for _, p := range pendings {
		if p.replyTo == "" || onPage[p.replyTo] || wanted[p.replyTo] {
			continue
		}
		wanted[p.replyTo] = true
		target, err := l.store.MessageRow(ctx, threadID, p.replyTo)
		if err != nil {
			return nil, nil, err
		}
		if target == nil {
			continue
		}
		if message := projectMessageRow(*target); message != nil {
			references = append(references, SyncLogRefData{Key: message.ID, Value: *message})
		}
	}
	return rows, references, nil
}

// window fetches the newest-first window ending at before (nil =
// latest), probes one extra row for hasOlder, and shapes the
// chronological page. olderCursor is the oldest shown message id —
// the Go conversation-page olderCursor (a message id), which fits
// the cursor limit the way Bun's HTTP cursor does; the JSON fallback
// cursor Bun synthesizes for over-long HTTP cursors is also accepted
// on the way back in (SyncLogOlder).
func (l agentMessagesSyncLog) window(ctx context.Context, threadID string, before *OrderKey, limit int) ([]SyncLogRowData, []SyncLogRefData, *string, error) {
	if threadID == "" {
		return []SyncLogRowData{}, nil, nil, nil
	}
	fetched, err := l.store.ListMessages(ctx, threadID, before, limit+1)
	if err != nil {
		return nil, nil, nil, err
	}
	hasOlder := len(fetched) > limit
	if hasOlder {
		fetched = fetched[:limit]
	}
	rows, references, err := l.page(ctx, threadID, reverseRows(fetched))
	if err != nil {
		return nil, nil, nil, err
	}
	var olderCursor *string
	if hasOlder && len(rows) > 0 {
		oldest := rows[0].Key
		olderCursor = &oldest
	}
	return rows, references, olderCursor, nil
}

func (l agentMessagesSyncLog) SyncLogLatest(ctx context.Context, viewer SyncViewer, param string, limit int) (SyncLogWindow, bool, error) {
	threadID, ok, err := l.readable(ctx, viewer, param)
	if err != nil || !ok {
		return SyncLogWindow{}, ok, err
	}
	// Read the cursor first. An intervening write can then be repeated
	// in the next diff, but cannot be skipped.
	cursor, err := l.cursor(ctx, viewer, param, threadID)
	if err != nil {
		return SyncLogWindow{}, false, err
	}
	if s, through, err := l.journalHead(ctx); err != nil {
		return SyncLogWindow{}, false, err
	} else if s != nil {
		cursor = syncChangeCursor(through, syncCursorTag(viewer, "thread-journal", threadID))
	}
	rows, references, olderCursor, err := l.window(ctx, threadID, nil, limit)
	if err != nil {
		return SyncLogWindow{}, false, err
	}
	return SyncLogWindow{Rows: rows, Cursor: cursor, OlderCursor: olderCursor, References: references}, true, nil
}

func (l agentMessagesSyncLog) SyncLogSince(ctx context.Context, viewer SyncViewer, param, cursor string) (SyncLogDiff, bool, error) {
	threadID, ok, err := l.readable(ctx, viewer, param)
	if err != nil || !ok {
		return SyncLogDiff{}, ok, err
	}
	s, through, err := l.journalHead(ctx)
	if err != nil {
		return SyncLogDiff{}, false, err
	}
	tag := syncCursorTag(viewer, "thread-journal", threadID)
	rawAfter, cursorTag, valid := strings.Cut(cursor, ".")
	after, parseErr := strconv.ParseInt(rawAfter, 10, 64)
	if s == nil || !valid || cursorTag != tag || parseErr != nil || after < 0 || after > through {
		return SyncLogDiff{Reset: true}, true, nil
	}
	const maxChanges = 1000 // Bun MAX_SYNC_LOG_CHANGES.
	changes, err := s.db.Query(ctx, `
		SELECT c.message_id AS changed_id, m.message_id, m.turn_id, m.author, m.status, m.created_at,
			m.ordinal, m.group_start, m.group_first, m.group_id, m.turn_rank, m.message_json
		FROM sync_message_changes c
		LEFT JOIN projection_thread_messages m
			ON c.deleted = 0 AND m.thread_id = c.owner_id AND m.message_id = c.message_id
		WHERE c.scope = 'thread' AND c.owner_id = ? AND c.sequence > ? AND c.sequence <= ?
		ORDER BY c.sequence LIMIT ?`, threadID, after, through, maxChanges+1)
	if err != nil {
		return SyncLogDiff{}, false, err
	}
	if len(changes) > maxChanges {
		return SyncLogDiff{Reset: true}, true, nil
	}
	changedRows := make([]MessageRow, 0, len(changes))
	for _, change := range changes {
		if change["message_id"] != nil {
			changedRows = append(changedRows, parseMessageRow(change))
		}
	}
	rows, refs, err := l.page(ctx, threadID, changedRows)
	if err != nil {
		return SyncLogDiff{}, false, err
	}
	upserted := make(map[string]bool, len(rows))
	for _, row := range rows {
		upserted[row.Key] = true
	}
	deletes := []string{}
	for _, change := range changes {
		id := rowString(change, "changed_id")
		if !upserted[id] {
			deletes = append(deletes, id)
		}
	}
	return SyncLogDiff{Rows: rows, Deletes: deletes, Cursor: syncChangeCursor(through, tag), References: refs}, true, nil
}

// journalHead uses the pinned Bun journal when its write triggers exist.
// Older databases keep the reset path and require no schema change.
func (l agentMessagesSyncLog) journalHead(ctx context.Context) (*SQLStore, int64, error) {
	s, ok := l.store.(*SQLStore)
	if !ok {
		return nil, 0, nil
	}
	objects, err := s.db.Query(ctx, `
		SELECT name FROM sqlite_master
		WHERE (type = 'table' AND name = 'sync_message_changes') OR
		      (type = 'trigger' AND name IN ('sync_thread_message_insert',
		         'sync_thread_message_update', 'sync_thread_message_delete'))`)
	if err != nil || len(objects) != 4 {
		return nil, 0, err
	}
	var through int64
	if err := s.db.SQL.QueryRowContext(ctx,
		"SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'sync_message_changes'), 0)").Scan(&through); err != nil {
		return nil, 0, err
	}
	return s, through, nil
}

func (l agentMessagesSyncLog) SyncLogOlder(ctx context.Context, viewer SyncViewer, param string, before string, limit int) (SyncLogPageData, bool, error) {
	threadID, ok, err := l.readable(ctx, viewer, param)
	if err != nil || !ok {
		return SyncLogPageData{}, ok, err
	}
	messageID := before
	var probe struct {
		MessageID string `json:"messageId"`
	}
	if err := json.Unmarshal([]byte(before), &probe); err == nil && probe.MessageID != "" {
		messageID = probe.MessageID
	}
	anchor, err := l.store.MessageRow(ctx, threadID, messageID)
	if err != nil {
		return SyncLogPageData{}, false, err
	}
	if anchor == nil {
		return SyncLogPageData{}, false, nil
	}
	key := anchor.OrderKey()
	rows, references, olderCursor, err := l.window(ctx, threadID, &key, limit)
	if err != nil {
		return SyncLogPageData{}, false, err
	}
	return SyncLogPageData{Rows: rows, OlderCursor: olderCursor, References: references}, true, nil
}

// --- channel-messages.v1 log -----------------------------------------------

type channelMessagesSyncLog struct{ channels *ChannelStore }

func (*channelMessagesSyncLog) SyncLogName() string { return "channel-messages.v1" }

// rowsFromPage shapes visible messages into log rows: key = message
// id, order = orderNumber(sequence), value = the stored message
// object (Bun channelRows over the encoded page; the Go store keeps
// the wire object raw).
func channelLogRows(messages []json.RawMessage) ([]SyncLogRowData, error) {
	rows := []SyncLogRowData{}
	for _, raw := range messages {
		var probe struct {
			ID       string `json:"id"`
			Sequence int64  `json:"sequence"`
		}
		if err := json.Unmarshal(raw, &probe); err != nil {
			return nil, err
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		order, err := syncOrderNumber(probe.Sequence)
		if err != nil {
			return nil, err
		}
		rows = append(rows, SyncLogRowData{Key: probe.ID, Order: order, Value: value})
	}
	return rows, nil
}

func (l channelMessagesSyncLog) SyncLogLatest(ctx context.Context, viewer SyncViewer, param string, limit int) (SyncLogWindow, bool, error) {
	if _, ok, err := syncReadableChannel(ctx, l.channels, viewer, param); err != nil || !ok {
		return SyncLogWindow{}, ok, err
	}
	pageLimit := limit
	if pageLimit > channelPageLimit {
		pageLimit = channelPageLimit
	}
	page, err := l.channels.Page(ctx, param, nil, pageLimit)
	if err != nil {
		return SyncLogWindow{}, false, err
	}
	rows, err := channelLogRows(shownChannelMessages(page.Messages, viewer.HiddenAgents))
	if err != nil {
		return SyncLogWindow{}, false, err
	}
	var olderCursor *string
	if page.OlderCursor != nil {
		value := strconv.FormatInt(*page.OlderCursor, 10)
		olderCursor = &value
	}
	cursor := syncChangeCursor(page.ThroughSequence, syncCursorTag(viewer, "channel", param))
	return SyncLogWindow{Rows: rows, Cursor: cursor, OlderCursor: olderCursor}, true, nil
}

func (l channelMessagesSyncLog) SyncLogSince(ctx context.Context, viewer SyncViewer, param, cursor string) (SyncLogDiff, bool, error) {
	if _, ok, err := syncReadableChannel(ctx, l.channels, viewer, param); err != nil || !ok {
		return SyncLogDiff{}, ok, err
	}
	// Diff via the Bun v71 channel journal (same pattern as the agent
	// thread log): the device DB carries the sync_channel_message_*
	// triggers, so increments arrive as upserts/deletes instead of a
	// full-window reset (which rebuilds/flickers the channel list).
	// Older databases without the journal keep the reset path.
	if l.channels == nil || l.channels.db == nil {
		return SyncLogDiff{Reset: true}, true, nil
	}
	objects, err := l.channels.db.Query(ctx, `
		SELECT name FROM sqlite_master
		WHERE (type = 'table' AND name = 'sync_message_changes') OR
		      (type = 'trigger' AND name IN ('sync_channel_message_insert',
		         'sync_channel_message_update', 'sync_channel_message_delete'))`)
	if err != nil || len(objects) != 4 {
		if err != nil {
			return SyncLogDiff{}, false, err
		}
		return SyncLogDiff{Reset: true}, true, nil
	}
	var through int64
	if err := l.channels.db.SQL.QueryRowContext(ctx,
		"SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'sync_message_changes'), 0)").Scan(&through); err != nil {
		return SyncLogDiff{}, false, err
	}
	tag := syncCursorTag(viewer, "channel", param)
	rawAfter, cursorTag, valid := strings.Cut(cursor, ".")
	after, parseErr := strconv.ParseInt(rawAfter, 10, 64)
	if !valid || cursorTag != tag || parseErr != nil || after < 0 || after > through {
		return SyncLogDiff{Reset: true}, true, nil
	}
	const maxChanges = 1000 // Bun MAX_SYNC_LOG_CHANGES.
	changes, err := l.channels.db.Query(ctx, `
		SELECT c.message_id AS changed_id, c.deleted AS changed_deleted, m.message_json
		FROM sync_message_changes c
		LEFT JOIN projection_channel_messages m
			ON c.deleted = 0 AND m.channel_id = c.owner_id AND m.message_id = c.message_id
		WHERE c.scope = 'channel' AND c.owner_id = ? AND c.sequence > ? AND c.sequence <= ?
		ORDER BY c.sequence LIMIT ?`, param, after, through, maxChanges+1)
	if err != nil {
		return SyncLogDiff{}, false, err
	}
	if len(changes) > maxChanges {
		return SyncLogDiff{Reset: true}, true, nil
	}
	raws := make([]json.RawMessage, 0, len(changes))
	for _, change := range changes {
		if change["message_json"] == nil {
			continue
		}
		raw, ok := change["message_json"].(string)
		if !ok || raw == "" {
			continue
		}
		raws = append(raws, json.RawMessage(raw))
	}
	rows, err := channelLogRows(shownChannelMessages(raws, viewer.HiddenAgents))
	if err != nil {
		return SyncLogDiff{}, false, err
	}
	upserted := make(map[string]bool, len(rows))
	for _, row := range rows {
		upserted[row.Key] = true
	}
	deletes := []string{}
	for _, change := range changes {
		id := rowString(change, "changed_id")
		if !upserted[id] {
			deletes = append(deletes, id)
		}
	}
	return SyncLogDiff{Rows: rows, Deletes: deletes, Cursor: syncChangeCursor(through, tag), References: nil}, true, nil
}

func (l channelMessagesSyncLog) SyncLogOlder(ctx context.Context, viewer SyncViewer, param string, before string, limit int) (SyncLogPageData, bool, error) {
	if _, ok, err := syncReadableChannel(ctx, l.channels, viewer, param); err != nil || !ok {
		return SyncLogPageData{}, ok, err
	}
	sequence, err := parseChannelLogBefore(before)
	if err != nil {
		return SyncLogPageData{}, false, nil
	}
	pageLimit := limit
	if pageLimit > channelPageLimit {
		pageLimit = channelPageLimit
	}
	page, err := l.channels.Page(ctx, param, &sequence, pageLimit)
	if err != nil {
		return SyncLogPageData{}, false, err
	}
	rows, err := channelLogRows(shownChannelMessages(page.Messages, viewer.HiddenAgents))
	if err != nil {
		return SyncLogPageData{}, false, err
	}
	var olderCursor *string
	if page.OlderCursor != nil {
		value := strconv.FormatInt(*page.OlderCursor, 10)
		olderCursor = &value
	}
	return SyncLogPageData{Rows: rows, OlderCursor: olderCursor}, true, nil
}

// parseChannelLogBefore mirrors the Bun older() guard: the cursor
// must be 1..15 decimal digits.
func parseChannelLogBefore(before string) (int64, error) {
	if before == "" || len(before) > 15 {
		return 0, fmt.Errorf("invalid channel log cursor")
	}
	for _, r := range before {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("invalid channel log cursor")
		}
	}
	return strconv.ParseInt(before, 10, 64)
}
