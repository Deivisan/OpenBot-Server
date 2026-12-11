package teamapi

import (
	"context"
	"encoding/json"
	"net/http"
)

// listTasks serves POST /v1/agent-tasks/list `{agentId}` ->
// `{agentId, tasks, limit}` with `limit` resolved per agent
// (agentTaskListLimit: the agent's taskLimit, else the default 4;
// 1 for a provider without concurrent turns). Only live (unarchived)
// tasks, newest first, capped at 50 by the store. Unknown agent answers
// 404 `agent_not_found`; a database that predates the registry table
// lists as empty. The body must carry exactly `agentId`, mirroring the
// contract's `exact` decoder.
func listTasks(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, err := decodeAgentID(req.Body)
		if err != nil {
			return Result{}, err
		}
		tasks, err := store.ListTasks(ctx, agentID)
		if err != nil {
			if err == ErrAgentNotFound {
				return Result{}, errAgentNotFound()
			}
			return Result{}, err
		}
		if tasks == nil {
			tasks = []Task{}
		}
		limit, err := agentTaskListLimit(ctx, store, agentID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"agentId": agentID,
			"tasks":   tasks,
			"limit":   limit,
		}}, nil
	}
}

// readTask serves POST /v1/agent-tasks/read `{agentId, taskId}` ->
// the conversation snapshot (task read = conversation read).
func readTask(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, taskID, err := decodeTaskRef(req.Body)
		if err != nil {
			return Result{}, err
		}
		task, err := store.TaskRow(ctx, agentID, taskID)
		if err != nil {
			return Result{}, err
		}
		conversation, err := loadConversation(ctx, store, agentID, task.ThreadID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: conversation}, nil
	}
}

