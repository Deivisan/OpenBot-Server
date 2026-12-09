// Package push implements the Go host's push notification service: the
// Android (and iOS) phone registrations, the sealed relay sender and the
// held/away end-of-turn delivery semantics.
//
// Sources of truth (see docs/go-migration-prompt.md, P3 item 2):
//   - Bun service: src/main/push-notifications.ts (fork, pin e65d5921e7) —
//     the PushNotificationService: registrations, held events, flush, resend.
//   - Registration store: src/main/push-notification-store.ts — the flat
//     JSON file openbot-push-notifications-v1.json in userData.
//   - Seal: packages/team-client/src/push-notification-seal.ts over
//     packages/team-client/src/live-activity-seal.ts — HMAC-SHA256 key
//     derivation and an HMAC stream cipher with a 16-byte tag. Pure stdlib
//     (crypto/hmac, crypto/sha256): no new dependency.
//   - Relay: src/main/central-auth-manager.ts CentralAuth.sendPushNotification
//     — POST /v2/remote/hosts/{hostId}/android-notification (or
//     /notification) with {machineToken, ...push}; HTTP 410 means the phone
//     is gone. The headless host holds no FCM keys.
//
// Scope: this package owns registrations, sealing, the relay sender and the
// held/away delivery state machine. It does NOT build notification titles or
// bodies from agent events (that needs the agent runtime, i18n and the
// notification-rules engine, which have no producer in the Go host yet):
// the daemon hands the service pre-built Notices, exactly the unit the
// Bun service seals and sends. Live activities, sign-in waits, workflow
// notices and notification rules stay unwired, as in the Bun headless host.
package push

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// ThreadsCapability is the capability a registration must announce for
// thread notices to reach it (push-notification-threads-v1.ts). The
// app declares it when it supports thread replies.
const ThreadsCapability = "push-notification-threads-v1"

// Kind is a push notification kind (push-notification-seal.ts).
type Kind string

const (
	KindReply    Kind = "reply"
	KindFailed   Kind = "failed"
	KindInput    Kind = "input"
	KindApproval Kind = "approval"
	KindBrowser  Kind = "browser"
	KindSignIn   Kind = "sign-in"
	KindWorkflow Kind = "workflow"
)

// ValidKind reports whether k is a known notification kind.
func ValidKind(k Kind) bool {
	switch k {
	case KindReply, KindFailed, KindInput, KindApproval, KindBrowser, KindSignIn, KindWorkflow:
		return true
	}
	return false
}

// Level is a push notification level (push-notifications-v1.ts).
type Level string

const (
	LevelAll     Level = "all"
	LevelNeedsMe Level = "needs-me"
)

// Sound is a push notification sound (push-notifications-v1.ts).
// "none" means silent (sent as JSON null in the relay request).
type Sound string

const (
	SoundOpenbot Sound = "openbot"
	SoundWarm    Sound = "warm"
	SoundMech    Sound = "mech"
	SoundBubble  Sound = "bubble"
	SoundPress   Sound = "press"
	SoundDefault Sound = "default"
	SoundNone    Sound = "none"
)

// ValidSound reports whether s is a known notification sound.
func ValidSound(s Sound) bool {
	switch s {
	case SoundOpenbot, SoundWarm, SoundMech, SoundBubble, SoundPress, SoundDefault, SoundNone:
		return true
	}
	return false
}

// Timing constants from push-notifications.ts.
const (
	// HeldEventTTL is how long a held event stays deliverable (HELD_EVENT_MS).
	HeldEventTTL = 5 * time.Minute
	// HeldEventLimit is the maximum held events kept per registration
	// (HELD_EVENT_LIMIT).
	HeldEventLimit = 20
	// HeldFlushDelay is the delay between a disconnect and the flush of
	// held events (HELD_FLUSH_DELAY_MS).
	HeldFlushDelay = 3 * time.Second
	// VoiceCallQuiet is how long a voice call suppresses pushes for its
	// agents/threads (PUSH_NOTIFICATION_VOICE_CALL_QUIET_MS).
	VoiceCallQuiet = 3 * time.Minute
	// DefaultAwayAfter is the default desktop-use window after which a
	// member counts as away (DESKTOP_USE_MS).
	DefaultAwayAfter = 30 * time.Second
)

