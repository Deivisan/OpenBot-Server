package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
)

// Channels base surface (inventory §6 channels, §9 baseline group,
// §10 item 4): the CHANNEL_ROUTES chats — list, read, commands
// (save/archive/restore/read), delete and the compact-availability
// probe — over the ChannelStore in channels_store.go.
//
// Announced capabilities (route + producer + test each, the task
// rule):
//   - channel-isolation-v1: the `isolated` draft field is stored,
//     merged on save and served on list/read/command.
//   - channel-browser-v1: the `browser` draft field likewise, with
//     the Bun withBrowserMember coercion on save.
//   - channel-delete-v1: POST /v1/channels/delete, admin-gated.
//   - channel-compact-availability-v1: the probe route; available is
//     honestly false (this host has no channel-context compaction
//     producer), unknown channels still 404.
//   - channel-page-tasks-v1: the read page filters tasks to the page
//     (open runs plus message-linked tasks) when the peer claims the
//     capability, mirroring channelPageTasks in the Bun route.
//
// Deliberately NOT announced:
//   - channel-chats-v1 (the ipc gate for the whole surface): the
//     `send` command and the task lifecycle behind it (stop/resume/
//     reassign/cancel, waits, starts) have no Go producer yet, so the
//     capability stays off while save/read/archive serve honestly.
//   - channel-picture-v1: the icon half is stored and served, but
//     /v1/channels/image moves raw image bytes, and the Go bridge
//     marshals teamapi results as JSON with no binary/file seam for
//     this route; PUT/GET bytes stay deferred (see the lane report).
//   - channel-attention-v1: threads/openTasks/lastMessage author and
//     status ARE produced on list, but the read-page uiBlocks half
//     rides the turn pipeline and has no producer here.
//   - channel-seen-subtasks-v1 / channel-task-starts-v1 /
//     channel-task-waits-v1 (+v2): producers live in the task
//     executor; read passes stored task rows through untouched, so
//     Bun-written rows still surface, but nothing is minted.

// ChannelsDeps is the attach surface for WithChannels. OnChanged,
// when set, fires after a successful save/archive/restore/delete
// with the channel id and its post-change revision (the daemon emits
// the `channels-changed` bridge event from it). It never fires when
// the store write fails.
type ChannelsDeps struct {
	Store     *ChannelStore
	OnChanged func(channelID string, revision int64)
}

// Channel route paths (CHANNEL_ROUTES + the compact probe).
const (
	ChannelListRoute    = "/v1/channels"
	ChannelReadRoute    = "/v1/channels/read"
	ChannelCommandRoute = "/v1/channels/commands"
	ChannelDeleteRoute  = "/v1/channels/delete"
	ChannelCompactRoute = "/v1/channels/context/compact-availability"
)

// Channel capability names announced when the store is attached.
const (
	ChannelIsolationCapability           = "channel-isolation-v1"
	ChannelBrowserCapability             = "channel-browser-v1"
	ChannelDeleteCapability              = "channel-delete-v1"
	ChannelCompactAvailabilityCapability = "channel-compact-availability-v1"
	ChannelPageTasksCapability           = "channel-page-tasks-v1"
	// ChannelChatsCapability gates the whole surface in Bun; it stays
	// unannounced until the send/task producer lands.
	ChannelChatsCapability = "channel-chats-v1"
)

