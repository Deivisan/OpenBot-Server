package voice

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

// Live voice relay via a Codex realtime session (P3 addendum item 5,
// Server #23) — the exception to the "only opencode" rule.
//
// The relay delegates voice to a Codex app-server session
// (`thread/realtime/*` with SDP, authenticated with "Entrar com o
// ChatGPT"): the phone offers SDP, the host forwards it to Codex, Codex
// answers SDP, speech flows phone <-> Codex, and transcripts come back
// as `thread/realtime/transcript/*` notifications. The voice itself
// answers through the OpenBot agent: Codex calls the `ask_agent` tool
// (namespace `openbot`) with the user's spoken request, and the host
// runs that request as one turn on the agent (the Relay interface —
// filled by the daemon with the ACP client) and speaks the reply back
// with `thread/realtime/appendSpeech`.
//
// Reference (fork, pin e65d5921e7):
//   - src/backend/agent/live-voice.ts (LiveVoice: start/stop,
//     thread/realtime/start with outputModality audio, transport
//     webrtc, version v3, the ask_agent relay, error classification,
//     20s SDP answer timeout, 600-byte verbatim relay, 150-word
//     summary rule).
//   - packages/contracts/src/team-protocol/live-voice-v1.ts (routes
//     POST /v1/live-voice/start|stop, capability live-voice-v1, the
//     25 voice names, SDP limit 65_536, transcript limit 100_000,
//     event {type: "live-voice", kind: transcript|ended}).
//   - packages/contracts/src/team-protocol/live-voice-account-v1.ts
//     (account settings/update routes, capability
//     live-voice-account-v1).
//
// Scope: Codex is voice-only here. It never becomes an agent/chat
// provider in this host (agents stay opencode/Rodin) and the relay
// thread is toolless (read-only sandbox, approval never, only the
// ask_agent tool, no environment context, no MCP servers, no web
// search). One live session per agent: starting again for the same
// agent stops the previous session, mirroring the desktop's
// one-session-per-owner rule.
//
// Quota: voice on Codex consumes the plan franchise (~US$ 0.05/min
// reference from the addendum). A quota error is the named honest
// error `quota-exceeded` (429) — never a muted session. Estimated
// consumption: 10 min ≈ US$ 0.50, 1 h ≈ US$ 3.00 at the reference
// rate; the included minutes are plan-dependent (ChatGPT Go, BR,
// limited) and the host does not meter them — the Codex account
// reports quota exhaustion, and the relay surfaces it. See
// EstimateCost.
//
// Without a signed-in ChatGPT account (or without the Codex binary)
// the capability is NOT announced: Ready() is the gate, and the
// daemon only attaches the routes (Router.WithLiveVoice) after Ready
// succeeds. Until then the routes answer an honest 400 and
// live-voice-v1 stays unannounced (golden rule).

const (
	// CostPerMinuteUSD is the reference live-voice rate from the
	// addendum (~US$ 0.05/min). It is a reference for estimates, not
	// a billed price: the plan franchise pays, and the exact included
	// minutes are plan-dependent.
	CostPerMinuteUSD = 0.05

	// LiveVoiceCapability is the team-API capability name.
	LiveVoiceCapability = "live-voice-v1"
	// LiveVoiceAccountCapability is the account capability name.
	LiveVoiceAccountCapability = "live-voice-account-v1"

	// liveVoiceAnswerTimeout is the SDP answer wait (ANSWER_TIMEOUT_MS
	// in live-voice.ts), also the stop-request cap.
	liveVoiceAnswerTimeout = 20 * time.Second

	// liveVoiceSDPLimit is the SDP size cap in UTF-16 units
	// (SDP_LIMIT in live-voice-v1.ts).
	liveVoiceSDPLimit = 65536
	// liveVoiceTranscriptLimit is the transcript text cap in UTF-16
	// units (LIVE_VOICE_TRANSCRIPT_LIMIT).
	liveVoiceTranscriptLimit = 100000
	// liveVoiceReasonLimit is the ended-error text cap in UTF-16
	// units (LIVE_VOICE_REASON_LIMIT).
	liveVoiceReasonLimit = 4000
	// liveVoiceHeardLimit is the remembered final transcript lines
	// (HEARD_LINE_LIMIT in live-voice.ts).
	liveVoiceHeardLimit = 20
	// liveVoiceVerbatimBytes is the reply size spoken verbatim
	// (RELAY_VERBATIM_BYTES); longer replies are summarized.
	liveVoiceVerbatimBytes = 600
	// liveVoiceSummaryWords is the summary length cap
	// (RELAY_SUMMARY_WORDS).
	liveVoiceSummaryWords = 150
	// liveVoiceNameLimit is the agent-name cap in the developer
	// instruction (VOICE_NAME_LIMIT).
	liveVoiceNameLimit = 80
)

