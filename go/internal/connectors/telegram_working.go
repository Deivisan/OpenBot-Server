// Working status post and Stop button for Telegram turns (Bun
// MessagingService #activity "started"/"progress"/final +
// #deliverFinal + #action in messaging-service.ts and
// TelegramAdapter post/edit/remove/postAnswer in
// telegram-driver.ts, fork pin e65d5921e7).
//
// When a Telegram turn starts, the host posts a working status
// message ("Working on it…") with a Stop button whose callback
// data carries a token (s:<token>, Bun TELEGRAM_CALLBACK_PREFIXES).
// Tapping it interrupts the agent's running turn; only the user
// who started the turn may tap it. When the turn ends, the working
// message is edited into the answer (Bun postAnswer: the edit is
// skipped when the first chunk mentions a user, and then the answer
// is posted as a new message and the working message deleted),
// edited to "Stopped." on interrupt, or deleted when the turn
// fails or answers nothing.
//
// The stop registry is memory-only, like Bun's #stops Map: entries
// live until the turn settles, or 600s after mint (the turn timeout
// is 240s by default, 600s at most, so a token never outlives a
// turn that could still be interrupted). A restart drops the
// registry; a running turn ends on its own timer.

package connectors

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"
)

// Working/stop texts (Bun English source text,
// packages/i18n src/messages/en/status/messaging.ts, verbatim).
const (
	telegramWorkingText = "Working on it…"
	telegramStopText    = "Stop"
	telegramStoppedText = "Stopped."
)

// telegramStopTTL is how long a minted stop token stays resolvable
// (Bun has no registry TTL of its own — the #stops entry lives
// until #forgetPost; the token mirrors the 600s turn timeout so a
// stale token never outlives a turn that could still be
// interrupted).
const telegramStopTTL = 600 * time.Second

// telegramPendingStop is one working status post: the token names
// the turn it can stop.
type telegramPendingStop struct {
	agentID      string
	threadID     string
	connectionID string // Telegram chat id the working post went to
	authorID     string // only this user may tap Stop
	messageID    string // posted working message id, "" until posted
	createdAt    time.Time
}

// telegramStopResolveError names why a stop token did not resolve
// to a live stop.
type telegramStopResolveError string

func (e telegramStopResolveError) Error() string { return string(e) }

const (
	// errTelegramStopUnknown is an unknown or expired token.
	errTelegramStopUnknown telegramStopResolveError = "unknown stop token"
	// errTelegramStopWrongConnection is a token of another chat.
	errTelegramStopWrongConnection telegramStopResolveError = "stop belongs to another connection"
	// errTelegramStopWrongUser is a tap by anyone but the author.
	errTelegramStopWrongUser telegramStopResolveError = "stop belongs to another user"
)

// telegramSweepStops drops expired tokens. Callers hold r.mu.
func (r *Registry) telegramSweepStops(now time.Time) {
	for token, entry := range r.telegramStops {
		if now.Sub(entry.createdAt) > telegramStopTTL {
			delete(r.telegramStops, token)
		}
	}
}

// telegramRegisterStop stores one pending stop under its token.
// Callers hold r.mu.
func (r *Registry) telegramRegisterStop(agentID, threadID, connectionID, authorID string) (string, *telegramPendingStop, error) {
	token, err := telegramCallbackToken()
	if err != nil {
		return "", nil, err
	}
	if r.telegramStops == nil {
		r.telegramStops = map[string]*telegramPendingStop{}
	}
	r.telegramSweepStops(r.now())
	entry := &telegramPendingStop{
		agentID:      agentID,
		threadID:     threadID,
		connectionID: connectionID,
		authorID:     authorID,
		createdAt:    r.now(),
	}
	r.telegramStops[token] = entry
	return token, entry, nil
}

// telegramForgetStop drops one stop token. Callers hold r.mu.
func (r *Registry) telegramForgetStop(token string) {
	if token == "" {
		return
	}
	delete(r.telegramStops, token)
}

// telegramResolveStop claims one pending stop by token (Bun
// #action's #stops lookup): the entry must exist and be fresh,
// belong to this connection, and the actor must be the author. A
// claimed entry is deleted, so a second tap finds nothing.
func (r *Registry) telegramResolveStop(token, connectionID, actorID string) (*telegramPendingStop, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.telegramSweepStops(r.now())
	entry, ok := r.telegramStops[token]
	if !ok {
		return nil, errTelegramStopUnknown
	}
	if entry.connectionID != connectionID {
		return nil, errTelegramStopWrongConnection
	}
	if actorID != entry.authorID {
		return nil, errTelegramStopWrongUser
	}
	delete(r.telegramStops, token)
	return entry, nil
}

// postTelegramWorking posts the working status message for a turn
// that is about to start (Bun "started" activity): the text plus a
// Stop button carrying the minted token. It returns the posted
// message id and the token; on a post failure it returns "" and
// forgets the token, so the turn still runs without a status post.
// The post is a plain message in the thread, not a reply to the
// user's message (Bun linkTarget carries no replyTo).
func (r *Registry) postTelegramWorking(ctx context.Context, driver *TelegramDriver, conn *MessagingConnection, agentID, threadID, threadKey, authorID string) (string, string) {
	r.mu.Lock()
	token, entry, err := r.telegramRegisterStop(agentID, threadID, conn.WorkspaceID, authorID)
	r.mu.Unlock()
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram stop token failed: %v", err)
		}
		return "", ""
	}
	buttons := []TelegramInlineButton{
		{Text: telegramStopText, CallbackData: telegramCallbackPrefixes["stop"] + token},
	}
	messageID, err := driver.PostButtons(ctx, conn.WorkspaceID, threadKey, "", telegramWorkingText, buttons)
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram working post for chat=%s failed: %v", conn.WorkspaceID, err)
		}
		r.mu.Lock()
		r.telegramForgetStop(token)
		r.mu.Unlock()
		return "", ""
	}
	r.mu.Lock()
	entry.messageID = messageID
	r.mu.Unlock()
	return messageID, token
}

