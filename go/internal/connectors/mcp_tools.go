package connectors

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
)

// Host MCP tools (Bun OPENBOT_DYNAMIC_TOOLS, openbot-tools.ts, fork
// pin e65d5921e7): the tools the host advertises to the ACP agent
// through its local MCP bridge (internal/mcp). The catalog lists
// only what the Go host can actually run — a tool without a producer
// is never advertised, so the agent cannot call it and get a
// failure it could have avoided.
//
// Today those are five tools:
//
//   - messaging_post — the explicit post (Registry.OutboundPost,
//     reached through the MCP tool of the same name in Bun).
//   - messaging_list_places — the discovery tool
//     (Registry.messagingListPlacesTool): the enabled connections
//     and, for one connection, its places.
//   - messaging_history — the place read
//     (Registry.messagingHistoryTool): the newest messages of a
//     named place, oldest first.
//   - messaging_remember — save one short fact about the
//     workspace, server or chat the turn answers
//     (Registry.messagingRememberTool): the fact lands in
//     projection_messaging_memories and every conversation of
//     the connection sees it.
//   - messaging_forget_memory — delete one saved fact by id
//     (Registry.messagingForgetMemoryTool).
//
// The Bun description and input schema are copied verbatim (only
// the Go field names differ): the agent reads the same tool text
// the Bun host shows it.
const messagingPostToolDescription = "Post markdown as OpenBot to a place of a connected Slack workspace, Discord server, Telegram or WhatsApp chat, such as a report from a routine. Get connection and place ids from messaging_list_places. files: local files from your workspace or the OpenBot shared directory, sent after any text. replyTo puts the post in a thread: a Slack thread ts, a Discord or Telegram message id, or t<topic id> for a Telegram forum topic. embeds: Discord only, up to 10 Discord embed objects; text is then optional. Everyone in the place sees the post. A Slack or Discord <@user id>, Telegram @username, or Telegram or WhatsApp @<user id> pings that person. Your final answer still goes only to the conversation you answer. Works in any turn."

// messagingPostInputSchema is the messaging_post input schema (Bun
// postShape, messaging-tools.ts): connection and place required,
// replyTo/text/files/embeds optional, no other keys.
func messagingPostInputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"connection": map[string]any{"type": "string", "description": "The connection id of the place, from messaging_list_places."},
			"place":      map[string]any{"type": "string", "description": "The channel id of the place to post in."},
			"replyTo":    map[string]any{"type": "string", "description": "A Slack thread ts, a Discord or Telegram message id, or t<topic id> for a Telegram forum topic."},
			"text":       map[string]any{"type": "string", "description": "The markdown to post, at most 8000 characters."},
			"files":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Local files from the workspace or the OpenBot shared directory, sent after any text."},
			"embeds":     map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "Discord only, up to 10 Discord embed objects."},
		},
		"required":             []any{"connection", "place"},
		"additionalProperties": false,
	}
}

// MessagingMCPTools returns the host tools for the local MCP bridge
// (see internal/mcp). The bridge serves them under the `openbot`
// namespace, so the agent calls them as openbot.messaging_post,
// openbot.messaging_list_places, openbot.messaging_history,
// openbot.messaging_remember, and openbot.messaging_forget_memory.
func (r *Registry) MessagingMCPTools() []mcp.Tool {
	tools := []mcp.Tool{
		{
			Name:        "messaging_list_places",
			Description: messagingListPlacesToolDescription,
			InputSchema: messagingListPlacesInputSchema(),
			Call: func(ctx context.Context, args map[string]any) (any, error) {
				return r.messagingListPlacesTool(ctx, args)
			},
		},
		{
			Name:        "messaging_history",
			Description: messagingHistoryDescription,
			InputSchema: messagingHistoryInputSchema(),
			Call: func(ctx context.Context, args map[string]any) (any, error) {
				return r.messagingHistoryTool(ctx, args)
			},
		},
		{
			Name:        "messaging_post",
			Description: messagingPostToolDescription,
			InputSchema: messagingPostInputSchema(),
			Call: func(ctx context.Context, args map[string]any) (any, error) {
				return r.messagingPostTool(ctx, args)
			},
		},
	}
	return append(tools, r.messagingMemoryTools()...)
}

// messagingPostTool runs one messaging_post tool call (Bun
// MessagingThreads.outboundTool for messaging_post): validate the
// arguments, resolve the file paths, post, and answer with the
// outbound result. A validation or file failure is a tool failure
// (the agent reads the error text and can correct the arguments);
// a post that ran answers its result, posted or not — the result
// carries its own error and failure kind, like Bun's
// openBotToolResult(answer).
func (r *Registry) messagingPostTool(ctx context.Context, args map[string]any) (any, error) {
	call, err := ParseMessagingPost(args)
	if err != nil {
		return nil, err
	}
	answerFiles, err := r.resolveMessagingPostFiles(call.Files)
	if err != nil {
		return nil, err
	}
	result := r.OutboundPostByConnection(ctx, call.Connection, OutboundTarget{ChannelID: call.Place, ReplyTo: call.ReplyTo}, call.Text, answerFiles, call.Embeds)
	return messagingPostToolResult(result), nil
}

