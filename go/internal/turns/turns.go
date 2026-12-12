package turns

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/usage"
)

// Turn timeouts. DefaultPromptTimeout is the prompt timeout when the
// caller names none: 240s, the harness (e2e startTurn) value. MaxPromptTimeout caps a caller-supplied timeout at
// 600s, the queue per-turn cap. InterruptWait is how long Interrupt
// waits for a cancelled turn to unwind (harness parity, 10s).
const (
	DefaultPromptTimeout = 240 * time.Second
	MaxPromptTimeout     = 600 * time.Second
	InterruptWait        = 10 * time.Second
)

// MaxTextLength is the longest turn text in UTF-16 units (the contract
// string(100_000) bound, same unit as every other wire string limit).
const MaxTextLength = 100_000

// maxPromptMediaBase64Bytes is the inline-media budget for one prompt
// (Bun ACP_PROMPT_MEDIA_BASE64_BYTES, 24 MiB): images that would push
// past it ride as text references instead. A test may lower it.
var maxPromptMediaBase64Bytes = 24 * 1024 * 1024

// Turn statuses, the `turn-completed` status values.
const (
	StatusCompleted   = "completed"
	StatusInterrupted = "interrupted"
	StatusFailed      = "failed"
)

// Turn origins (the contract AgentTurnOrigin,
// packages/contracts/src/ipc-agent-events.ts): the sender kind of the
// delivery that started the turn. A turn started by a user message is
// "user"; a routine instruction is "routine"; a turn started by
// another agent's message is "agent"; "unknown" when no delivery
// started it. The Bun host sets this on every turn-started and
// turn-completed (turn-lifecycle.ts emits
// `origin: deliveries[0]?.delivery.sender.kind ?? "unknown"`); the
// Rust host has no equivalent — its turn-completed carries no origin,
// only quiet-turn-completed carries "routine".
const (
	OriginUser    = "user"
	OriginRoutine = "routine"
	OriginAgent   = "agent"
	OriginUnknown = "unknown"
)

// Driver errors. The mappable ones are aliases of the teamapi error
// values, so handlers pass them straight through (Dispatch renders a
// *teamapi.Error as-is) and the driver never invents HTTP statuses.
// ErrTurnNotFound and ErrInterrupted stay plain: they only surface
// inside the driver, never on a route.
var (
	// ErrAgentNotFound is an unknown agent id.
	ErrAgentNotFound = teamapi.ErrAgentNotFound
	// ErrTaskNotFound is an unknown task id for a known agent.
	ErrTaskNotFound = teamapi.ErrTaskNotFound
	// ErrDeliveryNotFound is an unknown queue delivery id.
	ErrDeliveryNotFound = teamapi.ErrDeliveryNotFound
	// ErrTurnBusy is a second turn for an agent that already has one
	// in flight.
	ErrTurnBusy = teamapi.ErrTurnBusy
	// ErrTurnNotFound is a wait for a turn that is not (or no longer)
	// tracked.
	ErrTurnNotFound = errors.New("turns: turn not found")
	// ErrInvalidText is empty or over-long turn text.
	ErrInvalidText = teamapi.ErrInvalidText
	// ErrInterrupted is a turn cancelled before it completed.
	ErrInterrupted = errors.New("turns: turn interrupted")
	// ErrQueueUnavailable is a queue operation without a runtime.
	ErrQueueUnavailable = teamapi.ErrQueueUnavailable
	// ErrAttachmentNotFound is an unknown attachment draft id.
	ErrAttachmentNotFound = teamapi.ErrAttachmentNotFound
	// ErrAttachmentHashMismatch is a draft whose stored file no
	// longer matches its recorded sha256.
	ErrAttachmentHashMismatch = teamapi.ErrAttachmentHashMismatch
	// ErrAttachmentsUnavailable is a turn with attachments when no
	// file store is wired.
	ErrAttachmentsUnavailable = teamapi.ErrAttachmentsUnavailable
)

// Event is one driver event, in the harness shapes
// (e2e/host.go startTurn): `agent_message_chunk` per streamed chunk and
// `turn-completed` at the end, plus the `error` retry frame on failure
// (queue.FailureEvents shape, verbatim, code + retry card). Map renders
// the wire object; both `agentId` and `botId` carry the agent id (see
// doc.go). Quiet marks a scheduled routine run: the turn still
// completes, but no live notification may go out (the bridge skips
// quiet events). Routine marks a turn run for a routine (scheduled or
// manual test): the push producer uses it to mark the notice routine,
// which bypasses the thread gate. Routine is NOT carried on the wire:
// Bun's turn-completed has no routine field (it lives on the
// thread-turn-completed wrapper), so Map leaves it out.
// Origin is the turn origin (AgentTurnOrigin): "user", "routine",
// "agent" or "unknown" — the sender kind of the delivery that started
// the turn. AnswersUser marks the final turn of a teammate chain: an
// agent-origin turn whose reply answers the user's request (Bun
// #answersUser: completed, first delivery from an agent, no teammate
// awaited, the reply chain leads back to a user request). Map carries
// `origin` on turn-started and turn-completed (the two contract event
// types that have the field) and `answersUser: true` on turn-completed
// only when set; chunks and the error frame are harness shapes with no
// contract field, so they carry neither.
type Event struct {
	Type        string
	AgentID     string
	ThreadID    string
	TurnID      string
	Text        string
	Status      string
	StopReason  string
	Error       string
	Code        string
	Retry       map[string]any
	Subagents   []teamapi.ConversationSubagent
	Quiet       bool
	Routine     bool
	Origin      string
	AnswersUser bool
}

// Map renders the event in its wire shape.
func (e Event) Map() map[string]any {
	out := map[string]any{"type": e.Type}
	if e.AgentID != "" {
		out["agentId"] = e.AgentID
		out["botId"] = e.AgentID
	}
	if e.ThreadID != "" {
		out["threadId"] = e.ThreadID
	}
	if e.TurnID != "" {
		out["turnId"] = e.TurnID
	}
	if e.Text != "" {
		// The contract `error` event carries its human text as
		// `message` (ipc-agent-events AgentErrorEvent; the client
		// validator requires a string `message` — a `text` key made
		// every turn-failure frame malformed and dropped the peer).
		// Every other event type keeps the harness `text` key.
		if e.Type == "error" {
			out["message"] = e.Text
		} else {
			out["text"] = e.Text
		}
	}
	if e.Status != "" {
		out["status"] = e.Status
	}
	if e.StopReason != "" {
		out["stopReason"] = e.StopReason
	}
	if e.Error != "" {
		out["error"] = e.Error
	}
	if e.Code != "" {
		out["code"] = e.Code
	}
	if e.Retry != nil {
		out["retry"] = e.Retry
	}
	if len(e.Subagents) > 0 {
		out["subagents"] = e.Subagents
	}
	if e.Quiet {
		out["quiet"] = true
	}
	// Origin rides the two contract event types that carry it
	// (turn-started, turn-completed); answersUser only turn-completed,
	// and only when true (the contract type is `answersUser?: true`).
	if e.Type == "turn-started" || e.Type == "turn-completed" {
		if e.Origin != "" {
			// Wire enum is {user,routine,bot,unknown}: the internal
			// "agent" origin (teammate sender kind) must ride as
			// "bot" or the transport codec rejects the frame.
			origin := e.Origin
			if origin == "agent" {
				origin = "bot"
			}
			out["origin"] = origin
		}
	}
	if e.Type == "turn-completed" && e.AnswersUser {
		out["answersUser"] = true
	}
	return out
}

// TurnResult is one finished turn.
type TurnResult struct {
	// Status is completed, interrupted or failed.
	Status string
	// Text is the full reply (completed) or the partial chunks so far
	// (interrupted).
	Text string
	// StopReason is the ACP stop reason ("" when the turn failed).
	StopReason string
	// Err is non-nil when the turn failed.
	Err error
}

// RunOptions tunes one turn. Zero values mean the defaults: not quiet,
// not a routine, DefaultPromptTimeout, origin "user".
type RunOptions struct {
	Quiet bool
	// Routine marks a turn run for a routine (scheduled or manual
	// test). It rides the turn-completed event so the push producer
	// can mark the notice routine; it is not carried on the wire.
	Routine bool
	// Origin is the turn origin (AgentTurnOrigin). Empty defaults to
	// "user": every path that leaves it unset is user-initiated
	// (messages, tasks, queued user messages). Routines pass
	// "routine"; a future teammate path passes "agent".
	Origin string
	// AnswersUser marks the final turn of a teammate chain: an
	// agent-origin turn whose reply answers the user's request. It is
	// only meaningful with Origin "agent" (Bun never sets it on
	// user-origin turns); no Go path sets it today — the teammate
	// machinery that would compute it does not exist in this host
	// yet. It rides the turn-completed event so the push producer can
	// apply the Bun teammate filter.
	AnswersUser bool
	Timeout     time.Duration
	// Attachments are resolved drafts for the turn: they are persisted
	// on the user message and ride the prompt as local file paths
	// (images inline as base64 blocks when they fit the media budget).
	Attachments []Attachment
	// ReplyToMessageID, when non-empty, is persisted as
	// replyToMessageId on the user message (agent-thread-replies-v1).
	ReplyToMessageID string
	// RoutinePrompt, when non-nil, stamps the routine turn's user
	// prompt with the Bun routine shape (itemType "routine" plus the
	// routine identity payload) instead of a plain user message, so
	// the app renders a compact routine marker row rather than the
	// full instruction as a user bubble in the main chat (routine
	// prompt leak fix). Set by Driver.Execute from the run context;
	// every other path leaves it nil. A ref the store rejects falls
	// back to the plain user insert.
	RoutinePrompt *teamapi.RoutinePromptRef
}

// Attachment is one resolved draft for a turn prompt: the staged file
// plus the AttachmentSummary wire object the user message persists.
type Attachment struct {
	ID      string
	Name    string
	Mime    string
	Size    uint64
	Path    string
	Image   bool
	Summary map[string]any
}

// TurnStore is the persistence the driver needs: the teamapi Store
// reads plus the turn writes (message insert, task creation, active
// turn bookkeeping, first live task thread). *teamapi.SQLStore
// implements it.
type TurnStore interface {
	teamapi.Store
	InsertMessage(ctx context.Context, threadID, messageID, turnID, author, status, itemType, text string) error
	InsertMessageWithAttachments(ctx context.Context, threadID, messageID, turnID, author, status, itemType, text string, attachments []map[string]any) error
	CreateTask(ctx context.Context, agentID, title string) (taskID, threadID string, err error)
	SetActiveTurn(ctx context.Context, threadID string, turnID *string) error
	FirstTaskThread(ctx context.Context, agentID string) (string, error)
	RepointAgentThread(ctx context.Context, agentID, threadID string) error
}

// Options builds a Driver.
type Options struct {
	// Version is the clientInfo version for the ACP client.
	Version string
	// WorkDir is the cwd for ACP turns ("" means /opt/openbot).
	WorkDir string
	// Store is the team store (required).
	Store TurnStore
	// Emit receives driver events; nil drops them. The daemon passes
	// a sink that logs until the bridge owns the event stream.
	Emit func(Event)
	// Logf receives diagnostics (persist failures, model failures).
	// Nil discards them.
	Logf func(format string, args ...any)
	// NewClient builds one ACP client per turn; nil means
	// acp.NewFromEnv(Version). Tests inject the stub binary here.
	NewClient func() *acp.Client
	// Files resolves attachment drafts for turns with files; nil
	// means turns with attachments answer ErrAttachmentsUnavailable.
	// The daemon wires the file-transfer store here.
	Files *files.Store
	// ContextWiring keeps one live ACP session per (agent, thread)
	// across turns so context compact/reset can rotate it. Nil keeps
	// the ephemeral per-turn client.
	ContextWiring *ContextSessionWiring
	// MemoryChangesWriter persists the per-turn memory-changes
	// stamp at finishTurn (memory_changes_apply.go); nil drops the
	// collected outcomes. The daemon wires the SQL store.
	MemoryChangesWriter teamapi.FeedbackFinalMemoryChangesWriter
}