// removeTelegramWorking deletes the working status message and
// forgets its stop token (Bun #deliverFinal with no final text:
// remove, else say "noAnswer"). Best-effort: a turn that failed
// must not fail twice because its status post is already gone.
func (r *Registry) removeTelegramWorking(ctx context.Context, driver *TelegramDriver, conn *MessagingConnection, workingID, token string) {
	if workingID == "" {
		r.mu.Lock()
		r.telegramForgetStop(token)
		r.mu.Unlock()
		return
	}
	if err := driver.Remove(ctx, conn.WorkspaceID, workingID); err != nil && r.Logf != nil {
		r.Logf("connectors: telegram working remove for chat=%s failed: %v", conn.WorkspaceID, err)
	}
	r.mu.Lock()
	r.telegramForgetStop(token)
	r.mu.Unlock()
}

// settleTelegramWorking delivers a non-empty turn reply through
// the working status message (Bun postAnswer): the working message
// is edited into the reply, unless the first chunk mentions a user
// — then the reply is posted as a new message and the working
// message deleted. An edit failure falls back the same way. The
// stop token is forgotten either way: the turn is over. It returns
// an error when the reply reached the chat neither way, so the
// caller can react failed instead of done.
func (r *Registry) settleTelegramWorking(ctx context.Context, driver *TelegramDriver, conn *MessagingConnection, workingID, token, threadKey, replyTo, reply string) error {
	defer func() {
		r.mu.Lock()
		r.telegramForgetStop(token)
		r.mu.Unlock()
	}()
	removeWorking := func() {
		if workingID == "" {
			return
		}
		if err := driver.Remove(ctx, conn.WorkspaceID, workingID); err != nil && r.Logf != nil {
			r.Logf("connectors: telegram working remove for chat=%s failed: %v", conn.WorkspaceID, err)
		}
	}
	postReply := func() error {
		if _, err := driver.Post(ctx, conn.WorkspaceID, threadKey, replyTo, reply); err != nil {
			if r.Logf != nil {
				r.Logf("connectors: telegram reply for chat=%s failed: %v", conn.WorkspaceID, err)
			}
			return err
		}
		return nil
	}
	if workingID == "" {
		return postReply()
	}
	first := reply
	if chunks := telegramChunks(reply, telegramChunkLimit); len(chunks) > 0 {
		first = chunks[0]
	}
	if telegramMentionRe.MatchString(first) {
		if err := postReply(); err != nil {
			removeWorking()
			return err
		}
		removeWorking()
		return nil
	}
	if err := driver.Edit(ctx, conn.WorkspaceID, workingID, reply); err != nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram working edit for chat=%s failed, posting as new: %v", conn.WorkspaceID, err)
		}
		if err := postReply(); err != nil {
			removeWorking()
			return err
		}
		removeWorking()
		return nil
	}
	return nil
}

// settleTelegramWorkingStopped edits the working status message to
// the stopped text (Bun finalPost for a cancelled/interrupted turn:
// text "Stopped.", reaction "stopped"). An edit failure deletes it
// instead. With no working message there is nothing to settle.
func (r *Registry) settleTelegramWorkingStopped(ctx context.Context, driver *TelegramDriver, conn *MessagingConnection, workingID, token string) {
	defer func() {
		r.mu.Lock()
		r.telegramForgetStop(token)
		r.mu.Unlock()
	}()
	if workingID == "" {
		return
	}
	if err := driver.Edit(ctx, conn.WorkspaceID, workingID, telegramStoppedText); err != nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram stopped edit for chat=%s failed: %v", conn.WorkspaceID, err)
		}
		if err := driver.Remove(ctx, conn.WorkspaceID, workingID); err != nil && r.Logf != nil {
			r.Logf("connectors: telegram working remove for chat=%s failed: %v", conn.WorkspaceID, err)
		}
	}
}

// resolveTelegramStop resolves one stop tap against the pending-stop
// registry (Bun MessagingService.#action, stop branch): the token
// must exist, belong to this chat, and the actor must be the author.
// A resolved tap interrupts the agent's running turn; an unknown
// or foreign tap is answered and dropped with nothing edited (Bun
// returns silently for a stop with no live token — unlike approvals,
// there is no "no longer active" edit). A tap by anyone but the
// author is dropped too: Bun posts a private "only the requester"
// note, and this host has no private-message path yet (same
// deviation as approvals).
func (r *Registry) resolveTelegramStop(ctx context.Context, conn *MessagingConnection, action *telegramInboundAction) {
	entry, err := r.telegramResolveStop(action.token, conn.WorkspaceID, action.actorID)
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram stop tap for chat=%s ignored: %v", conn.WorkspaceID, err)
		}
		return
	}
	if r.TurnInterrupt == nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram stop tap for chat=%s ignored: no turn interrupter wired", conn.WorkspaceID)
		}
		return
	}
	if stopped := r.TurnInterrupt(ctx, entry.agentID); !stopped && r.Logf != nil {
		r.Logf("connectors: telegram stop tap for chat=%s: no turn running for agent=%s", conn.WorkspaceID, entry.agentID)
	}
}

// telegramCallbackToken mints one callback token (Bun token():
// 16 random bytes, hex). Approvals and stops share it.
func telegramCallbackToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