// messagingPostToolResult is the messaging_post answer the agent
// reads (Bun #outboundPost return, minus the ping the Go host
// returns but never records): posted with the message id and the
// Discord URL, or the error with its failure kind.
func messagingPostToolResult(result OutboundPostResult) map[string]any {
	out := map[string]any{"posted": result.Posted}
	if result.MessageID != "" {
		out["messageId"] = result.MessageID
	}
	if result.URL != "" {
		out["url"] = result.URL
	}
	if len(result.SkippedFiles) > 0 {
		out["skippedFiles"] = result.SkippedFiles
	}
	if result.Error != "" {
		out["error"] = result.Error
	}
	if result.Failure != "" {
		out["failure"] = result.Failure
	}
	return out
}

// messagingPostFileBytesLimit is the largest file messaging_post
// accepts (Bun ATTACHMENT_LIMITS.fileBytes, input-limits.ts): the
// openFiles step fails the whole call past it, before any platform
// upload cap applies.
const messagingPostFileBytesLimit = 100 * 1024 * 1024

// resolveMessagingPostFiles resolves the tool's file paths into
// answer files (Bun AttachmentGateway.openFiles via
// openSourceEffect, as called from openbot-tool-router.ts): each
// path must resolve inside the work dir (see
// resolveMessagingPostFile), be a regular file within the 100 MiB
// cap, and carry the MIME type of its name. One bad path fails the
// whole call — the post never runs half-resolved.
func (r *Registry) resolveMessagingPostFiles(paths []string) ([]messagingAnswerFile, error) {
	answerFiles := make([]messagingAnswerFile, 0, len(paths))
	for _, path := range paths {
		resolved, err := r.resolveMessagingPostFile(path)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("messaging_post: file %s: %w", path, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("messaging_post: file %s is not a regular file", path)
		}
		if info.Size() > messagingPostFileBytesLimit {
			return nil, fmt.Errorf("messaging_post: file %s is larger than %d bytes", path, messagingPostFileBytesLimit)
		}
		name := filepath.Base(resolved)
		answerFiles = append(answerFiles, messagingAnswerFile{
			Path:     resolved,
			Name:     name,
			MIMEType: files.MimeByExtension(strings.TrimPrefix(filepath.Ext(name), ".")),
		})
	}
	return answerFiles, nil
}

// messagingSharedReference reports whether a path references the
// shared folder (mirrors turns.isSharedReference, same Bun
// sharedPathFromInput prefixes).
func messagingSharedReference(value string) bool {
	for _, prefix := range []string{"~/OpenBot/Shared/", "OpenBot/Shared/", "Shared/"} {
		if strings.HasPrefix(value, prefix) {
			return true
		}
	}
	return false
}

// messagingSharedRelative strips a shared-folder prefix (mirrors
// turns.sharedRelative).
func messagingSharedRelative(value string) string {
	for _, prefix := range []string{"~/OpenBot/Shared/", "OpenBot/Shared/", "Shared/"} {
		if rest, ok := strings.CutPrefix(value, prefix); ok {
			return rest
		}
	}
	return value
}

// messagingWithinRoot is the Bun isWithin: the candidate must sit
// strictly inside the root (mirrors turns.withinRoot).
func messagingWithinRoot(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// resolveMessagingPostFile resolves one tool file path inside the
// work dir, mirroring turns.resolveAnswerPath without the per-agent
// workspace — an MCP tool call carries no agent id, so there is no
// agent workspace to scope to: shared references go to
// <workDir>/Shared/, absolute paths ride as-is, ~/ opens the home
// dir, and relative paths try <workDir>/Shared/ first and the work
// dir second. The returned path is the real path (symlinks
// resolved) and must sit strictly inside the work dir; a direct
// symlink is refused outright, like the turn producer. With no
// WorkDir wired, no path resolves.
func (r *Registry) resolveMessagingPostFile(input string) (string, error) {
	if r.WorkDir == "" {
		return "", errors.New("messaging_post: no work dir wired, files cannot resolve")
	}
	value := strings.TrimSpace(input)
	if decoded, err := url.PathUnescape(value); err == nil {
		value = decoded
	}
	shared := r.WorkDir
	var candidates []string
	switch {
	case messagingSharedReference(value):
		candidates = []string{filepath.Join(shared, "Shared", messagingSharedRelative(value))}
	case filepath.IsAbs(value):
		candidates = []string{value}
	case strings.HasPrefix(value, "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		candidates = []string{filepath.Join(home, value[2:])}
	default:
		candidates = []string{filepath.Join(shared, "Shared", value), filepath.Join(shared, value)}
	}
	root, err := filepath.EvalSymlinks(shared)
	if err != nil {
		root = shared
	}
	for _, candidate := range candidates {
		if info, err := os.Lstat(candidate); err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			continue
		}
		if !messagingWithinRoot(root, resolved) {
			continue
		}
		return resolved, nil
	}
	return "", errors.New("messaging_post: file outside the work dir or not a regular file")
}
