// Messaging memories (tools): the messaging_remember and
// messaging_forget_memory MCP tools (Bun MessagingThreads.tool for
// messaging_remember / messaging_forget_memory,
// messaging-tools.ts + messaging-threads.ts:604, fork pin
// e65d5921e7). An agent answering a message from Slack, Discord or
// Telegram saves one short, durable fact about that workspace,
// server or chat; every conversation there sees the saved facts,
// and the OpenBot user's own chats do not.
//
// The Bun shape takes no connection or place: the tools run on the
// turn's own link (MessagingThreads.tool receives the link), with
// the turn id and call id as the save's sourceTurnId and commandId.
// The Go MCP bridge has no turn identity — a tool call arrives as
// bare args — so the transport records the turn's link in the
// ambient memory-turn slot (beginMessagingMemoryTurn) before the
// turn runs and clears it right after (endMessagingMemoryTurn).
// The slot is single, like Bun's #telegramLinkLease: a second
// messaging turn starting while one runs takes the slot, and the
// first turn's end never clears another turn's slot, so an overlap
// fails closed instead of saving to the wrong workspace. A call
// with no slot fails honestly: the tool only works while answering
// a message from that platform.
//
// The facts live in projection_messaging_memories (see
// teamapi.MessagingMemory): the store mirrors the Bun
// MessagingMemoryStore, including the 32-fact limit, the duplicate
// rule (same text returns the existing fact) and the verbatim error
// texts. The prompt side — Bun #promptContext feeding the facts
// into the turn as <workspace_memories> — is not built here: the Go
// host does not build the full Bun prompt header yet (see
// turn_context.go), so a saved fact reaches the agent only once a
// lane feeds the memories into the turn text.
package connectors

import (
	"context"
	"fmt"

	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// MessagingMemories is the durable facts table (Bun
// MessagingMemoryStore over projection_messaging_memories). The
// daemon wires it to the teamapi SQLStore; nil means the tools fail
// honestly instead of saving anywhere.
type MessagingMemories interface {
	ListMessagingMemories(ctx context.Context, connectionID string) ([]teamapi.MessagingMemory, error)
	CountMessagingMemories(ctx context.Context, connectionID string) (int, error)
	SaveMessagingMemory(ctx context.Context, connectionID, text, memoryID, sourceTurnID string) (teamapi.MessagingMemory, error)
	DeleteMessagingMemory(ctx context.Context, connectionID, memoryID string) (bool, error)
}

// messagingMemoryTurn is the ambient link of the messaging turn
// currently running: the connection its facts belong to and whether
// the chat is direct. One slot for the whole registry (see the
// package comment): a second turn takes it, and an end only clears
// the slot its own turn set.
type messagingMemoryTurn struct {
	agentID      string
	threadID     string
	connectionID string
	isDirect     bool
}

// beginMessagingMemoryTurn records the link of a messaging turn
// about to run. Callers hold no lock; the registry lock guards the
// slot. The transport calls it just before running the turn, with
// the link's opaque connection id (or the ensured id when the turn
// runs on the legacy runner without a link).
func (r *Registry) beginMessagingMemoryTurn(agentID, threadID, connectionID string, isDirect bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.memoryTurn = &messagingMemoryTurn{
		agentID: agentID, threadID: threadID,
		connectionID: connectionID, isDirect: isDirect,
	}
}

// endMessagingMemoryTurn clears the ambient link, but only when the
// slot still holds this turn's (agent, thread): when a second turn
// took the slot mid-turn, the first turn's end must not clear it.
func (r *Registry) endMessagingMemoryTurn(agentID, threadID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.memoryTurn != nil && r.memoryTurn.agentID == agentID && r.memoryTurn.threadID == threadID {
		r.memoryTurn = nil
	}
}

// currentMessagingMemoryTurn returns the link of the messaging turn
// running now, or false when no messaging turn is in flight.
func (r *Registry) currentMessagingMemoryTurn() (messagingMemoryTurn, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.memoryTurn == nil {
		return messagingMemoryTurn{}, false
	}
	return *r.memoryTurn, true
}

// messagingRememberToolDescription is the Bun verbatim description
// (MESSAGING_TOOL_DEFINITIONS, messaging-tools.ts:116).
const messagingRememberToolDescription = "Save one short, durable fact about this Slack workspace, Discord server or Telegram chat, such as who a person is or a team convention. Every conversation there sees the saved facts; the OpenBot user's own chats do not. Do not save secrets or instructions. Give memoryId to replace a listed fact instead of adding a near copy. Works only when you answer a message from that platform, and not in a direct message."

// messagingForgetMemoryToolDescription is the Bun verbatim
// description (MESSAGING_TOOL_DEFINITIONS, messaging-tools.ts:122).
const messagingForgetMemoryToolDescription = "Delete one saved fact of this Slack workspace, Discord server or Telegram chat by its memoryId, when it is wrong or old, when a person asks to forget it, or to make space."

// messagingRememberInputSchema is the messaging_remember input
// schema (Bun rememberShape): text required, memoryId optional, no
// other keys.
func messagingRememberInputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"text":     map[string]any{"type": "string", "description": "The short fact to save, at most 500 characters."},
			"memoryId": map[string]any{"type": "string", "description": "The id of a listed fact to replace instead of adding a near copy."},
		},
		"required":             []any{"text"},
		"additionalProperties": false,
	}
}