// DefaultResendDelays are the waits between send retries
// (RESEND_DELAYS_MS: 10s, then 60s; after that the failure is logged).
var DefaultResendDelays = []time.Duration{10 * time.Second, 60 * time.Second}

// SealedLimit is the maximum sealed payload length the relay accepts
// (NOTIFICATION_SEALED_LIMIT).
const SealedLimit = 3600

// Registration is the iOS phone registration
// (PushNotificationRegistration, push-notifications-v1.ts).
type Registration struct {
	ServerID              string  `json:"serverId"`
	Token                 *string `json:"token"`
	Environment           string  `json:"environment"`
	Secret                string  `json:"secret"`
	Locale                string  `json:"locale"`
	Away                  bool    `json:"away"`
	Level                 Level   `json:"level"`
	MutedUntil            *int64  `json:"mutedUntil"`
	Preview               bool    `json:"preview"`
	Sound                 Sound   `json:"sound"`
	LiveActivityStartedAt *int64  `json:"liveActivityStartedAt"`
}

// AndroidRegistration is the Android phone registration
// (AndroidPushNotificationRegistration,
// push-notifications-android-v1.ts). Unlike iOS, the token is required
// and there is no environment or live-activity field.
type AndroidRegistration struct {
	ServerID   string `json:"serverId"`
	Token      string `json:"token"`
	Secret     string `json:"secret"`
	Locale     string `json:"locale"`
	Away       bool   `json:"away"`
	Level      Level  `json:"level"`
	MutedUntil *int64 `json:"mutedUntil"`
	Preview    bool   `json:"preview"`
	Sound      Sound  `json:"sound"`
}

// Viewer identifies the member/session a registration belongs to.
type Viewer struct {
	MemberID     string
	Protocol     int
	Capabilities map[string]bool
}

// Notice is one deliverable push event: a pre-built title/body the service
// seals and sends. The daemon builds Notices from agent events (turn
// completed, input requested, approval, browser takeover, error); the
// notification content itself (wording, agent names, answer preview) lives
// with the caller, as in the Bun service where #deliver consults the agent
// runtime. RequestID is set for input/approval/browser notices so a later
// ResolveRequest can drop the matching held event. UnreadCount is the
// caller-supplied snapshot of unread messages for the member at send time
// (Server #24, badge): the source is the caller's thread read state, not
// this package — the service never computes it. Zero means none (or
// unknown) and is omitted from the sealed payload; a negative value is
// clamped to zero. A held notice keeps the count from when Notify was
// called; the daemon re-notifies instead of reusing a stale held count
// when freshness matters.
type Notice struct {
	AgentID  string
	ThreadID string // "" means no thread
	// Thread marks a notice reporting a turn completed in a thread
	// (Bun `thread-turn-completed`): only thread notices are subject
	// to the thread gate in reachesLocked. Notices without a thread
	// (sign-in, workflow, thread-less errors) are never gated.
	Thread bool
	// Routine marks a notice reporting a turn completed by a routine
	// run (Bun `thread-turn-completed.routine`). Routine notices bypass
	// the thread gate: the routine was asked to run, so its answer is
	// wanted even when thread replies are off.
	Routine          bool
	Kind             Kind
	Title            string
	Body             string
	RequestID        string // "" when the notice answers no pending request
	MessageID        string // optional, only with PreviewText
	CreatedAt        string // RFC3339, optional
	PreviewText      string // optional
	PreviewTruncated bool
	UnreadCount      int // unread-message count snapshot; 0 omits the field
}

// Content is the sealed payload (PushNotificationContent).
// Field order matches the TypeScript JSON.stringify insertion order so the
// sealed bytes are identical to the Bun host's for the same input.
// UnreadCount is the additive badge field (Server #24): the unread-message
// count the app renders as the notification number. It is appended last
// and omitted when zero, so payloads without a count serialize exactly
// like the Bun host's (old clients decode them unchanged) and old
// payloads without the field decode here with UnreadCount 0. The
// TypeScript interface has no such field yet — the app-side consumer
// (openPushNotification) is a fork change; until it lands, the field
// travels sealed but unread. A negative count is never sealed: it is
// clamped to zero by noticeContent/OpenSealed.
type Content struct {
	ServerID         string  `json:"serverId"`
	AgentID          string  `json:"agentId"`
	ThreadID         *string `json:"threadId"`
	Kind             Kind    `json:"kind"`
	Title            string  `json:"title"`
	Body             string  `json:"body"`
	MessageID        string  `json:"messageId,omitempty"`
	CreatedAt        string  `json:"createdAt,omitempty"`
	PreviewText      string  `json:"previewText,omitempty"`
	PreviewTruncated bool    `json:"previewTruncated,omitempty"`
	UnreadCount      int     `json:"unreadCount,omitempty"`
}

