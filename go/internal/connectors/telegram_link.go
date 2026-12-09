package connectors

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

// Telegram /start link — creating the connection from the link code
// (Bun MessagingService.#linkTelegramChat, messaging-service.ts:1072,
// fork pin e65d5921e7; lease in connectTelegramChat, :930-949).
//
// Bun's link flow, in order:
//  1. ensureConnection("telegram", chatId, title) — a row in
//     projection_messaging_connections (id messaging-<uuid>,
//     enabled 0); an existing row is returned as-is.
//  2. #stopConnection — drops the live entry and stops its transport
//     (a no-op when nothing is live).
//  3. ingress.telegram.call(botId, "getMe", {}) — the failure is
//     swallowed (Effect.catch(() => Effect.succeed({}))); botUsername
//     is me.username when present.
//  4. #credentials.set(connectionId, {botId, chatId, chatTitle,
//     botUsername?}) — sealed in openbot-messaging-credentials-v1.json
//     under the opaque messaging-<uuid> connection id.
//  5. updateConnection(connectionId, {enabled: true, workspaceName:
//     title, botUserId: botId, appId: botId, lastErrorCode: null,
//     orchestratorAgentId}) — the orchestrator is the record's own,
//     else the platform's shared one (#platformOrchestrator).
//  6. #startConnection — builds the live adapter + transport from
//     the telegram driver (required credential: botId).
//  7. #endTelegramLinkLease — clears the TTL timer and releases the
//     ingress hold.
//  8. The live adapter posts the "telegram linked" status message
//     when a live entry exists.
//
// The code is NEVER matched against the lease: #linkTelegramChat
// takes (botId, chatId, title) — no code parameter — and
// telegramLink(update) validates only the shape (/start <code>, code
// ^[A-Za-z0-9_-]{32,64}$). The code is minted server-side by
// CentralAuth createLink; the host trusts the update because it
// arrives on the authenticated ingress socket. The lease is only the
// ingress hold plus its TTL timer: connect ends any previous lease,
// acquires the ingress and arms a timer for TELEGRAM_LINK_CODE_TTL_
// SECONDS (15*60); the timer, a successful link, or a readiness
// failure ends it. A code the host never minted still links when its
// shape is valid — that is Bun behavior, not a hole: it is what lets
// a link minted by another host (same userData) complete here. Gating
// the link on the lease would break that, so Go does not gate either.
//
// Go differences, all documented where they bite:
//   - There is no threads store, so "ensure" is an in-memory
//     connection (disabled until the credentials seal, then enabled
//     + connected) and #startConnection is the transport in
//     telegram_transport.go (driver + delivery handling, wired by
//     the daemon through Registry.TurnRunner): the record reports
//     connected while Bun would derive "connecting" with no live
//     entry. The status post in step 8 is skipped for the same reason.
//   - The daemon holds the telegram ingress for the host lifetime, so
//     the lease has no hold to release; it is kept as the pending-link
//     record (code + expiry) for observability, ended on link or
//     expiry, and pruned lazily (no timer goroutine — expiry is
//     evaluated against Registry.Now, like the pending grants).
//   - Credentials seal under the Go key "telegram:<chatId>"
//     (messagingConnectionID), not Bun's opaque messaging-<uuid>:
//     the reverse mapping needs the threads store and does not work
//     (see messaging_store.go). The values carry the chat id, so a
//     Bun-written telegram record is readable here.
//   - The overview "credentials" field is "saved" once the record is
//     sealed (Bun #summary reports the credential status
//     saved/missing/unreadable); Go's Slack/Discord rows keep their
//     established kind labels ("bot"/"grant").

// telegramLinkCodeTTL is the Bun link-code TTL
// (TELEGRAM_LINK_CODE_TTL_SECONDS = 15*60 in
// packages/contracts/src/signal-protocol/telegram-route.ts).
const telegramLinkCodeTTL = 15 * time.Minute

// telegramLinkLease is one pending Telegram link: the code minted by
// connect and the instant it stops being the pending link. A single
// slot, like Bun's #telegramLinkLease: a new connect ends any
// previous lease first.
type telegramLinkLease struct {
	code      string
	expiresAt time.Time
}

