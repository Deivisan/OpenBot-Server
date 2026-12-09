// message-client-id-v1 late wrap (lane chat_final): the surgical
// repair for the capability that stayed MISSING even though the
// dedupe producer shipped in lane chat_history.
//
// Diagnosis (daemon boot order, verified at go/internal/daemon/
// daemon.go): WithChatHistoryCapabilities runs at L503, but the
// send handlers it wraps (POST /v1/agent-tasks/start,
// /v1/agent-tasks/send, /v1/agents/{id}/messages) are only
// installed by WithTurnDriver at L639 (teamapi/turns.go:107-128).
// At L503 the wrap in chat_history_caps.go:745-755 finds no
// handlers, wraps nothing, and the announce gate (all three
// patterns wrapped) never fires. Two naive repairs are traps:
//
//  1. Moving WithChatHistoryCapabilities after WithTurnDriver is
//     not enough: WithWelcomeNaming (daemon.go:664) REPLACES the
//     start handler afterwards (welcome_naming.go, agentNaming-
//     StartPattern), silently unwrapping the dedupe for start
//     while the capability stays announced.
//  2. Re-calling WithChatHistoryCapabilities after the driver
//     re-upserts the five direct routes behind the honest-400
//     seam (deps.DirectMessages is nil in the daemon call),
//     clobbering the real direct handlers installed by the
//     direct_wire attach (daemon.go:510-521) while direct-
//     messages stays announced.
//
// WithChatFinalMessageClientID is the targeted late attach: call
// it ONCE, after WithTurnDriver and after every attach that
// replaces the three send handlers (today: after
// WithWelcomeNaming), and it wraps exactly those three current
// handlers with the chat_history dedupe registry (singleflight,
// 24h replay, failures never cached — Bun mailbox userSendKey
// parity) and announces message-client-id-v1 only when all three
// were present. It touches no other route and no other
// capability. It is idempotent per Router: a second call does not
// nest a second registry.
package teamapi

import (
	"sync"
	"time"
)

// chatFinalClientIDPatterns are the three send routes the
// message-client-id-v1 dedupe producer wraps (the same set
// WithChatHistoryCapabilities wraps when it runs late enough).
var chatFinalClientIDPatterns = []string{
	"/v1/agent-tasks/start",
	"/v1/agent-tasks/send",
	"/v1/agents/{id}/messages",
}

// chatFinalClientIDByRouter records, per Router, the dedupe
// registry this helper already installed, so a defensive second
// call is a no-op instead of a nested wrap (the nested registries
// would still be correct — the outer layer replays first — but
// they would split the 4096-key budget and confuse ownership).
// The daemon builds one Router for the process; test routers are
// short-lived and their entries are tiny.
var (
	chatFinalClientIDMu        sync.Mutex
	chatFinalClientIDInstalled = map[*Router]bool{}
)

// WithChatFinalMessageClientID wraps the CURRENT handlers of the
// three send routes with the clientMessageId dedupe registry and
// announces message-client-id-v1 when all three were present and
// wrapped. now overrides the registry clock (tests); nil means
// time.Now. Returns the announced capability names (empty when a
// producer is missing or the wrap was already installed here).
//
// Call order is load-bearing (see the file header): after
// WithTurnDriver and after WithWelcomeNaming (or any later attach
// replacing those handlers). Calling it before the turn driver
// installs the handlers announces nothing — the same honest gate
// as WithChatHistoryCapabilities.
func (r *Router) WithChatFinalMessageClientID(now func() time.Time) []string {
	if r == nil {
		return nil
	}
	chatFinalClientIDMu.Lock()
	already := chatFinalClientIDInstalled[r]
	chatFinalClientIDMu.Unlock()
	if already {
		return nil
	}

	registry := newChatHistoryClientIDRegistry(now)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(ChatHistoryMessageClientIDCap, nil)

	wrapped := map[string]bool{}
	for i := range r.routes {
		if r.routes[i].Handler == nil || r.routes[i].Method != "POST" {
			continue
		}
		for _, pattern := range chatFinalClientIDPatterns {
			if r.routes[i].Pattern == pattern {
				r.routes[i].Handler = registry.wrap(pattern, r.routes[i].Handler)
				wrapped[pattern] = true
			}
		}
	}
	for _, pattern := range chatFinalClientIDPatterns {
		if !wrapped[pattern] {
			return nil
		}
	}

	chatFinalClientIDMu.Lock()
	chatFinalClientIDInstalled[r] = true
	chatFinalClientIDMu.Unlock()

	r.setAnnouncedLocked(ChatHistoryMessageClientIDCap)
	return []string{ChatHistoryMessageClientIDCap}
}

// ChatFinalMessageClientIDInstalled reports whether
// WithChatFinalMessageClientID already wrapped this Router's
// send handlers (the daemon logs it; tests assert the gate).
func (r *Router) ChatFinalMessageClientIDInstalled() bool {
	if r == nil {
		return false
	}
	chatFinalClientIDMu.Lock()
	defer chatFinalClientIDMu.Unlock()
	return chatFinalClientIDInstalled[r]
}