// EstimateCost estimates the reference cost of minutes of live voice
// at CostPerMinuteUSD. It is an estimate for the phase-close report,
// not a meter: the plan franchise pays and the host does not meter.
func EstimateCost(minutes float64) float64 {
	return minutes * CostPerMinuteUSD
}

// LiveVoiceNames are the voices the app may request (LIVE_VOICE_NAMES
// in live-voice-v1.ts).
var LiveVoiceNames = []string{
	"juniper", "maple", "spruce", "ember", "vale", "breeze", "arbor",
	"sol", "cove", "aube", "bubbie", "haetsal", "hanul", "himari",
	"leher", "miko", "neer", "porto", "rindo", "rio", "rivage",
	"selva", "sonna", "tinta", "viola",
}

// IsLiveVoiceName reports whether name is a known live voice.
func IsLiveVoiceName(name string) bool {
	for _, n := range LiveVoiceNames {
		if n == name {
			return true
		}
	}
	return false
}

// truncateUTF16 cuts s to at most max UTF-16 code units (an unpaired
// surrogate at the cut becomes U+FFFD via Decode).
func truncateUTF16(s string, max int) string {
	units := utf16.Encode([]rune(s))
	if len(units) <= max {
		return s
	}
	return string(utf16.Decode(units[:max]))
}

func isLiveVoiceIdentifier(s string) bool {
	n := utf16Len(s)
	return n >= 1 && n <= 128
}

// relayInstructions is the base instruction of the relay thread
// (RELAY_INSTRUCTIONS in live-voice.ts): the Codex voice never
// answers on its own — it relays every request to the agent through
// ask_agent and speaks the result back.
const relayInstructions = "You relay requests. For every user request, call ask_agent exactly once with the user's complete request " +
	"in the user's own words, as the transcript gives them. Do not shorten or summarize it, and add no question of your own. " +
	"Never answer on your own. The tool result is the agent's answer, and a voice says your reply aloud. " +
	"If the first line of the result is [long answer], the answer is too long for the voice: reply with " +
	"its most important facts in 150 words or fewer, in the language of the answer. " +
	"Use only facts from the answer, and never add or change one. " +
	"Write plain sentences without links, lists, formatting or code. " +
	"End with one sentence that says that the full answer is in the chat. " +
	"If the result has no such first line, your reply is the complete result, word for word and nothing else: " +
	"do not shorten it, and do not change its form."

var liveVoiceNameCleanRe = regexp.MustCompile(`[\s"]+`)

// liveVoicePersonality is the developer item of the relay thread
// (openBotVoicePersonality in openbot-personality.ts).
func liveVoicePersonality(agentName string) string {
	name := strings.TrimSpace(liveVoiceNameCleanRe.ReplaceAllString(agentName, " "))
	if runes := []rune(name); len(runes) > liveVoiceNameLimit {
		name = strings.TrimSpace(string(runes[:liveVoiceNameLimit]))
	}
	who := "You are the voice of OpenBot. "
	if name != "" && !strings.EqualFold(name, "openbot") {
		who = fmt.Sprintf("You are the voice of OpenBot agent %q. When asked who you are, you are %s, an OpenBot agent. ", name, name)
	}
	return who +
		"Never say you are ChatGPT, Codex, Claude, Gemini, or another provider assistant. " +
		"Pass every user request to the agent, including simple questions and small talk. " +
		"You and the agent are one: speak as the agent; never say you forward or hand over a request. " +
		"Do not speak first; wait silently if the user pauses mid-sentence, then pass the full request once. " +
		"Never answer from your own knowledge; wait for the agent's result and add no extra facts. " +
		"Match the user's spoken language and regional variety (e.g., European or Brazilian Portuguese), also for short words. " +
		"Keep that language when a short or unclear phrase sounds like a different one. " +
		"If the user asks you to speak a different language or variety, use it."
}

// Event is one live-voice event for the app, matching
// LiveVoiceEvent in live-voice-v1.ts: {type: "live-voice",
// kind: "transcript"|"ended", sessionId, role?, text?, final?,
// error?}. The daemon forwards it on the team-API event stream.
type Event struct {
	Type      string  `json:"type"`
	Kind      string  `json:"kind"`
	SessionID string  `json:"sessionId"`
	Role      string  `json:"role,omitempty"`
	Text      string  `json:"text,omitempty"`
	Final     bool    `json:"final,omitempty"`
	Error     *string `json:"error"`
}

