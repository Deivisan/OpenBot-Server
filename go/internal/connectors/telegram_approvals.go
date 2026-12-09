// Pending approvals for Telegram callback actions and Slack
// block actions (Bun MessagingService.#approvals + #action in
// messaging-service.ts, fork pin e65d5921e7).
//
// When an agent turn asks permission (ACP session/request_permission
// held by internal/acp), the host posts an approval card to the
// Telegram chat that started the turn, with Approve/Deny buttons
// whose callback data carries a token (a:<token> / d:<token>, Bun
// TELEGRAM_CALLBACK_PREFIXES), or to the Slack channel with the
// openbot_accept / openbot_decline buttons (Bun SLACK_ACTION_IDS).
// Tapping a button resolves the held request through the ACP
// client and edits the card with the outcome. A tap with no live
// token edits the card with the "no longer active" text instead.
//
//
// The registry is memory-only, like Bun's #approvals Map: entries
// live until answered, or 600s after mint (the ACP pendingTTL —
// the ACP hold expires first and answers `cancelled`, so a token
// whose ACP entry is gone resolves to the inactive text). A restart
// drops the registry; held ACP requests expire on their own timer.

package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// Approval texts (Bun English source text, packages/i18n
// src/messages/en/status/messaging.ts, verbatim).
const (
	telegramApprovalTitleText       = "OpenBot asks for approval to continue."
	telegramApprovalCommandText     = "Run a command"
	telegramApprovalFileChangeText  = "Change files"
	telegramApprovalPermissionsText = "Get more permissions"
	telegramApproveText             = "Approve"
	telegramDenyText                = "Deny"
	telegramRequestInactiveText     = "This request is no longer active."
	telegramHostOnlyText            = "Only the OpenBot host can answer this request."
)

// telegramApprovalTextLimit is the Bun APPROVAL_TEXT_LIMIT: the
// detail of the card is capped at 2_500 UTF-16 units.
const telegramApprovalTextLimit = 2500

// telegramApprovalTTL is how long a minted token stays resolvable
// (Bun has no registry TTL of its own — the ACP hold's 600s pendingTTL
// is the lifetime; the token mirrors it so a stale token never
// outlives the request it names).
const telegramApprovalTTL = 600 * time.Second

// telegramPendingApproval is one approval card: both tokens
// (accept/decline) name the same entry. The platform says which
// driver posted the card and edits it on resolve: Telegram
// callback data for PlatformTelegram, Slack block actions for
// PlatformSlack. channelID is the Slack channel the card went to
// (Telegram leaves it empty — the chat id is the connection id).
type telegramPendingApproval struct {
	requestID     json.RawMessage
	request       *acp.PendingRequest // answers through its own client; nil in tests that use ApprovalResponder
	agentID       string
	platform      Platform
	connectionID  string // Telegram chat id, Slack workspace id, or Discord guild id
	channelID     string // Slack/Discord channel id the card was posted to
	threadKey     string
	allowedUserID string // "" means host-only: no chat user may answer
	text          string // card text as posted (without the outcome)
	messageID     string // posted card message id, "" until posted
	createdAt     time.Time
	answered      bool
}

// telegramTurnOrigin is where a Telegram turn started: the chat and
// thread it runs on, and the user whose message started it. The
// transport records it when a turn starts, so a pending approval
// for that turn can find its card target and its allowed user (Bun
// MessagingThreads.runningOrigin).
type telegramTurnOrigin struct {
	chatID    string
	threadKey string
	authorID  string
}

// telegramApprovalToken mints one callback token (Bun token():
// 16 random bytes, hex).
func telegramApprovalToken() (string, error) {
	return telegramCallbackToken()
}

// telegramApprovalDetail builds the detail lines of the card (Bun
// #approval: command/cwd/reason joined, redacted, capped). The Go
// PendingRequest carries the title, the raw tool input (the command
// for execute), the working directory and the locations.
func telegramApprovalDetail(req *acp.PendingRequest) string {
	var lines []string
	if req.Title != nil && strings.TrimSpace(*req.Title) != "" {
		lines = append(lines, strings.TrimSpace(*req.Title))
	}
	if s, ok := req.RawInput.(string); ok && strings.TrimSpace(s) != "" {
		lines = append(lines, strings.TrimSpace(s))
	}
	if strings.TrimSpace(req.Cwd) != "" {
		lines = append(lines, strings.TrimSpace(req.Cwd))
	}
	for _, loc := range req.Locations {
		if strings.TrimSpace(loc) != "" {
			lines = append(lines, strings.TrimSpace(loc))
		}
	}
	detail := strings.Join(lines, "\n")
	return truncateUTF16(detail, telegramApprovalTextLimit)
}