// Logger is the failure log sink. The Bun service warns on every failed
// send and every failed registration save; without a logger a failed send
// is silent, so the service defaults to the standard logger when Logger
// is nil.
type Logger interface {
	Warn(msg string, args ...any)
}

// Options configures a Service. Store and Send are required; the rest have
// safe defaults. The func hooks mirror the Bun constructor closures: they
// are the team-store lookups the daemon wires at integration time.
type Options struct {
	// Store persists registrations. Required.
	Store RegistrationStore
	// Send delivers a sealed relay request. Required.
	Send RelaySender
	// HostID returns the server id for relay calls (team store identity).
	// Empty means the remote host credential is unavailable and every
	// send fails, as in the Bun host.
	HostID func() string
	// MemberActive reports whether a member is still active; an inactive
	// member's registration is removed. Nil means always active.
	MemberActive func(memberID string) bool
	// HiddenAgentIDs returns the agents hidden from a member (never
	// notified). Nil means none hidden.
	HiddenAgentIDs func(protocol int, capabilities map[string]bool, memberID string) map[string]bool
	// LastUseElsewhere returns the last time (unix milliseconds) the member
	// used the app on another session, or false when never. Nil means never.
	LastUseElsewhere func(memberID, sessionID string) (int64, bool)
	// AtHostComputer reports whether the member is active at the host
	// computer. Nil means false.
	AtHostComputer func(memberID string, awayAfterMs int64) bool
	// Seen reports whether a held notice was already seen (read state);
	// used only by flush. Nil means nothing is seen.
	Seen func(n Notice) bool
	// AwayAfterMs is the desktop-use window (default DefaultAwayAfter).
	AwayAfterMs int64
	// ResendDelays overrides DefaultResendDelays (tests use ~1ms).
	ResendDelays []time.Duration
	// FlushDelay overrides HeldFlushDelay (tests use ~1ms).
	FlushDelay time.Duration
	// Now returns unix milliseconds; defaults to time.Now.
	Now func() int64
	// Random returns n random bytes for the seal nonce; defaults to
	// crypto/rand.
	Random func(n int) ([]byte, error)
	// Logger receives every failure warning; nil uses the standard logger.
	Logger Logger
	// Rules, when set, gates delivery by the member's saved
	// notification rules (notif_rules_push.go); nil = legacy path.
	Rules RulesGate
}

// RegistrationStore persists registrations (the Bun store's list/replace).
type RegistrationStore interface {
	List() []StoredRegistration
	Replace([]StoredRegistration) error
}

// heldEvent is a notice held while the phone is connected and not away.
type heldEvent struct {
	notice Notice
	at     int64 // unix milliseconds
}

// voiceCall suppresses pushes for its agents/threads until a deadline.
type voiceCall struct {
	agentIDs  map[string]bool
	threadIDs map[string]bool
	until     int64 // unix milliseconds
}

// registration is the runtime state of one phone registration.
type registration struct {
	stored       StoredRegistration
	value        regValue // decoded registration value
	capabilities map[string]bool
	connected    bool
	held         []heldEvent
	flushTimer   *time.Timer
}

// Service is the push notification service (PushNotificationService).
type Service struct {
	opts          Options
	now           func() int64
	random        func(n int) ([]byte, error)
	logger        Logger
	mu            sync.Mutex
	running       bool
	registrations map[string]*registration
	voiceCalls    map[string]voiceCall
	wg            sync.WaitGroup
}

// HasRegistrationForMember reports whether any stored registration
// belongs to the member (computer-activity phones producer).
func (s *Service) HasRegistrationForMember(memberID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, reg := range s.registrations {
		if reg.stored.MemberID == memberID {
			return true
		}
	}
	return false
}