// WithChannels attaches the channels routes and announces the
// capabilities listed above. Call it once at startup, after
// NewRouter, with the live store. Until it is called the routes do
// not exist (404) and no channel capability is announced — the same
// attach-or-absent shape as WithHiddenAgents.
func (r *Router) WithChannels(deps ChannelsDeps) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == ChannelChatsCapability {
			return channelAnnouncedNames(r.defs)
		}
	}
	r.routes = append(r.routes,
		Route{Method: "GET", Pattern: ChannelListRoute, Handler: listChannels(deps)},
		Route{Method: "POST", Pattern: ChannelReadRoute, Handler: readChannel(deps)},
		Route{Method: "POST", Pattern: ChannelCommandRoute, Handler: channelCommand(deps)},
		Route{Method: "POST", Pattern: ChannelDeleteRoute, Capability: ChannelDeleteCapability, Handler: deleteChannel(deps), Admin: true},
		Route{Method: "POST", Pattern: ChannelCompactRoute, Capability: ChannelCompactAvailabilityCapability, Handler: channelCompactAvailability(deps)},
	)
	chatRefs := []RouteRef{
		{Method: "GET", Path: ChannelListRoute},
		{Method: "POST", Path: ChannelReadRoute},
		{Method: "POST", Path: ChannelCommandRoute},
	}
	r.defs = append(r.defs,
		CapabilityDef{Name: ChannelChatsCapability, Routes: append(append([]RouteRef{}, chatRefs...), RouteRef{Method: "POST", Path: ChannelDeleteRoute})},
		CapabilityDef{Name: ChannelIsolationCapability, Routes: chatRefs, Announced: true},
		CapabilityDef{Name: ChannelBrowserCapability, Routes: chatRefs, Announced: true},
		CapabilityDef{Name: ChannelDeleteCapability, Routes: []RouteRef{{Method: "POST", Path: ChannelDeleteRoute}}, Announced: true},
		CapabilityDef{Name: ChannelCompactAvailabilityCapability, Routes: []RouteRef{{Method: "POST", Path: ChannelCompactRoute}}, Announced: true},
		CapabilityDef{Name: ChannelPageTasksCapability, Routes: []RouteRef{{Method: "POST", Path: ChannelReadRoute}}, Announced: true},
	)
	return channelAnnouncedNames(r.defs)
}

// channelAnnouncedNames returns the channel capabilities this attach
// announced (the caller holds the lock).
func channelAnnouncedNames(defs []CapabilityDef) []string {
	out := []string{}
	for _, def := range defs {
		if !def.Announced {
			continue
		}
		switch def.Name {
		case ChannelIsolationCapability, ChannelBrowserCapability, ChannelDeleteCapability,
			ChannelCompactAvailabilityCapability, ChannelPageTasksCapability:
			out = append(out, def.Name)
		}
	}
	return out
}

// channelPrivileged reports whether the viewer may see every channel
// and administer archive/restore: the local socket (empty peer) is
// the owner's, a remote peer must administer the server. Mirrors the
// Bun channelHiddenAgentIds switch (admins get the empty hidden set).
func channelPrivileged(req Request) bool {
	return !req.Peer.IsRemote() || req.Peer.IsAdmin()
}

// seesChannelMembers mirrors Bun seesChannel: a channel is visible
// when it has no members or at least one member is not hidden.
func seesChannelMembers(members []ChannelMember, hidden map[string]bool) bool {
	if len(hidden) == 0 || len(members) == 0 {
		return true
	}
	for _, member := range members {
		if !hidden[member.AgentID] {
			return true
		}
	}
	return false
}

// channelVisibleTo reports whether the viewer may address the
// channel: admins see all, others lose channels whose members are
// all hidden (Bun requireVisibleChannel answers 404 there). An empty
// hidden set short-circuits to visible, exactly like the Bun helper.
func channelVisibleTo(req Request, channel *Channel) bool {
	if channelPrivileged(req) {
		return true
	}
	return seesChannelMembers(channel.Members, req.HiddenAgents)
}

func hasPeerCapability(req Request, name string) bool {
	for _, claimed := range req.Peer.Capabilities {
		if claimed == name {
			return true
		}
	}
	return false
}

// decodeChannelIdentifier validates one contract identifier: a
// non-empty string of at most 128 UTF-16 units (the channels-v1
// `identifier` decoder measures JS length).
func decodeChannelIdentifier(raw json.RawMessage, field string) (string, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", errInvalid(field + " must be a string")
	}
	if value == "" || utf16Len(value) > 128 {
		return "", errInvalid("invalid " + field)
	}
	for _, r := range value {
		if r <= ' ' {
			return "", errInvalid("invalid " + field)
		}
	}
	return value, nil
}

// decodeChannelSequence validates one contract sequence: a safe
// non-negative integer.
func decodeChannelSequence(raw json.RawMessage, field string) (int64, error) {
	var value int64
	if err := json.Unmarshal(raw, &value); err != nil || value < 0 {
		return 0, errInvalid("invalid " + field)
	}
	return value, nil
}

