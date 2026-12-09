package turns

// Setting-link marker producer: the Go interceptor for the agent's
// show_setting tool call (lane setting_link_marker; Bun pin
// 5221b9a222).
//
// Bun semantics (openbot-tool-router.ts:2918-2970, fork 5221b9a):
// the dynamic tool `show_setting` takes `{setting: string}` (1..200
// chars, openbot-tools.ts). The router trims the argument; when it
// is an exact known setting-link id (contracts/setting-links.ts
// SETTING_LINK_SCOPES) it posts a system card via #postSystemCard
// (openbot-tool-router.ts:3778): author/source "system", status
// "completed", turnId of the calling turn, fresh UUID,
// itemType `setting-link:<id>`, text from the i18n template
// "Showed a setting: {title}." with the title from
// SETTING_LINKS[id] (agent/setting-links.ts), eventType
// "setting.shown" / detail {settingId}. When the argument is words
// rather than an id, NO card posts: the tool answers matches from
// searchSettingLinks and the agent is told to call again with one
// id. Only the exact-id call stamps a marker.
//
// Go shape of the same producer: this host's agent is the external
// ACP opencode process, so no Go code runs the tool — but every ACP
// tool call already flows past this package through the
// multiplexed sink in uiBlockToolCallSink (uiblocks_ext.go), which
// is the real source this lane keys on (the same posture as
// UiBlockProducer for MCP ui tools). The classifier below mirrors
// the Bun branch exactly:
//
//   - name: uiBlockToolName normalization (strips one
//     openbot./openbot_/openbot//openbot:/openbot- prefix, lowers)
//     must equal "show_setting";
//   - args: rawInput decodes to an object whose "setting" is a
//     string; trimmed, 1..200 UTF-16 units (the tool schema),
//     and an exact catalog id. Anything else — words, unknown id,
//     missing/non-string argument — classifies as no marker,
//     mirroring Bun's no-card search branch;
//   - the producer then posts ONE system/completed row per ACP
//     toolCallId (pending + completion updates dedup, a failed
//     first sighting never posts), exactly like Bun posting once
//     per tool execution.
//
// The catalog (setting_link_marker_titles.go) is verbatim Bun
// SETTING_LINKS at the pin — no title is fabricated; an id absent
// from the catalog never builds a marker. Card text is the English
// i18n template verbatim (status.agent.settingShown): this host
// has no locale selection for card text, and Bun's titles are
// English constants regardless, so only the template's language
// is a (recorded) divergence.
//
// Coordinator wiring (exact anchors in docs/lanes/setting_link_marker.md):
//
//  1. uiblocks_ext.go uiBlockToolCallSink: feed this observer next
//     to the ui-block producer line.
//  2. daemon.go: build the producer over the SQL store, attach it
//     to the Driver (and a log hook), register the show_setting
//     MCP tool on the bridge so the agent can call it at all
//     (today the bridge serves only messaging_* tools), and call
//     the teamapi attach — announcements are only true with the
//     sink, the observer, the tool AND the projection landed.
//  3. teamapi/conversation.go system branch: project the rows via
//     teamapi.SettingLinkMarkerProjectRow.
//
// With no producer attached ObserveSettingLinkMarkerToolCall is a
// byte-identical no-op, and the capability stays unannounced.

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// ErrSettingLinkMarkerProducerUnattached marks a producer built
// with no store: it classifies but never posts, and
// SettingLinkMarkerSourceReady reports false so the capability
// attach announces nothing.
var ErrSettingLinkMarkerProducerUnattached = errors.New("setting-link marker producer is not attached to a store")

// SettingLinkMarkerTextMaxLen is the show_setting argument bound
// from the Bun tool schema (min 1, max 200 UTF-16 units — JS
// string length). The classifier applies it to the trimmed value;
// catalog ids are far below it.
const settingLinkMarkerArgMaxLen = 200

// SettingLinkMarkerSummary is one catalog entry as Bun's
// settingLinkSummary returns it ({id, title, place, about}), plus
// the scope from contracts SETTING_LINK_SCOPES. Words stays
// internal (search only), mirroring Bun's summary shape.
type SettingLinkMarkerSummary struct {
	ID    string `json:"id"`
	Scope string `json:"scope"`
	Title string `json:"title"`
	Place string `json:"place"`
	About string `json:"about"`
}

func (e settingLinkMarkerEntry) summary() SettingLinkMarkerSummary {
	return SettingLinkMarkerSummary{
		ID: e.ID, Scope: e.Scope, Title: e.Title, Place: e.Place, About: e.About,
	}
}