// mintTelegramLinkLease records a pending link for code, ending any
// previous lease first (Bun: connectTelegramChat ends the old lease
// before acquiring). The slot is replaced unconditionally: a new
// connect always supersedes the pending link.
func (r *Registry) mintTelegramLinkLease(code string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.telegramLinkLease = &telegramLinkLease{code: code, expiresAt: r.now().Add(telegramLinkCodeTTL)}
}

// endTelegramLinkLease ends the pending lease when it is the one for
// code (Bun: #endTelegramLinkLease clears the timer and releases the
// hold). A code minted elsewhere — or no lease at all — leaves the
// slot untouched.
func (r *Registry) endTelegramLinkLease(code string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.telegramLinkLease != nil && r.telegramLinkLease.code == code {
		r.telegramLinkLease = nil
	}
}

// pruneTelegramLinkLeaseLocked drops an expired pending lease; call
// with r.mu held.
func (r *Registry) pruneTelegramLinkLeaseLocked() {
	if r.telegramLinkLease != nil && !r.now().Before(r.telegramLinkLease.expiresAt) {
		r.telegramLinkLease = nil
	}
}

// TelegramLinkLease reports the pending link code and its expiry.
// ok is false when no link is pending or the pending link expired.
func (r *Registry) TelegramLinkLease() (code string, expiresAt time.Time, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneTelegramLinkLeaseLocked()
	if r.telegramLinkLease == nil {
		return "", time.Time{}, false
	}
	return r.telegramLinkLease.code, r.telegramLinkLease.expiresAt, true
}

// telegramCredentialValues is the sealed Telegram credential record
// (Bun #credentials.set in #linkTelegramChat, and
// telegramCredentials in telegram-driver.ts): botId, chatId and
// chatTitle always; botUsername only when getMe returned one. No
// secret rides in this record.
func telegramCredentialValues(botID, chatID, title, botUsername string) map[string]string {
	values := map[string]string{
		"botId":     botID,
		"chatId":    chatID,
		"chatTitle": title,
	}
	if botUsername != "" {
		values["botUsername"] = botUsername
	}
	return values
}

// platformOrchestratorLocked returns the orchestrator agent shared by
// a platform's connections, if any (Bun #platformOrchestrator: the
// first connection of the platform with an orchestrator agent that
// still exists). Call with r.mu held.
func (r *Registry) platformOrchestratorLocked(platform Platform) *string {
	for _, conn := range r.connections[platform] {
		if conn.OrchestratorAgentID != nil {
			id := *conn.OrchestratorAgentID
			return &id
		}
	}
	return nil
}

