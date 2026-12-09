package teamapi

import (
	"context"
	"encoding/json"
	"strings"
)

// fakeStore is an in-memory Store for tests. Agents are keyed by id in
// insertion order; tasks are keyed by agent id. An unknown agent id in
// ListTasks answers ErrAgentNotFound, mirroring the store contract.
// Threads carry their messages (oldest-first), read cursor and pins.
type fakeStore struct {
	agents      map[string]json.RawMessage
	order       []string
	tasks       map[string][]Task
	threads     map[string]*fakeThread
	agentThread map[string]string
	pinSeq      int
}

type fakeThread struct {
	agentID  string
	title    string
	messages []MessageRow
	through  *string
	member   string
	pins     map[string]string // messageID -> pinnedAt
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		agents:      map[string]json.RawMessage{},
		tasks:       map[string][]Task{},
		threads:     map[string]*fakeThread{},
		agentThread: map[string]string{},
	}
}

func (f *fakeStore) addAgent(id string, bot string) {
	if _, ok := f.agents[id]; !ok {
		f.order = append(f.order, id)
	}
	f.agents[id] = json.RawMessage(bot)
}

// addThread registers a live thread for an agent (and its registry task
// row). The first thread added becomes the agent's current thread.
func (f *fakeStore) addThread(agentID, threadID, title string) {
	if _, ok := f.threads[threadID]; !ok {
		f.threads[threadID] = &fakeThread{agentID: agentID, title: title, pins: map[string]string{}}
	}
	if _, ok := f.agentThread[agentID]; !ok {
		f.agentThread[agentID] = threadID
	}
	for _, task := range f.tasks[agentID] {
		if task.ThreadID == threadID {
			return
		}
	}
	f.tasks[agentID] = append(f.tasks[agentID], Task{
		ID: threadID, AgentID: agentID, ThreadID: threadID, Origin: "user",
		Title: title, State: "idle", QueuedMessages: []any{},
		CreatedAt: "2026-12-08T00:00:00Z", UpdatedAt: "2026-12-08T00:00:00Z",
	})
}

func (f *fakeStore) addMessage(threadID string, row MessageRow) {
	thread, ok := f.threads[threadID]
	if !ok {
		return
	}
	thread.messages = append(thread.messages, row)
}

func (f *fakeStore) setCurrentThread(agentID, threadID string) {
	f.agentThread[agentID] = threadID
}

func (f *fakeStore) ListAgents(ctx context.Context) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(f.order))
	for _, id := range f.order {
		out = append(out, f.agents[id])
	}
	return out, nil
}

func (f *fakeStore) Agent(ctx context.Context, id string) (json.RawMessage, bool, error) {
	bot, ok := f.agents[id]
	return bot, ok, nil
}

// PatchAgent applies fields to the fake bot JSON (test double for
// SQLStore.PatchAgent backing PATCH /v1/agents/{id}).
func (f *fakeStore) PatchAgent(ctx context.Context, id string, fields map[string]any) (json.RawMessage, error) {
	bot, ok := f.agents[id]
	if !ok {
		return nil, ErrAgentNotFound
	}
	agent := map[string]json.RawMessage{}
	if len(bot) > 0 {
		if err := json.Unmarshal(bot, &agent); err != nil {
			return nil, err
		}
	}
	for key, value := range fields {
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		agent[key] = encoded
	}
	out, err := json.Marshal(agent)
	if err != nil {
		return nil, err
	}
	f.agents[id] = json.RawMessage(out)
	return json.RawMessage(out), nil
}

// AgentModel reads the "model" field of the agent's bot JSON ("" when the
// agent is unknown or the JSON carries no model). Tests that need a model
// put it in the bot JSON passed to addAgent.
func (f *fakeStore) AgentModel(ctx context.Context, id string) (string, error) {
	bot, ok := f.agents[id]
	if !ok {
		return "", nil
	}
	var parsed map[string]any
	if err := json.Unmarshal(bot, &parsed); err != nil {
		return "", nil
	}
	model, _ := parsed["model"].(string)
	return model, nil
}

func (f *fakeStore) ListTasks(ctx context.Context, agentID string) ([]Task, error) {
	if _, ok := f.agents[agentID]; !ok {
		return nil, ErrAgentNotFound
	}
	live := make([]Task, 0)
	for _, task := range f.tasks[agentID] {
		if task.ClosedAt != nil {
			continue
		}
		live = append(live, task)
	}
	return live, nil
}