// decodeChannelText validates one bounded text field in UTF-16 units
// (the channels-v1 `string(maximum)` decoder).
func decodeChannelText(raw json.RawMessage, field string, maximum int) (string, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", errInvalid(field + " must be a string")
	}
	if utf16Len(value) > maximum {
		return "", errInvalid(field + " is too long")
	}
	return value, nil
}

// channelWire renders the stored channel as the wire object. The
// instructions are peer-truncated to the agent-description limit
// (Bun peerChannel); the decoder already enforces the same bound, so
// this is a belt-and-braces pass for Bun-written rows.
func channelWire(channel *Channel) (map[string]any, error) {
	encoded, err := json.Marshal(channel)
	if err != nil {
		return nil, err
	}
	var body map[string]any
	if err := json.Unmarshal(encoded, &body); err != nil {
		return nil, err
	}
	if text, ok := body["instructions"].(string); ok {
		body["instructions"] = truncateUTF16(text, 2000)
	}
	return body, nil
}

// channelSummaryWire renders one list summary: the channel fields
// plus unreadCount, activeTasks, openTasks, threads and lastMessage
// (the base list decoder fields plus the attention projection).
func channelSummaryWire(summary ChannelSummaryData) (map[string]any, error) {
	body, err := channelWire(summary.Channel)
	if err != nil {
		return nil, err
	}
	body["unreadCount"] = summary.UnreadCount
	body["activeTasks"] = summary.ActiveTasks
	body["openTasks"] = summary.OpenTasks
	threads := summary.Threads
	if threads == nil {
		threads = []ChannelThreadRef{}
	}
	body["threads"] = threads
	if summary.LastMessage == nil {
		body["lastMessage"] = nil
	} else {
		body["lastMessage"] = summary.LastMessage
	}
	return body, nil
}

// listChannels serves GET /v1/channels: every visible channel summary
// in insertion order, unread counts scoped to the requesting member.
func listChannels(deps ChannelsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		summaries, err := deps.Store.List(ctx, req.Member)
		if err != nil {
			return Result{}, err
		}
		out := make([]map[string]any, 0, len(summaries))
		for _, summary := range summaries {
			if !channelVisibleTo(req, summary.Channel) {
				continue
			}
			body, err := channelSummaryWire(summary)
			if err != nil {
				return Result{}, err
			}
			out = append(out, body)
		}
		return Result{Status: http.StatusOK, Body: out}, nil
	}
}

// readChannel serves POST /v1/channels/read `{channelId,
// beforeSequence?}` -> `{channel, messages, tasks, olderCursor,
// throughSequence}`. Unknown or hidden channels answer 404.
func readChannel(deps ChannelsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"channelId"}, []string{"beforeSequence"})
		if err != nil {
			return Result{}, err
		}
		channelID, err := decodeChannelIdentifier(raw["channelId"], "channelId")
		if err != nil {
			return Result{}, err
		}
		var before *int64
		if encoded, ok := raw["beforeSequence"]; ok {
			sequence, err := decodeChannelSequence(encoded, "beforeSequence")
			if err != nil {
				return Result{}, err
			}
			before = &sequence
		}
		channel, found, err := deps.Store.Get(ctx, channelID)
		if err != nil {
			return Result{}, err
		}
		if !found || !channelVisibleTo(req, channel) {
			return Result{}, ErrChannelNotFound
		}
		page, err := deps.Store.Page(ctx, channelID, before, channelPageLimit)
		if err != nil {
			return Result{}, err
		}
		channelBody, err := channelWire(page.Channel)
		if err != nil {
			return Result{}, err
		}
		messages := shownChannelMessages(page.Messages, req.HiddenAgents)
		tasks := page.Tasks
		if hasPeerCapability(req, ChannelPageTasksCapability) {
			tasks = channelPageTasks(tasks, messages)
		}
		var olderCursor any
		if page.OlderCursor != nil {
			olderCursor = *page.OlderCursor
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"channel":         channelBody,
			"messages":        messages,
			"tasks":           tasks,
			"olderCursor":     olderCursor,
			"throughSequence": page.ThroughSequence,
		}}, nil
	}
}