// closeTask serves POST /v1/agent-tasks/close `{agentId, taskId}` -> `{}`.
func closeTask(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, taskID, err := decodeTaskRef(req.Body)
		if err != nil {
			return Result{}, err
		}
		task, err := store.TaskRow(ctx, agentID, taskID)
		if err != nil {
			return Result{}, err
		}
		if err := store.CloseTask(ctx, agentID, task.ThreadID); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// reopenTask serves POST /v1/agent-tasks/reopen `{agentId, taskId}` -> `{}`.
func reopenTask(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, taskID, err := decodeTaskRef(req.Body)
		if err != nil {
			return Result{}, err
		}
		task, err := store.TaskRow(ctx, agentID, taskID)
		if err != nil {
			return Result{}, err
		}
		if err := store.ReopenTask(ctx, agentID, task.ThreadID); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// decodeAgentID extracts a single `agentId` from a request body that must
// contain exactly that key.
func decodeAgentID(body json.RawMessage) (string, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return "", errInvalid("request body must be a JSON object")
	}
	if len(raw) != 1 {
		return "", errInvalid("request body must carry exactly agentId")
	}
	encoded, ok := raw["agentId"]
	if !ok {
		return "", errInvalid("request body must carry agentId")
	}
	var agentID string
	if err := json.Unmarshal(encoded, &agentID); err != nil {
		return "", errInvalid("agentId must be a string")
	}
	if !validIdentifier(agentID) {
		return "", errInvalid("invalid agentId")
	}
	return agentID, nil
}

// routes is the route table: the single source of truth the dispatcher
// and the capability manifest are generated from. Served routes have a
// real producer; declared routes with a nil handler answer an honest 400
// and their capability stays unannounced until a producer exists:
//
//   - agent-tasks start/send/stop need the turn driver (internal/turns);
//     agent-thread-queue / agent-active-queues / agent-queue-task need
//     the driver too (it implements queue.Runner and owns the queue
//     runtime). All of them are attached by Router.WithTurnDriver at
//     startup, until when the routes stay honest-400 and their
//     capabilities unannounced.
//   - POST /v1/agents/{id}/messages and /interrupt are host-defined REF
//     routes (the e2e harness serves them); they are attached by
//     Router.WithTurnDriver as well and announce no capability.
//   - agent-thread-files start/send need the ACP client plus the binary
//     file-transfer path (attachments are staged bytes, not JSON).
//   - agent-session-settings read/set/reset have a producer
//     (SessionSettings in settings.go); it is attached by
//     Router.WithSessionSettings at startup, until when the routes stay
//     honest-400 and the capability unannounced.
//   - POST /v1/voice/speak has a producer (SpeechService in
//     internal/voice); it is attached by Router.WithSpeech at startup,
//     until when the route stays honest-400. It announces no
//     capability: the pin has no speech contract, so there is no
//     capability name to announce until the contract gains one.
//   - the routines REST routes need the routines store validation plus
//     the scheduler runtime that makes routines fire. The routines-once
//     routes are attached by Router.WithRoutinesOnce at startup (the
//     recurring REST routes are still unserved; the admin dispatcher
//     lane owns them).
func routes(store Store) []Route {
	return []Route{
		{Method: "GET", Pattern: "/v1/agents", Handler: listAgents(store)},
		{Method: "GET", Pattern: "/v1/agents/conversation-reads", Handler: conversationReads(store)},
		{Method: "GET", Pattern: "/v1/agents/{id}", Handler: readAgent(store)},
		{Method: "PATCH", Pattern: "/v1/agents/{id}", Handler: patchAgent(store)},
		{Method: "GET", Pattern: "/v1/agents/{id}/conversation-page", Capability: "agent-thread-pages-v1", Handler: conversationPage(store)},
		{Method: "POST", Pattern: "/v1/agents/{id}/messages"},
		{Method: "POST", Pattern: "/v1/agents/{id}/conversation/read", Handler: markConversationRead(store)},
		{Method: "POST", Pattern: "/v1/agents/{id}/interrupt"},
		{Method: "POST", Pattern: "/v1/voice/speak"},
		// Live voice (Codex) — out of scope by owner decision (84d22ff):
		// the ChatGPT Go account gets 404 on the Codex realtime
		// endpoint, so no producer will ever attach. The routes stay
		// declared-but-unserved (honest 400) and the capabilities
		// unannounced — the same shape the Bun host shows with its
		// OPENBOT_HEADLESS_LIVE_VOICE flag off (default in Bun 0.1).
		{Method: "POST", Pattern: "/v1/live-voice/start", Capability: "live-voice-v1"},
		{Method: "POST", Pattern: "/v1/live-voice/stop", Capability: "live-voice-v1"},
		{Method: "GET", Pattern: "/v1/admin/providers/accounts/live-voice", Capability: "live-voice-account-v1", Admin: true},
		{Method: "POST", Pattern: "/v1/admin/providers/accounts/live-voice/update", Capability: "live-voice-account-v1", Admin: true},
		{Method: "POST", Pattern: "/v1/agent-tasks/list", Capability: "agent-tasks-v1", Handler: listTasks(store)},
		{Method: "POST", Pattern: "/v1/agent-tasks/read", Capability: "agent-tasks-v1", Handler: readTask(store)},
		{Method: "POST", Pattern: "/v1/agent-tasks/start", Capability: "agent-tasks-v1"},
		{Method: "POST", Pattern: "/v1/agent-tasks/send", Capability: "agent-tasks-v1"},
		{Method: "POST", Pattern: "/v1/agent-tasks/stop", Capability: "agent-tasks-v1"},
		{Method: "POST", Pattern: "/v1/agent-tasks/close", Capability: "agent-tasks-v1", Handler: closeTask(store)},
		{Method: "POST", Pattern: "/v1/agent-tasks/reopen", Capability: "agent-tasks-v1", Handler: reopenTask(store)},
		{Method: "POST", Pattern: "/v1/agent-threads/rename", Capability: "agent-threads-v1", Handler: renameThread(store)},
		{Method: "POST", Pattern: "/v1/agent-threads/delete", Capability: "agent-threads-v1", Handler: deleteThread(store)},
		{Method: "POST", Pattern: "/v1/agent-threads/reads", Capability: "agent-thread-reads-v1", Handler: listThreadReads(store)},
		{Method: "POST", Pattern: "/v1/agent-threads/read", Capability: "agent-thread-reads-v1", Handler: markThreadRead(store)},
		{Method: "POST", Pattern: "/v1/agent-threads/unread", Capability: agentThreadUnreadCapability, Handler: listThreadUnread(store)},
		{Method: "POST", Pattern: "/v1/agent-threads/read-older", Capability: "agent-thread-pages-v1", Handler: readOlder(store)},
		{Method: "POST", Pattern: "/v1/messages/search-threads", Capability: "thread-message-search-v1", Handler: searchMessages(store)},
		{Method: "POST", Pattern: "/v1/message-pins/list", Capability: "message-pins-v1", Handler: listMessagePins(store)},
		{Method: "POST", Pattern: "/v1/message-pins/set", Capability: "message-pins-v1", Handler: setMessagePin(store)},
		{Method: "POST", Pattern: "/v1/message-pins/read-thread", Capability: "message-pins-v1", Handler: readPinnedThread(store)},
		{Method: "POST", Pattern: "/v1/agent-thread-queue/list", Capability: "agent-thread-queue-v1"},
		{Method: "POST", Pattern: "/v1/agent-thread-queue/reorder", Capability: "agent-thread-queue-v1"},
		{Method: "POST", Pattern: "/v1/agents/{id}/queue/update", Capability: "agent-thread-queue-v1"},
		{Method: "POST", Pattern: "/v1/agents/{id}/queue/edit", Capability: "queue-edit-v1"},
		{Method: "POST", Pattern: "/v1/agent-active-queues/list", Capability: "agent-active-queues-v1"},
		{Method: "POST", Pattern: "/v1/agent-tasks/from-queued-message", Capability: "agent-queue-task-v1"},
		{Method: "POST", Pattern: "/v1/agent-threads/start-with-files", Capability: "agent-thread-files-v1"},
		{Method: "POST", Pattern: "/v1/agent-threads/send-with-files", Capability: "agent-thread-files-v1"},
		{Method: "POST", Pattern: "/v1/admin/agents/session-settings", Capability: "agent-session-settings-v1", Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/session-settings/set", Capability: "agent-session-settings-v1", Admin: true},
		{Method: "POST", Pattern: "/v1/admin/agents/session-settings/reset", Capability: "agent-session-settings-v1", Admin: true},
		{Method: "GET", Pattern: "/v1/agents/{id}/routines"},
		{Method: "POST", Pattern: "/v1/agents/{id}/routines"},
		{Method: "PATCH", Pattern: "/v1/agents/{id}/routines/{routine_id}"},
		{Method: "DELETE", Pattern: "/v1/agents/{id}/routines/{routine_id}"},
		{Method: "POST", Pattern: "/v1/agents/{id}/routines/{routine_id}/test"},
		{Method: "GET", Pattern: "/v1/agents/{id}/routines/{routine_id}/runs"},
		{Method: "POST", Pattern: "/v1/routines-once/list", Capability: "routines-once-v1"},
		{Method: "POST", Pattern: "/v1/routines-once/create", Capability: "routines-once-v1"},
		{Method: "POST", Pattern: "/v1/routines-once/update", Capability: "routines-once-v1"},
		// Push notifications (registration is served by WithPushRegistration,
		// threads/voice-call by WithPushThreads).
		{Method: "POST", Pattern: "/v1/push-notifications/registration", Capability: "push-notifications-v1"},
		{Method: "POST", Pattern: "/v1/push-notifications/registration/remove", Capability: "push-notifications-v1"},
		{Method: "POST", Pattern: "/v1/push-notifications/android-registration", Capability: "push-notifications-android-v1"},
		{Method: "POST", Pattern: "/v1/push-notifications/android-registration/remove", Capability: "push-notifications-android-v1"},
		{Method: "POST", Pattern: "/v1/push-notifications/threads", Capability: "push-notification-threads-v1"},
		{Method: "POST", Pattern: "/v1/push-notifications/voice-call", Capability: "push-notification-voice-call-v1"},
		// Live-activity registration (handlers swapped in by
		// WithLiveActivityCapabilities when the store attaches;
		// until then the honest unsupported gate answers, never a
		// bare 404 — Bun parity for the headless host).
		{Method: "POST", Pattern: "/v1/live-activity/registration", Capability: "live-activity-push-v1"},
		{Method: "POST", Pattern: "/v1/live-activity/registration/remove", Capability: "live-activity-push-v1"},
		{Method: "POST", Pattern: "/v1/live-activity/android-registration", Capability: "live-activity-push-android-v1"},
		{Method: "POST", Pattern: "/v1/live-activity/android-registration/remove", Capability: "live-activity-push-android-v1"},
	}
}