// Driver runs ACP turns, one per agent.
type Driver struct {
	version       string
	workDir       string
	store         TurnStore
	files         *files.Store
	emit          func(Event)
	logf          func(format string, args ...any)
	newClient     func() *acp.Client
	contextWiring *ContextSessionWiring

	// ctx is the driver lifetime: every turn context derives from it,
	// so a turn outlives the route that started it and ends only on
	// its own deadline, an explicit Interrupt, or Close. A route that
	// stops waiting (its own timeout, a disconnected client) never
	// cancels a turn through this context.
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	locks   map[string]*sync.Mutex // per-agent turn slot
	turns   map[string]*turnRecord // by turnID; a finished record stays until the agent's next turn replaces it
	byAgent map[string]string      // agentID -> current turnID

	queueMu    sync.Mutex
	queueRT    *queue.Runtime
	queueHooks func(agentID string) queue.Hooks

	// capsMu guards clientCaps: the most recent team-protocol
	// capabilities a peer claimed (see NoteClientCapabilities). New
	// turn clients get them at beginTurn so permission holds arm.
	capsMu     sync.Mutex
	clientCaps []string

	// personality, when attached, prefixes every turn prompt with
	// the host personality opening (host-personality-v1 consumer);
	// nil = no-op.
	personality PersonalityProvider

	// subagents folds provider subagent activity per turn
	// (subagents_producer.go); zero value usable.
	subagents subagentState

	// readsMu guards readsChangedHook (reads_events.go): the
	// thread-reads transition observer the daemon attaches.
	readsMu          sync.Mutex
	readsChangedHook func(agentID string)

	// mcpIdentityHook, when attached, mints a per-turn MCP agent
	// identity token on each turn client (mcp_identity_turns.go).
	mcpIdentityMu   sync.Mutex
	mcpIdentityHook MCPIdentityHook

	// conversationDelta, when attached, streams conversation-delta
	// events from turn chunks (conversation_delta_tracker.go); nil = off.
	conversationDelta *ConversationDeltaTracker

	// memoryChangesWriter, when attached, receives the per-turn
	// memory-changes stamp at finishTurn (memory_changes_apply.go).
	memoryChangesMu     sync.Mutex
	memoryChangesWriter teamapi.FeedbackFinalMemoryChangesWriter

	// turnsExtMu guards the turns_ext hooks (turns_ext.go).
	turnsExtMu            sync.Mutex
	modelSwitchErrorHook  func(agentID, model, reason string)
	routineThreadTurnHook func(ev Event, taskID string)
}

// AttachConversationDeltaTracker attaches the streaming source the
// chunk sink feeds; nil detaches (chunks then ride agent_message_chunk only).
func (d *Driver) AttachConversationDeltaTracker(t *ConversationDeltaTracker) {
	d.conversationDelta = t
}

// turnRecord is one turn, running or just finished. Finished records
// stay in the map until the next turn for the agent replaces them, so
// Wait can still read the result after a fast turn.
type turnRecord struct {
	id          string
	agentID     string
	threadID    string
	deliveryID  string
	quiet       bool
	routine     bool
	origin      string
	answersUser bool
	attachments []Attachment
	cancel      context.CancelFunc
	client      *acp.Client
	contextTurn *ContextSessionTurn
	done        chan struct{}
	result      TurnResult
	mu          sync.Mutex // guards partial, thought and finished
	finished    bool       // set in finishTurn before turn-completed emits (B2)
	partial     string
	// thought accumulates the open commentary segment (the agent's
	// visible reasoning) until a boundary (first answer chunk, a tool
	// call, or turn end), when it is persisted as one item_type=
	// commentary row (Bun acp-client #appendThought/#completeThought
	// parity). thoughtSeg numbers the ids: the first segment is
	// `${turnId}:thought`, later ones `${turnId}:thought:N`.
	thought     strings.Builder
	thoughtSeg  int
	thoughtOpen bool
	// memoryChanges accumulates this turn's memory outcomes for
	// the stamp flushed at finishTurn (memory_changes_apply.go).
	memoryChanges *teamapi.FeedbackFinalMemoryChangesCollector
}

// New builds a Driver. Store is required; Version defaults to
// acp.DefaultVersion and WorkDir to /opt/openbot.
func New(opts Options) *Driver {
	if opts.Version == "" {
		opts.Version = acp.DefaultVersion
	}
	if opts.WorkDir == "" {
		opts.WorkDir = "/opt/openbot"
	}
	dctx, cancel := context.WithCancel(context.Background())
	d := &Driver{
		version:             opts.Version,
		workDir:             opts.WorkDir,
		store:               opts.Store,
		files:               opts.Files,
		emit:                opts.Emit,
		logf:                opts.Logf,
		contextWiring:       opts.ContextWiring,
		memoryChangesWriter: opts.MemoryChangesWriter,
		locks:               make(map[string]*sync.Mutex),
		turns:               make(map[string]*turnRecord),
		byAgent:             make(map[string]string),
		ctx:                 dctx,
		cancel:              cancel,
	}
	if opts.NewClient != nil {
		d.newClient = opts.NewClient
	} else {
		version := d.version
		d.newClient = func() *acp.Client { return acp.NewFromEnv(version) }
	}
	return d
}

func (d *Driver) log(format string, args ...any) {
	if d.logf != nil {
		d.logf(format, args...)
	}
}

func (d *Driver) emitEvent(ev Event) {
	if d.emit != nil {
		d.emit(ev)
	}
}

// TurnLock returns the agent's turn slot: the drain worker probes it
// (Lock then Unlock) before marking an entry running, so the snapshot
// never claims `running` for a turn still waiting behind another one.
func (d *Driver) TurnLock(agentID string) *sync.Mutex {
	d.mu.Lock()
	defer d.mu.Unlock()
	mu, ok := d.locks[agentID]
	if !ok {
		mu = &sync.Mutex{}
		d.locks[agentID] = mu
	}
	return mu
}

// AttachQueue wires the queue runtime the driver drains through and
// the hooks factory the drain worker needs. The daemon calls it once
// at startup; without it, queue operations answer ErrQueueUnavailable
// and busy sends answer ErrTurnBusy instead of enqueueing.
func (d *Driver) AttachQueue(rt *queue.Runtime, hooks func(agentID string) queue.Hooks) {
	d.queueMu.Lock()
	defer d.queueMu.Unlock()
	d.queueRT = rt
	d.queueHooks = hooks
}

// EnsureQueueWorker claims the drain worker for the agent when a
// runtime and hooks are attached; otherwise it is a no-op.
func (d *Driver) EnsureQueueWorker(ctx context.Context, agentID string) {
	d.queueMu.Lock()
	rt, hooks := d.queueRT, d.queueHooks
	d.queueMu.Unlock()
	if rt == nil || hooks == nil {
		return
	}
	rt.EnsureWorker(ctx, agentID, hooks(agentID))
}

// --- validation -----------------------------------------------------------

func validateText(text string) (string, error) {
	return validateTurnText(text, false)
}

// validateTurnText trims and bounds turn text. Empty text is allowed
// only with attachments (the contract: text may be empty when
// attachmentDraftIds is non-empty; the prompt then uses the
// attachments-only line).
func validateTurnText(text string, allowEmpty bool) (string, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" && !allowEmpty {
		return "", ErrInvalidText
	}
	if len(utf16.Encode([]rune(trimmed))) > MaxTextLength {
		return "", ErrInvalidText
	}
	return trimmed, nil
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// taskTitle is the task title for opening text: its first line, 120
// UTF-16 units (the wire limit, JS .length: astral runes count twice,
// so a 120-rune cap could still emit an over-limit title).
func taskTitle(text string) string {
	first := strings.SplitN(text, "\n", 2)[0]
	first = strings.TrimSpace(first)
	units := 0
	for byteIdx, r := range first {
		width := 1
		if r > 0xFFFF {
			width = 2
		}
		if units+width > 120 {
			return first[:byteIdx]
		}
		units += width
	}
	return first
}

func promptTimeout(opts RunOptions) time.Duration {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultPromptTimeout
	}
	if timeout > MaxPromptTimeout {
		timeout = MaxPromptTimeout
	}
	return timeout
}

// --- turn core ------------------------------------------------------------

// StartTurn starts one async turn on the agent's thread: the user
// message is persisted first (message id == turn id, Rust parity),
// then the turn runs in a goroutine. It returns the turn id at once;
// Wait reads the outcome. A turn already in flight answers
// ErrTurnBusy. The turn outlives the caller's context: it runs under
// the driver lifetime with its own deadline, so a caller that stops
// waiting never cancels it (see beginTurn).
func (d *Driver) StartTurn(ctx context.Context, agentID, threadID, text string) (string, error) {
	return d.StartTurnWithOptions(ctx, agentID, threadID, text, RunOptions{})
}

// StartTurnWithOptions is StartTurn with a quiet flag and a prompt
// timeout override. Attachments in opts ride the prompt (see
// SendMessageWithFiles) and allow empty text.
func (d *Driver) StartTurnWithOptions(ctx context.Context, agentID, threadID, text string, opts RunOptions) (string, error) {
	text, err := validateTurnText(text, len(opts.Attachments) > 0)
	if err != nil {
		return "", err
	}
	if _, found, err := d.store.Agent(ctx, agentID); err != nil {
		return "", err
	} else if !found {
		return "", ErrAgentNotFound
	}
	mu := d.TurnLock(agentID)
	if !mu.TryLock() {
		return "", ErrTurnBusy
	}
	turnID, err := d.beginTurn(ctx, agentID, threadID, text, opts, mu)
	if err != nil {
		mu.Unlock()
		return "", err
	}
	return turnID, nil
}