// telegramApprovalText builds the card markdown (Bun #approval):
// title, bold kind, and the detail in a code fence.
func telegramApprovalText(req *acp.PendingRequest) string {
	kind := telegramApprovalPermissionsText
	switch req.ApprovalKind() {
	case "command":
		kind = telegramApprovalCommandText
	case "file-change":
		kind = telegramApprovalFileChangeText
	}
	parts := []string{telegramApprovalTitleText, "**" + kind + "**"}
	if detail := telegramApprovalDetail(req); detail != "" {
		parts = append(parts, "```\n"+detail+"\n```")
	}
	return strings.Join(parts, "\n")
}

// telegramConnectionForAgent finds the enabled Telegram connection
// whose orchestrator is the agent, or nil when the agent has no
// Telegram chat (the approval belongs to the app UI then).
func (r *Registry) telegramConnectionForAgent(agentID string) *MessagingConnection {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, conn := range r.connections[PlatformTelegram] {
		if conn.Enabled && conn.OrchestratorAgentID != nil && *conn.OrchestratorAgentID == agentID {
			record := *conn
			return &record
		}
	}
	return nil
}

// recordTelegramTurnOrigin remembers where a Telegram turn started.
// threadID is "" for the legacy runner (first task thread): the
// origin is keyed by agent alone then. The transport calls it just
// before running the turn.
func (r *Registry) recordTelegramTurnOrigin(agentID, threadID, chatID, threadKey, authorID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.telegramTurnOrigins == nil {
		r.telegramTurnOrigins = map[string]telegramTurnOrigin{}
	}
	r.telegramTurnOrigins[agentID+"\x00"+threadID] = telegramTurnOrigin{chatID: chatID, threadKey: threadKey, authorID: authorID}
}

// telegramTurnOriginFor finds the origin of the running turn of an
// agent: the exact (agent, thread) origin first, then the legacy
// agent-only origin. It returns false when the turn was not started
// from Telegram (the approval belongs to the app UI then).
func (r *Registry) telegramTurnOriginFor(agentID, threadID string) (telegramTurnOrigin, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if origin, ok := r.telegramTurnOrigins[agentID+"\x00"+threadID]; ok {
		return origin, true
	}
	if threadID != "" {
		if origin, ok := r.telegramTurnOrigins[agentID+"\x00"]; ok {
			return origin, true
		}
	}
	return telegramTurnOrigin{}, false
}

// telegramSweepApprovals drops expired tokens. Callers hold r.mu.
func (r *Registry) telegramSweepApprovals(now time.Time) {
	for token, entry := range r.telegramApprovals {
		if now.Sub(entry.createdAt) > telegramApprovalTTL {
			delete(r.telegramApprovals, token)
		}
	}
}

// telegramRegisterApproval stores one pending approval under both
// tokens. Callers hold r.mu; the entry is returned for the card post.
func (r *Registry) telegramRegisterApproval(req *acp.PendingRequest, origin telegramTurnOrigin, text string) (*telegramPendingApproval, string, string, error) {
	return r.registerPendingApproval(req, origin.chatID, origin.threadKey, "", origin.authorID, PlatformTelegram, text)
}

// registerPendingApproval stores one pending approval under both
// tokens, for either platform. Callers hold r.mu; the entry is
// returned for the card post.
func (r *Registry) registerPendingApproval(req *acp.PendingRequest, connectionID, threadKey, channelID, allowedUserID string, platform Platform, text string) (*telegramPendingApproval, string, string, error) {
	accept, err := telegramApprovalToken()
	if err != nil {
		return nil, "", "", err
	}
	decline, err := telegramApprovalToken()
	if err != nil {
		return nil, "", "", err
	}
	if r.telegramApprovals == nil {
		r.telegramApprovals = map[string]*telegramPendingApproval{}
	}
	r.telegramSweepApprovals(r.now())
	entry := &telegramPendingApproval{
		requestID:     req.ID,
		request:       req,
		agentID:       req.AgentID,
		platform:      platform,
		connectionID:  connectionID,
		channelID:     channelID,
		threadKey:     threadKey,
		allowedUserID: allowedUserID,
		text:          text,
		createdAt:     r.now(),
	}
	r.telegramApprovals[accept] = entry
	r.telegramApprovals[decline] = entry
	return entry, accept, decline, nil
}

// HandlePendingApproval posts an approval card for a held ACP
// permission request (the acp.Client.OnPending hook; Bun
// MessagingService.#approval). Questions are not approvals and
// never get a card. A request whose turn was not started from a
// messaging transport, or whose agent has no chat on either
// platform, is left to the app UI. The card goes to the transport
// that started the turn — Telegram first, then Slack — and the
// tokens are shared: both platforms resolve against the same
// registry. The card post runs synchronously; the hook itself runs
// in a goroutine (see acp.Client.OnPending), so the ACP read loop
// never waits on it.
func (r *Registry) HandlePendingApproval(req *acp.PendingRequest) {
	if req == nil || req.IsQuestion() {
		return
	}
	if conn := r.telegramConnectionForAgent(req.AgentID); conn != nil {
		if origin, ok := r.telegramTurnOriginFor(req.AgentID, req.ThreadID); ok && origin.chatID == conn.WorkspaceID {
			r.postTelegramApprovalCard(req, conn, origin)
			return
		}
	}
	if conn := r.slackConnectionForAgent(req.AgentID); conn != nil {
		if origin, ok := r.slackTurnOriginFor(req.AgentID, req.ThreadID); ok && origin.workspaceID == conn.WorkspaceID {
			r.postSlackApprovalCard(req, conn, origin)
			return
		}
	}
	if conn := r.discordConnectionForAgent(req.AgentID); conn != nil {
		if origin, ok := r.discordTurnOriginFor(req.AgentID, req.ThreadID); ok && origin.guildID == conn.WorkspaceID {
			r.postDiscordApprovalCard(req, conn, origin)
			return
		}
	}
}