// shownChannelMessages drops messages authored by hidden agents (Bun
// shownChannelMessage over the hidden set). The setting-link filter
// rides the same gate in Bun; its producer is not in this host, so
// those messages pass through untouched here.
func shownChannelMessages(messages []json.RawMessage, hidden map[string]bool) []json.RawMessage {
	if len(hidden) == 0 {
		return messages
	}
	out := messages[:0]
	for _, raw := range messages {
		var probe struct {
			Author struct {
				Kind string `json:"kind"`
				ID   string `json:"id"`
			} `json:"author"`
		}
		if err := json.Unmarshal(raw, &probe); err == nil &&
			probe.Author.Kind == "agent" && hidden[probe.Author.ID] {
			continue
		}
		out = append(out, raw)
	}
	return out
}

// channelPageTasks mirrors the Bun channelPageTasks filter: keep the
// tasks of still-open runs and the finished tasks a shown message
// links to (by task id or by request message id).
func channelPageTasks(tasks, messages []json.RawMessage) []json.RawMessage {
	type taskRef struct {
		ID               string `json:"id"`
		RootTaskID       string `json:"rootTaskId"`
		RequestMessageID string `json:"requestMessageId"`
		State            string `json:"state"`
	}
	type messageRef struct {
		ID     string  `json:"id"`
		TaskID *string `json:"taskId"`
	}
	linkedTaskIDs := map[string]bool{}
	linkedMessageIDs := map[string]bool{}
	for _, raw := range messages {
		var message messageRef
		if err := json.Unmarshal(raw, &message); err != nil {
			continue
		}
		linkedMessageIDs[message.ID] = true
		if message.TaskID != nil {
			linkedTaskIDs[*message.TaskID] = true
		}
	}
	refs := make([]taskRef, len(tasks))
	openRuns := map[string]bool{}
	for i, raw := range tasks {
		_ = json.Unmarshal(raw, &refs[i])
		if refs[i].State != "completed" && refs[i].State != "cancelled" {
			openRuns[refs[i].RootTaskID] = true
		}
	}
	out := make([]json.RawMessage, 0, len(tasks))
	for i, raw := range tasks {
		ref := refs[i]
		if openRuns[ref.RootTaskID] || linkedTaskIDs[ref.ID] || linkedMessageIDs[ref.RequestMessageID] {
			out = append(out, raw)
		}
	}
	return out
}

// deleteChannel serves POST /v1/channels/delete `{channelId}` -> 204.
// The route is Admin, so the dispatcher refuses remote non-admin
// peers before the handler runs (Bun membersCannotDeleteChannels).
func deleteChannel(deps ChannelsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"channelId"}, nil)
		if err != nil {
			return Result{}, err
		}
		channelID, err := decodeChannelIdentifier(raw["channelId"], "channelId")
		if err != nil {
			return Result{}, err
		}
		channel, found, err := deps.Store.Get(ctx, channelID)
		if err != nil {
			return Result{}, err
		}
		if !found {
			return Result{}, ErrChannelNotFound
		}
		if err := deps.Store.Delete(ctx, channelID); err != nil {
			return Result{}, err
		}
		if deps.OnChanged != nil {
			deps.OnChanged(channelID, channel.Revision+1)
		}
		return Result{Status: http.StatusNoContent}, nil
	}
}

// channelCompactAvailability serves POST
// /v1/channels/context/compact-availability `{channelId}` ->
// `{available}`. This host has no channel-context compaction
// producer, so availability is honestly false for every channel.
func channelCompactAvailability(deps ChannelsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeTurnBody(req.Body, []string{"channelId"}, nil)
		if err != nil {
			return Result{}, err
		}
		channelID, err := decodeChannelIdentifier(raw["channelId"], "channelId")
		if err != nil {
			return Result{}, err
		}
		channel, found, err := deps.Store.Get(ctx, channelID)
		if err != nil {
			return Result{}, err
		}
		if !found || !channelVisibleTo(req, channel) {
			return Result{}, ErrChannelNotFound
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"available": false}}, nil
	}
}