// SettingLinkMarkerIDs returns every catalog id in Bun
// SETTING_LINK_IDS order (contracts key order).
func SettingLinkMarkerIDs() []string {
	ids := make([]string, len(settingLinkMarkerEntries))
	for i, entry := range settingLinkMarkerEntries {
		ids[i] = entry.ID
	}
	return ids
}

// SettingLinkMarkerSummaryByID returns the catalog summary for
// id (settingLinkSummary), or ok=false for an unknown id
// (isSettingLinkId).
func SettingLinkMarkerSummaryByID(id string) (SettingLinkMarkerSummary, bool) {
	entry, ok := settingLinkMarkerByID[id]
	if !ok {
		return SettingLinkMarkerSummary{}, false
	}
	return entry.summary(), true
}

// SettingLinkMarkerText renders the card text of one summary: the
// English i18n template status.agent.settingShown verbatim
// ("Showed a setting: {setting}."). The title comes from the
// catalog; a title ending in punctuation keeps it (Bun renders
// the same template over e.g. "What are credits?").
func SettingLinkMarkerText(summary SettingLinkMarkerSummary) string {
	return "Showed a setting: " + summary.Title + "."
}

// SettingLinkMarker is one built marker: the stored message facts
// (`setting-link:<id>` system card) plus its catalog summary.
type SettingLinkMarker struct {
	SettingID string
	ItemType  string
	Text      string
	Summary   SettingLinkMarkerSummary
}

// BuildSettingLinkMarker mirrors settingLinkItemType + the
// #postSystemCard text for one exact id. It fails for an unknown
// id — words never build a marker.
func BuildSettingLinkMarker(id string) (SettingLinkMarker, bool) {
	summary, ok := SettingLinkMarkerSummaryByID(id)
	if !ok {
		return SettingLinkMarker{}, false
	}
	return SettingLinkMarker{
		SettingID: id,
		ItemType:  teamapi.RoutExtSettingLinkItemTypePrefix + id,
		Text:      SettingLinkMarkerText(summary),
		Summary:   summary,
	}, true
}

// --- classifier (Bun show_setting branch decision) ---------------------------

// SettingLinkMarkerClassifyToolCall decides the Bun router branch
// for one tool-call observation: ok=true only when the normalized
// tool name is show_setting AND its "setting" argument is, after
// trimming, an exact catalog id. Name/args rules mirror
// openbot-tool-router.ts:2918-2952 + the uiBlockToolName/uiBlockArgs
// decoders; status/dedup/posting rules live in the producer. Words
// (the search branch), unknown ids and malformed arguments are
// ok=false — Bun posts no card for any of them.
func SettingLinkMarkerClassifyToolCall(obs ToolCallObservation) (SettingLinkMarker, bool) {
	name := obs.Name
	if name == "" {
		name = obs.Title
	}
	if uiBlockToolName(name) != "show_setting" {
		return SettingLinkMarker{}, false
	}
	args, ok := uiBlockArgs(obs.RawInput)
	if !ok {
		return SettingLinkMarker{}, false
	}
	raw, ok := args["setting"].(string)
	if !ok {
		return SettingLinkMarker{}, false
	}
	setting := strings.TrimSpace(raw)
	if setting == "" || uiBlockUTF16Len(setting) > settingLinkMarkerArgMaxLen {
		return SettingLinkMarker{}, false
	}
	return BuildSettingLinkMarker(setting)
}

// --- search (Bun searchSettingLinks port) ------------------------------------

// settingLinkTerms mirrors Bun terms(): lowercase, split on
// non-letter/non-digit runs, drop terms of at most 1 UTF-16 unit.
func settingLinkTerms(text string) []string {
	fields := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	terms := make([]string, 0, len(fields))
	for _, term := range fields {
		if uiBlockUTF16Len(term) > 1 {
			terms = append(terms, term)
		}
	}
	return terms
}

// settingLinkHits mirrors Bun hits().
func settingLinkHits(term string, words []string) bool {
	for _, word := range words {
		if word == term ||
			(uiBlockUTF16Len(term) > 3 && strings.HasPrefix(word, term)) ||
			(uiBlockUTF16Len(word) > 3 && strings.HasPrefix(term, word)) {
			return true
		}
	}
	return false
}