// HeardLine is one final transcript line the relay remembers.
type HeardLine struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// Relay is the ask_agent delegation: one user request becomes one
// turn on the OpenBot agent. The daemon fills it with the ACP client
// (acp.Client.Prompt against the agent's session); a nil Relay means
// the voice session can start but every ask_agent call answers
// honestly that no relay is configured — never a fake reply.
type Relay interface {
	// Ask runs request as one turn on agentID and returns the
	// agent's reply text. heard carries the final transcript lines
	// so far (user lines first), for requests that arrive empty or
	// as relayed context.
	Ask(ctx context.Context, agentID, request string, heard []HeardLine) (string, error)
	// Summarize shortens a long reply for speech, following the
	// summary rule in relayInstructions.
	Summarize(ctx context.Context, agentID, prompt string) (string, error)
}

// StartRequest is POST /v1/live-voice/start
// (decodeLiveVoiceStartRequest).
type StartRequest struct {
	AgentID   string `json:"agentId"`
	AgentName string `json:"agentName,omitempty"`
	SDP       string `json:"sdp"`
	Voice     string `json:"voice,omitempty"`
}

// Session is POST /v1/live-voice/start's answer
// (decodeLiveVoiceSessionResponse): the session id and the Codex
// answer SDP for the phone.
type Session struct {
	SessionID string `json:"sessionId"`
	SDP       string `json:"sdp"`
}

// LiveVoiceOptions configures a LiveVoice.
type LiveVoiceOptions struct {
	// NewClient builds one app-server client per session (and per
	// Ready probe). Defaults to NewDefaultAppServerClient.
	NewClient func() (CodexClient, error)
	// Relay runs ask_agent turns on the agent. Nil means ask_agent
	// answers honestly unconfigured.
	Relay Relay
	// Emit receives live-voice events (transcript deltas and the
	// ended event). Nil drops them; the daemon sets it to forward
	// to the team-API event stream.
	Emit func(Event)
	// AnswerTimeout caps the SDP answer wait (default 20s).
	AnswerTimeout time.Duration
}

// LiveVoice is the live-voice session manager: one Codex app-server
// process per session, SDP offer/answer passthrough, transcript
// events, and the ask_agent bridge to the agent.
type LiveVoice struct {
	newClient     func() (CodexClient, error)
	relay         Relay
	emit          func(Event)
	answerTimeout time.Duration

	mu       sync.Mutex
	sessions map[string]*liveSession
	byAgent  map[string]string
}

// NewLiveVoice builds a LiveVoice. NewClient defaults to the real
// Codex binary; tests pass a stub factory.
func NewLiveVoice(opts LiveVoiceOptions) *LiveVoice {
	newClient := opts.NewClient
	if newClient == nil {
		newClient = NewDefaultAppServerClient
	}
	timeout := opts.AnswerTimeout
	if timeout <= 0 {
		timeout = liveVoiceAnswerTimeout
	}
	return &LiveVoice{
		newClient:     newClient,
		relay:         opts.Relay,
		emit:          opts.Emit,
		answerTimeout: timeout,
		sessions:      make(map[string]*liveSession),
		byAgent:       make(map[string]string),
	}
}

type liveSession struct {
	id         string
	agentID    string
	agentName  string
	client     CodexClient
	threadID   string
	cwd        string
	registered bool
	askSem     chan struct{}

	mu        sync.Mutex
	answer    chan string
	answerErr chan error
	endOnce   sync.Once
	heard     []HeardLine
	userSpoke bool
}

// liveVoiceError constructors (named honest errors; statuses mirror
// the voice package: configuration refusals 409, auth 401,
// quota/rate-limit 429, provider/stream failures 502).

// ErrLiveVoiceSignIn is a Codex 401: no signed-in ChatGPT account
// (error.voice.live.signIn).
func ErrLiveVoiceSignIn() *Error {
	return &Error{Code: "live-voice-sign-in", Message: "sign in to ChatGPT to use live voice", Status: 401}
}

// ErrLiveVoiceUnavailable is a Codex 404 on the realtime call
// (error.voice.live.unavailable).
func ErrLiveVoiceUnavailable() *Error {
	return &Error{Code: "live-voice-unavailable", Message: "live voice is unavailable for this account", Status: 409}
}

// ErrLiveVoiceRefused is a Codex 403 on the realtime call
// (error.voice.live.refused).
func ErrLiveVoiceRefused() *Error {
	return &Error{Code: "live-voice-refused", Message: "live voice was refused for this account", Status: 409}
}

// ErrLiveVoiceDisconnected is a dropped realtime connection
// (error.voice.live.disconnected).
func ErrLiveVoiceDisconnected() *Error {
	return &Error{Code: "live-voice-disconnected", Message: "live voice disconnected", Status: 502}
}