// channelCommand serves POST /v1/channels/commands. The served types
// are save (create/update), archive, restore and read (mark-read);
// send/stop/resume/reassign/cancel decode per the contract and then
// answer an honest 400 until the task executor lands.
func channelCommand(deps ChannelsDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		var probe struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(req.Body, &probe); err != nil || probe.Type == "" {
			return Result{}, errInvalid("channel command type is required")
		}
		switch probe.Type {
		case "save", "archive", "restore", "read":
			return channelCommandServed(deps, ctx, req, probe.Type)
		case "send", "stop", "resume", "reassign", "cancel":
			if _, err := decodeChannelCommandCommon(req.Body, probe.Type); err != nil {
				return Result{}, err
			}
			return Result{}, errUnsupported("channel command " + probe.Type + " is not served by this host")
		default:
			return Result{}, errInvalid("unknown channel command type")
		}
	}
}

// decodeChannelCommandCommon validates the shared command fields
// (type, operationId, channelId) plus the per-type fields of the
// deferred commands, so a malformed deferred command answers 400
// invalid rather than unsupported.
func decodeChannelCommandCommon(body json.RawMessage, commandType string) (map[string]json.RawMessage, error) {
	required := []string{"type", "operationId", "channelId"}
	optional := []string{}
	switch commandType {
	case "send":
		required = append(required, "text", "recipientAgentId", "replyToMessageId", "attachmentDraftIds")
	case "stop", "resume", "reassign", "cancel":
		required = append(required, "taskId", "recipientAgentId")
	default:
		optional = append(optional, "update")
	}
	raw, err := decodeTurnBody(body, required, optional)
	if err != nil {
		return nil, err
	}
	if _, err := decodeChannelIdentifier(raw["operationId"], "operationId"); err != nil {
		return nil, err
	}
	if _, err := decodeChannelIdentifier(raw["channelId"], "channelId"); err != nil {
		return nil, err
	}
	switch commandType {
	case "send":
		text, err := decodeChannelText(raw["text"], "text", 100000)
		if err != nil {
			return nil, err
		}
		var drafts []string
		if err := json.Unmarshal(raw["attachmentDraftIds"], &drafts); err != nil || len(drafts) > 100 {
			return nil, errInvalid("invalid attachmentDraftIds")
		}
		seen := map[string]bool{}
		for _, id := range drafts {
			if id == "" || utf16Len(id) > 128 || seen[id] {
				return nil, errInvalid("invalid attachmentDraftIds")
			}
			seen[id] = true
		}
		if !hasNonSpace(text) && len(drafts) == 0 {
			// The contract requires text or at least one attachment;
			// whitespace-only text with no attachment is invalid.
			return nil, errInvalid("provide a channel message")
		}
		for _, field := range []string{"recipientAgentId", "replyToMessageId"} {
			if string(raw[field]) != "null" {
				if _, err := decodeChannelIdentifier(raw[field], field); err != nil {
					return nil, err
				}
			}
		}
	case "stop", "resume", "reassign", "cancel":
		if _, err := decodeChannelIdentifier(raw["taskId"], "taskId"); err != nil {
			return nil, err
		}
		if string(raw["recipientAgentId"]) != "null" {
			if _, err := decodeChannelIdentifier(raw["recipientAgentId"], "recipientAgentId"); err != nil {
				return nil, err
			}
		}
	}
	return raw, nil
}