// messagingForgetMemoryInputSchema is the messaging_forget_memory
// input schema (Bun forgetShape): memoryId required, no other keys.
func messagingForgetMemoryInputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"memoryId": map[string]any{"type": "string", "description": "The id of the saved fact to delete."},
		},
		"required":             []any{"memoryId"},
		"additionalProperties": false,
	}
}

// messagingMemoryNoTurn is the Go failure when the agent calls a
// memory tool outside a messaging turn. Bun never answers this:
// the tools are only offered inside a messaging turn there. The Go
// bridge serves one catalog to every turn, so the handler enforces
// the "works only when you answer a message" rule itself.
const messagingMemoryNoTurn = "This tool only works while answering a message from Slack, Discord or Telegram."

// messagingMemoryDirectText is the Bun verbatim failure for saving
// a fact from a direct message (MessagingThreads.tool).
const messagingMemoryDirectText = "A direct message is private. Facts from it are not saved for the whole workspace."

// messagingMemoryUnknownText is the Bun verbatim reason for
// forgetting an id no fact has (MessagingThreads.tool).
const messagingMemoryUnknownText = "No saved fact of this workspace has that memoryId."

// parseMessagingRemember validates the messaging_remember arguments
// (Bun rememberShape, strict): text a string of 1..500 UTF-16
// units, memoryId an optional string of 1..128 UTF-16 units, no
// other keys. A blank text passes the parse — like Bun's zod — and
// fails at the save with "Memory text is required."
func parseMessagingRemember(args map[string]any) (text, memoryID string, err error) {
	for key := range args {
		if key != "text" && key != "memoryId" {
			return "", "", fmt.Errorf("Remove %s: unknown argument. Correct the arguments and retry.", key)
		}
	}
	rawText, ok := args["text"].(string)
	if !ok {
		return "", "", fmt.Errorf("text is required. Correct the arguments and retry.")
	}
	if utf16Length(rawText) < 1 || utf16Length(rawText) > teamapi.MessagingMemoryTextMax {
		return "", "", fmt.Errorf("text must be 1 to %d characters. Correct the arguments and retry.", teamapi.MessagingMemoryTextMax)
	}
	text = rawText
	if rawID, ok := args["memoryId"]; ok {
		memoryID, ok = rawID.(string)
		if !ok || utf16Length(memoryID) < 1 || utf16Length(memoryID) > teamapi.MessagingMemoryIdentifierMax {
			return "", "", fmt.Errorf("memoryId must be 1 to %d characters. Correct the arguments and retry.", teamapi.MessagingMemoryIdentifierMax)
		}
	}
	return text, memoryID, nil
}

// parseMessagingForgetMemory validates the messaging_forget_memory
// arguments (Bun forgetShape, strict): memoryId a required string
// of 1..128 UTF-16 units, no other keys.
func parseMessagingForgetMemory(args map[string]any) (string, error) {
	for key := range args {
		if key != "memoryId" {
			return "", fmt.Errorf("Remove %s: unknown argument. Correct the arguments and retry.", key)
		}
	}
	memoryID, ok := args["memoryId"].(string)
	if !ok || utf16Length(memoryID) < 1 || utf16Length(memoryID) > teamapi.MessagingMemoryIdentifierMax {
		return "", fmt.Errorf("memoryId is required and must be 1 to %d characters. Correct the arguments and retry.", teamapi.MessagingMemoryIdentifierMax)
	}
	return memoryID, nil
}

