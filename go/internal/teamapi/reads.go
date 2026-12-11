package teamapi

import (
	"context"
	"net/http"
)

// listThreadReads serves POST /v1/agent-threads/reads `{agentId}` ->
// `{reads: [...]}`: the read state of every live thread of the agent.
func listThreadReads(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		agentID, err := decodeAgentID(req.Body)
		if err != nil {
			return Result{}, err
		}
		reads, err := store.ListReadStates(ctx, agentID)
		if err != nil {
			return Result{}, err
		}
		if reads == nil {
			reads = []ReadState{}
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"reads": reads,
		}}, nil
	}
}

// agentThreadUnreadCapability is the v0.88 capability
// (agent-thread-unread-v1, contracts team-protocol): the
// per-agent unread rollup the app polls instead of reading every
// agent's reads. Bun gates it on the agent-tasks producer being
// present (options.agentTasks) — this host always serves tasks.
const agentThreadUnreadCapability = "agent-thread-unread-v1"

// Wire caps from the contract codecs: at most 1000 agents, at
// most 1000 reads per agent (AGENT_THREAD_READS_LIMIT).
const (
	agentThreadUnreadAgentLimit = 1000
	agentThreadReadsLimit       = 1000
)

// listThreadUnread serves POST /v1/agent-threads/unread `{}` ->
// `{agents:[{agentId,reads:[...]}]}` (v0.88): every visible agent
// with at least one unread thread, reads filtered to
// unreadCount > 0, capped per contract. Hidden agents drop (the
// listAgents precedent); Bun additionally filters by caller
// access level >= chat — on this single-owner device host the
// owner peer sees every non-hidden agent either way.
func listThreadUnread(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raws, err := store.ListAgents(ctx)
		if err != nil {
			return Result{}, err
		}
		agents := make([]map[string]any, 0)
		for _, raw := range raws {
			agentID := agentIDOf(raw)
			if agentID == "" || req.HiddenAgents[agentID] {
				continue
			}
			reads, err := store.ListReadStates(ctx, agentID)
			if err != nil {
				return Result{}, err
			}
			unread := make([]ReadState, 0, len(reads))
			for _, read := range reads {
				if read.UnreadCount <= 0 {
					continue
				}
				unread = append(unread, read)
				if len(unread) >= agentThreadReadsLimit {
					break
				}
			}
			if len(unread) == 0 {
				continue
			}
			agents = append(agents, map[string]any{
				"agentId": agentID,
				"reads":   unread,
			})
			if len(agents) >= agentThreadUnreadAgentLimit {
				break
			}
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"agents": agents,
		}}, nil
	}
}

// markThreadRead serves POST /v1/agent-threads/read
// `{agentId, taskId, throughMessageId}` -> the resulting read state.
// The cursor never moves backwards and an unknown boundary message
// leaves the state unchanged (Bun `markReadForThread` semantics).
func markThreadRead(store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeExactBody(req.Body, "agentId", "taskId", "throughMessageId")
		if err != nil {
			return Result{}, err
		}
		agentID, err := decodeStringField(raw, "agentId")
		if err != nil {
			return Result{}, err
		}
		taskID, err := decodeStringField(raw, "taskId")
		if err != nil {
			return Result{}, err
		}
		throughID, err := decodeStringField(raw, "throughMessageId")
		if err != nil {
			return Result{}, err
		}
		threadID, err := store.ResolveTaskThread(ctx, agentID, taskID)
		if err != nil {
			return Result{}, err
		}
		state, err := store.MarkRead(ctx, taskID, threadID, throughID)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: state}, nil
	}
}