// channelCommandServed runs the core commands. Visibility mirrors
// the Bun route: an existing channel the viewer cannot see answers
// 404 before any type gate; a missing channel may still be created
// by save (the app mints the id).
func channelCommandServed(deps ChannelsDeps, ctx context.Context, req Request, commandType string) (Result, error) {
	required := []string{"type", "operationId", "channelId"}
	optional := []string{}
	switch commandType {
	case "save":
		required = append(required, "draft")
		optional = append(optional, "update")
	case "read":
		required = append(required, "throughSequence")
	}
	raw, err := decodeTurnBody(req.Body, required, optional)
	if err != nil {
		return Result{}, err
	}
	if _, err := decodeChannelIdentifier(raw["operationId"], "operationId"); err != nil {
		return Result{}, err
	}
	channelID, err := decodeChannelIdentifier(raw["channelId"], "channelId")
	if err != nil {
		return Result{}, err
	}
	existing, found, err := deps.Store.Get(ctx, channelID)
	if err != nil {
		return Result{}, err
	}
	if found && !channelVisibleTo(req, existing) {
		return Result{}, ErrChannelNotFound
	}
	changed := func(channel *Channel) {
		if deps.OnChanged != nil {
			deps.OnChanged(channel.ID, channel.Revision)
		}
	}
	respond := func(channel *Channel) (Result, error) {
		body, err := channelWire(channel)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: body}, nil
	}
	switch commandType {
	case "save":
		draft, update, err := decodeChannelSave(raw)
		if err != nil {
			return Result{}, err
		}
		channel, err := deps.Store.Save(ctx, channelID, draft, update)
		if err != nil {
			return Result{}, err
		}
		changed(channel)
		return respond(channel)
	case "read":
		through, err := decodeChannelSequence(raw["throughSequence"], "throughSequence")
		if err != nil {
			return Result{}, err
		}
		if !found {
			return Result{}, ErrChannelNotFound
		}
		channel, err := deps.Store.MarkRead(ctx, channelID, req.Member, through)
		if err != nil {
			return Result{}, err
		}
		changed(channel)
		return respond(channel)
	case "archive", "restore":
		if !channelPrivileged(req) {
			return Result{}, errAdminRequired()
		}
		if !found {
			return Result{}, ErrChannelNotFound
		}
		channel, err := deps.Store.SetArchived(ctx, channelID, commandType == "archive")
		if err != nil {
			return Result{}, err
		}
		changed(channel)
		return respond(channel)
	}
	return Result{}, errUnsupported("channel command " + commandType + " is not served by this host")
}

// decodeChannelSave validates the save payload: the optional update
// flag (only boolean true counts, the contract decoder drops the
// rest) and the draft object.
func decodeChannelSave(raw map[string]json.RawMessage) (ChannelDraftInput, bool, error) {
	update := false
	if encoded, ok := raw["update"]; ok {
		var flag bool
		if err := json.Unmarshal(encoded, &flag); err != nil {
			return ChannelDraftInput{}, false, errInvalid("update must be a boolean")
		}
		update = flag
	}
	draft, err := decodeChannelDraft(raw["draft"])
	return draft, update, err
}

var channelIconNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)

// decodeChannelDraft validates one save draft per the channels-v1
// draft decoder, plus the side-projection fields the capabilities
// own (isolated, browser, icon). Unknown keys are ignored, matching
// the TS `record` picker; the legacy `purpose` field fills
// instructions (and an absent title) for pre-title drafts.
func decodeChannelDraft(raw json.RawMessage) (ChannelDraftInput, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return ChannelDraftInput{}, errInvalid("draft must be an object")
	}
	var draft ChannelDraftInput
	_, hasPurpose := fields["purpose"]
	if hasPurpose {
		purpose, err := decodeChannelText(fields["purpose"], "purpose", 2000)
		if err != nil {
			return ChannelDraftInput{}, err
		}
		draft.Instructions = purpose
		draft.Title = ""
	}
	if encoded, ok := fields["name"]; ok {
		name, err := decodeChannelText(encoded, "name", 80)
		if err != nil {
			return ChannelDraftInput{}, err
		}
		if !hasNonSpace(name) {
			return ChannelDraftInput{}, errInvalid("invalid channel draft")
		}
		draft.Name = name
	} else {
		return ChannelDraftInput{}, errInvalid("draft is missing name")
	}
	if encoded, ok := fields["title"]; ok {
		title, err := decodeChannelText(encoded, "title", 120)
		if err != nil {
			return ChannelDraftInput{}, err
		}
		draft.Title = title
	} else if !hasPurpose {
		return ChannelDraftInput{}, errInvalid("draft is missing title")
	}
	if encoded, ok := fields["instructions"]; ok {
		instructions, err := decodeChannelText(encoded, "instructions", 2000)
		if err != nil {
			return ChannelDraftInput{}, err
		}
		draft.Instructions = instructions
	} else if !hasPurpose {
		return ChannelDraftInput{}, errInvalid("draft is missing instructions")
	}
	members, err := decodeChannelMembers(fields)
	if err != nil {
		return ChannelDraftInput{}, err
	}
	draft.Members = members
	if encoded, ok := fields["leadAgentId"]; ok {
		if string(encoded) == "null" {
			draft.LeadAgentID = nil
		} else {
			lead, err := decodeChannelIdentifier(encoded, "leadAgentId")
			if err != nil {
				return ChannelDraftInput{}, err
			}
			found := false
			for _, member := range members {
				if member.AgentID == lead {
					found = true
				}
			}
			if !found {
				return ChannelDraftInput{}, errInvalid("invalid channel membership")
			}
			draft.LeadAgentID = &lead
		}
	} else {
		return ChannelDraftInput{}, errInvalid("draft is missing leadAgentId")
	}
	if encoded, ok := fields["isolated"]; ok {
		var isolated bool
		if err := json.Unmarshal(encoded, &isolated); err != nil {
			return ChannelDraftInput{}, errInvalid("invalid channel isolation")
		}
		draft.Isolated = &isolated
	}
	if encoded, ok := fields["browser"]; ok {
		browser, err := decodeChannelBrowser(encoded)
		if err != nil {
			return ChannelDraftInput{}, err
		}
		draft.Browser = browser
	}
	if encoded, ok := fields["icon"]; ok {
		icon, err := decodeChannelIcon(encoded)
		if err != nil {
			return ChannelDraftInput{}, err
		}
		draft.IconPresent = true
		draft.Icon = icon
	}
	return draft, nil
}

