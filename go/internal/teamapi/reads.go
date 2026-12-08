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