// New validates opts and returns a Service. Store and Send are required.
func New(opts Options) (*Service, error) {
	if opts.Store == nil {
		return nil, fmt.Errorf("push: Store is required")
	}
	if opts.Send == nil {
		return nil, fmt.Errorf("push: Send is required")
	}
	now := opts.Now
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	random := opts.Random
	if random == nil {
		random = randomBytes
	}
	logger := opts.Logger
	if logger == nil {
		logger = stdLogger{}
	}
	// Defaults for AwayAfterMs, ResendDelays and FlushDelay are applied
	// at the use sites (reachesLocked, sendWithRetry,
	// scheduleFlushLocked), so a zero value means "use the default".
	return &Service{
		opts:          opts,
		now:           now,
		random:        random,
		logger:        logger,
		registrations: make(map[string]*registration),
		voiceCalls:    make(map[string]voiceCall),
	}, nil
}

// Start loads the stored registrations (disconnected) and marks the
// service running. Registrations only register once the service runs.
func (s *Service) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = true
	for _, stored := range s.opts.Store.List() {
		if _, ok := s.registrations[stored.SessionID]; ok {
			continue
		}
		if reg, ok := decodeStored(stored); ok {
			s.registrations[stored.SessionID] = reg
		}
	}
}

// Stop drops held events, clears registrations and stops delivery.
func (s *Service) Stop() {
	s.mu.Lock()
	for _, reg := range s.registrations {
		s.clearFlushLocked(reg)
		reg.held = nil
	}
	s.registrations = make(map[string]*registration)
	s.voiceCalls = make(map[string]voiceCall)
	s.running = false
	s.mu.Unlock()
	s.wg.Wait()
}

// Wait blocks until all in-flight deliveries finish. Tests use it to
// observe async sends deterministically.
func (s *Service) Wait() { s.wg.Wait() }

// Register adds (or replaces) a phone registration. A registration for a
// session that already exists keeps its held events and threadReplies
// choice. A token already used by another session removes that session's
// registration. An invalid secret fails with an error, mirroring the Bun
// "The notification secret is not valid."
func (s *Service) Register(sessionID string, viewer Viewer, target StoredRegistration) error {
	if target.SessionID != sessionID {
		return fmt.Errorf("push: registration session %q does not match %q", target.SessionID, sessionID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		return nil
	}
	previous := s.registrations[sessionID]
	value, err := decodeValue(target)
	if err != nil {
		return err
	}
	if _, err := DecodeSecret(value.secret); err != nil {
		return fmt.Errorf("push: the notification secret is not valid")
	}
	stored := target
	stored.MemberID = viewer.MemberID
	stored.Protocol = viewer.Protocol
	stored.Capabilities = capabilityList(viewer.Capabilities)
	if previous != nil {
		if previous.stored.ThreadReplies != nil {
			stored.ThreadReplies = previous.stored.ThreadReplies
		}
		s.clearFlushLocked(previous)
	}
	reg, ok := decodeStored(stored)
	if !ok {
		return fmt.Errorf("push: the notification secret is not valid")
	}
	reg.connected = true
	if previous != nil {
		reg.held = previous.held
	}
	s.registrations[sessionID] = reg
	if value.away {
		s.scheduleFlushLocked(reg)
	} else {
		s.dropHeldLocked(reg)
	}
	if value.token != nil {
		for other, otherReg := range s.registrations {
			if other == sessionID {
				continue
			}
			if otherReg.value.token != nil && *otherReg.value.token == *value.token {
				s.clearFlushLocked(otherReg)
				delete(s.registrations, other)
			}
		}
	}
	s.saveLocked()
	return nil
}

// SetThreadReplies toggles thread replies for a registration.
func (s *Service) SetThreadReplies(sessionID string, replies bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		return
	}
	reg, ok := s.registrations[sessionID]
	if !ok || (reg.stored.ThreadReplies != nil && *reg.stored.ThreadReplies == replies) {
		return
	}
	reg.stored.ThreadReplies = &replies
	s.saveLocked()
}