// settingLinkScore mirrors Bun score() with sentences=true (the
// searchSettingLinks ranking): title hit 3, words hit 2, else an
// about/place hit 1 (terms longer than 2 units only).
func settingLinkScore(queryTerms []string, entry settingLinkMarkerEntry) int {
	title := settingLinkTerms(entry.Title)
	words := settingLinkTerms(entry.Words)
	rest := settingLinkTerms(entry.About + " " + entry.Place)
	total := 0
	for _, term := range queryTerms {
		switch {
		case settingLinkHits(term, title):
			total += 3
		case settingLinkHits(term, words):
			total += 2
		case uiBlockUTF16Len(term) > 2 && settingLinkHits(term, rest):
			total++
		}
	}
	return total
}

// SearchSettingLinkMarkers mirrors searchSettingLinks(query,
// limit): rank the catalog by score (stable, Bun order breaks
// ties), keep score > 0, at most limit (default 5 when limit <= 0).
// This is the words branch of the Bun tool; server/chat places are
// not searched here (they have no id and never build a marker) —
// see the lane report for that recorded boundary.
func SearchSettingLinkMarkers(query string, limit int) []SettingLinkMarkerSummary {
	if limit <= 0 {
		limit = 5
	}
	queryTerms := settingLinkTerms(query)
	if len(queryTerms) == 0 {
		return nil
	}
	type scoredEntry struct {
		entry settingLinkMarkerEntry
		score int
	}
	scored := make([]scoredEntry, 0, len(settingLinkMarkerEntries))
	for _, entry := range settingLinkMarkerEntries {
		if score := settingLinkScore(queryTerms, entry); score > 0 {
			scored = append(scored, scoredEntry{entry: entry, score: score})
		}
	}
	sort.SliceStable(scored, func(i, j int) bool {
		return scored[i].score > scored[j].score
	})
	if len(scored) > limit {
		scored = scored[:limit]
	}
	out := make([]SettingLinkMarkerSummary, len(scored))
	for i, match := range scored {
		out[i] = match.entry.summary()
	}
	return out
}

// --- producer (the #postSystemCard half) -------------------------------------

// SettingLinkMarkerStore is the persistence the producer posts
// through (the same InsertMessage seam the feedback card producer
// uses). *teamapi.SQLStore satisfies it.
type SettingLinkMarkerStore interface {
	InsertMessage(ctx context.Context, threadID, messageID, turnID, author, status, itemType, text string) error
}

// SettingLinkMarkerOutcome is one ObserveToolCall result: Marker
// set whenever the observation classified as an exact-id
// show_setting call, MessageID/Posted set only when this sighting
// actually persisted the card (a repeat sighting of the same
// toolCallId classifies with Posted=false).
type SettingLinkMarkerOutcome struct {
	Marker    *SettingLinkMarker
	MessageID string
	Posted    bool
}

// SettingLinkMarkerProducer posts setting-link cards for
// classified tool calls. Safe for concurrent use: the ACP sink
// runs one goroutine per update.
type SettingLinkMarkerProducer struct {
	store SettingLinkMarkerStore
	newID func() string

	mu     sync.Mutex
	posted map[string]bool

	hookMu sync.Mutex
	hook   func(agentID, threadID, messageID string)
}

// NewSettingLinkMarkerProducer builds the producer over a store. A
// nil store yields the inert producer: observations classify but
// nothing posts and the capability attach stays gated.
func NewSettingLinkMarkerProducer(store SettingLinkMarkerStore) *SettingLinkMarkerProducer {
	return &SettingLinkMarkerProducer{store: store, newID: newUUID, posted: make(map[string]bool)}
}

// SettingLinkMarkerSourceReady reports whether a real store backs
// this producer — the teamapi.SettingLinkMarkerSource seam the
// capability attach keys on. Safe on a nil receiver.
func (p *SettingLinkMarkerProducer) SettingLinkMarkerSourceReady() bool {
	return p != nil && p.store != nil
}

// AttachSettingLinkMarkerHook attaches the downstream hook fired
// after each successful post (agent, thread, new message). A nil
// hook detaches. The Driver observer additionally notifies the
// sync-message-appended hook itself, so this hook is for daemon
// logging only.
func (p *SettingLinkMarkerProducer) AttachSettingLinkMarkerHook(hook func(agentID, threadID, messageID string)) {
	if p == nil {
		return
	}
	p.hookMu.Lock()
	defer p.hookMu.Unlock()
	p.hook = hook
}

func (p *SettingLinkMarkerProducer) settingLinkMarkerHook() func(string, string, string) {
	p.hookMu.Lock()
	defer p.hookMu.Unlock()
	return p.hook
}