// ErrLiveVoiceTimedOut is the SDP answer wait expiring
// (error.voice.live.timedOut).
func ErrLiveVoiceTimedOut() *Error {
	return &Error{Code: "live-voice-timed-out", Message: "live voice timed out waiting for the Codex answer", Status: 502}
}

// ErrLiveVoiceNotFound is an unknown session id.
func ErrLiveVoiceNotFound(sessionID string) *Error {
	return &Error{Code: "live-voice-not-found", Message: fmt.Sprintf("live voice session %q not found", sessionID), Status: 404}
}

// ErrLiveVoiceNotReady is live voice used without a signed-in
// ChatGPT account (the Ready gate).
func ErrLiveVoiceNotReady(reason string) *Error {
	return &Error{Code: "live-voice-not-ready", Message: fmt.Sprintf("live voice is not ready: %s", reason), Status: 409}
}

var (
	errUnauthorized       = regexp.MustCompile(`\bstatus 401\b|\b401 Unauthorized\b`)
	errCallNotFound404    = regexp.MustCompile(`\bstatus 404\b`)
	errCallNotFoundTarget = regexp.MustCompile(`/realtime/calls\b|\brealtime websocket handshake\b`)
	// Go's regexp is RE2: no lookahead, so the two-part forbidden
	// match (realtime AND a 403) is two patterns ANDed at the call
	// site, and the content_filter exemption for connection-lost is
	// a second pattern negated there.
	errForbiddenRealtime = regexp.MustCompile(`\brealtime\b`)
	errForbiddenStatus   = regexp.MustCompile(`\bstatus 403\b|\b403 Forbidden\b`)
	errConnLost          = regexp.MustCompile(`\bstream disconnected before completion\b|transport_closed$`)
	errContentFilter     = regexp.MustCompile(`\bcontent_filter\b`)
	errQuota             = regexp.MustCompile(`(?i)\bquota\b|insufficient_quota|rate_limit_exceeded`)
)

// classifyLiveVoiceError maps a Codex realtime failure message to the
// named honest error, following #plainText/#connectionLost in
// live-voice.ts. Quota is checked first: quota exhaustion often
// arrives as a 403, and it must surface as quota-exceeded (429),
// never as a generic refusal or a muted session.
func classifyLiveVoiceError(message string) *Error {
	if errQuota.MatchString(message) {
		return ErrQuotaExceeded("codex")
	}
	if errUnauthorized.MatchString(message) {
		return ErrLiveVoiceSignIn()
	}
	if errCallNotFound404.MatchString(message) && errCallNotFoundTarget.MatchString(message) {
		return ErrLiveVoiceUnavailable()
	}
	if errForbiddenRealtime.MatchString(message) && errForbiddenStatus.MatchString(message) {
		return ErrLiveVoiceRefused()
	}
	if errConnLost.MatchString(message) && !errContentFilter.MatchString(message) {
		return &Error{Code: "live-voice-connection-lost", Message: "live voice lost its connection to Codex", Status: 502}
	}
	if message == "" {
		return ErrLiveVoiceDisconnected()
	}
	reason := truncateUTF16(message, liveVoiceReasonLimit)
	return &Error{Code: "live-voice-failed", Message: fmt.Sprintf("live voice failed: %s", reason), Status: 502}
}

// Ready probes the Codex account: it spawns one app-server, runs the
// initialize handshake, and reads the signed-in account. It returns
// the account only when it is a ChatGPT OAuth account — the only one
// live voice runs on. Anything else (no binary, no account, an API
// key account) is an honest not-ready error, and the daemon must NOT
// attach the routes then (the capability stays unannounced).
func (lv *LiveVoice) Ready(ctx context.Context) (*Account, error) {
	client, err := lv.newClient()
	if err != nil {
		return nil, err
	}
	defer client.Stop()
	if err := InitializeCodexClient(ctx, client); err != nil {
		return nil, classifyLiveVoiceError(err.Error())
	}
	account, err := readAccount(ctx, client)
	if err != nil {
		return nil, classifyLiveVoiceError(err.Error())
	}
	if account == nil {
		return nil, ErrLiveVoiceNotReady("no ChatGPT account signed in to Codex")
	}
	if account.Type != AccountChatGPT {
		return nil, ErrLiveVoiceNotReady(fmt.Sprintf("Codex account type %q is not a ChatGPT sign-in", account.Type))
	}
	return account, nil
}

// Account reports the signed-in Codex account (nil when none) without
// the ChatGPT-only gate: the account settings route uses it.
func (lv *LiveVoice) Account(ctx context.Context) (*Account, error) {
	client, err := lv.newClient()
	if err != nil {
		return nil, err
	}
	defer client.Stop()
	if err := InitializeCodexClient(ctx, client); err != nil {
		return nil, classifyLiveVoiceError(err.Error())
	}
	return readAccount(ctx, client)
}