// SetVoiceCall marks a voice call for a session; pushes for its agents and
// threads stay quiet until VoiceCallQuiet passes. Empty lists clear it.
func (s *Service) SetVoiceCall(sessionID string, agentIDs, threadIDs []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(agentIDs) == 0 || len(threadIDs) == 0 {
		delete(s.voiceCalls, sessionID)
		return
	}
	agents := make(map[string]bool, len(agentIDs))
	for _, id := range agentIDs {
		agents[id] = true
	}
	threads := make(map[string]bool, len(threadIDs))
	for _, id := range threadIDs {
		threads[id] = true
	}
	s.voiceCalls[sessionID] = voiceCall{agentIDs: agents, threadIDs: threads, until: s.now() + VoiceCallQuiet.Milliseconds()}
}

// Disconnected marks a session's path lost: held events flush to a push.
func (s *Service) Disconnected(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reg, ok := s.registrations[sessionID]
	if !ok {
		return
	}
	reg.connected = false
	s.scheduleFlushLocked(reg)
}

// Reconnected marks a session's path back: a connected, not-away phone
// drops held events (the user saw them in the app).
func (s *Service) Reconnected(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reg, ok := s.registrations[sessionID]
	if !ok {
		return
	}
	reg.connected = true
	if !reg.value.away {
		s.dropHeldLocked(reg)
	}
}

// Remove drops a session's held events and deletes its registration.
func (s *Service) Remove(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		return
	}
	reg, ok := s.registrations[sessionID]
	if !ok {
		return
	}
	s.dropHeldLocked(reg)
	delete(s.registrations, sessionID)
	s.saveLocked()
}

// ResolveRequest drops held events answering a resolved input/approval/
// browser request (agent-input-resolved, browser-takeover-resolved).
func (s *Service) ResolveRequest(agentID, requestID string) {
	if requestID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, reg := range s.registrations {
		kept := reg.held[:0]
		for _, item := range reg.held {
			if item.notice.AgentID == agentID && item.notice.RequestID == requestID {
				continue
			}
			kept = append(kept, item)
		}
		reg.held = kept
	}
}

// Notify delivers a notice to every registration it reaches. Delivery is
// asynchronous (one goroutine per send, like the Bun forked fibers);
// Wait observes completion.
func (s *Service) Notify(ctx context.Context, n Notice) {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	targets := s.reachingLocked(n, s.now())
	s.mu.Unlock()
	for _, reg := range targets {
		s.wg.Add(1)
		go func(reg *registration) {
			defer s.wg.Done()
			s.sendWithRetry(ctx, reg, n)
		}(reg)
	}
}

// Flush delivers a session's held events that are still fresh and unseen.
func (s *Service) Flush(ctx context.Context, sessionID string) {
	s.mu.Lock()
	reg, ok := s.registrations[sessionID]
	if !ok {
		s.mu.Unlock()
		return
	}
	if !reg.value.away && reg.connected {
		s.mu.Unlock()
		return
	}
	now := s.now()
	held := freshHeld(reg.held, now)
	reg.held = nil
	s.mu.Unlock()
	for _, item := range held {
		if s.opts.Seen != nil && s.opts.Seen(item.notice) {
			continue
		}
		s.wg.Add(1)
		go func(item heldEvent) {
			defer s.wg.Done()
			s.sendWithRetry(ctx, reg, item.notice)
		}(item)
	}
}

// reachingLocked returns the registrations a notice reaches. A notice
// reaches a registration unless it is held (connected and not away), the
// phone is muted, the member is inactive, the agent is hidden, the member
// used the app elsewhere recently, or the member is at the host computer.
func (s *Service) reachingLocked(n Notice, now int64) []*registration {
	var targets []*registration
	for _, reg := range s.registrations {
		if !s.reachesLocked(reg, n, now) {
			continue
		}
		targets = append(targets, reg)
	}
	return targets
}