// beginTurn starts the turn goroutine with the agent slot already
// held; the goroutine releases it when the turn ends. The turn context
// derives from the driver lifetime with the turn's own deadline (the
// prompt timeout: default 240s, cap 600s), never from the caller's:
// a route that stops waiting at its own 240s timeout, or a client
// that disconnects, must not kill a legitimate turn that runs up to
// the 600s cap. Only an explicit Interrupt or driver Close cancels
// the turn early; the deadline is the prompt timeout, so the ACP
// prompt (which applies the same timeout on top) and the turn
// context end together.
func (d *Driver) beginTurn(ctx context.Context, agentID, threadID, text string, opts RunOptions, mu sync.Locker) (string, error) {
	turnID := newUUID()
	turnCtx, cancel := context.WithTimeout(d.ctx, promptTimeout(opts))
	var contextTurn *ContextSessionTurn
	var client *acp.Client
	if d.contextWiring != nil && d.contextWiring.Ready() {
		var acquireErr error
		contextTurn, acquireErr = d.contextWiring.AcquireTurn(turnCtx, agentID, threadID, d.newClient)
		if acquireErr != nil {
			// Fall through to a per-turn-ephemeral session, but say
			// why: a silent downgrade hides lost live sessions.
			d.log("turns: live session unavailable agent=%s: %v", agentID, acquireErr)
		}
		if contextTurn != nil {
			client = contextTurn.Client
		}
	}
	if client == nil {
		client = d.newClient()
	}
	client.Stderr = io.Discard
	if caps := d.clientCapsSnapshot(); len(caps) > 0 {
		client.NoteClientCapabilities(caps)
	}
	if revoke := d.ApplyUiBlockFinalIdentity(client, agentID, threadID, turnID); revoke != nil {
		turnCancel := cancel
		cancel = func() { turnCancel(); revoke() }
	}
	origin := opts.Origin
	if origin == "" {
		// Every path that leaves Origin unset is user-initiated
		// (messages, tasks, queued user messages).
		origin = OriginUser
	}
	rec := &turnRecord{
		id:            turnID,
		agentID:       agentID,
		threadID:      threadID,
		deliveryID:    newUUID(),
		quiet:         opts.Quiet,
		routine:       opts.Routine,
		origin:        origin,
		answersUser:   opts.AnswersUser,
		attachments:   opts.Attachments,
		cancel:        cancel,
		client:        client,
		contextTurn:   contextTurn,
		done:          make(chan struct{}),
		memoryChanges: &teamapi.FeedbackFinalMemoryChangesCollector{},
	}
	d.mu.Lock()
	// Prune the agent's previous finished record, so the map holds at
	// most one finished turn per agent plus the in-flight ones.
	if prevID, ok := d.byAgent[agentID]; ok {
		if prev, ok := d.turns[prevID]; ok {
			select {
			case <-prev.done:
				delete(d.turns, prevID)
			default:
			}
		}
	}
	d.turns[turnID] = rec
	d.byAgent[agentID] = turnID
	d.mu.Unlock()
	// Persist the user message before the prompt (best effort: a
	// persist failure is logged, never blocks the turn — Rust parity).
	// The persisted text is the user's own text; the attachments ride
	// the message JSON, and the prompt-only header lines are built in
	// runTurn.
	if opts.ReplyToMessageID != "" {
		d.persistThreadReplyCoreUserMessage(ctx, agentID, threadID, turnID, text, opts.Attachments, opts.ReplyToMessageID)
	} else if len(opts.Attachments) > 0 {
		summaries := make([]map[string]any, 0, len(opts.Attachments))
		for _, a := range opts.Attachments {
			summaries = append(summaries, a.Summary)
		}
		if err := d.store.InsertMessageWithAttachments(ctx, threadID, turnID, turnID, "user", "completed", "", text, summaries); err != nil {
			d.log("turns: insert user message agent=%s turn=%s: %v", agentID, turnID, err)
		} else {
			d.notifySyncMessageAppended(agentID)
			d.RecordAgentEventsFinalUserMessage(ctx, rec, turnID, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
		}
	} else if d.persistRoutinePromptMessage(ctx, agentID, threadID, turnID, text, opts, rec) {
		// Routine prompt stamped (or plain fallback inside on store
		// seam miss); notify/record already handled.
	} else if err := d.store.InsertMessage(ctx, threadID, turnID, turnID, "user", "completed", "", text); err != nil {
		d.log("turns: insert user message agent=%s turn=%s: %v", agentID, turnID, err)
	} else {
		d.notifySyncMessageAppended(agentID)
		d.RecordAgentEventsFinalUserMessage(ctx, rec, turnID, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
	}
	go d.runTurn(turnCtx, rec, text, opts, mu)
	return turnID, nil
}

// persistRoutinePromptMessage persists a routine turn's user prompt
// with the Bun routine shape when opts carries a RoutinePrompt and
// the store implements the seam; it reports whether it handled the
// insert (successfully or via the plain fallback on a store that
// lacks the seam). Non-routine turns return false so the caller takes
// the plain path. A store error is logged and still counts as
// handled: falling back to a second plain insert would duplicate the
// prompt row.
func (d *Driver) persistRoutinePromptMessage(ctx context.Context, agentID, threadID, turnID, text string, opts RunOptions, rec *turnRecord) bool {
	if opts.RoutinePrompt == nil {
		return false
	}
	writer, ok := d.store.(interface {
		InsertRoutinePromptMessage(ctx context.Context, threadID, messageID, turnID, text string, ref teamapi.RoutinePromptRef) error
	})
	if !ok {
		if err := d.store.InsertMessage(ctx, threadID, turnID, turnID, "user", "completed", "", text); err != nil {
			d.log("turns: insert user message agent=%s turn=%s: %v", agentID, turnID, err)
		} else {
			d.notifySyncMessageAppended(agentID)
			d.RecordAgentEventsFinalUserMessage(ctx, rec, turnID, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
		}
		return true
	}
	if err := writer.InsertRoutinePromptMessage(ctx, threadID, turnID, turnID, text, *opts.RoutinePrompt); err != nil {
		d.log("turns: insert routine prompt agent=%s turn=%s: %v", agentID, turnID, err)
		return true
	}
	d.notifySyncMessageAppended(agentID)
	d.RecordAgentEventsFinalUserMessage(ctx, rec, turnID, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
	return true
}

// runTurn executes one turn: model, turn context, prompt, assistant
// persist, events. It runs in its own goroutine and releases the agent
// slot when done.
func (d *Driver) runTurn(ctx context.Context, rec *turnRecord, text string, opts RunOptions, mu sync.Locker) {
	defer func() {
		rec.cancel() // release the turn deadline timer promptly
		rec.client.CancelAllPending()
		rec.client.ClearTurnContext()
		rec.client.SetPlanSink(nil)
		if rec.contextTurn != nil {
			rec.contextTurn.Release()
		} else {
			rec.client.Shutdown()
		}
		d.setActiveTurn(context.Background(), rec.threadID, nil)
		close(rec.done)
		mu.Unlock()
	}()
	d.setActiveTurn(context.Background(), rec.threadID, &rec.id)
	if !rec.quiet {
		d.emitEvent(Event{Type: "turn-started", AgentID: rec.agentID, ThreadID: rec.threadID, TurnID: rec.id, Origin: rec.origin})
	}
	// Sync subscribers need the activation too: the user-message flush
	// in beginTurn ran BEFORE the turn was marked active, so without
	// this the meta/activity indicator only reconciles at the first
	// mid-turn flush (Bun emits the start snapshot with activeTurnId).
	// Sync-log convergence only — quiet turns stay quiet on the wire.
	d.notifySyncMessageAppended(rec.agentID)
	client := rec.client
	client.SetChunkSink(func(chunk string) {
		if chunk == "" {
			return
		}
		// The first answer chunk closes the open commentary segment
		// (Bun #completeThought before agent_message_chunk).
		d.flushThought(rec)
		rec.mu.Lock()
		rec.partial += chunk
		rec.mu.Unlock()
		if !rec.quiet {
			ev := Event{Type: "agent_message_chunk", AgentID: rec.agentID, ThreadID: rec.threadID, TurnID: rec.id, Text: chunk}
			d.emitEvent(ev)
			if d.conversationDelta != nil {
				if err := d.conversationDelta.ObserveEvent(ctx, ev); err != nil {
					d.log("turns: conversation delta chunk dropped: %v", err)
				}
			}
		}
	})
	// Thought chunks (when the provider exposes reasoning text — Muse
	// models keep theirs private and emit none) accumulate into a
	// commentary segment and stream as a live thinking delta tagged
	// itemType=commentary, so the app classifies it as "thinking" and
	// not as an answer. The segment is persisted at the next boundary
	// as an item_type=commentary row. They never enter the reply text.
	client.SetThoughtSink(func(text string) {
		if text == "" || rec.quiet {
			return
		}
		rec.mu.Lock()
		rec.thought.WriteString(text)
		rec.thoughtOpen = true
		seg := rec.thoughtSeg
		rec.mu.Unlock()
		if d.conversationDelta != nil {
			source := ConversationDeltaSource{
				AgentID:   rec.agentID,
				ThreadID:  rec.threadID,
				TurnID:    rec.id,
				MessageID: thoughtMessageID(rec.id, seg),
				ItemType:  "commentary",
			}
			if err := d.conversationDelta.Observe(ctx, source, text); err != nil {
				d.log("turns: conversation thought chunk dropped: %v", err)
			}
		}
	})
	// One multiplexed sink: close the open commentary segment before a
	// tool call (Bun #completeThought before tool_call), then the
	// subagent fold plus the ui-block producer.
	toolSink := d.uiBlockToolCallSink(rec)
	client.SetToolCallSink(func(upd acp.ToolCallUpdate) {
		d.flushThought(rec)
		toolSink(upd)
	})
	client.SetPlanSink(func(entries []acp.PlanEntry) {
		steps := make([]AgentEventsPlanStep, 0, min(len(entries), 100))
		for _, entry := range entries {
			steps = appendAgentEventsPlanStep(steps, entry.Content, entry.Status)
		}
		d.observeConversationPlan(rec, steps)
	})
	client.SetTurnContext(acp.TurnContext{AgentID: rec.agentID, ThreadID: rec.threadID, TurnID: rec.id, Cwd: d.workDir})
	// Promote a queued pending-runtime switch (the model picker's
	// save path) before resolving the turn model, so the switch the
	// user picked applies on this turn instead of staying pending
	// forever. Best-effort: a promotion failure never blocks the turn.
	model := ""
	if promoter, ok := d.store.(interface {
		PromotePendingRuntime(ctx context.Context, agentID string) (string, bool, error)
	}); ok {
		if promoted, did, perr := promoter.PromotePendingRuntime(ctx, rec.agentID); perr != nil {
			d.log("turns: pending runtime promotion for agent %s failed: %v", rec.agentID, perr)
		} else if did {
			d.log("turns: pending runtime promoted for agent %s: model %q", rec.agentID, promoted)
			model = promoted
		}
	}
	// The agent's own model wins over the shared session default;
	// a switch failure never blocks the turn.
	if model == "" {
		if m, err := d.store.AgentModel(ctx, rec.agentID); err == nil {
			model = m
		}
	}
	if model != "" {
		if _, err := client.EnsureSession(ctx, d.workDir); err == nil {
			if _, err := client.SetModel(ctx, model, d.workDir); err != nil {
				d.log("turns: model %q for agent %s not applied: %v", model, rec.agentID, err)
				d.emitTurnsExtModelSwitchError(rec.agentID, model, err)
			}
		}
	}
	reply, stopReason, err := d.promptTurn(ctx, rec, text, opts)
	// Quiet turns (scheduled routines, webhook/teammate runs) persist
	// only the final answer: the provider narrates its work as ordinary
	// message chunks before the last tool call, and Bun's quiet
	// settlement drops that narration (routine-quiet-runs.ts). A turn
	// that ends inside its first tool call reports nothing (narration
	// only), so reply is cleared and no assistant row is inserted. A
	// turn with no tool call keeps the full reply.
	if rec.quiet && err == nil {
		if final, ok := rec.client.LastFinalAnswer(); ok {
			reply = strings.TrimSpace(final)
		} else {
			reply = ""
		}
	}
	// Agent-status probe (E4): latch whether this turn's client
	// ever established an ACP session, plus its model catalog.
	d.noteAgentProbeFrom(rec.client.SessionID(), rec.client.Models())
	d.RecordAgentEventsFinalTurnStarted(ctx, rec)
	usageResp := rec.client.LastPromptUsage()
	d.RecordAgentEventsFinalPromptUsage(ctx, rec, usageResp, "")
	if tokens, _, ok := AgentEventsFinalParsePromptUsage(usageResp); ok {
		usage.ObserveContextUsagePrompt(rec.agentID, rec.threadID, rec.id, rec.client.SessionID(), tokens)
	}
	rec.mu.Lock()
	partial := rec.partial
	rec.mu.Unlock()
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			d.finishTurn(rec, TurnResult{Status: StatusInterrupted, Text: partial, StopReason: stopReason})
			return
		}
		d.finishTurn(rec, TurnResult{Status: StatusFailed, Text: partial, StopReason: stopReason, Err: err})
		return
	}
	status := StatusCompleted
	if stopReason == "cancelled" {
		status = StatusInterrupted
	} else if reply == "" && stopReason != "end_turn" {
		status = StatusFailed
	}
	result := TurnResult{Status: status, Text: reply, StopReason: stopReason}
	if status == StatusCompleted && reply != "" {
		// Close any open commentary segment before the answer is
		// persisted, so the thinking rows precede the reply.
		d.flushThought(rec)
		// Bun order (#completeTurn clears activeTurnId before the
		// final persist): clear the active-turn projection BEFORE
		// inserting the response. finishTurn publishes the answer
		// and the terminal plan with the cleared active turn.
		if d.store != nil {
			d.setActiveTurn(context.Background(), rec.threadID, nil)
		}
		// Persist the assistant answer after the turn (best effort,
		// Rust parity: only when the thread exists and the reply is
		// non-empty). The files the answer text mentions ride the
		// message (attachAnswerFiles): the messaging transports
		// resolve them after the turn and send each file after the
		// reply text.
		ctx := context.Background()
		if summaries := d.attachAnswerFiles(ctx, rec, reply); len(summaries) > 0 {
			if err := d.store.InsertMessageWithAttachments(ctx, rec.threadID, ConversationDeltaAssistantMessageID(rec.id), rec.id, "assistant", "completed", turnsExtAssistantItemType(rec.quiet, rec.routine), reply, summaries); err != nil {
				d.log("turns: insert assistant message agent=%s turn=%s: %v", rec.agentID, rec.id, err)
			} else {
				d.RecordAgentEventsFinalAssistantMessage(ctx, rec)
			}
		} else if err := d.store.InsertMessage(ctx, rec.threadID, ConversationDeltaAssistantMessageID(rec.id), rec.id, "assistant", "completed", turnsExtAssistantItemType(rec.quiet, rec.routine), reply); err != nil {
			d.log("turns: insert assistant message agent=%s turn=%s: %v", rec.agentID, rec.id, err)
		} else {
			d.RecordAgentEventsFinalAssistantMessage(ctx, rec)
		}
	}
	if status == StatusFailed {
		result.Err = errors.New("turns: turn ended without a reply")
	}
	d.finishTurn(rec, result)
}

// finishTurn records the outcome and emits its frames: `turn-completed`
// always (quiet runs carry quiet:true and nothing else), plus the
// `error` retry frame on a non-quiet failure (Rust send_chat parity).
func (d *Driver) finishTurn(rec *turnRecord, result TurnResult) {
	// Flush a commentary segment still open at turn end (Bun
	// #completeThought at turn completion), on every outcome path.
	d.flushThought(rec)
	d.finishSubagents(rec)
	rec.result = result
	rec.mu.Lock()
	rec.finished = true
	rec.mu.Unlock()
	d.NoteAgentEventsFinalTurnFinished(rec, result.Status)
	d.flushMemoryChanges(rec, result)
	// Clear the active-turn projection BEFORE emitting
	// turn-completed: the daemon emits a runtime-snapshot from this
	// event, and a snapshot built while the turn still reads active
	// keeps the app's thinking sheet alive after the final answer.
	if d.store != nil {
		d.setActiveTurn(context.Background(), rec.threadID, nil)
	}
	// Always flush: a failed/interrupted turn with no answer and no
	// plan still touched active-turn state (set at runTurn start),
	// and without this subscribers keep activeTurnId=<dead turn>
	// plus the streaming plan forever (Bun always emits the settled
	// snapshot before turn-completed). The flush is sync-log
	// convergence, not a live event, so quiet turns stay quiet.
	d.notifySyncMessageAppended(rec.agentID)
	d.publishAgentPreview(rec, result)
	ev := Event{
		Type: "turn-completed", AgentID: rec.agentID, ThreadID: rec.threadID,
		TurnID: rec.id, Status: result.Status, StopReason: result.StopReason, Quiet: rec.quiet,
		Routine: rec.routine, Origin: rec.origin, AnswersUser: rec.answersUser,
	}
	if result.Status == StatusFailed && result.Err != nil {
		ev.Error = result.Err.Error()
	}
	d.emitEvent(ev)
	if d.conversationDelta != nil {
		d.conversationDelta.ForgetTurn(rec.threadID, rec.id)
	}
	d.observeTurnsExtRoutineThreadTurn(ev)
	if result.Status == StatusFailed && !rec.quiet {
		errEv, _ := queue.FailureEvents(rec.agentID, queue.Entry{MessageID: rec.id}, rec.id, rec.threadID)
		code, _ := errEv["code"].(string)
		retry, _ := errEv["retry"].(map[string]any)
		text, _ := errEv["message"].(string)
		d.emitEvent(Event{Type: "error", AgentID: rec.agentID, ThreadID: rec.threadID, TurnID: rec.id, Text: text, Code: code, Retry: retry})
	}
}

// thoughtMessageID is the commentary row id for one segment: the first
// segment is `${turnId}:thought`, later ones `${turnId}:thought:N`
// (Bun acp-client ids, matching the shared DB shape).
func thoughtMessageID(turnID string, seg int) string {
	if seg <= 0 {
		return turnID + ":thought"
	}
	return fmt.Sprintf("%s:thought:%d", turnID, seg)
}

// flushThought persists the open commentary segment as a completed
// item_type=commentary row and advances to the next segment. It is the
// Bun #completeThought boundary (before the first answer chunk, on
// every tool call, and at turn end) and a no-op when nothing is open.
// Commentary is never invented: it exists only when the provider
// emitted agent_thought_chunk.
func (d *Driver) flushThought(rec *turnRecord) {
	if d == nil || d.store == nil || rec == nil {
		return
	}
	rec.mu.Lock()
	open := rec.thoughtOpen
	seg := rec.thoughtSeg
	text := rec.thought.String()
	if open {
		rec.thought.Reset()
		rec.thoughtOpen = false
		rec.thoughtSeg++
	}
	rec.mu.Unlock()
	if !open || strings.TrimSpace(text) == "" {
		return
	}
	ctx := context.Background()
	id := thoughtMessageID(rec.id, seg)
	if err := d.store.InsertMessage(ctx, rec.threadID, id, rec.id, "assistant", "completed", "commentary", text); err != nil {
		d.log("turns: insert commentary agent=%s turn=%s: %v", rec.agentID, rec.id, err)
		return
	}
	// Deliberately no notifySyncMessageAppended: commentary segments
	// flush on every thought→answer/tool boundary, and the sync
	// contract allows at most two flushes per turn (user + answer).
	// Notifying per segment floods peers and jumps the chat. The row
	// is served on the next conversation refresh.
}

// Wait blocks until the turn ends and returns its outcome. When the
// caller's context ends first, Wait returns the caller's error and
// the turn keeps running: the wait is only a wait, never a cancel.
// The turn lives under the driver lifetime and ends on its own
// deadline, an explicit Interrupt, or driver Close. A turn that
// finished in the same instant the context ended is returned as-is.
func (d *Driver) Wait(ctx context.Context, agentID, turnID string) (TurnResult, error) {
	d.mu.Lock()
	rec, ok := d.turns[turnID]
	d.mu.Unlock()
	if !ok || rec.agentID != agentID {
		return TurnResult{}, ErrTurnNotFound
	}
	select {
	case <-rec.done:
		return rec.result, nil
	case <-ctx.Done():
	}
	select {
	case <-rec.done:
		return rec.result, nil
	default:
	}
	return TurnResult{}, ctx.Err()
}

// RunOnceAgent runs one turn on the agent's current thread (agent id
// when it has none) and returns the reply. The ask is a turn like any
// other, persisted and evented.
func (d *Driver) RunOnceAgent(ctx context.Context, agentID, text string, opts RunOptions) (string, error) {
	threadID, err := d.store.RequireAgent(ctx, agentID)
	if err != nil || threadID == "" {
		threadID = agentID
	}
	reply, _, err := d.RunOnce(ctx, agentID, threadID, text, opts)
	return reply, err
}

// RunOnce runs one turn synchronously and returns the reply and final
// status. An interrupted turn returns ("", interrupted, ErrInterrupted);
// a failed turn returns ("", failed, err). When the caller's context
// ends first, RunOnce returns its error and the turn keeps running
// under the driver lifetime (see Wait): the caller stopped waiting,
// it did not cancel the turn.
func (d *Driver) RunOnce(ctx context.Context, agentID, threadID, text string, opts RunOptions) (reply, status string, err error) {
	turnID, err := d.StartTurnWithOptions(ctx, agentID, threadID, text, opts)
	if err != nil {
		return "", "", err
	}
	result, err := d.Wait(ctx, agentID, turnID)
	if err != nil {
		return "", "", err
	}
	switch result.Status {
	case StatusCompleted:
		return result.Text, result.Status, nil
	case StatusInterrupted:
		return result.Text, result.Status, ErrInterrupted
	default:
		if result.Err == nil {
			result.Err = errors.New("turns: turn failed")
		}
		return result.Text, result.Status, result.Err
	}
}

// Interrupt cancels the agent's in-flight turn (ACP session/cancel +
// context cancel) and waits up to InterruptWait for it to unwind. It
// returns true when a turn was running.
func (d *Driver) Interrupt(agentID string) bool {
	rec := d.currentTurn(agentID)
	if rec == nil {
		return false
	}
	return d.interruptRecord(rec)
}

// InterruptTurn interrupts one specific turn by id when it belongs to
// the named agent (channel producer seam; Interrupt(agentID) alone
// cannot address a turn that is no longer the agent's current one).
func (d *Driver) InterruptTurn(agentID, turnID string) bool {
	d.mu.Lock()
	rec := d.turns[turnID]
	d.mu.Unlock()
	if rec == nil || rec.agentID != agentID {
		return false
	}
	return d.interruptRecord(rec)
}

// interruptRecord cancels one turn record (ACP session/cancel +
// context cancel) and waits up to InterruptWait for it to unwind. It
// returns true when the turn was running.
func (d *Driver) interruptRecord(rec *turnRecord) bool {
	select {
	case <-rec.done:
		return false
	default:
	}
	rec.client.Cancel()
	rec.cancel()
	select {
	case <-rec.done:
	case <-time.After(InterruptWait):
	}
	return true
}

// currentTurn returns the agent's current turn record, or nil.
func (d *Driver) currentTurn(agentID string) *turnRecord {
	d.mu.Lock()
	defer d.mu.Unlock()
	turnID, ok := d.byAgent[agentID]
	if !ok {
		return nil
	}
	return d.turns[turnID]
}

// Close interrupts every in-flight turn. The daemon calls it on
// shutdown; the ACP children are reaped by the turn goroutines. Every
// turn is cancelled first, then all are awaited together (one shared
// InterruptWait), so a slow agent cannot stall the rest. Cancelling
// the driver lifetime context ends every turn context at once; the
// per-record cancels below are the same cancellation, kept so each
// record unwinds through the interrupt path.
func (d *Driver) Close() {
	d.cancel()
	d.mu.Lock()
	recs := make([]*turnRecord, 0, len(d.byAgent))
	for _, turnID := range d.byAgent {
		if rec, ok := d.turns[turnID]; ok {
			recs = append(recs, rec)
		}
	}
	d.mu.Unlock()
	running := make([]*turnRecord, 0, len(recs))
	for _, rec := range recs {
		select {
		case <-rec.done:
		default:
			rec.client.Cancel()
			rec.cancel()
			running = append(running, rec)
		}
	}
	deadline := time.After(InterruptWait)
	for _, rec := range running {
		select {
		case <-rec.done:
		case <-deadline:
			return
		}
	}
}

// --- tasks -----------------------------------------------------------------

// StartTask creates a thread + registry row and runs the first turn
// through it (Rust `start` parity, minus the enqueue-when-busy path:
// a turn already in flight answers ErrTurnBusy and no task is created).
// The returned task is re-read from the registry so `state` reflects
// the turn; a failed turn still leaves a created, idle task behind.
func (d *Driver) StartTask(ctx context.Context, agentID, text, clientMessageID string) (teamapi.Task, error) {
	return d.StartTaskWithOptions(ctx, agentID, text, clientMessageID, RunOptions{})
}

// StartTaskWithOptions is StartTask with turn options. PromoteQueued
// passes the queued delivery's resolved drafts, so the task's user
// message carries them (Bun moveToTask parity: the moved message
// keeps its attachments, because moveToTask re-parents the message
// row itself instead of creating a new one).
func (d *Driver) StartTaskWithOptions(ctx context.Context, agentID, text, clientMessageID string, opts RunOptions) (teamapi.Task, error) {
	text, err := validateTaskText(text, opts.Attachments)
	if err != nil {
		return teamapi.Task{}, err
	}
	if _, found, err := d.store.Agent(ctx, agentID); err != nil {
		return teamapi.Task{}, err
	} else if !found {
		return teamapi.Task{}, ErrAgentNotFound
	}
	mu := d.TurnLock(agentID)
	if !mu.TryLock() {
		return teamapi.Task{}, ErrTurnBusy
	}
	taskID, threadID, err := d.store.CreateTask(ctx, agentID, taskTitle(text))
	if err != nil {
		mu.Unlock()
		return teamapi.Task{}, err
	}
	turnID, err := d.beginTurn(ctx, agentID, threadID, text, opts, mu)
	if err != nil {
		// The task exists; only the turn failed to start. Release the
		// slot: beginTurn did not start a goroutine to release it.
		mu.Unlock()
		d.log("turns: start task %s: turn did not start: %v", taskID, err)
		return d.loadTask(ctx, agentID, taskID, threadID), nil
	}
	_ = clientMessageID // the receipt id is the turn id; the client id rides no row (Rust drops it the same way when unused)
	if _, err := d.Wait(ctx, agentID, turnID); err != nil {
		d.log("turns: start task %s: waiter gave up: %v", taskID, err)
	}
	return d.loadTask(ctx, agentID, taskID, threadID), nil
}

// loadTask re-reads one task as the wire object, falling back to a
// minimal idle object when the row vanished (Rust load_task_value).
func (d *Driver) loadTask(ctx context.Context, agentID, taskID, threadID string) teamapi.Task {
	if task, err := d.store.TaskRow(ctx, agentID, taskID); err == nil {
		return task
	}
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	return teamapi.Task{
		ID: taskID, AgentID: agentID, ThreadID: threadID, Origin: "user",
		Title: "", State: "idle", QueuedMessages: []any{},
		CreatedAt: now, UpdatedAt: now,
	}
}

// SendTask sends one message to a task's thread: idle runs the turn
// now, busy enqueues it in the queue runtime (Rust dispatch parity)
// and returns the queued receipt. The receipt is the contract
// `{messageId, deliveries:[{id, recipientAgentId, status, position}]}`.
func (d *Driver) SendTask(ctx context.Context, agentID, taskID, text, clientMessageID string) (map[string]any, error) {
	text, err := validateText(text)
	if err != nil {
		return nil, err
	}
	if _, found, err := d.store.Agent(ctx, agentID); err != nil {
		return nil, err
	} else if !found {
		return nil, ErrAgentNotFound
	}
	threadID, err := d.store.ResolveTaskThread(ctx, agentID, taskID)
	if err != nil {
		return nil, ErrTaskNotFound
	}
	if err := d.store.RepointAgentThread(ctx, agentID, threadID); err != nil {
		return nil, err
	}
	mu := d.TurnLock(agentID)
	if !mu.TryLock() {
		return d.enqueueSend(ctx, agentID, threadID, text, clientMessageID)
	}
	turnID, err := d.beginTurn(ctx, agentID, threadID, text, RunOptions{}, mu)
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	deliveryID := d.turnDeliveryID(turnID)
	position, registered := d.registerIdleDelivery(ctx, agentID, threadID, turnID, deliveryID, text)
	result, err := d.Wait(ctx, agentID, turnID)
	d.finishIdleDelivery(ctx, agentID, deliveryID, registered)
	if err != nil {
		return nil, err
	}
	return idleSendReceipt(agentID, turnID, deliveryID, result.Status, position), nil
}

// enqueueSend queues one message when the agent is busy: the delivery
// id and message id are fresh uuids (the client id, when a valid
// identifier, becomes the message id, Rust build_queued_entry parity).
// The entry carries the task's thread id (Bun queuedTaskMessages):
// StopTask cancels the thread's queued entries, and the worker runs
// the entry on its own thread instead of the agent's current one.
func (d *Driver) enqueueSend(ctx context.Context, agentID, threadID, text, clientMessageID string) (map[string]any, error) {
	d.queueMu.Lock()
	rt := d.queueRT
	d.queueMu.Unlock()
	if rt == nil {
		return nil, ErrQueueUnavailable
	}
	messageID := clientMessageID
	if messageID == "" {
		messageID = newUUID()
	}
	body, _ := json.Marshal(map[string]any{"text": text})
	entry := queue.NewEntry(newUUID(), messageID, text, body)
	entry.ThreadID = threadID
	position := rt.Enqueue(ctx, agentID, entry)
	d.emitQueueChanged(ctx, agentID)
	d.EnsureQueueWorker(ctx, agentID)
	return map[string]any{
		"messageId": entry.MessageID,
		"deliveries": []any{map[string]any{
			"id": entry.ID, "recipientAgentId": agentID,
			"status": "queued", "position": position,
		}},
	}, nil
}

// StopTask cancels the task's queued messages and its active turn, if
// any (Bun #stopTask parity: cancelQueuedMessage for every
// queuedTaskMessages of the task, then interrupt the turn). The stop
// answers nil whether or not a turn was running (Rust `stop` parity).
// The queued cancel runs before the interrupt, so a drain worker that
// wakes on the freed slot cannot pick up an entry the stop just
// removed; a running entry is never cancelled, only interrupted. One
// queue-changed goes out when the cancel removed anything — the
// interrupt alone already emits the turn-completed frame, so a stop
// that changed no queue entry emits nothing (driver convention: no
// event for a no-op).
func (d *Driver) StopTask(ctx context.Context, agentID, taskID string) error {
	if _, found, err := d.store.Agent(ctx, agentID); err != nil {
		return err
	} else if !found {
		return ErrAgentNotFound
	}
	threadID, err := d.store.ResolveTaskThread(ctx, agentID, taskID)
	if err != nil {
		return ErrTaskNotFound
	}
	_, activeTurnID, err := d.store.ThreadMeta(ctx, agentID, threadID)
	if err != nil {
		return err
	}
	d.queueMu.Lock()
	rt := d.queueRT
	d.queueMu.Unlock()
	cancelled := 0
	if rt != nil {
		cancelled = rt.CancelByThread(ctx, agentID, threadID)
	}
	stopped := d.stopTaskTurn(agentID, threadID, activeTurnID)
	if cancelled > 0 || stopped {
		d.emitQueueChanged(ctx, agentID)
	}
	return nil
}

// SendMessage runs one chat message on the agent's newest live task
// (harness refMessages parity: no live task is 404 agent_not_found)
// and waits for the turn. The caller answers `{id, status, text}`.
// agentCurrentThread resolves where a plain agent send lands: the
// agent's CURRENT thread (projection_agents.thread_id, the thread
// the app's main chat reads), not the newest registry task. Using
// the newest registry thread split replies into side topics
// whenever the two diverged (device: Deivinho Home). An agent with
// no current thread yet falls back to the newest live task.
func (d *Driver) agentCurrentThread(ctx context.Context, agentID string) (string, error) {
	threadID, err := d.store.RequireAgent(ctx, agentID)
	if err != nil {
		return "", err
	}
	if threadID != "" {
		return threadID, nil
	}
	return d.store.FirstTaskThread(ctx, agentID)
}

// StartChatMessage starts an own-chat turn for the remote send receipt.
// The driver owns the turn after admission, not the request context.
func (d *Driver) StartChatMessage(ctx context.Context, agentID, text string, draftIDs []string, timeout time.Duration) (string, error) {
	var attachments []Attachment
	if len(draftIDs) > 0 {
		var err error
		attachments, err = d.resolveDrafts(draftIDs)
		if err != nil {
			return "", err
		}
	}
	if _, err := validateTurnText(text, len(attachments) > 0); err != nil {
		return "", err
	}
	threadID, err := d.agentCurrentThread(ctx, agentID)
	if err != nil {
		return "", err
	}
	if threadID == "" {
		return "", ErrAgentNotFound
	}
	d.SkipWelcome(agentID)
	return d.StartTurnWithOptions(ctx, agentID, threadID, text, RunOptions{Timeout: timeout, Attachments: attachments})
}

func (d *Driver) SendMessage(ctx context.Context, agentID, text string, timeout time.Duration) (turnID, status, reply string, err error) {
	text, err = validateText(text)
	if err != nil {
		return "", "", "", err
	}
	threadID, err := d.agentCurrentThread(ctx, agentID)
	if err != nil {
		return "", "", "", err
	}
	if threadID == "" {
		return "", "", "", ErrAgentNotFound
	}
	return d.sendMessageOnThread(ctx, agentID, threadID, text, timeout)
}

// SendMessageToThread runs one chat message on a specific thread
// (Bun MessagingThreads.receive runs the turn on the link's thread
// id) and waits for the turn. The thread must already exist in
// projection_threads — the messaging link store creates it — and
// the agent must exist; an unknown thread id surfaces as the
// store's insert error, not a 404. The caller answers
// `{id, status, text}`.
func (d *Driver) SendMessageToThread(ctx context.Context, agentID, threadID, text string, timeout time.Duration) (turnID, status, reply string, err error) {
	text, err = validateText(text)
	if err != nil {
		return "", "", "", err
	}
	return d.sendMessageOnThread(ctx, agentID, threadID, text, timeout)
}

// sendMessageOnThread starts one turn on the given thread and waits
// for it. StartTurnWithOptions checks the agent exists; the thread
// row itself is only touched by the message insert and the active
// turn bookkeeping, so a messaging link thread (a plain
// projection_threads row, no task registry row) works here.
func (d *Driver) sendMessageOnThread(ctx context.Context, agentID, threadID, text string, timeout time.Duration) (turnID, status, reply string, err error) {
	d.SkipWelcome(agentID)
	turnID, err = d.StartTurnWithOptions(ctx, agentID, threadID, text, RunOptions{Timeout: timeout})
	if err != nil {
		return "", "", "", err
	}
	result, err := d.Wait(ctx, agentID, turnID)
	if err != nil {
		return turnID, "", "", err
	}
	return turnID, result.Status, result.Text, result.Err
}

// SendMessageWithFiles runs one chat message with attachment drafts
// (harness refMessages parity, minus the 400: drafts resolve first,
// so a missing draft never creates a turn or a message). The drafts
// are resolved against the wired file store, verified by sha256, and
// ride the prompt as local file paths (images inline as base64 blocks
// when they fit the media budget). The route caps draftIDs at the
// contract bound (teamapi.MaxAttachmentDrafts) before calling.
func (d *Driver) SendMessageWithFiles(ctx context.Context, agentID, text string, draftIDs []string, timeout time.Duration) (turnID, status, reply string, err error) {
	attachments, err := d.resolveDrafts(draftIDs)
	if err != nil {
		return "", "", "", err
	}
	if _, err := validateTurnText(text, len(attachments) > 0); err != nil {
		return "", "", "", err
	}
	threadID, err := d.agentCurrentThread(ctx, agentID)
	if err != nil {
		return "", "", "", err
	}
	if threadID == "" {
		return "", "", "", ErrAgentNotFound
	}
	return d.sendMessageOnThreadWithFiles(ctx, agentID, threadID, text, attachments, timeout)
}

// SendMessageToThreadWithFiles runs one chat message with attachment
// drafts on a specific thread (the per-thread SendMessageWithFiles:
// a messaging link thread, which is a plain projection_threads row).
// The drafts resolve and ride the prompt exactly like
// SendMessageWithFiles; only the thread selection differs.
func (d *Driver) SendMessageToThreadWithFiles(ctx context.Context, agentID, threadID, text string, draftIDs []string, timeout time.Duration) (turnID, status, reply string, err error) {
	attachments, err := d.resolveDrafts(draftIDs)
	if err != nil {
		return "", "", "", err
	}
	if _, err := validateTurnText(text, len(attachments) > 0); err != nil {
		return "", "", "", err
	}
	return d.sendMessageOnThreadWithFiles(ctx, agentID, threadID, text, attachments, timeout)
}

// sendMessageOnThreadWithFiles starts one turn with attachments on
// the given thread and waits for it.
func (d *Driver) sendMessageOnThreadWithFiles(ctx context.Context, agentID, threadID, text string, attachments []Attachment, timeout time.Duration) (turnID, status, reply string, err error) {
	d.SkipWelcome(agentID)
	turnID, err = d.StartTurnWithOptions(ctx, agentID, threadID, text, RunOptions{Timeout: timeout, Attachments: attachments})
	if err != nil {
		return "", "", "", err
	}
	result, err := d.Wait(ctx, agentID, turnID)
	if err != nil {
		return turnID, "", "", err
	}
	return turnID, result.Status, result.Text, result.Err
}

// resolveDrafts resolves draft ids to turn attachments, deduplicated
// in request order. A draft id that never existed (or whose file is
// gone) is ErrAttachmentNotFound; a file that changed under the host
// is ErrAttachmentHashMismatch.
func (d *Driver) resolveDrafts(draftIDs []string) ([]Attachment, error) {
	if d.files == nil {
		return nil, ErrAttachmentsUnavailable
	}
	seen := make(map[string]bool, len(draftIDs))
	out := make([]Attachment, 0, len(draftIDs))
	for _, id := range draftIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		draft, err := d.files.Resolve(id)
		if err != nil {
			if errors.Is(err, files.ErrAttachmentNotFound) {
				return nil, ErrAttachmentNotFound
			}
			if errors.Is(err, files.ErrHashMismatch) {
				return nil, ErrAttachmentHashMismatch
			}
			return nil, err
		}
		summary := draft.Summary
		if summary == nil {
			summary = files.AttachmentJSON(id, draft.Name, draft.Size, draft.Mime)
		}
		kind, _ := summary["kind"].(string)
		out = append(out, Attachment{
			ID: id, Name: draft.Name, Mime: draft.Mime, Size: draft.Size,
			Path: draft.Path, Image: kind == "image", Summary: summary,
		})
	}
	return out, nil
}

// promptTurn runs the turn's prompt: plain text without attachments,
// content blocks with them (Bun deliveryPromptInput + promptBlocks
// parity — the text carries the attached-files list, images ride as
// image blocks, everything else as a local-file text reference).
func (d *Driver) promptTurn(ctx context.Context, rec *turnRecord, text string, opts RunOptions) (string, string, error) {
	text = d.personalityPromptText(ctx, rec.agentID, text)
	if len(rec.attachments) == 0 {
		return rec.client.Prompt(ctx, text, d.workDir, promptTimeout(opts))
	}
	return rec.client.PromptBlocks(ctx, d.promptBlocks(text, rec.attachments), d.workDir, promptTimeout(opts))
}

// promptBlocks builds the prompt blocks for a turn with attachments:
// the text block (user text, or the attachments-only line when empty,
// plus the attached-files list) and one block per attachment.
func (d *Driver) promptBlocks(text string, atts []Attachment) []acp.ContentBlock {
	display := strings.TrimSpace(text)
	if display == "" {
		display = "The user shared attached local files."
	}
	var lines strings.Builder
	lines.WriteString(display)
	lines.WriteString("\n\nAttached local files:\n")
	for _, a := range atts {
		lines.WriteString("- " + a.Name + ": " + a.Path + "\n")
	}
	blocks := []acp.ContentBlock{{Type: "text", Text: strings.TrimSuffix(lines.String(), "\n")}}
	mediaBytes := 0
	for _, a := range atts {
		if a.Image {
			if block, ok := d.inlineImage(a, &mediaBytes); ok {
				blocks = append(blocks, block)
				continue
			}
		}
		blocks = append(blocks, acp.ContentBlock{Type: "text", Text: "Attached local file: " + a.Path})
	}
	return blocks
}

// inlineImage reads an image attachment for an inline base64 block.
// It reports false when the file cannot be read or the media budget
// is spent: the caller falls back to a text reference, so the agent
// still gets the path and can read the file itself.
func (d *Driver) inlineImage(a Attachment, mediaBytes *int) (acp.ContentBlock, bool) {
	raw, err := os.ReadFile(a.Path)
	if err != nil {
		d.log("turns: inline image %s unreadable: %v", a.Path, err)
		return acp.ContentBlock{}, false
	}
	b64Len := (len(raw) + 2) / 3 * 4
	if *mediaBytes+b64Len > maxPromptMediaBase64Bytes {
		return acp.ContentBlock{}, false
	}
	*mediaBytes += b64Len
	return acp.ContentBlock{
		Type: "image", Data: base64.StdEncoding.EncodeToString(raw),
		MimeType: a.Mime, URI: a.Path,
	}, true
}

// --- queue ------------------------------------------------------------------

// QueueList answers agent-thread-queue/list for the agent.
func (d *Driver) QueueList(ctx context.Context, agentID string) (any, error) {
	if _, found, err := d.store.Agent(ctx, agentID); err != nil {
		return nil, err
	} else if !found {
		return nil, ErrAgentNotFound
	}
	return d.queueListByThread(ctx, agentID)
}

// QueueReorder answers agent-thread-queue/reorder for the agent.
func (d *Driver) QueueReorder(ctx context.Context, agentID, taskID string, deliveryIDs []string) error {
	if _, found, err := d.store.Agent(ctx, agentID); err != nil {
		return err
	} else if !found {
		return ErrAgentNotFound
	}
	if _, err := d.store.ResolveTaskThread(ctx, agentID, taskID); err != nil {
		return ErrTaskNotFound
	}
	return d.queueReorderByThread(ctx, agentID, taskID, deliveryIDs)
}

// QueueUpdate answers POST /v1/agents/{id}/queue/update: it rewrites
// one queued delivery's text and attachments (Bun
// mailbox-store.updateQueuedMessage parity, Rust queue::update
// parity). keepAttachmentIds are ids of attachments already on the
// entry (summaries or draft ids) — an unknown id is 400; the new
// drafts resolve first, so an unknown draft (404
// attachment_not_found), a tampered file (400 hash_mismatch) or a
// missing file store (400 unsupported) never touches the entry. The
// kept and new attachments together cap at MaxAttachmentDrafts, and
// empty text is only valid when at least one attachment survives.
// Validation and resolution all happen before the runtime applies
// anything, so a rejected update leaves the entry intact; the runtime
// then applies text and attachments in one lock hold and mirrors the
// row. An entry held by an open queue/edit session is refused (Bun
// editedOnOtherDevice; no Go route opens such a session today, so the
// check is defensive).
func (d *Driver) QueueUpdate(ctx context.Context, agentID, deliveryID, text string, keep, drafts []string) error {
	if _, found, err := d.store.Agent(ctx, agentID); err != nil {
		return err
	} else if !found {
		return ErrAgentNotFound
	}
	d.queueMu.Lock()
	rt := d.queueRT
	d.queueMu.Unlock()
	if rt == nil {
		return ErrQueueUnavailable
	}
	if len(keep)+len(drafts) > teamapi.MaxAttachmentDrafts {
		return &teamapi.Error{Code: "invalid_request", Message: "keepAttachmentIds and attachmentDraftIds together must hold at most 10 ids", Status: 400}
	}
	if hasDuplicates(keep) {
		return &teamapi.Error{Code: "invalid_request", Message: "keepAttachmentIds has duplicate ids", Status: 400}
	}
	if hasDuplicates(drafts) {
		return &teamapi.Error{Code: "invalid_request", Message: "attachmentDraftIds has duplicate ids", Status: 400}
	}
	entry, ok := rt.Get(ctx, agentID, deliveryID)
	if !ok || entry.Status != queue.StatusQueued {
		return ErrDeliveryNotFound
	}
	// The session is open while the edit id is set — the Editing flag
	// only mirrors the live hold for the snapshot, and the hold
	// expiry clears it while the session stays open (a late save
	// still validates). A direct update under an open session is a
	// conflict either way (Bun editedOnOtherDevice: updateQueuedMessage
	// requires delivery.editId === editId, and the direct update
	// passes none).
	if entry.EditID != nil {
		return &teamapi.Error{Code: "conflict", Message: "delivery is being edited", Status: 409}
	}
	known := make(map[string]bool, len(entry.Attachments)+len(entry.AttachmentDraftIDs))
	for _, raw := range entry.Attachments {
		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil {
			if id, _ := obj["id"].(string); id != "" {
				known[id] = true
			}
		}
	}
	for _, id := range entry.AttachmentDraftIDs {
		known[id] = true
	}
	for _, id := range keep {
		if !known[id] {
			return &teamapi.Error{Code: "invalid_request", Message: "keepAttachmentIds has unknown attachment id " + id, Status: 400}
		}
	}
	if strings.TrimSpace(text) == "" && len(keep) == 0 && len(drafts) == 0 {
		return &teamapi.Error{Code: "invalid_request", Message: "text is required when the delivery has no attachments", Status: 400}
	}
	// A draft claimed by an open edit session belongs to that
	// session (Bun attachmentInOtherEdit): a direct update has no
	// session of its own, so any owner refuses. Checked before
	// resolving, like the edit save — a refused update never
	// mutates the entry.
	if err := checkDraftOwners(rt, "", drafts); err != nil {
		return err
	}
	// Resolve before applying: a failed draft never mutates the entry.
	// The drafts stay draft ids on the entry (they are not consumed —
	// the file store serves draft and attachment from the one record,
	// see the turn-files lane); the worker resolves them again at turn
	// time, so the updated entry replays with the new files. No new
	// drafts means no file store is needed.
	var summaries []json.RawMessage
	if len(drafts) > 0 {
		attachments, err := d.resolveDrafts(drafts)
		if err != nil {
			return err
		}
		summaries = make([]json.RawMessage, 0, len(attachments))
		for _, a := range attachments {
			raw, err := json.Marshal(a.Summary)
			if err != nil {
				return err
			}
			summaries = append(summaries, raw)
		}
	}
	keepCopy := append([]string(nil), keep...)
	if !rt.Update(ctx, agentID, deliveryID, queue.UpdateSpec{
		Text:              &text,
		KeepAttachmentIDs: &keepCopy,
		NewSummaries:      summaries,
		NewDraftIDs:       drafts,
	}) {
		return ErrDeliveryNotFound
	}
	d.emitQueueChanged(ctx, agentID)
	return nil
}

// errEditRejected is the 409 for a refused queue edit. The message
// carries the "Queue edit rejected: " prefix the app's
// isQueueEditRejected matches (queue-edit-v1.ts), so the composer ends
// the edit session instead of showing a generic error.
func errEditRejected(reason string) error {
	return &teamapi.Error{Code: "conflict", Message: "Queue edit rejected: " + reason, Status: 409}
}

// checkDraftOwners refuses drafts claimed by another edit session
// (Bun attachmentInOtherEdit, mailbox-store.ts: the direct update and
// the edit save both refuse a draft whose ownerEditId is set to a
// different session). ownEditID is the caller's session, or "" for a
// direct update with no session — then any owner refuses. A draft
// with no owner is always accepted. The Bun error is a plain Error
// (not QueueEditRejectedError), so it is a 400, not a 409 — the same
// invalid_request the retain/save paths already used.
func checkDraftOwners(rt *queue.Runtime, ownEditID string, draftIDs []string) error {
	for _, id := range draftIDs {
		if owner, ok := rt.RetainedBy(id); ok && owner != ownEditID {
			return &teamapi.Error{Code: "invalid_request", Message: "attachment " + id + " is retained by another edit session", Status: 400}
		}
	}
	return nil
}

// QueueEdit answers POST /v1/agents/{id}/queue/edit: one session
// action (begin/cancel/retain-attachments/save, Bun
// queue-controls.edit + mailbox-store parity) and returns the fresh
// queue snapshot. A retried request with an edit id whose session
// already finished answers from the finished-edit record (Bun
// finishedQueueEditAction): an idempotent retry returns the snapshot,
// a conflicting one is 409. Validation and draft resolution all
// happen before the runtime applies anything, so a rejected action
// leaves the entry intact; after save/cancel the drain is woken so a
// held head can run again (Rust ensure_queue_worker parity).
func (d *Driver) QueueEdit(ctx context.Context, agentID string, req teamapi.QueueEditRequest) (any, error) {
	if _, found, err := d.store.Agent(ctx, agentID); err != nil {
		return nil, err
	} else if !found {
		return nil, ErrAgentNotFound
	}
	d.queueMu.Lock()
	rt := d.queueRT
	d.queueMu.Unlock()
	if rt == nil {
		return nil, ErrQueueUnavailable
	}
	// Finished-edit replay first: the session is over, so the entry
	// checks below would 409 a retry the app sends when its first
	// save/cancel response was lost (pendingSave).
	if action, hash, ok := rt.FinishedEdit(ctx, agentID, req.DeliveryID, req.EditID); ok {
		return d.queueEditReplay(ctx, rt, agentID, req, action, hash)
	}
	switch req.Action {
	case teamapi.QueueEditBegin:
		if _, err := d.editEntry(ctx, rt, agentID, req.DeliveryID, req.EditID); err != nil {
			return nil, err
		}
		if !rt.EditBegin(ctx, agentID, req.DeliveryID, req.EditID) {
			return nil, ErrDeliveryNotFound
		}
		d.emitQueueChanged(ctx, agentID)
		return rt.SnapshotWithHold(ctx, agentID), nil
	case teamapi.QueueEditCancel:
		if _, err := d.editSessionEntry(ctx, rt, agentID, req.DeliveryID, req.EditID); err != nil {
			return nil, err
		}
		if !rt.EditCancel(ctx, agentID, req.DeliveryID, req.EditID) {
			return nil, errEditRejected("no open edit session for this edit id")
		}
		rt.RecordFinishedEdit(ctx, agentID, req.DeliveryID, req.EditID, "cancel", "")
		d.emitQueueChanged(ctx, agentID)
		d.EnsureQueueWorker(ctx, agentID)
		return rt.SnapshotWithHold(ctx, agentID), nil
	case teamapi.QueueEditRetain:
		if _, err := d.editSessionEntry(ctx, rt, agentID, req.DeliveryID, req.EditID); err != nil {
			return nil, err
		}
		// Resolve before claiming: an unknown draft (404) or a
		// tampered file (400) never claims anything.
		if _, err := d.resolveDrafts(req.AttachmentDraftIDs); err != nil {
			return nil, err
		}
		if err := checkDraftOwners(rt, req.EditID, req.AttachmentDraftIDs); err != nil {
			return nil, err
		}
		if !rt.EditRetain(ctx, agentID, req.DeliveryID, req.EditID, req.AttachmentDraftIDs) {
			return nil, errEditRejected("no open edit session for this edit id")
		}
		return rt.SnapshotWithHold(ctx, agentID), nil
	case teamapi.QueueEditSave:
		return d.queueEditSave(ctx, rt, agentID, req)
	default:
		return nil, &teamapi.Error{Code: "invalid_request", Message: "action is invalid", Status: 400}
	}
}

// queueEditReplay answers a queue/edit request whose session already
// finished (Bun finishedQueueEditAction). begin/retain after the end
// is always 409; a save/cancel that matches the recorded outcome is
// an idempotent retry and returns the snapshot, anything else is 409.
// The retried save's drafts are not resolved — the Bun discards them
// on replay, and the Go drafts were never consumed.
func (d *Driver) queueEditReplay(ctx context.Context, rt *queue.Runtime, agentID string, req teamapi.QueueEditRequest, finishedAction, finishedHash string) (any, error) {
	switch req.Action {
	case teamapi.QueueEditBegin, teamapi.QueueEditRetain:
		return nil, errEditRejected("edit already finished")
	case teamapi.QueueEditCancel:
		if finishedAction != "cancel" {
			return nil, errEditRejected("edit already saved")
		}
		return rt.SnapshotWithHold(ctx, agentID), nil
	case teamapi.QueueEditSave:
		if finishedAction != "save" {
			return nil, errEditRejected("edit already cancelled")
		}
		if queue.SaveHash(req.Text, req.KeepAttachmentIDs, req.AttachmentDraftIDs) != finishedHash {
			return nil, errEditRejected("edit already saved with different content")
		}
		return rt.SnapshotWithHold(ctx, agentID), nil
	default:
		return nil, errEditRejected("edit already finished")
	}
}

// editEntry loads the entry for an edit action: unknown or
// no-longer-queued is 404 delivery_not_found; held by another edit
// session is 409 conflict (Bun editedOnOtherDevice). The session is
// open while the edit id is set, even after the hold expired and the
// Editing flag was cleared — only the flag mirrors the live hold.
func (d *Driver) editEntry(ctx context.Context, rt *queue.Runtime, agentID, deliveryID, editID string) (queue.Entry, error) {
	entry, ok := rt.Get(ctx, agentID, deliveryID)
	if !ok || entry.Status != queue.StatusQueued {
		return queue.Entry{}, ErrDeliveryNotFound
	}
	if entry.EditID != nil && *entry.EditID != editID {
		return queue.Entry{}, errEditRejected("delivery is being edited on another device")
	}
	return entry, nil
}

// editSessionEntry loads the entry for an action that needs the open
// session: unknown or no-longer-queued is 404 delivery_not_found; not
// held by this edit id is 409 conflict (Bun editUnavailable). The
// check keys on the edit id, not on the Editing flag, so a late
// save/cancel/retain still validates after the hold expired.
func (d *Driver) editSessionEntry(ctx context.Context, rt *queue.Runtime, agentID, deliveryID, editID string) (queue.Entry, error) {
	entry, err := d.editEntry(ctx, rt, agentID, deliveryID, editID)
	if err != nil {
		return queue.Entry{}, err
	}
	if entry.EditID == nil || *entry.EditID != editID {
		return queue.Entry{}, errEditRejected("no open edit session for this edit id")
	}
	return entry, nil
}

// queueEditSave applies a queue/edit save: the queue/update rules
// (keep ⊆ entry attachments, keep+drafts ≤ 10, empty text only with
// attachments) plus the session check, then EditSave closes the
// session, records the finished outcome and wakes the drain.
func (d *Driver) queueEditSave(ctx context.Context, rt *queue.Runtime, agentID string, req teamapi.QueueEditRequest) (any, error) {
	entry, err := d.editSessionEntry(ctx, rt, agentID, req.DeliveryID, req.EditID)
	if err != nil {
		return nil, err
	}
	if len(req.KeepAttachmentIDs)+len(req.AttachmentDraftIDs) > teamapi.MaxAttachmentDrafts {
		return nil, &teamapi.Error{Code: "invalid_request", Message: "keepAttachmentIds and attachmentDraftIds together must hold at most 10 ids", Status: 400}
	}
	if hasDuplicates(req.KeepAttachmentIDs) {
		return nil, &teamapi.Error{Code: "invalid_request", Message: "keepAttachmentIds has duplicate ids", Status: 400}
	}
	if hasDuplicates(req.AttachmentDraftIDs) {
		return nil, &teamapi.Error{Code: "invalid_request", Message: "attachmentDraftIds has duplicate ids", Status: 400}
	}
	known := make(map[string]bool, len(entry.Attachments)+len(entry.AttachmentDraftIDs))
	for _, raw := range entry.Attachments {
		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil {
			if id, _ := obj["id"].(string); id != "" {
				known[id] = true
			}
		}
	}
	for _, id := range entry.AttachmentDraftIDs {
		known[id] = true
	}
	for _, id := range req.KeepAttachmentIDs {
		if !known[id] {
			return nil, &teamapi.Error{Code: "invalid_request", Message: "keepAttachmentIds has unknown attachment id " + id, Status: 400}
		}
	}
	if strings.TrimSpace(req.Text) == "" && len(req.KeepAttachmentIDs) == 0 && len(req.AttachmentDraftIDs) == 0 {
		return nil, &teamapi.Error{Code: "invalid_request", Message: "text is required when the delivery has no attachments", Status: 400}
	}
	// Resolve before applying: a failed draft never mutates the entry.
	// A draft claimed by another session is refused (Bun
	// attachmentInOtherEdit); the drafts stay draft ids on the entry
	// (they are not consumed — the file store serves draft and
	// attachment from the one record, see the turn-files lane).
	var summaries []json.RawMessage
	if len(req.AttachmentDraftIDs) > 0 {
		if err := checkDraftOwners(rt, req.EditID, req.AttachmentDraftIDs); err != nil {
			return nil, err
		}
		attachments, err := d.resolveDrafts(req.AttachmentDraftIDs)
		if err != nil {
			return nil, err
		}
		summaries = make([]json.RawMessage, 0, len(attachments))
		for _, a := range attachments {
			raw, err := json.Marshal(a.Summary)
			if err != nil {
				return nil, err
			}
			summaries = append(summaries, raw)
		}
	}
	keepCopy := append([]string(nil), req.KeepAttachmentIDs...)
	if !rt.EditSave(ctx, agentID, req.DeliveryID, req.EditID, req.Text, keepCopy, summaries, req.AttachmentDraftIDs) {
		return nil, errEditRejected("no open edit session for this edit id")
	}
	rt.RecordFinishedEdit(ctx, agentID, req.DeliveryID, req.EditID, "save", queue.SaveHash(req.Text, req.KeepAttachmentIDs, req.AttachmentDraftIDs))
	d.emitQueueChanged(ctx, agentID)
	d.EnsureQueueWorker(ctx, agentID)
	return rt.SnapshotWithHold(ctx, agentID), nil
}

// hasDuplicates reports whether a list repeats an id.
func hasDuplicates(ids []string) bool {
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			return true
		}
		seen[id] = true
	}
	return false
}