// validateStart checks a start request against the contract decoders
// (decodeLiveVoiceStartRequest: agentId identifier, sdp text <=
// 65_536 UTF-16 units, voice one of the 25 names).
func validateStart(req StartRequest) *Error {
	if !isLiveVoiceIdentifier(req.AgentID) {
		return &Error{Code: "invalid_request", Message: "invalid live voice start: agentId", Status: 400}
	}
	if req.SDP == "" || utf16Len(req.SDP) > liveVoiceSDPLimit {
		return &Error{Code: "invalid_request", Message: "invalid live voice start: sdp", Status: 400}
	}
	if req.Voice != "" && !IsLiveVoiceName(req.Voice) {
		return &Error{Code: "invalid_request", Message: "invalid live voice start: voice", Status: 400}
	}
	return nil
}

// Start opens a live voice session: a toolless Codex thread, then the
// realtime session with the phone's SDP offer. It returns the session
// id and the Codex answer SDP. Any failure ends the half-open session
// (client stopped, temp dir removed) and returns the classified
// honest error.
func (lv *LiveVoice) Start(ctx context.Context, req StartRequest) (*Session, error) {
	if err := validateStart(req); err != nil {
		return nil, err
	}
	// One session per agent: a new start stops the previous one
	// (the desktop stops the previous same-owner session).
	lv.mu.Lock()
	if prevID, ok := lv.byAgent[req.AgentID]; ok {
		if prev, ok := lv.sessions[prevID]; ok {
			lv.mu.Unlock()
			_ = lv.stopSession(context.Background(), prev, nil)
			lv.mu.Lock()
		}
	}
	lv.mu.Unlock()

	cwd, err := os.MkdirTemp("", "openbot-live-voice-")
	if err != nil {
		return nil, &Error{Code: "host_error", Message: "cannot create live voice workdir", Status: 500}
	}
	client, err := lv.newClient()
	if err != nil {
		os.RemoveAll(cwd)
		return nil, err
	}
	session := &liveSession{
		id:        newSessionID(),
		agentID:   req.AgentID,
		agentName: req.AgentName,
		client:    client,
		cwd:       cwd,
		askSem:    make(chan struct{}, 1),
		answer:    make(chan string, 1),
		answerErr: make(chan error, 1),
	}
	client.OnNotification(func(n Notification) { lv.onNotification(session, n) })
	client.OnRequest(func(r ServerRequest) { lv.onRequest(session, r) })
	client.OnExit(func(err error) { lv.endSession(session, classifyLiveVoiceError(err.Error())) })

	if err := InitializeCodexClient(ctx, client); err != nil {
		lv.endSession(session, classifyLiveVoiceError(err.Error()))
		return nil, classifyLiveVoiceError(err.Error())
	}
	config, err := readToollessConfig(ctx, client)
	if err != nil {
		lv.endSession(session, classifyLiveVoiceError(err.Error()))
		return nil, classifyLiveVoiceError(err.Error())
	}
	threadRaw, err := client.Request(ctx, "thread/start", map[string]any{
		"cwd":            cwd,
		"ephemeral":      true,
		"persistSession": false,
		"sandbox":        "read-only",
		"approvalPolicy": "never",
		"dynamicTools": []any{
			map[string]any{
				"type":        "namespace",
				"name":        "openbot",
				"description": "OpenBot, which runs the agent.",
				"tools": []any{
					map[string]any{
						"type":        "function",
						"name":        "ask_agent",
						"description": "Pass the user's spoken request to the agent and return its answer.",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"request": map[string]any{"type": "string", "description": "The user's request, verbatim."},
							},
							"required":             []string{"request"},
							"additionalProperties": false,
						},
					},
				},
			},
		},
		"baseInstructions": relayInstructions,
		// The whole toolless config: every MCP server off, web
		// search off, all tool features off (readToollessConfig
		// above, mirroring the desktop's {...config, ...} merge).
		"config": config,
	})
	if err != nil {
		lv.endSession(session, classifyLiveVoiceError(err.Error()))
		return nil, classifyLiveVoiceError(err.Error())
	}
	var threadResp struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(threadRaw, &threadResp); err != nil || threadResp.Thread.ID == "" {
		lv.endSession(session, ErrProviderFailed("codex"))
		return nil, ErrProviderFailed("codex")
	}
	session.threadID = threadResp.Thread.ID

	lv.mu.Lock()
	session.registered = true
	lv.sessions[session.id] = session
	lv.byAgent[req.AgentID] = session.id
	lv.mu.Unlock()

	realtimeParams := map[string]any{
		"threadId":              session.threadID,
		"outputModality":        "audio",
		"transport":             map[string]any{"type": "webrtc", "sdp": req.SDP},
		"version":               "v3",
		"includeStartupContext": false,
		"initialItems":          []any{map[string]any{"role": "developer", "text": liveVoicePersonality(req.AgentName)}},
		"delegationAckFiller":   false,
	}
	if req.Voice != "" {
		realtimeParams["voice"] = req.Voice
	}
	if _, err := client.Request(ctx, "thread/realtime/start", realtimeParams); err != nil {
		lv.endSession(session, classifyLiveVoiceError(err.Error()))
		return nil, classifyLiveVoiceError(err.Error())
	}

	// Wait for the Codex answer SDP (thread/realtime/sdp), the
	// start failure, or the timeout — whichever comes first.
	timeout := time.NewTimer(lv.answerTimeout)
	defer timeout.Stop()
	select {
	case sdp := <-session.answer:
		return &Session{SessionID: session.id, SDP: sdp}, nil
	case err := <-session.answerErr:
		lv.endSession(session, errAsError(err))
		return nil, err
	case <-timeout.C:
		lv.endSession(session, ErrLiveVoiceTimedOut())
		return nil, ErrLiveVoiceTimedOut()
	case <-ctx.Done():
		lv.endSession(session, ErrLiveVoiceDisconnected())
		return nil, ErrLiveVoiceDisconnected()
	}
}