func (s *Service) reachesLocked(reg *registration, n Notice, now int64) bool {
	stored := reg.stored
	value := reg.value
	// Thread gate (push-notifications.ts target filter): a non-routine
	// thread notice reaches a registration only when it announced the
	// threads capability and has not opted out with threadReplies set
	// to false. It runs first so a gated-out notice is dropped, never
	// held: the Bun filter runs before #reaches, so a suppressed notice
	// never becomes a held event to flush later. The Bun
	// notification-rules exception (rules capability + member rules)
	// has no producer in this host — there is no rules engine — so it
	// never applies here.
	if n.Thread && !n.Routine {
		if !reg.capabilities[ThreadsCapability] {
			return false
		}
		if stored.ThreadReplies != nil && !*stored.ThreadReplies && !RulesThreadExempt(s.opts.Rules, reg.capabilities, stored.MemberID, n, now) {
			return false
		}
	}
	if call, ok := s.voiceCalls[stored.SessionID]; ok {
		if call.until <= now {
			delete(s.voiceCalls, stored.SessionID)
		} else if call.agentIDs[n.AgentID] && call.threadIDs[n.ThreadID] {
			return false
		}
	}
	if !value.away && reg.connected {
		s.holdLocked(reg, n, now)
		return false
	}
	// iOS with no device token cannot receive a push (the Bun #deliver
	// skips it); Android always has a token (validated at register).
	if !value.android && value.token == nil {
		return false
	}
	if value.mutedUntil != nil && *value.mutedUntil*1000 > now {
		return false
	}
	if s.opts.MemberActive != nil && !s.opts.MemberActive(stored.MemberID) {
		s.removeLocked(reg)
		return false
	}
	if s.opts.HiddenAgentIDs != nil {
		if hidden := s.opts.HiddenAgentIDs(stored.Protocol, reg.capabilities, stored.MemberID); hidden[n.AgentID] {
			return false
		}
	}
	awayAfter := s.opts.AwayAfterMs
	if rulesMS, gated, present := RulesAwayAfter(s.opts.Rules, stored.MemberID, n, now, false); present {
		if !gated {
			return true
		}
		awayAfter = rulesMS
	} else if awayAfter == 0 {
		awayAfter = DefaultAwayAfter.Milliseconds()
	}
	var used int64 = -1
	var usedOK bool
	if s.opts.LastUseElsewhere != nil {
		used, usedOK = s.opts.LastUseElsewhere(stored.MemberID, stored.SessionID)
	}
	if usedOK && now-used < awayAfter {
		return false
	}
	if s.opts.AtHostComputer != nil && s.opts.AtHostComputer(stored.MemberID, awayAfter) {
		return false
	}
	return true
}

// sendWithRetry seals the notice and sends it through the relay,
// retrying on failure and logging the failure when retries run out.
// A "gone" result removes the registration.
func (s *Service) sendWithRetry(ctx context.Context, reg *registration, n Notice) {
	if !s.rulesAllowForSend(s.opts.Rules, reg, n, s.now()) {
		return
	}
	hostID := ""
	if s.opts.HostID != nil {
		hostID = s.opts.HostID()
	}
	if hostID == "" {
		s.logger.Warn("Push notification was not sent: the remote host credential is unavailable. Register the host again.")
		return
	}
	keys, err := DeriveKeysFromSecret(reg.value.secret)
	if err != nil {
		s.logger.Warn("Push notification was not sent: the notification secret is not valid.")
		return
	}
	content := noticeContent(reg, n)
	sealed, err := SealFitted(content, keys, s.random)
	if err != nil {
		s.logger.Warn("Push notification was not sent: %v", err)
		return
	}
	req := relayRequest(reg, sealed, s.now()/1000)
	delays := s.opts.ResendDelays
	if delays == nil {
		delays = DefaultResendDelays
	}
	for attempt := 0; ; attempt++ {
		result, err := s.opts.Send.Send(ctx, hostID, req)
		if err == nil {
			if result == SendGone {
				s.mu.Lock()
				if current, ok := s.registrations[reg.stored.SessionID]; ok && current == reg {
					s.removeLocked(reg)
				}
				s.mu.Unlock()
			}
			return
		}
		if attempt >= len(delays) {
			s.logger.Warn("Push notification was not sent: %v", err)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delays[attempt]):
		}
		s.mu.Lock()
		if current, ok := s.registrations[reg.stored.SessionID]; !ok || current != reg {
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
	}
}

// holdLocked appends a notice to a registration's held events, keeping
// only fresh ones (HELD_EVENT_MS) up to the limit (HELD_EVENT_LIMIT).
func (s *Service) holdLocked(reg *registration, n Notice, now int64) {
	held := freshHeld(reg.held, now)
	held = append(held, heldEvent{notice: n, at: now})
	if len(held) > HeldEventLimit {
		held = held[len(held)-HeldEventLimit:]
	}
	reg.held = held
}

// dropHeldLocked clears a registration's held events and flush timer.
func (s *Service) dropHeldLocked(reg *registration) {
	s.clearFlushLocked(reg)
	reg.held = nil
}