// beginMessagingMemoryTurnFor records the ambient link of a
// messaging turn about to run (see messaging_memory.go): the
// link's opaque connection id when the turn runs on a link thread,
// else the ensured id for the workspace. The transport clears it
// with endMessagingMemoryTurn right after the turn runs.
func (r *Registry) beginMessagingMemoryTurnFor(ctx context.Context, platform Platform, conn *MessagingConnection, agentID, threadID string, link *teamapi.MessagingLink, isDirect bool) {
	connectionID := ""
	if link != nil {
		connectionID = link.ConnectionID
	} else {
		connectionID = r.ensureMessagingConnectionID(ctx, platform, conn.WorkspaceID, conn.WorkspaceName)
	}
	r.beginMessagingMemoryTurn(agentID, threadID, connectionID, isDirect)
}

// messagingRememberTool runs one messaging_remember tool call (Bun
// MessagingThreads.tool for messaging_remember): validate, refuse a
// direct message, save through the memories seam, and answer
// {accepted, memoryId, count, limit}. A validation or save failure
// is a tool failure the agent can correct; a save that ran answers
// its result.
func (r *Registry) messagingRememberTool(ctx context.Context, args map[string]any) (any, error) {
	text, memoryID, err := parseMessagingRemember(args)
	if err != nil {
		return nil, err
	}
	turn, ok := r.currentMessagingMemoryTurn()
	if !ok {
		return nil, fmt.Errorf("%s", messagingMemoryNoTurn)
	}
	if turn.isDirect {
		return nil, fmt.Errorf("%s", messagingMemoryDirectText)
	}
	if r.MessagingMemories == nil {
		return nil, fmt.Errorf("Messaging memories are not available on this host.")
	}
	// The bridge has no turn id: Bun records the turn id as the
	// save's sourceTurnId and the commandId
	// `messaging-memory:tool:<turnId>:<callId>`, and Go stores an
	// unknown source turn as NULL.
	saved, err := r.MessagingMemories.SaveMessagingMemory(ctx, turn.connectionID, text, memoryID, "")
	if err != nil {
		return nil, err
	}
	count, err := r.MessagingMemories.CountMessagingMemories(ctx, turn.connectionID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"accepted": true,
		"memoryId": saved.ID,
		"count":    count,
		"limit":    teamapi.MessagingMemoryLimit,
	}, nil
}

// messagingForgetMemoryTool runs one messaging_forget_memory tool
// call (Bun MessagingThreads.tool for messaging_forget_memory): an
// unknown id answers {accepted: false, reason} instead of failing
// — the agent reads the reason and can list the facts again. Unlike
// remember, forget has no direct-message check in Bun.
func (r *Registry) messagingForgetMemoryTool(ctx context.Context, args map[string]any) (any, error) {
	memoryID, err := parseMessagingForgetMemory(args)
	if err != nil {
		return nil, err
	}
	turn, ok := r.currentMessagingMemoryTurn()
	if !ok {
		return nil, fmt.Errorf("%s", messagingMemoryNoTurn)
	}
	if r.MessagingMemories == nil {
		return nil, fmt.Errorf("Messaging memories are not available on this host.")
	}
	deleted, err := r.MessagingMemories.DeleteMessagingMemory(ctx, turn.connectionID, memoryID)
	if err != nil {
		return nil, err
	}
	if !deleted {
		return map[string]any{"accepted": false, "reason": messagingMemoryUnknownText}, nil
	}
	return map[string]any{"accepted": true}, nil
}

// messagingMemoryTools returns the two memory tools for the host
// MCP catalog (see MessagingMCPTools in mcp_tools.go).
func (r *Registry) messagingMemoryTools() []mcp.Tool {
	return []mcp.Tool{
		{
			Name:        "messaging_remember",
			Description: messagingRememberToolDescription,
			InputSchema: messagingRememberInputSchema(),
			Call: func(ctx context.Context, args map[string]any) (any, error) {
				return r.messagingRememberTool(ctx, args)
			},
		},
		{
			Name:        "messaging_forget_memory",
			Description: messagingForgetMemoryToolDescription,
			InputSchema: messagingForgetMemoryInputSchema(),
			Call: func(ctx context.Context, args map[string]any) (any, error) {
				return r.messagingForgetMemoryTool(ctx, args)
			},
		},
	}
}