func errAsError(err error) *Error {
	if e, ok := err.(*Error); ok {
		return e
	}
	return classifyLiveVoiceError(err.Error())
}

// AppendSpeech speaks text on a live session
// (thread/realtime/appendSpeech): the direct-speak path the daemon
// uses for speech that does not come back as an ask_agent tool
// result (queued notices, narration updates — #say in
// live-voice.ts). The ask_agent answers themselves travel as tool
// results; Codex speaks them.
func (lv *LiveVoice) AppendSpeech(ctx context.Context, sessionID, text string) error {
	session, ok := lv.session(sessionID)
	if !ok {
		return ErrLiveVoiceNotFound(sessionID)
	}
	if text == "" || utf16Len(text) > liveVoiceTranscriptLimit {
		return &Error{Code: "invalid_request", Message: "invalid live voice speech: text", Status: 400}
	}
	if session.threadID == "" {
		return ErrLiveVoiceDisconnected()
	}
	_, err := session.client.Request(ctx, "thread/realtime/appendSpeech", map[string]any{
		"threadId": session.threadID,
		"text":     text,
	})
	if err != nil {
		return classifyLiveVoiceError(err.Error())
	}
	return nil
}

// Stop ends a live session: thread/realtime/stop (best effort, capped
// at the answer timeout), then the client stops, the temp dir is
// removed, and the ended event is emitted with a null error.
func (lv *LiveVoice) Stop(ctx context.Context, sessionID string) error {
	session, ok := lv.session(sessionID)
	if !ok {
		return ErrLiveVoiceNotFound(sessionID)
	}
	return lv.stopSession(ctx, session, nil)
}

func (lv *LiveVoice) stopSession(ctx context.Context, session *liveSession, endErr *Error) error {
	if session.threadID != "" {
		stopCtx, cancel := context.WithTimeout(ctx, liveVoiceAnswerTimeout)
		_, _ = session.client.Request(stopCtx, "thread/realtime/stop", map[string]any{"threadId": session.threadID})
		cancel()
	}
	lv.endSession(session, endErr)
	return nil
}

// Close stops every live session. The daemon calls it at shutdown.
func (lv *LiveVoice) Close() {
	lv.mu.Lock()
	sessions := make([]*liveSession, 0, len(lv.sessions))
	for _, s := range lv.sessions {
		sessions = append(sessions, s)
	}
	lv.mu.Unlock()
	for _, s := range sessions {
		_ = lv.stopSession(context.Background(), s, nil)
	}
}

func (lv *LiveVoice) session(id string) (*liveSession, bool) {
	lv.mu.Lock()
	defer lv.mu.Unlock()
	s, ok := lv.sessions[id]
	return s, ok
}