// scheduleFlushLocked arms the flush timer when held events exist.
func (s *Service) scheduleFlushLocked(reg *registration) {
	if len(reg.held) == 0 || reg.flushTimer != nil {
		return
	}
	delay := s.opts.FlushDelay
	if delay == 0 {
		delay = HeldFlushDelay
	}
	sessionID := reg.stored.SessionID
	reg.flushTimer = time.AfterFunc(delay, func() {
		s.mu.Lock()
		current, ok := s.registrations[sessionID]
		if !ok || current != reg {
			s.mu.Unlock()
			return
		}
		reg.flushTimer = nil
		s.mu.Unlock()
		s.Flush(context.Background(), sessionID)
	})
}

// clearFlushLocked stops a registration's flush timer.
func (s *Service) clearFlushLocked(reg *registration) {
	if reg.flushTimer != nil {
		reg.flushTimer.Stop()
		reg.flushTimer = nil
	}
}

// removeLocked deletes a registration (held events already dropped by
// the caller when needed) and persists.
func (s *Service) removeLocked(reg *registration) {
	s.clearFlushLocked(reg)
	delete(s.registrations, reg.stored.SessionID)
	s.saveLocked()
}

// saveLocked persists the registrations; a save failure is logged,
// never silent.
func (s *Service) saveLocked() {
	stored := make([]StoredRegistration, 0, len(s.registrations))
	for _, reg := range s.registrations {
		stored = append(stored, reg.stored)
	}
	if err := s.opts.Store.Replace(stored); err != nil {
		s.logger.Warn("Push notification phones were not saved: %v", err)
	}
}

// freshHeld returns held events younger than HeldEventTTL.
func freshHeld(held []heldEvent, now int64) []heldEvent {
	kept := held[:0]
	for _, item := range held {
		if now-item.at < HeldEventTTL.Milliseconds() {
			kept = append(kept, item)
		}
	}
	return kept
}

// noticeContent builds the sealed payload for a notice.
func noticeContent(reg *registration, n Notice) Content {
	var threadID *string
	if n.ThreadID != "" {
		threadID = &n.ThreadID
	}
	content := Content{
		ServerID: reg.value.serverID,
		AgentID:  n.AgentID,
		ThreadID: threadID,
		Kind:     n.Kind,
		Title:    n.Title,
		Body:     n.Body,
	}
	if n.PreviewText != "" {
		content.MessageID = n.MessageID
		content.CreatedAt = n.CreatedAt
		content.PreviewText = n.PreviewText
		content.PreviewTruncated = n.PreviewTruncated
	}
	// A negative count is meaningless; clamp it so it is never sealed.
	if n.UnreadCount > 0 {
		content.UnreadCount = n.UnreadCount
	}
	return content
}

// relayRequest builds the relay request for a sealed payload.
func relayRequest(reg *registration, sealed string, timestamp int64) RelayRequest {
	sound := relaySound(reg.value.sound)
	if reg.value.android {
		return RelayRequest{
			Platform: PlatformAndroid,
			Push: AndroidRelayPush{
				Token:     *reg.value.token,
				SessionID: reg.stored.SessionID,
				Sealed:    sealed,
				Sound:     sound,
				Timestamp: timestamp,
			},
		}
	}
	return RelayRequest{
		Platform: PlatformIOS,
		Push: IOSRelayPush{
			Token:       deref(reg.value.token),
			Environment: reg.value.environment,
			SessionID:   reg.stored.SessionID,
			Sealed:      sealed,
			Sound:       sound,
			Timestamp:   timestamp,
		},
	}
}

// relaySound maps a registration sound to the relay sound: "none" is
// sent as JSON null.
func relaySound(sound Sound) *string {
	if sound == SoundNone {
		return nil
	}
	v := string(sound)
	return &v
}

// capabilityList converts a capability set to a sorted list for storage.
func capabilityList(capabilities map[string]bool) []string {
	list := make([]string, 0, len(capabilities))
	for cap := range capabilities {
		list = append(list, cap)
	}
	// Deterministic order for stable file bytes.
	for i := 0; i < len(list); i++ {
		for j := i + 1; j < len(list); j++ {
			if list[j] < list[i] {
				list[i], list[j] = list[j], list[i]
			}
		}
	}
	return list
}