func hasNonSpace(value string) bool {
	for _, r := range value {
		if r != ' ' && r != '\t' && r != '\n' && r != '\r' {
			return true
		}
	}
	return false
}

// decodeChannelMembers validates the draft member list: at most 500
// `{agentId}` entries, no duplicates.
func decodeChannelMembers(fields map[string]json.RawMessage) ([]ChannelMember, error) {
	encoded, ok := fields["members"]
	if !ok {
		return nil, errInvalid("draft is missing members")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(encoded, &items); err != nil || len(items) > 500 {
		return nil, errInvalid("invalid channel members")
	}
	members := make([]ChannelMember, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		var member struct {
			AgentID json.RawMessage `json:"agentId"`
		}
		if err := json.Unmarshal(item, &member); err != nil || member.AgentID == nil {
			return nil, errInvalid("invalid channel member")
		}
		agentID, err := decodeChannelIdentifier(member.AgentID, "agentId")
		if err != nil {
			return nil, err
		}
		if seen[agentID] {
			return nil, errInvalid("duplicate channel member")
		}
		seen[agentID] = true
		members = append(members, ChannelMember{AgentID: agentID})
	}
	return members, nil
}

// decodeChannelBrowser validates the browser setting exactly like
// the channel-browser-v1 projection: `{kind:"members"|"none"}` with
// no other keys, or `{kind:"member", agentId}` with exactly two.
func decodeChannelBrowser(raw json.RawMessage) (*ChannelBrowser, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, errInvalid("invalid channel browser setting")
	}
	var kind string
	if err := json.Unmarshal(fields["kind"], &kind); err != nil {
		return nil, errInvalid("invalid channel browser setting")
	}
	switch kind {
	case "members", "none":
		if len(fields) != 1 {
			return nil, errInvalid("invalid channel browser setting")
		}
		return &ChannelBrowser{Kind: kind}, nil
	case "member":
		if len(fields) != 2 {
			return nil, errInvalid("invalid channel browser setting")
		}
		agentID, err := decodeChannelIdentifier(fields["agentId"], "agentId")
		if err != nil {
			return nil, errInvalid("invalid channel browser setting")
		}
		return &ChannelBrowser{Kind: kind, AgentID: &agentID}, nil
	default:
		return nil, errInvalid("invalid channel browser setting")
	}
}

// decodeChannelIcon validates the picture icon: null (clear) or
// `{name, hue}` with the contract name pattern and hue in [0, 360).
func decodeChannelIcon(raw json.RawMessage) (*ChannelIcon, error) {
	if string(raw) == "null" {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, errInvalid("invalid channel icon")
	}
	name, err := decodeChannelText(fields["name"], "icon.name", 40)
	if err != nil || !channelIconNamePattern.MatchString(name) {
		return nil, errInvalid("invalid channel icon")
	}
	var hue int
	if err := json.Unmarshal(fields["hue"], &hue); err != nil || hue < 0 || hue >= 360 {
		return nil, errInvalid("invalid channel icon")
	}
	return &ChannelIcon{Name: name, Hue: hue}, nil
}