// LinkTelegramChat creates (or re-links) the Telegram connection for
// a /start update — Bun #linkTelegramChat, minus the live transport
// this host does not have yet (see the file header). The connection
// is ensured disabled, getMe runs best-effort for the bot username
// (a failure, or a nil TelegramCall, leaves the username empty, like
// Bun swallowing the getMe failure), the credential record is sealed
// BEFORE the in-memory state moves (a store failure leaves no
// half-created connection, like completeGrant), and only then the
// connection flips to enabled + connected with the bot user id. The
// orchestrator is the record's own, else the platform's shared one.
// The pending-link lease is NOT ended here: the caller knows the
// code (HandleTelegramDelivery ends it after a successful link).
func (r *Registry) LinkTelegramChat(ctx context.Context, botID, chatID, title string) error {
	if strings.TrimSpace(botID) == "" || strings.TrimSpace(chatID) == "" {
		return errInvalid("telegram link needs a bot id and a chat id")
	}

	// getMe runs before the seal so the username rides in the
	// credential record, like Bun. Any failure is swallowed.
	var botUsername string
	if r.TelegramCall != nil {
		if raw, err := r.TelegramCall(ctx, botID, "getMe", json.RawMessage("{}")); err == nil {
			var me struct {
				Username string `json:"username"`
			}
			if json.Unmarshal(raw, &me) == nil {
				botUsername = me.Username
			}
		}
	}

	// Seal before the in-memory state moves.
	if r.CredentialStore != nil {
		if err := r.CredentialStore.SaveCredentials(ctx, messagingConnectionID(PlatformTelegram, chatID), telegramCredentialValues(botID, chatID, title, botUsername)); err != nil {
			return errHost("messaging credential store failed: " + err.Error())
		}
	}

	r.mu.Lock()
	if r.connections[PlatformTelegram] == nil {
		r.connections[PlatformTelegram] = map[string]*MessagingConnection{}
	}
	conn, ok := r.connections[PlatformTelegram][chatID]
	if !ok {
		conn = &MessagingConnection{
			WorkspaceID:   chatID,
			Platform:      PlatformTelegram,
			Enabled:       false,
			State:         "disconnected",
			WorkspaceName: title,
			MissingScopes: []string{},
		}
		r.connections[PlatformTelegram][chatID] = conn
	}
	if conn.OrchestratorAgentID == nil {
		conn.OrchestratorAgentID = r.platformOrchestratorLocked(PlatformTelegram)
	}
	conn.Enabled = true
	conn.State = "connected"
	conn.WorkspaceName = title
	botUserID := botID
	conn.BotUserID = &botUserID
	// "saved": the credential record is sealed (Bun #summary reports
	// the credential status, not a kind label).
	conn.Credentials = "saved"
	// The transport needs the chat title and the bot username (for
	// @mention stripping); the driver is what Registry.Send delivers
	// through. Both are built from the final record, after the lock
	// is released — RegisterDriver locks.
	state := r.telegramChatStateFor(chatID, title)
	state.botUsername = botUsername
	driver := NewTelegramDriver(chatID, botID, title, botUsername, conn.OrchestratorAgentID, nil, r.TelegramCall, r.TelegramSleep, r.Logf)
	r.mu.Unlock()
	r.RegisterDriver(chatID, driver)
	// The opaque connection id lives in the durable connections
	// table (Bun ensureConnection at link): adopt the stored row
	// or mint one. Best-effort — the chat works without it, it is
	// only unreachable by opaque id.
	r.ensureMessagingConnectionID(ctx, PlatformTelegram, chatID, title)
	return nil
}

// HandleTelegramDelivery is the ingress delivery entry point for
// Telegram: it records the delivery (NoteTelegramDelivery) and, when
// the update carries a valid /start link, creates the connection
// from it (Bun #deliverTelegram: a link short-circuits the normal
// delivery path). Any other delivery falls through to the live
// transport (deliverTelegramUpdate): a message for the orchestrator
// agent, a callback action, a removal, or a rename. A link failure
// is logged and swallowed — the delivery path has no route to answer
// to, and the next /start retries the link. A successful link ends
// the pending lease for the code.
//
// MUST run off the ingress read loop: LinkTelegramChat calls
// TelegramCall, which sends a telegram-call on the ingress socket
// and waits for the telegram-call-result — a result only the read
// loop can receive. Calling this synchronously from OnDelivery would
// deadlock the ingress. The daemon wires it on a new goroutine.
func (r *Registry) HandleTelegramDelivery(ctx context.Context, d ingress.Delivery) {
	r.NoteTelegramDelivery(d)
	if d.Linked && d.LinkCode != "" {
		if err := r.LinkTelegramChat(ctx, d.BotID, d.ChatID, d.Title); err != nil {
			if r.Logf != nil {
				r.Logf("connectors: telegram link for chat=%s failed: %v", d.ChatID, err)
			}
			return
		}
		r.endTelegramLinkLease(d.LinkCode)
		return
	}
	r.deliverTelegramUpdate(ctx, d)
}

// leaveTelegramChat asks the bot to leave the chat through the
// ingress (Bun disconnectTelegramChat: ingress.telegram.call(botId,
// "leaveChat", {chat_id})). Best-effort like Bun: a failure only
// warns and never aborts the disconnect. A nil TelegramCall or an
// unparseable chat id skips the call silently.
func (r *Registry) leaveTelegramChat(ctx context.Context, botID, chatID string) {
	if r.TelegramCall == nil {
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(chatID), 10, 64)
	if err != nil {
		return
	}
	params, err := json.Marshal(map[string]any{"chat_id": id})
	if err != nil {
		return
	}
	if _, err := r.TelegramCall(ctx, botID, "leaveChat", params); err != nil && r.Logf != nil {
		r.Logf("connectors: telegram leaveChat failed: %v", err)
	}
}