func (f *fakeStore) RequireAgent(ctx context.Context, agentID string) (string, error) {
	if _, ok := f.agents[agentID]; !ok {
		return "", ErrAgentNotFound
	}
	return f.agentThread[agentID], nil
}

func (f *fakeStore) ResolveTaskThread(ctx context.Context, agentID, taskID string) (string, error) {
	if _, ok := f.agents[agentID]; !ok {
		return "", ErrAgentNotFound
	}
	if thread, ok := f.threads[taskID]; ok && thread.agentID == agentID {
		return taskID, nil
	}
	for _, task := range f.tasks[agentID] {
		if task.ID == taskID {
			return task.ThreadID, nil
		}
	}
	return "", ErrTaskNotFound
}

func (f *fakeStore) CanonicalTaskID(ctx context.Context, threadID, fallback string) (string, error) {
	for _, tasks := range f.tasks {
		for _, task := range tasks {
			if task.ThreadID == threadID {
				return task.ID, nil
			}
		}
	}
	return fallback, nil
}

func (f *fakeStore) ThreadMeta(ctx context.Context, agentID, threadID string) (uint64, *string, error) {
	thread, ok := f.threads[threadID]
	if !ok || thread.agentID != agentID {
		return 0, nil, nil
	}
	return uint64(len(thread.messages)), nil, nil
}

func (f *fakeStore) TaskRow(ctx context.Context, agentID, taskID string) (Task, error) {
	if _, ok := f.agents[agentID]; !ok {
		return Task{}, ErrAgentNotFound
	}
	for _, task := range f.tasks[agentID] {
		if task.ID == taskID {
			return task, nil
		}
	}
	return Task{}, ErrTaskNotFound
}

func (f *fakeStore) MessageRow(ctx context.Context, threadID, messageID string) (*MessageRow, error) {
	thread, ok := f.threads[threadID]
	if !ok {
		return nil, nil
	}
	for i := range thread.messages {
		if thread.messages[i].MessageID == messageID {
			row := thread.messages[i]
			return &row, nil
		}
	}
	return nil, nil
}

func (f *fakeStore) visibleMessages(threadID string) []MessageRow {
	thread, ok := f.threads[threadID]
	if !ok {
		return nil
	}
	out := make([]MessageRow, 0, len(thread.messages))
	for _, row := range thread.messages {
		if projectMessageRow(row) != nil {
			out = append(out, row)
		}
	}
	return out
}