// ActiveQueues answers agent-active-queues/list.
func (d *Driver) ActiveQueues(ctx context.Context, agentIDs []string) (any, error) {
	d.queueMu.Lock()
	rt := d.queueRT
	d.queueMu.Unlock()
	if rt == nil {
		return nil, ErrQueueUnavailable
	}
	return rt.ListActiveQueues(ctx, agentIDs), nil
}

// PromoteQueued turns one queued delivery into a task (Rust
// from_queued_message parity): the delivery is taken out of the line
// first so the worker cannot run it twice, then its drafts resolve
// (a missing or tampered draft fails the promote and the delivery is
// restored, like a failed task creation), then StartTask creates the
// task with the resolved drafts, so the task's user message carries
// them (Bun moveToTask parity: the moved message keeps its
// attachments, because moveToTask re-parents the message row itself
// instead of creating a new one); on failure the delivery is restored
// to the end of the line.
func (d *Driver) PromoteQueued(ctx context.Context, agentID, deliveryID string) (teamapi.Task, error) {
	if _, found, err := d.store.Agent(ctx, agentID); err != nil {
		return teamapi.Task{}, err
	} else if !found {
		return teamapi.Task{}, ErrAgentNotFound
	}
	d.queueMu.Lock()
	rt := d.queueRT
	d.queueMu.Unlock()
	if rt == nil {
		return teamapi.Task{}, ErrQueueUnavailable
	}
	entry, taken, err := rt.TakeForPromotion(ctx, agentID, deliveryID)
	if err != nil {
		if errors.Is(err, queue.ErrDeliveryNotFound) {
			return teamapi.Task{}, ErrDeliveryNotFound
		}
		return teamapi.Task{}, err
	}
	if !taken {
		// The delivery is running already; the task is still created
		// (Rust logs the failed cancel and proceeds).
		d.log("turns: promote delivery %s is running; creating the task anyway", deliveryID)
	}
	var atts []Attachment
	if len(entry.AttachmentDraftIDs) > 0 {
		atts, err = d.resolveDrafts(entry.AttachmentDraftIDs)
		if err != nil {
			if taken {
				rt.Restore(ctx, agentID, entry)
			}
			return teamapi.Task{}, err
		}
	}
	task, err := d.StartTaskWithOptions(ctx, agentID, entry.Text, stringOrNil(entry.ClientMessageID), RunOptions{Attachments: atts})
	if err != nil {
		if taken {
			rt.Restore(ctx, agentID, entry)
		}
		return teamapi.Task{}, err
	}
	d.emitQueueChanged(ctx, agentID)
	return task, nil
}