// ObserveToolCall classifies one observation and, for an exact-id
// show_setting call, persists its card once per toolCallId.
// Posting rules (Bun-execution parity, documented in the file
// header): a failed sighting never posts; an empty toolCallId
// never posts (the ACP parser guarantees an id on real updates,
// and without one pending/completion sightings cannot dedup); a
// store error rolls the dedup claim back so a later sighting can
// retry — the sink never fails the turn for a lost card.
func (p *SettingLinkMarkerProducer) ObserveToolCall(ctx context.Context, agentID, threadID, turnID string, obs ToolCallObservation) SettingLinkMarkerOutcome {
	marker, ok := SettingLinkMarkerClassifyToolCall(obs)
	if !ok {
		return SettingLinkMarkerOutcome{}
	}
	outcome := SettingLinkMarkerOutcome{Marker: &marker}
	if p == nil || p.store == nil || threadID == "" || obs.ToolCallID == "" || obs.Status == "failed" {
		return outcome
	}
	key := threadID + "\x00" + turnID + "\x00" + obs.ToolCallID
	p.mu.Lock()
	if p.posted == nil {
		p.posted = make(map[string]bool)
	}
	if p.posted[key] {
		p.mu.Unlock()
		return outcome
	}
	p.posted[key] = true
	p.mu.Unlock()

	messageID := p.newID()
	if err := p.store.InsertMessage(ctx, threadID, messageID, turnID, "system", "completed", marker.ItemType, marker.Text); err != nil {
		p.mu.Lock()
		delete(p.posted, key)
		p.mu.Unlock()
		return outcome
	}
	outcome.MessageID = messageID
	outcome.Posted = true
	if hook := p.settingLinkMarkerHook(); hook != nil {
		hook(agentID, threadID, messageID)
	}
	return outcome
}

// ObserveACP is ObserveToolCall for one ACP tool-call update (the
// uiBlockToolCallSink feed): it adapts the update through
// observationFromACP and observes with Background — the sink
// carries no request context and the persist must outlive the
// turn that spawned it (uiBlockPersistSink precedent).
func (p *SettingLinkMarkerProducer) ObserveACP(agentID, threadID, turnID string, upd acp.ToolCallUpdate) SettingLinkMarkerOutcome {
	if p == nil {
		return SettingLinkMarkerOutcome{}
	}
	return p.ObserveToolCall(context.Background(), agentID, threadID, turnID, observationFromACP(upd))
}

// --- Driver attach (registry precedent: uiBlocksExtState) --------------------

// settingLinkMarkerState is the per-driver producer slot. The
// sync.Map registry keyed by *Driver keeps this lane out of the
// Driver struct in turns.go.
type settingLinkMarkerState struct {
	mu       sync.Mutex
	producer *SettingLinkMarkerProducer
}

var settingLinkMarkerStates sync.Map // *Driver -> *settingLinkMarkerState

func (d *Driver) settingLinkMarkerStateNow() *settingLinkMarkerState {
	if d == nil {
		return &settingLinkMarkerState{}
	}
	if existing, ok := settingLinkMarkerStates.Load(d); ok {
		return existing.(*settingLinkMarkerState)
	}
	st := &settingLinkMarkerState{}
	actual, _ := settingLinkMarkerStates.LoadOrStore(d, st)
	return actual.(*settingLinkMarkerState)
}

func (s *settingLinkMarkerState) producerNow() *SettingLinkMarkerProducer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.producer
}

// AttachSettingLinkMarkerProducer registers the producer the
// multiplexed tool-call sink feeds via
// ObserveSettingLinkMarkerToolCall. A nil producer detaches (the
// sink then behaves exactly as before this lane). Safe for
// concurrent use with the sink; call once at startup.
func (d *Driver) AttachSettingLinkMarkerProducer(p *SettingLinkMarkerProducer) {
	if d == nil {
		return
	}
	st := d.settingLinkMarkerStateNow()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.producer = p
}

// ObserveSettingLinkMarkerToolCall is the drive-by feed the
// coordinator adds to uiBlockToolCallSink (uiblocks_ext.go) next
// to the ui-block producer line: with no producer attached it is
// a no-op; after a successful post it notifies the
// sync-message-appended hook (the card is a real persisted
// message, like the ui-block persist sink). Nil driver/record are
// no-ops. It runs on the ACP forwarder's goroutine per update.
func (d *Driver) ObserveSettingLinkMarkerToolCall(rec *turnRecord, upd acp.ToolCallUpdate) {
	if d == nil || rec == nil {
		return
	}
	p := d.settingLinkMarkerStateNow().producerNow()
	if p == nil {
		return
	}
	if outcome := p.ObserveACP(rec.agentID, rec.threadID, rec.id, upd); outcome.Posted {
		d.notifySyncMessageAppended(rec.agentID)
	}
}