func (f *fakeStore) ListMessages(ctx context.Context, threadID string, before *OrderKey, limit int) ([]MessageRow, error) {
	visible := f.visibleMessages(threadID)
	// Newest-first by order key.
	for i := 0; i < len(visible); i++ {
		for j := i + 1; j < len(visible); j++ {
			if visible[i].OrderKey().Compare(visible[j].OrderKey()) < 0 {
				visible[i], visible[j] = visible[j], visible[i]
			}
		}
	}
	out := make([]MessageRow, 0, limit)
	for _, row := range visible {
		if before != nil && row.OrderKey().Compare(*before) >= 0 {
			continue
		}
		out = append(out, row)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (f *fakeStore) ListMessagesFrom(ctx context.Context, threadID string, from *OrderKey, limit int) ([]MessageRow, error) {
	visible := f.visibleMessages(threadID)
	// Oldest-first by order key.
	for i := 0; i < len(visible); i++ {
		for j := i + 1; j < len(visible); j++ {
			if visible[i].OrderKey().Compare(visible[j].OrderKey()) > 0 {
				visible[i], visible[j] = visible[j], visible[i]
			}
		}
	}
	out := make([]MessageRow, 0, limit)
	for _, row := range visible {
		if from != nil && row.OrderKey().Compare(*from) < 0 {
			continue
		}
		out = append(out, row)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (f *fakeStore) readStateForThread(taskID, threadID string) ReadState {
	thread, ok := f.threads[threadID]
	if !ok {
		return ReadState{TaskID: taskID}
	}
	var through *string
	if thread.through != nil {
		// A cursor pointing at a gone message resets to the latest.
		found := false
		for _, row := range thread.messages {
			if row.MessageID == *thread.through {
				found = true
				break
			}
		}
		if found {
			through = thread.through
		} else if visible := f.visibleMessages(threadID); len(visible) > 0 {
			latest := visible[len(visible)-1].MessageID
			through = &latest
		}
	}
	unread := 0
	var firstUnread *string
	for _, row := range f.visibleMessages(threadID) {
		if row.Author != "assistant" && row.Author != "agent" {
			continue
		}
		if through != nil {
			throughRow, _ := f.MessageRow(context.Background(), threadID, *through)
			if throughRow != nil && row.OrderKey().Compare(throughRow.OrderKey()) <= 0 {
				continue
			}
		}
		unread++
		if firstUnread == nil {
			id := row.MessageID
			firstUnread = &id
		}
	}
	return ReadState{
		TaskID:               taskID,
		UnreadCount:          unread,
		FirstUnreadMessageID: firstUnread,
		ThroughMessageID:     through,
	}
}

func (f *fakeStore) ReadState(ctx context.Context, taskID, threadID string) (ReadState, error) {
	return f.readStateForThread(taskID, threadID), nil
}

func (f *fakeStore) ListReadStates(ctx context.Context, agentID string) ([]ReadState, error) {
	if _, ok := f.agents[agentID]; !ok {
		return nil, ErrAgentNotFound
	}
	states := make([]ReadState, 0)
	for threadID, thread := range f.threads {
		if thread.agentID != agentID {
			continue
		}
		taskID := threadID
		for _, task := range f.tasks[agentID] {
			if task.ThreadID == threadID {
				if task.ClosedAt != nil {
					taskID = ""
				} else {
					taskID = task.ID
				}
				break
			}
		}
		if taskID == "" {
			continue
		}
		states = append(states, f.readStateForThread(taskID, threadID))
	}
	return states, nil
}

func (f *fakeStore) MarkRead(ctx context.Context, taskID, threadID, throughID string) (ReadState, error) {
	thread, ok := f.threads[threadID]
	if !ok {
		return f.readStateForThread(taskID, threadID), nil
	}
	var throughRow *MessageRow
	for i := range thread.messages {
		if thread.messages[i].MessageID == throughID {
			row := thread.messages[i]
			throughRow = &row
			break
		}
	}
	if throughRow == nil {
		return f.readStateForThread(taskID, threadID), nil
	}
	if thread.through != nil {
		current, _ := f.MessageRow(ctx, threadID, *thread.through)
		if current != nil && throughRow.OrderKey().Compare(current.OrderKey()) <= 0 {
			return f.readStateForThread(taskID, threadID), nil
		}
	}
	if thread.member == "" {
		thread.member = "local"
	}
	id := throughID
	thread.through = &id
	return f.readStateForThread(taskID, threadID), nil
}

func (f *fakeStore) RenameThread(ctx context.Context, agentID, threadID, title string) error {
	thread, ok := f.threads[threadID]
	if !ok || thread.agentID != agentID {
		return ErrTaskNotFound
	}
	thread.title = title
	for i, task := range f.tasks[agentID] {
		if task.ThreadID == threadID {
			f.tasks[agentID][i].Title = title
		}
	}
	return nil
}

func (f *fakeStore) DeleteThread(ctx context.Context, agentID, threadID string) error {
	thread, ok := f.threads[threadID]
	if !ok || thread.agentID != agentID {
		return ErrTaskNotFound
	}
	if f.agentThread[agentID] == threadID {
		// Repoint at another live thread, or rotate a fresh one.
		repointed := false
		for id, other := range f.threads {
			if other.agentID == agentID && id != threadID {
				f.agentThread[agentID] = id
				repointed = true
				break
			}
		}
		if !repointed {
			fresh := "openbot-thread-fake-" + threadID
			f.threads[fresh] = &fakeThread{agentID: agentID, title: "Chat", pins: map[string]string{}}
			f.agentThread[agentID] = fresh
		}
	}
	delete(f.threads, threadID)
	tasks := f.tasks[agentID]
	kept := tasks[:0]
	for _, task := range tasks {
		if task.ThreadID != threadID {
			kept = append(kept, task)
		}
	}
	f.tasks[agentID] = kept
	return nil
}

func (f *fakeStore) CloseTask(ctx context.Context, agentID, threadID string) error {
	for i, task := range f.tasks[agentID] {
		if task.ThreadID == threadID {
			closed := "2026-12-08T00:02:00Z"
			outcome := "completed"
			f.tasks[agentID][i].ClosedAt = &closed
			f.tasks[agentID][i].Outcome = &outcome
			f.tasks[agentID][i].State = "closed"
			return nil
		}
	}
	return ErrTaskNotFound
}

func (f *fakeStore) ReopenTask(ctx context.Context, agentID, threadID string) error {
	for i, task := range f.tasks[agentID] {
		if task.ThreadID == threadID {
			f.tasks[agentID][i].ClosedAt = nil
			f.tasks[agentID][i].Outcome = nil
			f.tasks[agentID][i].State = "idle"
			return nil
		}
	}
	return ErrTaskNotFound
}

func (f *fakeStore) SearchMessages(ctx context.Context, query string, agentID *string, offset, limit int) (int, []SearchHit, error) {
	terms := strings.Fields(strings.ToLower(collapseWhitespace(query)))
	hits := make([]SearchHit, 0)
	for threadID, thread := range f.threads {
		if agentID != nil && thread.agentID != *agentID {
			continue
		}
		for _, row := range thread.messages {
			message := projectMessageRow(row)
			if message == nil {
				continue
			}
			text := strings.ToLower(collapseWhitespace(message.Text))
			matched := true
			for _, term := range terms {
				if !strings.Contains(text, term) {
					matched = false
					break
				}
			}
			if !matched {
				continue
			}
			var taskID *string
			for _, task := range f.tasks[thread.agentID] {
				if task.ThreadID == threadID {
					id := task.ID
					taskID = &id
					break
				}
			}
			hits = append(hits, SearchHit{AgentID: thread.agentID, Message: *message, TaskID: taskID})
		}
	}
	// created_at DESC, ordinal DESC, message_id DESC.
	for i := 0; i < len(hits); i++ {
		for j := i + 1; j < len(hits); j++ {
			if hits[i].Message.CreatedAt < hits[j].Message.CreatedAt {
				hits[i], hits[j] = hits[j], hits[i]
			}
		}
	}
	total := len(hits)
	if offset >= total {
		return total, []SearchHit{}, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return total, hits[offset:end], nil
}

func (f *fakeStore) ListPins(ctx context.Context, agentID string) ([]Pin, error) {
	threadID, err := f.RequireAgent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if threadID == "" {
		return nil, errNotFound("the agent has no conversation yet")
	}
	thread, ok := f.threads[threadID]
	if !ok {
		return []Pin{}, nil
	}
	pins := make([]Pin, 0, len(thread.pins))
	for messageID, pinnedAt := range thread.pins {
		var row *MessageRow
		for i := range thread.messages {
			if thread.messages[i].MessageID == messageID {
				r := thread.messages[i]
				row = &r
				break
			}
		}
		if row == nil {
			continue
		}
		message := projectMessageRow(*row)
		if message == nil {
			continue
		}
		title := thread.title
		pins = append(pins, Pin{
			MessageID:   messageID,
			PinnedAt:    pinnedAt,
			PinnedBy:    map[string]any{"kind": "person", "sender": nil},
			Author:      message.Author,
			Sender:      nil,
			ThreadTitle: &title,
			CreatedAt:   message.CreatedAt,
			Text:        truncateChars(message.Text, 1000),
		})
	}
	return pins, nil
}

func (f *fakeStore) SetPin(ctx context.Context, agentID, threadID, messageID string, pinned bool) error {
	if threadID == "" {
		return errNotFound("the agent has no conversation yet")
	}
	thread, ok := f.threads[threadID]
	if !ok {
		return ErrMessageNotFound
	}
	if pinned {
		found := false
		for _, row := range thread.messages {
			if row.MessageID == messageID {
				found = true
				break
			}
		}
		if !found {
			return ErrMessageNotFound
		}
		if len(thread.pins) >= 50 {
			return errInvalid("too many pinned messages")
		}
		f.pinSeq++
		thread.pins[messageID] = "2026-12-08T00:00:00Z"
		return nil
	}
	delete(thread.pins, messageID)
	return nil
}