func stringOrNil(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// --- queue.Runner -----------------------------------------------------------

// RunTurn runs one queued entry's turn (queue.Runner). The thread is
// the entry's own thread (Bun: each queued delivery belongs to its
// task); entries recorded before the entry→task link fall back to the
// agent's current thread (agent id when the agent has none, Rust
// send_chat parity). The outcome mapping is the worker's contract: a
// failed turn reports its error AND ReportedError (the driver already
// emitted the error + turn-completed frames, so the worker must not
// emit a second pair); an interrupted turn reports no error (the
// interrupted frame already went out) so the worker treats it as done.
func (d *Driver) RunTurn(ctx context.Context, agentID string, entry queue.Entry) queue.TurnResult {
	text := entry.Text
	if strings.TrimSpace(text) == "" && len(entry.Body) > 0 {
		var body map[string]any
		if json.Unmarshal(entry.Body, &body) == nil {
			text, _ = body["text"].(string)
		}
	}
	threadID := entry.ThreadID
	if threadID == "" {
		var err error
		threadID, err = d.store.RequireAgent(ctx, agentID)
		if err != nil || threadID == "" {
			threadID = agentID
		}
	}
	timeout := queue.QueuedTurnTimeout(entry.Body) / 2
	opts := RunOptions{Timeout: timeout}
	opts.ReplyToMessageID = d.threadReplyCoreEntryReplyTo(entry)
	if d.welcomeEntryWelcome(entry) {
		// Welcome replay (queue-welcome-v1): a queued welcome runs as
		// a welcome turn so its user message persists with item_type
		// agent_welcome (Bun drain parity); the pending ref lets a
		// real user message skip or interrupt it mid-flight.
		mu := d.TurnLock(agentID)
		if !mu.TryLock() {
			return queue.TurnResult{TurnID: "", ReportedError: false, Err: errors.New("turns: welcome replay slot busy")}
		}
		welcomeTurnID, err := d.beginWelcomeTurn(ctx, agentID, threadID, text, mu)
		if err != nil {
			mu.Unlock()
			return queue.TurnResult{TurnID: "", ReportedError: false, Err: err}
		}
		st := d.welcomeNaming()
		st.mu.Lock()
		st.welcomePending[agentID] = welcomePendingRef{turnID: welcomeTurnID}
		st.mu.Unlock()
		result, err := d.Wait(ctx, agentID, welcomeTurnID)
		if err != nil {
			return queue.TurnResult{TurnID: welcomeTurnID, ReportedError: true, Err: err}
		}
		switch result.Status {
		case StatusCompleted:
			return queue.TurnResult{TurnID: welcomeTurnID, ReportedError: false, Err: nil}
		case StatusInterrupted:
			return queue.TurnResult{TurnID: welcomeTurnID, ReportedError: true, Err: nil}
		default:
			if result.Err == nil {
				result.Err = errors.New("turns: turn failed")
			}
			return queue.TurnResult{TurnID: welcomeTurnID, ReportedError: true, Err: result.Err}
		}
	}
	if len(entry.AttachmentDraftIDs) > 0 {
		// A queued delivery replays with its drafts (Rust send_chat
		// parity: it reads body attachmentDraftIds at run time).
		// queue/update stores the drafts on the entry, so an edited
		// delivery turns with the new files. A draft that vanished
		// since the update fails the entry before any turn starts,
		// and the worker reports the failure.
		atts, err := d.resolveDrafts(entry.AttachmentDraftIDs)
		if err != nil {
			return queue.TurnResult{TurnID: "", ReportedError: false, Err: err}
		}
		opts.Attachments = atts
	}
	turnID, err := d.StartTurnWithOptions(ctx, agentID, threadID, text, opts)
	if err != nil {
		// No turn started, so no frame went out: ReportedError false
		// lets the worker report the failure (retry card) instead of
		// dropping the delivery silently. A lost slot race to a direct
		// turn fails the entry rather than looping it.
		return queue.TurnResult{TurnID: "", ReportedError: false, Err: err}
	}
	result, err := d.Wait(ctx, agentID, turnID)
	if err != nil {
		return queue.TurnResult{TurnID: turnID, ReportedError: true, Err: err}
	}
	switch result.Status {
	case StatusCompleted:
		return queue.TurnResult{TurnID: turnID, ReportedError: false, Err: nil}
	case StatusInterrupted:
		return queue.TurnResult{TurnID: turnID, ReportedError: true, Err: nil}
	default:
		if result.Err == nil {
			result.Err = errors.New("turns: turn failed")
		}
		return queue.TurnResult{TurnID: turnID, ReportedError: true, Err: result.Err}
	}
}

// CancelTurn cancels the agent's in-flight turn (queue.Runner).
func (d *Driver) CancelTurn(ctx context.Context, agentID string) {
	d.Interrupt(agentID)
}

// ShutdownAgent kills the agent child when a cancelled turn does not
// unwind (queue.Runner): interrupt, then kill the client process
// outright when the turn is still alive after the grace.
func (d *Driver) ShutdownAgent(ctx context.Context, agentID string) {
	d.Interrupt(agentID)
	rec := d.currentTurn(agentID)
	if rec == nil {
		return
	}
	select {
	case <-rec.done:
	default:
		rec.client.Shutdown()
	}
}

// --- routines.Executor ------------------------------------------------------

// Execute runs one routine's instruction as a normal agent turn on the
// agent's current thread (agent id when it has none). Quiet scheduled
// runs stream nothing live; the answer is still persisted. A failed or
// interrupted turn is an error, so the scheduler marks the run failed.
func (d *Driver) Execute(ctx context.Context, run routines.RunContext) error {
	agentID := ""
	if run.Routine.AgentID != nil {
		agentID = *run.Routine.AgentID
	}
	// The routine wire value carries both agentId and botId; the store
	// reads agent_id, so AgentID wins, BotID is the fallback.
	if agentID == "" && run.Routine.BotID != nil {
		agentID = *run.Routine.BotID
	}
	if agentID == "" {
		return errors.New("turns: routine has no agent")
	}
	instruction := strings.TrimSpace(run.Routine.Instruction)
	if instruction == "" {
		return errors.New("turns: routine has no instruction")
	}
	opts := RunOptions{Quiet: run.Quiet, Routine: true, Origin: OriginRoutine}
	// Stamp the routine identity on the persisted user prompt (Bun
	// drain-scheduler parity): without it the instruction renders as
	// a full user bubble in the main chat; with it the app shows a
	// compact routine marker row instead.
	if ref, ok := teamapi.ValidRoutinePromptRef(run.Routine.ID, run.RunID, run.Routine.Name, run.ScheduledFor); ok {
		opts.RoutinePrompt = &ref
	} else {
		d.log("turns: routine prompt ref invalid agent=%s routine=%s run=%s", agentID, run.Routine.ID, run.RunID)
	}
	_, err := d.RunOnceAgent(ctx, agentID, instruction, opts)
	return err
}

// NoteClientCapabilities records the capabilities a peer claimed on
// its latest frame and applies them to every live turn client (and,
// via the stored snapshot, to clients created later in beginTurn).
// Without this no ACP permission hold ever arms in production: the
// acp client only pends a request while a serving client was seen
// recently (pending-approval-v1 / pending-prompts-v1).
func (d *Driver) NoteClientCapabilities(caps []string) {
	if len(caps) == 0 {
		return
	}
	d.capsMu.Lock()
	d.clientCaps = append([]string(nil), caps...)
	d.capsMu.Unlock()
	for _, c := range d.liveClients() {
		c.NoteClientCapabilities(caps)
	}
}

func (d *Driver) clientCapsSnapshot() []string {
	d.capsMu.Lock()
	defer d.capsMu.Unlock()
	return append([]string(nil), d.clientCaps...)
}

func (d *Driver) liveClients() []*acp.Client {
	d.mu.Lock()
	defer d.mu.Unlock()
	clients := make([]*acp.Client, 0, len(d.turns))
	for _, rec := range d.turns {
		if rec != nil && rec.client != nil {
			clients = append(clients, rec.client)
		}
	}
	return clients
}

// PendingRequests aggregates the held permission/prompt requests of
// every live turn client (teamapi.PendingInputSource).
func (d *Driver) PendingRequests() []*acp.PendingRequest {
	var out []*acp.PendingRequest
	for _, c := range d.liveClients() {
		out = append(out, c.PendingRequests()...)
	}
	return out
}

// RespondToApproval resolves a held approval on whichever live turn
// client owns it; ErrUnknownHeld only when no client owns the id.
func (d *Driver) RespondToApproval(id json.RawMessage, decision string) error {
	for _, c := range d.liveClients() {
		err := c.RespondToApproval(id, decision)
		if err == nil {
			return nil
		}
		if !errors.Is(err, acp.ErrUnknownHeld) {
			return err
		}
	}
	return acp.ErrUnknownHeld
}

// RespondToPrompt resolves a held prompt the same way.
func (d *Driver) RespondToPrompt(id json.RawMessage, answers map[string][]string) error {
	if handled, err := d.RespondUiBlockFinalPrompt(id, answers); handled {
		return err
	}
	for _, c := range d.liveClients() {
		err := c.RespondToPrompt(id, answers)
		if err == nil {
			return nil
		}
		if !errors.Is(err, acp.ErrUnknownHeld) {
			return err
		}
	}
	return acp.ErrUnknownHeld
}