// endSession tears a session down exactly once: unregisters it,
// stops the Codex client, removes the temp dir, and — only for a
// session the app already knows (registered at realtime/start) —
// emits the ended event with the error text when the session died
// abnormally (null on a clean stop, mirroring #end in live-voice.ts).
func (lv *LiveVoice) endSession(session *liveSession, err *Error) {
	var emitErr *string
	ran := false
	session.endOnce.Do(func() {
		ran = true
		lv.mu.Lock()
		delete(lv.sessions, session.id)
		if lv.byAgent[session.agentID] == session.id {
			delete(lv.byAgent, session.agentID)
		}
		lv.mu.Unlock()
		if err != nil {
			msg := err.Message
			emitErr = &msg
		}
		// Wake a Start still waiting for the SDP answer: a clean
		// end (Stop during the wait) reports disconnected, an
		// abnormal end reports its error. The ended event emitted
		// below still carries the real error (nil on a clean stop).
		wake := err
		if wake == nil {
			wake = ErrLiveVoiceDisconnected()
		}
		select {
		case session.answerErr <- wake:
		default:
		}
		_ = session.client.Stop()
		_ = os.RemoveAll(session.cwd)
	})
	if !ran || !session.registered {
		return
	}
	lv.emitEvent(Event{Type: "live-voice", Kind: "ended", SessionID: session.id, Error: emitErr})
}

func (lv *LiveVoice) emitEvent(ev Event) {
	if lv.emit == nil {
		return
	}
	lv.emit(ev)
}

func (lv *LiveVoice) onNotification(session *liveSession, n Notification) {
	lv.mu.Lock()
	_, registered := lv.sessions[session.id]
	lv.mu.Unlock()
	if !registered {
		return
	}
	if !strings.HasPrefix(n.Method, "thread/realtime/") {
		return
	}
	var params struct {
		ThreadID string `json:"threadId"`
	}
	_ = json.Unmarshal(n.Params, &params)
	if params.ThreadID != session.threadID {
		return
	}
	switch n.Method {
	case "thread/realtime/sdp":
		var p struct {
			SDP string `json:"sdp"`
		}
		_ = json.Unmarshal(n.Params, &p)
		if p.SDP != "" {
			select {
			case session.answer <- p.SDP:
			default:
			}
		}
	case "thread/realtime/error":
		var p struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(n.Params, &p)
		lv.endSession(session, classifyLiveVoiceError(p.Message))
	case "thread/realtime/closed":
		var p struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(n.Params, &p)
		if p.Reason == "" {
			lv.endSession(session, ErrLiveVoiceDisconnected())
			return
		}
		lv.endSession(session, classifyLiveVoiceError(p.Reason))
	case "thread/realtime/transcript/delta", "thread/realtime/transcript/done":
		final := n.Method == "thread/realtime/transcript/done"
		var p struct {
			Role  string `json:"role"`
			Delta string `json:"delta"`
			Text  string `json:"text"`
		}
		_ = json.Unmarshal(n.Params, &p)
		if p.Role != "user" && p.Role != "assistant" {
			return
		}
		text := p.Delta
		if final {
			text = p.Text
		}
		if text == "" {
			return
		}
		lv.emitEvent(Event{
			Type:      "live-voice",
			Kind:      "transcript",
			SessionID: session.id,
			Role:      p.Role,
			Text:      text,
			Final:     final,
			Error:     nil,
		})
		session.mu.Lock()
		if p.Role == "user" && strings.TrimSpace(text) != "" {
			session.userSpoke = true
		}
		if final && session.userSpoke {
			session.heard = append(session.heard, HeardLine{Role: p.Role, Text: strings.TrimSpace(text)})
			if len(session.heard) > liveVoiceHeardLimit {
				session.heard = session.heard[len(session.heard)-liveVoiceHeardLimit:]
			}
		}
		session.mu.Unlock()
	}
}

var relayDelegationRe = regexp.MustCompile(`(?s)<realtime_delegation>\s*(?:<source>[^<]*</source>\s*)?<input>([^<]*)</input>`)
var relayContextRe = regexp.MustCompile(`^(?:# AGENTS\.md instructions|<[A-Za-z_]+(?: [A-Za-z_]+)?>)`)

// relayRequest extracts the user's request from a Codex realtime
// delegation: the last <input> of <realtime_delegation>, entities
// unescaped — or "" when the text is relayed context rather than a
// request (relayRequest in live-voice.ts).
func relayRequest(text string) string {
	matches := relayDelegationRe.FindAllStringSubmatch(text, -1)
	if len(matches) > 0 {
		last := matches[len(matches)-1][1]
		last = strings.ReplaceAll(last, "&lt;", "<")
		last = strings.ReplaceAll(last, "&gt;", ">")
		last = strings.ReplaceAll(last, "&amp;", "&")
		return strings.TrimSpace(last)
	}
	if relayContextRe.MatchString(text) {
		return ""
	}
	return text
}