// postTelegramApprovalCard posts the approval card to the Telegram
// chat that started the turn.
func (r *Registry) postTelegramApprovalCard(req *acp.PendingRequest, conn *MessagingConnection, origin telegramTurnOrigin) {
	text := telegramApprovalText(req)
	r.mu.Lock()
	entry, accept, decline, err := r.telegramRegisterApproval(req, origin, text)
	r.mu.Unlock()
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram approval token failed: %v", err)
		}
		return
	}
	driver := r.telegramDriverFor(conn)
	buttons := []TelegramInlineButton{
		{Text: telegramApproveText, CallbackData: telegramCallbackPrefixes["accept"] + accept},
		{Text: telegramDenyText, CallbackData: telegramCallbackPrefixes["decline"] + decline},
	}
	messageID, err := driver.PostButtons(context.Background(), conn.WorkspaceID, origin.threadKey, "", text, buttons)
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram approval card for chat=%s failed: %v", conn.WorkspaceID, err)
		}
		r.mu.Lock()
		delete(r.telegramApprovals, accept)
		delete(r.telegramApprovals, decline)
		r.mu.Unlock()
		return
	}
	r.mu.Lock()
	entry.messageID = messageID
	r.mu.Unlock()
}

// telegramApprovalResolveError names why a callback token did not
// resolve to a live approval.
type telegramApprovalResolveError string

func (e telegramApprovalResolveError) Error() string { return string(e) }

const (
	// errTelegramApprovalUnknown is an unknown or expired token.
	errTelegramApprovalUnknown telegramApprovalResolveError = "unknown approval token"
	// errTelegramApprovalWrongConnection is a token of another chat.
	errTelegramApprovalWrongConnection telegramApprovalResolveError = "approval belongs to another connection"
	// errTelegramApprovalWrongUser is a tap by anyone but the allowed user.
	errTelegramApprovalWrongUser telegramApprovalResolveError = "approval belongs to another user"
)

// telegramApprovalAllowedUser peeks at the allowed user of a live
// approval without claiming it (the Slack wrong-user note needs the
// name; the claim itself returns no entry on failure).
func (r *Registry) telegramApprovalAllowedUser(token, connectionID string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.telegramSweepApprovals(r.now())
	entry, ok := r.telegramApprovals[token]
	if !ok || entry.connectionID != connectionID {
		return "", false
	}
	return entry.allowedUserID, true
}

// telegramResolveApproval claims one pending approval by token (Bun
// #action's #approvals lookup): the entry must exist and be fresh,
// belong to this connection, and the actor must be the allowed user
// ("" means host-only: no chat user may answer). A claimed entry is
// marked answered and both tokens are deleted, so a second tap finds
// nothing. The caller answers the ACP request and edits the card.
func (r *Registry) telegramResolveApproval(token, connectionID, actorID string) (*telegramPendingApproval, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.telegramSweepApprovals(r.now())
	entry, ok := r.telegramApprovals[token]
	if !ok {
		return nil, errTelegramApprovalUnknown
	}
	if entry.connectionID != connectionID {
		return nil, errTelegramApprovalWrongConnection
	}
	if entry.allowedUserID == "" || actorID != entry.allowedUserID {
		return nil, errTelegramApprovalWrongUser
	}
	if entry.answered {
		return nil, errTelegramApprovalUnknown
	}
	entry.answered = true
	for key, candidate := range r.telegramApprovals {
		if candidate == entry {
			delete(r.telegramApprovals, key)
		}
	}
	return entry, nil
}

// telegramApprovalOutcome renders the outcome line of a resolved
// card (Bun #action: approvedBy/deniedBy with the actor's mention,
// requestInactive when the ACP answer failed). The mention stays
// "@<id>": the HTML renderer links it to tg://user with the
// remembered name, like Bun's adapter.mention.
func telegramApprovalOutcome(decision, actorID string, ok bool) string {
	if !ok {
		return telegramRequestInactiveText
	}
	if decision == "accept" {
		return fmt.Sprintf("Approved by @%s.", actorID)
	}
	return fmt.Sprintf("Denied by @%s.", actorID)
}