func (lv *LiveVoice) onRequest(session *liveSession, r ServerRequest) {
	lv.mu.Lock()
	_, registered := lv.sessions[session.id]
	lv.mu.Unlock()
	if !registered {
		return
	}
	respondErr := func(message string) {
		_ = session.client.RespondError(r.ID, -32601, message)
	}
	if r.Method != "item/tool/call" {
		respondErr("Live voice answers only ask_agent.")
		return
	}
	var params struct {
		ThreadID  string `json:"threadId"`
		Namespace string `json:"namespace"`
		Tool      string `json:"tool"`
		Arguments struct {
			Request string `json:"request"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal(r.Params, &params); err != nil {
		respondErr("Live voice answers only ask_agent.")
		return
	}
	if params.ThreadID != session.threadID || params.Namespace != "openbot" || params.Tool != "ask_agent" {
		respondErr("Live voice answers only ask_agent.")
		return
	}
	// The turn runs in its own goroutine behind a one-slot semaphore
	// (the desktop's `asking` semaphore): a turn can take minutes,
	// and the client's read loop must keep dispatching notifications
	// while it runs.
	go lv.handleAsk(session, r, strings.TrimSpace(params.Arguments.Request))
}

// handleAsk runs one ask_agent call: extract the request, run one
// agent turn through the Relay, and answer the tool call with the
// reply (summarized when it is too long for speech).
func (lv *LiveVoice) handleAsk(session *liveSession, r ServerRequest, asked string) {
	session.askSem <- struct{}{}
	defer func() { <-session.askSem }()
	reply := func(success bool, text string) {
		_ = session.client.Respond(r.ID, map[string]any{
			"contentItems": []any{map[string]any{"type": "inputText", "text": text}},
			"success":      success,
		})
	}
	sent := relayRequest(asked)
	session.mu.Lock()
	heard := append([]HeardLine(nil), session.heard...)
	userSpoke := session.userSpoke
	session.mu.Unlock()
	userLines := ""
	for _, line := range heard {
		if line.Role == "user" {
			if userLines != "" {
				userLines += "\n"
			}
			userLines += line.Text
		}
	}
	if sent == "" {
		sent = userLines
	}
	if sent == "" && !userSpoke {
		// No speech heard and no request: do not send the relay's
		// own context as a request (live-voice.ts #send).
		reply(false, "The request is empty.")
		return
	}
	if lv.relay == nil {
		reply(false, "live voice relay is not configured")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	answer, err := lv.relay.Ask(ctx, session.agentID, sent, heard)
	if err != nil {
		reply(false, err.Error())
		return
	}
	text := speechText(answer)
	if len([]byte(text)) > liveVoiceVerbatimBytes {
		summary, err := lv.relay.Summarize(ctx, session.agentID, summaryPrompt(answer))
		if err != nil || strings.TrimSpace(summary) == "" {
			text = "The agent gave a long answer. It is in the chat."
		} else {
			text = "[long answer]\n" + strings.TrimSpace(summary)
		}
		reply(true, text)
		return
	}
	reply(true, text)
}

func summaryPrompt(answer string) string {
	return fmt.Sprintf("A voice says your reply aloud. The answer below is too long for the voice: reply with "+
		"its most important facts in %d words or fewer, in the language of the answer. "+
		"Use only facts from the answer, and never add or change one. "+
		"Write plain sentences without links, lists, formatting or code. "+
		"End with one sentence that says that the full answer is in the chat. "+
		"Reply with the summary only.\n\nAnswer:\n%s", liveVoiceSummaryWords, answer)
}

var (
	mdBoldRe   = regexp.MustCompile(`\*\*([^*]+)\*\*|__([^_]+)__`)
	mdItalicRe = regexp.MustCompile(`\*([^*]+)\*|_([^_]+)_`)
	mdCodeRe   = regexp.MustCompile("`([^`]*)`")
	mdLinkRe   = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	mdHeadRe   = regexp.MustCompile(`(?m)^#{1,6}\s+`)
	mdListRe   = regexp.MustCompile(`(?m)^\s*[-*+]\s+`)
)

// speechText strips markdown for speech (speechTextFromMarkdown in
// the fork's contracts). Best effort: bold/italic/code/links/headers/
// bullets become plain words; the reply's words never change.
func speechText(s string) string {
	s = mdCodeRe.ReplaceAllString(s, "$1")
	s = mdBoldRe.ReplaceAllString(s, "$1$2")
	s = mdItalicRe.ReplaceAllString(s, "$1$2")
	s = mdLinkRe.ReplaceAllString(s, "$1")
	s = mdHeadRe.ReplaceAllString(s, "")
	s = mdListRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// newSessionID mints a session id (UUID-shaped via the standard
// library; the contract only requires an identifier).
func newSessionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Fall back to a time-based id; a session id only needs to
		// be unique per host, not secret.
		return fmt.Sprintf("live-%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
